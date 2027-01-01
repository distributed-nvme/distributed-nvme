# Open questions

Everything still unresolved in dnv's data plane, in four sections, each with its own id letter:

- **A. Decisions for the owner:** choices the code leaves open; the code does what an entry's
  **Today** says until the owner chooses. An entry marked **Decided** is a limit the owner keeps:
  it stays here as a known limit, with what a change would take.
- **B. Known limits and defects:** what the data plane, or the stock SPDK it builds on, does wrong
  or does not cover, and why it is left as it is.
- **C. Work not done:** runs, tests and features the data plane does not have, each with what it
  would take.
- **D. Product design questions:** questions about the product that the data plane's design
  cannot answer alone.

Entries are numbered inside their section: A2, A4, and so on. Other documents cite an entry as
`open_questions.md B4`; inside this file an entry is cited by its id alone. Ids are stable: an id
that is missing is not an entry, and it is never given to another. Each entry stands alone: what
the code does today, why it matters, the options for A and D (with a recommendation where there is
one), what it would take for C, and where it lives in the tree. The limits a user of dnv meets are
also written in plain words, each with its state, in the repository's `doc/human/scope.md`, and
their mechanisms in the design documents of the repository's `doc/llm/`.

## A. Decisions for the owner

Each entry is a choice the code leaves open. The code does what **Today** says until the owner
chooses. An entry marked **Decided** says what the owner chose to keep.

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
  `lab/README.md`; `docs/DECISIONS.md` row 138.

### A4. A freeze by name of a group's only running mirror makes a gate above it fail IO at once

- **Today:** `dnv_mirror_freeze` by name (not by group) of the only running mirror of a lease
  group leaves no mirror of the group RUNNING, so the group's lease flag moves to 2 ("held, not
  serving"), and a gate above it fails an IO bound for the base at once with ANA Inaccessible
  (3/0x02). With the flag left at 0, the IO would reach the frozen mirror and fail there with
  Internal Device Error (0/0x06 at the gate), and the gate would hold it on error until the hold's
  deadline failed it (3/0x02 by default), or, with hold-on-error off, pass 0/0x06 up. A freeze by
  group sets the flag to 1 (lost). The agents and the lab freeze only by group, and the mirror
  harness's freezes by name have no gate above them: nothing in the tree depends on the 0/0x06
  answer.
- **Why it matters:** a caller that freezes one mirror by name and expects the gate to hold IO on
  the mirror's error sees an immediate ANA Inaccessible instead.
- **Options:**
  - Accept the 3/0x02 answer (the code today).
  - Keep the 0/0x06 answer for a freeze by name, a change of the flag rule of
    `mirror/docs/DESIGN_ISSUES.md` 20.
- **Where:** `mirror/module/dnv_mirror_lease.c`; `mirror/module/include/dnv_mirror.h`
  (`DNV_MIRROR_LEASE_*`); `gate/design/DESIGN.md` 4; `mirror/docs/DESIGN_ISSUES.md` 20;
  `docs/DECISIONS.md` row 139.

### A5. Part 1n of the hazard case `x_stale_read` rests on timing

- **Today:** part 1n is the negative run of the hazard case: after an unclean takeover with the
  old primary alive, the new primary is given the lab's default lease of 4 s and a margin of 1 ms
  (`hazard.negative_timers`; the CN agent refuses a margin of zero), so it opens about 4 s after
  its receipt of the confirmations while the old primary may still answer, and the part holds only
  if the check reports the stale read. Parts 1 and 1n make
  their pool with a lease of 15 s (`hazard.part_lease_ms`, `LONG_LEASE_MS`). The old primary's
  gates serve until its lease's expiry, the send of its last successful leg IO plus that lease
  (`mirror/docs/DESIGN_ISSUES.md` 23; its flag is set at a lease check after that); idle legs are
  probed every quarter lease, so the expiry can come as early as about 11.25 s after the fence. A
  new primary whose bring-up and write take longer shows no stale read, and the part fails; its
  record shows why (the write's completion against the old primary's last zeros). On the 2-vCPU
  machine of `perf/layouts/tiny-2cpu.json`, with agent code of the lab's own whose new primary
  opened at once, the write landed about 2.8 s after the fault, and the old primary answered
  zeros until about 11.5 to 14.3 s (`docs/MEASURED_VALUES.md` 2.3). A Go agent's new primary
  waits its 4 s and 1 ms from its receipt of the confirmations before it opens, which by that
  arithmetic still puts the write several seconds before the old primary's last zeros; no run on the Go agents on that machine shows it
  (C1).
- **Why it matters:** on a slower machine the part, and with it the kit's matrix `failover`, can
  fail although the stack behaves as designed.
- **Options:**
  - Keep the 15 s lease for part 1n.
  - Give part 1n a longer lease.
- **Where:** `lab/dnvlab/hazard.py` (`part_lease_ms`, `LONG_LEASE_MS`, `run_part`);
  `perf/dnvperf/extended.py`; `perf/README.md` working choice 82; `docs/DECISIONS.md` row 142.

### A6. Two leg-operation checks have little headroom at the 2 s leg deadline

- **Today:**
  1. `lab.data_leg_replace` (a) checks that a replace answers while a metadata write is held:
     delay bdevs under the metadata legs hold every metadata write for the pool's leg deadline
     less 0.5 s (`flows_m6.p40_hold_us`, `P40_BELOW_US`), 1.5 s at the 2 s deadline. Whether the
     replace answered before the held write completed (the "sharp" answer) is recorded, not
     asserted; with the shorter hold it is less likely to be seen.
  2. `lab.leg_deadline` (c) checks that a cut of every leg shorter than the leg deadline fails no
     leg: every leg of both mirrors is cut for 1.0 s, and the longest pause must stay below the
     leg deadline. Loopback TCP retransmits at 0.2, 0.6 and 1.4 s, so a 1 s cut stalls about
     1.5 s (1.51 s measured at a 3 s deadline), about 0.5 s below the 2 s deadline. A cut that
     missed the 1.4 s retransmit would stall about 3 s and fail the legs.
  On the lane (debug stage) at the 2 s deadline: `lab.data_leg_replace` (a) gives the sharp
  answer (the replace answered while a write was still held), and `lab.leg_deadline` (c)'s longest
  pause is 1,506 ms, about 0.5 s under the deadline.
- **Why it matters:** the second check can fail on timing alone; the first shows less than it is
  meant to: a replace that answers while a write is held is seen only when the timing allows it.
- **Options:**
  - Assert the sharp answer of the first.
  - Give these cases' pool a longer leg deadline.
  - Keep both as they are.
- **Where:** `lab/dnvlab/flows_m6.py` (`p40_hold_us`, `_ldl_c`); `docs/DECISIONS.md` row 140.

### A8. The failover cases' pause guard does not grow with the slice count

- **Today:** each failover case asserts that the hosts' pause stays within its guard
  (`failover.pause_guard_s`, `flows_m5.pause_guard`): the kernel host's IO timeout (30 s on the
  lane, Linux's `nvme_core.io_timeout` default) plus the time the case itself holds the failover.
  The guard is the same at one slice and at four. Measured on the lane (debug stage, a 4 s lease):
  `lab.takeover` (d)'s two moved pools paused the host process 10.7 to 11.6 s, at one slice and at
  four, against the 30 s guard; `lab.deposed_primary` (b)'s hosts paused 36.0 s (the host
  process) and 55.2 s (the kernel host) at one slice against a guard of 77.9 s, and 91.1 s and
  173.5 s at four slices against 195.8 s, most of it the case's own hold while it reads and hashes
  every leg (about 25 s at one slice, 78 s at four).
- **Why it matters:** with more slices or pools a correct run can reach the guard; a guard that
  stretches would also let a slower failover pass.
- **Options:**
  - Stretch the guard with the slice count.
  - Keep it fixed.
- **Where:** `lab/dnvlab/failover.py` (`budget`, `pause_guard_s`, `pause_problems`);
  `lab/dnvlab/flows_m5.py` (`pause_guard`).

### A10. The kit waits a fixed 60 s for a store an earlier case left on a drive

- **Today:** the agents wait for a store load as long as its metadata needs, at least 60 s plus
  1 ms per metadata page (the repository's `common/bounds.go`, `StoreLoadTimeout`;
  `docs/DECISIONS.md` row 64): the DN agent for its disk's store, the CN agent for a slice's. The
  kit's load of a store that an earlier case left on a drive, before a DN's first converge
  (`perf/dnvperf/stacks/common.py`, `clear_stale_store` and `clear_store_on`), goes over the lab's
  client with its fixed 60 s timeout. A DN agent's own store has few metadata pages, sized for its
  sides, but a store that a stock stack of the kit made keeps SPDK's default ratio, one metadata
  page per cluster: on a 3.75 TB drive hundreds of thousands to millions of pages. At the serial
  scan's 0.11 to 0.14 ms a page (measured on the AWS machine) the dirty load of such a store takes
  minutes; a load through the fork takes the batched scan, which is faster, but no dirty load of a
  store that size has been measured.
- **Why it matters:** a dirty store needs a process that died with its store loaded (a crash, an
  interrupted run). After such an end on a real drive, the kit's load at the next case's bring-up
  can end in a TimeoutError that fails the bring-up.
- **Options:**
  - Give the kit's load the agents' rule (60 s plus 1 ms per page).
  - Keep 60 s.
- **Where:** `perf/dnvperf/stacks/common.py` (`clear_stale_store`, `clear_store_on`);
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

- **Decided:** kept as a known limit. The change it would take is below.
- **Today:** before the CN agent removes a leg whose re-add the mirror refused because another
  lineage wrote it (-ESTALE) and adds it again with `wipe`, it reads the leg's superblock
  (`dnv_mirror_read_superblock`); a forced-start record that no lineage confirmation of the group
  names holds the leg, and so does a superblock that cannot be read (one slot that cannot be read
  counts so, since it may hold the leg's newest superblock): a pending row with the reason
  `LINEAGE_HELD`, the leg listed in the primary's report as held, nothing written. A hold for a
  record lasts until a person confirms the wipe of that leg with that record (the gateway's
  `ConfirmLegWipe`); a hold for an unreadable superblock has no record to confirm, and the gateway
  refuses a confirmation that names no forced start, so it lasts until a later pass reads the
  superblock or an operator takes the leg out of the group (`agent/cnagent/mirrors.go`,
  `lineageHold`; `docs/DECISIONS.md` row 90). The worker never repairs a held leg. The mirror copies a forced-start record into every later superblock it writes, those
  of legs added with `wipe` included (`sbw_derive()` in `mirror/module/dnv_mirror_owner.c`). So the
  rule is too broad: after any forced start of a group, every later -ESTALE re-add of a leg of
  that group waits for a person. It is also too narrow: a leg that another forced start wrote,
  back after the pool took a newer term while it was away, holds a key older than the mirror's
  durable one, so the mirror does not refuse its re-add (`mop_probed()` in
  `mirror/module/dnv_mirror_fill.c`); it runs a full compare and overwrites that lineage's writes,
  and no one is asked. An ordinary start does not bring that about: the group keeps the term of
  its last forced start that acted, and a start whose given legs are all older than it is refused
  (`min_term`, `mirror/design/DESIGN.md` 7.2 step 3a), so the pool never runs from the legs that
  forced start left out. It takes a second forced start, or a floor that was never recorded: the
  floor is written only after one report of the primary that ran the forced start, and when that
  node is lost before, a later primary holds none. A leg refused for another reason that the
  agent answers by a remove and an add (no usable superblock, removed from the mirror, no member
  of it) is wiped without its superblock being read; one of a newer major version is not wiped
  (an error row). What tells a foreign leg is a record that differs from the mirror's own,
  which `dnv_mirror_get` does not report (only `forced`, a boolean).
- **Why it matters:** the rule holds legs it need not hold, each keeping its group a copy short
  until a person acts, with no bound for a leg whose superblock stays unreadable, and lets through a leg of another lineage whose writes are then lost
  without a confirmation.
- **What a change would take:** the mirror reports its own record and refuses a leg that holds
  another, whatever the key order: a change of the mirror's design, through
  `mirror/docs/DESIGN_ISSUES.md`; then the agent holds a leg by that refusal.
- **Where:** `agent/cnagent/mirrors.go` (`lineageHold`); `mirror/module/dnv_mirror_owner.c`
  (`sbw_derive()`); `mirror/module/dnv_mirror_fill.c` (`mop_probed()`); `docs/DECISIONS.md` rows
  90 and 157; `lab.md_forced_start` and `lab.data_forced_start` (c).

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

- **Decided:** kept as a known limit. The change it would take is below.
- **Today:** `dnv_mirror_replace_leg` and `dnv_mirror_add_leg` with `wipe` wipe a bdev whose
  superblock says it is an out, detached member of the same mirror (`mop_probed()` in
  `mirror/module/dnv_mirror_fill.c`; `find_attached_by_name()` skips detached legs). The member's
  slot then stays out with no device for good. Without `wipe`, the refusal says "pass wipe to
  overwrite it". No data is lost: the slot was out. The CN agent does not reach it: it re-adds a
  member, and it replaces onto a new side, although it passes `wipe` on every create, add and
  replace (`docs/DECISIONS.md` row 133).
- **Why it matters:** an agent or a person that replaces or adds onto such a bdev turns a member
  that could come back into a slot that never can.
- **What a change would take:** refuse it even with `wipe` when the superblock is this mirror's and
  names a member slot: a change of the mirror's design.
- **Where:** `mirror/module/dnv_mirror_fill.c` (`mop_probed()`, `find_attached_by_name()`);
  `mirror/docs/DESIGN_ISSUES.md` 22; `fill_ut`'s `t_replace_wipe`; `docs/DECISIONS.md` rows 84,
  133 and 157.

### A15. Posting the upstream drafts

- **Today:** `docs/upstream/` holds 26 drafts for SPDK's issue tracker, each but drafts 25 and 26
  checked against upstream master as read on 2026-12-16, the data-integrity defects first (drafts 1
  to 6).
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
- **Where:** `docs/upstream/README.md` and drafts 01 to 26; `docs/DECISIONS.md` rows 78 and 116;
  the drafts' gaps: C14.

### A16. Two AWS runs

- **Today:** the AWS figures in `docs/MEASURED_VALUES.md` come from one machine
  (`perf/layouts/aws-stage-a.json`) with a 10 s lease waited at every failover, metadata ratio 100
  and the serial scan: a planned handover of 13.5 s and a takeover of 70.8 s. The settings the lab
  and the kit run with (a 4 s lease, a 2 s leg deadline, the wait skipped on evidence, ratio 10,
  the batched scan) have run on the Go agents only on the lane, and with agent code of the lab's
  own, in Python, on a 2-vCPU machine; a failover's
  pause on real hardware with them is arithmetic from the measured phases (C1). `x_resync` has no
  figure with these settings. The kit and the lab bring a whole stack up on one machine described
  by a machine layout; placing one role per machine, with faults on each machine's interfaces, is
  not built (C3).
- **Why it matters:** each run answers what the lane and one box cannot:
  1. **A short session on one machine**, `x_failover`, `x_resync` and `x_unclean` on the measured
     layout: the failover pause and the dirty-load time on real drives with the settings in force.
  2. **A run on several machines** (a host, two CNs and three DNs, each an i4i.2xlarge, in one
     placement group; two sessions: bring-up with a first reading of each question, then the
     measurements):
     - whether socket zero copy, off in every `dnv_tgt` (a start-up option of its role's config),
       could be on across a real NIC: a dirty load and queue-depth-1 reads, zero copy on and off
       (on the lane's own loopback addresses zero copy stalled each queue-depth-1 read about 44 ms);
     - the connections, memory and poller CPU on a CN, and the takeover time, as pools are added
       (B31);
     - failure detection over a real network: SPDK's initiator acts on no missed keep-alive, and the
       CN agent resets a silent clone source's connections with `ss -K` after its hydrate call's
       10 s (`agent/cnagent/clones.go`, `hydrateCallTimeout`), as the lab resets its own host
       process's; the cuts of `lab.host_cut`, `lab.takeover` (d), `lab.clone_source` (c) and
       `campaign.dn_cut`, with drops on real interfaces;
     - a host on a 7.4 kernel, if an image with one exists (C4);
     - the failover pauses with the DNs on other machines.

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

What the data plane, or the stock SPDK it builds on, does wrong or does not cover, and why it is
left as it is: the stock SPDK defects the fork keeps first (B1 to B8, each with its report in
[docs/upstream/](docs/upstream/README.md), but the failed metadata write of a set external parent
in B4), then the data plane's own limits, its test gaps and its
harmless messages, the limits kept by decision (B28 to B32), two stock SPDK paths that no
module can handle (B33 and B34, with their reports in [docs/upstream/](docs/upstream/README.md),
drafts 24 and 26), and last three defects of the store's code, read and not run, with no report
(B35 to B37).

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
  no longer loads after an unclean shutdown. The CN agent marks a store suspect after a failed
  snapshot, clone or delete and runs no other of them on it until it loads the store again
  (`agent/cnagent/snapshots.go`, `storeSuspect`), which keeps a failure from spreading, not the
  first one from doing harm. The consistency campaign's scenario `md_error` (one failed metadata
  write at a snapshot, a clone, a merge and an allocation) does not reach these windows. They stay
  unfixed; one that a test reproduces is fixed in the fork (decision row 18).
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
  that fails IO, such as a lost NVMe-oF path: the base's unregister then never completes. What
  such a creation leaves on the base depends on how far it came. Failed before its last write, it
  leaves a super block that names no super blob or a super blob without its uuid, which reads as
  no valid store (fork change 69), so an agent creates the store again; failed after it (the super
  blob's close, or a metadata sync that wrote and then reported an error), it leaves a whole
  store, which loads. Either way no store is served in that process (the claim of a store made
  over the base, and every later load, are refused with -EPERM), and the next process, or the
  next primary, loads it.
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
- **Why it matters:** a heap overflow on every cluster allocation through that channel. The agents
  make every store with 4 KiB md pages and nothing passes `-s`, so it is not reached; with a larger
  md page the hydrate of a clone, which runs on the metadata thread, would reach it.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`bs_alloc()`, `bs_parse_super()`);
  [docs/upstream/02-blob-md-channel-page-buffers.md](docs/upstream/02-blob-md-channel-page-buffers.md);
  `docs/DECISIONS.md` row 77.

### B4. Five more stock lib/blob defects; dnv's flows reach one, through a clone's set parent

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
  flows call neither inflate, decouple, set parent nor shallow copy. They call set external parent
  (`bdev_lvol_set_parent_bdev`) once per lvol, to make a created, empty volume an esnap clone of a
  clone's source (the repository's `doc/llm/cnagent.md` CN14), with every gate that reads the
  volume suspended for the call: the split op (the third item) meets that swap, in which the
  blob's back device is NULL for a moment, only through a host's unmap or Write Zeroes across a
  cluster's edge that a suspend ending at its deadline during the call lets through, and it then
  ends the process. The same call has a stock defect outside this list: when the metadata write
  after the swap fails, `lvol_set_external_parent_cb()` destroys the device the blob now reads
  through, so its next read of an unallocated cluster, or the lvol's close, uses freed memory. A
  degraded lvol has no bdev and so no host IO when its external snapshot comes
  back; a snapshot of a volume that still hydrates waits for the clone's detach (decision row
  72); the agent detaches an external parent only while every gate that can read the lvol is
  suspended (decision row 71); the fork's lvol hydrate gives its channel back with
  `spdk_put_io_channel()` (fork change 52). A change that adds one of those operations, or a direct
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
  is dirty. A `dnv_tgt` stops by its unit's SIGTERM with its stores loaded, and its shutdown
  unloads them: no agent unloads a store first, since an agent never stops its `dnv_tgt` (decision
  row 83 names that way out). A stop that meets a delete in flight, of a side's lvol on a DN or a
  volume's on a CN, or a create whose alias fails, reaches these paths. A CN-role process is
  stopped after its primaries are handed over, when it holds no store.
- **Where:** `blobstore/spdk/module/bdev/lvol/vbdev_lvol.c`; fork changes 47, 48 and 49;
  [docs/upstream/14-bdev-lvol-shutdown-unregister.md](docs/upstream/14-bdev-lvol-shutdown-unregister.md);
  `docs/DECISIONS.md` row 83.

### B7. SPDK's error bdev writes its corrupted copy at byte 0

- **Today:** in SPDK v26.09 the error bdev's `corrupt_data` on a write does not flip a byte of
  that write: it writes the corrupted copy at byte 0 of the bdev it wraps
  (`spdk-26.09/module/bdev/error/vbdev_error.c`, `vbdev_error_submit_request()`), and completes a
  failed copy with status 0. Under a mirror leg the leg misses the write (its blocks keep their old
  bytes) and its superblock slot A gets the corrupted copy. `lab.scrub` part (b) keeps the
  injection (one leg still differs from the others in one region) and checks both effects: slot A
  holds no valid superblock (for a host write, exactly the host's block with the byte flipped),
  the leg's newest superblock is still the mirror's, and after the repair every leg holds the
  other legs' copy. The error bdev, a test tool that only the test build of `dnv_tgt` holds, is not
  changed.
- **Why it matters:** a test that uses `corrupt_data` to make one copy differ gets a missed write
  and a damaged superblock slot, not a flipped byte; a test that checks only one effect can pass
  for the wrong reason.
- **Where:** `lab.scrub` (`lab/dnvlab/flows_m6.py`);
  [docs/upstream/06-bdev-error-corrupt-data-write-offset.md](docs/upstream/06-bdev-error-corrupt-data-write-offset.md).

### B8. `bdev_nvme` reads "enabled" during a reconnect, and the leg step can re-add too early

- **Today:** the CN agent's leg step re-adds an out leg once `bdev_nvme_get_controllers` lists its
  controller with a path in state `enabled` (`agent/cnagent/legs.go`, `ctrlrEnabled`;
  `agent/cnagent/mirrors.go`). After a failed reset, SPDK v26.09's `bdev_nvme` clears `resetting`
  and starts an asynchronous disconnect, which clears the controller's failed flag, before it sets
  `reconnect_is_delayed`: in that moment the state reads `enabled` (SPDK's master reports the
  window as `reconnect_is_delayed`). A probe that lands there re-adds the leg; the re-add's fill
  fails at its first write and the leg goes out again with its missed map; the next leg steps read
  the controller reconnecting and wait; a later one, after the reset succeeds, re-adds it, with
  the data intact. The lab's fill check measures a fill started again from its last start and
  holds each earlier start to what it missed. The probe stays as designed (decision row 94).
- **Why it matters:** a misread costs one failed fill and its error lines, and no time: a member
  leg is re-added at the first pass that reads the controller enabled, as it would have been; a
  joining leg is removed at that pass and added at the next. The misread adds a remove and an add
  whose fill fails or which is refused. A steadier sign (`enabled` on two reads a pass apart)
  would delay every re-add. `lab.leg_deadline` part (e) can meet the window.
- **Where:** `agent/cnagent/legs.go`, `agent/cnagent/mirrors.go`;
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

### B16. Limits of clone and transfer

- **Today:**
  - A failover of the source pool in mid-clone is shown by a planned handover of the source pool
    (`lab.clone_source` (b)), not by a kill of its primary; `lab.clone_takeover` and the
    campaign's `clone_kill` kill the destination's primary.
  - A new primary's hydrator may start before its term's lease wait ends (the CN agent's serve
    step), as the store's dirty load also writes before it; the DN fence protects both, and the
    lease wait gates only the host-visible serving.
  - A clone whose source was missing when its store loaded opens degraded: it is no base until the
    source is back and its store is loaded again, it does not hydrate, and its detach is refused
    (decision row 135).
  - During a clone, a host discard of a cluster not copied yet frees nothing and is not
    remembered: the hydration copies the cluster later, and it reads the source's bytes.
- **Why it matters:** a kill of the source pool's primary in mid-clone is covered only through the
  path a planned handover takes; a degraded clone waits for its source.
- **Where:** `agent/cnagent/clones.go`; `lab/dnvlab/flows_m10.py` (`clone_source`,
  `clone_takeover`); `lab/dnvlab/campaign.py` (`clone_kill`); `docs/DECISIONS.md` row 135.

### B17. No keep-alive probe of a clone's source while no hydrate call runs

- **Today:** SPDK's initiator acts on no missed keep-alive and a clone source sets no command
  timeout, so the CN agent's hydrate call is the keep-alive probe of a clone's source: while a
  hydrate call runs (the lvol's allocated clusters answer busy) and the source bdev completes no
  read for `hydrateCallTimeout` (10 s, SPDK's keep-alive timeout), the agent aborts its own
  `dnv_tgt`'s connections to every path of the source (`source_reset`, with `ss -K`); with reads
  completed it records `source_slow` and resets nothing. No probe runs while no hydrate call
  does: the hydration held, the level `NO_CLONE` or below, has-data clusters not known yet, or
  nothing left to copy.
- **Why it matters:** a source that goes silent while no call runs is noticed only at the next
  hydrate call; until then nothing resets its connections. Any other SPDK-based reader of a dnv
  namespace has no answer to a silent path at all.
- **Where:** `agent/cnagent/clones.go` (`hydrateCallTimeout`, the clone source's reset);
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
  3 s leg deadline and the serial scan at metadata ratio 100, not with the settings in force (a
  4 s lease, a 2 s leg deadline, the batched scan, ratio 10).
- **Why it matters:** no figure includes the cost of a real network; a difference smaller than the
  unknown run-to-run spread cannot be read; failover and dirty-load times at the settings in force
  are not measured on that hardware.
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
    `run_dir` fields of `summary.json` stay absolute (`<DNV_VM_DIR>/runs/...` on the test
    machine). The harness's README says so, but the docstring of `display_path` in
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

### B28. A mirror keeps no durable record of its writes in flight

- **Decided:** not built (a durable activity log in the mirror).
- **Today:** a mirror keeps no durable record of the regions its writes in flight touch: a missed
  map lives in memory, and only an orderly stop saves the maps (`mirror/design/DESIGN.md` 3.4 and
  10; `mirror/design/DECISIONS.md` Q8). A start after an unclean stop, every crash takeover's
  among them, therefore resyncs: it compares every region of every healthy leg, narrowed by the
  agent's token 0 to the regions that hold a used cluster of the store (every region of the
  metadata mirror), writes the source's data where the legs differ, and equalizes a region before
  its first read there (`mirror/design/DESIGN.md` section 8). The pool serves meanwhile, its reads
  of a region not yet compared waiting for that region's compare.
- **Why it matters:** after every crash the pool reads slower until the resync ends, and the
  resync reads every leg of every region that holds data: hours on a large pool, at the mirror's
  rate. A crash during it starts it over.
- **What a change would take:** a durable write-intent record in the mirror, written before a
  write reaches a region that the record does not hold dirty yet and cleared lazily, so that a
  start after a crash compares only the regions it names: a change of the mirror's design
  (superblock area, the write path, the start rule), through `mirror/docs/DESIGN_ISSUES.md`.
- **Where:** `mirror/design/DESIGN.md` sections 3.4, 8 and 10; `mirror/design/REQUIREMENTS.md`
  section 6; `mirror/design/DECISIONS.md` Q8; `docs/DECISIONS.md` row 157; the agents' token 0
  (`agent/cnagent/store.go`, `dataBitmaps`).

### B29. No repair in place: a leg's IO error takes the whole leg out, and a scrub repairs nothing

- **Decided:** not built (a repair of a read error in place, and a repair of what a scrub finds).
- **Today:** the mirror fails a leg at any read or write error while another leg of the group is
  healthy, never its last healthy leg, and repairs nothing in place (`mirror/design/DESIGN.md` 9.1,
  5.2): the group runs a copy short, the region set in the leg's missed
  map, until the CN agent re-adds the leg once its controller reads reachable, which copies the
  regions the leg missed, the failed one among them; a leg whose errors go on is replaced by the
  worker's leg repair, a full copy onto a new leg. A group whose last healthy leg has a block it
  cannot read gets no second copy back. A fill copies whole regions and stops at the first one it
  cannot read; the mirror keeps no list of bad blocks and skips none. The primary tries again after
  1 minute, then with doubled waits up to 1 hour, and the status read names the leg and the region
  (the mirror's `fill_stop`, `mirror/design/DESIGN.md` 9.3 and 13). A scrub (`dnv_mirror_scrub`, started by the CN
  agent at the worker's request) counts and records the regions whose legs differ and changes
  none: the mirror's `repair` action, which equalizes listed regions from the resync source, is
  called by no agent, and nothing decides which copy of a mismatching region is right. The count
  includes regions whose legs differ only in space the store never wrote, which nothing makes
  equal across the legs, so a count above zero is no sign of damage by itself.
- **Why it matters:** one bad block of a leg costs the group a copy until the re-add ends, or a
  full copy of the leg when it keeps failing; a mismatch the scrub finds stays until a person acts.
- **What a change would take:** a read error answered by a read from another leg and a rewrite of
  the bad block, with the leg kept in; for the scrub, a rule that says which copy is right (the
  resync source, as the mirror's `repair` takes) and a worker step that asks for it.
- **Where:** `mirror/design/DESIGN.md` sections 9.1 and 12; `mirror/module/dnv_mirror_fill.c`;
  `agent/cnagent/mirrors.go` (the leg step and the scrub); `docs/DECISIONS.md` row 157; `lab.scrub`,
  `lab.dn_disk_error`.

### B30. Nothing checks the drives' 4 KiB write and the hosts against their requirements

- **Decided:** not built (an acceptance check of a drive's atomic write and Write Zeroes, and a
  check of a host); the requirements are published. The node check reads a drive's volatile
  write cache.
- **Today:** dnv's promise rests on the DN drives and on the hosts, and only the drives' volatile
  write cache is checked:
  - **Drives.** A volume reports no volatile write cache, so a host sends no flush and none passes
    the stack (decision row 2): an acknowledged write is durable only where every drive under the
    group's legs completes a write once it is on stable media, and writes a 4 KiB block whole at a
    power cut, which the mirror's superblocks and the stores' metadata rely on. Zero-on-allocate
    sends Write Zeroes, which on a drive without a native one become writes of zeros (first
    writes ran up to ten times slower on the AWS drives, which lack it). The DN agent checks the
    disk's block size (4096, or 512 under `dnv_blk4k`), and logs a volatile write cache without
    refusing the drive. The node check (`dnv-agent check dn`) reads the write cache as the kernel
    reports it for a block device and as the controller reports it for an NVMe drive
    (`dnv_tgt_probe_bdev`'s `write_cache`), and fails a drive that reports one unless it is run
    with `--ignore-write-cache`; a drive that reports wrongly is not seen, and an `aio` disk given
    as a file carries no check of the device under it. Nothing checks the 4 KiB write or Write
    Zeroes.
  - **Hosts.** A host is a Linux NVMe/TCP initiator with native multipath and an IO timeout of at
    least 30 s, the kernel's default (the timer rule: the lease plus the gate's hold, and the
    gate's age cap, stay below it; decision row 27), and dnv sets nothing on it. While every path
    of a namespace is ANA Inaccessible and its controllers are live — a takeover whose old primary
    still answers, from its lease's end to the new primary's optimize; the levels `NO_STORE` down
    to `NO_SIDE`; a single path to a deposed primary — Linux 7.0 and 7.3 queue the IO without
    limit, mainline at 7.4-rc5 (read on 2026-12-04) fails it at once (C4), and an SPDK-based host
    fails it once every path has been inaccessible for the target's ANA transition time, 10 s
    (`ANA_TRANSITION_TIME_IN_SEC`, `spdk-26.09/lib/nvmf/ctrlr.c:35`, a constant). A planned
    handover holds, then flips, so a host that keeps its path to the old primary sees no moment
    with every path inaccessible; a host that follows the discovery log does, from its drop of
    that path until the new primary serves.
- **Why it matters:** a drive with a volatile cache loses acknowledged writes at a power cut, on
  every leg at once when the legs' machines lose power together, and is taken by the agent with a
  warning alone; a torn 4 KiB block can damage a superblock or the store's metadata; a host
  outside the requirements fails IO that dnv holds. The last two are taken with no warning.
- **What a change would take:** for `pcie` drives, a check of the drive's identify data (the
  atomic write unit, Write Zeroes support), refusing or reporting a drive outside the
  requirements; for hosts, a dnv component on each host, which dnv does not have.
- **Where:** `docs/DECISIONS.md` rows 2, 27, 52, 99 and 100; `agent/dnagent` (the disk's block
  size, the write cache record); `agent/nodecheck` (the disk write cache row);
  `mirror/design/CONTRACTS.md`; `lab/dnvlab/failover.py` (`timer_problems`,
  `IO_TIMEOUT_MS`); `lab/dnvlab/hostcheck.py` (`anatt_explains`).

### B31. One subsystem per leg, store metadata on one thread, and a scale no run measures

- **Decided:** one NVMe-oF subsystem per leg and one leg controller per leg stay; a subsystem per
  pool and DN, and a store's metadata over several threads, are not built.
- **Today:** on a DN each leg is a subsystem of its own with one namespace, whose allowed list
  holds the host NQN of the pool's current term (decision row 17); on the primary CN each leg is a
  `bdev_nvme` controller of its own, attached with that host NQN. A controller has an admin queue
  and one IO queue per SPDK thread that does IO on it, each a TCP connection: a leg controller of
  a CN of C cores takes C + 3 IO queues (each core's poll group, the app thread, which loads the
  slice stores, and the mirror's two owner threads), within the DN's cap of 32 IO queues per
  controller, and a clone's source controller C + 1, within the CN's cap of 8 (the transport
  options of the roles' start-up configs, the repository's `deploy/dnv/dnv-tgt-dn.json` and
  `dnv-tgt-cn.json`), so a CN's mask holds at most 7 cores, which the CN's node check holds it to
  (`deploy/dnv/dnv-tgt-cn.env` works the bound out). Each queue a target accepts takes hugepage
  memory for its whole queue depth, about 0.65 to 0.9 MiB by SPDK's structure sizes (an estimate,
  not a measurement): at its default memory of 2,048 MiB a DN machine's process serves about 400
  legs to CNs of one core, fewer than the 1,024 one disk may hold (`deploy/dnv/dnv-tgt-dn.env`
  gives the formula). A DN machine's process holds 4,096 subsystems as shipped
  (`nvmf_set_max_subsystems` in its start-up config), shared by every disk of the machine; one of
  them is its discovery subsystem, so they hold 4,095 legs, one short of four disks at 1,024 legs
  each. The agents accept a larger limit and refuse a smaller one, and a larger one costs the
  process memory (`deploy/dnv/dnv-tgt-dn.env`). A CN's process sets no limit and keeps SPDK's
  1,024 subsystems, one of them its discovery subsystem, while a CN may hold 256 cntlrs, each with
  a subsystem on the CN for each of its pool's host subsystems (4 at most) and transfers (4 at
  most); nothing counts them, and a create past the limit is refused (the repository's
  `doc/llm/dataplane.md`, Known limits). SPDK serves 64 JSON-RPC connections per process, and each agent's
  client keeps one connection between calls and opens up to 8 for calls at once (the repository's
  `doc/llm/dataplane.md` DP10, DP11): the DN agents of a machine, one per disk, share its one
  DN-role process, so its disks' agents hold one connection each when idle, and their calls at
  once, the node check and the gather share the rest; a caller past the budget waits for a
  connection to end, and gets no answer when the wait outlasts its call's timeout. A slice store's metadata (its
  load, its lvol and snapshot creates) runs on the app thread of the CN's `dnv_tgt`, so the loads
  of many stores at a whole-node takeover follow one another, though the CN agent converges the
  cntlrs of different pools in parallel. Every healthy idle leg is read as a lease probe every
  quarter lease (`mirror/design/DESIGN.md` 11.1).
- **Why it matters:** these bound a node: a CN's cores by the CN's cap, the legs a DN machine
  serves by its memory, and the disks of a DN machine by its process's subsystems and JSON-RPC
  connections. The CN's memory, its app thread's load and a whole-node takeover's time grow with
  the number of legs, and nothing measures them past a few pools: the largest lab case holds
  three pools of four slices on one CN (`lab.takeover` (d)), and no run holds 8 to 64 pools on a
  CN, or 32 slices with mirrors of two legs or more; the app thread's load with thousands of
  controllers, the cost of the lease probes at many pools, and CPU and hugepages at dnv's limits
  (1,024 sides on a DN, 256 cntlrs on a CN) are not measured.
- **What a change would take:** for the connections, one controller per pair of CN and DN with a
  fence that acts per leg another way (for example namespace masking), whose costs are a fence
  wait with no timeout that stalls every admin command of the subsystem, one reset failing the IO
  of every leg on that DN, and a duplicate-host refusal that acts on every leg of that DN at once;
  for the metadata thread, a store's metadata over several threads; and a count of connections,
  memory, poller CPU and takeover time as pools are added, with the roles on separate machines
  (C3).
- **Where:** `docs/DECISIONS.md` rows 17, 97, 98, 147 and 156; the repository's `deploy/dnv/` (the
  role start-up configs and settings files, with the memory formulas); `agent/cnagent/legs.go` (the
  leg controllers' options), `agent/dnagent`; `mirror/design/DESIGN.md` 11.1;
  `docs/MEASURED_VALUES.md`.

### B32. A replace whose data bitmap is never answered, or whose new leg the wipe guard keeps out, waits for a cancel

- **Today:** the CN agent replaces a leg with no deadline (`dnv_mirror_replace_leg` with
  `deadline_s` 0; `agent/cnagent/mirrors.go`, `replaceDeadlineS`), so that a copy that goes on is
  never dropped and started again from its beginning (`mirror/design/DESIGN.md` 9.6). A new leg's
  fill first asks for the data bitmap in the mirror's status, with a token, and copies nothing
  until it gets it (9.2 step 3). The agent's responder of each running mirror
  (`agent/cnagent/store.go`, `storeResponder`) reads the mirror every second and answers each
  request it has not answered, with every region where it cannot read the concat or the store. A
  request stays unanswered only while the responder's own reads fail: the mirror's status, the
  concat, or the store's used clusters answering an error other than "not found", or not
  answering. Meanwhile the new leg is filling: it takes every write, the old leg stays a member,
  the replace never ends by itself, and the worker waits for it (a repair STARTED, a migration
  COPYING), with no clock, until the reads succeed or an operator cancels the repair or the
  migration, which fails the new leg. A new leg whose IO fails or passes the leg deadline is
  dropped by the mirror as any leg is. Before an add or a replace, the agent's wipe guard
  (`agent/cnagent/mirrors.go`, `wipeGuard`; `docs/DECISIONS.md` row 155) keeps a joining leg out,
  its row pending, while its superblock cannot be read, or while it carries this array's
  superblock naming itself a healthy member: the repair (CREATED) or the migration then waits with
  no clock as well while the leg's side stays healthy, until a later pass reads a superblock the
  guard lets through, the worker ends it for another reason (another leg of the group to repair),
  or an operator cancels.
- **Why it matters:** a repair or a migration can wait without end while the group's data is
  whole and served; only the agent's log (`cn data bitmap`, one warning per new error) or the new
  leg's pending row shows why.
- **Options for a change:** a bound on the wait for the bitmap in the agent, after which it fails
  the new leg; or the fill's request shown as a typed field of the primary's report, so that the
  worker reads it.
- **Where:** `agent/cnagent/mirrors.go` (`replaceDeadlineS`); `agent/cnagent/store.go`
  (`storeResponder`); `mirror/design/DESIGN.md` 9.2 and 9.6; `mirror/docs/DESIGN_ISSUES.md` 24;
  `docs/DECISIONS.md` row 155.

### B33. A failed allocation of SPDK's channel iterator leaves a gate's walk unstarted

- **Today:** every walk of a gate over its channels goes through `spdk_for_each_channel`, which
  allocates its iterator with `calloc` and, when that fails, logs "Unable to allocate iterator",
  asserts and returns without ever calling the walk's completion
  (`spdk-26.09/lib/thread/thread.c:2682-2687`); it returns nothing, so its caller cannot tell. No
  allocation of the gate's own can keep a transition from its end (without memory, R1's list of
  entries and R2's run messages leave the rest of the replay to each channel at R3), but in the
  race in which a drain or a release finds its walk busy
  ([gate/design/DESIGN.md](gate/design/DESIGN.md) section 3). In the release build, where the
  assert is compiled out, a transition whose walk meets this failure never ends: the gate stays
  `suspending`, `resuming` or `releasing`, every later suspend, resume and attach answers -EBUSY,
  its count of running walks never falls back, and a delete or the process's shutdown waits for it
  for good. A hold deadline's fail walk that meets it leaves the gate `active` with its queue held,
  and the gate's own fail walk busy for good: every later hold of that gate fires its deadline
  again, with its log line, at each tick of the gate poller and never fails its queue, so its IO
  waits for a resume or the age cap. A walk outside a transition (a mode, a lease, the options,
  a count) leaves its RPC unanswered. The debug build stops at the assert. The concat's and the
  mirror's walks meet the same.
- **Why it matters:** only when an allocation of the app thread fails, which on a controller node
  means a process out of memory that fails in other places as well; no run brings it about.
- **Options for a change:** a fork change under which `spdk_for_each_channel` calls the completion
  with -ENOMEM, as it does with -ENODEV for a device it does not find
  (`spdk-26.09/lib/thread/thread.c:2697-2704`), the gate then starting the walk again at its
  poller's next tick; or an iterator the caller provides. The report for SPDK is upstream draft
  24.
- **Where:** `spdk-26.09/lib/thread/thread.c` (`spdk_for_each_channel`);
  `gate/module/dnv_gate_io.c` (`dnv_gate_walk_start`); `gate/module/dnv_gate.c`
  (`gate_hold_deadline_fail`); `gate/design/DESIGN.md` sections 3 and 5.4;
  [docs/upstream/24-thread-for-each-channel-iterator-alloc.md](docs/upstream/24-thread-for-each-channel-iterator-alloc.md).

### B34. A host's namespace-change notice holds the thread that polls its controller

- **Today:** SPDK's NVMe host answers a target's Namespace Attribute Changed notice with a Get Log
  Page, or with the changed-namespace list turned off an Identify, that it waits for by polling the
  controller's admin queue on the thread that polls it, until the answer comes or
  `admin_timeout_ms` passes, 30 s by default (`spdk-26.09/lib/nvme/nvme_ctrlr.c:3638` and `:2774`,
  `spdk-26.09/lib/nvme/nvme_internal.h:190`). The fork does not carry lib/nvme (`mk/fork.mk`). A
  controller node reads a clone's source through a bdev_nvme controller of its `dnv_tgt`, so a
  source target that adds or removes a namespace of the source subsystem holds that thread for as
  long as its answer takes; on a node of one core every poller waits with it, the mirrors' lease
  polls and the legs' keep-alives among them. A host of the process's own target is never answered
  there: the repository's CN agent changes no namespace of a subsystem that a controller of its own
  process can read through its own listener, and a transfer subsystem gets its listener only once
  its one namespace stands and goes by its delete, which disconnects every controller before it
  drops the namespace (`spdk-26.09/lib/nvmf/subsystem.c:564-577`), so no dnv transfer sends the
  notice (the repository's `doc/llm/cnagent.md` CN16 and CN17). A clone whose source is
  any other subsystem, another cluster's host-facing subsystem or a target outside dnv, still gets
  it whenever that subsystem's target changes a namespace of it.
- **Why it matters:** a clone source that is no dnv transfer and stops answering right
  after a namespace change, as a target that hangs or one cut off with no reset of the connection,
  stops the destination's node for up to 30 s, and every pool whose primary runs there can lose
  its lease (the CN agent's Known limits).
- **Options for a change:** a fork change to lib/nvme that finishes the notice in the log page's
  completion (`nvme_ctrlr_aer_get_changed_ns_log_cb()`) and makes the identify fallback asynchronous
  (`nvme_ctrlr_identify_active_ns_async()`), which extends the fork beyond lib/blob, lib/lvol and
  the lvol bdev: a new archive, its place in the link order and the symbol audit; or keep it, with
  clones from outside the cluster read from targets that keep answering. The report for SPDK is
  upstream draft 26.
- **Where:** `spdk-26.09/lib/nvme/nvme_ctrlr.c` (`nvme_ctrlr_aer_get_changed_ns_log`,
  `nvme_ctrlr_identify_active_ns`); `mk/fork.mk`; the repository's `agent/cnagent/hostside.go`
  (`nsChange`);
  [docs/upstream/26-nvme-ns-attr-aer-blocks-reactor.md](docs/upstream/26-nvme-ns-attr-aer-blocks-reactor.md).

### B35. A load of a store marked clean takes its three masks as read

- **Today:** a store unloaded clean keeps three masks, of the used metadata pages, the used
  clusters and the used blob ids, and its next load takes them as read. The fork answers -EILSEQ
  for a mask of the wrong type, for a used-page or used-blob-id mask whose length is not the
  super block's `md_len`, and for a used-cluster mask shorter than the store's cluster count; a
  longer used-cluster mask is cut to that count with a warning, as stock SPDK allows after a
  failed grow, and loaded. The masks' bits carry no checksum, and nothing holds them against the
  blobs' own metadata. The
  fork's `force_recover` load option rebuilds the masks from the metadata, as a load after a crash
  does, and no agent passes it (the repository's `agent/tgt/lvol.go`).
- **Why it matters:** a mask damaged between a clean unload and the next load, a bit flipped on
  the disk or written by something else, loads with no error: a used cluster read as free is
  given to a second lvol, which then shares it with its first owner, a used metadata page read as
  free can be given to a second lvol's metadata, and a free cluster read as used is lost until a
  load that rebuilds the masks. In a slice's store it stays inside the pool. A disk node's store
  holds the sides, thick lvols, of every pool with a leg on its disk, and loads clean after each
  orderly stop of its `dnv_tgt`, as the lvol module's fini unloads it; a side made after such a
  load can take clusters or metadata pages of another pool's side.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`bs_load_used_pages_cpl()`,
  `bs_load_used_clusters_cpl()`, `bs_load_used_blobids_cpl()`, the `force_recover` option); the
  repository's `doc/human/scope.md`, section 5.1.

### B36. A discard of a whole cluster frees it without waiting for a write to it in flight

- **Today:** a discard that covers a whole cluster of a thin blob clears the cluster's mapping,
  unmaps its range below the store and releases it (`blob_request_submit_op_single()`, its unmap
  case). The free waits for the unmap and for the write of the extent page, not for a write to the
  cluster that another thread sent before the mapping was cleared: once released, the cluster can
  be claimed, zeroed and written by another volume of the pool, and the late write then lands in
  that volume's cluster. The fork's freeze waits for cluster frees in flight; a free waits for
  nothing. SPDK has the same code.
- **Why it matters:** it needs a host that discards a range it is still writing, as no file
  system does; such a host's late write changes another volume of the same pool, with no error.
  It never crosses a pool.
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`blob_request_submit_op_single()`, the unmap
  of a whole cluster and its free);
  the repository's `doc/human/scope.md`, section 5.1.

### B37. A resize's metadata write can drop a cluster an insert maps

- **Today:** with an extent table, fork change 4 maps a new cluster in memory only once its extent
  page write has completed. A persist of a resized blob that writes the same extent page
  meanwhile (`blob_persist_write_extent_pages()`) writes it without the new cluster, the write
  that lands last stays on disk, and the insert still reports success; stock SPDK maps first, so
  that both writes carry the cluster. Latent: no agent resizes an lvol, a volume or a side.
- **Why it matters:** a cluster a host wrote would read from its parent, or zeros, after the next
  load. It matters the day a volume grow is built (the repository's `doc/human/scope.md`, section
  2).
- **Where:** `blobstore/spdk/lib/blob/blobstore.c` (`blob_persist_write_extent_pages()`, the
  insert of a new cluster); [blobstore/README.md](blobstore/README.md), fork change 4.

## C. Work not done

Runs, tests and features the data plane does not have. Each entry says what it would take.

### C1. The failover times with the settings in force are not measured on real hardware

- **Today:** the lab and the kit run with a lease of 4 s, a leg deadline of 2 s, a lease margin
  of 3 s, the slice stores at metadata ratio 10 and the batched dirty scan (fork changes 61 and
  62), on the Go agents. The kit's failover cases run on the lane (`x_failover`, `x_resync` and
  `x_unclean` in the lane matrix; `x_failover`, `x_unclean` and the hazard case `x_stale_read` in
  the matrix `failover`), where their numbers are discarded. The kit's layout for a 2-vCPU machine
  (`perf/layouts/tiny-2cpu.json`) has not been run on the Go agents: the 2-vCPU figures of
  `docs/MEASURED_VALUES.md` come from runs in which agent code of the lab's own, in Python, drove
  `dnv_tgt`. The failover times measured on real drives were taken with a lease of
  10 s, the serial scan and ratio 100, on one i4i.metal over loopback with the kernel host: a
  planned handover paused the host 13.5 s (12.4 s of it the lease wait) and a takeover after a
  `kill -9` 70.8 s (most of it the dirty load of the store's 528,332 metadata pages)
  (`docs/MEASURED_VALUES.md`). With the settings in force the same phases give, by arithmetic and
  not by a measurement, about 1.1 s for a handover (the new primary's bring-up: its mirrors start
  clean and skip the lease wait) and, for a takeover, the fence and one lease and the margin,
  7 s, with the dirty load of that layout's slice at ratio 10 (53,226 pages, read in chunks)
  expected well inside that wait; a takeover in a deployment adds the worker's detection of the
  unhealthy primary, its demotion hold (3 s at most) and its fence round: about 14 to 18 s in all at the
  default timers when the CN's `dnv_tgt` alone ends, and 16 to 20 s when its machine is down, above
  10 s (`docs/DECISIONS.md` row 140).
  The steady-state cost of the lease's check on each IO is not measured either: by reading the
  code, it adds a read of the clock and a compare with the lease's end at the gate's submit and at
  its completion of each IO.
- **Why it matters:** a failover's pause on real hardware rests on that arithmetic. The lab's and
  the kit's figures leave out the worker's detection (C12): their scripted worker promotes the
  standby right after the fault.
- **What it would take:** `x_failover`, `x_resync` and `x_unclean` with the settings in force on a
  machine with real drives, and the kit's headline cases there for the steady state, against the
  measured table; whether to run it is a decision (A16); the matrix `failover` on the 2-vCPU
  layout, on the Go agents. With the DNs on other machines, the lab and the kit must first place
  one role per machine (C3).
- **Where:** `perf/dnvperf/matrix.py` (the matrices), `perf/dnvperf/extended.py` (the failover
  rows and their checks), `perf/README.md`, `docs/MEASURED_VALUES.md`; `docs/DECISIONS.md` rows
  139 and 140 (the arithmetic).

### C2. What was never measured

- **Today:** the measured figures are in `docs/MEASURED_VALUES.md`: one AWS i4i.metal box (real
  drives, every role a process on the one box, NVMe/TCP over loopback, the release build, a lease
  of 10 s, the serial dirty scan, one run per point), a 2-vCPU VM (a lease of 4 s and the batched
  scan, no real drive, functional runs whose times do not carry over), emulated devices on two
  test VMs, and pass-or-fail results and logged pauses of the WSL2 lane. The design asked for these
  measurements, and none of those setups made them:
  - **Failover and the store on real hardware.**
    - The planned handover, the takeover and the resync after a takeover (`x_resync`) with the 4 s
      lease, the 2 s leg deadline and the batched scan, on real drives (C1); the batched dirty load
      has been timed only on the 2-vCPU VM (0.167 s for 6,140 metadata pages).
    - A whole-node takeover: the dirty load of every slice's store on the one app thread, at 256
      volumes and at the chosen cluster size, metadata ratio and slice size; its total time, the RPC
      latency, and the first-write latency of the healthy pools meanwhile (B31).
    - A block-by-block compare of every leg after the primary is killed under write load, on real
      drives (the AWS resync case equalizes regions and compares nothing; the lane's cases compare).
    - A deposed primary torn down while faults are injected under the store during first writes or
      during a snapshot, with and without a held gate, without one write reaching a leg.
    - A resync with an all-ones bitmap (a full compare): the agent answers a mirror's start with
      the store's used clusters. The kit's kernel stack's bitmap resync: it needs a crash of the
      box.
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
    - What a held busy volume does to the bdev IO pool and the buffer pools of other volumes, also
      while it waits for space (a hold on no-space keeps up to the queue limit of one namespace's
      IO for the gate hold on each try); holds on host kernels other than the lane's and the AWS
      box's 7.0.
    - A takeover seen by a host with the 7.4-rc5 multipath rule (IO fails at once when no path is
      usable; C4).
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
    - The isolation check (a new volume reads no byte another volume wrote) on a disk whose unmap
      leaves the data in place: the lane's disks are image files, whose unmaps punch holes.
    - The fill rate of a volume that grows as it fills (the kit grows no slice).
    - After a metadata write error: what the store does with further IO, partial or slow base
      failures, and the rule that the layer below latches its first error.
    - First writes that cover a whole cluster, and first writes over more than one CN channel.
  - **The node.**
    - Idle and loaded CPU and hugepage memory at dnv's limits (1,024 sides on a DN, 256 cntlrs on a
      CN), with the pool sizes set on purpose (B31).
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
- **Why it matters:** every performance figure rests on one box over loopback with a 10 s lease, a
  3 s leg deadline and the serial scan, and the failover times of the settings in force rest on
  the lane, a 2-vCPU VM and arithmetic. Node sizing, the lease length at scale, a whole-node
  failover time, a host support statement and any crash-consistency claim need the measurements
  above; without a power cut no crash-consistency claim is made.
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

- **Today:** a lab World starts every node (two CNs and three or four DNs, each a `dnv_tgt` with
  its role's start-up config and its Go agents beside it) and the SPDK host process on one
  machine; a case that cuts one node gives each its own loopback address (`--addrs`,
  `lab/dnvlab/world.py`). The kit brings up each stack on one machine described by one
  machine-layout file (`perf/dnvperf/layout.py`). The faults act on that machine's own network:
  nftables drops by address and port, and TCP resets of the machine's own connections with
  `ss -K` (`lab/dnvlab/faults.py`: `reset_kernel_conns`, `reset_process_conns`). NVMe/TCP never
  crosses a real NIC, so no measured figure includes a real network (`docs/MEASURED_VALUES.md`).
  dnv's system suites, outside this folder, also run every node as processes of one machine.
- **Why it matters:** some questions only a run with the roles on separate machines answers:
  whether socket zero copy, off in every `dnv_tgt`, could be on across a real NIC; the connection
  count, memory and poller CPU on a CN as pools are added, with a host NQN per pool and term (B31);
  failure detection over a real network, where SPDK's initiator acts on no missed keep-alive and
  the lab stands in for a broken path by resetting its own host process's sockets (B17); and the
  failover times with the DNs on other machines (C1).
- **What it would take:** a layout that places each role on a machine of its own (a host, two
  CNs, three DNs), the lab's World and the kit's stacks started across those machines, and faults
  on each machine's real interfaces: drops on real interfaces for the cuts of `lab.host_cut`,
  `lab.takeover` (d), `lab.clone_source` (c) and `campaign.dn_cut`. Whether to run it is a
  decision (A16).
- **Where:** `perf/dnvperf/layout.py`, `perf/README.md` ("The machine layout"),
  `lab/dnvlab/world.py`, `lab/dnvlab/faults.py`, `lab/README.md`, `perf/aws/README.md`.

### C4. No host on a Linux 7.4 kernel is tested

- **Today:** when every path of a namespace is ANA Inaccessible and its controllers are live,
  Linux 7.0 queues the IO without limit, and Linux 7.3 has the same rule; mainline at 7.4-rc5,
  read on 2026-12-04, fails the IO at once. Which release first carries the new rule is not
  known. A takeover whose old primary still answers produces that state from the old primary's
  lease end until the new primary's listener is optimized, and so do the levels `NO_STORE` down
  to `NO_SIDE` and a single path to a deposed primary (B30); a planned handover does not for a host
  that keeps its path to the old primary: the old primary holds its hosts' IO with its listener
  optimized, and turns it inaccessible only once the new primary serves. A host that follows the
  discovery log is in that state from its drop of that path, soon after the disable, until the new
  primary serves, so the test on a 7.4 host covers a planned handover seen through a discovery
  client too. The lab requires the kernel host to fail no IO through a planned handover
  (`lab.planned_handover`) and through a takeover (`lab.takeover`). The host kernels tested are the
  lane's and the AWS box's (7.0.0-1021-aws).
- **Why it matters:** on a host with the 7.4-rc5 rule a takeover, and a pool held at a teardown
  level, fail the host's IO at once instead of pausing it. No statement of supported host kernels
  can be made without the test.
- **What it would take:** one test with a host on a 7.4 kernel, before any support statement: a
  takeover and a planned handover seen by that host (`lab.takeover`, `lab.planned_handover`, or
  `x_failover`). Whether an AWS image with a 7.4 kernel exists is not known. Two remedies are named
  for hosts with the new rule, neither tried: a small target patch so that SPDK can report the ANA
  state "change", or removing the hosts from the cntlr being demoted so that their controllers
  are reconnecting.
- **Where:** `docs/DECISIONS.md` row 100; `lab/dnvlab/flows_m5.py` (`planned_handover`,
  `takeover`); `docs/MEASURED_VALUES.md` (the planned handover seen by a host).

### C5. No real power cut is made

- **Today:** no test cuts power. The kit has no power-cut case (a reboot would end the kit's own
  process); AWS cannot cut a machine's power, and `sysrq-b` only resets it. The nearest test is
  the campaign's scenario `all_kill`: every CN and DN process killed at once, all restarted, the
  same cntlr promoted again, judged by the campaign's oracle (`lab/dnvlab/campaign.py`). A kill of
  every process of a node also stands in for a machine's reboot, in the lab and in dnv's system
  suites.
- **Why it matters:** a process kill loses what the processes held in memory, and everything a
  drive acknowledged stays, and so does what the machine's kernel took (the image files' page
  cache). A power cut also tests the drives' promises that the design rests on: no volatile write
  cache (`docs/DECISIONS.md` row 2) and a 4 KiB write that lands whole or not at all, which nothing
  checks (B30). No power-loss or crash-consistency result is claimed for any drive.
- **What it would take:** owned hardware whose power can be cut under load, then the checks the
  campaign's oracle makes after a kill: the journals (no acknowledged write lost, no read back in
  time), a raw compare of every leg, `bsinspect.py` on the stores' metadata.
- **Where:** `docs/DECISIONS.md` row 107; `lab/dnvlab/campaign.py` (`all_kill`),
  `lab/dnvlab/oracle.py`; `perf/aws/README.md`.

### C6. Faults the consistency campaign does not inject

- **Today:** the campaign (the suite `campaign`, thirteen scenarios in `lab/dnvlab/campaign.py`)
  does not inject: a delay bdev as a fault (it uses one only to time a kill); packet drops between
  a host and a CN; SIGSTOP of a DN; faults during a planned handover or a gate swap; a damaged
  metadata page; the long leg cuts and the soak-like faults; any soak. The lab's cases hold some
  of them outside the campaign: `lab.leg_deadline` delays one DN's side by 1 s (no leg fails) and
  by 5 s (the leg goes out by its deadline), and cuts every leg of both mirrors for 1.0 s (part
  c); `lab.group_cut_long` cuts every leg of every group for 2, 8 and 20 s under a journaled load
  and loses no acknowledged write (its pauses measured); `lab.metadata_damage` damages a slice
  store's super block on every metadata leg after a crash and sees the load refused, nothing made
  over it and the term not served; `campaign.dn_cut` cuts every DN from the primary for one lease
  and 5 s. A hidden snapshot with no clone that `campaign.snapshot_kill` or `campaign.merge_kill`
  finds at the load is recorded with what its `is_snapshot` reads, not asserted (the hidden
  snapshot's collection deletes it by name).
- **Why it matters:** each fault left out has an expected outcome that no case checks:
  - one metadata page other than the super block damaged by hand on the legs of an unloaded store:
    the strict dirty load refuses it and nothing is served (`force_recover` does not load damaged
    metadata either);
  - every leg of one group cut from the primary for 60 s: no acknowledged write lost (the journal)
    and `bsinspect.py` clean after recovery, with a record of what the host saw, the mirror's state
    (it never fails its last healthy leg), the lease loss and the freeze, the gate's hold and
    status, and the time to recover by a takeover with a dirty load;
  - a delay below the check timeout, a small loss and a token bucket on a leg, held for a soak:
    nothing reacts.
- **What it would take:** a scenario per fault in `lab/dnvlab/campaign.py`, judged by the
  campaign's oracle (the journals, a raw compare of every leg, `bsinspect.py`, the cluster
  owners); for the damaged page, a step that overwrites one metadata page on the metadata legs of
  an unloaded store; for the hidden snapshot with no clone, an assertion of what `is_snapshot`
  must read.
- **Where:** `lab/dnvlab/campaign.py`, `lab/dnvlab/oracle.py`, `lab/dnvlab/flows_m6.py`
  (`leg_deadline`), `lab/dnvlab/flows_go.py` (`group_cut_long`, `metadata_damage`).

### C7. The abort of a cross-pool live migration is not run

- **Today:** `lab.live_migration` (`flows_m10.live_migration`) runs a migration of a volume to
  another pool to its end: the destination pool's subsystem under the source's NQN and serial, its
  namespace with the source's nsid, uuid and nguid, cntlid slots disjoint from the source's, one
  head at the kernel host with a path into each pool, and after the source's park and the
  destination's unpark the host's IO through the destination with no host action. The abort has
  no flow and no case: before any host write through the destination, unpark the origin and
  delete the destination's volume, losing nothing.
- **Why it matters:** the abort is the way out of a migration that has to stop, and it is meant
  to lose nothing; nothing checks that.
- **What it would take:** an abort flow in the lab (the origin unparked, the destination's volume
  and namespace deleted) and a case that starts a migration, aborts it before any host write
  through the destination, and checks that the host's journaled load verifies through the origin
  and nothing of the destination is left.
- **Where:** `lab/dnvlab/flows_m10.py` (`live_migration`); `lab/README.md`.

### C8. Checks not run: the F-suite on the release variant, and three store checks

- **Today:**
  - The regression runs the F-suite on the debug stage only (`scripts/regression.sh`:
    `--rounds 1 fsuite`). Its 30 cases of fork changes 43, 45, 54, 67 and 69 have never run on
    the release variant, and no F-suite case has run there with the batched scan (fork changes 61
    and 62).
  - Three checks that no lab case makes: `bsinspect.py` on a new store, the metadata region
    beyond the used pages reading zeros; the negative control of the isolation check of
    `lab.host_io`, run once with zero-on-allocate off, where it must fail; and, after an
    allocation storm and a snapshot, `bsinspect.py` finding every metadata page inside concat
    member 0 and the first data cluster at `md_size / cluster`, with `bdev_get_iostat` showing
    the data mirrors' writes only in their own ranges and the metadata mirror receiving the
    metadata writes.
  - Two checks the lab makes only in part: the discard through the stripe runs at four slices
    only (two slices: not run); the restart of the lab's agents alone and the restart of a CN's
    `dnv_tgt` are covered by other cases (`lab.agent_restart`, `lab.data_plane_restart`), each
    with one pool, not with the three pools of `lab.takeover` (d).
- **Why it matters:** a release build runs with other timing and without the sanitizers' checks;
  the F-suite's dirty-load and hot-remove cases are where the batched scan's timing matters.
  The two `bsinspect.py` checks are the store-level halves of checks whose other halves run
  (`lab.pool_create_delete`, `flows.model_problems`); without the negative control the isolation
  check is not shown to be able to fail.
- **What it would take:** `scripts/vm-run.sh --variant release --rounds 1 fsuite`, and the same
  line in the regression's list; the three checks in `flows.pool_create_delete`, `flows.host_io`
  and a case with an allocation storm and a snapshot, with
  `blobstore/spdk/test/lvol/dnv/bsinspect.py`.
- **Where:** `scripts/regression.sh`, `scripts/vm-run.sh`; `blobstore/README.md` (the F-suite);
  `lab/dnvlab/flows.py`.

### C9. The store's metadata region does not grow

- **Decided:** not built (a growth of a slice store's metadata region).
- **Today:** a slice store's metadata region has a fixed size, set at its creation: `md_size` is
  concat member 0's size, sized at the pool's metadata ratio (10 by default) for the largest
  cluster count the slice may grow to, its `max_data_groups` data groups; growth appends data
  groups only. The worker warns once a store's used metadata pages pass 80 % of its total (the
  reason `MD_PAGES_LOW`) and grows nothing for it. At ratio 10 the region also bounds the
  snapshots a volume can have: in the worst case, in a pool whose slice may grow to 512 GiB
  (53,226 pages), about 408 snapshots of a 64 GiB volume if the snapshots are never written and
  205 if they are written across their range, 50 and 25 for a 512 GiB volume. A dirty load is kept
  short by the batched scan, with the region fixed in size; growable metadata is not taken
  (`docs/DECISIONS.md` rows 15 and 137).
- **Why it matters:** a slice whose metadata pages run out fails every operation that needs a
  page (a snapshot, a volume, a first write into a 512 MiB range of a blob that no extent page
  maps yet) with no space, and the pool needs a new slice.
- **What it would take:** a fork change that lets a store's metadata region grow, and in the
  stack a design that exists in outline only: a reserved virtual metadata range in the concat.
- **Where:** `docs/DECISIONS.md` rows 15, 19 and 137; `lab/dnvlab/sizes.py`; the repository's
  `common/geometry.go` (the metadata size); `agent/cnagent/snapshots.go` (`snapMdPagesNeeded`).

### C12. Not examined: noticing a dead primary, and the wait at a first bring-up or a restart

- **Today:**
  - The lab and the kit promote the standby right after they kill the primary: their scripted
    worker acts at once. dnv's worker notices a dead primary after two check rounds that find it
    unhealthy past its threshold, and holds for its demotion; dnv's system suites measure that
    pause on one machine, and no figure on real hardware includes it.
  - The lease wait is skipped only on evidence (the CN agent's serve step, `skipEvidence`): a
    pool's first bring-up (its mirrors are created, not started), a takeover by a restarted
    primary (its starts are unclean) and a forced start keep the full wait, one lease plus the
    margin, 7 s. Whether a first bring-up or a restarted primary could skip it safely is not
    examined.
- **Why it matters:** the detection time adds to every takeover's pause. The wait delays a new
  pool's first IO, and a restarted primary's return to service, by 7 s.
- **What it would take:** for detection, a measurement of the worker's time to the promotion on
  real machines; for a skip, a rule that proves no earlier primary can still answer, and a part of
  the hazard case for each (`x_stale_read`, `lab/dnvlab/hazard.py`), as part 2 tests the
  handover's skip.
- **Where:** `docs/DECISIONS.md` row 139; `agent/cnagent/serve.go` (`skipEvidence`);
  `lab/dnvlab/hazard.py`.

### C13. A newer SPDK, and the fork's rebase

- **Today:** the fork is SPDK v26.09 with 69 changes on top (`blobstore/README.md`, the change
  table; `scripts/fork-diff.sh` prints the difference), among them six carried upstream reviews
  (Gerrit 29522, 29555, 29556, 29523, 29524 and 29525). v26.09 is not a long-term-support
  release; the fence calls the design relies on arrived in 26.05, so the long-term-support
  release before it, 26.01, lacks them. The facts the design documents cite were read on v26.09,
  and they cite it by file and line (checked by `mirror/design/tools/check_citations.py`).
  SPDK's master, read on 2026-12-16, was 27.01-pre (`docs/upstream/README.md`). dnv stays pinned
  at v26.09; a move to a newer SPDK is a project of its own (`docs/DECISIONS.md` row 101).
- **Why it matters:** the SPDK facts the design rests on are checked for v26.09 only, and fixes of
  the stock defects that land upstream reach dnv only through such a move.
- **What it would take:** the procedure of `blobstore/README.md`, "How to move to a new SPDK
  version": export the fork's changes, import the new release's files pristine, re-apply each
  change (a change upstream made unnecessary is dropped, with a note), pin the version
  (`scripts/bootstrap.sh`, `mk/dnv.mk`), run the unit tests, `make check`, every VM suite and the
  stock baseline; then check again the design documents' SPDK citations and the facts the design
  rests on, the fence calls among them.
- **Where:** `docs/DECISIONS.md` row 101; `blobstore/README.md`; `scripts/fork-diff.sh`,
  `scripts/bootstrap.sh`, `mk/dnv.mk`; `mirror/design/tools/check_citations.py`.

### C14. Gaps in the upstream report drafts

- **Today:** `docs/upstream/` holds 26 ready-to-post drafts of stock SPDK defects, none posted;
  posting is a decision (A15). Gaps:
  - Not drafted: the stock defects that the fork's own changes among 1 to 30 fix (the other four
    of those are carried upstream reviews); whether master still has each is not checked.
  - Not drafted: three stock defects the fork keeps, read from the code and not run: B4's failed
    metadata write after a set external parent, B35 and B36. B37 is a latent defect of fork
    change 4, the carried upstream review 29556, and no comment on that review is drafted.
  - Open reviews on SPDK's Gerrit and existing GitHub issues are not searched for duplicates.
  - Draft 15 (`docs/upstream/15-bdev-nvme-detach-then-stop-assert.md`; A17): its notes hold the
    caught stack, which names the caller (`rpc_bdev_nvme_get_io_paths` arriving after
    `bdev_nvme`'s fini), but its text to post still describes a stop right after a detach; it is
    to be rewritten around the RPC that arrives during the stop, and reproduced on a stock
    `spdk_tgt`, before it is posted.
  - Draft 16 (`docs/upstream/16-bdev-nvme-enabled-during-reconnect.md`:
    `bdev_nvme_get_controllers` reads `enabled` during a delayed reconnect) is not a bug report:
    master reports that window as `reconnect_is_delayed`.
  - Draft 25 (`docs/upstream/25-bdev-nvme-disable-during-reconnect-disconnect.md`) is not checked
    against master and was not run.
  - Draft 26 (`docs/upstream/26-nvme-ns-attr-aer-blocks-reactor.md`) is not checked against
    master, and its reproduction on a stock `spdk_tgt` was not run (the stop was seen in a lab
    case).
- **Why it matters:** A duplicate, or a report without a cause, costs upstream's maintainers time
  and is less likely to be acted on; the stock defects with no draft, those the fork fixes and
  those it keeps, reach nobody upstream without their own reports.
- **What it would take:** drafts for the stock defects fixed by the fork's changes among 1 to 30,
  each checked against master; drafts for B4's set external parent, B35 and B36, each with a
  reproduction on a stock `spdk_tgt`, and a comment on review 29556 for B37; a search of Gerrit
  and GitHub before each post; draft 15's text
  rewritten around the RPC during the stop, with the stack in its notes, and a reproduction with a
  stock `spdk_tgt` and a client polling `bdev_nvme_get_io_paths` while it stops (A17); draft 25
  read against master and reproduced with an enable and a disable sent back to back; draft 26
  read against master's lib/nvme and reproduced with a stock `spdk_tgt` that attaches its own
  subsystem.
- **Where:** `docs/upstream/README.md` ("Known, not drafted"), the drafts;
  `blobstore/README.md` (the change table).

### C15. The `pcie` disk kind runs in no lane suite

- **Today:** a DN agent takes a disk of one of two kinds: `aio`, a file or a block device, and
  `pcie`, an NVMe drive at a PCI address that the node preparation binds to vfio-pci and that
  `dnv_tgt` drives with SPDK's userspace NVMe driver (`docs/DECISIONS.md` row 99). The lane has no
  NVMe drive and no IOMMU, so every lane suite runs `aio` disks on image files; the `pcie` kind's
  attach, its size probe, its block-size rule, the DN agent's probe of the drive's reads, the read
  of the drive's volatile write cache and the node check's IOMMU and vfio rows run in unit tests on
  the repository's fake `dnv_tgt` alone.
- **Why it matters:** the disk kind meant for real drives is not shown working end to end.
- **What it would take:** a machine with an NVMe drive and an IOMMU, prepared by the node
  preparation, with the lab's World or the kit's dnv stack on a `pcie` DN.
- **Where:** `docs/DECISIONS.md` row 99; `agent/dnagent` (the disk kinds, the disk probe) and
  `agent/nodecheck` (the write cache row); the repository's `deploy/dnv/dnv-node-prep.sh`;
  `perf/dnvperf/stacks/`.

## D. Product design questions

Questions about the product that the data plane's design cannot answer alone. None is open: the
product's answers are dnv's rules, and the limits they leave are entries of sections B and C (B28
to B32, C9).
