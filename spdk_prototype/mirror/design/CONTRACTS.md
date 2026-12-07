# What the parts around the mirror must provide

> Carried 2026-12-06 with `mirror/design/` (see the note atop [README.md](README.md)); only
> references that left that folder were rewritten (mechanically), nothing else changed.

The mirror is designed in full in `DESIGN.md`. The parts around it are
specified here only by what they must provide and in which order, not by
how they are built. Each section says why the mirror needs it, and where
stock SPDK 26.09 falls short.

## 1. The lvol store and blobstore (dnv's SPDK branch)

The mirror sits under the concat, which sits under one lvol store per
slice. The store must provide:

1. **The set of clusters in use**, store-wide: every cluster any blob owns
   (lvols, snapshots, clones) plus the store's own metadata clusters,
   including clusters claimed in memory whose metadata is not yet on disk,
   together with the cluster size. The agent turns it into each mirror's
   data bitmap (section 5). Stock SPDK has no such call: its public header
   offers store-wide counts (`spdk-26.09/include/spdk/blob.h:481`) and
   per-blob calls in blob offsets
   (`spdk-26.09/include/spdk/blob.h:545`). The metadata clusters are part
   of the in-memory used set already
   (`spdk-26.09/lib/blob/blobstore.c:4834`).
2. **Zero-on-allocate**: a cluster is zeroed (one Write Zeroes) before its
   mapping exists, so the store never reads a block it has not written.
   This is what lets the mirror skip regions without data and lets legs
   differ there. Stock SPDK does not zero: a thin blob with no parent data
   goes straight from claiming a cluster to inserting its mapping
   (`spdk-26.09/lib/blob/blobstore.c:2977`,
   `spdk-26.09/lib/blob/blobstore.c:2988-2990`), and unallocated reads are
   answered with zeros from memory
   (`spdk-26.09/lib/blob/zeroes.c:85-89`). Thick lvols are not covered by
   zero-on-allocate; they must be zeroed at creation, or created only on a
   new mirror whose store zeroes them.
3. **No acknowledged write without its mapping.** A second write into a
   cluster whose allocation is still being saved must not be acknowledged
   before the mapping is on disk, and a failure to save metadata must be
   reported to every write that depends on it, never turned into success.
4. **An unload that writes nothing** ("abandon"), for a deposed primary. A
   stock unload writes the used-cluster mask
   (`spdk-26.09/lib/blob/blobstore.c:4133-4140`) and then sets clean = 1
   (`spdk-26.09/lib/blob/blobstore.c:5937`).
5. **A clean unload at an orderly stop**, as stock does, so that the next
   load reads the masks instead of scanning; an unclean load replays the
   metadata pages (`spdk-26.09/lib/blob/blobstore.c:5074`,
   `spdk-26.09/lib/blob/blobstore.c:5011-5012`). Stock SPDK has no call
   that unloads a store and keeps it: its lvol calls create, rename, grow
   and delete a store (`spdk-26.09/module/bdev/lvol/vbdev_lvol_rpc.c:209`
   registers the delete), and a store is unloaded when its base bdev is
   removed (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:152`) or at shutdown.
   So either dnv's branch adds an unload call, or the agent unloads the
   store by removing the concat, which must then keep serving the unload's
   writes until the store lets go of it. The first implementation's tests,
   with a store directly on a mirror, had neither, and did not test an
   orderly handover with a store.

Other facts the design relies on: the lvol bdev turns every error into a
failure (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:871-872`), fails a reset
instead of passing it on (`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:958-961`),
and ignores a resize of its base
(`spdk-26.09/module/bdev/lvol/vbdev_lvol.c:164-165`), so the store grows
only when the agent asks.

## 2. The concat (dnv's own module)

One concat per slice joins the slice's mirrors end to end, and the store
sits on it. It must provide:

1. Members in the order the agent gives, with no superblock of its own and
   no assembly at examine.
2. Appending a member while open, with the concat's size growing; the agent
   then grows the store.
3. A member's IO error passed up unchanged (SPDK has
   `spdk_bdev_io_complete_base_io_status` for that,
   `spdk-26.09/include/spdk/bdev_module.h:1468`), never taking the concat
   offline or unregistering it.
4. Unmap and Write Zeroes passed to the members as commands, cut at member
   ends.
5. Every member's size a whole number of the store's clusters, so no cluster
   straddles two mirrors (the agent chooses the sizes).

Why not SPDK's raid at level concat:

- No growth while open: the member count is fixed at create
  (`spdk-26.09/module/bdev/raid/bdev_raid.h:179`), a member can only fill an
  empty slot (`spdk-26.09/module/bdev/raid/bdev_raid.c:3656`), and concat has
  no resize (`spdk-26.09/module/bdev/raid/concat.c:319-326`,
  `spdk-26.09/module/bdev/raid/bdev_raid.c:2465`).
- Losing one member takes it offline and unregisters it
  (`spdk-26.09/module/bdev/raid/bdev_raid.c:2334-2337`,
  `spdk-26.09/module/bdev/raid/bdev_raid.c:2028-2031`), so the store closes
  and every lvol goes away.
- Every member error becomes a plain failure
  (`spdk-26.09/module/bdev/raid/concat.c:42`).
- It has no Write Zeroes, so the bdev layer would write real zeros instead
  (`spdk-26.09/lib/bdev/bdev.c:4137-4139`), and every zero-on-allocate would
  become a full data write.

Also: mirror 0's first block holds the store's super block. With
auto-examine on, the lvol module could load the store from mirror 0 alone
whenever the store still fits on it (a store refuses only a device smaller
than itself, `spdk-26.09/lib/blob/blobstore.c:1871`). Auto-examine is off
(section 5).

## 3. The DN target and the DN agent

The mirror's safety at a takeover rests on two guarantees it cannot enforce
itself:

- **G1. Fence.** Once the new primary's agent has a fence confirmation for
  a leg, no IO of the old primary can still land on that leg. Otherwise the
  old primary's late writes would land after the new primary's compare, and
  the legs would differ with nothing marking it.
- **G2. Re-admission.** After the mirror resets a leg's controller, a
  reconnect to that leg is admitted only once every IO of the old
  connection has ended. Otherwise a write stuck in the DN could land over a
  newer one after the catch-up, and a leg marked healthy would hold old
  data (F4).

How SPDK 26.09 can meet them (one way; the DN side is not designed here):

- **Removing a host waits for its IO.** `nvmf_subsystem_remove_host` takes
  the host off the allowed list and disconnects its controllers
  (`spdk-26.09/lib/nvmf/nvmf_rpc.c:1695`,
  `spdk-26.09/lib/nvmf/nvmf_rpc.c:1703-1705`). The disconnect itself does
  not wait (`spdk-26.09/lib/nvmf/subsystem.c:1499`), but the call answers
  success only when no controller of that host is listed, and times out
  otherwise (`spdk-26.09/lib/nvmf/subsystem.c:1442`,
  `spdk-26.09/lib/nvmf/subsystem.c:1447`), after 15 s by default
  (`spdk-26.09/lib/nvmf/subsystem.c:1546`,
  `spdk-26.09/lib/nvmf/nvmf_internal.h:54-55`). A queue pair with requests
  outstanding is destroyed only after they finish
  (`spdk-26.09/lib/nvmf/nvmf.c:1733-1735`), and a controller leaves the
  list only after that (`spdk-26.09/lib/nvmf/subsystem.c:3049`). So a
  successful removal means no IO of that host can still land: G1. After a
  timeout, the DN agent keeps polling the controller list until the host is
  gone, and only then confirms.
- **One controller per host per listener.** With the duplicate-host policy
  `restrict_per_listener` (`spdk-26.09/include/spdk/nvmf.h:66`,
  `spdk-26.09/include/spdk/nvmf.h:78`), the target refuses a new controller
  whose Host ID matches an existing controller's on the same listener
  (`spdk-26.09/lib/nvmf/subsystem.c:3012-3016`). A controller that is still
  draining is still listed, so the reconnect after a reset is refused until
  the old connection's IO has ended: G2, enforced by the DN. The refused
  Connect gets Internal Device Error (`spdk-26.09/lib/nvmf/ctrlr.c:464`),
  and bdev_nvme tries again. For the default target the policy is set only
  at startup (`spdk-26.09/module/event/subsystems/nvmf/nvmf_rpc.c:155`,
  `spdk-26.09/module/event/subsystems/nvmf/nvmf_rpc.c:180`).
- **Only allowed hosts connect.** With `allow_any_host` off, a host must be
  on the subsystem's list (`spdk-26.09/lib/nvmf/subsystem.c:1600`,
  `spdk-26.09/lib/nvmf/subsystem.c:1605`).
- **Namespace masking is not a good fence.** It needs namespaces created
  with `no_auto_visible` (`spdk-26.09/lib/nvmf/subsystem.c:2571`), and a
  change pauses all IO to the namespace until it drains, with no time limit
  (`spdk-26.09/lib/nvmf/nvmf.c:2095-2098`).
- **A silent host is dropped by keep-alive** after its keep-alive time
  (`spdk-26.09/lib/nvmf/ctrlr.c:171-172`); its IO in flight is still let
  finish.

So the DN side must provide:

1. Its target starts with `dup_host_policy=restrict_per_listener` and every
   subsystem with `allow_any_host` off.
2. Each cntlr (each CN's primary for a pool) uses its own host NQN and Host
   ID, the same across reconnects.
3. A fence for term t: the DN agent stores t durably, adds the new
   primary's host NQN, removes the old one with `nvmf_subsystem_remove_host`,
   and confirms only when the old host has no controller left.
4. After a DN restart, only the host of the stored term is allowed.
5. Every leg namespace supports Write Zeroes natively.

**Multipath legs during a migration.** A leg may be one bdev_nvme bdev with
a path to the old DN and one to the new DN. Then:

- the fence covers both DNs;
- with `bdev_retry_count=0` (section 4), bdev_nvme does not move a failed IO
  to the other path; the error goes up and the mirror fails the leg. Turning
  retries on would hide a write that failed on the old side but may still
  land there after its retry landed on the new side;
- the mirror's reset of that leg resets every path's controller
  (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:3100-3116`), so it can fail legs
  on both DNs;
- the migration must keep every acknowledged write across the switch: one
  side takes IO at a time, the switch waits until the old side's IO in
  flight has ended, and the new side holds every block the old side
  acknowledged. The mirror cannot see or check this.

A replace (`DESIGN.md` 9.6) moves a leg without any of these conditions.

## 4. bdev_nvme on the primary (set by the agent)

| Setting | Value | Why |
|---|---|---|
| `timeout_us` | 0 (the default, `spdk-26.09/module/bdev/nvme/bdev_nvme.c:274`) | With it on, the timeout callback reads the controller status synchronously over the fabric before it acts (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:4985`, `spdk-26.09/lib/nvme/nvme_fabric.c:146`). The mirror's own deadline replaces it. |
| `action_on_timeout` | none | Abort is never used: an SPDK DN without abort support in its namespace answers "not aborted" (`spdk-26.09/lib/nvmf/ctrlr.c:4169`), so it would only be a late reset. |
| `bdev_retry_count` | 0 (default 3, `spdk-26.09/module/bdev/nvme/bdev_nvme.c:285`) | bdev_nvme must not resend a failed IO behind the mirror's back. |
| `ctrlr_loss_timeout_sec` | 30, per controller (`spdk-26.09/schema/schema.yaml:2080-2082`) | A reconnect that hangs then ends, and the leg bdev is removed. |
| `reconnect_delay_sec` | 1, per controller (`spdk-26.09/schema/schema.yaml:2083-2085`) | Must be above 0 when the loss timeout is (`spdk-26.09/module/bdev/nvme/bdev_nvme.c:6829`). |
| `fast_io_fail_timeout_sec` | 0 | With retries off it changes nothing. |
| Addresses | IP addresses | SPDK's socket layer resolves addresses as numeric only (`spdk-26.09/lib/sock/sock.c:408`). |

One controller may carry every leg of a pool on one DN; the mirror copes
either way (`DESIGN.md` 5.7).

**Every reset must end.** The mirror ends a stuck leg IO with a reset
(`DESIGN.md` 5.7) and waits for that reset in a probe (and so in a create,
a start or a re-add), in a removed leg's own copy (`DESIGN.md` 9.5), at
teardown and at application shutdown. The lease covers held host writes
(`DESIGN.md` 11.1), but not those waits. bdev_nvme must therefore end every
reset, at the latest when `ctrlr_loss_timeout_sec` gives up on the
controller and the leg bdev is removed.

## 5. The CN agent, with etcd

On the primary's CN the agent must:

1. **Run dnv's SPDK application with auto-examine off**, set at startup,
   and examine only each slice's concat (`DESIGN.md` 2).
2. **Keep in etcd** the term (from the election) and where every leg of
   every mirror is. The membership itself (who is healthy) lives in the
   superblocks; the agent corrects its own leg list from the mirror's
   status after every change.
3. **Fence before starting**: fence every leg it will pass, at its DN
   (section 3), and wait for every confirmation.
4. **Start each mirror** with its fenced legs and the term. On a refused
   start, wait for the missing legs, or try again without a leg the mirror
   refused. A forced start needs a person's confirmation and a fresh term
   from etcd, larger than every term on its legs (`DESIGN.md` 7.4).
5. **Build the stack**: start the mirrors, create the concat, examine it so
   the lvol module loads the store.
6. **Wait one lease** (plus a margin for clock rate and network delay) after
   its last fence confirmation before it opens the gate.
7. **Give the data bitmaps**: ask the store for its used clusters and, for
   each mirror, mark the regions that overlap a used cluster in that
   mirror's part of the concat. Pass it after each start (to narrow the
   resync), and whenever a mirror asks for one (`DESIGN.md` 9.2). For a
   copy or compare, the agent must take the cluster set only after the
   mirror has asked, never before, and answer with the token it asked
   with; an answer with an old token is refused, and the agent asks the
   store again. A bitmap too large for one request goes in pieces
   (`DESIGN.md` 13).
8. **Drive membership**: poll the status, test failed legs, re-add them,
   replace and remove legs, set the rate caps. A re-add is refused for a
   leg that another lineage has written; the agent removes that leg and
   adds it again as a new one, with `wipe` (`DESIGN.md` 9.3).
9. **Stop in order** for a planned handover: drain the gate, unload the
   store cleanly, remove the concat, stop each mirror.
10. **Demote** a deposed primary: freeze its lease group, unload the store
    with the unload that writes nothing (section 1), delete the mirrors.

## 6. The gate

1. Read the lease flag (`DESIGN.md` 11.2) on every host IO and, once it is
   lost, fail host IO with the ANA Inaccessible path status
   (`spdk-26.09/include/spdk/nvme_spec.h:1747-1750`).
2. Report no write cache. The NVMe-oF target sets the Volatile Write Cache
   bit per subsystem: on if any namespace bdev reports a write cache
   (`spdk-26.09/lib/nvmf/subsystem.c:2228-2229`), and also on for a
   subsystem with no namespaces
   (`spdk-26.09/lib/nvmf/subsystem.c:2234-2236`), and it is recomputed only
   while no controller is connected
   (`spdk-26.09/lib/nvmf/subsystem.c:2769-2770`). So every namespace in a
   volume's subsystem must report no write cache, and namespaces must be
   added before hosts connect.
3. Hold and fail host IO as dnv's suspend module does today.
