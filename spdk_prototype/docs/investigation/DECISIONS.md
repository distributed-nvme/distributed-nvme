# Decisions: what is settled, what is open

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](README.md).

Last change: 2026-12-05. Keep this file current: when the author decides something, move it
from part 2 to part 1 with the date and the author's words.

The words are dnv's: cntlr, primary, standby, CN (controller node), DN (disk node), pool,
slice, leg, side, volume. "Lvol store" is SPDK's lvstore. The author's second custom module
(decision 5) has several names in this folder: suspend module, gate, switch, pass-through
and `dnv_switch` all mean that one module.

## Part 1. Settled by the author on 2026-12-04

The author's message is in `context/author_messages.md` (message 2). Each row gives the
decision in the author's words, and what the investigation found that follows from it. The
quotes are letter for letter, spelling included; "..." marks words left out.

How firm each one is, in the author's own words: rows 1, 2, 6 and 7 are stated as given.
Row 3 is a hope ("We hope to use"). Rows 4 and 5 were put as a proposal ("how about this",
"We may implement"), and the message ends "Let me know your opinion". Opinion 2 answered yes
to both, with corrections. The author's next message asked for this folder and did not
change them, so the investigation treats all seven as the chosen path.

| # | Decision | Author's words | What follows (with pointers) |
|---|---|---|---|
| 1 | One active cntlr per pool. Several active cntlrs for one volume are set aside. | "Forget the multi-active for now, we will evaluate it later." | The ticket spec is set aside with it. What was found about both is kept in `topics/07_multi_active_and_ticket_spec.md`. The lessons on fencing, takeover order and equal legs still apply. |
| 2 | Disk-node drives have no volatile write cache. | "We assume the DN drives have no cache at all." | A completed write counts as durable, so no flush path is needed. This matters because no flush passes an SPDK lvol and hosts are told there is no write cache (`topics/02`). The assumption now also carries the mirror's own labels and the lvol store's metadata. It does not cover two other things the stack needs from a drive: 4 KiB atomic writes and a native Write Zeroes command (`topics/08`). It is an assumption: no drive was checked (`TO_MEASURE.md`, item 5). |
| 3 | Under CSI a volume is striped over more than one slice. | "We hope to use mroe than one slice per volume in the CSI." | Possible. What slices buy and cost when one CN serves the whole volume is in `topics/08`. How many slices, and what for, is still open (part 2, O6). |
| 4 | No stock SPDK raid1. A custom mirror bdev, as an out-of-tree module, that learns from the Linux kernel's raid1 and gives what a clone needs. | "do not use the spdk buildin raid1, create a custom mirror bdev, so we maintian an out of tree bdev module ... we can refer the implement of the linux kernel dm raid1, maybe use the new lockless way. And we could implement the features a clone requires." | It can live out of tree (`topics/04`). The words left out of the quote are the author's hope that this would "avoid maintaining a custom spdk branch": with an lvol store on the mirror that is not reachable (row 6). The rules the mirror must follow are in `topics/08`. The reviewer advised keeping the clone features in a separate small module, not in the mirror (`topics/08`). "dm raid1" and "the new lockless way" are two different things (part 2, O15). The kernel files are GPL-2.0 and dnv is MIT, so the module is written from design notes, not ported (`topics/05`). |
| 5 | A second custom module: a pass-through with device-mapper style suspend and resume that releases its base while suspended. | "We may implement another custom bdev module, which works like a paththru, and we can implement the linux kernel dm suspend/resume logic ..." | It can be built, by the code that was read; nobody built it. Two corrections came out of the investigation: every hold needs a deadline and an action, and under an lvol store a hold can only wait, so the mirror should change its members in one in-process step (`topics/08`, `topics/04`). The readers found it most useful on top of each volume. Whether it also sits in front of each side on a DN is not settled (`CORRECTIONS.md`, part E). |
| 6 | A custom SPDK branch is acceptable where core code must change. | "if we have to modify the core spdk, we could maintain a custom branch, it is acceptable." | Needed in both layouts that were examined. With an lvol store on the mirror: five patches in the blobstore and lvol code, three of them with a condition. With thin lvols on the DNs: two patches named, on the DN. The patch list is in `topics/02` and `topics/08`. Nothing was found that needs a patch in bdev_nvme. Two conditional exceptions lie outside the lvol code: the target accepting the ANA state "change", for hosts with the 7.4-rc5 rule if cutting the hosts is not wanted (`topics/03`), and two small quiesce fixes in the bdev layer, if quiesce is used under live IO (`topics/04`). |
| 7 | The kernel data plane need not be kept. | "it is not release yet, no user ... we can discard all we did current." | The design is free to change dnv's on-disk formats, its layering and its control-plane model. What today's design gives that a new one must give again is in `topics/06`. |

## Part 1, continued. Settled by the author on 2026-12-05

The session that ran round 5 put 35 questions to the author, about a plan to patch SPDK's
blobstore and lvol code for this design (the blobstore prototype). Each question put a proposal,
and the author answered each of the four rounds in one message. The questions, in full, and the
answers are in `evidence/round5_blobstore_prototype/grilling_rounds.md`. Q12 and Q33 asked to
record the answers here. The four answers, letter for letter:

- Round 1, Q1 to Q12: "Q4: "Snapshot-race guard", the golang agent could make sure no parallel snapshots on the same blobstore. If it could fix this issue, we can exlcude it. Q7: "test images must be sparse" is not true, I will make sure the desktop has enough free space when we start to implement it. Q8: Run SPDK unittest on the desktop, not VM. Agree all others from Q1 to Q12."
- Round 2, Q13 to Q21: "Agree Q13 to Q21"
- Round 3, Q22 to Q32: "Agree Q22 to Q32"
- Round 4, Q33 to Q35 and a summary of everything agreed: "Agree Q33 to Q35 and the summary, write the plan"

In round 1 the remark on Q4 was about one of its rows only, the snapshot-race guard; the session
took the other rows of Q4 as agreed. Q13 then proposed to keep the guard, and round 2 agreed. The
summary that round 4 agreed to lists every patch again. Each row below names the questions it
rests on and quotes the answers that cover them; "..." marks words left out. Rows go on from the
numbers of the table above.

| # | Decision | Author's words | What follows (with pointers) |
|---|---|---|---|
| 8 | O12: yes, acknowledged means durable. The prototype carries upstream review 29556 (Q2) and a new fix that sends metadata-save errors to every waiter (Q22). | Round 1: "Agree all others from Q1 to Q12." Round 3: "Agree Q22 to Q32" | Round 5 found that metadata-save errors are reported as success, so that a write can be acknowledged while its mapping never reaches the disk; review 29556 does not change that, hence the second fix (`CORRECTIONS.md` H1). 29556 is built on 29555, so the snapshot-race guard comes with it (row 11; H6). The patch list is in `topics/02` and `topics/08`. |
| 9 | O13: no, a process restart is not an acceptable way to drop one stuck store (Q3). The prototype adds a close that tolerates a failing base (Q26) and an unload that writes nothing, "abandon" (Q27). | Round 1: "Agree all others from Q1 to Q12." Round 3: "Agree Q22 to Q32" | Round 5 found the failed close worse than the record said: the blobstore frees the blob, and the lvol library keeps a pointer to it. It found that fewer cases leave a blob dirty, and that an unload failing with an error other than EIO orphans the store (`CORRECTIONS.md` H2 to H4). In abandon mode every later write fails, host writes included; the mode is a flag on the unload RPC, and it runs by itself after a failed load or unload (Q26, Q27). |
| 10 | The settled parts of O7. The growth reserve is taken (Q4), as a creation option `max_growable_size`, with the metadata pages kept at the stock rule (Q25). A full store does not hold writes: it fails them with NVMe Capacity Exceeded, the agent grows the store early, and a hold, if it is ever wanted, belongs in the gate module (Q34). | Round 1: "Agree all others from Q1 to Q12." Round 3: "Agree Q22 to Q32" Round 4: "Agree Q33 to Q35 and the summary, write the plan" | The reported `max_growable_size` is wrong below ratio 100; the prototype fixes it, always on, together with the reserve (`CORRECTIONS.md` H5). A Linux host retries Capacity Exceeded up to five times before it reports no space (H7). The agent reads the free clusters and, new, the metadata pages in use from `bdev_lvol_get_lvstores` (Q34). Whether legs grow in place or mirrors are appended stays open (part 2, O7). |
| 11 | The settled parts of O11, for the prototype. Base: a clone of upstream tag v26.09 (Q6). Carried: reviews 29522, 29555, 29556 and 29523 (Q2, Q13, Q14, Q15). Left out for now: 29524 and 29525; the unclean scan is measured instead (Q4). Commits are shaped so that they could be offered upstream, but nothing is posted without the author's ask (Q5, Q21, Q35). | Round 1: "Q4: "Snapshot-race guard", the golang agent could make sure no parallel snapshots on the same blobstore. If it could fix this issue, we can exlcude it. ... Agree all others from Q1 to Q12." Round 2: "Agree Q13 to Q21" Round 4: "Agree Q33 to Q35 and the summary, write the plan" | Q13 kept 29555 against the remark on Q4: the race needs only one snapshot, stock SPDK gives the agent no way to drain IO before one, and 29556 is built on 29555 (`CORRECTIONS.md` H6). The agent's drain before a snapshot comes later, with the gate, as a second layer. None of the four reviews had a human review on 2026-12-05 (`evidence/round5_blobstore_prototype/README.md`). Which release dnv pins is not settled here: the readers' advice to pin 27.01 when it is out still stands, as advice (part 3). |

## Part 2. Open

These are not decided. For each: the options, what the investigation found, the reviewer's
lean where there is one, and what would change it. The reviewer's leans are advice, not
decisions.

### O1. Where thin provisioning lives (decide this first)

- **Option A, thin above the mirror** (the plan as written, and dnv's shape today): on the
  primary, an lvol store per slice sits on the mirror; legs are thick lvols on DNs.
- **Option B, thin under the mirror** (the shape of OpenEBS Mayastor and Longhorn v2): thin
  lvols on each DN's own lvol store are the legs; the mirror sits directly under the volume on
  the CN; the CN holds no lvol store.
- Found: a point-by-point comparison is in `topics/08` and in
  `evidence/round3_custom_modules/attack_layering-and-shape-skeptic.md`. In short: A keeps
  replication as plain blocks, so snapshots, rebuild and scrub are simple and snapshots keep
  three copies for free. A pays with an unclean load of every slice's store at each takeover
  from a dead primary, five SPDK patches in the blobstore and lvol code on the CN, a
  blobstore fault that costs the volume on all legs, and a store that can only be held, never
  failed. B loads nothing on the CN at takeover, confines a blobstore fault to one replica,
  and fits the suspend idea directly. B pays with one snapshot per replica that a rebuilt leg
  must reproduce, with space managed per disk, and with a scan of a whole disk's metadata
  after a DN crash.
- How far each was examined: A by several readers and two skeptics. B by one skeptic, by
  reasoning, and through what was read on the web about Mayastor and Longhorn, which use it.
  The two patches named for B (zero on allocation and a no-space status, on the DN) are the
  readers' count; one skeptic wrote "two or three". Nobody examined whether B also needs the
  fix for the second write into a new cluster, or the close fix, on the DN.
- Reviewer's lean: B, unless snapshots with three copies are needed in the first release.
  The skeptic ranks the same way and names two more reasons to keep A: a hard space
  reservation per pool, or disk nodes that must stay plain servers of extents.
- Would change it: the answer to O8.
- The blobstore prototype of round 5 is built layout-neutral, with every patch that option A needs and each new behaviour opt-in (Q1 in `evidence/round5_blobstore_prototype/grilling_rounds.md`). O1 stays open, and the prototype's results feed it.

### O2. The mirror's rule when legs fail

- How many in-sync legs must take a write before it is acknowledged: all in-sync legs (the
  reviewer's rule), with a floor of two of three.
- Below the floor: hold IO and report, then fail after a bound; or run on one leg under a
  grant recorded in etcd first.
- What the peers do: Ceph stops writes below two copies; Mayastor and stock SPDK raid1 keep
  writing on one (`topics/06`).
- Found: failing a held write is not free. Its region must first be marked "needs sync"
  durably, and under an lvol store the failure leaves the store untrustworthy, so the slice
  needs a defined way to abandon the store and load it again (`CORRECTIONS.md` C9).
- Open: may the worker give that grant by itself, and after how long?
- Pointer: `topics/08` (mirror rules; breaking schedules 2 and 11).

### O3. Where the truth about leg membership lives

- Found: labels on the legs let a leg failure be recorded without waiting for etcd. Under the
  corrected rules a start from any two of three fenced legs held against the skeptic's
  attack and in a small model of the label rules; that is not a proof. Truth held only in
  superblocks, as md does, is unsafe when another node assembles after a failover.
- The other view: the reader of the kernel designs advises to keep the membership truth in
  etcd, written by the worker, with the leg headers as a cross-check. Mayastor writes a
  replica's fault to etcd before it acknowledges. The price is that a leg failure stalls
  writes while the control plane is slow or away (`topics/05`, `CORRECTIONS.md` part E).
- Open: which facts go to etcd (the term, the leg list, the one-leg grant) and in which order
  labels and etcd change when the leg list changes. The two skeptics disagree on that order
  (`CORRECTIONS.md` part E). Today dnv's agents never talk to etcd.
- Pointer: `topics/08`, `topics/05` (md's assembly rules).

### O4. The scope of the term

- Per slice, or per data-plane process on a CN.
- Found: a host NQN that carries a per-slice term cannot be shared between slices, so it
  means one bdev_nvme controller per leg (30,720 TCP connections on the example node, an
  estimate). One controller per pair of CN and DN needs a per-side fence by namespace
  masking instead. Then one reset fails the IO of every leg on that DN.
- Also open: must a restart of a CN's data-plane process wait for a new term from the
  worker? One reader named a way to avoid it (a fixed Host ID, the duplicate-host policy and
  a counter kept on the node) and did not check it.
- Not settled by any reader: the rule "use a leg again only after its old connection is
  gone" was written with one listener per leg. Nobody fitted it to one controller per pair
  of CN and DN (`topics/08`).
- A limit to weigh: SPDK allows 16 listeners per subsystem by default
  (`evidence/round1_spdk_source/nvmf-target.md`, Q11-limits-memory). One listener per leg
  with many sides in one DN subsystem would therefore need many small subsystems (1,024 per
  target by default). Nobody worked this out.
- Pointer: `topics/03`, `topics/08` (sizing).

### O5. Sizes: lvol cluster, metadata ratio, mirror region

- Cluster 1 MiB (dnv's default block today) or 4 MiB (SPDK's default). It sets the zeroing
  and copy-on-write cost, memory, the length of the unclean load and the growth limit.
- The metadata ratio (metadata pages per 100 clusters; the default 100 gives one page per
  cluster) sets the unclean load and, in stock code, the growth ceiling.
- The mirror's region size sets the cost of a first write into a cold region and how much is
  resynced after a failover.
- Pointer: `topics/02`, `topics/08`. All numbers there are computed, not measured.

### O6. Slices per volume under CSI, and pools

- How many slices, and for which purpose: allocation concurrency, spread over DNs, or volumes
  larger than three disks.
- One pool per volume (today's CSI model) or pools shared by many volumes.
- Found: the object counts for 256 volumes of 4 slices are in `topics/08`; shared pools cut
  the lvol stores about 30-fold (32 for 1,024) and make a CSI clone a blobstore clone, at
  the price of a shared fate. With one CN serving the volume, slices add allocations in
  parallel and spread over DNs; each one multiplies mirrors, stores, legs and fences, and a
  snapshot takes one step per slice and can tear at a crash.
- Advice: opinion 2 states the trade without a lean. The layering skeptic advises one slice
  by default, more only where a volume cannot fit on three disks or after a measurement
  shows the allocation path as the limit
  (`evidence/round3_custom_modules/attack_layering-and-shape-skeptic.md`, L7). The
  reviewer's own reading of that advice: start with few slices and measure.

### O7. How a slice grows (only for option A of O1)

- Legs enlarged in place on their three DNs, or mirrors appended through a linear map under
  the lvol store.
- Is "hold writes while the store is full" needed in the first version, or are early growth
  and a no-space error enough?
- How far a store may grow: the growth-reserve patch, a limit of 32,728 clusters per slice
  (what one bitmap page covers), or a high metadata ratio with a longer unclean load.
- Found: legs enlarged in place tie a slice to free space on its three disks. Growth needs
  no hold either way: the mirror can grow in place while IO runs.
- Settled by the author on 2026-12-05: the second and third points, no hold in the blobstore when a store is full, and the growth reserve (part 1, row 10). The first point, legs enlarged in place or mirrors appended, stays open: it is the mirror's question.
- Pointer: `topics/02` (growth limit), `topics/08`.

### O8. Snapshots and clones in the first release

- Are snapshots needed in the first release, and must a snapshot keep three copies after a
  leg is replaced? This one answer decides O1.
- Where does a CSI clone live: in its source's pool, or in a new pool (then it is a full
  background copy)?

### O9. How a disk node reaches its disk

- SPDK's userspace NVMe driver (whole device, taken from the kernel) or an aio or io_uring
  bdev on a kernel device, partition or file. dnv accepts partitions and loop files today.
- Found: no stock bdev keeps partitions and loop files together with production-grade discard
  and a non-blocking flush. The lab's aio disks will not behave like NVMe-backed nodes.
- Pointer: `topics/04`.

### O10. Hosts

- Which host kernels are supported. When every path is ANA inaccessible and the controllers
  are live, Linux 7.0 queues IO without limit, and Linux 7.3 has the same rule (spot check
  S3). Mainline at 7.4-rc5, read on 2026-12-04, fails the IO at once. Which release first
  carries the new rule is not known. A planned handover produces exactly that state.
- The two remedies that were named for hosts with the new rule: a small target patch so
  that SPDK can report the ANA state "change", or removing the hosts from the cntlr that is
  being demoted so that their controllers are reconnecting. Neither was run.
- Are hosts managed by dnv (path policy, retries, scheduler), or left as they are?
- Pointer: `topics/05`, `topics/03`, `evidence/round4_closing_checks/reviewer_spot_checks.md`.

### O11. SPDK base and branch

- Which SPDK release to pin. The facts were read on 26.09.0, which is not a long-term-support
  release. The fence calls the design relies on arrived in 26.05, so the LTS before it (26.01)
  lacks them. The readers advise pinning 27.01 when it is out and re-checking the facts there.
- Which open upstream reviews to carry (29555, 29556, 29524 and 29525), and whether to offer
  dnv's own patches upstream.
- Settled by the author on 2026-12-05, for the blobstore prototype: v26.09 as its base, the reviews it carries (29522, 29555, 29556 and 29523) and leaves out for now (29524 and 29525), and how its commits may be offered upstream (part 1, row 11). Which release dnv pins in the end stays open.
- Pointer: `topics/04`, `topics/02`.

### O12. Does dnv state "acknowledged means durable"?

- Settled by the author on 2026-12-05: yes. See part 1, row 8.

### O13. Is a process restart an acceptable way to drop one stuck slice?

- Settled by the author on 2026-12-05: no. See part 1, row 9.

### O14. Multi-active, when it is taken up again

- What is it for: one volume's throughput, total throughput, or availability? The
  investigation found it serves only the first.
- Pointer: `topics/07`.

### O15. A question the reviewer asked and the author has not answered

- By "dm raid1", does the author mean the device-mapper mirror target (dm-raid1.c) or md
  raid1 as dnv uses it today? The lockless bitmap belongs to md raid1. The answer changes
  nothing in the advice; it only tells which kernel files are the reference.
- Pointer: `topics/05`.

### O16. Smaller open points that the briefs list

Each brief ends with "Open questions for the author". These are not in O1 to O15:

- The stripe over a volume's slices: an own module, or stock raid0 with patches in the
  branch (`topics/01`).
- The fence on a DN: host removal, namespace masking, or the suspend module with one bdev
  per CN; and how subsystems are laid out on a DN (`topics/03`, `CORRECTIONS.md` part E).
- What a standby shows before promotion, and which bdev is under its namespace
  (`topics/03`, `topics/04`).
- How a leg's IO gets its deadline, and the deadline's value (`topics/03`).
- After a failed read: is the leg kept and repaired, or excluded (`topics/08`).
- How long the read lease is, and how long a hold may last at each place (`topics/08`,
  `topics/04`).
- Where the leg header and the region map live, and the region size (`topics/05`).
- One SPDK process per machine shared by several DN agents, or one agent per machine; how
  the data-plane process is upgraded without stopping IO (`topics/04`, `topics/06`).
- Which of today's mechanisms are dropped on purpose: the periodic check, bad-block
  handling, retired legs, the forced start (`topics/06`).
- Whether authentication between nodes is wanted in the first version (`topics/03`).

### O17. Points of the mirror's protocol that the evidence leaves open

The corrected rules in `topics/08` close every schedule that was found. Four points still
need a design choice before code:

- **Which legs count at a start.** The protocol skeptic wants n-m+1 fenced legs out of the
  n configured legs, with a floor of m in sync. The layering skeptic counts only legs that
  the committed configuration lists as in sync. Nobody wrote how the two combine while a
  fourth leg exists during a move.
- **The order of a leg-list change.** One skeptic says labels on the legs first, etcd after.
  The other says etcd first, in two phases. Both demand a fixed order.
- **Re-admitting a leg under one controller per pair of CN and DN.** The rule "use a leg
  again only after its old connection is gone" was written with one listener per leg. With
  one controller per CN–DN pair, the duplicate-host policy acts on every leg of that DN at
  once.
- **Losing the resync source after an unclean start.** The protocol skeptic says fail that
  start. The layering skeptic leaves it open and notes that holding stalls the slice for the
  whole resync.
- Pointer: `topics/08` (open questions); `CORRECTIONS.md` part E.

## Part 3. The reviewer's advice so far (not decisions)

From `opinions/opinion_2_custom_modules.md`, which replaces the order of work in opinion 1:

1. Settle O1 first.
2. Write the mirror's rules as a state machine and check them with a model before any code.
3. Build the gate on top of the volume and the stripe, then the mirror with its region log.
4. Test first: kill the primary under writes and compare the legs; tear down a deposed
   primary under faults without a process restart; time a whole-node takeover.
5. Pin SPDK 27.01 when it is out: 26.09 is not a long-term-support release, and the one
   before it, 26.01, lacks two fence calls. Keep the modules out of tree and the branch
   small.

Opinion 2 also says that nothing is needed in the NVMe-oF target, the bdev layer or
bdev_nvme. The attack reports name two conditional exceptions; see part 1, row 6, and
`CORRECTIONS.md` D8.

The full list of things to measure is in `TO_MEASURE.md`.
