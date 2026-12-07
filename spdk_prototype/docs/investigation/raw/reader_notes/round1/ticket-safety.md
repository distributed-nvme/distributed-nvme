# Working notes: ticket-safety

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: safety of the ticket design (ticket-admission-spec.md) when used in the plan's topology
(every CN owns its own slice and relays the others; raid0 per volume on every CN; thin lvol on
raid1 over three NVMe-oF legs).

Sources read
- Spec: docs/investigation/context/ticket-admission-spec.md (all 560 lines)
- SPDK 26.09.0: spdk-26.09
  lib/nvmf/{ctrlr.c,ctrlr_bdev.c,subsystem.c,nvmf.c,nvmf_rpc.c,tcp.c}, lib/bdev/bdev.c,
  include/spdk/{bdev.h,nvme.h,nvmf.h,blob.h}, module/bdev/raid/{raid0.c,raid1.c,bdev_raid.c,
  bdev_raid_sb.c,bdev_raid.h,bdev_raid_rpc.c}, module/bdev/nvme/bdev_nvme.c,
  module/bdev/lvol/vbdev_lvol.c, lib/blob/blobstore.c, lib/nvme/{nvme.c,nvme_ctrlr.c,
  nvme_qpair.c,nvme_tcp.c,nvme_pcie_common.c}
- dnv docs: doc/human/{introduction.md,scope.md,core_glossary.md,operations.md},
  doc/llm/architecture.md

Basis tags used below: [V] verified in source, [I] inferred from source, [M] from memory,
not checked here, [NF] looked for and not found.

Not verified here: anything about the Linux host driver (no kernel tree in the given paths).
Where I rely on Linux behaviour I say [M] or cite the spec's own "verified" list (spec s.18).

---------------------------------------------------------------------------------------------
## Part 1. The four-node model (A host, B admission, C relay, D disk)

### 1.1 Re-derivation
Premise P (ticket validity): ticket(X) is a value B's counter had reached before A sent X.
Let Y supersede X: sent(X) < finished(X) < sent(Y) < accepted(Y).
seq(Y) = ++counter at accepted(Y), so seq(Y) > every value the counter had before, so
seq(Y) > ticket(X) (strict).
Case 1, X checked after Y accepted: the index holds, for each block, the newest accepted seq or
a floor above it. newest >= seq(Y) > ticket(X): refused (REJECT_NEWER or REJECT_FLOOR).
ticket == floor is correctly accepted: a write with seq == ticket(X) was accepted before A sent X
and cannot supersede X.
Case 2, X accepted before Y: seq(X) < seq(Y), Y is in the in-flight set behind X and is sent only
when X is resolved. Resolved = D answered success, or the B-D association was re-established
under rule 10.5 (old association's I/O finished at D before the new one is admitted). So on D,
X is applied before Y or never.
Across a restart of B: old-epoch tickets are refused by the epoch check; writes of the old
process are finished or dead before the new B serves (10.5 + 10.6).
Nothing in the argument uses a timer. I agree with spec s.5.1. The argument is sound given P,
a unique epoch per B incarnation, and rule 10.5 at D.

Where does P come from: slot proof (s.6.1). Target sends the completion for key k at value v
(sampled before the send). A rule-abiding host sends the next command with key k on this queue
only after it received that completion. So that command was sent after v. First use of a slot:
value at the Connect response.

### 1.2 Attempts to break it

(a) Abort command. SAFE.
  SPDK TCP target: for a request not yet executing it sets status ABORTED_BY_REQUEST, moves it
  to READY_TO_COMPLETE and processes it, then completes the Abort command itself:
  tcp.c:3609-3612 and 3633 [V]. For an executing request it calls the bdev abort and the request
  completes through the normal path (tcp.c:3600-3607) [V]. In both cases the aborted command's
  own completion is produced before the Abort's completion, and the host may reuse the CID only
  after it has that completion. Slot rule untouched.
  Side notes:
  - the first path does not pass _nvmf_request_complete(), where the spec puts on_completion
    (s.13). The slot then keeps its older value: still a valid ticket. on_command never ran for
    that request either (it never reached spdk_nvmf_request_exec), so no stale open[] flag. [I]
  - a write aborted after B submitted it to D is "unknown" (spec pitfall 5). With the pseudo-code
    of 10.3 that starts a reset of the B-D association. So a host that sends Abort commands can
    make B reset its link to D at will. Linux does not send Abort on fabrics [M], but the spec
    wants to be safe with any host. Suggest: answer Abort for write-type commands with "not
    aborted".
(b) Connection teardown. SAFE.
  SPDK does not cancel executing I/O on disconnect; the queue is destroyed only when its
  outstanding list is empty: nvmf.c:1732-1742, ctrlr.c:5357-5367 [V]. A command that arrives or
  executes late on the old queue carries the old slot value (valid for it) and is refused if
  superseded. Parked writes must be resolved without sending at disconnect (spec 10.3); stock
  SPDK has no hook for that, new code.
(c) Reconnect that creates new queues. SAFE with a standard host.
  New queue = new slot table, start ticket sampled at the Connect response. SPDK flips the queue
  to ENABLED and completes Connect in one function (ctrlr.c:265 and 277) [V]; a command that
  arrives while the state is CONNECTING is rejected (ctrlr.c:5692-5697) [V]. A host that
  pipelines I/O behind Connect without waiting for the response would get an invalid start
  ticket; NVMe-oF forbids that and Linux waits [M].
(d) Completion sent by the target, never received by the host. SAFE.
  The stored slot value is only ever used by a later command with the same key on the same
  queue. Such a command exists only if the host received the completion (in-order reliable
  transport). If the connection died instead, the slot value is never used.
(e) Sample, then send. SAFE and needed.
  _nvmf_request_complete() sets rsp->cid (ctrlr.c:5463) and hands the request to the transport
  later (ctrlr.c:5549) on the queue's thread [V]. Any older sample is valid too, so relaxed
  atomics are fine. Sampling after the send would be wrong, as pitfall 2 says.
(f) Relay's last_seen. SAFE in principle, two defects in the text.
  A value C got from B is a value B's counter reached before C sends any later completion.
  Defect 1: the pseudo-code of 10.2 does
      C.last_seen.counter = max(C.last_seen.counter, cpl.counter)
  before it tests "cpl is a local failure (link)" (spec lines 252-255). Locally made completions
  carry cdw0 = 0: nvme_qpair.c:632-636 (memset 0), nvme_tcp.c:1271-1275 (cpl = {}) [V]. Flush on C
  is also completed locally by bdev_nvme by default (bdev_nvme.c:3441-3445) [V], yet the spec says
  "Reads and Flush ... completions still update last_seen" (line 266).
  With 64 bits a zero is harmless under max(). With the 32-bit rebuild of s.9 it is not, see (k).
  Defect 2: max() does not check which epoch/association the completion belongs to, and the
  (epoch, counter) pair must change as one unit. A straggler value from the old epoch written
  into the new epoch's counter gives a value B has not reached. SPDK closes old qpairs before the
  reconnect, so I see no real path for a straggler off the wire [I], but the rule should be
  stated: update only from completions that came off the wire on the current association.
(g) Relay crashes or restarts. SAFE.
  Its held writes die with it. Writes already forwarded carry valid tickets and go through
  admission. New C syncs before it accepts hosts (10.1). A stalled-then-resumed C is the main
  case (E2) and is refused.
  Also: a resend by C with the SAME ticket is safe, not only useless: if the first copy was
  accepted it raised the index above the ticket, so the copy is refused; if not, the copy is
  judged like the first. So "C never resends" is a liveness rule, not a safety rule. [I]
(h) Index eviction and floor. SAFE. Invariant holds; ticket < floor refused; equal accepted
  (correct). One gap: the only initial floor the spec gives is 0 at process start (10.6). For
  admission state created later in a running process (namespace re-attached after controller
  loss, hot-add, resize/revert) floor must start at the current counter (bumped), otherwise old
  same-epoch tickets meet an empty index and pass. In the four-node model this needs B's bdev
  for D to be removed and re-added without a restart of B. In the plan it happens at every
  owner change. [I]
(i) Restart of B, epoch. SAFE if the epoch is really unique and 10.5 holds.
  - "start time in seconds" (spec line 142) is not unique: clock stepped back, two starts within
    a second. A repeated epoch voids the epoch check once the new counter passes old values. Use
    a persisted counter or a number issued by the control plane.
  - 10.5 in SPDK: dup_host_policy compares host ID and listener (subsystem.c:3011-3016) [V]; the
    old controller leaves the list only after its last queue is gone, and a queue goes only when
    its outstanding list is empty (nvmf.c:1554-1570, 1732-1742; ctrlr.c:783-785) [V]. Default
    policy is ALLOW (nvmf.c:525) [V]. The initiator's host ID is a random UUID per process start
    (nvme.c:575, nvme_ctrlr.c:186-188) [V] and the bdev_nvme attach RPC has no host-ID parameter
    (only hostaddr/hostsvcid; bdev_nvme_rpc.c:618-636) [V]. So today a restarted B is a different
    host ID and D does NOT hold it back. The spec lists this as missing work (line 421). Until it
    exists, 10.6 does not hold.
(j) In-flight order and unknown results. SAFE.
  Checked: partial overlaps, chains of dependents, hold-time expiry (the expired write's index
  entry stays: conservative), late failures after the generation bump (start another reset:
  safe). One hardening: w.d_gen should be the incarnation of the connection the request really
  went out on. A counter bumped in the reset-complete callback can lag the reconnect by a few
  microseconds: a write sent on the new connection but stamped with the old number would be
  resolved by the pending callback. I could not turn this into a stale write without a second
  local-only failure inside that window, but the rule should be exact. [I]
  bdev_nvme: with bdev_retry_count = 0 nothing is resent (bdev_nvme.c:1716-1719, 1756) [V];
  default 3 (line 285) [V]; no timeouts by default (timeout_us = 0, action none, lines 272-274) [V].
  The NVMe driver's own retry is used by the PCIe transport only (nvme_pcie_common.c:729-744) [V].
(k) Rebuilding 64 bits from 32. NOT SAFE as written.
  full = last_seen + (int32)(dw0 - (u32)last_seen) picks the value congruent to dw0 nearest to
  last_seen. It equals B's value only when |true - last_seen| < 2^31.
  - dw0 = 0 from a local completion, low 32 bits of last_seen > 2^31: full = next multiple of
    2^32 above last_seen, i.e. up to 2^31 above B's real counter. max() keeps it. All tickets from
    C are then "impossible" (REJECT_EPOCH) until B's counter catches up, and after that they pass
    although they do not predate the host's send. This happens half of the time (whenever the
    low word is in the upper half) at the first C-B link reset with I/O in flight, if the
    pseudo-code order of 10.2 is followed.
  - an old completion delayed by more than 2^31 accepted writes while last_seen advanced gives
    the same overshoot. Far-fetched (36 minutes at 1 M writes/s) but not "never".
  Fix: carry epoch and all 64 bits in every wire completion (extend the bdev API:
  spdk_bdev_io_get_nvme_status returns cdw0 only, bdev.c:8325-8360 [V]; bdev_nvme passes only
  cpl->cdw0, bdev_nvme.c:1079-1080 [V]). Drop the rebuild.
  Also: with NVMe/TCP "C2H success" optimisation a successful read carries no response capsule,
  so reads cannot refresh last_seen unless that option is off on B. [M]
(l) Write Zeroes, deallocate. SAFE at the nvmf layer of the four-node model.
  DSM ranges are processed one by one below the hook (nvmf_bdev_ctrlr_unmap), so the check must
  sit above that loop, as the spec says.
(m) Bypass paths the spec already names: zero-copy (ctrlr.c:5294-5296), fused commands
  (ctrlr.c:5264-5265 returns before the opcode switch), raw passthrough (ctrlr.c:5338-5345,
  blocked by disable_command_passthru) [V]. They must be closed in code, not only "not
  advertised".
(n) No reused-CID check in the target: spdk_nvmf_request_exec just appends to
  qpair->outstanding (ctrlr.c:5767-5768) [V]. Matches the spec.

Result of Part 1: I found no schedule that breaks s.5.1 inside the model when the rules are
followed. The defects are at the edges: (k)+(f) 32-bit rebuild and local completions, (h) floor
of admission state created after start, (i) epoch source and host ID.

---------------------------------------------------------------------------------------------
## Part 2. The plan's topology

Model assumptions the plan breaks:
 1. one B per namespace, identified by a process epoch  -> owners change between running processes
 2. one association from B to one disk D                 -> thin lvol on raid1 over 3 legs
 3. C forwards the raw command to one B                  -> raid0 splits, several owners
 4. admission sits in the nvmf target of B               -> direct writes enter through raid0

### (a) Several owners, vector tickets
- Each slot holds one ticket per owner node; current value on node M = (M's own epoch:counter,
  last value seen from each other owner).
- Validity holds per component: each component is a value that owner's counter reached before M
  sent the completion that stored it. Each block has one owner at a time, so s.5.1 applies per
  block. [I]
- Not enough alone:
  * owner change. Epoch is per process start (spec line 142), new index has floor 0 (line 350).
    Case 1: a standby that has run for weeks takes slice S. Relay slots hold that node's
    component (its epoch, some old value). A write Z for S that the host gave up before the
    takeover, still held on a relay, is forwarded to the new owner with that component. Epoch
    matches, index empty, floor 0: accepted. It lands over Y, which the old owner had accepted
    and acknowledged. Stale write.
    Case 2: S goes N1 -> N3 -> N1 with N1's process never restarted. Tickets from N1's first
    term pass the epoch check in its second term. Same result.
    Fix: epoch = ownership term of the slice, issued by etcd in the promotion transaction
    (unique across nodes and terms), carried per component; and on every creation of a slice's
    admission state floor = ++counter. Why the bump and not just "current counter": an idle
    standby's counter can sit at one value for weeks, so a ticket equal to it can be older than
    the takeover.
  * which host associations to drop when one owner's epoch changes: by the letter of 10.2
    (lines 259-263) every relay that learns the new epoch drops ALL its host associations,
    because any slot may hold the old component. In the plan that is every other active CN, for
    every host of the pool, in the same moment. See (f).
    It is not needed for safety: a slot with an old component gets one refusal, and the refusal's
    completion stores a fresh, valid value. What is not allowed is to refresh the start ticket of
    a live queue (commands already in transit would get a value that does not predate them).
    So: per-slot invalidation (mark the component unset, refuse locally once) instead of drops.
- Freshness: a relay's value for owner N moves only when N answers it. Idle relay-owner pairs
  give old tickets and so refusals. Needs the periodic sync.
- The ticket component must be chosen for the node the child is really sent to. If relays reach
  a slice through bdev_nvme failover between old and new owner, that choice happens inside
  bdev_nvme at send time.

### (b) raid0 splits one host write
- raid0 asks the bdev layer to split at strip boundaries (raid0.c:390-392) and fails an I/O that
  still spans a strip (raid0.c:95-99) [V]. So one host write becomes several child writes to
  different owners.
- On a child failure the split stops creating new children, lets the outstanding ones finish,
  and fails the parent (bdev.c:3615-3621, 3627-3630) [V]. Children already accepted are applied.
- Safety per block holds: each block is checked by its owner with that owner's component.
- The host must be told the command failed with the retryable refusal status. The range then
  holds new data in some strips and old data in others until the retry. From memory, NVMe makes
  no promise about the content of the range after a failed write, and gives atomicity only up to
  the advertised atomic write unit [M]. SPDK advertises nawupf = npwg, one physical block
  (ctrlr_bdev.c:172-182) [V], far below a strip, so no advertised promise is broken.
- The retry meets its own first attempt: the accepted child raised that owner's index, so the
  retry needs a ticket at least that fresh. It gets one only if the retry uses the same slot
  (linux slot key, same tag) because the parent completes after all children, when the relay has
  already seen each child's counter. With the standard key on Linux the retry uses another CID,
  an old ticket, and is refused again (spec E4, line 460): now by its own half-write.
- "Refuse as a whole" for multi-range deallocate (spec line 383) is impossible across owners.
  Deallocate is a hint, so partial effect is acceptable, but the spec text must change.
- Write Zeroes: raid does not support it (bdev_raid.c:1056-1068) [V], so the bdev layer turns it
  into plain writes of a zero buffer (bdev.c:6935-6937) [V]. Tickets must reach those generated
  writes too.

### (c) Admission below raid0, tickets inside bdev I/O
- A direct host write on the owning node goes nvmf -> raid0 -> slice lvol. It never passes the
  slice's own NVMe-oF namespace. So admission must be a bdev-layer module on top of each slice
  lvol (or inside lvol), fed from two sides: the local raid0 (ticket from the local slot table)
  and the slice namespace exported to the other CNs (ticket from CDW2/3/14).
- Section 13's map does not fit:
  * passthrough subsystem: only bdev_nvme namespaces (subsystem.c:2635-2638) [V]; only bdev_nvme
    sets bdev->nsid (bdev_nvme.c:4736) [V]. The relay exports a raid0. And a raw command cannot be
    split by raid0 anyway.
  * the ticket has to ride in the bdev I/O: spdk_bdev_ext_io_opts has memory domain, metadata,
    accel sequence, DIF mask, cdw12, cdw13 (bdev.h:284-311) [V]; the split path copies exactly
    those (bdev.c:3275-3285) [V]; raid0 builds new opts with memory domain and metadata only
    (raid0.c:121-124) [V]; the NVMe driver's per-I/O opts have no cdw2/cdw3/cdw14
    (nvme.h:688-712) [V]. unmap and write-zeroes bdev calls take no opts at all
    (bdev.c:3289-3299) [V].
  * the way back: raid0 turns any child failure into plain FAILED (raid0.c:48-51,
    bdev_raid.c:680) [V], so the refusal status and the owner's counter are lost before nvmf. On
    success the counter is dropped as well.
  So: changes in bdev core, raid0, bdev_nvme, lib/nvme, nvmf target, plus the new admission
  module. This is a fork of the SPDK I/O path, not hooks in ctrlr.c.
- "One atomic step per namespace": the same namespace is driven from every poll-group thread
  (per-group channel, ctrlr.c:5253-5262) [V], and the local raid0 adds more submitters. Either a
  spinlock per slice lvol on every write from every core, or all admissions of a slice on one
  thread (two thread hops per write). Parked writes resume by message to their own thread.
- Below admission, a thin lvol serialises cluster allocation per channel: "Queue this user op
  ... re-executed when the outstanding cluster allocation completes" (blobstore.c:2896-2901) [V]
  and persists the mapping on the metadata thread before the data write runs
  (blobstore.c:2988-2990) [V]. Fine for ordering (overlapping writes are already serialised by
  the in-flight rule) but it is latency inside the "in flight" window.

### (d) Below the admission point
What the spec needs from "D": (P1) single writer, (P2) a failure is "unknown" until the
association is re-made, (P3) restart of B is covered by P1.

What SPDK raid1 does [V unless marked]:
- write: sent to every member that has a channel; default status FAILED; any successful member
  makes the whole write SUCCESS (raid1.c:286-289; bdev_raid.c:708-710).
- a member whose write failed: raid_bdev_fail_base_bdev() only sends a message to the app thread
  (bdev_raid.c:2415-2419); the write is completed upward right away (raid1.c:56-69). The removal
  then quiesces the array, writes the superblock on the other members, drops the channels
  (bdev_raid.c:2155-2190, 2097-2137).
- if that superblock write fails, the removal is abandoned and the member stays configured:
  "Failed to remove base bdev" ... is_failed = false (bdev_raid.c:2389-2392). I also see no
  unquiesce on that path (bdev_raid.c:2140-2152 vs 2119-2128), so the array appears to stay
  quiesced [I].
- reads go to the member with the fewest outstanding read blocks among members that still have a
  channel (raid1.c:227-233). A member whose write just failed still has its channel until the
  removal finishes.
- minimum operational members for raid1 is 1 (raid1.c:622).
- the only background process is REBUILD (bdev_raid.h:16-19). No resync, no write-intent bitmap,
  no dirty flag: grep for resync|bitmap|dirty|journal in module/bdev/raid finds nothing [NF].
- a re-added member is rebuilt in full, starting at once (bdev_raid.c:3341-3378).
- assembly from superblocks starts the array only when every member the newest visible
  superblock calls configured is present (bdev_raid.c:3359-3366, 3709-3712). Newer seq_number
  wins while configuring (3858-3872). No RPC to start with fewer (bdev_raid_rpc.c has get,
  create, delete, add_base_bdev, remove_base_bdev, set_options) [NF].

Consequences and rules:
R1 "known result" for a raid1 write = every member either took it, or is durably out of the
   in-sync set BEFORE the write is acknowledged or resolved. SPDK acknowledges first. md holds
   the write back until the failure is recorded [M].
R2 a dropped member may still receive the old write later (it is in the DN's queue or on the
   wire). Harmless while it is out. Before it rejoins: the owner's association to that DN must be
   re-made with the DN holding the new one back until the old one's I/O is finished (rule 10.5
   per leg), then rebuild. Otherwise the late write lands on top of rebuilt blocks.
R3 a failing member must stop serving reads at once, on the I/O thread, not after the async
   removal.
R4 if all members fail, the write is unknown at array level until every leg that stays a member
   has been re-made under 10.5, and the unknown ranges must be copied from one leg to the others
   (the legs may differ). The in-flight set is the dirty log while the owner lives.
R5 owner crash or promotion: legs differ on blocks with writes in flight. There is no resync.
   Reads rotate, so the same block can read old, then new, then old. The lvstore's own metadata
   is on the same mirror. Needs a persisted dirty log (or a full resync before serving) and a
   single read source until done.
R6 promotion, on every leg, before serving: cut the old owner at the DN and wait until its I/O
   there is finished; only then connect. SPDK has two ready primitives, both with a time limit:
   - nvmf_subsystem_remove_host: removes the host, disconnects its queues, polls until the host
     has no controller left, else -ETIMEDOUT "Timeout reached during host removal"
     (subsystem.c:1437-1455, 1524-1552; nvmf_rpc.c:1643-1713) [V].
   - Reservation Acquire with preempt-and-abort: marks the preempted host's outstanding I/O on
     the namespace and waits for it, 10 s limit, then completes with Command Interrupted
     (subsystem.c:2087-2122, 4296-4313, 4336-4338) [V].
   A timeout means "not fenced": the new owner must not serve from that leg.
   Same owner reconnecting: dup_host_policy + one listener + fixed host ID (see 1.2 i).
R7 one DN unreachable at promotion: that leg cannot be fenced, so it must be left out, and the
   fact must be recorded where the old owner cannot undo it (etcd, not only superblocks on the
   legs the new owner can reach). And the old owner must be unable to acknowledge writes that
   only that leg took. SPDK raid1 would acknowledge them (any-success rule, minimum 1 member).
   Rule: the in-sync set of a slice lives in etcd and changes only by a compare-and-swap that
   names the ownership term; no write is acknowledged unless every member of the recorded set
   took it; a new owner needs a quorum of fenced legs from that set.
   Stock SPDK additionally will not assemble at all with a configured member missing.
This is the class of loss dnv documents today for md ("A failover while the old primary still
serves can lose a write the host was told was done", scope.md:551-553; "A write can be lost when
the paths of a group die one after the other", scope.md:624-625). SPDK raid1 is weaker than md
here: no event counts written before the acknowledgement, no resync.
Tickets do not help with any of this. They order writes at one admission point. Two owners that
both admit for one slice are outside the argument.

Thin lvol specifics: a write's result includes its mapping update. A failed mapping write is
reverted in memory (blobstore.c:2805-2815) [V] but may be on some legs: same resync need. After
an unclean stop the blobstore replays metadata at load (clean flag, blobstore.c:5074) [V].

Timeouts: bdev_nvme has none by default. With a timeout and action reset, one slow leg write
resets the whole controller to that DN; every raid1 with a leg behind that controller loses the
member and needs a full rebuild.

### (e) Flush and reads
Flush [V]:
- lvol bdev supports WRITE, UNMAP, WRITE_ZEROES, RESET, READ, SEEK only (vbdev_lvol.c:843-860);
  no FLUSH case in vbdev_lvol_submit_request (978-1011).
- the blobstore never flushes: 0 matches for "flush" in lib/blob/blobstore.c and
  module/blob/bdev/blob_bdev.c, although struct spdk_bs_dev declares the op (blob.h:227).
- raid reports FLUSH only if every member supports it (bdev_raid.c:1021-1038).
- the nvmf target answers Flush with success at once when the bdev lacks FLUSH
  (ctrlr_bdev.c:705-713).
- bdev_nvme completes Flush locally unless enable_flush is set and the remote reports a write
  cache (bdev_nvme.c:3440-3445); default off (line 299).
So in the plan a host Flush ends at the first CN: its raid0 contains an lvol, so the namespace
has no FLUSH. Even if forwarded, it would end at the owner's thin lvol, and again at the DN's
thick lvol. Spec s.17 ("Set it on B, C and D") is not enough. Good news: nothing in SPDK's own
stack defers a commit to a flush (the mapping is written before the data write runs), unlike
dm-thin today (scope.md:465-468). The only volatile cache left is the SSD's own. Either
implement FLUSH through lvol and blobstore, or require power-loss-protected SSDs and say so.
Reads:
- four-node model: no. Nothing is cached; an acknowledged write is on D.
- plan: through a relay the read goes to the owner and to one raid1 member. Read-after-ack can
  fail in three windows, none covered by tickets (reads are a non-goal, spec line 72):
  1. member-failure window (R3): the member that missed the write still serves reads.
  2. legs not resynced after an owner change (R5).
  3. a deposed owner that a relay still uses and that still reaches one unfenced leg.
  Rule for 3: reads carry the ownership term and the owner checks a lease or the fence state.

### (f) Standby promotion
Counter, index, in-flight set are in memory only: all lost with the old owner.
New owner: fence every leg (R6), quorum (R7), resync (R5), load lvstore, new term, floor bump,
then export.
Every other CN: switch its path for that slice to the new owner. Stock raid0 cannot replace a
member: removing one deconfigures the raid0 ("This raid bdev does not tolerate removing a base
bdev", bdev_raid.c:2334-2337) [V] and with it the host-facing namespace on that CN. So the
switch must happen inside one bdev: owner and standby export the slice under one subsystem NQN
and the relay's bdev_nvme fails over between them; the controller must never be destroyed
(ctrlr_loss_timeout -1; with a positive value the controller is destructed,
bdev_nvme.c:2321-2322) [V].
Then, by the letter of spec 10.2, each relay drops all host associations and clears all slots.
Every host: the dead CN's path is gone, and the other active CNs drop theirs within the same
moment. If the host holds no path to the promoted standby yet, it has no live path. Linux then
queues the I/O while any controller is still reconnecting and fails it only when none is left or
a fast-fail limit ends [M]; reconnect comes after the reconnect delay, 10 s by the kernel's
default (dnv doc: architecture.md:10483; ctrl_loss_tmo 600 s, operations.md:7572). So a pause of
about the reconnect delay for every host of the pool at every promotion and every owner
restart. The spec's own E6 already has both paths down at once.
Without drops (per-slot invalidation): no path loss; one refusal per used slot; needs the linux
slot key, because with the standard key every Linux retry uses a new CID and so another stale
slot (spec line 460). The linux key rests on the kernel's CID layout (4-bit generation + 12-bit
tag), checked by the spec's author for one kernel version only (spec lines 118, 548). So the
plan removes the kernel from the CN and DN but adds a dependency on a private detail of the host
kernel.

### (g) Snapshots
Today: "The primary therefore quiesces the origin td's raid0 ... around the whole per-slice
sequence, so that no host write lands between two slices' messages" (architecture.md:3810-3814).
One node, one raid0.
Plan: N raid0s (one per active CN) and one owner per slice. Per-slice snapshots at different
moments give a snapshot that holds a later write (slice Q) without the earlier write it depended
on (slice P). SPDK's snapshot freezes only its own blob, by a flag plus a channel sync, and does
not wait for I/O already in flight (blobstore.c:526-548, 3198) [V].
Needed: a barrier across owners. 1. every owner stops admitting writes for the volume's slice
lvol and waits until its in-flight set is empty; 2. all owners snapshot; 3. all release. Proof
sketch: if W2 is in the snapshot it was submitted before its owner froze, so before all
snapshots; W1 was acknowledged before W2 was sent, so W1 is in. Relays need nothing: a ticketed
write still on a relay is not acknowledged; it arrives after the barrier and is not in the
snapshot. A split write may be half in: allowed, it was not acknowledged.
The admission module is the natural place. If one owner does not answer, abort and release;
do not take a torn snapshot.

### Cost that follows from round robin (not safety)
Spec E4 is the normal case for back-to-back rewrites of the same blocks at queue depth 1:
write n goes to path n mod 3; that path's slot was stored at the completion of write n-3; writes
n-1 and n-2 were accepted later through other paths; so write n is refused once, every time.
The retry (same path, same tag) passes. Two round trips per write for such workloads. Test T8 of
the spec measures exactly this.

---------------------------------------------------------------------------------------------
## Part 3. Claims
1. s.5.1 sound in the four-node model: HOLDS. Edge defects listed in 1.2 touch the premises, not
   the argument.
2. Vector tickets keep safety with several owners: PARTLY. Per component yes. Needs term-based
   epoch + floor bump at takeover, and single admission point per slice (fence, in-sync set).
3. Relay retries with a fresher ticket from the refusal: REFUTED. The value in the refusal was
   reached after the host sent the write; it can include the very write that supersedes it.
   Example: X stalls on C with ticket 99; host gives up, writes copy (101) and Y (102) through B;
   C forwards X, refused, completion says 102; C retries X with ticket 102; newest = 102 is not
   greater than 102; accepted; old data over new. Only the host's own retry is a new send.
4. s.13 passthrough route unchanged: REFUTED (subsystem.c:2635-2638; raid0 is not bdev_nvme;
   and raid0 has to split).
5. Stale writes only because of several active CNs: PARTLY. Wrong as a cause: one active CN has
   two routes too (the host reconnects to the same CN while its old write is still inside the
   CN; the old primary after a failover). Right as a conclusion: both close without tickets, by
   refusing a host's new association until its old one has drained (SPDK: dup_host_policy,
   subsystem.c:3003-3018) and by the DN fence dnv has today (architecture.md:6949-6953).
   Tickets are the price of round robin over several nodes.
