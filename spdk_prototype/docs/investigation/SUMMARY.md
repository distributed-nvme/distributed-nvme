# Summary of the findings

> Carried 2026-12-06 with the investigation record; only references that left the record were
> rewritten (mechanically), nothing else changed. SPDK paths without a prefix mean SPDK's own tree;
> labels: the note atop [README.md](README.md).

This is the short form. Each line points to the brief under `topics/` that holds the facts
with their proof. Nothing here was built or run: every time and size is computed
(`METHOD.md`). Words: cntlr, primary, standby, CN (controller node), DN (disk node), pool,
slice, leg, side, volume; "lvol store" is SPDK's lvstore. The suspend module is the author's
second custom module; the evidence also calls it gate, switch, pass-through and `dnv_switch`.

## The bottom line

Moving dnv's data plane to SPDK is workable and fixes real problems, but stock SPDK 26.09 is
weaker than the kernel pieces dnv uses today in redundancy and failover. The author then chose
to write a custom mirror and a suspend module out of tree, to serve a pool from one cntlr at a
time, and to accept a custom SPDK branch where core code must change (`DECISIONS.md`, which
also says how firm each choice is). Three skeptics attacked the reviewer's draft of this
path. Its shape survived; many of its rules did not. The investigation gave the rules the
mirror must follow, corrected the suspend idea in two places, and left one decision to settle
first: whether thin provisioning sits above the mirror on the CN or under it on the DNs.

## 1. What SPDK gives that the kernel pieces do not

- A thin lvol writes its allocation metadata before it submits the data write. That removes
  dm-thin's commit window, which is behind the lost fsync dnv records in 14 of 17 lab runs. A
  small window and some error paths remain. (`topics/02`, `topics/06`)
- The NVMe-oF target can remove a host and wait until its IO has drained, hide one namespace
  from one host with a drain, and refuse a second connection from a Host ID while the first
  still exists. These replace dnv's debugfs workaround and are usable as a fence on DNs. Each
  has conditions, and none cancels IO: with an IO stuck below, host removal ends in a timeout
  error after 15 s and namespace hiding waits without limit. (`topics/03`)
- A refused second connection is answered with Internal Device Error and no do-not-retry bit
  over NVMe/TCP, so a Linux host tries again after each reconnect delay (spot check S2; not
  run against a host). (`evidence/round4_closing_checks/`)
- A bdev module can answer a host with an NVMe status of its choice, so dnv can turn failures
  into path errors itself. This works only in the bdev that is the namespace, and a module
  cannot set the do-not-retry bit. (`topics/03`, `topics/04`)
- In-band authentication exists; TLS for TCP is experimental. (`topics/03`)

## 2. What stock SPDK lacks

- **raid1** acknowledges a write when one of three members took it and keeps running on one
  member. It records a failed member only after the acknowledgement. It has no bitmap, no
  resync after a crash and no scrub. It rebuilds a returning member in full, with progress in
  memory only. It has no supported way to start when a member its superblock expects is
  missing. Several of its error paths hang or follow an invalid pointer (read in code).
  dnv's md RAID1 already has the bitmap, the resync, the check and the forced start.
  (`topics/01`)
- **raid0** without a superblock is a pure mapping. But creating a stock raid reads block 0
  of every new member for a raid superblock, whatever the superblock option says, and there
  block 0 is tenant data. A valid superblock of another raid makes the create fail (read by
  two readers, spot check S1; the tenant case was not run). raid0 also turns every member
  error into a generic failure. When a member bdev disappears, its bdev is unregistered and
  does not come back by itself. (`topics/01`)
- **No flush** passes an lvol, and hosts are told there is no write cache. The author's
  decision that DN drives have no cache settles this. The stack needs two more things from
  the drives that "no cache" does not give: 4 KiB atomic writes and a native Write Zeroes
  command. (`topics/02`, `topics/08`)

## 3. The lvol store: facts that shape the design

- A new cluster is not zeroed. The rest of a partly written cluster shows whatever the device
  holds, unless free clusters were cleared before. dnv's promise that a volume never shows
  another pool's old bytes needs a patch that zeroes on allocation. (`topics/02`)
- After an unclean stop the load reads the metadata region one page per read, in series:
  at least 262,144 reads for 1 TiB at 4 MiB clusters and the default ratio. Every takeover
  of a dead primary is an unclean load, unless no metadata changed since the store was last
  loaded clean. All stores of a process load on the one app thread. The reads
  of different stores overlap, but the thread's work per page adds up over all stores.
  (`topics/02`)
- The time of an unclean load was never measured. Three assumptions are in the record: 0.2
  to 0.3 ms per read (round 1), 100 microseconds per read (round 3), and 2 to 5 microseconds
  of app-thread work per page, summed over all stores of the process (the round 3 attacks).
  No single time stands as a fact. (`topics/02`, `CORRECTIONS.md` B1 and D1)
- A store grows only into space reserved at creation. With defaults that is the rest of the
  last reserved bitmap page: a store of fewer than 32,728 clusters can grow to 32,728
  clusters, and a 1 TiB store can grow by 12.5 percent at 4 MiB clusters and by 3 percent at
  1 MiB clusters. It has one device and no separate metadata device. A full store fails
  writes at once with a generic error. (`topics/02`)
- The store has no owner record on disk. With auto-examine on, any SPDK process that sees its
  device loads it and writes to it. Auto-examine must be off on every node. (`topics/02`)
- Any error from the device below becomes a plain failure; a failed metadata write leaves the
  loaded store untrustworthy, and there is no fail-stop. So the layer under a store must
  either hold IO or, after its first error, fail every later IO for good. It must never
  return a passing error. (`topics/02`, `topics/08`)
- A snapshot taken under write load can race with an allocation in flight and overwrite the
  store's first metadata page (read in code by two readers; an upstream fix was open).
  (`topics/02`)

## 4. Target and initiator facts

- A plain bdev failure reaches a host as Internal Device Error, which Linux retries on the
  same path and then reports; it does not switch paths. (`topics/03`, `topics/05`)
- With bdev_nvme's defaults nothing in SPDK notices a silent target. The settings that
  detect one are process-wide and frozen once a controller is attached. (`topics/03`)
- With the defaults bdev_nvme tries to reconnect to a failed controller again and again,
  without back-off. The ops report's sentence that it does not reconnect by default is wrong.
  (`topics/03`, `CORRECTIONS.md` A17)
- The obvious way to bound a leg's IO, `timeout_us` with action reset, can stall an SPDK
  thread for up to 30 s against a target that answers nothing. Two other ways were named;
  neither was run. (`topics/03`)
- Abort cancels nothing on an lvol target. The only way to end a stuck leg IO is a reset of
  that controller, which fails the in-flight IO of every leg on that controller.
  (`topics/03`)
- bdev_nvme re-sends writes after a reconnect by default; with the retry count at 0 each IO
  goes on the wire at most once. (`topics/03`)
- The Host ID an SPDK initiator shows is random per process; it can be fixed only through the
  C API. (`topics/03`)
- The NVMe/TCP initiator has no interrupt mode, so a CN spins at least one core. (`topics/03`,
  `topics/04`)

## 5. Custom modules

- A bdev module with its own RPCs can live outside the SPDK tree and be linked into dnv's own
  application. Everything a mirror needs is public. dnv writes its own RPC decoders. SPDK
  promises no binary compatibility between releases, so the cost is a rebuild and a test run
  at each release, and now and then a source edit: three releases between v23.01 and v26.09
  changed something that touches the source of such a module, and one more change is
  announced for v27.01. Nobody built a module. (`topics/04`)
- `spdk_bdev_quiesce()` queues new IO and waits for IO in flight, but it has no timeout and no
  cancel; the IO it parks cannot be failed; a quiesced bdev cannot be deleted. (`topics/04`)
- A registered bdev may close its base and open another; SPDK's raid module does this already.
  (`topics/04`)

## 6. The Linux host

- The default multipath policy is `numa`, which on NVMe/TCP sends all IO down one path.
  (`topics/05`)
- On a path error without the do-not-retry bit, Linux resubmits at once, without limit and
  without waiting for the old path to go quiet. It may pick the same path again. A write can
  then land late, over newer data. A conference talk and the linux-nvme list call this a
  "ghost write". The NVMe standard has two remedies for it (in base specifications 2.1 and
  2.3). Linux had merged neither on 2026-12-04, and SPDK 26.09 has neither.
  (`topics/05`, `topics/06`)
- When every path is ANA inaccessible and the controllers are live, Linux 7.0 queues IO
  without limit. Linux 7.3 has the same rule (spot check S3). Mainline at 7.4-rc5, read on
  2026-12-04, fails the IO at once. Which release first carries the new rule is not known.
  A planned handover produces exactly this state. (`topics/05`,
  `evidence/round4_closing_checks/`)
- A host sends no Flush when the target reports no write cache. IO timeout 30 s, keep-alive
  5 s, reconnect delay 10 s. (`topics/05`)

## 7. Design conclusions for the chosen path

All in `topics/08`.

- **The mirror's rules.** Acknowledge only when every in-sync leg took the write; record a
  failed leg on the others before the acknowledgement; never run on one leg without a grant
  recorded in etcd; wait for every leg IO to end; mark a region dirty on every in-sync leg
  before the data; reuse a leg only after its old connection is gone; make label keys unique;
  after an unclean stop make a region equal on all legs before it is read; let the DN store
  the admitted term before it confirms a fence. The reviewer's first draft of these rules was
  broken by twelve schedules. They are reasoning about the draft's text; a small model
  reproduces four of them (1, 2, 3 and 6). With the corrections that model found no loss.
  It covers the label rules only and is not a proof.
- **Design sources.** The lockless bitmap of md raid1 (in Linux since 6.18, still marked
  experimental, four defects fixed after v7.0) for the region map; the device-mapper mirror
  target for the shape. Not md's assembly by superblock. The kernel code is GPL-2.0: learn
  from it, do not port it. (`topics/05`)
- **The suspend module.** Useful on top of each volume. Every hold needs a deadline and an
  action. Under an lvol store a hold can only wait, so there must be no hold RPC there: the
  mirror changes its members in one in-process step with rollback. Copying to a new leg
  stays online.
- **Clone.** A separate small module above the lvols, not a mode of the mirror. Leg migration
  is a mirror rebuild: copy first, switch after.
- **The SPDK branch.** With an lvol store on the mirror, five patches: zero on allocation; no
  acknowledgement before a new cluster's mapping is durable; a no-space status; a growth
  reserve; a close that tolerates a failing base. All are in the blobstore and lvol code.
  Three of them carry a condition (`topics/02`). With thin lvols on the DNs the readers name
  two patches, on the DN; that shape was examined less. Nothing is needed in bdev_nvme. Two
  patches elsewhere are conditional: the target accepting the ANA state "change", for hosts
  with the 7.4-rc5 rule if cutting the hosts is not wanted; and two small quiesce fixes in
  the bdev layer, if quiesce is used under live IO (`CORRECTIONS.md` D8).
- **The open decision.** Thin above the mirror keeps replication as plain blocks and gives
  snapshots three copies for free, at the price of the patches, an unclean load at each
  takeover from a dead primary, and a store that can only be held. Thin under the mirror
  loads nothing on the CN, confines a blobstore fault to one replica and fits the suspend
  idea, at the price of one snapshot per replica and space managed per disk. The reviewer
  leans to thin under the mirror unless snapshots with three copies are needed in the first
  release. The comparison is reasoning by one skeptic and the reviewer; nothing was run.

## 8. Operations

- One SPDK process per node holds every pool; its restart or crash stops all IO on that node.
  Today the kernel keeps serving while dnv's programs restart. (`topics/04`)
- 26.09 is not a long-term-support release. Two fence calls arrived in 26.05, so the last
  long-term-support release, 26.01, lacks them. The readers advise pinning 27.01 when it is
  out and re-checking the facts there. (`topics/04`)
- About 48,000 lines of dnv's agent code, their tests and most of the suites are tied to dm,
  md and nvmet. The author decided that none of it has to be kept. (`topics/06`)

## 9. Prior art

- Mayastor, Longhorn v2, the Ceph NVMe-oF gateway and simplyblock all serve a volume from one
  node at a time. Mayastor and the Ceph gateway let a new node serve only after the storage
  refuses the old writer: by NVMe reservations, or by a blocklist. No current open-source
  system on SPDK was found that serves one namespace from several nodes at once; one past
  version of the Ceph gateway allowed it. (`topics/06`)
- Mayastor wrote its own mirror; Longhorn uses SPDK raid1 only through a fork whose bitmap
  patches are not upstream. (`topics/06`)

## 10. Set aside: several active cntlrs and the ticket spec

All in `topics/07`.

- The layout does not configure in stock SPDK as the plan drew it.
- It does not add availability: every volume needs every slice's CN. It costs one more hop
  for two thirds of the IO.
- The ticket spec's argument holds in its own four-node model, but the spec does not fit the
  layout: it needs one ticket per slice-holding CN, an epoch per change of holder, admission
  below the stripe, and new plumbing through the bdev stack.
- A loop that rewrites one block would be refused once on every write (from the Linux tag
  allocator as read in source; not measured).
- Tickets do not cover the takeover: an old holder that is never cut off, stale reads, legs
  that differ after a crash. Those lessons apply to a single active cntlr too.

## 11. The largest risks on the chosen path

1. The mirror's protocol: every bug class found is an ordering mistake between labels, the
   region map, the copy and the writers. Model it before coding.
2. The blobstore as the single thin layer above the mirror, if that shape is chosen: its
   faults cost the volume on all legs, and it has no check or repair tool.
3. Takeover time with many lvol stores on one thread.
4. Holds with no deadline, and teardown that hangs until the process restarts.
5. Everything rests on code reading. `TO_MEASURE.md` lists the tests to run first.
