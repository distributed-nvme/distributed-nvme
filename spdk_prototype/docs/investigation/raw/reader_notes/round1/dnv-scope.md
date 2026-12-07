# dnv-scope: working notes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../../README.md).

Area: what dnv loses or cannot do today, and how much of that the Linux kernel
data plane causes. Analyst notes for the review of the "SPDK replaces the
kernel data plane" plan. Read-only work; nothing in the trees was changed.

## 1. What was read

- `main:doc/human/scope.md`, all 3,078 lines
  (sections 1 to 11), in order.
- `main:doc/human/introduction.md`, lines
  345-750 ("Requirements", "Status and limits"), and lines 1-36.
- `main:doc/llm/architecture.md`, only where a
  scope entry needed its mechanism: [D15] and [D16] (9343-9517), "What makes
  the fan-out write-safe" (6940-6978), the bitmap apply and dm-clone discard
  (6193-6234), Known limits 9743-9784 and 10218-10519.
- `main:integtest/nvmet_debugfs.sh` header,
  `agent/hostcut.go` 15-45, `agent/cnagent/md.go` (failfast greps),
  `common/osclient.go` (exec), `pb/schema.proto` 149-161, `model/ops.go` 840.
- `docs/investigation/context/ticket-admission-spec.md`, lines
  1-95 only (context; another analyst owns it).
- The SPDK tree was not read: the task says to state needed properties only.

Basis marks used below: [V] verified_in_source, [I] inferred_from_source,
[M] from_memory_unverified, [NF] not_found.

## 2. The count

scope.md holds 160 bold limit entries in sections 3 to 10 (the six state
definitions at the top are not counted; the rows of the table in section 6
are not counted either). I gave each one a mark for "does the kernel data
plane cause it": yes, partly, no. The marks are my reading, with the doc's
own words as the test: "yes" where the doc names a kernel behaviour as the
cause and dnv cannot change it; "partly" where a kernel behaviour and a dnv
design choice both take part; "no" where the control plane, the design, the
hosts, the operator or the API cause it. [I]

| Section | entries | yes | partly | no |
|---|---|---|---|---|
| 3 promise | 10 | 0 | 1 | 9 |
| 4 accepted loss | 9 | 1 | 1 | 7 |
| 5.1 | 6 | 2 | 2 | 2 |
| 5.2 | 4 | 0 | 2 | 2 |
| 5.3 | 1 | 1 | 0 | 0 |
| 5.4 | 4 | 1 | 0 | 3 |
| 5.5 | 8 | 0 | 0 | 8 |
| 6.1 | 60 | 4 | 13 | 43 |
| 7 notes | 4 | 1 | 1 | 2 |
| 8 | 20 | 1 | 3 | 16 |
| 9 | 6 | 0 | 0 | 6 |
| 10 | 28 | 3 | 8 | 17 |
| total | 160 | 14 | 31 | 115 |

So by count: about 9% yes, 19% partly, 72% no.

By weight the picture differs:

- Section 5 (data loss outside the accepted cases) has 23 entries: 4 yes
  (fsync, paths dying one after the other, dm-clone discard, host keeps its
  connection), 4 partly (flush on a path read as no cache, failover while the
  old primary serves, half-copied leg, failed stop in a forced start), 15 no.
- Of the section 5 entries whose state is "fix later" (8: lines 474, 623, 641,
  665, 719, 787, 861, 873), the three for which the doc says dnv itself has no
  fix are all kernel pieces: dm-thin (474-476), md (641), dm-clone (786-788).
- The only data-loss defect the lab reproduces in most runs is the dm-thin
  one: "In 14 of the 17 runs" (scope.md 484).
- The states of all entries: "State: accepted" stands on 102 lines of the
  file, "fix later" in about 33 places (30 lines besides its definition, and
  3 more split over two lines), and exactly one "fix later" says it waits for
  a kernel (474). One more says "the clean fix is in dm-clone" (786-788).

- The states dnv itself gives the 14 "yes" entries: three are open, "fix
  later" (465 dm-thin, 624 md, 781 dm-clone); ten are "accepted" (355, 795,
  1075, 1230, 1380, 2209, 2581, 2831, 2913, 2998); one is "procedure written"
  (1582). So dnv has chosen to live with most of its kernel-caused limits.
- The eight open data-loss defects of section 5 and what each waits for:
  474 a kernel option of dm-thin; 623 loaded or agent-down disk nodes at a
  fence (dnv's fence design over md); 641 md, "no fix that costs little is
  known"; 665 dnv's own code; 719 dnv's own code; 787 dm-clone; 861 the
  Kubernetes driver, "no way to fix it is known"; 873 the Kubernetes driver.
- In the grouped list handed to the reviewer (42 entries): 9 yes, 12 partly,
  21 no.

## 3. Per-entry marks (line: mark, cause)

Section 3
- 111 network and root trusted: no, design (no auth).
- 142 every pod reaches dnv's ports: no, deployment.
- 168 a host a transfer lets in can write the source: no, gateway ("cannot
  tell a reading controller node's connection from a writing host's").
- 180 clone inputs taken as typed: no, API.
- 203 clone list piece sent twice: no, API.
- 211 forced finish of a migration: no, operator.
- 222 forced migration cancel after cutover: no, operator.
- 243 etcd restore over a cutover: no, control plane.
- 251 forced start from an older copy restores one group: no, operator/design.
- 268 two pools sharing a subsystem NQN on one controller node: partly ("A
  controller node's kernel holds one subsystem for each NQN").

Section 4
- 305 every leg of a group lost: no, design (two legs; striping over slices).
- 325 pool without RAID: no, design.
- 335 clone loses a pool before the copy is whole: no, design.
- 339 migration loses a side: no, design (cutover first, copy after).
- 347 too few machines: no, placement.
- 355 group that loses every leg at once is broken by md: yes, md.
- 388 clone meta group lost: no, design.
- 397 pool runs out of space: no, control plane (auto-grow best effort).
- 420 writes wait for the kernel's timers when a disk node dies: partly.

Section 5.1
- 465 fsync completes after the primary died: yes (dm-thin on the CN; the
  host kernel's flush handling is the other half and stays).
- 500 flush not sent through a path read as no cache: partly (kernel < 6.7
  error target; hosts cache the attribute; dnv placeholder devices).
- 551 failover while the old primary still serves: partly (md acks from one
  copy and copies slot 0 over equal legs; dnv fences with no epoch).
- 624 paths of a group die one after the other: yes, md.
- 643 old primary keeps a thin pool: no, agent local files.
- 666 torn snapshot: no, design (slice by slice) and agent store.

Section 5.2
- 705 forced start cut short on a never-reported group: no, dnv logic.
- 725 half-copied leg can look whole: partly (md marks it in sync with a
  bad-block list; operator override).
- 750 failed stop keeps a bad-block list: partly.
- 768 forced-start mark cleared at an owner change: no, control plane.

Section 5.3
- 781 host discard during a clone's copy: yes, dm-clone.

Section 5.4
- 795 host taken off a list keeps its connection: yes, nvmet.
- 835 two Kubernetes machines with one host NQN: no, hosts/CSI.
- 850 late detach: no, CSI.
- 863 host id change: no, host kernel and CSI.

Section 5.5: 881, 901, 923, 948, 985, 993, 1003, 1017: all no (etcd restore,
agent local files, older builds, revision token).

Section 6.1
- yes: 1075 (broken array held by the pool: "md cannot stop an array that is
  held"), 1230 (host data in a clone source meets the node's udev rules),
  1380 (one NVMe connect at a time; "no way to cut short a connect the kernel
  makes"), 1582 (forced start waits on layers that hold the broken array).
- partly: 1094, 1137, 1145, 1220, 1286, 1393, 1535, 1541, 1622, 1662, 1668,
  1898, 2035.
- no: 1058, 1108, 1190, 1200, 1254, 1260, 1324, 1352, 1406, 1415, 1427, 1434,
  1441, 1455, 1476, 1514, 1566, 1573, 1586, 1590, 1602, 1642, 1649, 1679,
  1687, 1734, 1748, 1769, 1786, 1800, 1822, 1834, 1840, 1867, 1886, 1915,
  1940, 1967, 1989, 2010, 2027, 2051, 2054.
  Notes: 1455 and 1476 are "no" because the fix named is dnv's own use of a
  feature md already has ("md's replace step"). 1108 is "no" because dnv has
  built no repair flow ("no way to repair it is tried").

Section 7 notes
- 2209 part of md's behaviour is tested in the lab only: yes (dependency).
- 2227 node check counts only dnv's own md rule: partly (system md assembly).
- 2242, 2247: no.

Section 8
- yes: 2581 ("the waits are the kernel's").
- partly: 2255 (two disk nodes of one machine share its kernel), 2440
  (failover pause is the full build), 2464 (fence errors and reads of zeros).
- no: 2274, 2319, 2341, 2351 (host kernel), 2367, 2381, 2511, 2520, 2527,
  2543, 2562, 2572, 2588, 2601, 2609, 2674.

Section 9: all six no.

Section 10
- yes: 2831 (4 MiB bound of nvmet over TCP), 2913 (disk best IO size above
  4 MiB), 2998 (one kernel series; md superblock change in 6.19).
- partly: 2862, 2882 (same 4 MiB bound through dm-clone hints), 2958, 2979
  (thin block granularity, delete without discard), 3012 (nvmet controller
  ids), 3019 (md check mismatches), 3022 (system md check timers), 3056
  (build time bounded by starting commands).
- no: 2771, 2775, 2783, 2790, 2800, 2805, 2810, 2827, 2902, 2921, 2933, 2948,
  3007, 3017, 3040, 3051, 3062.

## 4. Kernel changes or features dnv waits for, or would have to patch

1. dm-thin: an option that holds a write back until the pool's commit. The
   only limit whose state says "waits for a kernel". scope.md 473-476: "dnv's
   own programs cannot fix this. State: fix later; it waits for a kernel whose
   thin pool has an option that holds a write back until the pool's commit,
   which dnv will use once kernels carry it." introduction.md 606-608 says the
   same. The doc names no patch, no kernel version and no upstream thread
   [NF]. The other half of this loss is in the host's kernel (468-471: "The
   host's kernel then cancels the flush on the dead path and completes it as
   success: a flush carries no data, so the multipath code has nothing to
   retry"), which no data plane on the nodes changes.
2. dm-clone: a discard marks a region copied without looking at a copy in
   flight. scope.md 786-788: "State: fix later; the clean fix is in dm-clone,
   the kernel's device that copies a clone." Mechanism: architecture.md
   6193-6197. dnv guards its own discards with a pause of the writers
   (6197-6222) and cannot guard a host's.
3. nvmet: end one host's connection. scope.md 798-799: "The kernel checks the
   list only when a host connects." 810-813: needs 6.11 or newer,
   `CONFIG_NVME_TARGET_DEBUGFS`, debugfs mounted, no lockdown. 827-830: "The
   option is off in the kernels of most distributions, Ubuntu, Debian and
   Fedora among them, and dnv gives no way to build it, since an NVMe target
   built by hand is not meant for production." The lab already rebuilds the
   six nvmet modules: integtest/nvmet_debugfs.sh 2-7 and 33-35 ("every new
   kernel needs a new build"); introduction.md 431-433.
4. md RAID1: a write acknowledged from one copy when md's record of the other
   leg's failure cannot be written; a start from equal superblocks copies the
   member in the first place over the others. scope.md 624-642, state "fix
   later; no fix that costs little is known". dnv works around it at a
   failover with the order of fences (559-570) and has no work-around without
   a failover (635-637). No kernel change is named; the doc does not say a
   patch is wanted. architecture.md 6959-6961: "dnv adds no fencing epoch of
   its own, so (b) is an explicit dependency on mdadm's behaviour".
5. A fencing epoch on the data path. architecture.md 9516-9517: "Closing that
   residue takes a fencing epoch checked on the data path (NVMe reservations,
   or a per-revision gate at the side exports)." Not in scope.md as a kernel
   wait. A per-revision gate at an export is a change of the target [I].
6. md RAID1: a broken array cannot be stopped while the pool holds it, so it
   is not re-assembled in place. scope.md 1083-1085. Accepted; nothing waited
   for.
7. md's replace step (a feature md has; dnv does not use it yet). scope.md
   1470-1475: "Fix later, the real fix: md's replace step". dnv's own work.
8. nvmet over TCP: the bound of 4 MiB on a command's data, with no way to
   tell hosts a smaller largest transfer. scope.md 2836-2840 ("since a kernel
   fix of 2026 that the distributions' kernels carry"); architecture.md
   9749-9753 ("the lab's kernels have no port setting that would tell a host a
   smaller largest transfer"). dnv changed its geometry rules instead; pools
   made before the bound need steps on every host (2850-2861).
9. Kernel NVMe host driver: one connect at a time and kernel-owned timers.
   scope.md 1381-1391 ("dnv has no way to cut short a connect the kernel
   makes"); 2581-2586 ("the waits are the kernel's"); 420-435 (a dead disk
   node is noticed by the keep-alive alone, 6 to 10 s); introduction.md
   404-408 (`nvme_core.io_timeout`, one module setting for the whole node, is
   "the only bound on a write to a disk that stalls").
10. md superblock format changed in 6.19. scope.md 2998-3003. dnv answers
    with a rule: one kernel series for all controller nodes.
11. dm error target before 6.7 reports no write cache. scope.md 517-522,
    538-539 ("accepted for the older kernel, as dnv is tested on the 7.0
    series only").
12. A standby that pre-assembles its arrays ("Fix later, large", 2462-2463).
    A dnv fix by its wording; whether md and dm-thin allow two nodes to hold
    one array and one pool open is not stated in scope.md [NF].

## 5. Limits that would stay with any data plane

Design
- Every volume is striped over all slices, so the loss of one group is the
  loss of the pool (317-319). Three legs lower the chance; the amplification
  stays.
- A pool without RAID has no redundancy (325-334).
- A clone and a migration each have a window in which two places are needed
  (335-343), as long as the copy runs after the cutover.
- A snapshot is taken slice by slice and can tear (666-679). Under the plan
  the slices of one volume sit on different controller nodes [I].
- Operator-forced steps (forced start, forced finish, forced cancel) and
  caller mistakes (clone inputs, transfer hosts) (155-267).
- Auto-grow is best effort; nothing reserves space ahead (397-419).
- Trust model: no login, no encryption, an NQN anyone can claim (111-121).
- One pool per CSI volume, budgets, ceilings (2810-2826, 2921-2932).

Control plane
- etcd restore hazards (881-922), lost records (1590-1601), worker membership
  windows (1679-1686), reaction thresholds and the "same error" rule
  (1834-1866), reactions on old reports (2572-2580), clocks (2543-2561).
- Agents' local files and revision checks (923-984).
- Lockstep upgrades, no downgrade, no build version in messages (985-992,
  2185-2194).
- No metrics and no alerts (2679-2698).
- Failure detection by check rounds: "a failover comes about 6 to 10 seconds
  after the node dies" (table row at 1044). That part of the pause is the
  worker's, not the kernel's.

Hosts and network
- The host's kernel completes a cancelled flush as success (468-471).
- Hosts read the write cache attribute only at connect, reconnect or rescan
  (501-504).
- A fault only a host sees (1046, 1687-1733); hosts that keep a withdrawn
  path (1748-1768); nvme-stas (1734-1747); Kubernetes mounts (1769-1799);
  host NQN and host id mistakes (835-877); kernel waits on a Kubernetes node
  (2351-2366).
- Any transport needs a timeout to tell a dead node from a slow one (420-435);
  the value can be chosen, the wait cannot go to zero.

Thin provisioning in general
- Space is freed in whole blocks (2958-2978); a pool can run out of space;
  damaged metadata needs a checked repair path (1108-1136).

## 6. What the kernel pieces give dnv today (a replacement must match them)

These are not limits; they are properties dnv's promises rest on. [V] for the
quotes, [I] for the consequence.

- The tenant promise rests on dm-thin: "dm-thin zeroes a block before the
  first partial write lands on it. So the old bytes of a freed extent never
  reach a host through a volume." (scope.md 102-104; architecture.md [D15]
  9343-9350: "The tenant promise rests on dm-thin").
- A returning leg is copied only where it changed: "Back in time, its legs
  rejoin and md copies the changed regions." (scope.md 1043).
- md's check heals a bad sector from the other leg, and md keeps a bad-block
  list (1145-1166).
- The data plane survives a restart of dnv's own programs: "The kernel keeps
  the devices." (1052). The upgrade case replaced every dnv program "under a
  host's writes, with no failed write and no reaction" (2144). A data-plane
  application that is part of the project is stopped by its own upgrade or
  crash [I].
- thin_check and thin_dump exist as tools (1108-1116; introduction.md
  390-392).
- Density on small machines: 256 cntlrs on a guest of 8 CPUs and 3.3 GiB,
  1024 sides on 2 CPUs and 7.2 GiB (introduction.md 730-740).

## 7. Points that contradict or qualify the plan's claim

- The claim "we can't control the kernel's source" is documented, but
  narrowly: one explicit kernel wait (dm-thin), one "clean fix is in
  dm-clone", one kernel build option the distributions leave off (nvmet), one
  md behaviour with no cheap fix, and a set of kernel-owned waits and version
  rules. That is 14 "yes" entries of 160.
- The plan's two largest changes are not kernel-caused limits in dnv's record:
  "RAID1 with three legs | not yet" (74) and "More than one primary per pool |
  not yet" (85). Neither entry blames the kernel. The leg count is fixed at 2
  in dnv's own model (`model/ops.go` 840-843). [V]
- "Redundancy other than RAID1 | for good" (73) agrees with the plan's
  refusal of raid5f.
- dnv has no throughput or latency figure ("No throughput or latency figures
  are published", 2775) and no production deployment (introduction.md 544).
  Nothing in the record shows the kernel data plane as a performance limit.
- The repository's docs never mention SPDK (grep over doc/ and README) [V].
- dnv already rebuilds kernel modules in the lab for one feature
  (integtest/nvmet_debugfs.sh), and calls that "not meant for production"
  (829-830). So the project has already met the cost of not owning the target.

## 8. Open questions for the reviewer

1. Does the replacement thin layer complete an allocating write only after
   its mapping is durable? This is the one property dnv waits on the kernel
   for.
2. Does the replacement mirror record a member's failure durably before it
   acknowledges a write that member missed, and how does it choose the copy
   source after an unclean stop of three members?
3. Does it copy only the changed regions onto a returning member, and does it
   scrub and track bad blocks? If not, each short disk node outage is a full
   copy, with "Nothing limits recovery load" (2948).
4. A flush arrives on one path. Under several active controllers, does it
   make durable the writes that went through the other paths and other slice
   owners? scope.md 440-442 ties durability to "the primary that took the
   write".
5. Can a standby hold a slice's mirror and store open before it takes over?
   If not, "The failover pause is the full stack build" (2440) stays, and now
   applies to the loss of any active controller, since every volume is
   striped over every slice.
6. How is the data-plane application upgraded or restarted without stopping
   IO on its node? Today the kernel keeps serving.
7. How does the fence of a slice's old owner reach the disk nodes? [D16] asks
   for an epoch checked on the data path; the ticket spec covers two paths
   to one live owner, by its own summary.
8. Snapshots across slices owned by different controller nodes.
9. What becomes of the node densities and of the all-in-one tutorial and the
   lab VMs under a polling data plane? (Question only; not checked.)
10. Who owns the on-disk formats and their compatibility across builds, now
    that a downgrade and a mixed cluster are the project's own problem?
