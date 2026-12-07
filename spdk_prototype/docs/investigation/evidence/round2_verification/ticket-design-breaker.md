# Attack on the amended ticket design (multi-active)

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 2: second verification (Linux host source, design attack, prior art) |
| Produced | 2026-12-04, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-verify-2-wf_1aee24e7-e82.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | About serving one volume from several controller nodes; set aside by the author on 2026-12-04. Its lessons on fencing, takeover order and mirror consistency apply to a single active cntlr too. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; `cannot_tell` = could not be established either way. A second, independent reader produced each verdict by reading the code again and trying to refute the claim.

## The amended rules that were attacked

An earlier analyst had proposed these additions to the ticket spec for the multi-active layout:

- **A1.** Tickets are per owner: each slot of a host queue holds one ticket component for each slice owner; a node's "current value" is a vector (its own counter for the slice it owns, and the last value it received from each other owner).
- **A2.** The epoch of a slice's admission state is that slice's ownership term, issued by the control plane (etcd) at each change of owner or restart of the owner's process, unique across nodes and time; the epoch is carried with every ticket component and every completion.
- **A3.** Whenever a slice's admission state is created (takeover or restart), its floor is set above every counter value handed out before (floor = ++counter), and the index starts empty; a ticket below the floor is refused.
- **A4.** Before a new owner serves a slice it cuts the old owner off at the disk node of every leg it will use and waits for each disk node to confirm that the old owner's IO has drained (remove-host with drain); a leg that does not confirm stays out of the array; a quorum of confirmed legs is required.
- **A5.** The in-sync leg set of every slice is recorded in the control plane and changed only by a compare-and-swap that names the ownership term; a write is acknowledged only when every leg in the recorded in-sync set took it, or after the set was durably shrunk.
- **A6.** After an unclean owner change the legs are made equal (dirty-region log or full resync from one chosen leg) before the lvol store is loaded, and reads come from that one leg until then.
- **A7.** A dropped leg rejoins only through a new association that the disk node admitted after the old association's IO finished, and only by rebuild.
- **A8.** On an owner change the relays do NOT drop host associations (the spec's rule 10.2 would make every other controller node drop every host at once); they mark that owner's component in every slot as invalid, so the first command on each slot is refused once, and the refusal's completion stores a fresh, valid component.
- **A9.** A relay never retries a refused write with a fresher ticket of its own; it may only return the refusal to the host. The counter is carried in full (64 bits plus epoch) in wire completions only; locally generated completions never update the last-seen value.
- **A10.** A host write that raid0 splits over several owners is not atomic: if any child is refused or fails, the host gets a retryable refusal status; safety is argued per block.
- **A11.** Snapshots of a volume use a three-step barrier across owners: every owner stops admitting writes for the volume and waits for its in-flight set to empty; all snapshot; all release.

## Verdicts

### D1: partly_correct

**Claim as tested.** "With the spec as written (epoch chosen per process start; a new index starts with floor 0), a change of a slice's owner to a process that was already running, or a slice returning to a node that owned it before without a restart, lets a write whose ticket predates the takeover be accepted over newer data. Rules A2 and A3 close this."

**Correction or qualification.** The hole is real, but it belongs to the plan's extension: the spec has one fixed admission node and no owner change. Stretched to several owners, a delayed write that reaches the new owner directly from the host carries that node's own counter value and the same process epoch, and passes a fresh index with floor 0. Through a relay the epoch check catches it unless two nodes share an epoch value, which the spec allows. A2 and A3 refuse every ticket sampled before the new admission state exists. They close the hole only if that state (floor and term) is created after the old owner can no longer acknowledge anything, an order no rule states, and only if the epoch stored with a component names the counter space it came from, which A1 (per owner) and A2 (per slice) leave undefined.

**Reasoning.** READ just now, docs/investigation/context/ticket-admission-spec.md. Section 7: 'epoch | 32-bit value chosen at each start of the B process. MUST differ from every epoch B used before'. Section 10.6: 'B starts with a new epoch, counter 0, empty index, floor 0.' Section 10.3 admit(): 'newest = ns.index.max_seq(w.ranges)  # returns ns.floor when nothing overlaps'. Schedule checked against that pseudo-code: S is owned by CN1; the host sends X for block b to CN2 on a direct queue and the packet is delayed (the spec's own example E3); the host re-sends X and then Y through CN1, both acknowledged; S moves to CN2, whose process never restarted; X arrives; its ticket is CN2's own slot value, the epoch is equal, the counter is not below floor 0, the index is empty, so ACCEPT. The same happens when a slice comes back to CN1. With A3 that value is below floor = ++counter and is refused. I could not make A2 plus A3 fail for a ticket sampled before the state was created. They do fail for a ticket sampled after it while the old owner still acknowledges (breaking schedule 'Floor created before the old owner is cut'). A3 alone also fails across a process restart, because the counter restarts at 0 (section 7: 'Starts at 0 at process start. Not persisted.'); there the epoch must do the work.

### D2: partly_correct

**Claim as tested.** "Tickets alone do not stop a deposed owner that is still running from admitting writes and acknowledging them from a leg that has not been cut; this needs A4 and A5."

**Correction or qualification.** Tickets alone do not stop it, and both rules are needed. But what blocks the deposed owner's acknowledgment is narrower than A4 says: at least one leg of the recorded in-sync set must be cut, and the term must change in the control plane before the cut so that the old owner's shrink fails. 'A quorum of confirmed legs' does not give that when the set has already shrunk, for example to one leg the new owner cannot reach. A4 and A5 block only the acknowledgment. The deposed owner still admits writes and lands them, with its lvol metadata, on any uncut leg; it still serves reads from that leg; and an owner deposed two terms ago is not cut at all, because A4 names only 'the old owner'.

**Reasoning.** READ just now, SPDK 26.09. module/bdev/raid/raid1.c, raid1_submit_write_request: 'raid_bdev_io_set_default_status(raid_io, SPDK_BDEV_IO_STATUS_FAILED);'. module/bdev/raid/bdev_raid.c, raid_bdev_io_complete_part: 'if (status != raid_io->base_bdev_io_status_default) { raid_io->base_bdev_io_status = status; }'. So one leg that succeeds makes the whole write succeed. raid1.c module definition: '.base_bdevs_constraint = {CONSTRAINT_MIN_BASE_BDEVS_OPERATIONAL, 1}'. READ in the spec: admit() compares the ticket only with the node's own epoch, counter and index; nothing asks who the owner is. So a deposed owner keeps admitting and, on stock raid1, acknowledges from one leg. Both rules are necessary: A5 without A4 leaves two writers on all legs; A4 without A5 leaves the one-leg acknowledgment. They are not sufficient in the cases named in the correction; see breaking schedules 1, 2 and 8.

### D3: partly_correct

**Claim as tested.** "Rule A8 (invalidate per slot, do not drop host associations) is safe: a refusal completion is a completion, so the value stored in the slot when the refusal is sent is a valid ticket for the next command in that slot. It needs the slot key to make the host's retry land on the same slot, which on Linux means the 12-bit tag key and no I/O scheduler."

**Correction or qualification.** Safety holds: any completion, a refusal included, lets the slot store a value that predates the next command on that slot. Two conditions: on a term change the relay must replace, not max-merge, its last-seen value, and start tickets must be invalidated too. The retry claim holds only for the same-path retry (Command Interrupted with ACRE): Linux requeues the same request and keeps its tag only without an I/O scheduler; with one hardware queue Linux defaults to mq-deadline, on a host we do not control. With the path-error status Linux fails over and builds a new request, so no slot key puts it on the same slot; it converges because failovers are not counted. 'Refused once' does not hold while the new owner is not yet serving.

**Reasoning.** READ just now in the spec: section 10.1 'q.slot[k] = current_value()  # sample first, send after'; section 11 'The slot update of section 10.1 still happens for a refused command.' The owner's epoch and floor checks remain the real guard; marking slots invalid only saves a round trip. Linux, READ just now through a web fetch that returned the quoted source (kernel.googlesource.com, tag v6.12, for core.c, blk-mq.c, elevator.c; raw.githubusercontent.com master for blk-mq.h, multipath.c, nvme.h). drivers/nvme/host/core.c nvme_decide_disposition: a path error with REQ_NVME_MPATH returns FAILOVER, otherwise RETRY, bounded by 'nvme_req(req)->retries >= nvme_max_retries' ('static u8 nvme_max_retries = 5;'). nvme_retry_req calls blk_mq_requeue_request. block/blk-mq.c __blk_mq_requeue_request calls blk_mq_put_driver_tag; block/blk-mq.h: 'if (rq->tag == BLK_MQ_NO_TAG || rq->internal_tag == BLK_MQ_NO_TAG) return;', so the tag is kept only when there is no scheduler tag. drivers/nvme/host/multipath.c nvme_failover_req: 'blk_steal_bios(&ns->head->requeue_list, req);'. block/elevator.c: 'For single queue devices, default to using mq-deadline.' nvme.h: command id = 4-bit generation plus 12-bit tag. From memory only: that a requeued request stays on the same hardware queue.

### D4: confirmed

**Claim as tested.** "The spec's 32-bit counter rebuild (section 9) together with the pseudo-code of 10.2, which applies max() to every completion, can make a relay store a counter value the owner has not reached, when a locally generated completion carries DW0 = 0 and the low 32 bits of last_seen are above 2^31."

**Correction or qualification.** No correction. Two additions: the spec's prose (rules of 10.1, pitfall 3) forbids this update, so its pseudo-code and prose disagree; and max() never undoes the jump, only the sync after a reconnect does.

**Reasoning.** READ just now in the spec: section 9 'full = last_seen + (int32)(dw0 - (u32)last_seen)'; section 10.2, first line of on_b_completion, before the test for a local failure: 'C.last_seen.counter = max(C.last_seen.counter, cpl.counter)'. READ just now in SPDK 26.09: lib/nvme/nvme_qpair.c nvme_qpair_manual_complete_request: 'memset(&cpl, 0, sizeof(cpl));' (aborted and queued requests complete with cdw0 = 0); lib/bdev/bdev.c: 'bdev_io->internal.error.nvme.cdw0 = 0;' at I/O setup, and spdk_bdev_io_get_nvme_status: '*cdw0 = bdev_io->internal.error.nvme.cdw0;' for any failed I/O. I ran the formula with dw0 = 0: a low word of 0x80000000 gives a smaller value and max() keeps last_seen; 0x80000001 to 0xFFFFFFFF gives the next multiple of 2^32, up to 2^31 - 1 above the true value, and max() stores it. 'Above 2^31' is exact. The slot then gets the value too. The owner refuses such tickets as 'impossible value' until its counter passes them; after that they pass although they were never valid, which is a safety hole and not only a refusal storm.

### D5: partly_correct

**Claim as tested.** "Per-owner ticket components keep the spec's safety argument per block, because each block has exactly one owner at a time."

**Correction or qualification.** Per-owner components keep the per-block argument only inside one ownership term and one block-to-slice layout. 'One owner at a time' is not enough as a reason: after an owner change the new owner's index does not know what the old owner accepted, so the argument needs A2 and A3, with the floor taken after the old owner's last acknowledgment. It is also not a given: tickets do not produce it, A4 to A7 must, and as worded they leave an owner deposed two terms ago uncut. The spec's last step, 'D has a single writer', becomes 'all legs get the same writes in the same order', and raid1's own writes (read-error repair, rebuild, resync) sit outside the order rule. Commands that span owners are no longer all-or-nothing.

**Reasoning.** READ just now in the spec, section 5.1 steps 3 to 5: 'So seq(Y) > ticket(X)', 'B finds seq(Y) (or a floor above it) on X's blocks', 'D has a single writer. So Y lands last.' Inside one term I re-ran the argument per child range: the component for owner O in X's slot is a past value of O's counter, Y's seq at O is assigned after the host sent Y, so the comparison works for every block O owns, also when raid0 splits one command over two owners. It stops working when Y was accepted by another admission state than the one that judges X: that is claim D1's hole and breaking schedules 1 and 4. READ in SPDK: module/bdev/raid/raid1.c raid1_read_other_completion: 'try to correct the read error by writing data read from the other base bdev', a write that never passes admission (schedule 7). Spec section 12 promised for deallocate 'accept with one seq, or refuse as a whole'; A10 gives that up.

## Schedules that break the amended design

### An owner deposed two terms ago is never cut (A4 cuts only 'the old owner') (confidence high)

**Steps.** 1. Term T1: CN1 owns slice S; legs L1, L2, L3 are all in sync. CN1 loses etcd but still reaches the three disk nodes and its hosts. 2. etcd issues T2 to CN2. CN2 crashes before it cuts CN1 anywhere. 3. etcd issues T3 to CN3. Following A4, CN3 removes host CN2 at DN1 to DN3. CN2 has no association there, so all three confirm at once. CN3 reads the in-sync set {L1,L2,L3}, sets its floor and serves. 4. CN1 was never cut. It holds all three legs, so under A5 every write it admits is taken by every leg of its recorded set and is acknowledged. Hosts on the direct CN1 path, and relays not yet re-routed, keep writing through CN1; other paths write through CN3. 5. The host writes Y (block b) through CN3: acknowledged. A delayed X for b arrives at CN1 with a ticket that is valid in CN1's own counter space; CN1 accepts it and it lands on all legs after Y. Variant: CN2 did serve, on L1 and L2 only (DN3 unreachable); CN3 later rebuilds L3 while CN1 still writes to it.

**Outcome.** Two admission states order writes to the same blocks. A superseded write lands after its superseder, acknowledged writes are lost, and both lvol stores allocate clusters on the same legs. In the variant L3 differs from L1 and L2 behind the rebuild cursor and nothing detects it.

**Missing rule.** The cut must remove every earlier term, not only the predecessor. A disk node admits exactly one term per leg (the identity a controller node presents carries the term), keeps that across its own restart, and the cut is confirmed on a leg before that leg is used or rebuilt (A7 too).

### Stale read from a deposed owner through an uncut leg (confidence high)

**Steps.** 1. T1: CN1 owns S on L1 to L3. CN1 loses etcd, DN1 and DN2 but keeps DN3 and its host connections. 2. etcd issues T2 to CN2. CN2 cuts CN1 at DN1 and DN2 (confirmed). DN3 does not confirm, so L3 stays out, as A4 allows; two confirmed legs make the quorum. CN2 swaps the in-sync set to {L1,L2} and serves. 3. The host writes W (block b) through CN2 or through a relay: W is on L1 and L2 and is acknowledged. 4. Round robin sends the next read of b to CN1, whose path is still up and optimized. CN1's raid1 gets errors from L1 and L2, reads L3 (raid1.c raid1_read_other_base_bdev) and completes the read with success. A relay that still routes S to CN1 does the same.

**Outcome.** The host reads the old data after its write was acknowledged. No ticket, epoch or floor is involved, because reads carry none.

**Missing rule.** Reads need fencing too. Either every leg the old owner could still reach confirms the cut before the new owner acknowledges its first write (no quorum shortcut), or the owner holds a lease that it checks before serving and that the new owner waits out, or each read is confirmed on a majority of legs. The first costs availability; the second brings back the timer the spec wanted to avoid.

### Legs differ after an unclean stop of the owner with no owner change (confidence high)

**Steps.** 1. CN1 owns S; the in-sync set is {L1,L2,L3}. Write W (block b) is admitted and sent to all legs. 2. CN1's process crashes after DN1 applied W and before DN2 and DN3 received it. Nothing was acknowledged. 3. CN1 restarts and keeps S: new term (A2), new floor (A3), old associations drained. The recorded set is still {L1,L2,L3}: no shrink happened, so A5 and A7 have nothing to say, and the owner did not change, so A6 as worded does not apply. SPDK raid1 has no resync and starts with all three legs. 4. The host got an error for W and does not rewrite b (the application gave up, the host crashed with it, or W was the lvol store's own metadata write). Variant without a crash: a network blip fails W on all three legs after one applied it, and the implementation shrinks the set only when it needs to acknowledge.

**Outcome.** L1 holds W; L2 and L3 hold the old data. Reads go to the least-loaded leg, so block b changes from read to read. If b is lvol metadata, the store reads different versions from different legs at the next load. Nothing records the difference.

**Missing rule.** A6 must not depend on an owner change. After any unclean stop of the owner process, and for any write whose result on a leg is unknown while that leg stays in the array, the legs are made equal from one chosen leg before the slice serves again. That needs a durable 'writes may be in flight' mark per slice, or a dirty-region log.

### Floor created before the old owner is cut (confidence medium)

**Steps.** 1. S is owned by CN1 (T1). CN2 is running and owns other slices. 2. etcd issues T2 for S to CN2. CN2 creates S's admission state at once: floor F = ++counter. It starts the cuts at the disk nodes, which take time. 3. Before any disk node confirms, CN2 completes an unrelated command on host queue q, slot k; the slot stores CN2's own counter value v, and v >= F. 4. The host sends X (block b, old data) on q, slot k, to CN2. The packet is delayed in the network. 5. The host gives up on that path and sends X again and then Y (block b, new data) through CN1. CN1 still has all its legs, so A5 lets it acknowledge Y. 6. The cuts complete; CN2 loads the slice and serves. 7. X arrives. Its ticket v is not below F and the index is empty, so CN2 accepts it.

**Outcome.** X lands on all legs after Y. The acknowledged Y is lost.

**Missing rule.** An order between A3 and A4/A5: a slice's floor and term come into existence only after the last cut is confirmed and the in-sync set is swapped under the new term; until then the node's current value for that slice is invalid. The new owner must also read the in-sync set no earlier than the etcd revision that made it owner.

### SPDK's raid superblock contest lets the stale leg win (confidence medium)

**Steps.** 1. T1: CN1 runs raid1 with superblock on L1 to L3, sequence number n. 2. T2: CN2 cuts CN1 at DN1 and DN2; DN3 does not confirm. CN2 starts on L1 and L2 (new code is needed for that degraded start; its natural form marks L3 missing, sequence n+1). 3. CN1, still getting writes, sees L1 and L2 fail. Each failure writes a superblock to the legs CN1 still reaches (bdev_raid_sb.c raid_bdev_write_superblock: 'sb->seq_number++;'). L3 now says L1 and L2 failed, sequence n+2. 4. Later DN3 is reachable again and CN1 is cut there. Before L3 is wiped and rebuilt, CN2's process restarts or S moves to CN3. 5. The new process attaches all three legs. SPDK examines L3 first, or while the array built from L1 is still configuring: the higher sequence wins (bdev_raid.c raid_bdev_examine_sb: 'remove and then recreate the raid bdev using the newer superblock'), the array goes online on L3 alone, and L1 and L2 are re-added ('Re-adding bdev %s to raid bdev %s.') and rebuilt from L3.

**Outcome.** L1 and L2 are overwritten with L3's stale image. Every write acknowledged since T2 is lost. The legs are equal afterwards, so nothing looks wrong.

**Missing rule.** The in-sync set in the control plane must be the only authority on membership. SPDK's superblock-driven assembly and automatic re-add must be switched off or made term-aware, and a leg outside the recorded set must have its superblock wiped, or never be shown to the raid module, until it is rebuilt from an in-sync leg.

### A slice returns to a node whose old stack is still alive (confidence medium)

**Steps.** 1. T1: CN1 owns S: raid1 on L1 to L3, lvol store loaded. 2. CN1 is isolated for some seconds (no etcd, no disk nodes, no hosts). etcd issues T2 to CN2. CN2 removes host CN1 at the three disk nodes, takes over, allocates clusters for new thin-lvol writes and acknowledges them. 3. No I/O reaches CN1, so its raid1 and lvol store stay in memory with T1's allocation map. 4. CN2 dies. etcd issues T3 to CN1, which never restarted. Following A4, CN1 has CN2 removed and itself allowed again at the disk nodes. 5. CN1's old connections come back under the same host NQN (bdev_nvme reconnects, or the takeover code resets them; spec 10.5 asks for a stable NQN). The old raid1 and lvol store are live on all legs. 6a. A host write for S reaches CN1 before the takeover code replaced the old stack: the old lvol store allocates a cluster that CN2 already used; all legs take the write; A5 is satisfied; it is acknowledged. 6b. Or the takeover code deletes the old raid bdev: the lvol store unloads and writes T1's bitmaps and 'ctx->super->clean = 1' (lib/blob/blobstore.c bs_unload_write_used_clusters_cpl); the next load trusts a clean store and skips recovery.

**Outcome.** Clusters allocated in T2 are handed out twice or orphaned. Acknowledged T2 data is overwritten or lost, while the legs agree with each other.

**Missing rule.** A node that lost a slice must destroy its whole stack for that slice (admission state with its parked writes, lvol store, raid) without writing, before any disk node admits it again. The safe form is an identity per term at the disk node, so associations of an old term can never come back. A3 resets only floor and index.

### raid1's read-error repair write overtakes a host write (confidence medium)

**Steps.** 1. CN1 owns S; the legs are equal. A host reads block b. raid1 picks L1; L1 returns a read error (a media error) but stays usable. 2. raid1 reads b from L2 and gets the old data D0 (raid1.c raid1_read_other_base_bdev). 3. Before that completion is processed, a host write W (b = D1) is admitted. No write is in flight on b, so the order rule lets it go, and raid1 sends D1 to L1, L2 and L3. 4. raid1 now repairs L1: it writes the read buffer, D0, to L1 (raid1.c raid1_correct_read_error, no range lock). This write is submitted after W's write to L1 and lands after it. 5. W succeeded on all legs and is acknowledged.

**Outcome.** L1 holds D0; L2 and L3 hold D1. An acknowledged write is missing on one leg and reads return D0 or D1 depending on load. No record of the difference.

**Missing rule.** Every write that raid1 makes on its own (read-error repair, and likewise any resync or restore copy) must go through the same per-range order as host writes, or be switched off. Today the order rule covers only writes that passed admission, and reads are not in the in-flight set.

### Quorum met by legs that are not in the in-sync set (confidence low)

**Steps.** 1. T1: CN1 owns S. L1 and L2 fail one after the other; CN1 durably shrinks the in-sync set to {L3} and goes on acknowledging writes on L3 alone. L1 and L2 come back but are not yet rebuilt. 2. CN1 loses etcd. etcd issues T2 to CN2. CN2 cuts CN1 at DN1 and DN2 (confirmed); DN3 is unreachable from CN2. Two confirmed legs satisfy A4's 'quorum of confirmed legs'. 3. CN2 makes L1 and L2 equal from one of them (A6), swaps the in-sync set to {L1,L2} under T2 and serves. 4. CN1 still reaches L3, which is its whole recorded set, so A5 lets it go on acknowledging.

**Outcome.** Everything acknowledged since the shrink exists only on L3 and is gone for hosts served by CN2. Two owners acknowledge writes at the same time.

**Missing rule.** Replace 'a quorum of confirmed legs' by: the new owner's legs include at least one confirmed leg of the recorded in-sync set, that leg is the resync source, and the set only shrinks by compare-and-swap or grows after a finished rebuild. A strict reading of A7 already forbids step 3; A4 as worded allows it, so the two rules pull apart.

### Block-to-slice mapping changes while a child write is still on its way (confidence low)

**Steps.** 1. A volume is raid0 over slices S1 to S4. A host write X to block b reaches relay CN3, which splits it; the child for S2, offset o, is delayed inside CN3 or on its link to the owner. 2. The host gives up; the copy of X and later writes go through other paths. 3. The volume is re-laid out to five slices. (A grow that keeps the slice count and only enlarges each slice does not move existing blocks: raid0.c raid0_resize. This is the other kind.) After the move, offset o of S2 holds volume block b2. 4. The delayed child arrives at S2's owner. Its ticket is valid, the owner did not change, and nothing newer was written at offset o, so it is accepted.

**Outcome.** X's data lands in block b2, an unrelated block. Wrong data that nothing detects.

**Missing rule.** A layout generation must be part of every slice's term: changing the mapping gives every slice a new term and a new floor (A2, A3), so children split under the old layout are refused. The same floor bump is needed for any step that replaces a slice's content outside admission, such as a restore or rollback.

## Are the amended rules sufficient?

Not sufficient as worded.

What holds: inside one ownership term and one block-to-slice layout, the ticket check with per-owner components is sound. I found no way to get a superseded write past admission there.

What fails is around it, where A2 to A7 are meant to protect:
- fencing names only the predecessor (schedule 1);
- reads are not fenced at all (schedule 2);
- legs are made equal only on an owner change (schedule 3);
- no order is set between creating the floor and finishing the cut (schedule 4);
- SPDK's own superblock logic and repair writes act outside the rules (schedules 5 and 7);
- a node can regain a slice with its old stack alive (schedule 6);
- 'quorum' is the wrong test next to a recorded in-sync set (schedule 8).

Rules to add:
(a) A disk node admits exactly one term per leg; the cut removes every other identity, is confirmed before the leg is used or rebuilt, and survives a disk node restart.
(b) Reads are fenced: all reachable legs cut before the first acknowledgment, or a lease, or a majority check per read.
(c) A slice's floor and term are created only after the last cut is confirmed and the in-sync set is swapped; the set is read at or after the revision that granted the term.
(d) The new owner's legs include a confirmed leg of the recorded in-sync set, and that leg is the resync source; drop 'quorum'.
(e) Legs are made equal after any unclean stop and after any write with an unknown result on a leg that stays.
(f) The control plane's set overrides SPDK's raid superblock: no automatic assembly or re-add.
(g) raid1's own writes obey the per-range order or are disabled.
(h) A node destroys its stack for a slice, without writing, before it is admitted again.
(i) Fix which epoch a component carries (see other findings).
(j) Put a layout generation in the term if the mapping can change.

Tried without finding a break:
- Relay restart: slot tables die with the host connections; start tickets come from a fresh sync.
- Owner restart, for tickets: safe given a new term bound to the component.
- Host connected to a standby before promotion: A3's floor refuses its old own-counter values.
- Deallocate and write zeroes over several owners: not atomic, but safe per block.
- A write parked at a deposed owner: it can only reach uncut legs and cannot be acknowledged, which reduces to schedules 1 and 6.
- A late write on a leg dropped by the same owner: blocked by the duplicate-host check, given one listener and a fixed host ID; bdev_nvme with bdev_retry_count 0 keeps nothing queued (bdev_nvme.c, bdev_nvme_io_complete_nvme_status and bdev_nvme_io_complete).
- The window between two cuts: nothing acknowledged is lost if the term changes first; the legs differ and A6 handles that. The deposed owner's lvol metadata writes in that window are unacknowledged, and each leg alone stays a crash-consistent image.
- The snapshot barrier: stays crash-consistent.
- Grow-in-place resize: the raid0 mapping of existing blocks is unchanged.

## Other findings of this reader

- A1 and A2 do not fit together as worded: a slot component is per owner, the epoch is per slice, and one owner holds many slices with different terms. Taken literally, a write to slice S is refused whenever the last value from that owner came from another of its slices (fail closed, but constant refusals). Two workable forms: per-slice components, or component = (owner process incarnation, counter) stored at sampling time with the slice term checked separately as a fencing token. Both need the ordering rule of schedule 4.
- A9's '64 bits plus epoch in every completion' does not fit a standard completion. READ: include/spdk/nvme_spec.h struct spdk_nvme_cpl has cdw0 and cdw1 (64 bits in all), and the target zeroes sqid (lib/nvmf/ctrlr.c _nvmf_request_complete: 'rsp->sqid = 0;'). The stock path also carries only cdw0 up from a bdev (lib/nvmf/ctrlr_bdev.c nvmf_bdev_ctrlr_complete_cmd: 'response->cdw0 = cdw0;'). The epoch must travel another way (sync at connect and at namespace attach) or take bits from the counter.
- The spec's implementation map (section 13) does not carry over to raid0 on the relay. READ: module/bdev/raid/bdev_raid.c raid_bdev_io_type_supported allows only READ, WRITE, FLUSH, UNMAP and RESET, so there is no NVMe passthrough through raid0 and Write Zeroes is emulated by the bdev layer as plain writes. include/spdk/bdev.h: spdk_bdev_unmap_blocks, spdk_bdev_write_zeroes_blocks and spdk_bdev_flush_blocks take no per-I/O options, and spdk_bdev_ext_io_opts carries only nvme_cdw12 and nvme_cdw13. Ticket fields for writes, write zeroes and deallocate need new code in the bdev API, raid0 and bdev_nvme.
- A8's 'refused once' is optimistic. While the new owner cuts, resyncs and loads the lvol store, every write to that slice is refused or fails on every path. With ACRE the five same-path retries are immediate (the spec sets CRD = 0) and can all be used up in that window, which ends in an I/O error. During a takeover writes should be held, or answered with a retry delay.
- A5 puts etcd on the write path at every leg failure: no acknowledgment before the compare-and-swap, so an etcd outage plus one leg failure stalls the slice. A6 with a full resync keeps the slice offline for the whole copy at every unclean change, because the lvol store loads only after the legs are equal. A dirty-region log is new code; SPDK has none.
- Fencing facts READ in SPDK 26.09. nvmf_subsystem_remove_host acts on (subsystem, host NQN) (lib/nvmf/subsystem.c nvmf_subsystem_has_ctrlr: 'strncmp(ctrlr->hostnqn, hostnqn, sizeof(ctrlr->hostnqn)) == 0'), so cutting one slice without cutting the same node's other legs on that disk node needs one subsystem per leg, or the namespace-level nvmf_ns_remove_host (its drain behaviour not checked). The RPC answers true only when no controller of that NQN is left and an error on timeout (lib/nvmf/nvmf_rpc.c: 'Timeout reached during host removal'), so a timeout cannot be taken for a confirmation. The duplicate-host check is per (subsystem, listener, host ID) (subsystem.c nvmf_subsystem_add_ctrlr), and the initiator's host ID is random per process (lib/nvme/nvme.c: 'spdk_uuid_generate(&g_spdk_nvme_driver->default_extended_host_id);').
- A1 to A11 contain no lease. Writes do not need one once fencing is complete (A4 for all earlier terms, plus A5). Reads do (schedule 2). The spec's 'no timers' property therefore does not extend to reads on replicated legs, unless every reachable leg is cut or each read is confirmed on a majority of legs.
- On a term change a relay must replace its last-seen value for that owner together with the epoch, in one atomic step. Merging with max() across an owner restart keeps the old, larger counter under the new epoch: the same kind of unreached value as in D4.
- A write the host gave up and never sent again can still land much later if nothing newer covers its blocks; a host that read the block in between sees it change. The spec lists reads as a non-goal, and Linux multipath normally re-sends, which makes the late copy refusable. The opinion should state this limit openly.
- The cut must survive a disk node restart: if the disk node rebuilds its allow-list from a stale copy, a deposed owner is admitted again. Separately, a disk node that loses power with a volatile write cache can come back with acknowledged but unflushed writes missing on its leg while raid1 still counts the leg as in sync; a disk node restart should send that leg through a resync. Both are outside the ticket design but inside 'legs differ without detection'.
- A11: the three-step barrier gives a crash-consistent snapshot, and it stays consistent even if one owner admits writes during the barrier, as long as every snapshot is taken while the other barriers are up. It must be tied to terms (an owner change during the barrier aborts it), and it can hang on a write with an unknown result.
