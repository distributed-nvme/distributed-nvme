# Attack on the draft mirror and takeover protocol (R4, R5)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 3: the custom mirror and suspend-module proposal (single active cntlr) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-custom-modules-review-wf_3aa065fe-365.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | The item numbers R1 to R10 refer to `draft_recommendation_R_as_attacked.md` in this folder. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The skeptic's overall verdict

R4 and R5 are not yet safe as written. I found twelve schedules that end in a lost acknowledged write, legs that differ unseen, a stale read, or a slice that stays down. Three hit the safety argument itself: its premise, that every recorded in-sync set has two of three legs, is false after a start that finds one in-sync leg, under the one-leg grant, and with four legs during a leg migration. The rest come from rules the draft leaves out: a drain before a leg is used again inside a term, waiting for every leg IO before the acknowledgement, unique label keys, an order for adding a leg, region state per leg, sync before serve after an unclean start, and a lease that covers reads the mirror never sees.

The core is sound and should stay: dirty mark before data, a dropped leg recorded before the acknowledgement, no acknowledgement on one leg, labels ordered by term first, a fence confirmed only after the old queues drained. With the added rules a small model I wrote found no loss (three legs, four terms, about four million states). It covers the label rules only.

None of this speaks against a custom mirror. It speaks for writing the state machine with these rules and checking it before any code, as R10 says.

## Objections

### O1 (critical)

**Target:** R4 Start rule and its intersection argument

**Objection.** The premise 'every in-sync set ever recorded has at least two of the three legs' is false in three places the draft itself creates. (1) A start that finds one in-sync leg in R records that leg alone; two such starts that die halfway leave every good leg outside its own label, and a stale leg's old label is then 'the in-sync-labelled leg with the highest label' (schedule 1). (2) The one-leg grant (schedule 2). (3) Four legs during a migration (schedule 3). My model reproduces all three and finds no loss with the rules below. The first review's schedule 'Quorum met by legs that are not in the in-sync set' is still open in the grant form.

**Proposed change.** Restate the invariant: every acknowledgement was given under a set of two or more legs whose label was durable on all of them, or under a grant recorded in etcd first. Start: write no array label with fewer than two in-sync legs (catch a second leg up first, under a leg-local 'rebuilding' mark); the newest label seen in R decides who is in sync and no leg's own older 'in sync' outranks it; require n-m+1 fenced legs for n configured legs and minimum m; honour the grant record.

**Basis:** `inferred_from_source`.

**Evidence.**

- `scratchpad/review2/mirror-protocol-breaker/results.txt` lines 9

  ~~~
  === literal_ackc_deep: states=1130578 violations=1908 ambiguous-equal-keys=0
  ~~~

- `scratchpad/review2/mirror-protocol-breaker/results.txt` lines 16

  ~~~
  === four_legs_rmin2: states=303421 violations=276 ambiguous-equal-keys=0
  ~~~

- `scratchpad/review2/mirror-protocol-breaker/results.txt` lines 19

  ~~~
  === grant_not_in_start: states=764770 violations=5160 ambiguous-equal-keys=0
  ~~~

- `scratchpad/review2/mirror-protocol-breaker/results.txt` lines 30

  ~~~
  === final_rules_norecreate_deep: states=3713395 violations=0 ambiguous-equal-keys=0
  ~~~

- `scratchpad/digest/verify2.txt` lines 139-142

  ~~~
  ### [low] Quorum met by legs that are not in the in-sync set
  ~~~


### O2 (critical)

**Target:** R5 fence: one term per side, old NQN removed with drain

**Objection.** The drain exists only at a change of term. Inside a term a leg is retried, reconnected and re-added under the same host NQN, and the target's default policy admits the new association while the old queue still holds a write (schedule 4). The admitted term has no stated home on the disk node: after its restart the export is rebuilt from the agent's store (schedule 12). 'Waits for the confirmation' needs a definition too: after a timeout the host is already off the list, so a repeated remove_host fails at once while the old controller may still be draining.

**Proposed change.** Start disk-node targets with dup_host_policy=restrict_per_listener, one listener per leg. Use a leg again only after its disk node shows no controller of the earlier association. Confirmation = host off the list and no controller of any other NQN, read by polling. Store the admitted term on the side's own disk before confirming; admit nobody after a restart until it is read; never accept a lower term.

**Basis:** `verified_in_source`.

**Evidence.**

- `spdk-26.09/lib/nvmf/nvmf.c` lines 525

  ~~~
  .dup_host_policy = SPDK_NVMF_SUBSYSTEM_DUP_HOST_POLICY_ALLOW,
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 3005-3006

  ~~~
  * Initiators will be able to create a new controller once the existing one with this hostid
   * disconnects or times out.
  ~~~

- `spdk-26.09/lib/nvmf/nvmf.c` lines 1732-1733

  ~~~
  /* Check for outstanding I/O */
  if (!TAILQ_EMPTY(&qpair->outstanding)) {
  ~~~

- `spdk-26.09/lib/nvmf/subsystem.c` lines 1314-1316

  ~~~
  if (host == NULL) {
  pthread_mutex_unlock(&subsystem->mutex);
  return -ENOENT;
  ~~~

- `dnv:doc/human/scope.md` lines 923-924

  ~~~
  - **A disk node's agent that starts on older local files builds old sides
    until the worker's first round.** At its start a disk node's agent
  ~~~


### O3 (major)

**Target:** R4 write rule, step (3), and the promotion of a rebuilt leg

**Objection.** Step (3) names only in-sync legs. Read literally, a write is completed while its copy to a rebuilding leg, or to a leg past its deadline, is still in flight; the target then frees the data buffers, and a later write can overtake the old one (schedule 5). A write that a rebuilding leg missed has no rule: my model promotes that leg stale. The order for adding a leg to the set is not given: if the promotion label reaches the new leg first and that leg then misses a write, it carries the newest label without the write. A write failed after the hold leaves the legs different with no mark (schedule 11).

**Proposed change.** Complete a write only after every leg IO issued for it has ended (reset the late leg's controller first). A rebuilding leg that missed a write is re-marked durably, or restarts its rebuild, before the acknowledgement. Adding a leg: it gates acknowledgements from the first send of its label and counts toward two only when the label is on every leg of the new set. Failed after hold: region to needs-sync; that instance never writes clean-stop.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/nvmf/tcp.c` lines 3299-3300

  ~~~
  if (tcp_req->req.data_from_pool) {
  spdk_nvmf_request_free_buffers(&tcp_req->req, group, transport);
  ~~~

- `scratchpad/review2/mirror-protocol-breaker/results.txt` lines 14-15

  ~~~
  === naive_promo: states=125244 violations=3042 ambiguous-equal-keys=0
  === rb_fail_ignored: states=150038 violations=576 ambiguous-equal-keys=0
  ~~~

- `scratchpad/digest/verify2.txt` lines 117

  ~~~
  for any write whose result on a leg is unknown while that leg stays in the array, the legs are made equal from one chosen leg before the slice serves again.
  ~~~


### O4 (major)

**Target:** R4 labels ordered by (term, generation); R1/R4 re-creation of the mirror under a hold of dnv_switch

**Objection.** Inside a term the key (term, generation) is not unique. A label that reached one leg before a hold is invisible to a mirror re-created on the other two, which then issues the same generation with another set (schedule 6). Destroy-then-create under an outside hold is also the one moment with no base to resume on: if the agent dies there, the IO parked by the quiesce waits without limit, and below an lvstore a hold may only resume, never fail. dnv lists 'suspended, with no timer to end it' as a defect of today's fence. Roles passed by the agent can also be older than the labels.

**Proposed change.** Make a membership change one RPC inside the mirror: quiesce its own bdev, write the label, swap the leg table, resume, roll back on failure. Keep label keys unique for the life of the process (term, instance, generation). Let agent-given roles only demote, checked against the labels. If a switch stays below the lvstore, every hold carries an owner token and a deadline whose action is 'resume on the old base'.

**Basis:** `inferred_from_source`.

**Evidence.**

- `scratchpad/review2/mirror-protocol-breaker/results.txt` lines 22-23

  ~~~
  === base3_recreate: states=2279575 violations=0 ambiguous-equal-keys=0
  === recreate_reuse_gen: states=2283932 violations=5688 ambiguous-equal-keys=105960
  ~~~

- `spdk-26.09/lib/bdev/bdev.c` lines 10842-10843

  ~~~
  ctx->poller = SPDK_POLLER_REGISTER(bdev_lock_lba_range_check_io, i, 100);
  return SPDK_POLLER_BUSY;
  ~~~

- `dnv:doc/human/scope.md` lines 1664-1665

  ~~~
  during that wait can leave the old primary's devices on the side
    suspended, with no timer to end it. A syncup of the side, or a level
  ~~~


### O5 (major)

**Target:** R4 region bitmap: one state byte per region, 'never cleared while a leg is out', 'the bitmap is the progress', lockless fast path

**Objection.** One byte per region cannot describe two legs that are out at different times, and two sentences of R4 contradict: if rebuild or resync progress clears states, the other absent leg's delta is lost (schedule 7); if nothing is cleared, the bitmap is not the progress. No rule says when a returning leg's absence is still covered; md keeps events_cleared for that. Bitmap writes go to in-sync legs only, so a promoted leg's own map is stale. The fast path as worded (one atomic load, counts per thread) is the check-then-act order that md's lockless bitmap shipped with and fixed after v7.0 (schedule 8); a later fix there stopped a half-synced chunk from being marked done.

**Proposed change.** Keep a stale bit per leg per region, or forbid every clearing while a configured leg is not in sync and keep per-leg progress that resets when that leg misses a write. Add a 'cleaned since' generation to the label. Send map writes to rebuilding legs, the whole map before promotion, and take the union of the maps of R at start. Writer: count first, then load. Cleaner: mark, visit every thread, then clear. Round unmap inward.

**Basis:** `inferred_from_source`.

**Evidence.**

- `scratchpad/review2/linux-md-v7.0/drivers_md_md.c` lines 2093-2094

  ~~~
  if (ev1 < md_bitmap_events_cleared(mddev))
  return 0;
  ~~~

- `scratchpad/review2/linux-md-v7.0/drivers_md_md-llbitmap.c` lines 1072-1075

  ~~~
  llbitmap_state_machine(llbitmap, start, end, BitmapActionStartwrite);
  while (page_start <= page_end) {
  llbitmap_raise_barrier(llbitmap, page_start);
  ~~~

- `scratchpad/review2/web/commit_ef4ca3d4bf09.patch` lines 6-8

  ~~~
  Move the barrier raise operation before calling llbitmap_state_machine()
  in both llbitmap_start_write() and llbitmap_start_discard(). This
  ensures the barrier is in place before any state transitions occur,
  ~~~

- `scratchpad/review2/web/commit_dbd21b489ac1.patch` lines 13-15

  ~~~
  the rest of the chunk was repaired. A later bitmap-assisted RAID1 resync
  could then skip the remainder of that chunk and leave stale mirror data
  behind.
  ~~~


### O6 (major)

**Target:** R5 takeover order ('resync runs in the background; lvstores are loaded') and R4 read rule after an unclean start

**Objection.** Reading needs-sync regions from the source is right only while the source stays. If it fails, or the primary dies and the next start picks another leg with the same label, the content of those regions changes under what was already served. For the lvstore this means metadata read from one leg, new pages written on top, and another version of the old pages read later (schedule 9). The blobstore's recovery marks a cluster used without checking that it was already claimed, and an invalid extent page fails the whole load.

**Proposed change.** Sync before serve: copy a needs-sync region to every in-sync leg before any read of it completes (on first access; the whole lvstore metadata region before the load). Record the chosen source in the label; losing it before the resync ends fails that start instead of switching legs. Keep the needs-sync set small: clean promptly and do not dirty whole map blocks.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 4628-4629

  ~~~
  if (cluster_idx != 0) {
  spdk_bit_array_set(ctx->used_clusters, cluster_idx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 4860-4864

  ~~~
  /* Extent pages are only read when present within in chain md.
   * Integrity of md is not right if that page was not a valid extent page. */
  ~~~


### O7 (major)

**Target:** R5 read lease

**Objection.** The lease sits in the mirror, but a thin lvol answers reads of unallocated clusters from memory, with no leg IO, so a deposed primary returns zeros for blocks its successor has written (schedule 10); with all legs fenced the new primary does not wait at all. Three details are missing. Contact must be stamped when a probe is sent, not when its answer arrives. The check belongs at read completion. With four configured legs 'two of its three legs' lets the old primary keep two legs and its lease (schedule 3).

**Proposed change.** Make the lease one verdict for the primary: when any slice's mirror has had no successful probe of two legs within the lease, every top switch of the pool completes all IO with a path status and the path goes inaccessible. The new primary always waits one lease after its last fence confirmation; the stack build usually covers it. Probe every leg on a timer and state the lease for any leg count.

**Basis:** `inferred_from_source`.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 3229-3231

  ~~~
  } else {
  /* Read from the backing block device */
  bs_batch_read_bs_dev(batch, blob->back_bs_dev, payload, lba, lba_count);
  ~~~

- `spdk-26.09/lib/blob/zeroes.c` lines 23-24

  ~~~
  memset(payload, 0, dev->blocklen * lba_count);
  cb_args->cb_fn(cb_args->channel, cb_args->cb_arg, 0);
  ~~~


### O8 (major)

**Target:** R6 whole-cluster skip and R7 patch list

**Objection.** Two blobstore orders undo what the mirror guarantees. (1) The blobstore persists the mapping of a new cluster and only then runs the write. With R6's skip, a controller-node crash in between leaves a mapped cluster that no leg wrote: the mirror region is still 'unwritten' and each leg returns its own old bytes, possibly another pool's. dm-thin, which R6 cites, issues the overwrite first and inserts the mapping after. (2) R7 omits the allocation-window fix: the in-memory mapping is set before the extent page is written, so a second write into the same new cluster is acknowledged before its mapping is durable and is lost at a crash.

**Proposed change.** Drop the skip, or implement it in dm-thin's order: data first, mapping after. Add the allocation-window change (upstream review 29556, unmerged) to R7's list, or state the gap as dnv does today for its fsync gap.

**Basis:** `verified_in_source`.

**Evidence.**

- `spdk-26.09/lib/blob/blobstore.c` lines 2988-2990

  ~~~
  } else {
  blob_insert_cluster_on_md_thread(ctx->blob, cluster_number, ctx->new_cluster,
  ctx->new_extent_page, ctx->new_cluster_page, blob_insert_cluster_cpl, ctx);
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 2696-2697

  ~~~
  if (bserrno == 0) {
  bs_user_op_execute(op);
  ~~~

- `scratchpad/review2/blobstore-patches-dmthin/dm-thin.c` lines 1392-1393

  ~~~
  * If the whole block of data is being overwritten or we are not
   * zeroing pre-existing data, we can issue the bio immediately.
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 170-171

  ~~~
  *cluster_lba = bs_cluster_to_lba(blob->bs, cluster);
  blob->active.num_allocated_clusters++;
  ~~~

- `spdk-26.09/lib/blob/blobstore.c` lines 9109

  ~~~
  rc = blob_insert_cluster(ctx->blob, ctx->cluster_num, ctx->cluster);
  ~~~


### O9 (moderate)

**Target:** R4/R5 liveness: 'expected label generation', a term at every restart, growth, label format

**Objection.** Several rules can keep a slice down while its legs are fine. (1) If 'expected label generation' is an equality check at takeover, it fails exactly when the old primary changed its label and died before its agent reported. (2) A new term at every restart of the data-plane program means a crashed process serves again only after worker, etcd and three disk-node agents have acted; agents never talk to etcd, and detection alone takes 6 to 10 s today. (3) Growth enlarges all three legs first; with one leg out a full slice cannot grow. (4) The label has no checksum, second slot or size reserve; a torn or full label blocks every start.

**Proposed change.** At takeover treat etcd's generation as a lower bound; keep equality for changes made by the live owner. Consider a fixed Host ID (spdk_bdev_nvme_create), the duplicate-host policy and a node-local instance counter, so that a restart on the same node needs no new term. Let a slice grow on two legs and enlarge the third before it rejoins. Two label slots with checksum; size the map area for the largest planned leg.

**Basis:** `inferred_from_source`.

**Evidence.**

- `dnv:doc/llm/architecture.md` lines 8754

  ~~~
  its local store (Agent local-store paths). It never talks to etcd. The
  ~~~

- `dnv:doc/human/scope.md` lines 1044

  ~~~
  so a failover comes about 6 to 10 seconds after the node dies
  ~~~


## Schedules that break the draft

### 1. Two starts that die halfway leave only a stale leg labelled in sync (confidence medium)

**Steps.** 1. In sync {A,B,C}. A drops: label {B,C}; write W acknowledged on B and C. A keeps its old label, which names A in sync. P1 dies. 2. Start with R={A,B}: B is the source, A 'has an older label' and is to be rebuilt. The new label (in sync: B) reaches B only; the primary dies. 3. Start with R={B,C}: B has the highest in-sync label, so C 'has an older label' and is to be rebuilt. The new label (in sync: B) reaches C only; the primary dies. 4. Start with R={A,C}: C's label no longer names C; A's old label names A. By R4's rule A is the source.

**Outcome.** W is lost. Three legs, no grant, every fence confirmed. It needs the creation label to reach rebuilding legs too; R4 leaves that open, and a replacement leg needs some label to be recognised. Found by my model, then checked by hand against R4's text.

**Missing rule.** Never write an array label with fewer than two in-sync legs: catch a second leg up first, under a leg-local 'rebuilding' mark. The newest label seen in R decides who is in sync; a leg's own older 'in sync' never outranks it, and a leg of the newest set is not demoted.

### 2. One-leg grant, then a takeover from the other two legs (confidence high)

**Steps.** 1. In sync {A,B,C}. DN_B goes down: label {A,C}. DN_C blips: IO is held; the worker grants one leg; label {A} on A; P1 acknowledges writes W on A alone. 2. DN_B and DN_C return, not yet caught up. P1 loses the worker but keeps DN_A and its hosts. 3. Worker: new term; fences confirmed on B and C; DN_A cannot be reached. R={B,C} is 'at least two'; C carries the highest in-sync label in R and becomes the source. 4. P1 still has A, its whole in-sync set, and goes on acknowledging; the lease rule stops only its reads.

**Outcome.** W and every later write through P1 is missing on the new primary; two primaries acknowledge at once.

**Missing rule.** A grant is an etcd record (term, generation, leg), written before the mirror uses it and renewed for every term and every return to one leg. While it stands the granted leg must be in R and is the only source. Only a newer label that names two or more legs ends it; a record without a generation went stale in my model.

### 3. Four in-sync legs during a leg migration: two fenced legs are not a quorum (confidence high)

**Steps.** 1. Migration of C to D (R9): after the copy the mirror has four in-sync legs A,B,C,D. 2. P1 loses the worker but keeps its hosts and the disk nodes of A and C. 3. Worker: new term; fences confirmed on B and D, 'at least two'; A and C cannot be fenced. P2 starts on B and D, waits the read lease, serves. 4. P1 sees B and D fail, records {A,C} on A and C (two legs remain, no grant needed) and goes on acknowledging. It keeps its read lease too: it still reaches two legs.

**Outcome.** Two primaries acknowledge writes for one slice and each lacks the other's writes: lost writes and stale reads on both sides.

**Missing rule.** With n configured legs and minimum in-sync size m a start needs n-m+1 fenced legs (3 of 4), or the minimum is 3 while four legs are configured; the lease rule must use the same numbers. A change of the leg list needs a fixed order between labels and etcd.

### 4. A late write lands after the leg was caught up, inside one term (confidence high)

**Steps.** 1. In sync {A,B,C}. Write W1 (block x) is sent; DN_A's disk stalls with W1 inside DN_A's bdev layer. The deadline passes: P1 resets A's controller (the only forced completion), records {B,C}, acknowledges W1. 2. bdev_nvme reconnects to DN_A with the same host NQN: same term, so no fence step. The target's default policy admits the new controller while the old queue still waits for W1. 3. The host writes W2 to x: acknowledged on B and C. The agent sees A back; A is caught up from the bitmap (x now holds W2) and promoted. 4. DN_A's disk recovers; the old W1 completes on A, over W2.

**Outcome.** A is in sync by label and holds W1 at x: the legs differ unseen, and a read from A returns data older than the acknowledged W2.

**Missing rule.** A leg is used again (retry, catch-up, promotion) only after its disk node shows no controller of the earlier association. Enforce it with dup_host_policy=restrict_per_listener and one listener per leg, or with a new host NQN for every re-admission, removed with drain like a term.

### 5. Acknowledged while the copy to a rebuilding leg is still in flight (confidence medium)

**Steps.** 1. In sync {A,B}; C is rebuilding; region X is already copied to C. 2. Host write W1 into X goes to A, B and C. A and B complete; by rule (3) the write is acknowledged. C's command has not sent its data yet (slow disk node). 3. Either the target reuses W1's data buffers, freed at completion, and C's command then carries other bytes; or the host, holding its acknowledgement, writes W2 to the same blocks and W2 reaches C before the late W1. 4. The rebuild ends; C is labelled in sync.

**Outcome.** C holds foreign or older bytes in X: unseen difference, stale reads, possibly another volume's data. The same holds for an in-sync leg past its deadline if the acknowledgement does not wait for its IO to end.

**Missing rule.** Complete a write only when every leg IO issued for it has ended, forced by a controller reset if late. A rebuilding leg whose copy failed or was forced is re-marked durably, or restarts its rebuild, before the acknowledgement.

### 6. A re-created mirror reuses a generation that sits on an unreachable leg (confidence medium)

**Steps.** 1. Term t, in sync {A,B,C}, generation 5. A times out; the mirror writes label 6 {B,C}: it reaches C; DN_B restarts at that moment and misses it. Two legs failed: IO is held, the state is reported. 2. A and B are reachable again; DN_C now is not. The agent re-creates the mirror on A and B, which both show generation 5 as expected. Its label is generation 6 {A,B}. Writes W are acknowledged on A and B. 3. P1 dies. Start with R={B,C}: B carries (t,6){A,B}, C carries (t,6){B,C}; each names itself in sync.

**Outcome.** If C is taken, W is lost. If the start refuses two different labels with one key, the slice stays down although A and B are intact.

**Missing rule.** Label keys are unique: a generation once attempted is never used again in that term (the process remembers it across re-creations), or the key carries an instance number. In my model the reuse variant fails and the unique variant does not.

### 7. One state byte per region, two legs absent at different times (confidence medium)

**Steps.** 1. In sync {A,B,C}. DN_B is taken down for maintenance: label {A,C}; later writes leave regions dirty. 2. P1 dies with a write W in flight that reached only C (region Y, dirty). DN_C is cut off (same rack). Start with R={A,B}: A is the source, B is caught up from the bitmap, C is absent. 3. Resync and catch-up copy Y from A to B and record progress by taking Y out of the to-copy states ('the bitmap is the progress'). B is promoted. 4. DN_C returns. C has an older label and is 'rebuilt from the bitmap'; Y is no longer marked and is skipped. C is promoted with W at Y.

**Outcome.** C differs from A and B at Y with no record; reads of Y change with the leg; if Y is lvstore metadata, a later load from C reads a page the store never committed.

**Missing rule.** Keep a stale bit per leg per region. Or clear nothing, progress included, while any configured leg is not in sync, and keep rebuild progress per leg, reset whenever that leg misses a write. The draft's two sentences cannot both hold.

### 8. Lazy cleaning races with a write on another thread (confidence medium)

**Steps.** 1. Region X is dirty and idle. The mirror thread decides to clean it and reads the per-thread in-flight counts for X: all zero. 2. IO thread T1 receives write W for X and loads X's state with one atomic load: dirty. Fast path: no bitmap write; it raises its count and sends W to the legs. 3. The mirror thread sets X clean in memory and writes the map block with X clean to all legs. 4. W reaches A only; the controller node dies. 5. Start: X is clean on every leg and is not resynced.

**Outcome.** A holds W, B and C do not, and nothing marks it. md's lockless bitmap shipped with this order wrong and fixed it after v7.0.

**Missing rule.** The writer raises its count before it loads the state. The cleaner first puts the region in a 'cleaning' state that forces the slow path, then visits every IO thread (spdk_for_each_channel) to confirm that no write is in flight, and only then writes clean.

### 9. The resync source is lost before the background resync ends (confidence medium)

**Steps.** 1. In sync {A,B,C}. P1 allocates a cluster: the extent-page write M reaches C only; P1 dies. 2. Start with R={A,B,C}, equal labels; source A, without M. M's region is needs-sync; the resync runs in the background (R5). The lvstore is loaded from A: cluster c is free. P2 gives c to another cluster index, writes that other page to all legs and acknowledges host data in c. 3. Before the resync reaches M's region, A fails, or P2 dies and the next start picks C (equal labels). Reads of that region now come from C. 4. The next lvstore load reads M from C: c is mapped twice; recovery sets the cluster bit without checking it.

**Outcome.** Two ranges of a volume share one cluster: silent corruption. If M was torn on C, the recovery finds an invalid extent page and the whole lvstore load fails.

**Missing rule.** A needs-sync region is made equal on all in-sync legs before any read of it completes; the lvstore metadata region is resynced before the load; the source is recorded and never changes silently.

### 10. Zeros from a deposed primary (confidence high)

**Steps.** 1. P1 serves a thin volume; cluster c is not allocated. P1 loses the worker but keeps its hosts; it never hears of its demotion. 2. Worker: new term; all three fences confirmed, so the new primary does not wait (R5 waits only when a leg could not be fenced). P2 serves; host write W allocates c and is acknowledged. 3. The host still sees P1's path as optimized. A read of the same blocks goes to P1. The lvol finds c unallocated in its in-memory map and returns zeros with no leg IO; the mirror is never asked.

**Outcome.** The host reads zeros after W was acknowledged. With the lease checked in the mirror this never ends; checked at the top of the volume it still lasts up to one lease, because P2 did not wait. Other IO on P1 fails with a generic error instead of moving the host to P2.

**Missing rule.** The lease is one verdict for the whole primary: when it is lost on any slice, every top switch completes all IO with a path status and the path goes inaccessible. The new primary always waits one lease after its last fence confirmation.

### 11. A held write fails, the legs stay in sync, the next stop is 'clean' (confidence high)

**Steps.** 1. In sync {A,B,C}. A switch reload cuts P1 from DN_B and DN_C for some seconds. Host write W (region X) reaches A; B and C time out together. 2. The set cannot lose two legs: IO is held; the bound passes; W fails upward. No label changed: all three legs are still in sync. 3. The network is back. Either the mirror goes on and X is cleaned after the idle time, or the stack is rebuilt and the orderly destroy writes the clean-stop flag.

**Outcome.** A holds W, B and C hold the old data, and nothing marks X. Reads change with the leg; a later rebuild spreads either version; if X is lvstore metadata, the next load reads either. The first review's 'variant without a crash' is still open.

**Missing rule.** When a write failed or is unknown on a leg that stays in sync, the region goes to needs-sync durably before the IO is failed, reads use one source until it is resynced, and that instance never writes a clean-stop flag.

### 12. A disk-node restart admits the old term again (confidence medium)

**Steps.** 1. Term t: P1 owns the slice, all legs in sync. P1 loses the worker; it keeps its disk-node links and its hosts. 2. Worker: term t+1; every disk node removes the old NQN with drain and admits the new one; P2 serves on A,B,C and cleans idle regions. 3. DN_C's data-plane process restarts. Its agent rebuilds the export from its local store, which still names the old NQN (written late, or an older file; dnv lists this case today). P2's link to C is refused and P2 drops C. 4. P1 reconnects to C. Host writes still reach P1; for regions dirty in its memory no bitmap step is needed, so the data goes out: refused at A and B, written on C. 5. The worker's next round fences C; C is caught up from P2's bitmap, where those regions were cleaned in step 2.

**Outcome.** C is in sync by label and holds P1's bytes: unseen difference and stale reads.

**Missing rule.** The disk node stores the admitted term of a side durably, on the side's own disk, before it confirms a fence. After its restart a side admits nobody until that record is read. A lower term is never admitted.

## What the skeptic tried to break and could not

- The core write rule with three legs: region marked dirty on every in-sync leg before data; a failed leg recorded on the remaining legs before the acknowledgement; no acknowledgement on one leg. A crash at any single step leaves every acknowledged write on every leg of the newest recorded set. My model found no violation (variants base3_deep and final_rules in <scratch>/review2/mirror-protocol-breaker/results.txt (session scratch, not kept)). The model covers label and in-sync-set rules only: one block, perfect fencing, no bitmap, no timing, bounded depth.
- The intersection argument once restated: with exactly three configured legs, unique label keys, array labels of two or more legs only, and record-then-acknowledge for both shrinking and growing the set, any two fenced legs contain a leg that holds every acknowledged write, and R4's own source rule then works (variant literal_ackc_nosingle, no violation).
- Labels ordered by term first: a label written by a deposed primary under an older term never outranks its successor's. A deposed primary left with one leg can neither acknowledge nor record a new set.
- The fence primitive. I read that nvmf_subsystem_remove_host answers true only when no controller of that host NQN is left, that a controller is freed only after the outstanding IO of all its queues has ended, and that a Connect is checked against the host list under the subsystem lock. A confirmed fence therefore means no write of the old term is in flight or can still arrive on that leg.
- The order of fences does not matter: writes the old primary acknowledges between two fences are on the leg of its set that is fenced last, and that leg carries the newest label.
- Stray writes of a deposed primary on a leg that was not fenced hit only regions that are dirty in its memory. The successor inherits those as dirty and, if it clears nothing while that leg is out, overwrites them at catch-up.
- Holding instead of acknowledging when a second leg fails closes md's 'paths die one after the other' loss. Lazy cleaning in which the copy on the legs is dirtier than memory is safe at a crash.
- 'Unwritten' regions and unmap: with zero-on-allocate and without the whole-cluster skip, ranges the lvstore has not allocated are never read from the legs, so legs that differ there do no harm.
- The lease arithmetic for three legs: after two confirmed fences the old primary reaches at most one leg, so it stops within one lease, provided contact is stamped at probe send and the verdict is applied at the top of the volume.
- The growth order of R8 (legs enlarged, label at the new size on all in-sync legs, then lvstore grow): any start from two legs sees one consistent size.

## Changes the skeptic recommends

- Start rule: rank array labels only. The newest label seen in R, on a leg of any role, decides who is in sync; the source must be in that set and in R. Never write an array label with fewer than two in-sync legs unless a grant covers it: catch a second leg up first, under a leg-local 'rebuilding' mark that bars the leg as a source.
- Quorum arithmetic for any leg count: with n configured legs and minimum in-sync size m, a start needs n-m+1 fenced legs. For the four-leg migration window choose 3 of 4 fenced, or a minimum of 3 in sync. Change the leg list in a fixed order: label on the legs first, etcd after.
- Grant: an etcd record (term, generation, leg), written before the mirror uses it and renewed for every term and for every return to one leg. A start must include that leg unless a newer label names two or more legs. A grant is never used to start from another leg.
- Record, then acknowledge, for every change of the set. Shrink: as drafted. Grow: the new leg gates acknowledgements from the first send of its label and counts toward two only once the label is on every leg of the new set; if it fails meanwhile, a higher label without it comes first.
- Label keys unique for good: (term, instance, generation), or a generation once attempted is never reused in that term. Two label slots with checksum; clean-stop cleared before the first write; the label area of a new side zeroed by the disk node; random array and leg ids; a start refuses a label whose term is above etcd's.
- Write rule: complete a write only after every leg IO issued for it has ended (reset the controller of a late leg). A rebuilding leg that missed a write is re-marked durably, or its rebuild restarts, before the acknowledgement. A write that failed on a leg that stays in sync turns its region to needs-sync at once; that instance never writes clean-stop.
- Leg re-use inside a term: disk-node targets run dup_host_policy=restrict_per_listener with one listener per leg; a leg is retried, caught up or promoted only after its disk node shows no controller of the earlier association. Set the same policy on the host-facing target, so a host that timed out cannot reconnect while its old writes are still held.
- Fence: confirmation means the old NQNs are off the list and no controller of any other NQN exists, read by polling, never the RPC's return value alone. The disk node stores the admitted term on the side's own disk before it confirms, admits nobody after a restart until it has read it, and never accepts a lower term. Fence every side the slice has had in this term, including one being added.
- Region map: a stale bit per leg per region, or no clearing of any kind while a configured leg is not in sync plus per-leg progress that resets when that leg misses a write. A 'cleaned since' generation decides between catch-up and full copy. Map writes also go to rebuilding legs, the whole map before promotion; a start takes the union of the maps in R. Unmap is rounded inward.
- Lockless path: the writer raises its per-thread count before it loads the region state; the cleaner marks the region, visits every IO thread, then writes clean; one write per map block at a time, each from an immutable copy.
- Unclean start: make a needs-sync region equal on all in-sync legs before any read of it completes; resync the lvstore's metadata region before the load; record the source. Require 4 KiB atomic writes on disk-node drives, because the resync copies the source's version of a torn page over the good legs.
- Lease: one verdict per primary. When any slice's mirror has had no successful probe of two legs within the lease, every top switch completes all IO with a path status and the path goes inaccessible. The new primary always waits one lease after its last fence confirmation. Contact is the send time of a probe that succeeded; the check is made when a read completes.
- Membership change as one RPC inside the mirror (quiesce its own bdev, write the label, swap the leg table, resume, roll back on failure), not destroy and create under an outside hold. Roles passed by the agent may only demote a leg; the mirror checks them against the labels.
- Blobstore: drop R6's whole-cluster skip or do it in dm-thin's order (data first, mapping after); add the allocation-window change (upstream review 29556) to R7's list.
- Before code, write these rules as a state machine and check them. My model at <scratch>/review2/mirror-protocol-breaker/model.py (session scratch, not kept) reproduces schedules 1, 2, 3 and 6 and the two promotion faults; it is a starting point, not a proof.

## Questions the skeptic could not settle

- May the worker grant one-leg operation by itself, and after how long? Every grant puts all later writes on one leg, and if that leg is then lost only an operator can decide.
- Is the creation label written to rebuilding legs? Schedule 1 needs it. I assumed yes, because a replacement leg cannot be recognised without some label.
- Is the term per slice or per controller-node process? A host NQN per slice term means one bdev_nvme controller per leg, with a TCP connection on every thread.
- Must a data-plane restart on the same node wait for the worker? A fixed Host ID, the duplicate-host policy and a node-local instance counter might let a node restart its mirrors while the control plane is away. I did not check this further.
- How long is the read lease, and what do the leg probes cost at 256 pools times slices times three legs?
- Is a region always inside one lvol cluster and aligned to it? The 'unwritten' state and the inward rounding of unmap depend on it.
- How does a slice grow while one leg is absent?
- Should the fence be an action of the new owner on the data path (reservation preempt), so that a stopped disk-node agent cannot block a takeover? I did not read the reservation code.
