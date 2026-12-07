# dnv today: known limits, and how much the kernel data plane causes

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](../../README.md).

| | |
|---|---|
| Part of | Round 1: context and design analysis |
| Produced | 2026-12-03, by one independent reader (an AI agent) |
| Questions asked | see `raw/workflow_scripts/spdk-plan-context-wf_949e6d11-227.js` |
| This file | generated from the reader's structured result (`raw/results_json/`); the text is the reader's, not edited |
| Note | Source: dnv's own docs (doc/human/scope.md, doc/human/introduction.md) in the kernel-data-plane repository. |

Basis words used by the readers: `verified_in_source` = the reader read the code or text that decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; `from_memory_unverified` = the reader's own knowledge, not checked; `not_found` = searched and not found. Nothing in this investigation was built or run, unless a file says so.

Later checks changed some statements. Before you rely on a finding here, look it up in `CORRECTIONS.md` and in the matching brief under `topics/`.

## The reader's summary

scope.md holds 160 limit entries (sections 3-10). By my marks 14 are caused by the kernel data plane, 31 partly and 115 not (9%, 19%, 72%). Most of dnv's recorded pain comes from its control plane, its design, hosts, operators and the Kubernetes driver, and would stay.

The kernel share is small by count and heavy by weight. Of eight open ("fix later") data-loss defects in section 5, the three with no dnv-side fix are kernel pieces: dm-thin (fsync lost across a primary's death, seen in 14 of 17 lab runs; the only entry that "waits for a kernel"), md RAID1 ("no fix that costs little is known") and dm-clone ("the clean fix is in dm-clone"). nvmet cannot end a host's connection without a build option distributions leave off. md's behaviour is called "a load-bearing external dependency", pinned to one kernel series. dnv itself marks 11 of the 14 kernel entries accepted or covered by a procedure.

So "we cannot change the kernel" is a real, documented problem, but a narrow one: under ten named kernel behaviours. The plan's two largest changes, three-member RAID1 and several active cntlrs, are "not yet" rows that name no kernel cause. The record has no performance figure and no production deployment. Hosts keep their Linux kernel, and half of the fsync loss is there. A replacement must also give again what the kernel gives today: zero-fill, partial resync, scrub, devices that outlive dnv's restarts.

Basis: each limit text is verified_in_source; kernel marks and needed properties are inferred_from_source.

## Limits

### 1. scope.md §4 case 1 'Every leg of a group is lost for good'; §2 row 'RAID1 with three legs'

**Limit.** A RAID1 group has two legs. Losing both legs of one group loses that slice's thin pool, and, since every volume is striped over all slices, the whole pool. A RAID1 pool survives any one disk node loss, 'but not every loss of two'. With too few machines a repair can put both legs on one machine. Three legs are 'not yet'; the row names no kernel reason, and dnv's own model fixes the count at 2. (verified_in_source)

**Cause:** design: two-leg RAID1, striping over all slices, placement. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** Nothing from the data plane alone: more legs per group and placement by failure domain are a change of dnv's model. The amplification (one lost group loses the pool) stays while volumes are striped over all slices. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 317-319

  ~~~
  Losing every leg of one group loses that slice's thin pool. Every volume is striped over all slices, so the whole pool's data is lost.
  ~~~

- `dnv/doc/human/scope.md` lines 74

  ~~~
  | RAID1 with three legs | not yet |
  ~~~

- `dnv/model/ops.go` lines 840

  ~~~
  // legCntOf is how many legs one group of the SP has: 2 for RedundMdRaid1, 1
  ~~~


### 2. scope.md §4 case 2 'A pool without RAID loses a disk or its disk node'

**Limit.** A pool without RAID has one leg per group. The loss of a disk or of its disk node loses the pool's data. No repair exists; only a migration an operator starts can move a side that still reads. State: fix later, small. (verified_in_source)

**Cause:** design: redundancy level chosen at pool create. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** None: it is the chosen redundancy level. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 325-327

  ~~~
  A group has one leg there. The data of the pool is gone. No repair exists for such a leg.
  ~~~


### 3. scope.md §4 case 3 'A clone loses its whole source pool or its whole destination pool…' and 'A clone whose clone meta group is lost stops'

**Limit.** A clone between pools needs both pools until its copy is whole. With the source gone the copy stops and reads of blocks not yet copied wait or fail. With the destination gone every write since the host moved over is lost. A clone whose own metadata group is lost stops, and host IO queues. Accepted. (verified_in_source)

**Cause:** design: a clone that serves first and copies after, built on dm-clone, with its metadata in a group of its own. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** None from the data plane as such: any copy that lets hosts move before the copy is whole has this window. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 335-336

  ~~~
  A clone loses its whole source pool or its whole destination pool before the copy is complete.
  ~~~


### 4. scope.md §4 case 4 'A migration loses a side'; §3 forced finish and forced cancel of a migration; §8 'A migrating leg whose serving disk node dies…'

**Limit.** A leg migration switches first and copies after, so for a time the leg needs two disk nodes. A forced finish before the copy is whole serves old bytes of the new side's extents, 'possibly another pool's'; a forced cancel after the cutover loses the writes since. IO of a migrating leg can wait until a dead disk node comes back. Accepted. (verified_in_source)

**Cause:** dnv migration design on dm-clone (cutover before copy); operator force. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** A leg move in which one side alone always holds the whole leg: copy first, as a mirror rebuild does, then switch. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 340-342

  ~~~
  After the cutover and before the copy is whole, either side's failure loses the leg.
  ~~~

- `dnv/doc/human/scope.md` lines 213-215

  ~~~
  The regions the copy had not reached read old bytes of the new side's extents, possibly another pool's, with no error.
  ~~~


### 5. scope.md §4 'A group that loses every leg at once under IO is broken by md'; §6.1 'A broken array that the pool holds is not re-assembled in place'

**Limit.** When every path of a group goes at once (a switch reload, or a network cut just past the keep-alive timeout), md marks the array broken and refuses writes. The thin pool turns read-only; for a meta group the blocks mapped since the last commit are gone with no error. The array is not put back in place, because the pool holds it: only a failover, a cntlr replacement or a forced start brings it back. In the lab an 8 s cut broke the array. Accepted. (verified_in_source)

**Cause:** md RAID1 (with the failfast flag dnv sets on members); the thin pool holding the array. **Caused by the kernel data plane:** yes. **Kind:** availability.

**What a replacement data plane needs.** A mirror that rides out a short loss of all its members: it holds or fails IO, has no final 'broken' state, and goes on in place when members return, with no teardown of the layers above. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 355-357

  ~~~
  On a switch reload, or a reboot of all its disk nodes, every path of a group goes at once. md marks the array broken and refuses every write.
  ~~~

- `dnv/doc/human/scope.md` lines 1083-1085

  ~~~
  At a level that builds thin pools the pool holds every array, and md cannot stop an array that is held.
  ~~~

- `dnv/doc/human/scope.md` lines 367-369

  ~~~
  The loss need not last long: a network cut just past the paths' keep-alive timeout is enough
  ~~~


### 6. scope.md §4 'A pool runs out of space'; introduction.md 'Status and limits' (write pause while a volume grows)

**Limit.** Auto-grow is best effort and nothing reserves space ahead: a write that needs a new block waits for a timeout and fails. In a lab fill each grow took about 4 s, and the grows, not the device, set how fast the volume filled. Accepted. (verified_in_source)

**Cause:** control plane (the worker's auto-grow); thin provisioning. **Caused by the kernel data plane:** no. **Kind:** availability.

**What a replacement data plane needs.** None from the data plane: the control plane finds and adds space. Any thin layer must hold or fail a write when its store is full. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 411-412

  ~~~
  Nothing reserves space ahead. A write that needs a new block waits for the kernel's no-space timeout and fails.
  ~~~

- `dnv/doc/human/introduction.md` lines 644-646

  ~~~
  Each grow took about 4 s from the pool passing half of its data space, and the writes spent most of the fill waiting for the grows
  ~~~


### 7. scope.md §4 'Writes wait for the kernel's timers when a disk node dies'; introduction.md 'Requirements' (nvme_core.io_timeout)

**Limit.** A dead disk node is noticed by the NVMe keep-alive alone. The write in flight waited 9 to 10 s in the lab, and the pool's fast IO fail setting does not shorten that wait. A disk that stalls while its node still answers keep-alives is bounded only by `nvme_core.io_timeout`, 30 s, one setting for the whole node. Accepted. (verified_in_source)

**Cause:** kernel NVMe host driver timers on the controller node (keep-alive, fast IO fail, io_timeout); distribution kernel delays. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** Failure detection and IO timeouts that the project sets per connection, short enough for its pause target, with IO in flight to a silent target ended at once. Some timeout stays with any transport. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 420-423

  ~~~
  Over NVMe/TCP a dead disk node is noticed by the keep-alive alone. In the lab the controller node dropped its connections to the dead node 6 to 10 seconds after the node went silent.
  ~~~

- `dnv/doc/human/introduction.md` lines 406-407

  ~~~
  it is the only bound on a write to a disk that stalls while its disk node still answers the keep-alives of the connection
  ~~~


### 8. scope.md §4 'What a completed write means'

**Limit.** A volume reports a volatile write cache. A write is durable only once a later flush or a FUA write has completed 'on the primary that took the write'. Without a flush, a write to an unmapped or shared block is committed about once a second, and a primary that dies first loses it. The doc counts this as disk behaviour, not as loss. (verified_in_source)

**Cause:** dm-thin's commit model, taken by dnv as its contract with hosts. **Caused by the kernel data plane:** partly. **Kind:** other.

**What a replacement data plane needs.** With several active cntlrs the contract needs new words: a flush sent on one path must make durable the writes that went through the other paths and the other slice owners. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 439-442

  ~~~
  A write is durable once a later flush from the host, or a write the host marks to reach stable storage before it completes (FUA), has completed on the primary that took the write.
  ~~~


### 9. scope.md §5.1 'A host's fsync completes after the primary died with its writes'; introduction.md 'Status and limits'

**Limit.** Silent. dm-thin completes a write to a new block before it commits the mapping. When the primary dies with a host's flush in flight, the host's kernel completes the flush as success, and the writes are gone after the failover. Seen in 14 of 17 lab runs of the suite's step. The only entry whose fix 'waits for a kernel'. (verified_in_source)

**Cause:** dm-thin on the controller node; the host kernel's NVMe multipath handling of a flush. **Caused by the kernel data plane:** yes. **Kind:** data_loss.

**What a replacement data plane needs.** A write that allocates or un-shares a block is completed to the host only after its mapping is durable, so no acknowledged write depends on a later flush reaching the same node. The host's half does not change with the nodes' data plane. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 473-476

  ~~~
  dnv's own programs cannot fix this. State: fix later; it waits for a kernel whose thin pool has an option that holds a write back until the pool's commit
  ~~~

- `dnv/doc/human/scope.md` lines 469-471

  ~~~
  The host's kernel then cancels the flush on the dead path and completes it as success: a flush carries no data, so the multipath code has nothing to retry.
  ~~~

- `dnv/doc/human/scope.md` lines 484-486

  ~~~
  In 14 of the 17 runs, at least one write whose fsync was in flight at the reset did not read back from the new primary, while its fsync returned success.
  ~~~


### 10. scope.md §5.1 'A flush is not sent through a path read on an older kernel or before an upgrade'

**Limit.** Silent. A host reads whether a volume has a write cache when it connects, reconnects or rescans, not at a failover. A path read as 'no cache' sends no flush. On a controller node with a kernel older than 6.7 a standby's placeholder device reports no cache, so after a failover an fsync makes nothing durable. Three smaller cases remain (an upgrade from 0.1, a node that cannot make its cache device, a few seconds on a new primary's leg path). Accepted for the older kernel. (verified_in_source)

**Cause:** kernel dm error target before 6.7; hosts keep the write-cache reading of a path; dnv's placeholder devices under standby namespaces. **Caused by the kernel data plane:** partly. **Kind:** data_loss.

**What a replacement data plane needs.** The target reports one fixed write-cache attribute for a namespace on every path and in every state (standby, parked, not built), whatever device is beneath. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 505-506

  ~~~
  A path read as having no cache sends no flush: the kernel completes each flush on it at once.
  ~~~

- `dnv/doc/human/scope.md` lines 517-519

  ~~~
  First, on a controller node whose kernel is older than 6.7, a device that serves no data reports no write cache
  ~~~


### 11. scope.md §5.1 'A failover while the old primary still serves can lose a write the host was told was done, in some cases'; §8 'Hosts still on the old primary's path see IO errors from the fence'; architecture.md [D16]

**Limit.** Silent. An old primary that has not applied its demotion keeps serving. A write that lands on one leg and fails on a fenced leg is acknowledged from one copy; when md's record of that failure cannot be written, the new primary's md copies the first-place leg over the others. dnv orders the fences to avoid it; the loss stays for a loaded or agent-down disk node and other listed cases. A fenced old primary also returns IO errors, or zeros on reads. (verified_in_source)

**Cause:** md RAID1 arbitration, and dnv's fence design: no epoch on the data path, fences sent by the worker through disk node agents within time bounds. **Caused by the kernel data plane:** partly. **Kind:** data_loss.

**What a replacement data plane needs.** An ownership epoch checked on the data path at every disk node, so a stale owner's IO is refused there whatever the agents do; and a mirror that acknowledges a write a member missed only once that member's exclusion is durable. A stale owner must fail reads too. (inferred_from_source; the epoch is the design doc's own wording)

**Evidence.**

- `dnv/doc/human/scope.md` lines 557-559

  ~~~
  the legs look equal to md, and when the new primary starts the array, md copies the leg in its first place over the others
  ~~~

- `dnv/doc/llm/architecture.md` lines 9516-9517

  ~~~
  Closing that residue takes a fencing epoch checked on the data path (NVMe reservations, or a per-revision gate at the side exports).
  ~~~

- `dnv/doc/llm/architecture.md` lines 6959-6961

  ~~~
  dnv adds no fencing epoch of its own, so (b) is an explicit dependency on mdadm's behaviour ([D16]).
  ~~~


### 12. scope.md §5.1 'A write can be lost when the paths of a group die one after the other'

**Limit.** Silent, and no failover is needed. A network cut takes the paths of a RAID1 group away a few seconds apart. A write that lands on the second leg alone is acknowledged; md's record of the first leg's failure cannot reach the second leg; when both return, md copies the first-place leg over the other. On a meta group an fsync that returned success is undone. Nothing reports it. Read from the kernel's code, not seen in the lab. (verified_in_source)

**Cause:** md RAID1. **Caused by the kernel data plane:** yes. **Kind:** data_loss.

**What a replacement data plane needs.** The mirror records which member is stale somewhere a restart will find it (the members left, or the control plane's store) before it acknowledges a write that member missed, and fails the write when it cannot. After an unclean stop it never picks the copy source by position. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 628-630

  ~~~
  md's record of that failure cannot reach the second leg either, once its path is dead too.
  ~~~

- `dnv/doc/human/scope.md` lines 641-642

  ~~~
  State: fix later; no fix that costs little is known. Read from the kernel's code; not seen in the lab, whose cuts take every leg at the same moment.
  ~~~


### 13. scope.md §5.1 'An old primary can keep a thin pool from before a failover in a few rare cases'

**Limit.** Silent. The cn agent keeps in local files the failover number under which it built its arrays and thin pools, and removes them when the number changes. With the file lost, or after some etcd restores, an old primary serves a thin pool that misses another primary's writes: such blocks read as zeros, and the next commit writes the old records over the newer ones. State: fix later. Not seen in the lab. (verified_in_source)

**Cause:** cn agent: the owner's number is kept in local files, outside the pool's own metadata. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** The store's own metadata carries the owner's generation and refuses a load or a commit by an older owner; no local file decides it. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 645-646

  ~~~
  The cn agent keeps, in its local files, the number under which it built its arrays and thin pools.
  ~~~

- `dnv/doc/human/scope.md` lines 663-665

  ~~~
  a block written then reads as zeros, and the next commit writes the old records over the newer ones. State: fix later.
  ~~~


### 14. scope.md §5.1 'A torn snapshot can read as whole'

**Limit.** Silent. A snapshot is taken slice by slice, so a primary crash between two slices leaves a torn snapshot. The agent's mark of the tear lives in its local store and can be lost with the node, and a lost mark leaves no sign. Accepted. Not seen in the lab. (verified_in_source)

**Cause:** design: one thin pool per slice and no step that covers all slices; the mark kept in the agent's local store. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** One atomic snapshot step over all slices of a volume, or a durable record of intent outside the node. Under the plan the slices of one volume have different owner nodes, which makes this harder, not easier. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 666-668

  ~~~
  A snapshot is taken slice by slice. A primary crash between two slices, or a slice whose step was skipped or failed, leaves a torn snapshot.
  ~~~


### 15. scope.md §5.2 'The forced start' (four entries); §3 'A forced start from an older copy restores one group, not the pool'; §6.1 'An array create cut short…'

**Limit.** The forced start is the operator's way back when md will not start an array. It can put one group back to an older copy under newer groups. A half-copied leg that md marked in sync can be named with an override, and then serves bytes md never copied. A start cut short can leave legs that read as fresh, or no leg to start from. An array create cut short leaves a new group down on every cntlr. (verified_in_source)

**Cause:** md superblock and bad-block-list behaviour, mdadm's start rules, dnv's forced-start procedure, the operator's choice. **Caused by the kernel data plane:** partly. **Kind:** data_loss.

**What a replacement data plane needs.** A state for each member (in sync, copied up to X, stale) that is exact and has one authority; a copy target never marked in sync before its copy is whole; an array create that is atomic. Then the choice of the member to start from is safe and can be made without an operator. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 725-728

  ~~~
  md can end the copy by marking the leg it copied onto in sync, with the regions it never copied in that leg's bad-block list
  ~~~

- `dnv/doc/human/scope.md` lines 739-741

  ~~~
  hosts read, over the regions md never copied, whatever that leg's disk held there, possibly another pool's bytes, with no error
  ~~~

- `dnv/doc/human/scope.md` lines 2036-2037

  ~~~
  mdadm writes the legs' superblocks one after the other when it creates an array
  ~~~


### 16. scope.md §5.3 'A host's discard during a clone's copy can undo a later write'

**Limit.** Silent. While a clone copies, a host's discard marks a region as copied though a copy of it may still be on its way. A host write right after goes to the destination, and the late copy lands over it: the host reads the source's older bytes where it wrote. The procedure stops the hosts' discards during the copy. Read from the kernel's code, not seen in the lab. (verified_in_source)

**Cause:** dm-clone. **Caused by the kernel data plane:** yes. **Kind:** data_loss.

**What a replacement data plane needs.** A copy engine that orders a region's background copy against discards and writes to that region: a region is marked copied only when no copy of it is in flight. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 786-788

  ~~~
  State: fix later; the clean fix is in dm-clone, the kernel's device that copies a clone.
  ~~~

- `dnv/doc/llm/architecture.md` lines 6193-6195

  ~~~
  dm-clone takes a discard of a region not yet copied as "copied" without looking at a copy of that region in flight
  ~~~


### 17. scope.md §5.4 'A host taken off a subsystem's list keeps its connection where the controller node cannot end it'; §6.1 'A host's connection that does not end takes the subsystem's volumes off that controller node'; introduction.md 'Requirements'

**Limit.** Silent. The kernel target checks the host list only at connect. Ending one host's connection needs kernel 6.11 or newer, nvmet built with CONFIG_NVME_TARGET_DEBUGFS, debugfs mounted and no lockdown (Secure Boot). Elsewhere the agent starts with a flag, and a removed host keeps writing: two hosts can write one volume. Where the cut is tried and does not end, the node serves none of that subsystem's volumes. The lab rebuilds the nvmet modules for every kernel. Accepted. (verified_in_source)

**Cause:** kernel nvmet. **Caused by the kernel data plane:** yes. **Kind:** data_loss.

**What a replacement data plane needs.** A supported management call that ends the connections of one host to one subsystem and reports the result, also under Secure Boot, so that removal from the list always cuts access. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 827-830

  ~~~
  The option is off in the kernels of most distributions, Ubuntu, Debian and Fedora among them, and dnv gives no way to build it, since an NVMe target built by hand is not meant for production.
  ~~~

- `dnv/doc/human/scope.md` lines 798-799

  ~~~
  The kernel checks the list only when a host connects.
  ~~~

- `dnv/integtest/nvmet_debugfs.sh` lines 34-35

  ~~~
  (every new kernel needs a new build
  ~~~


### 18. scope.md §5.4 (the three Kubernetes entries)

**Limit.** Two Kubernetes machines with one host NQN defeat the detach: a lost machine writes the file system beside the new one, silently. A late detach by the old leader can end a new attach, and unflushed writes are lost. A machine whose host id changes under the same NQN makes no new path. States: accepted; fix later with no way known; fix later. All read from code, none seen in the lab. (verified_in_source)

**Cause:** the Kubernetes (CSI) driver, host identity files, the host's kernel. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** None: these sit in the Kubernetes driver and on the hosts. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 836-837

  ~~~
  The Kubernetes driver takes the content of a machine's `/etc/nvme/hostnqn` as the machine's name
  ~~~

- `dnv/doc/human/scope.md` lines 861-862

  ~~~
  State: fix later: no way to fix it is known, since a detach names only the volume and the machine.
  ~~~


### 19. scope.md §5.5 'An etcd restore can hand a volume's thin ids out again', 'An etcd restore over a cutover, a failover, a park or a namespace's delete…'; §3 'An etcd restore over a migration's cutover…'

**Limit.** Silent. etcd is the only record of the desired state. A restore to a backup's time can give a new snapshot an old volume's thin id and its data, make a migration's old side serve again beside the new one, move a primary back while the old one still serves, and bring a deleted namespace back. A check tool names most cases, and the operator stops host IO first. (verified_in_source)

**Cause:** control plane (etcd restore); thin ids are numbers the control plane hands out. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** Mostly none. It helps when volumes and owners are named inside the data plane's own metadata, so that a node can refuse an older restored state. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 904-906

  ~~~
  migration that moved a leg's data since then gets its switch to the new side back as not done: the old side serves again with old bytes, beside the new side
  ~~~

- `dnv/doc/human/scope.md` lines 882-883

  ~~~
  A restore sets a pool's next id back. A new volume can take the id of an old volume.
  ~~~


### 20. scope.md §5.5 'A disk node's agent that starts on older local files…', 'An older request can pass a node's revision check…'

**Limit.** An agent that starts on older local files builds old sides until the worker's first round. When an agent's file of an object does not decode, an older request from a second worker passes: on a primary a volume made since is removed with its data, and on a disk node a side serves an older primary again. Accepted; it needs a damaged file, an agent restart and an owner change at once. (verified_in_source)

**Cause:** node agents (desired state and revisions kept in local files); two workers at an owner change. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** None: any agent that keeps a desired state on its node and drives a data plane from it has this. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 955-959

  ~~~
  On a primary the converge of that request removes what the request does not name: a volume made since is removed with its thin id, and its data is gone.
  ~~~


### 21. scope.md §5.5 (three older-build entries); §7 'Upgrade'; §2 row 'Rolling upgrades'

**Limit.** No program checks which build its peers run, and a downgrade can lose data. Upgrades are lockstep: every dnv program stops and is replaced. Today the kernel keeps serving meanwhile: the upgrade case ran 'under a host's writes, with no failed write and no reaction'. (verified_in_source)

**Cause:** control plane (no build version in messages or records). **Caused by the kernel data plane:** no. **Kind:** operational.

**What a replacement data plane needs.** None from the data plane. A data-plane application that ships with the project adds its own restart to every upgrade: it must keep or hand over IO while it is replaced, and its on-disk formats need version rules. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2190-2192

  ~~~
  There is no rolling upgrade, since no message carries a build version, and two builds that differ in a message would misread each other with no error.
  ~~~

- `dnv/doc/human/scope.md` lines 1052

  ~~~
  The kernel keeps the devices.
  ~~~

- `dnv/doc/human/scope.md` lines 2144

  ~~~
  upgrades a cluster of 0.1 in lockstep in the order of steps 2 to 11 on the lab, under a host's writes, with no failed write and no reaction
  ~~~


### 22. scope.md §3 'Steps of a caller that can break the promise' (transfer, clone inputs, list piece); §5.5 'A change without a revision token overwrites another operator's change'

**Limit.** Silent wrong data from a caller's steps. A host listed on a transfer by mistake can write the source while a clone copies it. Clone inputs (slice count, stripe, block, a piece's place) are taken as typed, and one wrong number makes the clone read zeros. A delete by name with no revision token can delete a volume that another caller made again. All accepted. (verified_in_source)

**Cause:** gateway API and operator input. **Caused by the kernel data plane:** no. **Kind:** data_loss.

**What a replacement data plane needs.** None for most. An export that only reads would close the transfer case; today the gateway cannot tell a reader from a writer. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 175-177

  ~~~
  State: accepted, because the gateway cannot tell a reading controller node's connection from a writing host's.
  ~~~

- `dnv/doc/human/scope.md` lines 195-197

  ~~~
  a region the source wrote is marked copied with no copy, and the clone reads zeros there, with no error
  ~~~

- `dnv/doc/human/scope.md` lines 1021-1022

  ~~~
  a delete by name can delete a volume that another caller made again under that name since the read, with its data
  ~~~


### 23. scope.md §3 'The network and root are trusted'; §2 row on authentication and encryption; introduction.md 'Status and limits' (who can read what)

**Limit.** dnv checks no user. A host is known by its NQN alone and can claim any NQN. All traffic is plain text. Anyone who reaches a disk node's port can read old bytes of recycled extents; anyone who reaches an agent's port can send it a desired state. Authentication and encryption are out 'for good'; a login of hosts with keys is 'not yet'. Accepted: deploy on an isolated network. (verified_in_source)

**Cause:** design (a trusted network); deployment. **Caused by the kernel data plane:** no. **Kind:** security.

**What a replacement data plane needs.** None by the record. A target the project owns could add a host login or encryption, but scope.md gives those to 'the service above dnv and the network'. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 111-112

  ~~~
  dnv checks no user. A host is known by its NQN alone, and a host can claim any NQN.
  ~~~

- `dnv/doc/human/scope.md` lines 69

  ~~~
  | Authentication of users. Encryption on the wire or at rest. | for good: the service above dnv and the network own them |
  ~~~


### 24. scope.md §3 'A controller node that holds a cntlr of two pools that share a subsystem name changes that subsystem for neither pool'

**Limit.** The move of a volume to another pool asks for the same subsystem NQN in both pools, and one controller node's kernel holds one subsystem per NQN. Where one node holds a cntlr of both pools, only the cntlr that built the subsystem serves; the other pool's hosts have no path through that node until a cntlr moves. Accepted; seen in the cn agent suite. (verified_in_source)

**Cause:** one kernel NVMe target per node, with one subsystem per NQN; dnv's volume move under one NQN. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** Target objects kept apart per pool on one node, or a volume move that does not need two subsystems of one NQN. Any single target holds one subsystem per NQN. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 269-271

  ~~~
  A controller node's kernel holds one subsystem for each NQN, and the move of a volume to another pool asks for the same NQN in both pools.
  ~~~


### 25. scope.md §6.1 'Thin pool metadata that thin_check finds damaged has no repair flow in dnv'

**Limit.** A failed commit leaves a thin pool read-only with a mark that it needs a check. A failover runs thin_check and loads the pool as of its last commit. When thin_check finds damage, the pool stays down, no further failover starts, and the procedure says to stop. State: fix later. (verified_in_source)

**Cause:** dnv (no repair flow built); one metadata structure per slice. **Caused by the kernel data plane:** no. **Kind:** availability.

**What a replacement data plane needs.** Any thin layer needs a metadata check and a tested repair path with tools. The kernel pieces come with such tools (thin_check, thin_dump); a replacement must bring its own. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1115-1117

  ~~~
  When thin_check finds the metadata damaged, the new primary loads no pool, its row names damaged metadata, and the worker starts no further failover
  ~~~

- `dnv/doc/human/scope.md` lines 1121-1122

  ~~~
  State: fix later for damaged metadata, since no way to repair it is tried
  ~~~


### 26. scope.md §6.1 'A group whose in-sync leg dies during a copy waits for a forced start', 'A member md keeps dropping…; a slow leg reads ok', 'Leg repair for bad blocks can take the leg out…'; §10 'Nothing limits recovery load'

**Limit.** During a repair the group runs on one leg for the whole copy; if that leg dies, md will not start from the half-copied leg, and an operator must force the start. md drops a leg on a read error, and dnv puts it back until an md check, every 30 days by default, heals the sector. A slow leg reads ok and every write waits for it; nothing acts on it. No copy speed is set. (verified_in_source)

**Cause:** md RAID1 behaviour and dnv's repair flow, which does not yet use md's replace step. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** A rebuild by replace (the old member stays readable until the new one is whole), repair of a read error without dropping the member, a way to drop or pass by a slow member, and a rebuild rate set per pool. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1470-1472

  ~~~
  Fix later, the real fix: md's replace step, in which the primary adds the new leg before the old leg leaves the array
  ~~~

- `dnv/doc/human/scope.md` lines 1181-1182

  ~~~
  A leg with slow IO reads ok, and every write of the group waits for it.
  ~~~

- `dnv/doc/human/scope.md` lines 2948-2950

  ~~~
  A dead disk node starts a full copy in every group it held, and a dead controller node fails over every primary it held, all at about the same time. The agents set no copy speed on md.
  ~~~


### 27. scope.md §6.1 'A machine that holds a pool's primary and a leg of a group stops the group when it stops', 'A failover does not bring a pool back while a disk node's agent takes no syncup'

**Limit.** With two legs, a leg left alone still records both legs as in sync, so md does not start the array from it: the pool waits for the lost machine or for an operator's forced start. The same holds when a disk node's agent takes no syncup (stopped, cut off, store disk full) and so never opens the new primary's path: after a failover the pool serves nothing. Accepted. Read from code, not seen in the lab. (verified_in_source)

**Cause:** md RAID1 membership kept only in the members' superblocks; two legs; placement; the disk node agent as the only opener of a new primary's path. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** The membership of a mirror (which members are in sync) recorded in a store that survives the loss of the owner and of a member, so that a member known to be in sync starts alone with no operator; with three members, a majority rule. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1909-1911

  ~~~
  leg on the other machine still records both legs as in sync, so md does not start the array from it alone, and the new primary leaves the group stopped.
  ~~~

- `dnv/doc/human/scope.md` lines 1990-1991

  ~~~
  Only a disk node's agent opens a new primary's path to a side, and only in the converge of a syncup.
  ~~~


### 28. scope.md §6.1 'What a host wrote in a clone's source reaches the controller node', 'A controller node's sweep removes two things that may be an operator's'; §7 'Prepare a node'; §10 'The system's own md check must be switched off on a controller node'; introduction.md 'Requirements' (node settings)

**Limit.** dnv's devices are plain kernel devices that the node's own services see. Every node needs three udev rules that keep the system's md assembly, LVM scan and bcache off them, an mdadm.conf setting, an lvm setting and masked md check timers. A clone's source carries no dnv name, so a tenant's bcache superblock or file system label there meets the stock udev rules. The agent's sweep can remove an operator's empty subsystem. Accepted. (verified_in_source)

**Cause:** kernel block layer and udev (devices and tenant bytes are visible to the node's system services); nvmet state shared by the whole node. **Caused by the kernel data plane:** yes. **Kind:** operational.

**What a replacement data plane needs.** Data-plane objects that are private to the data-plane process: no tenant byte shows as a system block device, and nothing else on the node can assemble, scan, check or hold them. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1232-1234

  ~~~
  device that carries none of dnv's names, so dnv's udev rules do not reach it, nor the partitions the kernel finds on it from the source's partition table
  ~~~

- `dnv/doc/human/scope.md` lines 2096

  ~~~
  the udev rules on every node that keep the system's own md assembly, LVM and bcache off dnv's devices
  ~~~

- `dnv/doc/human/scope.md` lines 3027-3029

  ~~~
  While one runs, md starts no copy onto a new leg, so a repair waits behind it
  ~~~


### 29. scope.md §6.1 'A disk node whose network answers while its NVMe target is stuck slows every connect of a controller node'; §8 'One slow or stuck command holds the agent's other work'; §10 'Build time at the widest slice count'

**Limit.** The kernel of a machine makes one NVMe connect at a time, so a disk node whose target is stuck holds every other connect of that machine, a host's too. A command in an uninterruptible kernel wait outlives every timeout; the agent's reports age, and the worker can count a missed round. A primary's build at 32 slices is bounded by the time to start its commands; the one run at 32 slices had a failover pause of 22 s. Accepted. (verified_in_source)

**Cause:** kernel NVMe host connect path and uninterruptible kernel waits; management through external commands (mdadm, dmsetup, nvme-cli). **Caused by the kernel data plane:** yes. **Kind:** availability.

**What a replacement data plane needs.** Management calls that do not block each other, run per target, end at the caller's timeout and can be cancelled, with no process started for each step. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1390-1391

  ~~~
  State: accepted: dnv has no way to cut short a connect the kernel makes.
  ~~~

- `dnv/doc/human/scope.md` lines 2581-2586

  ~~~
  A command in an uninterruptible kernel wait outlives every timeout.
  ~~~

- `dnv/doc/human/scope.md` lines 3056-3057

  ~~~
  A primary's build at 32 slices is bounded by the time to start its commands.
  ~~~


### 30. scope.md §7 'Part of md's behaviour is tested in the lab only'; §10 'Every controller node of a cluster runs one kernel series'; introduction.md 'Requirements'

**Limit.** Failover safety and the forced start rest on mdadm's and the kernel's md behaviour, tested on the lab's kernel 7.0 series and mdadm 4.5 only; one part (which leg a start copies from) is checked by a script run by hand on one VM. From kernel 6.19 md writes a superblock that older kernels refuse, so all controller nodes must run one kernel series, or a failover cannot assemble the pool. Accepted. (verified_in_source)

**Cause:** kernel version, and md and mdadm behaviour as an outside dependency. **Caused by the kernel data plane:** yes. **Kind:** operational.

**What a replacement data plane needs.** The behaviours that failover safety rests on are specified, tested and versioned with the project's own release, and on-disk formats change only by the project's decision, with stated rules for nodes of mixed builds. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2209-2211

  ~~~
  Failover safety and the forced start rest on mdadm's and the kernel's md behaviour, tested on the lab's.
  ~~~

- `dnv/doc/human/scope.md` lines 2998-3000

  ~~~
  From kernel 6.19 on, md records a new array's block size in bytes of its superblock that older kernels read as padding and refuse.
  ~~~

- `dnv/doc/llm/architecture.md` lines 9482-9483

  ~~~
  md's assembly behaviour is therefore a load-bearing external dependency.
  ~~~


### 31. scope.md §10 'At the defaults, a pool of more than four slices takes a smaller stripe…', 'A clone between pools of some slice counts is refused', 'A pool made before dnv bounded the block…', 'A disk whose best IO size is above 4 MiB…'

**Limit.** A controller node's kernel refuses, over TCP, a command with more than 4 MiB of data; the lab saw host IO errors on a five-slice pool. dnv now halves the stripe above four slices (first writes cost more, discards free less), refuses clones between some slice counts, refuses migrations in pools with a block above 4 MiB, and older pools need a setting on every host. Accepted. (verified_in_source)

**Cause:** kernel nvmet over TCP (a bound on a command's data, no setting that tells hosts a smaller largest transfer); IO hints passed up by dm-stripe and dm-clone. **Caused by the kernel data plane:** yes. **Kind:** performance.

**What a replacement data plane needs.** A target that tells hosts the largest transfer it takes, so that hosts split larger IO, and IO hints that the project sets itself instead of taking them from the device stack. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2836-2838

  ~~~
  A controller node's kernel refuses, over TCP, a command that carries more than 4 MiB of data, since a kernel fix of 2026 that the distributions' kernels carry
  ~~~

- `dnv/doc/llm/architecture.md` lines 9752-9753

  ~~~
  the lab's kernels have no port setting that would tell a host a smaller largest transfer
  ~~~


### 32. scope.md §8 'The failover pause is the full stack build on the new primary'; §6 table row 'A controller node is down and comes back'; introduction.md 'Status and limits'

**Limit.** A standby holds no array and no thin pool, so a write in flight waits until the new primary has built the whole stack: about 2 s at one slice, 3 s at four, 22 s in the one run at 32 slices. Before that the worker needs 6 to 10 s to judge a dead node. In the many-pools case at 64 pools, hosts were served again up to 25.8 s after the cut. Accepted. (verified_in_source)

**Cause:** dnv design (a standby holds nothing; detection by check rounds); md and dm-thin built on one node at a time; build by commands. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** A standby that already holds the mirror and the thin store open without owning them, and a takeover whose time does not grow with the slice count. The 6 to 10 s of detection belong to the control plane. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2440-2442

  ~~~
  A standby holds no array and no thin pool. The write in flight waits until the new primary has built the whole stack.
  ~~~

- `dnv/doc/human/scope.md` lines 2462-2463

  ~~~
  State: accepted. Fix later, large: a standby that pre-assembles its arrays.
  ~~~

- `dnv/doc/human/introduction.md` lines 623-624

  ~~~
  about 2 s at one slice, 3 s at four slices and, in the one run at 32 slices, 22 s
  ~~~


### 33. scope.md §8 'A controller node that comes back after a network cut fails a host's writes for a few seconds'; §6.1 'An agent restart during a fence can leave devices suspended', 'A leg's device left suspended under a RAID1 array…'

**Limit.** A controller node cut off from the network hears nothing of its demotion and keeps telling hosts that it serves. When it returns, hosts' writes there fail for a few seconds and reads can return zeros; one run at 64 pools had 112 failed writes. The fence is a device-mapper reload on the disk node: an agent restart during it can leave devices suspended with no timer, and a suspended leg device under an array can stay until an operator runs `dmsetup resume`. Accepted. (verified_in_source)

**Cause:** dnv fence design: no lease or epoch on the old owner; fence by device-mapper reloads that agents drive. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** An owner that stops serving by itself when it loses its lease, and a fence that is one atomic step of the data plane, with no suspended state half-way that outlives the agent. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2530-2531

  ~~~
  the node hears nothing of this, so it keeps telling hosts that it serves those volumes
  ~~~

- `dnv/doc/human/scope.md` lines 1663-1665

  ~~~
  A restart during that wait can leave the old primary's devices on the side suspended, with no timer to end it.
  ~~~

- `dnv/doc/human/introduction.md` lines 679-680

  ~~~
  at 64 pools 112, 56 on each host, in one of the two runs that reached the cut
  ~~~


### 34. scope.md §6 table row 'The network between hosts and a controller node is cut'; §6.1 'A fault only a host sees never fails over', 'A host keeps a withdrawn path', 'An nvme-stas host loses every path…', 'A host whose cdcs leave out some pools…'

**Limit.** dnv reads the agents, never a host: when hosts cannot reach the primary nothing fails over, and an operator works through a long procedure by hand. Hosts depend on a follower of the discovery log (nvme-stas). A path connected by hand is never dropped, a stale cdc can list a failed-over primary for up to 300 s, and a wrong cdc range drops volumes; then writes not yet flushed are lost. (verified_in_source)

**Cause:** design (one serving path per pool; no health signal from hosts); host software (nvme-stas, the cdc). **Caused by the kernel data plane:** no. **Kind:** availability.

**What a replacement data plane needs.** None from the data plane. Several optimized paths, as the plan proposes, would let a host's multipath go round a controller node it cannot reach; that is a change of topology, and the limits of discovery and host software stay. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1046

  ~~~
  Nothing. dnv reads the agents, never a host. The primary stays the primary and stays in the cdc's answer.
  ~~~

- `dnv/doc/human/scope.md` lines 1748-1749

  ~~~
  A path connected by hand, or to a controller named in stacd's own configuration, is never dropped.
  ~~~


### 35. scope.md §6.1 'A Kubernetes mount waits for ever when no cntlr of its volume comes back', 'A Kubernetes mount does not follow a new device', 'A cntlr replacement on a one-cntlr pool can cost the volume its path'; §8 (Kubernetes entries)

**Limit.** A Kubernetes mount that loses its last path keeps the dead device; a later connect makes a new device that the mount does not follow, and the pods must be stopped. A replaced cntlr takes the same controller id, so its path cannot join while the host holds the old one. A cntlr or cdc that does not answer holds up a Kubernetes node for about a minute. Accepted; no fix is planned. (verified_in_source)

**Cause:** the host's kernel and the Kubernetes (CSI) driver; NVMe controller ids. **Caused by the kernel data plane:** no. **Kind:** availability.

**What a replacement data plane needs.** None: hosts keep their Linux kernel under any data plane on the nodes. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1788-1790

  ~~~
  Once the subsystem's last connection is gone, the mount keeps the dead device, and a later connect makes a new device that the mount does not follow.
  ~~~

- `dnv/doc/human/scope.md` lines 2353-2355

  ~~~
  no signal ends some waits in the kernel: the first command of a new connection, a read of a cdc's answer on a connection that stays open
  ~~~


### 36. scope.md §6.1 ('A primary that never reports its stack built waits for the longer threshold', 'The "same error" rule can keep a pool on a primary that cannot serve', 'Worker membership windows', 'A part a converge keeps failing to build…'); §8 (clocks, one slow syncup, reactions on old reports)

**Limit.** Many waits belong to the worker. A primary that never reports its stack built is moved only after 600 s at the defaults. The 'same error' rule can keep a pool on a primary that cannot serve. At each owner change two workers can drive one pool, or none, for a few seconds. Reactions read reports up to four intervals old, and clocks shift them. Nearly all are accepted, many 'by design'. (verified_in_source)

**Cause:** control plane (the worker, its membership in etcd, its thresholds). **Caused by the kernel data plane:** no. **Kind:** availability.

**What a replacement data plane needs.** None: these are rules of the control plane and stay with any data plane. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 1835-1836

  ~~~
  It is failed over or replaced only after the longer of the primary and the cntlr thresholds, 600 seconds at the defaults
  ~~~

- `dnv/doc/human/scope.md` lines 1679-1680

  ~~~
  Workers meet only in etcd. At every owner change two workers can drive the same pool, or none, for a few seconds.
  ~~~


### 37. scope.md §9 'No metrics, no alerts'; §2 row 'Metrics, health endpoints of dnv's own programs, and alerts'

**Limit.** No dnv program serves metrics, profiles or health over a port. The logs are the only alert and are not rotated. A slow leg, a subsystem that no cdc serves and a frozen worker watch show only when a person asks, in a log line, or not at all. State: not yet. (verified_in_source)

**Cause:** control plane (not built). **Caused by the kernel data plane:** no. **Kind:** operational.

**What a replacement data plane needs.** None needed. Counters that a data plane gives can feed it, but the missing part is dnv's own. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2679-2680

  ~~~
  The logs are the only alert: the records at the warn and error log levels are the ones an operator must look at.
  ~~~


### 38. scope.md §10 'One primary per pool bounds a volume's throughput', 'No throughput or latency figures are published'; §2 row 'More than one primary per pool'; introduction.md 'Status and limits'

**Limit.** Every volume of a pool is served by its one primary. More than one primary is 'not yet', and the entry names no kernel reason. dnv publishes no throughput or latency figure and knows no production deployment, so its record shows no measured limit of the kernel data plane's speed. (verified_in_source)

**Cause:** design (one primary per pool); the project's status. **Caused by the kernel data plane:** no. **Kind:** performance.

**What a replacement data plane needs.** Several controller nodes that serve one pool at once, with a rule that keeps one writer per slice or orders the writes among them. That is the plan's topology and its stale-write spec, not something dnv's record says the kernel pieces lack. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2771-2773

  ~~~
  Every volume of a pool is served by its one primary, and slices split the work inside that node, never across nodes.
  ~~~

- `dnv/doc/human/scope.md` lines 85

  ~~~
  | More than one primary per pool | not yet |
  ~~~

- `dnv/doc/human/introduction.md` lines 544

  ~~~
  No production deployment is known.
  ~~~


### 39. scope.md §10 'A host discard frees space only over whole aligned blocks on every slice', 'A deleted volume's space can stay in use on the disks', 'A thin id can leak after a failed delete', 'A pool's thin ids run out; a slice's data space is capped at creation'

**Limit.** A thin pool frees whole blocks only and completes a shorter discard with success. With a stripe below the block, as at the defaults with more than four slices, `fstrim` can report success and free nothing. A deleted volume's space can stay in use on the disks, a thin id can leak after a failed delete, and a slice's data space is capped at creation. Accepted, or fix later. (verified_in_source)

**Cause:** dm-thin's block size with dnv's stripe geometry; dnv's delete flow. **Caused by the kernel data plane:** partly. **Kind:** operational.

**What a replacement data plane needs.** A discard unit that is small against the stripe, and a delete that frees space down to the disks. Any thin layer with an allocation unit has the first limit in some form. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2959-2960

  ~~~
  A thin pool frees whole blocks only, and completes a shorter or misaligned discard with success.
  ~~~

- `dnv/doc/human/scope.md` lines 2969-2971

  ~~~
  Then a discard frees a block on one slice only when it covers nearly the slice count times the block, and `fstrim` can report success and free nothing.
  ~~~


### 40. scope.md §10 'A CSI volume costs a pool', 'Every change of a pool sends the whole desired state to its sides and cntlrs', 'One cntlid slot serves most subsystems and can run out'; §8 'A disk node's side reports go old while many pools build'; introduction.md 'Status and limits'

**Limit.** Under the CSI driver every volume is a pool: at most 128 volumes per controller node at two cntlrs each, and four sides per RAID1 volume at create. Every change of a pool sends the whole desired state to every side and cntlr. Building 64 pools at once took 314 s and aged the disk nodes' reports to 14-18 s. One nvmet slot of controller ids can run out, and connects are then refused. (verified_in_source)

**Cause:** control plane and CSI design; nvmet controller ids for the last item. **Caused by the kernel data plane:** no. **Kind:** performance.

**What a replacement data plane needs.** None: these are costs of dnv's object model and of its fan-out. Under the plan each volume also needs exports between controller nodes, which adds objects per volume. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2923-2925

  ~~~
  A controller node holds at most 256 cntlrs, so with the default two cntlrs per volume a cluster holds at most 128 volumes per controller node it has.
  ~~~

- `dnv/doc/human/introduction.md` lines 685-687

  ~~~
  Building 64 pools at once took 314 s with no failover; the disk nodes' reports of their sides grew 14 to 18 s old meanwhile
  ~~~


### 41. scope.md §2 'What dnv does not do'

**Limit.** Out for good: QoS, backup, redundancy other than RAID1, platforms other than Linux x64. Not yet: RAID1 with three legs, more than one primary per pool, growing a volume, a revert to a snapshot, rolling upgrades, transports other than NVMe/TCP, disks with blocks other than 512 bytes, and a change of thresholds, budgets or locations after creation. No row names the kernel as the cause. (verified_in_source)

**Cause:** the project's scope and dnv's own model. **Caused by the kernel data plane:** no. **Kind:** other.

**What a replacement data plane needs.** None stated. The plan's three-member raid1 and its several active cntlrs are two 'not yet' rows; its refusal of raid5f agrees with 'Redundancy other than RAID1: for good'. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 73-74

  ~~~
  | Redundancy other than RAID1 | for good |
  ~~~

- `dnv/doc/human/scope.md` lines 84

  ~~~
  | Disks of logical blocks other than 512 bytes, such as 4 KiB disks | not yet; the dn agent refuses such a disk
  ~~~


### 42. scope.md §8 'A migration between two disk nodes of one machine has no steady path'; §6.1 'Space of a dropped side can stay in use for a while'

**Limit.** Two disk nodes of one machine share its kernel target, and the two sides of one leg export the same subsystem and namespace there, so each takes them from the other about once in each check round: the leg's IO waits or fails. The gateway keeps such migrations apart by host name, which does not always name a machine. A dropped side's space can stay in use while another agent's export is young. Accepted. (verified_in_source)

**Cause:** one kernel NVMe target per machine, shared by several dn agents. **Caused by the kernel data plane:** partly. **Kind:** availability.

**What a replacement data plane needs.** One target for each node agent, so that two agents on one machine never share export names. It matters mostly for labs and for dense machines. (inferred_from_source)

**Evidence.**

- `dnv/doc/human/scope.md` lines 2256-2257

  ~~~
  Two disk nodes of one machine share its kernel, and the two sides of one leg export the same subsystem and namespace there
  ~~~


## Kernel changes dnv waits for or works around

- dm-thin: an option that holds a write back until the pool's commit. This is the only limit whose state says it waits for a kernel. scope.md 473-476: "dnv's own programs cannot fix this. State: fix later; it waits for a kernel whose thin pool has an option that holds a write back until the pool's commit, which dnv will use once kernels carry it." introduction.md 606-608 says the same. The docs name no patch, no kernel version and no upstream thread (not_found). (verified_in_source)
- dm-clone: a discard must not mark a region copied while a copy of it is in flight. scope.md 786-788: "State: fix later; the clean fix is in dm-clone, the kernel's device that copies a clone." The mechanism is in architecture.md 6193-6197. dnv guards its own discards by pausing the writers and cannot guard a host's. (verified_in_source)
- nvmet: end one host's connection. scope.md 810-813: "A kernel can do this when it is 6.11 or newer, its NVMe target is built with the kernel option `CONFIG_NVME_TARGET_DEBUGFS` and loaded, configfs is mounted, debugfs is mounted at /sys/kernel/debug, and the kernel is not under lockdown". scope.md 827-830: the option "is off in the kernels of most distributions, Ubuntu, Debian and Fedora among them, and dnv gives no way to build it, since an NVMe target built by hand is not meant for production." The lab already rebuilds the six nvmet modules for each kernel: integtest/nvmet_debugfs.sh 2-3 and 34-35, "every new kernel needs a new build". (verified_in_source)
- md RAID1: no lost write when md's record of a failed leg cannot be written (paths that die one after the other; a failover while the old primary serves). scope.md 641: "State: fix later; no fix that costs little is known." No kernel change is named. At a failover dnv works round it with the order of fences, which rests on md behaviour: "when the legs' records read equal, the start of the array copies the leg in its first place over the others" (scope.md 2219-2222), checked by a script run by hand. (verified_in_source; that a full fix would sit in the mirror itself is inferred_from_source)
- A fencing epoch on the data path. architecture.md 9516-9517: "Closing that residue takes a fencing epoch checked on the data path (NVMe reservations, or a per-revision gate at the side exports)." architecture.md 6959-6961: "dnv adds no fencing epoch of its own, so (b) is an explicit dependency on mdadm's behaviour". scope.md does not list this as a kernel wait. A per-revision gate at an export would be a change of the target (inferred_from_source).
- md RAID1: stop or re-assemble a broken array in place. scope.md 1083-1085: "At a level that builds thin pools the pool holds every array, and md cannot stop an array that is held." State accepted: dnv waits for nothing here and uses a failover or a forced start instead. (verified_in_source)
- md's replace step: a feature md has and dnv does not use yet. scope.md 1470-1472: "Fix later, the real fix: md's replace step, in which the primary adds the new leg before the old leg leaves the array". This is dnv's own work, not a kernel change. (verified_in_source)
- nvmet over TCP: a way to tell hosts the largest transfer. scope.md 2836-2838: "A controller node's kernel refuses, over TCP, a command that carries more than 4 MiB of data, since a kernel fix of 2026 that the distributions' kernels carry". architecture.md 9752-9753: "the lab's kernels have no port setting that would tell a host a smaller largest transfer". A kernel update changed behaviour under dnv; dnv changed its geometry rules instead of waiting. (verified_in_source)
- Kernel NVMe host driver: connects and waits that the caller can bound. scope.md 1390-1391: "dnv has no way to cut short a connect the kernel makes." scope.md 2586: "State: accepted; the waits are the kernel's." introduction.md 404-408: `nvme_core.io_timeout`, one setting for the whole node, "is the only bound on a write to a disk that stalls". All accepted; no change is waited for. (verified_in_source)
- Kernel version rules that dnv follows and cannot change. scope.md 2998-3000: "From kernel 6.19 on, md records a new array's block size in bytes of its superblock that older kernels read as padding and refuse." scope.md 517-519: before 6.7 "a device that serves no data reports no write cache". introduction.md 347-349: dnv is tested on the 7.0 series "and with mdadm 4.5" only. (verified_in_source)
- A standby that pre-assembles its arrays. scope.md 2462-2463: "State: accepted. Fix later, large: a standby that pre-assembles its arrays." It is worded as dnv's own fix. scope.md does not say whether md and dm-thin let two nodes hold one array and one pool open (not_found). (verified_in_source)

## Limits that would stay with any data plane

- The host's half of the fsync loss. scope.md 469-471: "The host's kernel then cancels the flush on the dead path and completes it as success". Hosts stay Linux with native multipath, so any data plane that completes a write before it is durable keeps this loss. Hosts also read a path's write-cache attribute only at connect, reconnect or rescan (scope.md 501-504). (verified_in_source; the consequence is inferred_from_source)
- One lost group loses the pool. scope.md 318-319: "Every volume is striped over all slices, so the whole pool's data is lost." Three members lower the chance of losing a group; the striping keeps the amplification. Under the reviewer's reading of the plan a volume also needs every slice's owner to serve, so the loss of any active controller node pauses the whole volume until a standby takes that slice. (first part verified_in_source; second inferred_from_source)
- Fencing with no epoch on the data path is a design gap, not a kernel fault: "[D16] Failover fencing has no epoch" (architecture.md 9424). A new data plane closes it only if the epoch check is designed and built into it. The ticket spec's own summary covers two paths to one live owner (ticket-admission-spec.md 19-25); the change of a slice's owner is a separate case. (verified_in_source; the last clause is inferred_from_source)
- Control-plane behaviour: etcd restore hazards (scope.md 881-922), lost records (1590-1601), worker membership windows (1679-1686), reaction thresholds and the 'same error' rule (1834-1866), reactions on old reports (2572-2580), clocks (2543-2561), agents' local files and revision checks (923-984). (verified_in_source)
- Detection time. scope.md 1044: "a failover comes about 6 to 10 seconds after the node dies". That part of the pause comes from the worker's check rounds and thresholds. A dead disk node needs some timeout with any transport (scope.md 420-435): the value can be chosen, not removed. (verified_in_source; second sentence inferred_from_source)
- Hosts and discovery: hosts that keep a withdrawn path (scope.md 1748-1768), nvme-stas dropping every path (1734-1747), cdc ranges (1800-1821), Kubernetes mounts that do not follow a new device (1786-1799), host NQN and host id mistakes (835-877), kernel waits on a Kubernetes node (2351-2366). A fault only a host sees (1687-1733) stays as long as the control plane reads no host. (verified_in_source)
- Trust model: no user check, an NQN that anyone can claim, plain text, agent and etcd ports with no login (scope.md 111-121). Authentication and encryption are out 'for good' (scope.md 69). (verified_in_source)
- Steps an operator forces and mistakes a caller makes: a forced start from an older copy, a forced finish and a forced cancel of a migration, clone inputs taken as typed, a transfer's host list, changes with no revision token (scope.md 155-267, 1017-1026). A new mirror still needs its own 'start from this member' procedure and guide. (verified_in_source; last sentence inferred_from_source)
- Windows of the design: a clone and a migration each need two places for a time (scope.md 335-343), a snapshot taken slice by slice can tear (666-679), auto-grow is best effort (397-419), a pool without RAID has no second copy (325-334). (verified_in_source)
- Lockstep upgrades, no downgrade, no build version in messages (scope.md 985-992, 2185-2194); no metrics and no alerts (2679-2698); one pool for each CSI volume and the ceilings that follow (2921-2932). (verified_in_source)
- Thin provisioning in general: space freed in whole allocation units (scope.md 2958-2978), a pool that runs out of space (397-419), damaged metadata that needs a checked repair path (1108-1136). (verified_in_source; that any thin layer has them is inferred_from_source)
- What the kernel pieces give today must be given again, or it becomes a new limit: the zero-fill the tenant promise rests on (scope.md 102-104, "dm-thin zeroes a block before the first partial write lands on it"), a copy of only the changed regions onto a returning leg (1043), md's check and its bad-block list (1145-1166), devices that outlive a restart or an upgrade of dnv's programs (1052, "The kernel keeps the devices."), and metadata tools such as thin_check. (quotes verified_in_source; the consequence is inferred_from_source)

## Questions the reader could not settle

- Does the replacement thin layer complete an allocating write only after its mapping is durable? This is the one property dnv says it waits on the kernel for (scope.md 473-476). Not checked here.
- Does the replacement mirror make a member's exclusion durable before it acknowledges a write that member missed, and how does it choose the copy source after an unclean stop of three members? This md behaviour is behind two silent losses (scope.md 551-642).
- Does the replacement mirror copy only the changed regions onto a returning member, and does it scrub and track bad sectors? If not, each short outage of a disk node is a full copy of every leg on it, and "Nothing limits recovery load" (scope.md 2948).
- With several active cntlrs, what does a flush mean? scope.md 440-442 ties durability to "the primary that took the write". A flush sent on one path would have to cover the writes sent on the other paths and through the relays.
- Can a standby hold a slice's mirror and store open before it takes over? If not, the failover pause (scope.md 2440-2463) stays, and it is met at the loss of any active controller node, not only of one primary.
- How is the data-plane application restarted or upgraded without stopping IO on its node? Today "The kernel keeps the devices." (scope.md 1052) and an upgrade ran with no failed write (scope.md 2144).
- Why are three legs and more than one primary 'not yet' (scope.md 74, 85)? The record gives no kernel reason. Were they tried on the kernel pieces before this plan? not_found in the docs I read.
- Would kernel patches or out-of-tree modules for the few named gaps (the dm-thin option, the dm-clone discard, nvmet's host cut, a largest-transfer setting) cost less than a new data plane? dnv already builds nvmet modules in its lab (integtest/nvmet_debugfs.sh) and calls that "not meant for production" (scope.md 829-830).
- dnv has no throughput or latency figure (scope.md 2775) and no production deployment (introduction.md 544). What measured need, besides control of the source, drives the change?
- How does a snapshot, taken slice by slice today (scope.md 666-668), work when each slice has a different owner node?
- What becomes of the node densities measured today (256 cntlrs on a guest of 8 CPUs and 3.3 GiB; 1024 sides on 2 CPUs and 7.2 GiB; introduction.md 730-732) and of the one-machine tutorials under the new data plane? A question only; not checked.
- Who owns the on-disk formats and their rules across builds? Today a kernel release changed md's superblock (scope.md 2998-3000) and dnv answered with a rule. With a data plane of its own, a mixed or downgraded cluster becomes the project's own problem.
