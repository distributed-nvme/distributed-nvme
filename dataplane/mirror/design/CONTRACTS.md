# What the parts around the mirror must provide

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
   writes until the store lets go of it.

What the mirror gives the store in return: a mirror its create made reads
zeros in its first 1 MiB (`DESIGN.md` 7.1 step 3), where the store's super
block and its first metadata pages go, whatever the legs held before. A
mirror that is started, or a leg that is added, replaced or re-added, keeps
what the mirror held. So the first load of a store on a new mirror finds no
store, and the store's own zeroing (item 2, and the zeros its create writes
over its metadata region) keeps the rest of the legs' old contents from
ever being read.

The fork in `blobstore/` provides all five (its change
table in [blobstore/README.md](../../blobstore/README.md)): the set of
clusters in use, through `bdev_lvol_get_lvstore_used_clusters` (fork
changes 35 and 36); zero-on-allocate, set with `bdev_lvol_set_options`
(fork changes 11 to 13); no write acknowledged before its mapping is on
disk, and metadata errors reported to every waiter (fork changes 4 and 7);
an unload that writes nothing (fork changes 19 to 21); and an unload call
that keeps the store, `bdev_lvol_unload_lvstore`, with `abandon` for the
unload that writes nothing (fork change 29).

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

How SPDK 26.09 meets them (the DN agent's fence follows this: decision row 149 of
[docs/DECISIONS.md](../../docs/DECISIONS.md)):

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
2. Each cntlr (each CN's primary for a pool) uses its own host NQN for a
   term, the same across reconnects: dnv gives each cntlr one host NQN per
   term. The Host ID is the CN process's own, shared by every cntlr of that
   process and the same across its reconnects.
3. A fence for term t and the new primary's host (decision row 149 of
   [docs/DECISIONS.md](../../docs/DECISIONS.md)): the DN agent first writes
   its record {t, host, unconfirmed} durably; then it takes every host off
   every leg subsystem of the pool on that DN with
   `nvmf_subsystem_remove_host`; it lists the controllers until no
   controller of another host remains, and none of the new host's own that
   was listed once the removals were done; it never confirms on a timeout.
   Only then does it admit the new host on those subsystems and write the
   record confirmed.
4. After a DN restart, only the host of the stored term is allowed.
5. Every leg namespace supports Write Zeroes natively. The mirror's create
   sends one to every leg, over the first 1 MiB of its data area
   (`DESIGN.md` 7.1 step 3), and the store's zero-on-allocate one per new
   cluster; a leg without Write Zeroes of its own gets real zeros written
   by SPDK's bdev layer instead (`DESIGN.md` 5.4), which works and costs
   the bandwidth of a write.

**Multipath legs during a migration** (out of scope: decision row 86). A leg
could be one bdev_nvme bdev with a path to the old DN and one to the new
DN. Then:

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
| `fabrics_connect_timeout_us` | the pool's leg deadline, per controller (`spdk-26.09/schema/schema.yaml:2070-2072`) | SPDK's default is no bound in a debug build and 500 ms in any other (`spdk-26.09/lib/nvme/nvme_internal.h:224-230`); the bound ends a Connect at an attach and at a reconnect (`spdk-26.09/lib/nvme/nvme_fabric.c:569-572`), which "Every reset must end" needs, and makes both builds wait alike. |
| `hostaddr` | the leg source address, per controller, when the agent has one of the leg's address family; else none | SPDK binds the socket to it before it connects (`spdk-26.09/lib/sock/sock.c:578`) and parses it in the destination's family (`spdk-26.09/lib/nvme/nvme_tcp.c:2543-2552`), so an address of the other family would fail the attach. It gives the connection its source address, chooses no interface, and nothing judges a leg by it. |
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
   so that nothing assembles itself, and examine nothing (`DESIGN.md` 2).
2. **Take the term and the legs from the request.** The control plane
   (the gateway and the worker) keeps the term and where every leg of every
   mirror is in etcd, and sends them in the primary's request; the agent
   has no etcd client. The membership itself (who is healthy) lives in the
   superblocks: the agent passes the request's term to the mirror and
   reports the mirror's membership from its status after every change.
3. **Pass only fenced legs**: the worker fences every leg of the pool at
   its DN (section 3) and relays each confirmation to the new primary,
   whose agent attaches and passes only the legs confirmed at its term
   ([docs/DECISIONS.md](../../docs/DECISIONS.md) row 149).
4. **Start before create, then start each mirror** (decision row 152). The
   agent never creates a mirror over something that may exist: it starts
   the mirror whenever the record or the agent's own made file says the
   group is created, or an attached leg carries a superblock of the group's
   array, read with `dnv_mirror_read_superblock` (a read that fails counts
   as carrying one); it creates the mirror, with `wipe`, only when neither
   holds and every leg is attached, so that `wipe`, which overwrites any
   superblock, reaches only superblocks of other arrays, and makes again,
   over its first-generation superblocks, a create that never
   completed (no leg's superblock of the array past generation 1 or marked
   stopped in order, and a member without one). Either create zeroes the
   start of the data area (`DESIGN.md` 7.1 step 3), which destroys nothing:
   the mirror registers its bdev only once generation 1 is on every leg, so
   a member without the array's superblock means no store was ever written
   above it. It writes the made file before it builds anything on the
   mirror. It starts each mirror with its fenced legs, the
   term and the group's array UUID (`uuid`, `DESIGN.md` 7.2 step 2), and an
   ordinary start also with the term of the group's last forced start that
   acted (`min_term`, the larger of the request's and the one its own made
   file records, `DESIGN.md` 7.2 step 3a). On a refused start that names a
   leg as unreadable, with an unread slot, removed from the array or of
   another array, it starts again without that leg, whatever the leg's role,
   and never drops a leg the mirror did not name; at most as many calls as
   legs. On a refusal for missing legs, or one below the floor, it waits for
   the legs. A forced start needs a person's confirmation; its fresh term,
   larger than every term on its legs, comes with the request that carries
   the forced-start mark (`DESIGN.md` 7.4). The agent passes `uuid` and no
   floor, leaves out a given leg only when the mirror refuses it as removed
   or of another array, and asks the mirror's dry run first when a person
   inspects the mark. It tries a forced start once per group and term, its
   attempt noted before the call, and keeps that attempt only when
   something may have been written: a refusal whose message begins with
   `nothing written: ` drops it, so the next converge at that term tries
   again.
5. **Build the stack**: start the mirrors, create the concat, and load the
   slice's store on it with `bdev_lvol_load_lvstore`
   ([blobstore/README.md](../../blobstore/README.md), fork change 28); create
   a store only when that load finds none and the record allows it
   (decision row 152). The agent may rest on a mirror its create made
   reading zeros where the store's super block goes (section 1): the first
   load of a slice never created answers "no valid store" (-EILSEQ),
   whatever the legs held before, and the store is created.
6. **Wait one lease** (plus a margin for clock rate and network delay) after
   its own receipt of the last fence confirmation, on its own clock, before
   it opens the gate (decision row 150). By then the old
   primary's lease has expired: its expiry is the send time of its newest
   successful leg IO plus the lease, and every fenced leg's last success was
   sent before its confirmation (`DESIGN.md` 11.2). The wait is
   skipped only on this evidence (decision row 139): every leg of the pool
   is confirmed at the term in the request the agent converges, and every
   mirror of the pool runs under the new term, reports `clean_start` true
   (`DESIGN.md` 13; the start decided clean, 7.2 step 5) and was not
   forced. The instances that last ran those mirrors then stopped them
   in order, and with no mirror of the pool running on their node, that
   node's lease flag reads 2 and its gates fail every IO bound for the
   store (`DESIGN.md` 11.2). A planned handover gives that evidence; a
   pool's first bring-up (its mirrors are created), a takeover (its starts
   are unclean) and a forced start keep the wait. A clean start does not
   say which node or term last ran the mirror; it is evidence because no
   agent stops a mirror in order under a term it has not served, so an
   instance that stopped in order had served, and the primaries before it
   had stopped (decision row 151).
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
   adds it again as a new one, with `wipe` (`DESIGN.md` 9.3). Before that
   it reads the leg's superblock with `dnv_mirror_read_superblock`
   (`DESIGN.md` 13): a forced-start record there holds the leg until a
   person confirms the wipe, and so does a superblock the call cannot give
   ([docs/DECISIONS.md](../../docs/DECISIONS.md) row 90).
9. **Stop in order** for a planned handover, and only under a term it has
   served: hold the gates (a suspend that queues the hosts' IO), unload the
   store cleanly, remove the stripes and the concat, stop each mirror;
   under a term not served it deletes the mirrors instead (decision rows
   151 and 153).
10. **Demote** a deposed primary: freeze its lease group, unload the store
    with the unload that writes nothing (section 1), delete the mirrors.

## 6. The gate

1. Read the lease flag (`DESIGN.md` 11.2) on every host IO; only 0 (held
   and serving) lets host IO through. Once it is 1 (lost), fail host IO
   with the ANA Inaccessible path status
   (`spdk-26.09/include/spdk/nvme_spec.h:1747-1750`). While it is 2 (held,
   but no mirror of the group and term runs on the node), fail with that
   status every host IO bound for the base, and check an IO that waits in
   the gate (a suspend, a hold) again before it goes to the base: with 2,
   no new host IO reaches the store. With 0, compare the clock with the
   lease's expiry (`dnv_mirror_lease_valid_until`, `DESIGN.md` 11.2) when
   an IO goes to the base, and fail it with that status once the expiry
   has come. Check again when an IO comes back from the base: complete a
   success with success only while the flag reads 0 and the expiry is
   ahead, so that nothing below the gate completes with success once the
   lease ended or the flag left 0.
2. Report no write cache. The NVMe-oF target sets the Volatile Write Cache
   bit per subsystem: on if any namespace bdev reports a write cache
   (`spdk-26.09/lib/nvmf/subsystem.c:2228-2229`), and also on for a
   subsystem with no namespaces
   (`spdk-26.09/lib/nvmf/subsystem.c:2234-2236`), and it is recomputed only
   while no controller is connected
   (`spdk-26.09/lib/nvmf/subsystem.c:2769-2770`). So every namespace in a
   volume's subsystem must report no write cache, and namespaces must be
   added before hosts connect.
3. Hold and fail host IO: suspend, hold on error and fail with a path
   status (`gate/design/DESIGN.md`).
