# architecture.md — dnv design

This document owns the design of dnv as a whole: the system overview, the
object model, the data-plane stacks, naming, the etcd data model,
allocation, common validation, the `service Gateway` API contract, the
agent contract both roles share, the worker contract, the procedures that
span components, the recorded design decisions and the known limits. It
leans on the component documents for how each component carries its part
out — `gateway.md` for the gateway, `dnv-worker.md` for the workers with
`model` and `etcdutil`, `dnagent.md` and `cnagent.md` for the agent and
its two roles, `dataplane.md` for the contract between the agents and
`dnv_tgt`, `cdc.md` for discovery and `dnvctl.md` for the CLI —, on
`log.md`, `grpc.md` and `osclient.md` for logging, the interceptors and OS
access, on `layout.md` and `dependencies.md` for packages and modules, on
`pb/schema.proto` for every message, and on `glossary.md` for the
vocabulary.

## System overview

dnv is a distributed block-storage system. It aggregates the raw disks of
many **disk nodes (DN)** into **storage pools (SP)**, runs the volume logic
(thin provisioning, striping, redundancy, snapshots, cloning, live
migration) on **controller nodes (CN)**, and exports virtual volumes to
**hosts** over **NVMe-oF** with native NVMe multipath and ANA. The data
plane of every DN and CN machine is an SPDK process, `dnv_tgt`, one per
machine and role, which the node's agents drive over its JSON-RPC socket
(`dataplane.md` DP1). The control plane keeps all desired state in
**etcd**; stateless control-plane processes (gateway, workers, cdc) and
per-node agents converge the data plane to that desired state. See fig.
`070Cluster`.

dnv can be the data plane of a multi-tenant block storage system, for
example behind Kubernetes or OpenStack Cinder. It knows no tenants and
authenticates no user: the layer above authenticates its users and decides
which storage pools, subsystems and hosts serve each of them. What dnv
promises that layer, and what can break the promise, a caller's steps, an
operator's steps and a known defect of a disk node's store among them,
are `scope.md`'s: the data of one storage pool is never readable from
another storage pool, unless that layer exports it there itself, for
example with a transfer (Transfers). The extents a pool frees can go to the
sides of any other pool with the bytes they hold, and the slice stores keep
those bytes from every host ([D15]): a host reads a pool only through its
volumes, a volume is a thin lvol that reads a cluster it has not allocated
as zeros, the controller node's zero-on-allocate zeroes each new cluster
whole before a host can read any of it, and a slice store's create zeroes
its own metadata region. The promise is about what a host can read, not
about the network or the nodes: the fabric under dnv and the root user of
every node are trusted (Known limits).

```mermaid
flowchart LR
    H["Hosts …"]
    subgraph dp["Data plane"]
        subgraph CNs["Controller Nodes"]
            CN0["CN"]
            CN1["CN …"]
        end
        subgraph DNs["Disk Nodes"]
            DN0["DN"]
            DN1["DN …"]
        end
    end
    subgraph cp["Control plane"]
        CPS0["CP server 0<br/>dnv-gateway / dnv-worker / dnv-cdc"]
        CPS1["CP server 1 …"]
        ETCD[("etcd")]
        CPS0 <--> ETCD
        CPS1 <--> ETCD
    end
    H -->|"nvme-of"| CNs
    CNs -->|"nvme-of"| DNs
    CPS0 -->|"agent gRPC"| CNs
    CPS0 -->|"agent gRPC"| DNs
    CPS1 -->|"agent gRPC"| CNs
    CPS1 -->|"agent gRPC"| DNs
```

*Fig. `070Cluster` — physical view: hosts, data plane, control plane.*

Process and RPC view:

```
Hosts  ──nvme-of──▶  Controller Nodes (cntlrs)  ──nvme-of──▶  Disk Nodes (sides)
                     dnv-agent cn ─▶ dnv_tgt                  dnv-agent dn ─▶ dnv_tgt
                          ▲            ▲                            ▲
                          └── SyncupCn/SyncupCntlr        SyncupDn/SyncupSide
                              + CheckCn/CheckCntlr        + CheckDn/CheckSide
                                   │                                │
              dnv-gateway ──▶ etcd ◀── dnv-worker (roles dn,cn,sp) ─┘
                                   ▲
                              dnv-cdc (discovery)
```

The processes all bind flags, a config file and environment variables
through viper (Components: invocation reference), `dnv_tgt` aside:

* `dnv-gateway` serves the `Gateway` gRPC service to users and CLIs. It
  reads and writes etcd, and calls agents only for `GetDnSize` and
  `GetCnSize`, the `Get*Info` behind its `Inspect*` RPCs, behind the
  `force` false proof of `DeleteDiskNode` and `DeleteControllerNode` that
  the node is clean (Disk nodes, Controller nodes), behind the `force`
  false check of `DeleteClone` that the clone is detached from its source
  (Clones), behind `GetThinDeviceBitmap`'s check that the volume's
  namespaces are parked, `GetThinDeviceBm` for that read (Bitmap reads),
  `GetCntlrInfo` and `InspectGrp` behind `InspectGroup` and behind
  `ForceStartGroup`'s loss guard, `GetCntlrInfo` of the pool's primary
  behind `FinishRepair`'s proof that the replace is whole and
  `ConfirmLegWipe`'s proof that the leg is held (Repairs), behind
  `GetMigration`'s fill, `FinishMigration`'s proof that the running mirror
  holds the copy and the forced `CancelMigration`'s read that it does not
  run (Migrations), behind `InspectStoragePool`'s space
  (Storage pools) and, of each pool's primary and of each enabled standby
  with no health epoch, behind `GetClusterStatus` (Clusters), and
  `GetCnStore` behind `CheckControllerNodeRestore`, the restore check
  (Controller nodes). The worker never calls `Get*Info`: it
  watches through `Check*` (Check streams, dn / cn roles). `gateway.md`
  owns it.
* `dnv-worker` is one binary with the roles `dn`, `cn` and `sp`, any subset
  per instance. It watches the revision keys in etcd, shards the work by
  shard code, drives agents through the unary `SyncupDn`, `SyncupSide`,
  `SyncupCn`, `SyncupCntlr` and `PushCloneBitmap` (Bitmap push protocol),
  and watches them through the `CheckDn`, `CheckSide`, `CheckCn` and
  `CheckCntlr` streams (Check streams). It also performs health checking
  and the automatic reactions — primary election and the fence round,
  planned handovers, replacements, auto-grow, leg repair and the scrub
  schedule (Automatic reactions). `dnv-worker.md` owns it.
* `dnv-agent dn` and `dnv-agent cn` run on every DN and CN and serve
  `DiskNodeAgent` and `ControllerNodeAgent`. A dn agent serves one disk, so
  a DN machine runs one per disk; a CN machine runs one cn agent. The agent
  drives the objects of its node in its role's `dnv_tgt` — on a DN the disk,
  the DN's lvol store, its sides and their exports, on a CN the stacks of
  its cntlrs — and touches only the objects whose names attribute them to
  it (`dataplane.md` DP3, DP22). It persists the last accepted request per
  object, a pool's fence on a DN, a cntlr's term and what it made for a
  pool on a CN, and every received clone bitmap chunk, as protobuf files in
  its local store (Common agent rules, Bitmap push protocol, Agent
  local-store paths). `dnagent.md` and `cnagent.md` own it.
* `dnv_tgt` is the SPDK program of a node's data plane: SPDK's NVMe-oF
  target and bdev layer with a fork of its lvol stack and dnv's five bdev
  modules — the mirror, the concat, the stripe, the gate and the blk4k
  adapter — started by its unit with its role's start-up config. A DN
  machine runs one DN-role `dnv_tgt` for all its disks and a CN machine one
  CN-role `dnv_tgt`. A restart of the process takes the node's whole data
  plane down: the pools whose primary it served fail over, or the legs it
  served leave their mirrors until the primaries add them again
  (`dataplane.md` DP4). `dataplane/` owns the program, and `dataplane.md`
  the contract between it and the agents.
* `dnv-cdc` is the NVMe-oF Central Discovery Controller: it watches the
  `cdc` keys and serves discovery and AENs to hosts (dnv-cdc). `cdc.md`
  owns it.
* `dnvctl` is the CLI over the `Gateway` service, owned by `dnvctl.md`.

## Terminology and object model

Every numeric id is a uint64, rendered with `IdKeyFmt` in keys and object
names unless stated otherwise. The shard code is a uint32, a key field of
`DnRev`, `CnRev`, `SpRev` and `CdcEntry`, rendered with `ShardCodeFmt`
(Key grammar, Key table). Every size is in bytes. Every block the data
plane exposes, to a host or between nodes, is `BlockSize` bytes.

* **cluster** — The namespace for everything else. Identified by
  `cluster_name`; `cluster_id` is the fnv64a hash of `cluster_name` followed
  by `creation_epoch` (cluster_id derivation), where `creation_epoch` is
  stamped once at `CreateCluster`. Deleting and recreating a cluster under
  the same name therefore yields a **different** `cluster_id`. One etcd
  installation can host many clusters.
* **DN, disk node** — One disk (`--disk`) of a machine, served by the
  machine's DN-role `dnv_tgt`: a file or a block device the process reads
  through Linux's asynchronous IO, or an NVMe drive the process drives
  itself, in user space. A machine carries as many DNs as it gives disks,
  one dn agent each, and every DN of a machine shares that machine's one
  process (`dataplane.md` DP1, DP3). The dn agent keeps one lvol store on
  the disk, the **DN store**, whose cluster is the cluster's extent and
  whose own metadata lies in the disk's first extent; the DN's capacity is
  handed out as **extents** of the store (Disk node, Size → extents).
* **CN, controller node** — A machine running the volume logic in its
  CN-role `dnv_tgt`. It contributes no persistent storage and keeps no data
  of its own: what a primary's stack writes, the mirrors' superblocks and
  the slice stores, lies on the legs, and the next primary finds it there.
  It has a capacity budget in extents. Every cntlr of a pool, a standby as
  much as the primary, charges its CN the pool's whole group size, so the
  CNs' budgets divided by a pool's cntlr count bound the group space a
  cluster can hold, whatever its disks hold; a CN whose agent states no
  budget gets the largest, `MaxCnCap` (Size → extents), and the capacity
  read names the budget when it is the limit a cluster reaches first
  (Clusters, GetClusterCapacity).
* **extent** — The allocation unit for both DN space and CN budget, of
  `ClusterConf.dn_bin_conf.extent_size` bytes (default `DefaultDnExtSize`),
  a power of two between `MinDnExtSize` and `MaxDnExtSize` (Common
  validation). It is the cluster of every DN store, so one extent is one
  cluster of a side's lvol. Counts are always rounded **down**.
* **SP, storage pool** — The unit of volume service. It owns cntlrs, slices,
  thin devices, subsystems, clones, transfers, migrations and repairs, and
  is identified by `sp_name` (user visible) and `sp_id` (internal, used in
  object names and keys; reverse lookup through `sp_id_to_name`). Its
  `bdev_conf` — the stores' cluster size and metadata ratio, the mirrors'
  leg count and region size, the stripe unit, the timers of its lease and
  the cap of its mirrors' fill — is fixed at its creation (Storage pools).
* **cntlr** — One SP instance on one CN. Exactly one cntlr of an SP is
  **primary**: it builds the full stack, serves IO and holds the pool's
  term. The others are **standby**: they keep the host-facing subsystems,
  each namespace on a gate with no base, behind a listener that is ANA
  inaccessible, and connect no leg until a failover makes one of them the
  primary. `cntlr_cnt` runs from `MinCntlrCntPerSp` to `MaxCntlrCntPerSp`,
  default `DefaultCntlrCntPerSp`. Figs `020ControllerNode`,
  `030PrimaryCntlr` and `050StandbyCntlr` (Controller node, common; Primary
  cntlr; Standby cntlr).
* **slice** — A vertical shard of an SP: one lvol store on the primary, the
  **slice store**, over a concat of the slice's groups' mirrors. A volume
  has one thin lvol in each slice store, and over more than one slice a
  stripe across them. `slice_cnt` runs from one to `MaxSliceCntPerSp`,
  default `DefaultSliceCntPerSp`, and is fixed at SP creation. Fig.
  `040Slice` (Primary cntlr).
* **group** — A unit of pool space on DNs, made of legs: one mirror over
  its legs on the primary, of one to `MaxLegCntPerGrp` legs, as the pool's
  `RedundMirror.leg_cnt` gives every group of it; one leg is no
  redundancy. A slice's groups feed its store: each slice has exactly one
  **metadata group**, member 0 of the slice's concat, which holds the
  store's metadata region, and at least one **data group**, the members
  that follow; `GrowSlice` and auto-grow append data groups, up to the
  pool's `max_data_groups`. Every leg of a group holds the mirror's
  superblock area ahead of the group's data, and the data size,
  `Group.data_size`, the same on every leg, is what the group gives the
  concat (Group on-leg layout).
* **leg** — One copy of a group, listed in the group's `leg_list`, backed
  by exactly one **side**. A repair's or a migration's new leg lives in its
  record, outside `leg_list`, until the finish puts it in the place of the
  leg it replaces (Repairs, Migrations).
* **side** — The DN-resident part of a leg, charged to its DN in extents: a
  thick lvol of `ext_cnt` extents in the DN store, exported to the cntlrs
  in one subsystem per leg at the DN's listener address, which admits only
  the host its pool's fence names. Fig. `000DiskNode` (Disk node). The sp
  worker sets `Side.provisioned` once the DN reports the lvol ready, and
  only a provisioned side is exported (Side provisioning protocol).
* **thin device (td)** — A user volume: one thin lvol in each slice's
  store, and over more than one slice a stripe across them on the primary.
  A snapshot is a thin device with `origin_td_id` set: in each slice a
  hidden read-only snapshot of the origin's lvol and a thin clone of it,
  taken in every slice under one suspend of the origin's gates, so that
  the slices hold one instant. `created` marks a td whose lvol the primary
  has reported in every slice (sp role), and nothing clears it: only a
  created td can be snapshotted, a snapshot's namespace is attached only
  once the snapshot is created, an origin cannot be deleted while a
  snapshot of it is uncreated, and a created td whose lvol a slice store
  does not list is lost, never made again (Thin devices).
* **subsystem (ss), namespace (ns)** — The host-facing NVMe-oF objects. A
  namespace binds an `ns_idx` (NSID) of a subsystem to a thin device,
  through a gate of its own on each cntlr. Fig. `060VirtualVolume` (Host
  view).
* **clone** — A pull-copy of an external NVMe-oF namespace into a thin
  device of the pool that is empty and never written ([D3]), on the
  primary cntlr: in each slice the thin device's lvol reads the source as
  its parent and serves at once, while the primary copies every cluster
  the source holds data in, as the pushed has-data bitmap names them, and
  then detaches the parent. The sp worker latches the clone once the
  primary reports it detached (Clones).
* **transfer (xfer)** — The source-side counterpart of a clone: it exports
  a local volume read-only, through a gate of its own in a dedicated
  subsystem on every cntlr of the pool, so that another SP, possibly of
  another cluster, can clone from it (Transfers). Clone plus transfer is
  the cross-SP live migration of a volume (Transfer + clone = cross-SP live
  migration).
* **migration (migr)** — The move of one leg of a group to another DN: a
  new leg on the destination DN, which the primary's mirror takes in the
  old leg's place by its replace, the copy running through the primary.
  Its state, written by the sp worker from the primary's reports, moves
  from COPYING to WHOLE once the new leg is a healthy member and the old
  leg has left the mirror, after which `FinishMigration` puts the new leg
  in the old leg's place and frees the old side, or to ABORTED once a
  cancel has taken the new leg out, after which the record and the new
  side go (Migrations, Migration).
* **repair** — The replacement of one leg of a slice's group, its **bad
  leg**, by a **new leg** that the primary's mirror takes in the bad leg's
  place by the same replace: a `Repair` record of its own, named by
  `rep_name`, that carries the new leg, a full `Leg` with its side, until
  `FinishRepair` puts the new leg in the bad leg's place and frees the bad
  leg's side. The bad leg stays in the group's `leg_list` until then. A
  group has at most one repair, which its `rep_name` names, and a repair
  has one bad leg and one new leg. Its stage, `rep_stage`, moves from
  CREATED to STARTED once the new leg holds a slot of the group's mirror,
  and to ABORTED once an abort has taken the new leg out (Repair). It
  records its group's slice by `slice_id`, which stays true for its life
  because a group never moves to another slice. A repair whose `rep_name`
  starts with the reserved prefix is the sp worker's repair; any other is
  an operator's repair (Common validation, Repairs).
* **forced start** — An operator's start of a group's mirror from legs they
  name, for a mirror that will not start by itself: the group's
  **forced-start mark**, `Group.forced_start`, holds the named leg, any
  further legs, the refusals the operator passes and the `SpRev` revision
  its write committed, which is the term the primary acts on it under:
  `ForceStartGroup` writes it in the transaction that gives the pool's
  primary a new term, and carries every other standing mark of the pool to
  that term (Repairs, ForceStartGroup; Repair, Forced start). The group's
  **forced term**, `Group.forced_term`, is the term of its last forced start
  that acted, which the sp worker records from the primary's report; an
  ordinary start of the group from legs whose newest superblock is older
  waits (Repair, Forced start).
* **lineage confirmation** — `Group.lineage_ok_list`: a person's
  confirmation, written by `ConfirmLegWipe`, of the wipe of a leg the
  mirror's lineage rule holds after a forced start. The primary reports
  such a leg held (`held_leg_list`) and keeps it out of the mirror until a
  confirmation names the forced-start record its superblock carries; then
  it adds the leg back with a wipe. The sp worker never repairs a held leg
  (`dnv-worker.md` AR8; Repairs).
* **operator in charge** — An operator's take-over of a group from the sp
  worker: the group's flag, `Group.operator_in_charge`, which the operator
  sets and clears; Repairs says what it holds back.
* **created** — `Group.created`, the flag that a group's mirror is
  created: the sp worker sets it from the first report of the primary that
  shows the mirror running (`dnv-worker.md` AR15), and nothing clears it.
  The primary never creates a mirror for a group that carries it; it starts
  it. `Slice.store_created` is the same flag for a slice's store: the
  primary creates a store only on a slice that does not carry it, and a
  slice that carries it and whose store does not load is an error, never a
  create.
* **formatted** — `DnConf.formatted`, the flag that a DN reported its
  store: the dn role sets it from the first report that shows the store,
  before any side is placed on the DN, and nothing clears it. The DN's
  request carries it, and while it is set the agent never creates a store
  over a disk whose store does not load (Disk node).
* **fence** — A pool's fence on a DN: the term and the host NQN that the
  pool's leg subsystems on the DN admit. Every `SyncupSide` of a pool that
  has a primary carries the pool's current fence: its term and the host
  NQN its primary connects with under that term (NQNs). Failover says how
  a disk node takes a fence and confirms it, and that the primary attaches
  only the legs whose confirmed fence its request names.
* **shard code** — A uint32 below `ShardBucketSize`, formatted with
  `ShardCodeFmt`. Every DN, CN and SP gets one at creation; workers and the
  cdc split ownership by shard code.
* **revision** — A uint64 per DN, CN and SP, stored in `DnRev`, `CnRev` and
  `SpRev`, that only grows, an etcd restore aside (etcd backup and restore).
  It is bumped whenever the agent-visible desired state changes and drives
  the worker-to-agent sync (Agent services and agent behavior, Workers). It
  is also the optimistic-concurrency token carried in mutating requests. The
  rev keys are id-keyed (`dn_id`, `cn_id`, `sp_id`) and carry the node's
  `addr_port`, or the SP's `sp_name`, in the **value**, so one watch event
  gives a worker both the revision and the handle it needs to act (Revision
  keys and the sync fan-out).
* **location** — A free-form failure-domain string per node (rack, zone),
  stored in `DnConf` and `CnConf`; a copy rides in the capacity-key value
  for scan efficiency ([D5]). Allocation uses it for anti-affinity
  (Allocation).
* **creation_epoch** — The unix time in nanoseconds of the cluster's
  creation, stored in `ClusterConf.creation_epoch`.
  Gateway-generated (not a request field), immutable, and the second input
  of the `cluster_id` hash (cluster_id derivation). Unrelated to
  `err_epoch`, which is in unix **seconds**.
* **err_epoch** — The unix seconds at which a worker found the object
  unhealthy after last seeing it healthy; zero while it is healthy. It
  stays put while the object stays unhealthy (`dnv-worker.md` HL3), save
  that the sp worker's reaction pass writes its own time over a pool's
  epoch its clock reads in the future, of a cntlr, of a leg or a side of a
  group, or of a repair's or a migration's new leg, and leaves a node's
  (`dnv-worker.md` AR4), and the automatic reactions measure their
  thresholds, the `EventThreshold`, from it (Automatic reactions). A node
  with a nonzero `err_epoch` also loses its capacity key (Capacity index
  keys), and a cntlr with one leaves its SP's discovery records unless it
  is the primary ([D18]).
* **settling** — `Cntlr.settling`: the flag of a primary that has not yet
  proven its role under its term, health bookkeeping of the same kind as
  `err_epoch`, which the failover reads; `dnv-worker.md` owns it (Schema
  this document owns, HL2, AR5).
* **demoted_revision** — `Cntlr.demoted_revision`: the revision of the
  failover that made the cntlr a standby, written by that failover's
  transaction and cleared by the sp worker, in a write that bumps no
  revision, once its demotion hold for the cntlr ends, or once the fence
  round that follows the hold ends (`dnv-worker.md` RW22, RW24), or by a
  failover that makes the cntlr the primary again. The worker's alone: the
  cntlr's request leaves it out.
* **replaced_revision**, **replaced_cntlr_id** — `Cntlr.replaced_revision`
  and `Cntlr.replaced_cntlr_id`: on a primary a replacement created in
  place of the primary it deleted, the replacement's revision and the
  deleted primary's cntlr id, written by that replacement's transaction
  and cleared by the sp worker, in a write that bumps no revision, once
  its demotion hold for the deleted primary ends and its fence round with
  it (`dnv-worker.md` RW22, RW24), or by a failover, on the cntlr it
  demotes and on the one it promotes. Zero when none is pending. The
  worker's alone: the cntlr's request leaves them out.
* **primary_revision**, **term** — `Cntlr.primary_revision`: the revision
  of the transaction that made the cntlr the primary under its current
  term ([D20] lists those transactions). It is the pool's **term**: never zero
  for a primary, and zero for a standby. Every cntlr's request carries it
  (`SyncupCntlrRequest.term`), the primary's host NQN carries it (NQNs),
  the pool's mirrors and gates hold it as the term of the pool's lease,
  and the DNs fence the pool's legs by it (Failover). A cn agent builds a
  primary's stack under one term, tears down what an earlier term built
  before it builds under a new one, and never serves an older term again:
  it refuses a request whose term is below the one it holds for the cntlr
  (`ReplyCodeStaleTerm`).
* **release_phase** — `Cntlr.release_phase`: the stage of a planned
  handover of the cntlr's primary role, from which the cntlr's request
  derives its `release` (Planned handover); `dnv-worker.md` owns it
  (Schema this document owns, RW22).
* **primary_epoch** — `Cntlr.primary_epoch`: the Unix seconds at which the
  cntlr was last asked to start serving as the primary, written by the
  transaction that asks it (its promotion, its pool's create, its new term,
  its re-enable, or its pool's return to a level that serves); zero on a
  standby. A settling primary that has not served its term for
  `cntlr_unhealthy` since is judged unhealthy; `dnv-worker.md` owns it
  (Schema this document owns, HL10). The worker's alone: the cntlr's
  request leaves it out.
* **cntlid slot** — The slot of a cntlr's controller-id range on its
  host-facing subsystems, `Cntlr.cntlid_slot`, taken from the pool's
  `cntlid_slot_list`, so that the cntlrs of a pool never hand a host one
  controller id twice; every leg subsystem takes the range of
  `DnLegCntlidSlot` (cntlid slots).

Ownership hierarchy (etcd side):

```
ClusterConf
├── DnGlobal / CnGlobal / SpGlobal            (id + shard bookkeeping)
├── DnConf(addr_port)  ──side_ptr_list──▶ (sp_id, leg_id, side_id) it hosts
├── CnConf(addr_port)  ──cntlr_ptr_list─▶ (sp_id, cntlr_id) it hosts
└── SpConf(sp_name)
    ├── Cntlr(cntlr_id)                        one per CN, one primary
    ├── Slice(slice_id)
    │   ├── meta_grp_list: Group ── leg_list: Leg ── side_list: Side
    │   │                                      (exactly one group)
    │   └── data_grp_list: (same shape)
    ├── ThinDevice(td_name), Subsystem(nqn)+Namespace, Transfer(xfer_name)
    ├── Clone(clone_name)                      (+ bitmap keys)
    ├── Migration(migr_name) ── new_leg: Leg ── side_list: Side
    ├── Repair(rep_name) ── new_leg_list: Leg ── side_list: Side
    │                        (its Group's rep_name names it)
    └── SpName (sp_id → sp_name reverse map), SpRev, CdcEntry per ss
```

### Cardinality limits

The cardinality limits are constants of `common/constants.go`, which holds
their values:

* per cluster: `MaxDnCntPerCluster`, `MaxCnCntPerCluster` and
  `MaxSpCntPerCluster`;
* per SP: `MaxTdCntPerSp`, `MaxSsCntPerSp`, `MaxCloneCntPerSp`,
  `MaxXferCntPerSp` and `MaxMigrCntPerSp`; the slice count up to
  `MaxSliceCntPerSp`, default `DefaultSliceCntPerSp`; the cntlr count from
  `MinCntlrCntPerSp` to `MaxCntlrCntPerSp`, default
  `DefaultCntlrCntPerSp`;
* per subsystem: `MaxNsCntPerSs` namespaces and `MaxHostCntPerSs` allowed
  hosts;
* per node: `MaxSideCntPerDn` sides on a DN, which its store's metadata is
  sized for, and `MaxCntlrCntPerCn` cntlrs on a CN;
* per group and slice: from `MinLegCntPerGrp` to `MaxLegCntPerGrp` legs per
  group, default `DefaultLegCntPerGrp`; one repair, which has one bad leg
  and one new leg (Repairs); one metadata group per slice, and data groups
  up to the pool's `max_data_groups`, from `MinMaxDataGroups` to
  `MaxMaxDataGroups`, default `DefaultMaxDataGroups` (GrowSlice);
* bitmaps: `MaxCloneBmCnt` chunks per source slice bitmap of a clone;
  `CloneBmChunkBytes` is one chunk's capacity **and** its positioning
  quantum (Bitmap push protocol);
* transactions: `EtcdMaxTxnOps` is the `--max-txn-ops` every etcd serving
  dnv must be started with, sized by the widest shape of
  `CreateStoragePool` (Storage pools, Components: invocation reference;
  `gateway.md`, Constants this document owns) and pinned by a test;
  `EtcdMaxRequestBytes` is the `--max-request-bytes` every etcd serving
  dnv must be started with, sized by the worker's writes of every slice of
  a pool at once at the widest shape (`dnv-worker.md`, Constants this
  document owns); the sp drain's group and repair batches, the created
  flip's transaction and the cntlr transactions that bump the pools a
  pool's cntlr set links it to are bounded transactions over etcd's default
  `--max-txn-ops` too (`gateway.md`, Constants this document owns;
  `dnv-worker.md` SPD13, RW19) — the cntlr transactions save for the pools
  that clone from the pool's transfers, four compares each, which nothing
  caps, so that past about 410 such pools etcd refuses them (Known
  limits) — while the sp drain's migration batch, which deletes at most
  `MaxMigrCntPerSp` migrations, fits that default (`dnv-worker.md`
  SPD16). `MaxDelGrpPerTxn` is the groups one sp drain batch removes
  (`dnv-worker.md` SPD10), `MaxDelRepPerTxn` the repairs one batch of its
  repair phase removes, `MaxDelBmPerTxn` the clone bitmap chunk keys one
  clone drain batch deletes (`dnv-worker.md` CLD8), and
  `MaxFlipCreatedPerTxn` the tds one created-flip transaction carries (sp
  role, `dnv-worker.md` RW19);
* messages: `GrpcMaxMsgSize` is the largest message every dnv gRPC server
  and client sends or takes (`grpc.md`, Wiring);
* cntlid slots: `CntlidSlotCnt`, the slots of the controller-id partition
  (cntlid slots); the gateway refuses a `cntlid_slot` or
  `cntlid_slot_list` value at or above it;
* ids: `IdStepStride`, how far the id step moves the id counters
  (Clusters);
* conf bounds: the bounds of every field of a pool's `bdev_conf`, of the
  cluster's extent size and scrub interval, and of a clone's
  `hydrate_conf` (Common validation); `MinAllocDnBatchSize`,
  `MaxAllocDnBatchSize` and `DefaultAllocDnBatchSize` for
  `alloc_conf.dn_batch_size`, and `MinAllocCnBatchSize`,
  `MaxAllocCnBatchSize` and `DefaultAllocCnBatchSize` for
  `alloc_conf.cn_batch_size` (Per-operation allocation, Common
  validation);
* `ShardBucketSize`, the number of shard codes and the length of every
  global's `shard_bucket`; `MaxListCnt` and `DefaultListCnt`, the bound and
  the default of a paged list's `count`.

## Data-plane device stacks

The data plane of a node is its role's `dnv_tgt` (System overview): SPDK's
NVMe-oF target over TCP, its NVMe initiator, its aio bdev, the fork's lvol
stores and lvols, and dnv's five bdev modules — the mirror, the concat, the
stripe, the gate and the blk4k adapter (`dataplane/mirror/design/DESIGN.md`
and the other modules' designs, `dataplane.md`, Scope and placement). Every
object dnv makes in it has a deterministic name (Naming), so agents are
fully idempotent and crash-restartable: an agent finds its objects again by
their names after any restart, its own or the process's. No object is made
over one that may exist: an agent adopts an object of its name only when
the object's identity is its own, and leaves any other alone as an error
row; it loads a store before it may create one and starts a mirror before
it may create one, and the records say which stores and mirrors exist
(Terminology and object model: created, formatted). Every subsystem dnv
makes, a host-facing, a leg or a transfer subsystem, admits exactly the
hosts its request names, and none is ever open to every host; each carries
a serial, the model `NvmeModel` and the controller-id range of a cntlid
slot (cntlid slots), and gives its namespaces an identity: a host-facing
namespace its record's uuid and nguid, a leg's namespace `DnNsIdentity`, a
transfer's `XferNsIdentity` (Identities). A restart of a node's `dnv_tgt`
loses every object held in its memory; what lies on the disks, the stores
and the mirrors' superblocks, outlives it, and the agents build the rest
again from their requests (`dataplane.md` DP4, DP20).

### Disk node

```mermaid
flowchart BT
    subgraph dn["Disk Node (in its machine's DN-role dnv_tgt)"]
        DK["disk bdev<br/>(aio, or an NVMe drive's namespace)"]
        AD["blk4k adapter<br/>(512-byte disks only)"]
        ST["DN store (lvol store, cluster = extent)"]
        S0["side lvol"]
        S1["side lvol …"]
        N0["leg subsystem"]
        N1["leg subsystem …"]
        DK --> AD
        AD --> ST
        ST --> S0
        ST --> S1
        S0 --> N0
        S1 --> N1
    end
    N0 ==>|"the fenced host alone"| P0["primary cntlr of its SP"]
    N1 ==>|"the fenced host alone"| P1["primary cntlr …"]
```

*Fig. `000DiskNode` — one DN: its store hands extents to the sides it
hosts; every side is exported once, in its leg's subsystem, to its pool's
primary.*

Per DN, once (made by the dn agent at its first `SyncupDn`):

1. The **disk bdev** `DiskName` over the `--disk` the agent serves: an aio
   bdev of a file or a block device, or, for an NVMe drive the process
   drives itself, a controller whose namespace bdev is the disk. Its
   blocks are `BlockSize` bytes, or `DnBlk4kDiskBlockSize` on a DN whose
   agent sets the blk4k adapter `DiskAdapterName` over it, which presents
   blocks of `BlockSize`; a disk of any other block size is refused, and
   nothing is written to it.
2. The **DN store** `DnStoreName`, the lvol store over the disk or its
   adapter, whose cluster is the cluster's extent size
   (`SyncupDnRequest.extent_size`) and whose metadata, sized for
   `MaxSideCntPerDn` sides, lies in the disk's first extent, which holds no
   side (Size → extents). The store is made without zeroing anything it
   later hands out. Its making is non-destructive: the agent adopts a
   store of its name on the disk, else loads the store the disk holds, and
   creates one only where the load finds no valid store and the request's
   `formatted` is unset (Terminology and object model: formatted); a store
   of another name, a store that does not load on a formatted DN, and a
   disk the load cannot read are error rows, never formatted over. The
   store, not the agent's local store, is authoritative for the sides: a
   node that loses `--local-store` but keeps its disk finds every side lvol
   again by its name. The agent reports the store's row and typed fields
   (`DnInfo.lvstore_info`, `DnInfo.lvstore`), and its data and free
   clusters as the DN's extent counts (`DnInfo.disk_counts`).

The DN's **listener address** is its agent's own, from the agent's
`--tr-type`, `--adr-fam`, `--tr-addr` and `--tr-svc-id` flags: every leg
subsystem the agent makes listens there, on the TCP transport of the
process's start-up config (`dataplane.md` DP7), and no listener stands
apart from the subsystems. `DnConf.nvme_tr_conf`, given to
`CreateDiskNode`, is the address the cntlrs dial; the DN's request carries
it, and the agent's listener row (`DnInfo.listener_info`) is an error when
it differs from the agent's own (`dnagent.md` DN31). The control plane
copies it into `Side.nvme_tr_conf` (Storage pools), which a primary dials
to reach that DN's sides (Primary cntlr, step 1).

Several DNs of one machine share its DN-role `dnv_tgt` (`dataplane.md` DP1,
DP3; `dnagent.md` CM2, DN21), and a stop of that process takes out every
leg of every DN of the machine at once (`dataplane.md` DP5 says when a
mirror keeps serving through it).

Per **side** (one per hosted leg):

* A **side lvol** `SideLvolName`: a thick lvol of the side's `ext_cnt`
  extents in the DN store, never resized; an lvol of its name of another
  size or kind is an error row and is left alone. The agent reports the
  lvol ready (`SideInfo.ready`), and the sp worker sets `Side.provisioned`
  from it (Side provisioning protocol). The lvol is made only while the side
  is not provisioned: the absent lvol of a provisioned side is an error row,
  never made again (`dnagent.md` DN36). Nothing on the side is zeroed
  (Group on-leg layout says what the stack above writes first).
* A **leg subsystem** `LegNqn`, only for a provisioned side at a level
  below `SP_LEVEL_NO_SIDE` (SpLevel): one subsystem per leg, its serial the
  leg id (`NvmeSerial`), the controller-id range of `DnLegCntlidSlot`, one
  namespace, the side lvol, with the leg's `DnNsIdentity`, and a listener
  at the DN's listener address. It admits exactly one host: the host NQN of
  the pool's fence, once the fence is confirmed (Terminology and object
  model: fence). A subsystem of the leg's NQN with another identity — serial,
  model, controller-id range or namespace identity — is an error row,
  never changed.

The leg subsystem's NQN names the **leg**, not the side or the DN (NQNs):
a leg has one side all its life, and a repair's or a migration's new leg
has a leg id of its own, so no two sides ever export one subsystem. Its
host is the primary's alone. The DN keeps one fence record per pool, the
pool's term and host NQN and whether the fence is confirmed (`PoolFence`,
`LocalFencePath`), and the highest term among the held sides of a pool on
the DN applies to all of them; how the agent takes a fence, confirms it and
reports it (`SideInfo.fence`), and the worker's fence round, are
Failover's. The process's duplicate-host policy refuses a new controller
whose Host ID matches a controller still listed on the same listener
(`dataplane.md` DP7). After a restart of the process the exports admit only
the stored confirmed host (A data-plane restart).

### Controller node, common

```mermaid
flowchart BT
    subgraph cn["Controller Node (its CN-role dnv_tgt)"]
        P0["Primary Cntlr<br/>(of sp a)"]
        P1["Primary Cntlr<br/>(of sp b)"]
        S0["Standby Cntlr<br/>(of sp c)"]
        S1["Standby Cntlr<br/>(of sp d)"]
    end
    LA["legs of sp a"] --> P0
    LB["legs of sp b"] --> P1
    P0 ==>|"ANA optimized"| H["hosts"]
    P1 ==>|"ANA optimized"| H
    S0 -.->|"ANA inaccessible"| H
    S1 -.->|"ANA inaccessible"| H
```

*Fig. `020ControllerNode` — one CN hosts up to `MaxCntlrCntPerCn` cntlrs of
different SPs, in a mix of primary and standby roles; only a primary
connects its pool's legs.*

Per CN:

1. The CN's **listener address** is its agent's own, from the same four
   flags as a disk node's: every host-facing subsystem and every transfer
   subsystem the agent makes, of every cntlr on this CN, listens there, on
   the TCP transport of the process's start-up config (`dataplane.md` DP7),
   and no listener stands apart from the subsystems; the CN's listener row
   (`CnInfo.listener_info`) is an error unless the process has a transport
   of the agent's `--tr-type` (`cnagent.md` CN5). `CnConf.nvme_tr_conf`,
   given to `CreateControllerNode`, is the address hosts dial to reach it:
   the control plane copies it into the `Cntlr.nvme_tr_conf` of every cntlr
   this CN hosts and serves it to hosts in the discovery log while the SP's
   discovery records list that cntlr ([D18]; dnv-cdc). A machine runs one
   cn agent with its one CN-role process (`dataplane.md` DP1). A machine of
   both roles runs two processes, each with listeners of its own, and hosts
   reach only the controller nodes' listeners ([D19]).
2. **QoS**: `SyncupCnRequest.qos_ratio`, a copy of `ClusterConf.qos_ratio`
   (dn / cn roles), is accepted and stored, and nothing enforces it: the cn
   agent persists it with the request and programs no limit (Known
   limits).

What holds for the whole process — zero-on-allocate on, the leg
controllers' options, the duplicate-host policy, the transport's queue
caps — is its unit's start-up config, never an agent's
(`dataplane.md` DP2, DP7).

A CN hosts up to `MaxCntlrCntPerCn` cntlrs of different SPs; at most one
cntlr **per SP** per CN.

### Primary cntlr

```mermaid
flowchart BT
    subgraph pc["Primary Cntlr"]
        LG["leg controllers<br/>(NVMe/TCP to the sides)"]
        MR["mirror per group"]
        CC["concat per slice"]
        SS["slice store per slice"]
        VL["volume lvol per slice"]
        SP["stripe<br/>(over several slices)"]
        GT["gate per namespace"]
        T["host-facing subsystem<br/>(namespace, its own ANA group)"]
        LG --> MR
        MR --> CC
        CC --> SS
        SS --> VL
        VL --> SP
        SP --> GT
        GT --> T
    end
    T ==>|"ANA optimized"| H["host"]
```

*Fig. `030PrimaryCntlr` — the primary's stack for one thin device.*

Bottom-up, everything below is made and owned by the cn agent when
`SyncupCntlr` says `Cntlr.primary` is true; its legs and groups are those
of the SP's slices, with the new legs of the SP's repairs and migrations,
and its term is the request's (`SyncupCntlrRequest.term`). Before it makes
anything under a term, the agent tears down whatever an earlier term built
and records the term it builds under (`LocalStackTermPath`); an agent
never builds under a term below the one it holds (Terminology and object
model: primary_revision, term). The list below is the stack's shape; the
order of the agent's steps and the rules by which it makes, adopts and
removes each object are `cnagent.md`'s (CN9 and the rules it names).

1. **Legs.** For each provisioned side of each leg whose fence the request
   names confirmed (`SyncupCntlrRequest.leg_id_to_fence`, at the request's
   term and this cntlr's host NQN of that term): a leg controller
   `LegCtrlrName` to the leg's subsystem (`LegNqn`) at
   `Side.nvme_tr_conf`, with the host NQN `CntlrHostNqn` of the cntlr and
   the term. Its namespace bdev, `LegBdevName`, is the leg its mirror
   takes. A leg controller sends no command timeout and retries nothing
   (`dataplane.md` DP7): the mirror's leg deadline judges a leg. Which
   legs are attached, and which controllers are kept, is `cnagent.md`
   CN10's.
2. **Groups.** One mirror `MirrorName` per group over its attached legs,
   the metadata group's first: its array UUID `GrpUuid`, its region
   `RedundMirror.region_size`, its data size `Group.data_size`, the pool's
   lease group `LeaseGroupName` and term, the pool's `LeaseConf` and its
   fill cap `fill_rate_mib_s`. The mirror keeps the state of its legs in
   their superblocks (Group on-leg layout). A mirror that does not run is
   started before it may be created, so that a create's wipe, which
   overwrites whatever superblock a leg holds, never reaches an array that
   lives (`cnagent.md` CN12, CN42). The mirror fails
   a leg whose IO does not complete within the leg deadline, resyncs, fills
   and scrubs region by region through the primary, and serves only while its lease holds: a deposed primary's
   mirrors stop serving within one lease of their last leg contact
   (`dataplane.md` DP23). The primary reports each mirror's row and typed
   reading (`CntlrInfo.grp_id_to_mirror_info`), slot by slot, by which the
   worker judges the legs (Live-state reporting; `dnv-worker.md` HL2). A
   repair's or a migration's new leg joins the mirror by the mirror's
   replace of the leg it takes the place of (Repair, Migration).
3. **Per slice** (fig. `040Slice`): a concat `ConcatName` of the metadata
   group's mirror, member 0, then the data groups' mirrors in
   `data_grp_list` order; and the **slice store** `SliceStoreName` on the
   concat, its cluster `StoreConf.cluster_size`, its metadata region
   exactly concat member 0 (`md_size`), its growth bound
   `Slice.max_growable_size`; the store grows with its concat. A store is
   adopted or loaded before it may be created, and never created over a
   slice whose store may exist (`cnagent.md` CN13). It reports its row and
   typed fields (`CntlrInfo.slice_id_to_store_info`): its free clusters,
   from which the sp worker appends data groups, and its metadata pages, of
   which it warns when they run low (Automatic reactions). A write that
   needs a new cluster of a full store waits in its namespace's gate for a
   grow, up to the pool's `hold_ms`, while the pool can grow, then fails
   with Capacity Exceeded, and fails with it at once where the pool cannot
   grow (step 5, `cnagent.md` CN66).
4. **Per thin device and slice**: a thin lvol `VolumeLvolName` of the
   td's size over `slice_cnt` in the slice store, which allocates a
   cluster on its first write and zeroes it whole first (zero-on-allocate)
   and reads a cluster it has not allocated as zeros; a discard frees
   whole clusters, and frees none of a volume that a hidden snapshot lies
   under. A snapshot's lvol is a thin clone of a hidden read-only snapshot
   `SnapshotLvolName` of its origin's lvol; a clone's lvol reads its source
   as its parent until the copy ends and the agent detaches it (Clones).
   How each lvol is adopted, made or taken is `cnagent.md`'s: a volume's
   CN14, a snapshot volume's CN47.
5. **Per thin device** over more than one slice: a stripe `StripeName`,
   its UUID `StripeUuid`, across its per-slice lvols in `slice_idx` order
   with the unit `StripeConf.unit`; over one slice the lvol is the volume.
   **Per namespace** (Subsystems, namespaces): a gate `GateName`, its UUID
   the namespace's uuid, over the namespace's volume, the stripe or the
   lvol: **the** namespace's backing bdev, which every change below it
   leaves in place. On the primary it carries the pool's lease group and
   term, and it holds an IO that failed below it, and the IO that follows,
   up to the pool's `hold_ms`, before it fails them with a path error
   (`dataplane.md` DP23). The primary's own check, once a second, resumes a
   gate held on an error and ends the mode a hold's deadline set, once per
   hold, while the pool's lease is held (`cnagent.md` CN65). While the pool
   can grow, the gate also holds a write that needs a new cluster of a full
   store, and the IO that follows, up to the pool's `hold_ms`, until the
   grow lands, and fails it with Capacity Exceeded at the deadline
   (`cnagent.md` CN66). Its mode follows the level and the park: it
   passes IO at `SP_LEVEL_READWRITE`, fails writes at `SP_LEVEL_READONLY`
   and `SP_LEVEL_NO_CLONE` ([D11]), and fails every IO of a parked
   namespace (Namespace suspend semantics); from `SP_LEVEL_NO_STORE` down
   it has no base, and a host's IO waits on a path status until the pool
   is back (SpLevel). Namespaces backed by the same td each have a gate of
   their own over the same volume.
6. **Host-facing subsystems**: per `Subsystem` an NVMe-oF subsystem with the
   user's NQN, `serial` and `model` from the etcd `Subsystem`, the
   controller-id range of `Cntlr.cntlid_slot` and ANA reporting. Per
   `Namespace` a namespace whose nsid is `ns_idx`, over its gate, with the
   record's uuid and nguid, in an ANA group of its own whose id is its
   `ns_idx`. The subsystem's listener, at the CN's listener address, gives
   each namespace's group a state of its own: inaccessible until the primary
   serves its term, then optimized for every attached, unparked namespace,
   and inaccessible for a parked one. The allowed hosts are the only
   admission gate of every subsystem dnv builds, host-facing or
   dnv-internal, whose list is used verbatim: a subsystem admits exactly
   the hosts its list names, and an empty list admits no host. A
   storage export defaults to deny: a `Subsystem` created without hosts,
   to have its namespaces attached before any host is let in, stays
   closed, its `CdcEntry` shown to no host (`cdc.md` DS4), until its hosts
   are granted. A host the list drops is taken off it once every gate of
   the subsystem is idle, and its controllers are watched until they go,
   for a bounded time: one that outlives the watch keeps its path until
   the host drops it or the node's CN-role `dnv_tgt` restarts
   (`cnagent.md` CN33, Known limits).
7. **Clones and transfers** hosted by the SP (Clones, Transfers). A
   transfer is, on every cntlr of its pool, a transfer subsystem `XferNqn`,
   its serial the transfer id, its namespace identity `XferNsIdentity`,
   over a transfer gate `XferGateName`, its UUID `XferGateUuid`, which fails
   writes and on the primary reads the origin's volume; it admits the hosts
   of the transfer's record and the clone-source host NQNs of every cntlr
   of each pool of the cluster that clones from it. A clone is, on the
   primary, a clone-source controller `CloneSrcCtrlrName` to the source's
   subsystem — a transfer, of this cluster or another, or any NVMe-oF
   subsystem outside dnv — under this cntlr's clone-source host NQN
   `CloneSrcHostNqn`, with one path per address the request names: each
   cntlr of the source pool for a transfer of this cluster, else the
   clone's `src_tr_conf_list`; the clone reads the namespace its
   `src_ns_idx` names, the bdev `CloneSrcBdevName`. Over several slices
   one member view `CloneViewName` per slice, its UUID `ViewUuid`,
   presents the part of the source that slice holds. Each slice's lvol of the clone's thin device
   reads its view, or the source, until the copy detaches it.

```mermaid
flowchart BT
    subgraph slice["Slice (example: the metadata group and 2 data groups, 2 legs each)"]
        VL["volume lvols<br/>(thin, one per td)"]
        SS["slice store<br/>SliceStoreName"]
        CC["concat<br/>ConcatName"]
        MG["mirror<br/>metadata group"]
        DG0["mirror<br/>data group 0"]
        DG1["mirror<br/>data group 1"]
        ML0["leg"]
        ML1["leg"]
        DL0["leg"]
        DL1["leg"]
        DL2["leg"]
        DL3["leg"]
        SS --> VL
        CC --> SS
        MG -->|"member 0: the metadata region"| CC
        DG0 -->|"member 1"| CC
        DG1 -->|"member 2"| CC
        ML0 -->|"data area"| MG
        ML1 -->|"data area"| MG
        DL0 -->|"data area"| DG0
        DL1 -->|"data area"| DG0
        DL2 -->|"data area"| DG1
        DL3 -->|"data area"| DG1
    end
    X["leg controllers<br/>(each leg on one DN)"] --> ML0
    X --> ML1
    X --> DL0
    X --> DL1
    X --> DL2
    X --> DL3
```

*Fig. `040Slice` — the per-slice stack of step 3. Every leg starts with its
mirror's superblock area (Group on-leg layout); only the data area
becomes concat space.*

### Standby cntlr

```mermaid
flowchart BT
    subgraph sc["Standby Cntlr"]
        GT["gate per namespace<br/>(no base, no lease)"]
        T["host-facing subsystem"]
        GT --> T
    end
    T -.->|"ANA inaccessible"| H["host"]
```

*Fig. `050StandbyCntlr` — ready but dark: the subsystems and their
namespaces stand, and no leg is connected.*

A standby keeps only the host-facing subsystems with their namespaces, each
on a gate that has no base and no lease, and its listener inaccessible for
every namespace; for a transfer, its subsystem and its gate, with no base.
It holds no leg controller, mirror, concat, store, lvol, stripe or clone
source: it connects the pool's legs only at a takeover, once the fence
round has confirmed them for its term, so a failover builds the new
primary's stack from the legs up (Failover). A cntlr that hands its
primary role over by a planned handover goes through a release first: in
HOLD its listener stays optimized while its gates queue the hosts' IO and
the stack below them is released in order; in FLIP, once the new primary
serves, its listener turns inaccessible and its gates fail the queued IO
with a path error, so that the hosts retry on the new primary's path, and
a host that still holds its path to the old primary sees no moment with
every path inaccessible (Failover; Known limits, a planned handover pauses
the hosts that follow the discovery log). A primary deposed with
no release, by a crash or a cut, tears its stack down when it learns it:
its own watch of its mirrors' lease, or its next request (Failover;
`cnagent.md` CN54 to CN57, CN34).

### Host view

```mermaid
flowchart BT
    subgraph host["Host"]
        MP["nvme-of multipath namespace"]
    end
    subgraph cn0["Controller Node 0"]
        PC["Primary Cntlr"]
    end
    subgraph cn1["Controller Node 1"]
        SC["Standby Cntlr"]
    end
    subgraph dn0["Disk Node 0"]
        ST0["DN store"] --> SD0["Side"]
    end
    subgraph dn1["Disk Node 1"]
        ST1["DN store"] --> SD1["Side"]
    end
    SD0 ==>|"leg"| PC
    SD1 ==>|"leg"| PC
    PC ==>|"ANA optimized"| MP
    SC -.->|"ANA inaccessible"| MP
```

*Fig. `060VirtualVolume` — one virtual volume end to end: the same subsystem
NQN and namespace identity from every cntlr, aggregated by the host.*

A host discovers the SP's subsystems through dnv-cdc and connects, through
nvme-stas or an equivalent that follows the discovery log, to the listener
of every cntlr the SP's discovery records list: every enabled cntlr that
is the primary or has a zero `err_epoch` ([D18]). The host aggregates the
paths into one NVMe multipath namespace because all cntlrs export the same
subsystem NQN and the same namespace identity ("nguid" and "uuid"), with
distinct cntlids guaranteed by cntlid slots. Each namespace is in an ANA
group of its own: its primary path optimized, its standby paths
inaccessible, and a role change sets each namespace's group on each path.
Every volume exposes logical blocks of `BlockSize` bytes. In a failover the
deposed primary's gates fail the hosts' IO with a path error once its lease
has ended, or at once in a planned handover's flip, and a host retries it
on another path; a host whose only path is the deposed primary's waits
until it has a path to the new primary. Following the discovery log is
the host's part of a failover: it is what drops a failed-over primary's
path, and what gives the host a path to a cntlr created in place of one
that failed; a node of the Kubernetes driver drops a path only once it
holds a path to a listed cntlr that shows the volume's namespace (`csi.md`
CSI15). A path that nothing following the
discovery log manages is never dropped (Known limits).

### The write cache

Every volume dnv exports reports no volatile write cache: a host sends it
no flush, and a write the host sees acknowledged is durable, on the drives
of the legs it went to. That rests on the disk nodes' drives: a drive with
a volatile write cache breaks it. The node check fails a disk that reports
one, unless it is run with the flag that passes it with a warning, and the
dn agent logs it and refuses nothing (`dnagent.md` CM5, DN51); a drive that
reports no cache while it keeps one is not seen (Known limits). What a path reports is the target's answer at the host's connect:
a subsystem with no namespace answers that it has a volatile write cache,
and the target works its answer out again only while no controller is
connected, so the cn agent adds a subsystem's namespaces before its
listener and its hosts (`cnagent.md` CN16). A host let into a subsystem
before the subsystem had a namespace reads a write cache on that path, and
flushes for nothing, until it connects again.

### Group on-leg layout

Every leg of a group is its side's lvol, `ext_cnt` extents, and its mirror
lays it out the same on every leg: the mirror's **superblock area** — two
superblocks and the saved maps of the mirror's regions — from the leg's
start up to the mirror's data offset, then the **data area**,
`Group.data_size` bytes, which is what the mirror gives the concat; the
side's tail past the data area is unused. The data offset follows from
the mirror's region count (`MirrorDataOffset`), and every data size is a
whole number of the alignment, the least common multiple of the store's
cluster and the mirror's region (`Alignment`), so that every concat member
is whole clusters and whole regions. A data group's data size is the
largest such size that fits its side after the data offset
(`DataGroupSize`). The metadata group's is the slice store's metadata
region, `md_size`, which follows from the pool's metadata ratio, its
`max_data_groups` and the store's metadata layout (`MdSizeFor`), and its
side is the smallest whole number of extents that holds the data offset
and `md_size` (`MdGroupExtCnt`). Every size is computed by
`common/geometry.go` from the pool's `bdev_conf`, the cluster's extent
size and the extents of a slice's first data group (`init_ext_cnt`), never
configured, and stored in the records (`Group.ext_cnt`,
`Group.data_size`, `Slice.max_growable_size`);
`dataplane/mirror/design/DESIGN.md` owns the superblock format.

Nothing on a disk node is zeroed. The mirror's create wipes its superblock
area on every leg and zeroes the start of its data area, where a new
slice's store puts its super block, so that the store's first load finds
none there whatever the extents held; the slice store's create zeroes its
metadata region, and the controller node's zero-on-allocate zeroes each new data cluster
before a host can read it, so no byte a reused extent holds reaches a host
([D15]). A repair's or a migration's new leg gets its data through the
primary: the mirror's replace fills its data area from the group's
healthy legs, and the superblock area is the mirror's own on each leg.

The mirror judges every leg itself: its leg deadline fails a leg whose IO
does not complete in time, its lease poll probes a leg that is idle, and it
reports each slot's state and the reason a leg failed (`MirrorInfo`). A
standby holds no leg, so only the primary's reports judge a pool's legs
(`dnv-worker.md` HL2).

## Naming

Every name dnv gives an object in a `dnv_tgt`, every NQN it mints and every
file of an agent's local store but its instance file is built from ids by
`NameFmt` (`common/name_fmt.go`), from the prefixes of `common/constants.go`:
`DnvPrefix` for the objects, the stores and the lease groups, `NqnPrefix`
for NQNs, and the agent's `--local-store` directory (default
`DefaultLocalStorPrefix`) for the local store. Every id field is rendered
with `IdKeyFmt` and the fields of a name are joined by "-", an NQN's by
":". `dataplane.md` DP21 gives the shape of every object name, and DP22
what each name attributes to which agent; this section owns what the names
are built from, and why. Two of the choices deserve their rationale up
front: a leg subsystem is keyed by `leg_id` and carries no `dn_id`, as the
leg's identity, not its place, names it (NQNs); a transfer NQN carries no
node id either — every cntlr of the SP exports the same transfer subsystem
(Transfers), so the destination clone can pull through any of them.

The cluster component of every name is the `cluster_id`, never the
`cluster_name`. Because `cluster_id` folds in `ClusterConf.creation_epoch`
(cluster_id derivation), a cluster deleted and recreated under the same
name produces a disjoint set of object names, store names, NQNs, array
UUIDs and local-file names, so a new incarnation never collides with
leftovers of the old one on a node nobody cleaned up. Two names carry no
cluster id: an lvol's, which lives in a store whose name carries it, and a
disk node's size probe controller's, made before any id of the node
exists.

An object that lives in the memory of one node's `dnv_tgt` carries that
node's id after the cluster id, then its kind and its own ids, so a sweep
attributes it to the agent of that node. An object written on the legs, a
slice store or a volume's lvol, carries no CN id: it moves with its legs to
the next primary. Three kinds of name carry no node id: an NQN (a leg's or
a transfer's subsystem is named by what it exports, a host NQN by its
cntlr), a pool's lease group (a label the pool's mirrors and gates share,
the same on every cntlr), and the probe controller (named by its PCI
address, and swept only by the agent whose disk is that address). SPDK
bounds the names, and every formatter stays within its bound at every id
(`MaxLvolNameLength`, `MaxMirrorNameLength`, `MaxNqnLength`,
`MaxNvmeSerialLength`, `MaxNvmeModelLength`).

### Object kinds

The kind of an object name (`ObjKind`) is a **role letter**, `ObjRoleDn` or
`ObjRoleCn`, and one more character. The letter is not decoration. A
machine can run both roles, and `dn_id` and `cn_id` come from two separate
counters (`DnGlobal.next_id`, `CnGlobal.next_id`; Globals: id allocation +
shard buckets) that hand out the same numbers, so a bare character would
leave a name of one role readable as the other's. An agent decides what to
remove by reading back the names its process holds (Teardown by sweep), so
the hazard is mis-attribution: a name decoded into the wrong role is an
object torn down by the wrong agent. Non-attribution is the safe failure: a
name that carries a dnv prefix but decodes to nothing is dropped by every
attribution path, so no agent ever sweeps one by reading it.

| kind | object | node | ids after the node's | formatter |
|---|---|---|---|---|
| `ObjKindDnDisk` | the disk bdev, or the controller of a disk the process drives itself | DN | none | `DiskName` |
| `ObjKindDnDiskAdapter` | the blk4k adapter over the disk | DN | none | `DiskAdapterName` |
| `ObjKindCnLeg` | a leg controller; its namespace bdev is `LegBdevName` | CN | sp, leg | `LegCtrlrName` |
| `ObjKindCnMirror` | a group's mirror | CN | sp, grp | `MirrorName` |
| `ObjKindCnConcat` | a slice's concat | CN | sp, slice | `ConcatName` |
| `ObjKindCnStripe` | a thin device's stripe | CN | sp, td | `StripeName` |
| `ObjKindCnGate` | a namespace's gate | CN | sp, ns | `GateName` |
| `ObjKindCnXferGate` | a transfer's gate | CN | sp, xfer | `XferGateName` |
| `ObjKindCnCloneSrc` | a clone's source controller, named by the clone's thin device; its namespace bdev is `CloneSrcBdevName` | CN | sp, td | `CloneSrcCtrlrName` |
| `ObjKindCnView` | a member view of a clone's source, by the clone's slice index | CN | sp, td, index | `CloneViewName` |

Every kind of a controller node carries the **sp id first**, which lets a
sweep group a node's objects by storage pool without consulting any stored
plan (Teardown by sweep). A namespace bdev of a controller kind's object is
the controller's name, "n" and the nsid (`NvmeNsBdevName`).

The lvol kinds (`LvolKind`) name the lvols, each inside its store: a side,
`LvolKindDnSide` of sp and side (`SideLvolName`), in its DN store; a
volume, `LvolKindCnVolume` of the thin device (`VolumeLvolName`), and a
snapshot's hidden snapshot, `LvolKindCnSnapshot` of the snapshot's thin
device (`SnapshotLvolName`), in each slice store. An lvol's alias,
`LvolAliasName`, is its store's name, "/" and its own (`SideAlias`,
`VolumeAlias`, `SnapshotAlias`). The stores (`LvsKind`) are the DN store,
`DnStoreName` of the cluster and the DN, and a slice store,
`SliceStoreName` of the cluster, the sp and the slice, with no CN id. A
pool's lease group, `LeaseGroupName` of the cluster and the sp, has the DN
store's shape and names no object of its own.

`ParseObjName`, `ParseBdevName`, `ParseLvsName`, `ParseLvolName`,
`ParseLvolAlias`, `ParseProbeCtrlrName` and `ParseNqn` are the reverse of
the formatters; a sweep reads through them the owner a name the process
handed back carries. They are strict on purpose: their own prefix, a kind
this build knows, and exactly the id count that kind carries, each a full
`IdKeyFmt` field. A name that does not decode exactly is "not a dnv name"
rather than a partly-read one, because the caller's next move is a
removal: an object of the test build's wrappers, or any object dnv did not
make, is never touched. An NQN in the dnv namespace that does not decode
(`IsDnvNqn`) is attributed only by a held request that names it; a
host-facing subsystem's NQN, the user's, decodes to nothing, and the cn
agent attributes it by its held requests, else by its model and serial
(`dataplane.md` DP22).

### NQNs

The NQN kinds are the `NqnKind` constants, one hex digit after
`NqnPrefix`; the fields of an NQN are joined by ":", the cluster id first
after the kind.

| function | kind | use |
|---|---|---|
| `LegNqn` | `NqnKindLeg`, of the cluster, sp and leg | The subsystem that exports one leg's side on its DN (Disk node). Keyed by the **leg**, with no DN component: the leg's identity names it, its one namespace carries `DnNsIdentity` of the same ids, and a repair's or a migration's new leg has a leg id, and so a subsystem, of its own. |
| `CntlrHostNqn` | `NqnKindCntlrHost`, of the cluster, sp, cntlr and term | The host NQN a cntlr attaches its pool's legs by while it serves the term: one per cntlr and term, so a controller of an earlier term, of this cntlr or of another, never matches the host a fence admits. The worker puts the primary's into every fence of the pool (Terminology and object model: fence). |
| `CloneSrcHostNqn` | `NqnKindCloneSrcHost`, of the cluster, sp and cntlr | The host NQN by which a cntlr reads the transfer subsystems its pool's clones copy from. It carries no term: a transfer subsystem serves reads of a volume alone and is never fenced, so the name stays valid across failovers of the clone's pool. |
| `XferNqn` | `NqnKindXfer`, of the cluster, sp and transfer | The subsystem a transfer exports; no node id, so every cntlr of the SP exports the identical subsystem (Transfers) and the destination clone may pull through any of them. The destination SP's user passes it as `Clone.src_nqn`. |

A host-facing subsystem's NQN is the one the user passed to
`CreateSubsystem`; the gateway refuses a new one in the dnv namespace
(Common validation).

### Identities

The UUIDs and namespace identities of dnv's objects are derived from ids,
the same on every node and in every term, so that an agent tells its own
object from a stranger's by them:

* `DnvUuid` is a UUID of version-4 shape made from a kind word and ids by a
  hash; `GrpUuid` is a group's array UUID, which its mirror writes on every
  leg's superblock, `StripeUuid` a thin device's stripe's, `XferGateUuid` a
  transfer gate's and `ViewUuid` a clone source's member view's. A
  transfer gate's UUID is never the transfer namespace's identity: a node
  that is a cntlr of both the clone's pool and the source pool holds the
  clone source's bdev, whose UUID is that identity, and two bdevs of one
  UUID cannot both register.
* `DnNsIdentity` is a leg namespace's uuid and nguid, keyed by the leg.
  `XferNsIdentity` is a transfer namespace's, which is not the
  origin namespace's: a Linux host refuses a namespace whose uuid or nguid
  another subsystem of the machine holds. A host-facing namespace carries
  the uuid and nguid of its etcd record, and its gate takes the uuid as its
  own.
* `NvmeSerial` is a subsystem's serial: a leg subsystem's is its leg id, a
  host-facing subsystem's its subsystem id, a transfer subsystem's its
  transfer id. `CntlidRange` is the controller-id range of a cntlid slot
  (cntlid slots).

### Agent local-store paths

The agent's persistent state (Common agent rules, Local store) lives as flat
protobuf files under the `--local-store` directory, {prefix} below (default
`DefaultLocalStorPrefix`, a directory that must exist before the agent
starts, `dnagent.md` SH3). The default is not /var/tmp, where the stock
tmpfiles rule of some distributions deletes files that nothing has touched
for weeks: a request's or a chunk's file is written only when the gates
admit it, and read only at startup, so the file of an object that stays
quiet that long would go while its agent runs, and the next restart would
find it lost. A request whose save failed only at the directory sync is
refused, yet its file then holds it (Common agent rules, Local store).
{src_slice_idx} and {bm_idx} are both rendered with `BmIdxFmt`. The dn role
owns the dn, side, fence and dn probe files and its instance file, the cn
role the cn, cntlr, term, made, clone chunk and cn probe files and its
instance file (`dnagent.md` SH6).

| function | path | content |
|---|---|---|
| `LocalDnPath` | {prefix}/dn-{cluster}-{dn} | the last accepted `SyncupDnRequest`, or a newer refused one |
| `LocalSidePath` | {prefix}/side-{cluster}-{dn}-{sp}-{side} | the last accepted `SyncupSideRequest`, or a newer refused one |
| `LocalFencePath` | {prefix}/fence-{cluster}-{dn}-{sp} | the pool's fence on the DN (`PoolFence`): its term, its host NQN and whether it is confirmed, written before any call of the fence and deleted once nothing of the pool is left on the node (Disk node) |
| `LocalDnProbePath` | {prefix}/probe-dn-{cluster}-{dn} | the probe a dn agent's read saves while its store's disk refuses writes, and its store test saves at a fixed interval while it does not; never loaded |
| `StoreFileTgtDn` | {prefix}/tgt-dn | the instance of the node's DN-role `dnv_tgt` that the agent's last complete converge after a start saw (`TgtInstance`; `dataplane.md` DP20; `dnagent.md` SH33) |
| `LocalCnPath` | {prefix}/cn-{cluster}-{cn} | the last accepted `SyncupCnRequest`, or a newer refused one |
| `LocalCntlrPath` | {prefix}/cntlr-{cluster}-{cn}-{sp}-{cntlr} | the last accepted `SyncupCntlrRequest`, or a newer refused one |
| `LocalStackTermPath` | {prefix}/term-{cluster}-{cn}-{sp}-{cntlr} | the term a cntlr's primary stack is built under, whether that term is served, and the `dnv_tgt` instance the agent entered it under (`StackTerm`), written before the agent builds under a new term |
| `LocalMadePath` | {prefix}/made-{cluster}-{cn}-{sp} | what the cn agent made for a pool before the control plane's records showed it — mirrors, stores, lvols, snapshot takes — and the forced starts it tried, per group and term (`MadeObjects`), written before the agent reports an object and before it builds on it |
| `LocalCnProbePath` | {prefix}/probe-cn-{cluster}-{cn} | the cn agent's probe, as the dn agent's |
| `StoreFileTgtCn` | {prefix}/tgt-cn | the instance of the node's CN-role `dnv_tgt`, as `tgt-dn` for the dn agent |
| `LocalCloneBmPath` | {prefix}/clone-bm-{cluster}-{cn}-{sp}-{clone}-{src_slice_idx}-{bm_idx} | one received `PushCloneBitmapRequest` chunk (Bitmap push protocol); a clone chunk is addressed by the PAIR of its source slice and its index in that slice's bitmap, so the name carries two index segments |

## etcd data model

### Key grammar

{p} is the etcd key prefix `DnvPrefix`. Every stored protobuf message has
one key schema, declared as a comment above the message in
`pb/schema.proto`. The fields of a key are joined by a single space.
Formatting: ids with `IdKeyFmt`, shard codes with `ShardCodeFmt`, free
extent counts with `FreeSpaceFmt`, `bin_idx` with `BinIdxFmt`, bitmap
indexes with `BmIdxFmt`. **Every id in a key uses `IdKeyFmt`**. Values are
the binary-serialized protobuf messages.

### cluster_id derivation

`cluster_id` is derived from **two** inputs: the `cluster_name` and the
cluster's `ClusterConf.creation_epoch`, stamped by the gateway inside
`CreateCluster` and never changed afterwards. `model.ClusterId` is the
fnv64a hash of the raw name bytes followed by the epoch as a big-endian
uint64 — no separator, no text formatting. Consequences that the rest of
this document relies on:

* **`cluster_id` is not computable from a request alone.**
  {p} cluster_conf {cluster_name} is the only name-keyed message; every
  other cluster-scoped key is `cluster_id`-keyed (`WorkerReg`, Key table, is
  the one cluster-independent key and carries neither). So any RPC beyond
  `CreateCluster`, `ListClusters` and `ListWorkers`, which reads only
  `WorkerReg` keys (Worker registry), must first read `ClusterConf` to learn
  `creation_epoch`, derive `cluster_id`, and only then build its keys (STM
  discipline, `service Gateway` — RPC specifications).
* **Delete and recreate under the same name yields a fresh `cluster_id`,**
  hence a fresh etcd key space and fresh node-local names: every name dnv
  gives an object of `dnv_tgt`, every array UUID a mirror writes into its
  legs' superblocks and every NQN dnv mints carries `cluster_id`
  (`dataplane.md` DP21). Leftover keys of a previous incarnation can never
  be mistaken for the new one's, node-local objects are disjoint by name,
  and a re-created cluster never inherits stale agent state.
* **`creation_epoch` is immutable.** It is not a `CreateClusterRequest`
  field and no RPC updates it; rewriting it in etcd orphans every other key
  of the cluster.

### Key table

| message | key | notes |
|---|---|---|
| `ClusterConf` | {p} cluster_conf {cluster_name} | the only **name**-keyed message; holds `creation_epoch` (the second `cluster_id` input, cluster_id derivation) and the cluster-wide QoS, bdev, bin, alloc, health-check, scrub and start hold confs |
| `DnGlobal` | {p} dn_global {cluster_id} | `next_id`, `shard_bucket` |
| `CnGlobal` | {p} cn_global {cluster_id} | idem |
| `SpGlobal` | {p} sp_global {cluster_id} | idem |
| `DnRev` | {p} dn_rev {shard_code} {cluster_id} {dn_id} | watched by dn-role workers; value = `addr_port` + `revision` |
| `CnRev` | {p} cn_rev {shard_code} {cluster_id} {cn_id} | watched by cn-role workers; value = `addr_port` + `revision` |
| `SpRev` | {p} sp_rev {shard_code} {cluster_id} {sp_id} | watched by sp-role workers; value = `sp_name` + `revision` |
| `DnConf` | {p} dn_conf {cluster_id} {addr_port} | includes `location` and `formatted`, the mark that the node's agent has reported its store (Capacity index keys) |
| `CnConf` | {p} cn_conf {cluster_id} {addr_port} | includes `location` |
| `DnCapacity` | {p} dn_capacity {cluster_id} {bin_idx} {free_ext_cnt} {addr_port} | allocation index (Capacity index keys); value = the copy of `location` [D5] |
| `CnCapacity` | {p} cn_capacity {cluster_id} {free_ext_cnt} {addr_port} | allocation index (Capacity index keys); value = the copy of `location` [D5] |
| `CdcEntry` | {p} cdc {cluster_id} {shard_code} {sp_id} {ss_id} | the shard code is the SP's; watched by dnv-cdc; its `nvme_tr_conf_list` lists the cntlrs of [D18] |
| `SpConf` | {p} sp_conf {cluster_id} {sp_name} | |
| `Cntlr` | {p} cntlr {cluster_id} {sp_id} {cntlr_id} | |
| `Slice` | {p} slice {cluster_id} {sp_id} {slice_id} | groups, legs and sides embedded |
| `ThinDevice` | {p} thin_device {cluster_id} {sp_id} {td_name} | |
| `Subsystem` | {p} subsystem {cluster_id} {sp_id} {nqn} | namespaces embedded |
| `Clone` | {p} clone {cluster_id} {sp_id} {clone_name} | its source, its source's geometry and its `hydrate_conf`; `deleting`, the latch (Clones), and `parented`, the sp worker's record that the primary started the copy (`dnv-worker.md` CLD15), each never cleared; it holds no group: the copy lands in the destination volume's own lvols (Clones) |
| `CloneBitmap` | {p} clone_bitmap {cluster_id} {sp_id} {clone_name} {src_slice_idx} {bm_idx} | one chunk of source slice `src_slice_idx`'s bitmap, self-positioned at byte `bm_idx` times `CloneBmChunkBytes` within it (Bitmap push protocol); `src_slice_idx` is below `src_slice_cnt`, itself at most `MaxSliceCntPerSp`, and `bm_idx` is below `MaxCloneBmCnt` |
| `Transfer` | {p} transfer {cluster_id} {sp_id} {xfer_name} | |
| `Migration` | {p} migration {cluster_id} {sp_id} {migr_name} | its new leg embedded, with its one side on the destination (`new_leg`), its `state`, which the sp worker alone writes, and `try_to_abort`, which `CancelMigration` sets (Migrations) |
| `Repair` | {p} repair {cluster_id} {sp_id} {rep_name} | its new leg embedded, with its side; listed in `SpConf.repair_name_list` and named by its group's `rep_name` (Repairs) |
| `SpName` | {p} sp_id_to_name {cluster_id} {sp_id} | reverse lookup for admin and log analysis; needed because `SpRev`, which also carries `sp_name`, can only be addressed with the SP's shard code [D10] |
| `WorkerReg` | {p} worker {role} {seed} | the worker registry; value = the writer's heartbeat `epoch` (unix seconds, informational — liveness is judged by the observer's own clock); refreshed every `--vote-interval`, whose default is `DefaultVoteWorkerInterval`, **no lease**; deleted by its owner on shutdown or fence, or by peers once committed dead (Membership and shard ownership; `dnv-worker.md` VW2, VW4, VW6, VW8 and CM5); the gateway's `ListWorkers` reads the whole registry for the operator (Worker registry) |

An **invariant key** is one the data model guarantees present while its
parent exists: the rev keys, the globals, the record of every object a
conf lists, the `Repair` record a group's `rep_name` names — every
transaction that creates or deletes a repair changes the group's link and
the pool's list with it —, and the node conf a stored side or cntlr names,
which no node delete removes while the node hosts one. A read that reaches
one through its parent and finds it absent has found a lost invariant: the
gateway answers it `ABORTED` (UNEXPECTED_ERROR → `ABORTED`), or
`FAILED_PRECONDITION` where a `model` operation, the call's deciding STM,
made the read, and never `NOT_FOUND`, which is for an object the request
itself names (`gateway.md` GW7).

### Globals: id allocation + shard buckets

`DnGlobal`, `CnGlobal` and `SpGlobal` each hold `next_id`, which starts at
one, and a `shard_bucket` of `ShardBucketSize` entries, all zero at cluster
creation. Creating a DN, CN or SP inside the STM:

1. The id is `next_id`, and `next_id` advances by one. Ids are never reused
   ("all ids in a cluster are incremental"), which lets agents assume a
   deleted object never comes back. An etcd restore breaks both halves: it
   takes the id counters (below) back to values the cluster has handed out
   since the backup, and it brings back an object deleted since (etcd
   backup and restore).
2. The `shard_code` is the index of the **smallest** bucket value, the first
   index on ties, and that bucket is incremented.
3. The sum of `shard_bucket` is the live object count, so the
   `MaxDnCntPerCluster`, `MaxCnCntPerCluster` and `MaxSpCntPerCluster` checks
   never need a range query. Deletion decrements the bucket.

`gateway.md` GW12 carries this out. Per-SP sub-object ids (`cntlr_id`,
`slice_id`, `grp_id`, `leg_id`, `side_id`, `ss_id`, `ns_id`, `td_id`,
`clone_id`, `xfer_id`, `migr_id`, `rep_id`) all come from the single
`SpConf.next_id` counter, which starts at `SpFirstId`. `CreateRepair` and
`CreateMigration` each take three ids, in this order: the record's own id
(`rep_id`, `migr_id`), then its new leg's leg id and that leg's side id
(Repairs, Migrations). A volume's lvols are named by its `td_id` (Naming),
so no other counter names a volume.

The three globals' `next_id` and each pool's `next_id` are the cluster's
**id counters**. After a restore the id step, `AdvanceClusterIds`, moves
each of them far forward, past every id handed out since the backup unless
a counter handed out more than the step moves it by (Clusters).

No `next_id` hands out the largest 64-bit value, because the counter cannot
store the value past it. A call that needs more ids than its `next_id` has
left below that value is refused `FAILED_PRECONDITION` and writes nothing,
and the worker's grow, cntlr replacement and leg repair, whose repair
takes three ids, fail the same precondition inside their transaction and
write nothing either. A pool whose counter is spent still serves, fails
over and drains, since none of those takes an id. A counter the id step
moved onto the largest value refuses every create that draws from it from
then on, and only a restore moves it back. The refusal sits at the create
and not in the id step, because every create moves a counter and a raw etcd
write can set one; a counter that wrapped instead would hand out the lowest
ids again while live objects hold them.

### Revision keys and the sync fan-out

The rev keys are addressed by **id**:
{p} dn_rev {shard_code} {cluster_id} {dn_id}, and likewise {cn_id} and
{sp_id}. Their values hold the `revision`, which starts at one on creation,
**plus the mutable handle the watching worker needs**: `DnRev.addr_port` and
`CnRev.addr_port` (the agent's gRPC endpoint, the `DnConf` or `CnConf` key
suffix) and `SpRev.sp_name` (the `SpConf` key suffix) [D10]. Rules:

* Any STM that changes agent-visible desired state of a DN, CN or SP bumps
  the matching revision **once**, even if it touched many sub-keys. A DN's
  `formatted` mark is such state: the node's `SyncupDn` carries it, so the
  dn role's write of the mark bumps `DnRev`.
* `err_epoch` and capacity-key maintenance never bump revisions: they gate
  control-plane scheduling and, for a cntlr, its place in the discovery
  records ([D18]), whose `CdcEntry` keys dnv-cdc watches directly, so no
  agent needs to hear of either. Nor does a write of a field that no
  agent's request carries: the worker's demotion marks on a cntlr record,
  and a step of a cntlr's release phase that leaves the `release` its
  request carries as it is (Planned handover; `dnv-worker.md` RW22).
  Every `SpConf` or sub-object mutation of `service Gateway` — RPC
  specifications bumps `SpRev` unless the RPC's spec says otherwise.
* The request-side `DnRev`, `CnRev` and `SpRev` fields are
  optimistic-concurrency tokens, and the check is **presence-based**. When
  the request carries the token message, the STM asserts that the stored
  revision equals the request's and fails the RPC with `ABORTED` ("stale
  revision") on a mismatch. When the message is absent, the STM skips the
  assertion and the mutation proceeds ungated: a client omits the token
  precisely to opt out, per request, and the residual is the lost update it
  accepts by omitting it. Presence, not value, selects the two modes: a
  stored revision starts at one and never goes below it, an etcd restore
  taking it back only to a value it held before (etcd backup and restore),
  so a message present with a zero `revision` is a real token that can never
  match and is always refused. Only `revision` participates — the
  `addr_port` or `sp_name` a client echoes back from `Get*` inside that
  message is **ignored** on the request path (it is never a way to rename or
  relocate anything), so a message carrying only that echo is a present zero
  token, refused like any other; the RPC still names its target by
  `addr_port` or `sp_name` in its own top-level field. `Get*` returns the
  current token. `gateway.md` GW6 carries the check out.
* The handle in the value is a copy of the authoritative one (`DnConf` and
  `CnConf` are keyed by `addr_port`, `SpConf` by `sp_name`). No RPC changes
  a node's `addr_port` or an SP's `sp_name`; any path that does must rewrite
  the rev value in the same STM, and **without** deleting and recreating the
  rev key: the key is id-based and therefore stable, so watchers see one
  put, not a delete and a put that would read as "node removed, then a
  different node added".
* Workers watch the rev prefixes of the shard codes they own and react as
  Workers describes. A watch event is self-sufficient: the key gives
  `cluster_id` and the object id, the value gives the revision and the
  `addr_port` or `sp_name` needed to form the next key or dial the agent —
  no extra lookup just to learn where to go.

### Capacity index keys

`DnCapacity` and `CnCapacity` are pure indexes for the allocator: the key
encodes the `bin_idx` (DN only) and the `free_ext_cnt`, so a lexicographic
range scan returns nodes ordered by free space (`FreeSpaceFmt` zero-pads, so
lexical order is numeric order). The value carries a copy of the node's
`location`, so a scan needs no extra point read for a node's failure
domain; `DnConf` and `CnConf` are authoritative [D5].

**Presence rule.** A node has a capacity key **iff it is currently
allocatable**. The capacity key is absent while any of these holds:

* DN: `formatted` is not set: the node's agent has not yet reported its
  store, which the dn role then marks (`model.SetDnFormatted`), so no side
  is ever placed on a disk node before its store exists;
* DN: `side_ptr_list` holds `MaxSideCntPerDn` entries or more; CN:
  `cntlr_ptr_list` holds `MaxCntlrCntPerCn` entries or more;
* `err_epoch` is nonzero (unhealthy);
* `disabled` is set;
* DN: `free_ext_cnt` is below the level of bin 0 (DN bins); CN:
  `free_ext_cnt` is zero.

Whichever STM changes one of those inputs (allocation or free of extents,
pointer-list growth or shrink, a worker setting or clearing `err_epoch`,
the dn role's format mark) also deletes or rewrites the capacity key in the
same transaction — delete-if-present, recreate-when-allocatable
(`dnv-worker.md` MD4 implements the rule). Consequently the allocator
(Allocation) never has to filter by health, flags or the format mark:
everything it can see is eligible (it still applies the black and white
lists, location dedupe and the per-SP CN exclusion).

### page_token

The token is the last returned key in standard base64; it is decoded the
same way, and the page it asks for starts at the first key under the prefix
that sorts after the decoded one. A decode failure is `INVALID_ARGUMENT`; an
empty token is the start of the prefix (`gateway.md` GW10 carries the paging
out). The four paged lists — `ListClusters`,
`ListDiskNodes`, `ListControllerNodes`, `ListStoragePools` — never use the
STM, but every one of them except `ListClusters` still needs one plain read
of {p} cluster_conf {cluster_name} first (`NOT_FOUND` if absent) to derive
the `cluster_id` its prefix is built from (cluster_id derivation).
`ListThinDevices` and `ListSubsystems` take no page arguments and are each
one STM snapshot read (Thin devices; Subsystems, namespaces; `gateway.md`
GW5). `ListWorkers` takes no page arguments either and is one plain range
of the worker registry, outside any STM (Worker registry). The status read,
`GetClusterStatus`, pages a cluster's pools as `ListStoragePools` does, by
the same token, and then reads each pool of its page in a snapshot of its
own (Clusters).

### STM discipline

"STM" is the software transactional memory of the etcd client's
`concurrency` package, which `etcdutil` wraps (`dnv-worker.md` EU4). Unless
a spec says otherwise, all etcd reads and writes of one RPC happen in
**one** STM transaction. Everything computable outside (name formatting,
candidate lists) is prepared beforehand to keep transactions short.
`cluster_id` is **not** among those: it depends on
`ClusterConf.creation_epoch` (cluster_id derivation), so the
{p} cluster_conf {cluster_name} read is the first step **inside** the STM
and every other key of the RPC is formatted from the `cluster_id` derived
there. Doing it in-STM also makes the transaction fail correctly when the
cluster is concurrently deleted or recreated. `GrowSlice`, `WithdrawGrow`,
the repair calls whose deciding STM is a `model` operation — `CreateRepair`,
`FinishRepair`, `CancelRepair`, `TryToAbortRepair`, `ForceStartGroup`,
`UpdateGroupOperatorInCharge` and `ConfirmLegWipe` — and the migration
calls — `CreateMigration`, `FinishMigration` and `CancelMigration` — are the
exceptions: they make that read in a planning snapshot, `CreateRepair` and
`CreateMigration` in a fresh one each round of their candidate unit
(`gateway.md` GW5, GW9). `AdvanceClusterIds` commits one transaction for
its cluster and then one per pool, which take the cluster id the first one
derived (Clusters). `CheckControllerNodeRestore`, a read, reads the cluster
and the node in one snapshot, then each pool in a snapshot of its own and
the thin devices of some pools in a plain range (Controller nodes). Network
calls to agents (`GetDnSize` and `GetCnSize`, the `Get*Info` behind
`Inspect*`, behind the `force` false proof of the node deletes (Disk nodes,
Controller nodes), behind the `force` false proof of `DeleteClone`
(Clones), behind `FinishRepair`'s proof of the replace, `ForceStartGroup`'s
loss guard and `ConfirmLegWipe`'s read of the primary's held legs
(Repairs), and behind `GetMigration`'s reading of the group's mirror,
`FinishMigration`'s proof and `CancelMigration`'s forced proof
(Migrations), the bitmap reads, the inspect of a group, the status read's
calls (Clusters), the restore check's `GetCnStore`) must happen **outside**
the STM, before or after it; when such a call needs `cluster_id`, a plain
pre-read of `ClusterConf` provides it and the in-STM read stays
authoritative.

### UNEXPECTED_ERROR → `ABORTED`

The catch-all `ABORTED` covers STM-client errors (not app logic inside the
STM), protobuf (de)serialization errors — save in `ListWorkers`, which
lists a registration whose value does not decode (Worker registry) — and
etcd connection errors, plus the specific `ABORTED` cases listed per RPC
(missing invariant keys, agent RPC failures where specified, stale revision
tokens). A **stored**
conf that fails the stored-conf validators (`gateway.md`, The handler
pattern) belongs here too: it is a lost invariant like a missing key, never
`INVALID_ARGUMENT`, because nothing about the request is wrong. A merged
`bdev_conf` that breaks a geometry rule of Common validation is the
request's `INVALID_ARGUMENT` all the same, even where the member that
breaks it is the stored one (Storage pools). `gateway.md` GW7 is the
gateway's error table.

## Allocation

### Size → extents

Everything is allocated in extents of `extent_size`, which is cluster-wide
(`ClusterConf.dn_bin_conf.extent_size`, default `DefaultDnExtSize`) and is
also the cluster size of every disk node's store, so a side is a whole
number of the store's clusters. Counts round **down**. A DN's
`total_ext_cnt` is the `GetDnSize` reply, the disk's size in bytes, divided
by `extent_size`, rounded down, less one: the node's first extent holds its
store's metadata and no side (`common.DnTotalExtCnt`). A CN's
`total_ext_cnt` is its capacity budget divided by `extent_size`, rounded
down, where the budget comes from `GetCnSize`: a zero reply takes
`DefaultCnCap`, which is `MaxCnCap`, the largest budget, a reply above
`MaxCnCap` is clamped to it, and a non-zero reply below `MinCnCap` is
treated like a zero. Reason for the largest: a budget is a limit an
operator sets on purpose, and one left unset should not cap a cluster
unseen; the capacity read names the budget when it binds (Clusters,
GetClusterCapacity).

### DN bins

The four `DnBinConf` shifts form a ladder, 0 ≤ `bin0_shift` < `bin1_shift`
< `bin2_shift` < `bin3_shift` ≤ 63 (defaults `DefaultDnBin0Shift` to
`DefaultDnBin3Shift`), and the level of bin i is one shifted left by its
shift. A DN with f free extents sits in the bin b whose level is at most f
and whose next level is above f; bin 3 holds every f at or above its own
level, and an f below bin 0's level is in no bin (Capacity index keys).
Bins balance two failure modes: (a) always draining one big DN before
touching the next, and (b) spreading so thin that no single DN can satisfy
a request although the cluster has plenty of space in aggregate.

The ladder is fixed once, at `CreateCluster`: all four shifts zero is the
proto3 "unset" that asks for the default ladder and is accepted, and any
other set must already **be** a ladder — an invalid one is
`INVALID_ARGUMENT` (Clusters), never silently replaced by the defaults,
which would hand the operator a cluster binned differently from the one
they asked for. Every reader afterwards shifts the stored values as they
are (Common validation). Capacity index keys force both halves: a capacity
key embeds the bin it was written under and can only be deleted by a
transaction that computes the same index, so one ladder must hold for the
life of the cluster — a ladder that moved, which is what a default
substituted from the running binary would do across an upgrade, would
strand every key already in the store.

### Finding DN candidates

Input: `candExt`, the free extents each candidate needs; `candCnt`, how
many candidates are wanted; the black and white lists of `addr_port`s of
the `NodeSelector` (an empty white list admits every DN, and the black list
always excludes, even a white-listed DN); and `excludeLocs`, the
`location`s the caller already occupies. Health, flags, the format mark,
fullness and side-count eligibility are already enforced by key presence
(Capacity index keys).

1. Start the taken locations as `excludeLocs` (empty for every operation
   Per-operation allocation leaves on the plain scan), and the candidates
   as none.
2. Pick the smallest bin b whose range can hold `candExt`, skipping every
   bin whose next level is at most `candExt`. For bin b through bin 3:
   range-scan that bin's `DnCapacity` keys **descending**, largest free
   first; for each DN, stop this bin when its free count is below
   `candExt`; skip the DN when the lists filter it out, or when its
   `location` is already taken; else it joins its `location`'s equals at
   its free count. The DNs of one free count lie next to each other in the
   bin, a run: where the run ends — at the next free count or at the end
   of the bin — take each `location` that has equals in the run, in the
   order the scan met them, as taken, and one of its equals, drawn at
   random, as a candidate; return as soon as `candCnt` candidates are
   collected.
3. After bin 3, return whatever was collected; the caller decides whether
   it is enough.

The taken-locations rule gives location anti-affinity for free: two legs of
one group can never land in the same failure domain in one allocation
round. Seeding it with `excludeLocs` is how **tier 1** of Per-operation
allocation extends the same rule across rounds — a black list of
`addr_port`s excludes DNs and not their domains — and **tier 2** is this
scan with `excludeLocs` empty.

The draw among a location's equals keeps the key order from choosing among
them: equal free counts sort by `addr_port`, so the scan would always take
one location's DNs in one fixed order, and a machine that runs a dn agent
per disk would give its disks new sides in that order. The draw is only
among DNs that tie on free count, so it never trades free space for spread,
and the candidates keep the order in which the scan meets their locations.

### Finding CN candidates

The same as Finding DN candidates but without bins and without the draw, a
location's first CN in key order being its candidate: one descending scan
over the cluster's `CnCapacity` keys, with the taken locations seeded from
`excludeLocs` (which every CN pick of Per-operation allocation fills, at
tier 1, with the `location`s of the SP's other cntlrs); it skips
black-listed, non-white-listed and duplicate-location CNs and CNs that
already host a cntlr of the same SP. The draw spreads a machine's disks,
and a controller node has none. A cntlr pick for a pool that holds
subsystems — CreateCntlr and the worker's cntlr replacement
(`dnv-worker.md` AR7) — also black-lists the CNs of the cntlrs of every
other pool of the cluster that holds a subsystem of an NQN the pool holds
(`model.SharedNqnCnAddrs`, read from the cluster's pool records outside the
STM). Reason: such a CN's `dnv_tgt` holds one subsystem for the NQN, which
only one pool's cntlr at most built and which no cntlr changes while both
are there (Subsystems, namespaces). A pool create holds no subsystem yet,
and a subsystem committed in another pool after the read is met by the cn
agent's own refusal, its subsystem row's `RES_REASON_SHARED_NQN`.

### Per-operation allocation

* **CreateStoragePool — CNs.** The CN picks come first, before the DN
  scans, so that those know where the primary is; when both would refuse,
  the CN scan's refusal is the answer. `candExt` is the sum of `ext_cnt`
  over **all** groups of the SP, its footprint; `requiredCnt` is one and
  `candCnt` is `alloc_conf.cn_batch_size`; repeat `cntlr_cnt` times, a
  random pick that is then black-listed. The first pick is the cntlr the
  STM makes primary. Placement is **two-tier**, as for CreateMigration
  below: **tier 1** also excludes the `location`s of the CNs picked so far,
  and **tier 2** rescans without that exclusion (the black list still
  applies) when tier 1 yields no candidate — so the cntlrs of one SP land in
  distinct failure domains as long as a domain none of them holds yet has a
  CN with room, and a cluster with fewer such domains than `cntlr_cnt`
  still places them when it has `cntlr_cnt` CNs with room. The picks'
  locations come out of the scan itself ([D5]).
* **CreateStoragePool — DNs.** For every group to create (per slice, one
  metadata group and one data group): `candExt` is that group's `ext_cnt`
  — the initial **data** group of each slice uses `init_ext_cnt`, and the
  **metadata** group of each slice the extents the pool's geometry gives it
  (`model.SliceGeometryOf`; Storage pools). `requiredCnt` is the pool's
  legs per group, the mirror's `leg_cnt`, and the scan width `candCnt` is
  `requiredCnt` times `alloc_conf.dn_batch_size`. Get candidates (Finding
  DN candidates); fewer than `requiredCnt` is `RESOURCE_EXHAUSTED`; pick
  `requiredCnt` **randomly** from the list; add the picked DNs to the black
  list; continue with the next group. The growing black list means every
  leg of the SP lands on a distinct DN. The groups are scanned in the
  order the STM mints them (`gateway.md` GW15), per slice the metadata
  group first, and a short group of the plain scans never sends the scan
  back to an earlier pick (only a pick whose capacity key moved reruns the
  scan, `gateway.md` GW9, and a short group of the preferred scans below
  reruns every pick as the plain scans): a group the plain scans leave
  short refuses the whole create, though another draw for an earlier group
  could have left it room, so a cluster that could hold the pool can
  refuse a create that a repeat then builds (`csi.md` CSI11).
  The **first primary's location is a first preference**: every group's
  scan is two-tier as CreateMigration's below, with the `location` of the
  first CN pick as its tier-1 `excludeLocs`, so the legs keep out of the
  primary's failure domain while another domain has room, and a group that
  tier 1 leaves short takes that one domain's candidate at tier 2, which
  keeps the group's legs in distinct domains. When these preferred scans
  refuse the create, the plain scans, with no `excludeLocs` and a black
  list that starts again from the request's own, run once more and decide.
  Reason for the preference: with the machine as the default `location`
  (Disk nodes), a machine that holds the primary and a leg of a group takes
  both down at once, and the new primary does not start that group (Known
  limits). Reason for the second try: tier 1 is met group by group, so
  while two other domains have room the first groups take both, and a
  later group can find only the primary's domain left, which tier 2 adds
  as a single candidate, too few for a group of two legs, where the plain
  scans can spread the groups and place the pool; without it, a cluster of
  three machines that each run the same count of disk nodes and a
  controller node would refuse, every time, a pool with more legs a group
  than two of its machines have disk nodes. So the
  preference never refuses a create the plain scans place.
* **GrowSlice** — like the DN flow for exactly one group, the new data
  group, of the slice's first data group's `ext_cnt` (GrowSlice). Its black
  list is seeded with the request's own `NodeSelector.black_list` and
  nothing else, and the gateway never appends to it: one scan-and-pick
  round serves the whole group, so a brand-new group normally scans against
  an empty list, and its legs still land on distinct DNs because the
  taken-locations rule of Finding DN candidates already left the candidate
  list they are drawn from with one entry per DN and per location. DNs that
  already carry another group of the slice or SP stay allowed on purpose: a
  grow spreads the new group, it does not avoid the slice's existing ones.
* **CreateMigration** — one DN for the new leg; `candExt` is the group's
  `ext_cnt`, the request's `dn_selector` filters the scan, and the black
  list starts with the group's DNs (below). Placement is **two-tier**,
  because a black list of `addr_port`s excludes DNs and not failure
  domains: **tier 1** scans with the `location`s of those same DNs
  excluded as well (they seed `excludeLocs`, so a DN merely *sharing* a
  domain with a leg is skipped too); when tier 1 yields fewer candidates
  than `requiredCnt` — the DNs the operation must actually place, never the
  oversampled `candCnt` — **tier 2** rescans without the location exclusion
  (the black list still applies), so a cluster with too few domains places
  the new leg instead of refusing. Tier 2's candidates are **merged
  behind** tier 1's rather than replacing them, so a distinct-domain DN
  tier 1 did find is never dropped by a tier-2 scan that fills `candCnt`
  out of the excluded domains. A tier-2 candidate whose `location` tier 1
  already offers is left out: each scan makes its own draw among a
  location's equals (Finding DN candidates), and the merged list keeps one
  DN per location, as each scan's does. The resulting same-domain placement
  is visible in the stored topology; it is not logged separately.
  The locations are read before the STM, which is sound because `location`
  is immutable (Disk nodes) and because the deciding STM,
  `model.CreateMigration`, drops the pick as a changed candidate when the
  group, as the STM reads it, holds a DN outside the set the scan was
  planned from (the scan and the STM then re-run from a fresh read of the
  group, Migrations; `gateway.md` GW9): a new leg hung off the group
  meanwhile is the only way the set of domains to exclude can grow. That
  re-check, like the in-STM re-validation of the pick itself — the DN still
  allocatable with room for the group's extents — stays address-based.
* **CreateRepair** — the new leg is one DN, with the same `dn_selector`,
  the same black-list seeding from the group's DNs and the same two tiers
  as CreateMigration. It is planned in every round from a fresh read of the
  group and of its DNs' locations, and its deciding STM,
  `model.CreateRepair`, is handed the DNs that read held: it drops the
  pick as candidate changed when the group, as the STM reads it, holds a
  DN outside them, and when the pick was deleted, disabled or otherwise
  taken out of allocation, or left short of extents, since the scan
  (Repairs; `gateway.md` GW9). The scan's black list and first-tier
  locations come from that read, so a DN the group gained since could put
  the pick on its DN or in its failure domain.
* **CreateCntlr** — one CN; `candExt` is the sum of every group's `ext_cnt`
  over the SP's slices; the CNs of the SP's cntlrs are excluded (Finding CN
  candidates)
  and their `location`s form tier 1's exclusion, with the same two tiers as
  CreateStoragePool's CNs. The locations are read before the STM, which is
  sound because `location` is immutable (Controller nodes) and because the
  STM drops the pick when the SP, as the STM reads it, has a cntlr on a CN
  the read the scan was planned from did not hold (the scan and the STM then
  re-run from a fresh read of the SP's cntlrs, Cntlrs; `gateway.md` GW9): a
  cntlr committed meanwhile is the only way the set of CNs and domains to
  exclude can grow, and without the check the pick could land in its domain,
  or on its very CN when the scan ran after its charge. The sp worker's
  cntlr replacement holds the SP's surviving cntlrs to the plan of its own
  scan the same way (`dnv-worker.md` AR7). Both checks of the plan, like the
  in-STM re-validation of the pick itself, stay address-based.

`CreateClone` allocates nothing: the copy lands in the destination volume's
own lvols, so no DN and no CN is charged for a clone (Clones).

A group's DNs, the set those placements keep a new leg out of and judge
their gain check against, are the DNs of the sides of its legs, of the new
leg of its repair, which its `rep_name` names, and of the new leg of each
migration of one of its legs; the model's checks that a group holds or
gained a DN read the same set. Reason: a new leg takes an old leg's place
in the group at its finish, and a group's legs must sit on different DNs
after every finish (Repair, Migration).

Free-extent bookkeeping happens in the same STM as the pick: each leg's DN
loses the group's `ext_cnt` from its `free_ext_cnt`, and each cntlr's CN
the sum of `ext_cnt` over all the groups of the SP's slices, the footprint
(Terminology and object model); the capacity keys are maintained per
Capacity index keys; a delete reverses both. A repair's or a migration's
new leg is charged to its DN as a leg is, at the create; its group's
footprint does not change, since the new leg takes an old leg's place. A
release whose disk node record is gone — the finish or the cancel of a
repair or a migration, a withdrawn grow, a drain step — gives that node
nothing and refuses nothing: the key that describes the side goes either
way, and nothing is left to credit; a describing key that is missing, in
turn, is a lost invariant (Key table).

A DN's `free_ext_cnt` moves only with its side pointers: the transaction
that takes a side's extents from the DN adds the side's pointer to its
`side_ptr_list`, the one that gives them back removes it, and either one
bumps the DN's `DnRev` (Revision keys and the sync fan-out);
`CreateDiskNode` starts the count at the total, with an empty list and the
first revision. One revision of a DN therefore has one free count, which
is what the dn role's compare of a disk node's own count with its record
rests on (`dnv-worker.md` RW13).

## Common validation

* At most `MaxStrSize` bytes for `cluster_name`, `addr_port`, `sp_name`,
  `td_name`, `clone_name`, `xfer_name`, `migr_name`, `rep_name`,
  `location` and the `NvmeTrConf` members, each of which must also match
  `ValidStrPattern`. An empty `cluster_name`, `location` or
  `CreateThinDevice.ori_name`, or an entirely empty `NvmeTrConf`, means
  "not given"; an `NvmeTrConf` with any member set must have all four, so
  no request stores a transport conf partly blank, which matters most for a
  node's, since no call changes it; a conf the gateway copies from a stored
  record, as a side's or a cntlr's from its node's, is not judged again.
* `CreateRepair.rep_name` must in addition not start with the reserved
  prefix, `RepNameReservedPrefix`. The prefix starts the name of every
  repair the sp worker creates, and of no other: that name, `WorkerRepName`,
  is the prefix followed by the pool's `sp_id`, the group's `grp_id` and
  the unix seconds of the create, each as a fixed-width lower-case hex
  number, with an underscore between two numbers, which keeps it within the
  rule above for every value. Reason: the one field in which an operator
  names a repair refuses the prefix, so the name alone tells the sp
  worker's repair from an operator's, which the repair rules read
  (Repairs); the calls that address an existing repair by its name,
  `FinishRepair`, `CancelRepair`, `TryToAbortRepair` and `GetRepair`, take
  the rule above alone, so an operator can still drive a worker's repair.
  The time in the name only tells a reader when the repair was made: a
  group has one repair at a time, which makes the name unique.
* `NvmeTrConf.tr_svc_id` is in addition at most `MaxTrSvcIdLength` bytes:
  dnv-cdc copies a CN's verbatim into the TRSVCID field of a discovery log
  entry, which holds no more (`cdc.md` DS3), so a longer one could reach a
  host only cut short. The rule holds for every transport conf a request
  carries, a DN's and a clone source's as well: each names an NVMe/TCP
  service the same way, and one check covers them all.
* `NvmeTrConf.tr_type` is in addition `NvmeTrTypeTcp`, "tcp" in lower
  case, and `adr_fam` is `NvmeAdrFamIpv4` or `NvmeAdrFamIpv6`, in every
  transport conf a request carries, a DN's, a CN's and a clone source's
  alike (`INVALID_ARGUMENT` otherwise, the message naming the member).
  Reason: dnv serves and tests NVMe over TCP only; the agents hand a DN's
  and a clone source's transport conf to `dnv_tgt` with every attach, and
  dnv-cdc renders no other words into a discovery log entry (`cdc.md`
  DS3).
* NQNs (every NQN field but the `nqn` of `DeleteNamespace` and
  `DeleteSubsystem`, below): at most `MaxNqnLength` bytes, no "..", and a
  match for `ValidNqnPattern` — "nqn.", a date, a lower-case domain, a ":"
  and a suffix of letters, digits, ".", "_", ":" and "-". The pattern
  leaves out "/" and whitespace, and ".." is refused beside it. The
  pattern requires a ":" after the domain part, so the well-known discovery
  NQN, `NvmeDiscoveryNqn`, can never validate — `CreateSubsystem` needs no
  separate rejection for it.
* A subsystem's NQN must in addition lie outside the dnv namespace where a
  user picks one, `CreateSubsystem.nqn`, and where a transfer is built on
  one, `CreateTransfer.ori_nqn`: an NQN that starts with `NqnPrefix` and a
  ":" (`IsDnvNqn`) is `INVALID_ARGUMENT` there. The agents attribute the
  subsystems they find in `dnv_tgt` by their names (`dataplane.md` DP22;
  Teardown by sweep), so a user NQN in the dnv namespace would read as one
  dnv minted, a leg's or a transfer's, and be kept or swept by the rule of
  that kind. `CreateClone.src_nqn`, in turn, may lie in the dnv namespace
  only when it decodes as a transfer NQN (`XferNqn`, `IsCloneSrcNqn`;
  another SP's), since the cn agent attributes a clone source's controller
  by the transfer NQN it reads. Host NQNs (a transfer's `allowed_hosts`)
  and the `nqn` of `UpdateSubsystemHosts`, `CreateNamespace`,
  `UpdateNamespaceDev` and `UpdateNamespaceSuspended`, which address an
  existing subsystem, take only the NQN rule above. A subsystem stored in
  the dnv namespace can therefore still be updated if its NQN passes the
  NQN rule, and emptied and deleted in any case (next bullet); only a
  transfer cannot be built on it.
* `DeleteNamespace.nqn` and `DeleteSubsystem.nqn` take neither rule, only
  the length check: non-empty and at most `MaxNqnLength` bytes. Each names
  an exact subsystem key, and a string no subsystem is stored under is
  `NOT_FOUND` there. A subsystem stored under an NQN these rules refuse —
  for example an upper-case domain, a "+" or "@" in the suffix, "/", "..",
  whitespace, or the dnv namespace — can therefore still be emptied and
  deleted, and its SP after it (`DeleteStoragePool` refuses while
  `nqn_list` is non-empty, Storage pools). For an NQN that fails the NQN
  rule this is the only path that accepts such an NQN: every other RPC that
  names such a subsystem refuses it with `INVALID_ARGUMENT`.
* The agents hold the requests the worker sends them to the same NQN rule
  (Common agent rules, Conf gate).
* `addr_port` is the gRPC endpoint of the node's agent, a host name or an
  IPv4 address and a port. An IPv6 address cannot be given: the pattern
  admits no bracket, and the bare form, which gRPC reads as one whole
  address or refuses, makes the agent call fail, so the node is refused
  with nothing written.
  The gateway checks only the first bullet's length and pattern and does
  not parse it: `CreateDiskNode` and `CreateControllerNode` call the agent
  there for its size before the node is stored, so an address at which that
  call fails is refused with nothing written (Disk nodes, Controller nodes),
  and the workers dial it as given.
* A clone's `src_tr_conf` holds at most `MaxCntlrCntPerSp` entries, the most
  cntlrs a source pool has, since every cntlr syncup of the destination pool
  carries it.
* **Bounded numeric parameters.** These bounds are checked on the
  **request**: a non-zero value outside its bounds is rejected, while a
  proto3 zero is always accepted — it means "unset" and asks for the
  default, which the create RPC substitutes once and for all (the resolution
  rule below, which also names the stored message it exempts), save
  `scrub_conf.interval_days` and `start_hold_conf.seconds`, whose zero in a
  present message turns the scrub, or the start hold, off (below). The list
  `count` is different: it reaches no create RPC and is stored nowhere —
  the paged list RPCs resolve it per request, cut one page with it and
  throw it away (page_token; `gateway.md` GW4). The bounds and the defaults
  are constants of `common/constants.go`, save the stripe unit a pool
  inherits, which follows its cluster's stored unit and its slice count
  (below):
  * `dn_bin_conf.extent_size`, a power of two: `MinDnExtSize` to
    `MaxDnExtSize`, default `DefaultDnExtSize`. The extent is the cluster
    size of every disk node's store, so a side is a whole number of the
    store's clusters (Size → extents). A cluster's extent size never
    changes, and no reader judges a stored one but for a zero;
  * `alloc_conf.dn_batch_size`: `MinAllocDnBatchSize` to
    `MaxAllocDnBatchSize`, default `DefaultAllocDnBatchSize`, and
    `alloc_conf.cn_batch_size` likewise with `MinAllocCnBatchSize`,
    `MaxAllocCnBatchSize` and `DefaultAllocCnBatchSize`;
  * `store_conf.cluster_size`, the cluster of every slice store of a pool,
    a power of two: `MinStoreClusterSize` to `MaxStoreClusterSize`, below
    the mirror's region (the geometry rules below), default
    `DefaultStoreClusterSize`. `MaxStoreClusterSize` is also the bound a
    clone source's cluster is held to (Clones);
  * `store_conf.md_ratio`, the metadata pages a slice store gets per
    hundred clusters of its largest size, the slice at `max_data_groups`
    data groups: `MinMdRatio` to `MaxMdRatio`, default `DefaultMdRatio`.
    It sizes the store's metadata region, which never grows (Storage
    pools);
  * `store_conf.max_data_groups`, the most data groups a slice holds:
    `MinMaxDataGroups` to `MaxMaxDataGroups`, default
    `DefaultMaxDataGroups`. A slice's metadata region and its store's
    `max_growable_size` are sized for that many, and growth stops there
    (GrowSlice);
  * `store_conf.low_water_mark_pct`: no bounds; default
    `DefaultPoolLowWatermarkPct`, which a zero selects. It is never
    rejected: a value above 100 is accepted and switches the auto-grow of
    Automatic reactions **off** (`pb/schema.proto`);
  * `stripe_conf.unit`, the stripe of a volume across a pool's slices, a
    power of two: `MinStripeUnit` to `MaxStripeUnit`, default
    `DefaultStripeUnit`. A pool that names no unit takes its cluster's
    stored unit (Storage pools), narrowed to the largest power of two whose
    product with the pool's slice count is within the stripe's product
    bound below (`model.FitStripe`), and a unit that already fits is kept.
    So a cluster's stored unit is the largest a pool that names none takes.
    Reason for the narrowing: a cluster's stored unit cannot tell a unit its
    operator named from the default it stored, so refusing an inherited
    unit would refuse every pool that names none and whose slice count
    times the cluster's unit is over the bound. A unit the request names is
    never narrowed: the operator asked for it, and the bound below judges
    it;
  * `redund_mirror.leg_cnt`, the legs of every group of a pool, each on a
    disk node of its own: `MinLegCntPerGrp`, a group with no redundancy, to
    `MaxLegCntPerGrp`, default `DefaultLegCntPerGrp`;
  * `redund_mirror.region_size`, the mirror's region, the unit its maps
    track and its copies and compares run in, a power of two: at most
    `MaxMirrorRegionSize`, above the store cluster (the geometry rules
    below), default `DefaultMirrorRegionSize`;
  * the four `lease_conf` timers, in milliseconds — `lease_ms`,
    `deadline_ms`, `margin_ms` and `hold_ms`: `lease_ms` from `MinLeaseMs`
    to `MaxLeaseMs`, `deadline_ms` at least `MinDeadlineMs`, `margin_ms` at
    most `MaxMarginMs` and `hold_ms` from `MinGateHoldMs` to
    `MaxGateHoldMs`, the ends and their reasons being `dataplane.md` DP23's,
    judged with the timer rule (the geometry rules below); defaults
    `DefaultLeaseMs`, `DefaultDeadlineMs`, `DefaultMarginMs` and
    `DefaultHoldMs`, which keep it. A pool's timers are fixed at its
    creation: no RPC changes them;
  * `fill_rate_mib_s`, the cap of a pool's mirror fills and scrubs, in MiB
    per second: no bounds. A cluster's zero is no cap; a pool's zero is the
    proto3 "unset" and takes the cluster's value (Storage pools), so a pool
    cannot ask for no cap where its cluster stores a cap;
  * the `HydrateConf` of a clone: `batch`, the clusters one hydrate call
    copies, from `MinHydrateBatch` to `MaxHydrateBatch`, default
    `DefaultHydrateBatch`, and `pause_ms`, the pause between two calls,
    from one to `MaxHydratePauseMs`, default `DefaultHydratePauseMs`. A zero
    is "unset" and takes the default when the clone is stored, so a pause
    of zero cannot be asked for;
  * the four `EventThreshold` thresholds, in seconds — `primary_unhealthy`,
    `cntlr_unhealthy`, `side_unhealthy` and `leg_unhealthy`: any non-zero
    value, no maximum; defaults `DefaultPrimaryUnhealthy`,
    `DefaultCntlrUnhealthy`, `DefaultSideUnhealthy` and
    `DefaultLegUnhealthy`;
  * `health_check_conf.dn_interval`, `cn_interval`, `side_interval` and
    `cntlr_interval`, in seconds: `MinHealthCheckInterval` to
    `MaxHealthCheckInterval`, default `DefaultHealthCheckInterval`;
  * `scrub_conf.interval_days`, the days between two scrubs of a group by
    its mirror (`dnv-worker.md` AR16): at most `MaxScrubDays`, zero for no
    scrub; a `CreateClusterRequest` without the message gets
    `DefaultScrubDays`, and one with it keeps its value, zero included;
  * `start_hold_conf.seconds`, how long from an agent's start the worker
    holds its verdict on the agent's objects while the agent answers that
    it is starting (`dnv-worker.md` HL8): at most `MaxStartHoldSeconds`,
    zero for no hold; a `CreateClusterRequest` without the message gets
    `DefaultStartHoldSeconds`, and one with it keeps its value, zero
    included;
  * the list `count`: at most `MaxListCnt`, default `DefaultListCnt`.
* **Geometry rules.** Beyond the bounds above, `CreateCluster` and
  `CreateStoragePool` hold the `bdev_conf` they store to two rules
  (`INVALID_ARGUMENT` otherwise), each refusing up front what the mirror,
  the slice store or the gates would refuse, or mishandle, only once an SP
  with that geometry exists, and then for ever, because an SP's stored
  geometry never changes (Storage pools). `store_conf.cluster_size` is
  strictly below `redund_mirror.region_size`: both are powers of two, so a
  store cluster lies within one region of the mirror, and a data group's
  data size, a whole number of regions, is a whole number of clusters
  (Storage pools). The four `lease_conf` timers keep the timer rule of
  `dataplane.md` DP23 (`common.TimerProblems`), judged only on a conf whose
  four timers are all set. A zero member is unset here as well, so a
  request is judged by a rule between two members only when it sets both;
  every rule is then judged again on the `bdev_conf` the create RPC stores
  — `CreateCluster`'s resolved against the constants, `CreateStoragePool`'s
  merged over `ClusterConf.bdev_conf` and resolved, an inherited stripe
  unit narrowed (Storage pools) — because only that message shows what an
  omitted member becomes, and the message says so. An SP therefore cannot
  inherit a member these rules refuse, even from a cluster whose stored
  conf breaks them. No RPC judges a stored SP's `bdev_conf` against them;
  `CreateClone` holds a source's geometry to a pool's own bounds (Clones).
* **The stripe's product.** `CreateStoragePool` holds a pool's
  `stripe_conf.unit` times its slice count, the slice count after its
  default, to at most `MaxNvmeTcpCmdBytes` (`INVALID_ARGUMENT` otherwise).
  A unit the request names is judged before any read, the message naming
  the product, the bound and the largest unit that fits (`model.FitStripe`
  of the named unit); an inherited unit is narrowed to fit (the stripe
  bullet above) and never refused; and the merged conf is judged again, as
  the guard of what is stored. Reason: the product is one row of the
  volume's stripe, which `dnv_stripe` refuses wider. `CreateClone` holds a
  source's unit times its slice count to the same bound (Clones).
* **A volume's size.** A thin device's `size` is a positive whole number of
  its pool's volume quantum (`common.VolumeQuantum`): the slice count times
  the larger of the stripe unit and the store cluster, over several slices,
  and the store cluster over one slice, which has no stripe, so that each
  slice's lvol is a whole number of stripe units and of clusters
  (`INVALID_ARGUMENT` otherwise, judged in the transaction against the
  pool's stored geometry; Thin devices). A volume with no origin is also at
  most what its pool can ever hold (`model.PoolVolumeCeiling`): the slice
  count times `store_conf.max_data_groups` times the `data_size` of the
  first data group of the pool's first slice (`INVALID_ARGUMENT` otherwise,
  judged in the same transaction; Thin devices).
* `EventThreshold.leg_unhealthy` must be greater than
  `EventThreshold.side_unhealthy` after the defaults above are resolved
  (`INVALID_ARGUMENT` otherwise): the leg repair of Automatic reactions
  fires on the side threshold when the DN itself looks dead and on the leg
  threshold when only the primary's path to the leg is bad, so the leg
  threshold is the longer wait by construction (`dnv-worker.md` AR8).
* `EventThreshold.primary_unhealthy`, after its default is resolved, must
  be at least two of the cluster's `health_check_conf.cntlr_interval`
  (`INVALID_ARGUMENT` otherwise). The rule reads the cluster as well as the
  request, so `CreateStoragePool` judges it against the stored
  `ClusterConf`, on its plain pre-read before the scans and again in its
  STM (Storage pools). The reason: a check round that gets no reply in
  time, or whose reply answers from an observation too old, is a missed
  round that stamps the primary's `err_epoch` (`dnv-worker.md` HL7), and
  the next round, due one interval later, clears it when that round is
  clean (`dnv-worker.md` RW4, RW8), so the epoch of one missed round lives
  about one interval, and the rule leaves
  a second interval of margin before that epoch can fail the primary
  over. Epochs are whole seconds and the next answer can come late, so the
  margin alone can be crossed; the failover therefore also needs two
  unhealthy verdicts in a row from the primary's check rounds
  (`dnv-worker.md` AR10), which one missed round followed by a clean answer
  never gives. The defaults meet
  the rule exactly, `DefaultPrimaryUnhealthy` being two of
  `DefaultHealthCheckInterval`, so an SP on a cluster whose
  `cntlr_interval` is longer than its default must set `primary_unhealthy`
  itself.
* `qos_ratio` must be all zero: a `QosRatio` with `strict` set or a
  non-zero `bytes_per_iops` or `bytes_per_bps` is `INVALID_ARGUMENT`, and
  an absent or all-zero one is stored as sent. Nothing enforces QoS
  (Controller node, common), so a stored non-zero ratio would only mislead
  whoever reads it back. The rule judges the request alone: no reader
  refuses a stored ratio, whatever it holds, since a worker that refused a
  cluster's stored conf would send no syncup to any node or pool of that
  cluster (`dnv-worker.md` RW9).
* `ClusterConf.creation_epoch` is never user input — no request message
  carries it, `CreateCluster` stamps it (Clusters) and no range check
  applies. It is in unix nanoseconds, not the unix seconds of `err_epoch`.
* **Defaults are resolved once, at the create RPC, and the stored conf is
  concrete.** The rungs are `gateway.md` GW11's; an SP's stored conf is
  none of them, being the geometry later RPCs compute with. Where a member
  has no default its proto3 zero stands and keeps meaning
  "unset" (`qos_ratio`, Controller node, common) — but a defaultable member
  is settled on the **write** path and never again: `CreateCluster`
  resolves a `ClusterConf` (Clusters), `CreateStoragePool` an SP's
  `bdev_conf` (Storage pools) and `CreateClone` a clone's `HydrateConf`
  (Clones), and the resolved message is what lands in etcd (`gateway.md`
  GW11 carries this out). Order inside that RPC is load-bearing: the bounds
  above are checked on the **raw** request, where a zero still means "give
  me the default", and only the accepted request is resolved — resolving
  first would make every bound check a tautology.
* A zero read back **out of** etcd is therefore invalid, not "unset".
  Every reader refuses the object rather than substituting (the next
  bullet's exempt message, a `scrub_conf` or `start_hold_conf` zero and a
  `fill_rate_mib_s` zero, which is no cap, aside): the gateway
  with `ABORTED` (UNEXPECTED_ERROR → `ABORTED`), the worker by skipping that
  object's pass (one Error record, nothing sent, retried next round;
  `dnv-worker.md` RW9, RW14 and AR1), an agent by refusing the `Syncup*`
  (Common agent rules). Two reasons, both about geometry rather than
  tidiness: a consumer that forgets to resolve computes with zeros instead
  of failing, and a stored zero pins the geometry to whatever default the
  **reading** binary carries — so changing a constant would re-geometry
  live storage pools and move the bin ladder every capacity key was written
  under (DN bins). There is no compatibility shim, `scrub_conf` and
  `start_hold_conf` aside (next bullet): a cluster whose stored conf holds
  zeros is refused loudly and must be recreated.
* One stored message is deliberately exempt, because it is a policy knob
  rather than geometry — nothing is formatted or addressed with it:
  `EventThreshold` is stored exactly as sent (so an operator reads back
  what they asked for) and resolved member-wise when read (Automatic
  reactions). `scrub_conf` is a policy knob too, but not exempt:
  `CreateCluster` resolves it, an absent one to `DefaultScrubDays` and a
  present one as given, its zero included (`gateway.md` GW11). Its read
  differs as well: its zero, and its absence from a stored conf, is no
  corruption but no scrub, and the stored-conf validator refuses only a
  value above `MaxScrubDays`. `start_hold_conf` is one too, resolved the
  same way, an absent one to `DefaultStartHoldSeconds`. Its zero is no
  hold, while its absence from a stored conf reads as
  `DefaultStartHoldSeconds` (`model.ResolveStartHoldSeconds`); the
  stored-conf validator refuses only a value above `MaxStartHoldSeconds`.

## `service Gateway` — RPC specifications

Each RPC is specified as **Errors**, **Defaults** and **Action**. This is
the API contract; `gateway.md`, Handlers by resource group, carries each
RPC out. Errors common to every RPC, and therefore not repeated:
`INVALID_ARGUMENT` for any violation of Common validation on any supplied
field; `ABORTED` per UNEXPECTED_ERROR → `ABORTED`; `ABORTED` "stale
revision" whenever the request **carries** a `DnRev`, `CnRev` or `SpRev`
token whose revision mismatches the stored one — omitting the token
message skips that check entirely (Revision keys and the sync fan-out;
`gateway.md` GW6); and, in every RPC that takes new ids — `GrowSlice` and
every create but `CreateCluster` — `FAILED_PRECONDITION` when a `next_id`
it draws from has fewer ids left than it takes (Globals: id allocation +
shard buckets).
`cluster_name` defaults to `DefaultClusterName` for
every RPC that takes one. Every RPC except `CreateCluster`,
`ListClusters` and `ListWorkers` starts by reading the `ClusterConf` of its
`cluster_name`
(`NOT_FOUND` if absent) — not only as an existence check, but because the
`cluster_id` derived from its `creation_epoch` (cluster_id derivation) is
the prefix of every other key the RPC touches. An RPC that names an SP then
also resolves the `SpConf` of its `sp_name` (`NOT_FOUND` if absent). Both
checks are implied below, and both live inside the RPC's STM, except in
the RPCs that make the `ClusterConf` read in a planning snapshot
instead (STM discipline; `gateway.md` GW5). In every mutating SP RPC
except `DeleteStoragePool` the deciding transaction refuses an SP whose
`SpConf.deleting` is true with `FAILED_PRECONDITION`, so nothing such an
RPC writes lands on a deleting SP; which other answers a request can meet
first is `gateway.md` GW6's order. `DeleteStoragePool` is the one RPC that
sets the flag (Storage pools), the sp worker's drain is what acts on it
(`dnv-worker.md`, The sp drain), and the latch is one-way (`dnv-worker.md`
SPD5). The group RPCs — `InspectGroup`, `ForceStartGroup`,
`ConfirmLegWipe` and `UpdateGroupOperatorInCharge` — are specified with the
repairs (Repairs).

### Clusters

**CreateCluster** — the only RPC that computes `cluster_id` without
reading `ClusterConf` first, because it is the RPC that mints
`creation_epoch`.
Errors: `ALREADY_EXISTS` if the `ClusterConf` of `cluster_name` exists or
any of the `DnGlobal`, `CnGlobal` and `SpGlobal` of the `cluster_id`
exists (the hash-collision guard), checked inside the STM;
`INVALID_ARGUMENT` when `dn_bin_conf`'s shifts are set to anything that is
not a ladder (DN bins — all four zero asks for the default and is
accepted), when `dn_bin_conf.extent_size` is not a power of two within its
bounds, when a member of `bdev_conf` is outside its bounds, when the
resolved `bdev_conf` breaks a geometry rule of Common validation (a member
the request omitted is judged as its default, and the message says the
defaults were filled in), when `scrub_conf.interval_days` or
`start_hold_conf.seconds` is above its bound, or when `qos_ratio` is not
all zero (Common validation).
Defaults: the defaults of Common validation for every `ClusterConf`
member, applied **here** and stored concrete — `ClusterConf` is
write-once, so this is the only chance its members ever get to be
resolved (Common validation; `gateway.md` GW11). The stored stripe unit is
the largest a pool that names none takes: such a pool takes it narrowed to
its slice count (Common validation). `creation_epoch` is
**not** a request field: the gateway stamps it, the wall clock in
nanoseconds, once, immediately before entering the STM, and derives
`cluster_id` from it (cluster_id derivation). Internal STM retries of that
one attempt reuse the stamped epoch, so they stay idempotent; a client
that retries after a failed `CreateCluster` stamps a new epoch and thus
targets a different `cluster_id` — which is why the collision guard is
re-evaluated inside every attempt's STM.
Action: bound-check the raw request (Common validation), then resolve it —
in that order, or the bounds check nothing — and build the message to store
once, outside the STM, like the epoch above. The resolved `bdev_conf` is
judged by the geometry rules once more before it is stored, since a member
the request omitted meets them only as its default. One STM creates
`ClusterConf` (the **resolved** members plus the stamped `creation_epoch`),
and `DnGlobal`, `CnGlobal` and `SpGlobal`, each at its first `next_id` with
every `shard_bucket` entry zero (Globals: id allocation + shard buckets).
Reply `cluster_id`. Nothing downstream resolves again, save the start hold
of a conf whose `start_hold_conf` is absent, which reads as
`DefaultStartHoldSeconds` (`model.ResolveStartHoldSeconds`): a zero read
back out of this key is corruption and is refused, not substituted, save a
`scrub_conf` zero, which means no scrub, and a `start_hold_conf` zero,
which means no start hold (Common validation).
`ClusterConf` is **write-once**: `qos_ratio`, `bdev_conf`, `dn_bin_conf`,
`alloc_conf`, `health_check_conf`, `scrub_conf` and `start_hold_conf`
can only be set here — no RPC updates
a `ClusterConf`, deliberately; changing them means creating a new
cluster. (`bdev_conf` defaults can still be overridden per SP at
`CreateStoragePool`, Storage pools.)

**DeleteCluster** —
Errors: `NOT_FOUND` cluster; `FAILED_PRECONDITION` while any DN, CN or SP
still exists, checked as a nonzero `shard_bucket` sum on `DnGlobal`,
`CnGlobal` or `SpGlobal` (the live count of Globals: id allocation + shard
buckets — an STM cannot range the `dn_conf`, `cn_conf` and `sp_conf`
prefixes).
Action: one STM reads `ClusterConf` for `creation_epoch`, derives
`cluster_id` (cluster_id derivation), runs the checks above, then deletes
`ClusterConf`, `DnGlobal`, `CnGlobal` and `SpGlobal`. Reply the deleted
`cluster_id` — a later `CreateCluster` with the same name reports a
different one.

**GetCluster** — Errors: `NOT_FOUND` cluster; `ABORTED` if a global key is
missing.
Action: one STM reads `ClusterConf` (name-keyed), derives `cluster_id` from
its `creation_epoch` (cluster_id derivation), then reads the three
`cluster_id`-keyed globals. The reply carries `cluster_name`, `cluster_id`
and the four messages; `creation_epoch` is visible inside the returned
`ClusterConf`.

**ListClusters** — Errors: `INVALID_ARGUMENT` on a bad `count` or token.
Defaults: a zero `count` takes `DefaultListCnt`; the token is empty.
Action: no STM; range the `cluster_conf` prefix and return up to `count`
cluster names plus the next token (page_token; `gateway.md` GW10). This is
the one paged list that needs no `cluster_id`, because `ClusterConf` is the
only name-keyed message; `GetCluster` turns a listed name into its
`cluster_id`. `ListWorkers`, which is not paged, needs none either: it
reads no cluster at all (Worker registry).

**AdvanceClusterIds** — the id step of etcd backup and restore: it moves
every id counter of the cluster (Globals: id allocation + shard buckets)
far forward, so that no id the cluster handed out after a backup is handed
out again once that backup is restored, as long as no counter handed out
more ids after the backup than the step moves it by. `IdStepStride` is far
more ids than a cluster hands out between a backup and its restore. On a
cluster that was not restored it only skips ids. It carries no token.
Errors: `NOT_FOUND` cluster; `ABORTED` if a global key is missing;
`FAILED_PRECONDITION` when a `next_id` cannot move by `IdStepStride`
without wrapping, the message naming the counter.
Action: one STM reads `ClusterConf`, derives `cluster_id`, and moves the
`next_id` of `DnGlobal`, `CnGlobal` and `SpGlobal` by `IdStepStride`. Then
a keys-only range of the cluster's `sp_conf` prefix, outside any STM,
lists its pools, and one STM per pool moves the pool's `next_id` by
`IdStepStride`; a pool deleted since the range is skipped, and a pool
being deleted moves like any other. A counter that holds zero moves from
its first value. The globals move first, so that a pool created while the
step runs draws an `sp_id` above every old one and needs no step of its
own. One transaction per pool keeps every transaction small whatever the
pool count: one transaction over every pool of a cluster of
`MaxSpCntPerCluster` pools would pass `EtcdMaxTxnOps` (Cardinality
limits). No revision moves, since no agent reads a counter (Revision keys
and the sync fan-out). A call that fails part-way leaves what it moved
moved and is run again, which moves every counter once more. Reply the
`cluster_id` and the number of pools moved.

**GetClusterCapacity** — the capacity read: what a cluster can still place
for pools of one shape, and the records that answer is computed from; the
one answer for capacity, which the layer above reads (`csi.md` CSI11).
Errors: `INVALID_ARGUMENT` for a shape no `CreateStoragePool` takes — a
`leg_cnt` above `MaxLegCntPerGrp`, a `cntlr_cnt` above
`MaxCntlrCntPerSp`, a `slice_cnt` above `MaxSliceCntPerSp`, a
`max_data_groups` above `MaxMaxDataGroups` — judged before any read;
`NOT_FOUND` cluster; `ABORTED` for a stored conf its validator refuses
(Common validation) and for a missing `SpGlobal`.
Defaults: a zero `leg_cnt` takes the legs of the cluster's stored
`bdev_conf`, a zero `cntlr_cnt` `DefaultCntlrCntPerSp`, a zero
`slice_cnt` `DefaultSliceCntPerSp` and a zero `max_data_groups` the
`max_data_groups` of the cluster's stored `bdev_conf`, as
`CreateStoragePool` takes them. `max_data_groups` is the most data groups
a slice of the pools asked about may hold; it sizes the metadata group
that goes with each first data group, and the answer echoes the value it
used.
Action: no STM. A plain `ClusterConf` read derives `cluster_id` and the
stored conf is judged, since the answer counts disk nodes by its bin ladder,
turns extents into bytes by its extent size and sizes a pool's groups by
its `bdev_conf`; a plain `SpGlobal` read gives the pool count, the sum of
its shard buckets, pools being deleted included; then two plain ranges,
the cluster's `dn_conf` prefix and its `cn_conf` prefix, run outside any
STM, as the paged lists' ranges do (page_token): a transaction cannot
range, and the reply is a figure, not an invariant, so the reads may
straddle a write, and a node created or deleted between them is a change
such a read is allowed to straddle. The reply carries `cluster_name`
defaulted, the cluster's `extent_size`, one entry per node keyed by
`addr_port` — for a disk node its `location`, `disabled`, `err_epoch`,
`total_ext_cnt`, `free_ext_cnt` and the count of its side pointers; for a
controller node the same with the count of its cntlr pointers — and the
space answer for the shape, computed from those records
(`model.ClusterSpaceOf`):

* the counts as resolved, `max_data_groups` among them, and the pool
  count;
* raw, charged and free bytes of each kind of node: raw is every record's
  `total_ext_cnt`, charged its `total_ext_cnt` less its `free_ext_cnt`, and
  free the `free_ext_cnt` of the nodes a scan can offer, those that hold a
  capacity key (Capacity index keys), each times `extent_size`; what the
  other nodes hold free is raw less charged less free;
* the limit the cluster reaches first, judged in this order: the pool
  ceiling, `MaxSpCntPerCluster` pools; fewer controller nodes that count
  than the cntlr count; fewer disk nodes that count than the pool's legs,
  the leg count times twice the slice count; disk nodes in too few
  locations, where a location gives a pool at most one leg of each group,
  so at most its counting disk nodes or the pool's group count, whichever
  is fewer, and the locations together give fewer than the pool's legs;
  then whichever holds less, disk space or the controller nodes' budgets,
  disk space on a tie, or, when no pool of the shape fits, the side that
  has no room;
* the placeable bytes, zero when a count limit is reached or when the
  largest first data group below is zero, so that no pool of the shape
  fits, the limit then naming the side whose bound is zero: the group
  space, one copy, that pools of the shape can still place, the smaller of
  two shares. On the disk side a location holds at most one leg of each
  group, so a group space of X takes at most X of a location's free
  extents and takes X from each of legs locations: the share is the
  largest X whose locations' free extents, each capped at X, sum to at
  least legs times X. On the controller side each cntlr of a pool sits on
  a controller node of its own, charged the pool's whole footprint: the
  same share over the controller nodes' free extents, with the cntlr count
  in place of the legs;
* the largest first data group, in extents, zero when a count limit is
  reached: the smaller of two bounds, each the largest data group size
  whose slice geometry (`model.SliceGeometryOf`, with the cluster's stored
  `bdev_conf` as the pool's, its `max_data_groups` the resolved one)
  fits, searched from the smallest data group
  that holds data; a slice's metadata group grows with that size. On the
  disk side, every group of the pool at that size, the data group and the
  metadata group, must fit the disk nodes with that many free extents that
  pass the location count above; on the controller side, the controller
  node that would carry the last cntlr, the cntlr-count-th fullest, must
  hold the footprint, the slice count times the data group and its
  metadata group. With every disk node in a location of its own this is
  the worst case over the gateway's draws, where the earlier groups take
  the fullest disk nodes (Per-operation allocation); where a location
  holds several disk nodes, a draw can still leave a data group short of
  locations, the create is refused, and a repeat can build it.

The answer is an estimate, as its records are: `free_ext_cnt` is the
ledger's count, which moves only with the node's pointers (Per-operation
allocation), so a side charged but not yet provisioned, a repair's or a
migration's new leg and a side awaiting its drain step all count as used;
the shares treat free space as divisible, while a group takes whole
extents on one disk node per leg, and every leg of a pool takes a disk
node of its own, so where a few disk nodes hold most of the free space,
pools of small groups use the disk nodes up before the space and place
less than the share; a pool whose `max_data_groups` differs from the one
the answer was asked for, or that names its own metadata ratio, gets a
metadata group of another size than the answer counts; and a cntlr charges
its controller node the pool's footprint,
so a cluster's room is bounded by its controller nodes' budgets (Size →
extents) as well as by its disk nodes. The read ranges and decodes every
node record of the cluster and replies an entry per node, and at the debug
log level the etcd door logs each record it decodes (`log.md`, etcd), so
on a cluster at the node ceilings this is a heavy read meant for an
occasional poll, not a hot path.

**GetClusterStatus** — the status read: what is wrong in a cluster, a page
of pools at a time, computed at the read from etcd and the latest reports
of the pools' primaries and of their enabled standbys with no health
epoch. It stores nothing and writes nothing; a pool's detail is the
inspects'. Every row is judged from typed fields of the records, of the
primary's report and of the standbys' reports (`standbyRows`;
`dnv-worker.md` AR5); no status text is parsed.
Errors: `INVALID_ARGUMENT` on a bad `count` or token, before the cluster
read; `NOT_FOUND` cluster; `ABORTED` for a failed read of the cluster's
conf, of the page's range or of the first page's cluster rows, and for a
stored cluster conf the readers refuse (Common validation). An agent that
does not answer, a pool whose records do not load and every other fault
the read meets in a pool is a row, never the call's error.
Defaults: a zero `count` takes `DefaultListCnt`; the token is empty.
Action: no STM. A plain `ClusterConf` read derives `cluster_id`, and the
page is a page of the cluster's pools as `ListStoragePools` pages them
(page_token). The first page, the one asked with no token, also carries
the cluster rows: a worker role with no registration, which leaves the
role's work undone in every cluster; a registration whose epoch trails the
gateway's clock by more than twice `DefaultVoteWorkerInterval`, a hint
only, since the epoch is its writer's clock and the gateway knows no
worker's own interval (Worker registry); a node whose health epoch is set;
a node whose revision key is absent, which no worker drives; and a node
record that does not decode. Each pool of the page is loaded as the sp
worker loads it, in a snapshot of its own (`dnv-worker.md` MD3), and its
primary's latest report, and each enabled standby's with no health epoch,
are read with one `GetCntlrInfo` each, at once; no other standby and no
side is called, so their trouble shows by their health epochs, and their
inspects give the rest. A pool's rows are:

* a lost record: a key the pool's lists name that etcd does not hold, a
  node record a side or a cntlr names, or the pool's revision key, absent,
  each of which leaves the pool undriven or waiting for an operator — the
  revision key's row says that no step the pool's other rows name runs
  until the key is back, since no worker drives the pool and the gateway's
  pool writes read the key first and refuse without it (`gateway.md`
  GW6); and
  the pool's id-to-name record (Key table) absent or naming another pool,
  without which the worker's write of a cntlr's health epoch cannot
  rewrite the pool's discovery entries;
* the report, status `RES_STATUS_UNKNOWN`: no primary; the primary's node
  record absent; its agent did not answer, holds no state of the cntlr, is
  starting, or answers a code other than OK and leftover; it holds no
  observation of the cntlr yet; its observation is older than
  `ObsMaxAgeIntervals` times the cluster's `cntlr_interval`, which says
  either that no check round asks the primary for a read or that the
  agent's read of the cntlr does not end, which the worker counts as a
  missed round, so the cntlr's health epoch shows beside it
  (`dnv-worker.md` HL7); or its report is of a revision older than the
  pool's while its health epoch is set, which is either a syncup still on
  its way or one its agent refuses or fails, as one whose store refuses its
  saves does (`dnv-worker.md` HL9): an info read answers from the agent's
  last observation, made before a syncup in flight and kept past a refused
  one, so the read cannot tell the two apart, and the worker's log names
  which. The rows of an old or behind report are still listed. An answer
  with no report reads unknown, never healthy;
* the pool as a whole: being deleted, which is its one row, with no agent
  call; a stored `bdev_conf` the readers refuse, which stops the worker's
  pass of the pool (`dnv-worker.md` AR1); a level above read-write, whose
  row adds, from `SP_LEVEL_NO_STORE` up, that the worker runs no reaction
  for the pool (`dnv-worker.md` AR3); a disabled primary, whose row adds
  that no failover follows while none of its cntlrs is enabled, or while
  the pool's level is `SP_LEVEL_NO_STORE` or above;
* a slice's store, from the typed store fields of the primary's report:
  one with no free cluster, a write to which that needs a new cluster waits
  for a grow for the pool's gate hold, then fails with Capacity Exceeded,
  and one whose metadata pages in use reach
  `MdPagesWarnPct` of its total, whatever its grow, since a store's
  metadata region does not grow;
* a grow of a slice past its mark that the worker cannot run, by the
  checks of the sp worker's grow in their order (`dnv-worker.md` AR6): a
  pending grow, a data grow the pool's volumes do not need and a grow the
  disk nodes have room for are not listed; a slice at its pool's
  `max_data_groups`, a slice with no data group, a controller node short
  of budget and no disk node with room are;
* a grow that waits: the newest grown data group of a slice has a leg
  whose side is not `provisioned`, and its `grow_epoch` lies more than the
  pool's `side_unhealthy` before the read, whatever the pool's use; the
  row names the group and WithdrawGrow. It reads etcd alone, so a pool
  with no report lists it too; a group with no `grow_epoch`, made by a
  pool's create, is not timed, and a pool at `SP_LEVEL_NO_STORE` or above,
  where WithdrawGrow refuses, lists none;
* a health epoch of a cntlr;
* a standby the failover passes over for what it reaches, kind
  `STATUS_KIND_STANDBY` (`dnv-worker.md` AR5): one row per group every leg
  of which its latest report lists unreached
  (`CntlrInfo.unreached_leg_id_list`), and, of the standbys that reach a
  leg of every group or, where none does, of all, one row for each whose
  report lists more unreached legs than another's, with both counts; a
  standby whose call failed, whose reply carries no report, answers unknown
  object or starting, or whose report says its sweep left a stack gives
  none. One report stands for the two the worker needs, and the controller
  nodes' health epochs and the standbys' refusals are not read, so a row
  can name a standby the failover would still choose;
* one row per leg, the legs of the slices'
  groups and the new legs of the repairs and the migrations, that merges
  what is wrong with it: its health epoch, its side's, its report row that
  reads `RES_STATUS_ERROR` or carries `RES_REASON_LINEAGE_HELD`, whose
  text names the forced-start record the primary holds the leg by
  (`CntlrInfo.held_leg_list`) and `ConfirmLegWipe`, and its slot of the
  group's mirror when the mirror holds it out or failing, with the
  failure's reason;
* a group whose mirror row reads `RES_STATUS_ERROR`, or whose start waits
  for a leg of the group's last forced start
  (`RES_REASON_BELOW_FORCED_TERM`); a running mirror that is not whole,
  unless every leg of its list the mirror does not hold healthy has a row
  of its own; a running mirror whose fill stopped for want of a readable
  source (`fill_stop`) while the leg it filled, one the group still fills,
  waits on that stop; a mirror whose scrub found mismatching regions
  between its legs, which a scrub repairs none of; the operator in charge
  of a group (Repairs); and a forced-start mark that stands, which does not
  act while it is behind the pool's term, and whose clear, a step of the
  worker's pass (`dnv-worker.md` AR13), waits while the worker runs no pass
  for the pool;
* an open repair, with its stage, what the primary's report says of the
  replace (`CntlrInfo.RepairInfo`: begun, whole, refused) and what it
  waits for, and who acts next: for a created one, the primary, then the
  worker's stage move (`dnv-worker.md` AR11), a step of the worker's pass,
  which waits while the worker runs no pass for the pool; for one whose
  abort is asked, the primary failing the new leg while it fills; for a
  started one whose replace is whole or an aborted one, the worker's drive
  step for a repair of the worker's in a pool whose reactions run, and
  otherwise the operator's finish or cancel — for an operator's repair,
  and for a worker's in a pool at a level that stops reactions or one
  whose pass the worker refuses (`dnv-worker.md` AR1, AR3, MD3) — save in
  a pool whose revision key is absent, which leaves the pool no worker and
  which the gateway's cancel and finish read first and refuse without
  (`gateway.md` GW6), so there a started or an aborted repair waits for
  the key;
* a migration that waits: a whole one, for its finish (in a pool whose
  revision key is absent, for the key, which the gateway's finish reads
  first and refuses without); an aborted one, which the worker's pass
  deletes, or a cancel; one whose cancel is asked, while the primary
  fails the new leg that still fills; and a copying one whose new leg the
  running mirror holds out or failing, or whose group the primary reports
  no mirror of — a copy that runs is not listed;
* a clone being deleted, its one row standing for its teardown: the read
  lists none of the primary's rows of its source, its drain runs ahead of
  the pass's gates (`dnv-worker.md` CLD7), and its text says when the drain
  waits for the primary to detach its volume, with the source row's details
  (`dnv-worker.md` CLD14); a clone the primary does not start, whose source
  row reads `RES_STATUS_ERROR` with `RES_REASON_CLONE_REFUSED`; a clone that
  waits for its source, whose source row carries
  `RES_REASON_SOURCE_FAULT`; and a clone whose copy serves while its source
  has a fault (`CntlrInfo.CloneInfo.degraded`);
* a report row that reads `RES_STATUS_ERROR` and that no row above shows:
  a slice's concat or store, a volume's lvol or stripe, a gate, a
  namespace, a subsystem, a transfer's gate, subsystem or namespace, a
  clone's source, and a leg or a group the pool's records do not hold; a
  subsystem's or a transfer's subsystem row that reads
  `RES_STATUS_PENDING`, which a host taken off its list gives while its
  controllers remain on the node or while its removal waits for the
  subsystem's gates to go idle, the hosts left on the list served as
  usual, or, with `RES_REASON_SHARED_NQN` and a text of its own, a
  subsystem whose NQN a cntlr of another pool on the node names too
  (Subsystems, namespaces).

A pool's rows are ordered by what they say — lost records, the report,
the pool, its slice stores' space, their error rows and grows, its cntlrs'
health and standbys, its legs, its groups, its repairs, migrations and
clones, its other report rows — so that a leg's row comes before every
group's, and a node's fault shows by the legs it holds before the groups they touch; then oldest
first. At most
`MaxStatusRowPerSp` rows of a pool are listed, then one row that counts the
rest. A row carries its pool, its kind, its object in words and as ids and
names, the status of the report row it shows, its reason, its text cut to
the row text cap (Live-state reporting) and its age where a time records
it: a report row's by the node's clock, a health epoch's and a
registration's by the gateway's, and a waiting grow's from its group's
`grow_epoch`, by the clock of the gateway or the worker that grew it. No
record holds the time of a repair, a migration, a clone, a lost record or
a refused grow, so such a row carries an age only where it shows a report
row. The reply carries the defaulted name, the rows, the token, the count
of pools read and the gateway's clock at the read. The read bounds its
agent calls per request (`gateway.md` GW20): a node that does not answer
costs one agent budget per read, and under a client's deadline a page ends
early rather than answering nothing: a pool whose work the read's own
deadline cut is left for the next page, the token going before it, save
the page's first, which is kept, so that a page always moves on; there
each read the deadline cut, and no other, says the read's time ran out. A
healthy cluster at rest lists nothing; a change in flight lists itself
while it runs: a pool just made, or a cntlr just made its primary, whose
agent holds no state or observation of it yet, a primary just disabled
until the role moves, a migration that waits for its finish, an open
repair, and a pool or a clone being deleted until its drain ends. A
standby just made lists nothing, as a standby whose agent holds no state
of it gives no row. Reason: computed at the read, with no status key,
nothing can go stale and no write path gains a write; it lists what an
operator acts on; and the cap keeps a page within `GrpcMaxMsgSize` (Known
limits).

### Worker registry

**ListWorkers** — the operator's read of the worker registry (`WorkerReg`,
Key table): the registrations of the `dnv-worker` processes, role by role
(Workers). It takes no `cluster_name` and resolves no cluster, because the
registry belongs to the workers, not to a cluster; it carries no token and
takes no page arguments.
Errors: only the common ones; a failed range is `ABORTED`.
Action: no STM. One plain range of the whole registry, every role at once,
as the paged lists range (page_token): a transaction cannot range, and the
reply is a snapshot of the keys, not an invariant. The reply carries each
of the three roles, a role with no registration as an empty one, so an
empty role shows; under each role, every registration keyed by its seed,
with its `WorkerReg` as stored. The `epoch` is the unix seconds its worker
wrote at its last put, by that worker's clock: informational, never a
liveness verdict (`dnv-worker.md` VW4). A key the registry's key format
refuses — a role outside the three, an empty seed, a field too many or too
few — is skipped: no dnv component writes one, and the vote layer, which
parses the registry's keys the same way, skips it too. A value that does
not decode as `WorkerReg` is listed with an empty one, whose epoch is zero:
the vote layer counts every key its scan finds, whatever the value holds
(`dnv-worker.md` VW3), so such a key keeps its worker in every observer's
view and the listing shows it. Not paged: the registry holds one key per
worker incarnation (seed) and role.
The listing is not any worker's effective membership and says nothing of
which worker owns which shard. Membership is each worker's own view, into
which a change is committed only after it has held for a grace window
(Membership and shard ownership; `dnv-worker.md` VW5, VW6), so the listing
can differ from it either way: a worker that has just registered is listed
before any peer counts it a member, and a worker that died stays listed,
with the last epoch it wrote, until a peer commits it dead and deletes its
key (`dnv-worker.md` VW6). A worker that shuts down or fences deletes its own
keys, best effort (`dnv-worker.md` CM5, VW8), and a fenced worker comes
back under a new seed, so one process can be listed under two seeds until
its old key is gone. A live worker's epoch moves at every vote interval and
a dead one's stops, so comparing the epochs hints at a dead worker's key;
it decides nothing, since each epoch is its writer's clock.

### Disk nodes

**CreateDiskNode** —
Errors: `NOT_FOUND` cluster; `ALREADY_EXISTS` `dn_conf` key;
`RESOURCE_EXHAUSTED` when the `DnGlobal` `shard_bucket` sum is at or above
`MaxDnCntPerCluster`; `INVALID_ARGUMENT` if `nvme_tr_conf` is empty or has
a member left blank (Common validation), or if the reported disk size
yields a `total_ext_cnt` below one, a disk of fewer than two extents, one
for its store's metadata and one for a side (Size → extents);
`FAILED_PRECONDITION` when the request names no `location` and the host
name `GetDnSize` reports is no valid `location` — empty, as from a failed
read, too long, or outside the name rule of Common validation, as the
kernel's `(none)` of a machine never named — the message saying to pass a
`location`; `ABORTED` if the `DnGlobal` is missing or `GetDnSize` fails.
Defaults: `location` is the host name of the node's machine, as
`GetDnSize` reports it (`dnagent.md` SH34), so the disk nodes of one
machine are one failure domain unless the operator names another; `disabled`
as sent. Reason: a machine is the unit that fails as a whole, and every dn
agent of one machine reports its name. A name that is no valid `location`
refuses the create rather than fall back to the `addr_port`, which would
give each agent a failure domain of its own in silence. The name is read
at the create alone: a node keeps its `location` when its machine is
renamed, so a machine renamed between two creates puts its nodes in two
locations, and an agent in a container with a host name of its own
reports that name. Two machines that report one name are one location: a
new group still never has two legs in it, but a repair's new leg, a
migration's new leg and a pool create's first preference find no other
location sooner, and their second tier can then place a leg on the
machine of the group's other leg or of the primary (Per-operation
allocation; Known limits). So every machine needs a host name of its own.
No RPC changes a node's `location` after creation, so a `location` read
outside a transaction never goes stale — the premise of the location reads
of Per-operation allocation.
Action: (pre-STM) call `DiskNodeAgent.GetDnSize` at `addr_port` with a
zero `dn_id` (the id is only for logging; the agent does not need it) and,
for a request with no `location`, take the reported host name as the
`location` or refuse the create (Defaults). One STM then: refuse an
existing `dn_conf` key; compute `total_ext_cnt` (Size → extents) from the
`extent_size` of the `ClusterConf` it reads, refusing a count below one;
allocate `dn_id` and `shard_code` from `DnGlobal` (Globals: id allocation +
shard buckets);
write the `DnConf` (`disabled`, a zero `err_epoch`, `nvme_tr_conf`,
`location`, an empty `side_ptr_list`, `total_ext_cnt`, `free_ext_cnt`
equal to `total_ext_cnt`, `formatted` false, and the reported host name as
`host_name`, never changed, empty when the agent's read failed and for
`localhost`, `localhost.localdomain` and `(none)`); write the `DnRev` key
with the first revision and `addr_port` set to the node's endpoint — its
appearance makes the owning dn worker start syncing and health-checking
the node; update `DnGlobal`. No `DnCapacity` key is written: the node is
not allocatable before its `formatted` mark (Capacity index keys). Its
first syncups carry the mark unset, which lets its agent create the store
on a disk that holds none; once the agent reports its store, the dn role
sets the mark (`model.SetDnFormatted`), writes the capacity key and bumps
the `DnRev` in that transaction (dn / cn roles), and from then on the agent
never creates a store over one that does not load. Reply `dn_id`. Later
changes to `disabled` go through `UpdateDiskNodeDisabled` below (and
`UpdateControllerNodeDisabled` for CNs, Controller nodes).

**DeleteDiskNode** —
Errors: `NOT_FOUND` cluster or dn; `FAILED_PRECONDITION` while
`side_ptr_list` is not empty, with `force` too (move the legs off by a
migration or a repair, or delete the owning SPs first); `FAILED_PRECONDITION`,
without `force`, while the node's agent does not prove the node clean
(below); `ABORTED` for a missing `DnGlobal`, a stale `DnRev` token, or,
without `force`, a node that changed during the proof.
Action: without `force`, a planning snapshot makes every check of the
deciding STM first, so a refusal about the request or the store comes
before any agent call; then, outside any STM, one `GetDnInfo` asks the
node's agent for its latest observation of the node, which proves the node
clean only when its code is zero, an observation exists, its revision is
the node's stored `DnRev` revision, and its disk counts are present and
show every extent of its store free. The code alone proves no empty store:
while the node's store is one the agent's converge did not accept, the
sweep removes no side lvol and names none (`dnagent.md` DN30), and counts
are sent only beside a store row that reads OK, so a node whose store is
not accepted never reads clean; a side is a thick lvol, so a store with
fewer free clusters than its total still holds one. A revision below the
stored one is a desired state the agent has not applied, so the sweep that
empties the node may not have run; one
above it is an agent that holds a newer state than etcd, as after an etcd
restore. An agent that does not answer proves nothing. The refusal passes
the agent's code and details on, the details cut to the row text cap
(Live-state reporting), and names `force`. Then the deciding STM makes the
checks again and requires the cluster id, the `dn_id` and the `DnRev`
revision the planning snapshot read, whatever the token: a token-less
delete would otherwise take a node whose state moved during the call, or
one deleted and created again at the address, for the one the agent
proved. With `force`, one STM and no agent call: the node goes with what
its agent still holds. The STM reads the `DnConf` (for the `dn_id` and
`shard_code` the id-keyed `DnRev` key is built from), deletes the `DnRev`
(the worker stops the node's syncups and check rounds and sends no last
syncup, `dnv-worker.md` SW3), the `DnConf` and the `DnCapacity` key if
present (Capacity index keys), and decrements the node's `shard_bucket`
entry of `DnGlobal`. Reply `dn_id`. Reason for the proof: a node deleted
before its agent has swept keeps every lvol and export the sweep had not
removed, with no worker left to send the syncup that removes them. The
agent keeps the node's request in its local store and converges it again
at every start: after a clean delete that is the empty store and its
listener; after a forced one, everything the stored request still names,
exports included, over extents the cluster counts as free. And the disk's
store still carries the node's name, which holds its `dn_id`
(`dataplane.md` DP21), so an agent given the disk under any new node id
finds a store of another name, which it reports as an error and never
formats over. To add the disk again, its old store and the dn agent's
files of its local store (the dn kinds, `dnagent.md` SH6) go first, never
the files of a cn agent that shares the folder; then the agent starts and
the node is created (etcd backup and restore).

**GetDiskNode** — Errors: `NOT_FOUND`; `ABORTED` if the `DnRev` that must
exist is missing.
Action: one STM reads the `DnConf` (by `addr_port`) and then the `DnRev`
(by the `dn_id` and `shard_code` just read) into the reply — the request
names the node by `addr_port`, so the `DnConf` must be read first.

**ListDiskNodes** — like `ListClusters` (page_token), but over the
`dn_conf` prefix of the `cluster_id`, returning the `addr_port` suffixes.
Like every non-cluster list it first reads the `ClusterConf` (`NOT_FOUND`
if absent) to derive the `cluster_id` in that prefix; the range itself
uses no STM (`gateway.md` GW5, GW10).

**UpdateDiskNodeDisabled** —
Errors: `NOT_FOUND` cluster or dn; `ABORTED` for a stale `DnRev` token.
Action: one STM reads the `DnConf`, checks the token (`gateway.md` GW6),
sets `DnConf.disabled` to the request's `disabled` and maintains the
`DnCapacity` key (Capacity index keys): disabling deletes the key if
present, enabling recreates it iff the node is otherwise allocatable.
Idempotent. `disabled` only gates control-plane scheduling (Capacity index
keys), so — like `err_epoch` and capacity-key maintenance (Revision keys
and the sync fan-out) — it bumps no revision and reaches no agent; sides
already hosted by the node keep running. Reply `dn_id`.

**InspectDiskNode** — Errors: `NOT_FOUND`; `ABORTED` if the agent call
fails.
Action: read the `DnConf` in an STM for the ids, which address the agent
request and the log line; then, outside the STM, call
`DiskNodeAgent.GetDnInfo`, which answers from the agent's latest
observation of the node (Live-state reporting) and, asked by this call
alone, reads the disk's counters at the call (`BdevIoStat`), and return
its `revision`, `DnInfo`, stamp and those counters; an agent still starting
answers with no observation (`dnagent.md` SH33), so the reply then
carries a zero revision, no `DnInfo` and a stamp with no observation
time. The reply's `applied_revision`
is that `revision`, the revision of the request the agent held for the
node while the converge or read that made the observation ran, so a caller
can diff it against the desired revision
`GetDiskNode` returns in its `DnRev`. It can trail the last `SyncupDn`
the agent accepted, as it does while that syncup's converge runs.
`obs_stamp` is the agent's stamp, passed through, and `obs_age` is the
observation's age when the agent answered: the stamp's answer time less
its observation time, both by the node's clock, so no clock difference
between the gateway's host and the node enters it; a negative difference,
which a node clock that steps back gives, reads as zero. `obs_age` is
unset when the stamp carries no observation time, since a zero would read
as a fresh observation.

### Controller nodes

The mirror images of Disk nodes against `CnConf`, `CnCapacity`, `CnRev`
and `CnGlobal`, with these differences:

* **CreateControllerNode** calls `ControllerNodeAgent.GetCnSize` (with a
  zero `cn_id`) and maps the reply to `total_ext_cnt` per Size → extents —
  a zero takes `DefaultCnCap`, the largest budget, a larger size is clamped
  to `MaxCnCap`, and a non-zero size below `MinCnCap` is treated like a
  zero. It writes the `CnCapacity` key at once when the node is
  allocatable: a controller node has no store to wait for.
  `RESOURCE_EXHAUSTED` at `MaxCnCntPerCluster`. Its `location` default is
  the host name `GetCnSize` reports, with the refusal and the reasons of
  `CreateDiskNode`, so a machine's controller node shares the location of
  its disk nodes unless the operator names others.
* **DeleteControllerNode**: `FAILED_PRECONDITION` while `cntlr_ptr_list`
  is not empty, with `force` too; the message names the way off, a new
  cntlr on another controller node (`CreateCntlr`, then the old one
  disabled and `DeleteCntlr` run, with the dnvctl commands), or the delete
  of the pool. Without `force` it proves the node clean
  as `DeleteDiskNode` does, through `GetCnInfo` and with no counts to read,
  since a controller node holds no disk: a zero code, an observation and
  the node's stored `CnRev` revision; the deciding STM requires the
  cluster id, the `cn_id` and the revision the planning snapshot read.
  With `force` it asks no agent. Either way the agent keeps the node's
  request in its local store.
* **CheckControllerNodeRestore** is the restore check (etcd backup and
  restore): a read that compares the desired state the agent at
  `addr_port` holds with the restored state, cntlr by cntlr. Errors:
  `NOT_FOUND` cluster; `FAILED_PRECONDITION` when the agent does not
  answer, answers that it starts, or answers a code other than zero and
  `ReplyCodeUnknownObject`; `ABORTED` for a restored node with no `CnRev`
  and for a failure of etcd. No token, no write, no revision. Action: one
  snapshot resolves the cluster and reads the restored `CnConf` at
  `addr_port` with its `CnRev`, both absent for a node added after the
  backup, whose agent is asked all the same; then, outside any STM, one
  `GetCnStore` (service ControllerNodeAgent) asks for every controller
  node of the cluster the agent holds, and an agent that holds none, as
  after its store was lost, gives no held row, so every cntlr the
  restored node names reads not held, or record lost where the restored
  pool's records are lost (RECORD_LOST, below); then each pool is read in
  a snapshot of its own, its `sp_id_to_name` record, `SpConf` and
  `SpRev`, and, for a pool held at a revision above the restored one, its
  `Slice`, `Repair` and `Migration` records, for the sides of its layout,
  its `Clone` records, the `Cntlr` record of the row's cntlr when
  `cntlr_id_list` names it, and its `Subsystem` and `Transfer` records
  (MAY_BREAK, below), and the thin devices of such a pool in one range of
  their prefix outside any STM. Reply: the held nodes with their revisions, the
  restored node's id and revision, and a row per cntlr a held node's
  pointer list names and per cntlr the restored node names that the agent
  does not hold, each with the pool's `sp_id`, the `cntlr_id`, the node,
  the pool's name, the held and the restored revision, the held role and
  NQNs, whether the restored node names the cntlr, the largest side id and
  the count of sides of the held and, for a pool held ahead, of the
  restored layout, a verdict, and for a row read MAY_BREAK one text for
  each of its causes (`break_reason_list`). A verdict is the cntlr's: a
  standby can hold an older request than its primary, and its lists then
  name as lost a thin device deleted later. A pool is read from its row,
  on any controller node, with the highest held revision, the cntlr the
  worker told last; a row behind, not loaded or not held holds nothing of
  the pool to read.
  * SAME: the held revision is the restored one: what this cntlr was told
    does not change.
  * OLDER: the held revision is above it, over the same set of sides, and
    none of the causes MAY_BREAK lists below holds. The
    restore loses every change of the pool since the backup, and the
    layout stands. The row lists the thin devices lost, each with its
    `td_id`, its origin, its size and whether it was created, and the thin
    devices of the restored pool the agent does not hold, deleted since,
    which come back as records: one whose lvols the primary's sweep has
    deleted comes back as a created volume whose lvols are lost, its rows
    reading `RES_REASON_VOLUME_LOST` until it is deleted again, and one
    whose lvols the pool still holds comes back working (etcd backup and
    restore).
  * MAY_BREAK: as OLDER, with one of the causes below, the first of which
    is another set of sides, so the restored layout may break. The set
    counts every side of every leg of the slices' groups, of the new leg of
    each open repair and of the new leg of each migration, as the held
    summary counts them from the request the agent holds
    (`GetCnStoreReply`). Side, leg and group ids come from one counter per
    pool, which only counts up. So a side made after the backup — by a
    grow, a repair or a migration — raises the largest side id; and a side
    removed after it — by a finished or a cancelled migration or repair or
    a withdrawn grow — lowers the count unless a side was also made. Two
    changes since the backup keep the set of sides and give MAY_BREAK too,
    read from the restored records beside the held summary, since each
    makes a node serve otherwise than the restored state says once the
    workers start (etcd backup and restore): a held role of the row's
    cntlr, `primary`, other than the restored `Cntlr` record's, a cntlr
    that `cntlr_id_list` does not name being no primary, since the first
    worker hands the restored role out with no demotion first; and a
    namespace the restored state holds and does not park, by the records
    reading of the effective-suspend rule (Namespace suspend semantics: a
    reader of the records alone, which takes every `auto_resume` clone not
    latched as filling its volume) over its `Subsystem`, `Transfer` and
    `Clone` records, the clones not
    `deleting`, since a deleting clone the worker still sends a cntlr
    (`dnv-worker.md` CLD5) unparks nothing, its latch having cleared its
    destination's flags already, that the held request keeps
    parked (`parked_ns_id_list`) or does not hold at all (`ns_id_list`),
    deleted since the backup, as at the end of a move to a pool of another
    etcd (Transfer + clone = cross-SP live migration), so that hosts can
    reach two serving copies of its volume. Each cause gives one text in
    `break_reason_list`, in this order: the set of sides, the role, the
    parked namespaces and the deleted namespaces; a text names its
    namespaces by `ns_id`, and each is cut to the row text cap; a row read
    RECORD_LOST carries none.
  * NEW: the restored state has no pool of the `sp_id`: the pool and
    every thin device the agent holds of it are lost. The row lists them,
    and its NQNs name the Kubernetes volume of a pool the CSI driver made
    (`csi.md`).
  * BEHIND: the held revision is below the restored one: the cntlr was
    behind its pool at the backup and the worker has not told it since, or
    the agent's local store was put back from an older copy. An agent that
    lost its store holds nothing, so its rows read not held, or record
    lost where the restored pool's records are lost, until the worker
    sends it the current state again, which is not older. Nothing is
    compared.
  * NOT_LOADED: the held node names the cntlr, and the agent holds no
    request of it: the startup reload skipped its file, the agent refused
    every request of it, at its gates or for a failed save (`dnagent.md`
    SH5), or the request never arrived. The node's request names a cntlr
    before the cntlr's first syncup, and the worker holds a cntlr's syncup
    until the pool's sides apply the state, for up to one interval
    (`dnv-worker.md` RW14), so a cntlr made just before the failure, often
    of a pool made after the backup, can read not loaded.
  * NOT_HELD: the restored node names a cntlr the agent does not hold:
    the pool was deleted, or the cntlr moved to another node, after the
    backup, and it comes back; or the agent holds no node of the cluster,
    as after its store was lost, and the reply lists no held node. A pool
    was deleted after the backup only when every row of its `sp_id`, on
    every controller node, reads not held, and every one of those nodes'
    replies lists its node as held at a revision at or above that reply's
    restored revision: a node held below it was never told of a cntlr the
    backup names.
  * RECORD_LOST: a record of the restored pool the row reads is missing or
    does not decode — its `SpConf`, or one that names another `sp_id`, its
    `SpRev`, its `sp_id_to_name` record when that does not decode, for a
    pool held ahead a `Slice`, `Repair`, `Migration`, `Clone`, `Cntlr` (the
    row's, when `cntlr_id_list` names it), `Subsystem`, `Transfer` or thin
    device record, a name of `td_name_list` with no record among them —
    and, for a cntlr of the restored node, a pool the restored state names
    nowhere, with no `sp_id_to_name` record of its `sp_id`, which on any
    other row reads new, or not loaded where the agent holds no request of
    the cntlr; the row stands for the pool, and the other pools are judged.
    A row not held ahead reads no `Slice` record, so a lost one is not seen
    there.
  Reasons: per controller node, since only the controller nodes know a
  pool made after the backup, which with the CSI driver is every
  Kubernetes volume made since, and one node's held state bounds the call
  and its reply; thin devices and the layout read only where the held
  revision is above the restored one, since the same revision of one cntlr
  is the same request and a lower one holds no change made after the
  backup; a snapshot per pool, since nothing writes during a restore and
  one transaction over every pool of a node would hold hundreds of
  thousands of reads. A pool none of whose controller nodes answers is not
  seen, and a pool whose every row is behind, not loaded or not held shows
  no loss (etcd backup and restore).
* **UpdateControllerNodeDisabled**: as `UpdateDiskNodeDisabled` against
  `CnConf` and `CnCapacity`, with the `CnRev` token; reply `cn_id`.
* **InspectControllerNode** calls `ControllerNodeAgent.GetCnInfo`; reply
  `applied_revision`, `cn_info`, `obs_stamp` and `obs_age`, with the
  semantics of `InspectDiskNode`, diffed against `CnRev`.
* `location` is write-once here too: no RPC changes a CN's `location`
  after `CreateControllerNode`, so a `location` read outside a transaction
  never goes stale (Per-operation allocation).

### Storage pools

**CreateStoragePool** —
Errors: `ALREADY_EXISTS` `sp_conf` key; `RESOURCE_EXHAUSTED` when the
`SpGlobal` `shard_bucket` sum is at or above `MaxSpCntPerCluster`, when fewer than
`cntlr_cnt` CNs are eligible, or when DN allocation fails (Per-operation
allocation; the CN scan runs first and answers when both would refuse);
`INVALID_ARGUMENT` when `cntlr_cnt` lies outside
`MinCntlrCntPerSp` to `MaxCntlrCntPerSp`; when `slice_cnt` is **above**
`MaxSliceCntPerSp` (a zero `slice_cnt` is not refused — it takes the
default below, as `cntlr_cnt` does); when `init_ext_cnt` is zero; when
`init_ext_cnt` times `extent_size` overflows a uint64; when the pool's
geometry cannot be made (`model.SliceGeometryOf`): a data group of
`init_ext_cnt` extents whose side holds no aligned data after the mirror's
data offset, or a metadata region that cannot be sized, or a
`max_growable_size` of more clusters than a store counts
(`common.CheckStoreClusters`); when
`cntlid_slot_list` has duplicates, values at or above `CntlidSlotCnt`,
or fewer entries than `cntlr_cnt`; and for any violation of Common
validation in `bdev_conf` or `event_threshold`, the `bdev_conf` geometry
rules being judged on the merged conf the SP stores as well, and
`primary_unhealthy` against the cluster's `cntlr_interval` (step 2); and
when a `stripe_conf.unit` the request names times the slice count is over
`MaxNvmeTcpCmdBytes`, judged before any read (Common validation, the
stripe's product).
Defaults: `cntlr_cnt` is `DefaultCntlrCntPerSp`; `slice_cnt` is
`DefaultSliceCntPerSp`; `cntlid_slot_list` is every slot below
`CntlidSlotCnt`; `bdev_conf` is taken member-wise from
`ClusterConf.bdev_conf`, whose members are stored concrete (Clusters) —
the store, the stripe, the mirror's leg count and region, the lease timers
and the fill rate, member by member —, then from the constants, a stripe
unit the request does not name then narrowed to the slice count (Common
validation). What is stored is the result of that merge, every
defaultable member concrete (Common validation), which is why resolution
runs after the merge and never before it (`gateway.md` GW11); the pool's
lease timers are fixed by it for the pool's life. `event_threshold` is
stored as sent and resolved when read (Common validation, Automatic
reactions).
Action:
1. Pre-STM: apply the request-level defaults above (`cntlr_cnt`,
   `slice_cnt`, `cntlid_slot_list`) — the substituted `slice_cnt` is the
   one everything below is built from, so a defaulted SP has
   `DefaultSliceCntPerSp` slices in `slice_id_list` and that many `Slice`
   keys. The groups' sizes are not computable yet: the geometry needs the
   resolved `bdev_conf` and the cluster's stored `extent_size`, which step
   2 is the first to hold (Common validation).
2. The pre-STM candidate scan and the STM commit re-run as a unit only
   when the STM finds a candidate changed — a pick it refuses below — and
   at most for the round cap of `gateway.md` GW9; an etcd conflict re-runs
   the STM closure alone (`gateway.md` GW9; `dnv-worker.md` EU4). Before
   the scan, check a plain pre-read of
   `ClusterConf` against Common validation as the scan does (`ABORTED`
   otherwise, UNEXPECTED_ERROR → `ABORTED`), then judge the overflow of
   `init_ext_cnt` times that pre-read's `extent_size`
   (`INVALID_ARGUMENT`), which no DN could hold, so the scan would
   otherwise answer it first. Then merge and resolve `bdev_conf` against
   that pre-read, an inherited stripe unit narrowed: the result gives the
   scan its leg count, and the geometry rules and the stripe's product
   judge it right there (`INVALID_ARGUMENT`, and the message says it
   concerns the merged conf: a member the request omitted is inherited,
   and only the merge shows whether it meets the ones the request set), so
   a request whose merge breaks a rule is `INVALID_ARGUMENT`, not
   `RESOURCE_EXHAUSTED`, even while the cluster lacks the DNs or CNs the
   scan would need. The geometry follows, from that conf and the
   pre-read's `extent_size` (`model.SliceGeometryOf`), every slice of a
   pool having the one geometry, and the groups are planned in this
   order, per slice: one **metadata** group, concat member zero, whose
   mirror holds exactly the slice store's metadata region, `md_size` — the
   metadata pages that `max_data_groups` data groups need at the pool's
   `md_ratio`, with the store's masks, rounded up to a whole number of the
   pool's alignment, the least common multiple of region and cluster — on
   the smallest whole number of extents that holds the mirror's data
   offset and `md_size`; then one **data** group of `init_ext_cnt`
   extents, whose data size is the largest whole number of the alignment
   that fits its side after the mirror's data offset. The slice's store is
   created to grow to `max_growable_size`, the metadata group and
   `max_data_groups` such data groups. The primary threshold of Common
   validation is judged next, against that pre-read's `cntlr_interval`,
   for the same reason. Then, in the STM's order, a plain read that finds
   the `sp_conf` key is `ALREADY_EXISTS`, so a create re-sent for a pool
   that took the cluster's last place is told that its pool exists, and
   last before the scan, a plain read of `SpGlobal` whose `shard_bucket`
   sum is at `MaxSpCntPerCluster` is `RESOURCE_EXHAUSTED`, a count ceiling
   answered ahead of the scan (`gateway.md` GW9), and one whose sum is
   below it but whose `next_id` has no id left is `FAILED_PRECONDITION`
   (Globals: id allocation + shard buckets). The STM's own checks of the
   name, the count and the counter below still decide, since only they
   see a pool created after these reads. In the STM, in this order:
   merge and resolve `bdev_conf` against the `ClusterConf` this
   transaction read, an inherited stripe unit narrowed as before, **before
   any id is minted**, and refuse the picks right there if the leg count
   or the `cluster_id` moved since the scan; validate that `ClusterConf`
   (Common validation); the geometry rules and the stripe's product on
   that resolved `bdev_conf` once more (`ClusterConf` is write-once, so
   for an unchanged `cluster_id` this repeats the pre-read's verdict, but
   this read is the authoritative one); the geometry again, refusing the
   picks when it is not the one the scan placed; the primary threshold
   against that `ClusterConf`; the `sp_conf` existence check; allocate
   `sp_id` and `shard_code` from `SpGlobal`, this read judging once more
   its `shard_bucket` sum against `MaxSpCntPerCluster` and whether its
   `next_id` has an id left; verify every DN and CN pick (Per-operation
   allocation) against the capacity key the scan drew it from, and charge
   it; write the `SpConf` (`next_id` advanced past all consumed ids,
   `bdev_conf` resolved, `event_threshold` as sent, `cntlid_slot_list`,
   `sp_level` `SP_LEVEL_READWRITE`, `deleting` false, the id lists filled
   and every name list empty); the `SpName`; one `Cntlr` per picked CN,
   created in pick order — the first created, the smallest `cntlr_id`,
   gets `primary` and `settling` true (Terminology and object model) and,
   as its `primary_revision`, the pool's first term, the revision the create
   gives `SpRev` (`model.SpFirstRevision`), so that no primary serves a
   term of zero, and as its `primary_epoch` the create's clock, read before
   the STM; the rest `primary` false with no `primary_revision` and no
   `primary_epoch`; all
   `disabled` false; `cntlid_slot` the next unused entry of
   `cntlid_slot_list` in list order, since cntlid slots requires all cntlr
   slots of one SP distinct; `addr_port` and `nvme_tr_conf` copied from
   the CN; one `Slice` per slice (`slice_idx` from zero,
   `max_growable_size`, its metadata group and its data group, each with
   its `ext_cnt` and `data_size` — the metadata group's `data_size` is the
   store's `md_size` —, legs with `leg_idx` from zero, one `Side` each:
   `addr_port`, `nvme_tr_conf` and `dn_id` copied from the picked DN,
   `provisioned` false ([D15]: every new `Side` is written unprovisioned
   and is flipped by the sp worker, sp role), a zero `err_epoch`); update
   every picked DN's `side_ptr_list`, `free_ext_cnt` and `DnCapacity` key
   (Capacity index keys) and bump each `DnRev` once; likewise every picked
   CN (`cntlr_ptr_list`) and its `CnRev`; write the `SpRev` key with the
   first revision and `sp_name` set to the requested name; update
   `SpGlobal`.
3. Reply `sp_id`. Workers then converge: dn workers push the new side
   pointers (`SyncupDn`), sp workers push the side and cntlr configs
   (`SyncupSide`, each carrying the pool's fence, the first primary's term
   and its host NQN of that term; `SyncupCntlr`, the primary's carrying
   the fence confirmations its sides reported, `dnv-worker.md` RW24), and
   the primary builds its stack (Primary cntlr).

Step 2's STM is the transaction `EtcdMaxTxnOps` is sized by (Cardinality
limits, Components: invocation reference): etcd counts the STM's reads
plus its writes, every factor of its widest shape is a ceiling constant,
and tests pin the budget (`gateway.md`, Constants this document owns).

The SP does **not** serve immediately: every side it just created is
`provisioned` false, so the DN agents make the side lvols, thick lvols of
the group's extents in their stores, and report each ready, which the sp
worker turns into `provisioned` (Side provisioning protocol); the DN
agents export a side only once it is provisioned, and the primary attaches
only legs whose sides confirmed the pool's fence, so its stack reports
`RES_STATUS_PROVISIONING` meanwhile — healthy, not ready, no action
needed. Nothing on a disk node is zeroed:
the primary creates each mirror over its legs, which zeroes the start of
the mirror's data area and writes its superblock area (Group on-leg
layout), creates each slice's store over the slice's concat,
which writes zeros over the store's metadata region, and its store zeroes
each data cluster as it allocates it. Progress is visible through
`InspectSide` (`SideInfo.ready`, the side's export and the pool's fence on
its node) and through `GetStoragePool` (each `Side.provisioned`, each
group's `created` and each slice's `store_created`); the sp worker flips
the flags and the normal watch fan-out brings the SP up (sp role).

**DeleteStoragePool** — the RPC latches the SP, and the sp worker's drain
takes it apart (`dnv-worker.md`, The sp drain).
Errors: `FAILED_PRECONDITION` if any of the four lists `td_name_list`,
`nqn_list`, `clone_name_list` and `xfer_name_list` is non-empty
(user-created objects first; cntlrs, slices, groups, legs and sides were
created implicitly and are deleted implicitly, and the pool's repairs and
migrations are deleted by the drain too, their new legs' sides with them,
Repair, Migrations — a migration whose group's mirror cannot run never
ends by itself, so a delete that waited for it would strand the pool). A
delete of an SP whose
`deleting` is **already** true returns OK with no writes and no revision
bump — the drain is running, and a second bump would only invalidate
every client's token; a stale revision token is still `ABORTED` first
(`dnv-worker.md` SPD3).
Action: one STM reads the `SpConf` and the `SpRev` (the token check),
checks the four lists, puts the `SpConf` with `deleting` true and bumps
`SpRev`; nothing else is written. The SP, its cntlrs, its slices and every
extent they charge survive the reply. Reply `sp_id`.

The teardown itself is the sp worker's drain (`dnv-worker.md`, The sp
drain), which the SP's next reaction pass starts and which then carries
itself from one commit to the next in steps of a constant size — the
cntlrs first, then the repairs, a batch of one slice's at a time, then
every migration in one batch, then one slice's groups at a time, then the
SP's own keys (`dnv-worker.md` SPD9 to SPD12, SPD15, SPD16) — because no
single transaction could be proven legal for an SP whose slices
`GrowSlice` grows. What one would
guarantee — agreement between the node budgets and the keys that describe
them — every step keeps by releasing budget in the transaction that
shrinks the describing key (`dnv-worker.md` SPD13). Agents notice the
shrunken pointer lists through `SyncupDn` and `SyncupCn` and tear the local
stacks down (Teardown by sweep); the sp worker notices the deleted `SpRev`
and stops dispatching. Partial teardown is therefore a real, observable
state: `GetStoragePool` shows `deleting` true and a shrinking inventory,
`CreateStoragePool` keeps failing `ALREADY_EXISTS` on the surviving
`sp_conf` key until the last transaction commits, and an observer polls
`GetStoragePool` until `NOT_FOUND`.

**GetStoragePool** — one STM reads the `SpConf`, the `SpRev`, every
`Cntlr` in `cntlr_id_list` and every `Slice` in `slice_id_list` (same
order) into the reply; a missing listed key is `ABORTED`. The pool's
repairs and migrations are not in the reply beyond their names in its
`SpConf`: `ListRepairs` and `GetMigration` read them (Repairs,
Migrations).

**ListStoragePools** — the `sp_conf` prefix of the `cluster_id`, returning
the `sp_name`s (page_token; `gateway.md` GW10).

**UpdateStoragePoolCntlidSlotList** — Errors: `INVALID_ARGUMENT` for an
empty list, duplicates, values at or above `CntlidSlotCnt`, or a list
missing a slot in use by any cntlr of the SP. A side takes no slot: every
leg subsystem on a disk node takes the one range of `DnLegCntlidSlot`
(cntlid slots). Action: STM write and `SpRev` bump. Reply `sp_id`.

**UpdateStoragePoolLevel** — Action: an STM sets `SpConf.sp_level` and
bumps `SpRev`, also when the level is unchanged, so that an operator who
sends a level again after a partial convergence gets the re-push a bump
brings; a move from `SP_LEVEL_NO_STORE` or above to a level below it also
writes the pool's primary's `primary_epoch` with the call's clock, as the
pool asks it to serve again, and clears an `err_epoch` equal to the
`primary_epoch` it replaces (`dnv-worker.md` HL10), and a pool with no
primary writes none; workers propagate it to every side and every cntlr of the SP (the
field rides in both `Syncup*` requests). The levels are ordered, each
including all restrictions of the levels before it; SpLevel gives their
meaning and their purpose, staged disaster recovery and maintenance.

**FindStoragePoolNames** — no STM beyond one snapshot read: for each
requested `sp_id`, read its `SpName` key and put the pairs found into the
reply map. **Ids omitted from the reply are unknown ids** — the caller
reads absence as "no such `sp_id`", and the call itself never fails on
unknown ids. This is the reverse lookup admin tooling and log analysis
use, since keys and object names carry `sp_id`, not `sp_name`.

**InspectStoragePool** — the read of a pool's space: how full its slice
stores are and how far its thin devices overcommit it.
Errors: `NOT_FOUND` pool or cluster; `ABORTED` for a stored `bdev_conf` its
validator refuses (Common validation), a missing listed key, or an agent
failure; `FAILED_PRECONDITION` when no cntlr is primary.
Action: one snapshot reads the `SpConf`, judges its `bdev_conf`, reads every
`Slice` of `slice_id_list` and every `ThinDevice` of `td_name_list`, and
resolves the primary cntlr and its controller node as the bitmap read does
(Bitmap reads); outside it, one `ControllerNodeAgent.GetCntlrInfo` about the
primary, with no counters. The reply carries the primary's `cntlr_id`, the
agent's `applied_revision`, `obs_stamp` and `obs_age` as `InspectCntlr`
replies them, and the space (`model.PoolSpaceOf`): per slice, the data
space its data groups give its store, their data sizes summed, and, from
the typed fields of the slice's store in the primary's report
(`CntlrInfo.slice_id_to_store_info`), the store's data and metadata sizes
and use, the data in clusters of the store's cluster size and the metadata
in pages of `MdPageSize`, the slice unread when the report gives no such
fields; for the pool, its thin devices, snapshots included, and their
summed size, the data space of its slices, the data in use of the slices
read, the summed size over the data space as a whole percent, the
overcommit, and the extents its groups hold, its footprint, which each
cntlr takes from its controller node's budget (Size → extents). The reply
of an agent that holds no observation of the cntlr is not refused: its
slices are unread and the records' half is whole. Nothing is written.

### GrowSlice

A grow appends one **data** group to a slice. A slice's metadata region is
fixed at its creation, sized for `max_data_groups` data groups (Storage
pools), so no grow adds a metadata group: a store whose metadata pages run
low gets a warning row (Clusters, GetClusterStatus) and no grow.

Errors: `NOT_FOUND` when `slice_id` is not in `SpConf.slice_id_list`;
`INVALID_ARGUMENT` when `ext_cnt` is zero — the request's `ext_cnt` only
asks for a data group, and the group's size is computed (below);
`FAILED_PRECONDITION` when the slice already holds the pool's
`max_data_groups` data groups, the most its store was created to grow to (a
count that the gateway answers ahead of the candidate scan, and that only
the withdrawal of a stuck newest group, auto-grow's, `dnv-worker.md` AR6,
or an operator's, WithdrawGrow, lowers on a live slice; otherwise groups
leave a slice only by a deleting SP's drain, `dnv-worker.md` SPD10), when
the newest data group is a grown one, the slice holding two or more, with
a leg whose side is still not `provisioned`, the message naming the group
and WithdrawGrow, answered by the gateway from its planning read and
decided again in the STM (`model.GrowSlice`, `ReasonGrowNotReady`), so
that a grow with no token cannot land over a group grown in between, when
the slice has no data group to size a grow by, or when `sp_level` is at or
above `SP_LEVEL_NO_STORE` (the model op's level gate refuses: no store is
built at those levels, so there is nothing to grow; the same gate guards
`CreateRepair` under the sp worker's name, Repairs); `RESOURCE_EXHAUSTED`
when there are no DN candidates (Per-operation allocation) or when any
cntlr's CN has a `free_ext_cnt` below the new group's `ext_cnt`. That last
code is the gateway's pre-check answer (`gateway.md`, Storage pools and
GrowSlice, and GW7): a CN whose budget falls short only between that
pre-check and the deciding STM is refused in-STM by `chargeSpCns`, which
can only fail as a precondition, so the caller sees
`FAILED_PRECONDITION` for the same shortfall.

Action: allocate legs for one new data group. Its size is always
computed, never taken from the request: the new group takes the slice's
**first data group's** `ext_cnt` and `data_size`, the sizes the slice's
store was created to grow by — exactly like the auto-grow of Automatic
reactions (`gateway.md`, Storage pools and GrowSlice). In the STM
(`model.GrowSlice`), with the SP's stored `bdev_conf` and the cluster's
conf both validated at the top of the transaction (Common validation),
append a `Group` — its `grp_id`, `ext_cnt`, `data_size`, legs and sides,
every new `Side` carrying its DN's `dn_id` and listener and written
`provisioned` false ([D15]), and its `grow_epoch`, the caller's clock, the
gateway's or the worker's, which the status read times a waiting grow by
(Clusters) — to the slice's data groups; update the involved DNs and their
`DnRev`s and the budget of every cntlr's CN and its `CnRev`; bump
`SpRev`. The primary makes the new group's mirror over its legs, appends
it to the slice's concat and grows the slice's store into it — but the
growth is **deferred on the CN** while the new group still has a leg
whose side is not provisioned: the concat and the store keep their old,
effective size and keep reporting `OK` at that size, and the grow
completes by itself once the leg clears (Side provisioning protocol,
Automatic reactions). A group whose leg never clears can instead be taken
back, by the sp worker under the conditions of `dnv-worker.md` AR6, or by
an operator (WithdrawGrow). A grow over a grown group that is not ready is
refused (Errors above): a slice's concat takes its members in order, so
the new group would never join the store, and it would bury the waiting
group, which only a withdrawal of the newest group takes back. A first
group refuses no grow: it is never taken back. The pending rule
(`dnv-worker.md` AR6), no grow of a slice while its store does not count
the slice's newest data group, binds only the sp worker's own auto-grow,
which judges "pending" by the store's typed fields in the primary's
report, and so does its covered rule, which stops a grow once the slice's
data covers the pool's thin devices and their snapshots' hidden copies; a
user-driven `GrowSlice` is explicit operator intent, holds no such report
and is **not** so gated (`gateway.md`, Storage pools and GrowSlice) — a
grow stacked over groups the store does not count yet, which are ready or
a first group, is absorbed by the deferred growth above, though every
stacked group's DN extents are charged immediately. Reply `slice_id` and
`grp_id`.

### WithdrawGrow

An operator takes back the newest grown data group of a slice while it is
not ready, in a planning snapshot and then the deciding STM of the `model`
operation (`gateway.md`, Storage pools and GrowSlice), the step the
worker's withdrawal (`dnv-worker.md` AR6) takes only when the group's disk
node carries a health epoch: a disk node that keeps answering its rounds
but does not make the group's side keeps the grow waiting, and with it
every later grow of the slice. Errors: `NOT_FOUND` when `slice_id` is not
in the pool; `INVALID_ARGUMENT` for a zero `grp_id`; `ABORTED` for a stale
token (GW6 of `gateway.md`), and for a stored `bdev_conf` or `ClusterConf`
that fails Common validation; `FAILED_PRECONDITION` when `sp_level` is at
or above `SP_LEVEL_NO_STORE`, where no grow runs and no group is taken back
(the model op's level gate), when the slice holds its first data group
alone, which is never taken back, when `grp_id` is not the newest data
group, when the group's record says `created` or every leg of the group
has its side `provisioned`, so the primary may have built its mirror and
its store may hold data in it, and when the group carries a repair, a
migration, a forced-start mark or an operator in charge (`dnv-worker.md`
MD6, `WithdrawGrow`). Action: one STM, the worker's `WithdrawGrow` without
its store guard (`model.WithdrawGrowAsked`): it re-checks every condition,
takes the group off the tail of the slice's data groups, gives every side
back to its disk node and the CN of every current cntlr the extents the
group costs it, and bumps `SpRev`. It holds no report of the pool and needs
none: a `provisioned` flag only ever turns true, and the primary builds no
mirror from a side that is not provisioned, so no mirror of the group, and
no store, ever held it. Reply `slice_id` and `grp_id`.

### Cntlrs

**CreateCntlr** —
Errors: `RESOURCE_EXHAUSTED` when `cntlr_id_list` is at or above
`MaxCntlrCntPerSp` or no CN is eligible (Finding CN candidates,
Per-operation allocation — the presence of a capacity key already implies
healthy, enabled and not full); `INVALID_ARGUMENT`
when `cntlid_slot` is not in `SpConf.cntlid_slot_list` or is already used
by another cntlr of the SP (cntlid slots).
Action: pick a CN (Per-operation allocation). In the STM, a pick is
dropped when the SP, as this STM reads it, has a cntlr on a CN the scan's
read of its cntlrs did not hold, and the scan and the STM re-run as a unit
from a fresh read (`gateway.md` GW9): the scan's CN exclusion and tier-1
locations come from that earlier read, so a cntlr committed since could
have the pick land in its failure domain or on its CN. The STM then writes
the new `Cntlr` (`primary` false, `disabled` false, a zero `err_epoch`),
appends its id, does the CN bookkeeping — the footprint (Terminology and
object model) — with its `CnRev`, rewrites every `CdcEntry` of the SP by
the listing rule of [D18], which lists the new cntlr from its creation,
and bumps `SpRev`. A subsystem whose `CdcEntry` is missing gets it back
here, rebuilt as `CreateSubsystem` writes it (Subsystems, namespaces);
`DeleteCntlr`, an `UpdateCntlrEnabled` that changes the flag and
`UpdateSubsystemHosts` put a missing entry back the same way. The sp
worker's writers of the entries — its health write for a cntlr (sp role),
its failover and its cntlr replacement (Automatic reactions) — do not:
they rewrite only the entries that exist and leave a missing one missing
(`dnv-worker.md` MD6). A pool's cntlr set is also an input of other pools'
requests: the transfer each of its clones copies from admits its cntlrs'
clone-source host NQNs, and a clone of one of its transfers takes its
cntlrs as source paths (Clones, Transfers). So the commit also bumps the
`SpRev` of each such pool of the cluster: the source pool of each clone of
the pool, read in the STM, and each pool that clones from one of the
pool's transfers, found by a range of the cluster's clone records before
the STM; a pool with a transfer whose revision moved since that range
re-plans (`gateway.md` GW9). The new cntlr is a standby: its gates have
no base and its listener is inaccessible (Standby cntlr). No side hears of
it: a leg subsystem admits the pool's primary alone, by the pool's fence.
Reply `cntlr_id`.

**DeleteCntlr** —
Errors: `NOT_FOUND` when the id is not in the list; `FAILED_PRECONDITION`
when `primary` is true or `disabled` is false (disable first, so that the
primary role has moved, by a planned handover or a failover, before the
record disappears), and when its `release_phase` is not `NONE`: the cntlr
is the old primary of a planned handover under way, whose record holds
the phase the worker resumes from and whose stack keeps the hosts' paths
until the new primary serves (Planned handover; `dnv-worker.md` RW22).
Action: a planning read opens the pool as the STM does, so a deleting pool
and a stale token are refused first, and, for a pool with a transfer,
ranges the cluster's clone records for the pools that clone from it; then
the STM: remove the id and the `Cntlr` key; the CN bookkeeping (the
footprint back, its `CnRev`); rewrite every `CdcEntry` of the SP by the
listing rule of [D18], which leaves the deleted cntlr out; bump `SpRev`
and, as `CreateCntlr` does, the `SpRev` of each pool whose requests derive
from the pool's cntlr set, re-planning when the pool has a transfer and
its revision moved since the planning read. The cn agent tears down its
stack. Reply `cntlr_id`.

**UpdateCntlrEnabled** —
Action: an STM sets `Cntlr.disabled` to the negation of the request's
`enabled`; an enable of a cntlr that is still `primary` also sets
`settling` and writes its `primary_epoch` with the call's clock, clearing
an `err_epoch` equal to the `primary_epoch` it replaces (Terminology and
object model: the work of building its stack as primary is judged as a
promotion's; `dnv-worker.md` HL10); the STM then rewrites every
`CdcEntry` of the SP by the listing rule of [D18] and bumps `SpRev`. A
disable takes the cntlr out of the entries at once; an enable lists it at
once only when it is the primary or its `err_epoch` is zero, and any other
at the sp worker's next clean verdict on it (sp role). A request that asks
for the state already stored writes nothing and bumps nothing (`gateway.md`
GW6). A disabled cntlr leaves primary eligibility. A disabled primary
keeps serving until the worker has moved its role (`dnv-worker.md` AR5):
by a planned handover when it is healthy and reachable, the new primary
fenced and built before the old one flips its listener inaccessible, so
that a host that keeps its path to the old primary sees no moment with
every path inaccessible, and otherwise by a takeover
(Planned handover; Failover; `dnv-worker.md` RW22). Disabling the last
enabled cntlr is allowed: no failover can follow, and the pool's discovery
entries list no controller node. No warning is given: dnvctl issues no
RPC the operator did not type (`dnvctl.md` CT8). Reply `cntlr_id` and
`enabled`.

**InspectCntlr** — read the `Cntlr` in an STM for its `addr_port`, and
the `CnConf` there for its `cn_id` (`ABORTED` when it is missing);
outside the STM call `ControllerNodeAgent.GetCntlrInfo` with the
`cluster_id`, `cn_id`, `sp_id` and `cntlr_id`, asking the agent for the
counters an inspect call reads (`read_io_stats`); an agent failure is
`ABORTED`. Reply `applied_revision` — the revision of the agent's latest
observation of the cntlr, to diff against the desired `SpRev` of
`GetStoragePool` —, the `CntlrInfo`, `obs_stamp` and `obs_age`, all with
the semantics of `InspectDiskNode`, and `io_stat`: each leg's and each
namespace gate's counters (`BdevIoStat`), read at the call, the raw
material for finding a slow leg. No other caller of `GetCntlrInfo` asks
for them, and no health rule reads them.

**InspectSide** — locate the side by scanning the SP's slices in the STM
(bounded by the SP's slices, groups and legs), and when no slice holds it
the new legs of the SP's repairs and migrations, whose sides the DNs host
as they host a leg's (Repair), and get its DN; outside the STM call
`DiskNodeAgent.GetSideInfo` with the `cluster_id`, the `dn_id` and the side
pointer, whose leg is the one the side was found in: a slice's leg, or a
new leg by its own id. Reply `applied_revision`, the `SideInfo` (the
side's lvol, its `ready` mark, its export and the pool's fence on the
node), `obs_stamp` and `obs_age`, as `InspectCntlr` replies.
`InspectCntlr` is the way to watch a clone's copy (its typed clone state)
and a repair's or a migration's fill (the group's mirror slots), as are
`GetMigration` and `InspectGroup` (Migrations, Repairs).

### Thin devices

**CreateThinDevice** — Errors: `ALREADY_EXISTS` td key; `RESOURCE_EXHAUSTED`
when `td_name_list` holds `MaxTdCntPerSp` tds or more; `NOT_FOUND`
`ori_name` set but absent; `FAILED_PRECONDITION` `ori_name` set and the
origin's `created` false (checked after `NOT_FOUND`); `INVALID_ARGUMENT`
`size` zero without `ori_name`, a `size` that is not a positive whole
number of the pool's volume quantum (Common validation, a volume's size),
or a non-zero `size` of a snapshot other than its origin's: a snapshot is
its origin's lvols as they stand, so it has its origin's size; then, for a
volume with no origin, `INVALID_ARGUMENT` a `size` above the pool's volume
ceiling, the slice count times `max_data_groups` times the `data_size` of
the first slice's first data group (`model.PoolVolumeCeiling`), the message
naming the size, the ceiling and the three numbers; `ABORTED` when that
slice's key is missing or the slice has no data group (a lost invariant).
The ceiling's reason: each slice store keeps an array of 8 bytes for each
cluster of an lvol's size, written or not, in the heap of the primary's
`dnv_tgt` at the create and at every load (`cnagent.md`, Known limits), so
a volume no slice could ever hold whole would cost the node memory for
space that never exists, and every cntlr that takes the pool over would
meet it again. The bound ties a volume to its pool's ceiling, not to a
fixed size: a pool created with a large `max_data_groups` admits a large
volume. A snapshot is not judged against the ceiling: it takes its
origin's size, judged at the origin's create, so even an origin stored
above the ceiling may be snapshot.
Defaults: `ori_name` empty (a fresh device, not a snapshot); when
`ori_name` is set and `size` is zero, `size` is the origin's size.
Action: STM: `td_id` from `next_id`, `origin_td_id` the origin's `td_id`
or zero; write the `ThinDevice` with `created` false, append to
`td_name_list`, bump `SpRev`. Reply `td_id`. The primary makes one lvol
per slice, in each slice store, named by the `td_id` (Naming) — a thin
lvol for a fresh device, for a snapshot a thin clone of a hidden snapshot
of the origin's lvol of that slice — and a stripe over them when the pool
has more than one slice (Primary cntlr); namespace gates are per
`Namespace` and appear with it (Subsystems, namespaces). A
snapshot of a clone's destination is accepted: the primary takes it once
the clone has detached from its source, so a snapshot never holds part of
a copy (Clones).

**Snapshot point-in-time.** A td is striped across every slice, so a
snapshot is crash-consistent only if its takes in all `slice_cnt` slice
stores capture one instant. The primary therefore suspends every gate over
the origin's volume on its node — its namespaces' and its transfers' —
around the takes of every slice, a barrier, so that no host write lands
between two slices' takes. A set of takes that one
barrier did not complete in every slice — the primary stopped between two
of them, or a take failed — the primary deletes and takes again under a new
barrier, so no snapshot holds slices of two instants. A snapshot's namespace is
attached only once its `created` is set (The created flip, below).

**The created flip.** `ThinDevice.created` is written false here and set
true exactly once by the sp worker, when a cntlr has reported that td's
lvol `RES_STATUS_OK` in **every** slice of the SP (sp role). `created` is
never cleared, and it tells the primary that the lvols exist in every
slice: a created volume whose lvol a slice store does not list is lost and
never made again, its row reading `RES_REASON_VOLUME_LOST`, so a later bad
row is a health event (`err_epoch`), not a cue to create; an uncreated
volume adopts only an lvol of its name that the agent's own create would
leave, and reads `RES_REASON_VOLUME_NOT_ADOPTED` over anything else
(`cnagent.md` CN14). A td deleted and
re-created under the same name is a different td — new `td_id`, new lvol
names, `created` false — and `td_id`s are never reused, so an old
snapshot's `origin_td_id` can never resolve to it. The refusal's details
(`msgOriginNotCreated`) tell the caller to wait for `ListThinDevices` to
report `created` true, and nothing is written — no key, no `next_id`
consumed, no `SpRev` bump. A snapshot *of a snapshot* follows the same
rule: the **immediate** origin must be created, and that snapshot's own
created flip is what later makes it eligible as an origin.

**Snapshot creation is the only gated operation.** A snapshot is taken of
the origin's lvol in each slice store, which must be there.
`CreateNamespace` and `UpdateNamespaceDev` on an uncreated td are allowed:
the primary builds the td's lvols, its stripe and the namespace's gate
over them in one converge, a snapshot volume's namespace once the volume
is created, and the gate serves only where the level, the cntlr's role
and the namespace's park let it (Primary cntlr; Namespace suspend
semantics). `CreateClone` with an
uncreated destination is allowed ([D3]: the destination td is empty by
construction). `GetThinDeviceBitmap` does not read `created` (Bitmap
reads).

**The client's wait primitive** is `ListThinDevices`: poll until the td
reads `created` true, then snapshot it. A client whose snapshot request
carries a token re-reads it from `GetStoragePool` after its last poll: the
flip bumps `SpRev` (sp role), while `ListThinDevices` returns no revision,
so a request carrying a token read before the flip is refused `ABORTED`
("stale revision", Revision keys and the sync fan-out). `CreateThinDevice`
never blocks (STM discipline keeps every RPC short). Typical latency is one
fan-out — the `SpRev` bump of `CreateThinDevice` sends `SyncupCntlr` to the
primary, whose reply already reports every slice `OK` in the common case,
so the flip follows that reply; that `SyncupCntlr` waits up to one
`health_check_conf.cntlr_interval` while a side `dnv-worker.md` RW14 waits
for has not accepted the bump (sp role, sides first). When the reply does
not report every slice `OK`, the flip follows the first later reply that
does. A `SyncupCntlr` that a round re-sends on a non-zero code (Check
streams) can be that reply. A row that only a background read finds `OK`
shows on the first round after such a read ends, and the first read that
can store an observation of the cntlr after the reply is one that a round
after the reply starts (`dnagent.md` SH29, SH30). With no converge in
flight and a read that ends within an interval, that row shows within
about two `cntlr_interval` of the reply.

**Interaction with `SpLevel` and provisioning.** At an `sp_level` that
builds no store, `SP_LEVEL_NO_STORE` and above, the lvol rows read
`RES_STATUS_MISSING` with `RES_REASON_SP_LEVEL` (Live-state reporting), so
no td of that SP ever flips and every snapshot request is refused until
the level is restored and a converge reports the rows `OK`. A td created
while a slice's store is not yet up ([D15]) reads
`RES_STATUS_PENDING` in that slice and flips when the last slice
clears. Both are the intended meaning of "not created yet".

**DeleteThinDevice** — Errors: `FAILED_PRECONDITION` if the `td_id` is
referenced by any `Namespace.td_id` of any subsystem of the SP (read
`nqn_list` and every `Subsystem` in the same STM — bounded by
`MaxSsCntPerSp` times `MaxNsCntPerSs`, cheap) or by the `dst_td_id` of
any `Clone` whose `deleting` is false; `FAILED_PRECONDITION` if any td of
the SP names this td as its
`origin_td_id` and reads `created` false, with details naming the blocking
snapshots (`msgSnapshotNotCreated`). A converge builds, then sweeps
(`cnagent.md` CN9), and a take that waits (`cnagent.md` CN47) is not made
in its converge, so an origin leaving `td_list` in the converge that would
first take its snapshot would lose its lvols to that converge's sweep
before the take, and the snapshot for good; the guard is what makes that
unreachable. A snapshot with `created` true does **not** block, and
because the match is on `origin_td_id`, a `td_id`, which is never reused,
no stale snapshot can block a same-name recreate. The destination of a
deleting clone does **not** block either: its copy is abandoned already,
and the delete ends the clone's wait for the primary's detach (Clones;
`dnv-worker.md` CLD14), which a pool with no primary or a volume opened
without its source would keep for ever; the volume's lvols and the clone's
views and source then leave the requests and the sweep removes them.

The snapshot guard's reads — `td_name_list` and every `ThinDevice`, the
`ListThinDevices` read set, bounded by `MaxTdCntPerSp` — happen in a
read-only etcd snapshot that plans the delete, and the deciding STM
re-reads only the snapshots that plan found. They stay **out** of the
deciding transaction, this RPC's exception to the one STM of STM
discipline: a transaction's compares are its reads plus its writes, and
one compare per td would take a full pool's delete past `EtcdMaxTxnOps`
(Cardinality limits). The plan reads each listed td at the store revision
its Snapshot pinned on its first read, the revision its `SpRev` read is
served at too: a read served at an earlier revision could miss a snapshot
whose `SpRev` bump the plan then reads, and the deciding STM would find
nothing moved and delete the origin. The pool's identity and revision close
the window between plan and STM: every write to a td — a snapshot create,
a `created` flip, a delete — bumps `SpRev` (Revision keys and the sync
fan-out), and the deciding STM evaluates no guard and deletes nothing when
the SP it resolves is not the one the plan walked (`cluster_id`, `sp_id`: a
recreated SP's `SpRev` starts again at one) or its
`SpRev.revision` is not the one the plan read. A request carrying the token
is then refused `ABORTED` ("stale revision") by the token check, which runs
first and which the plan passed at the old revision, unless the name
resolves to a pool created again at the plan's revision, which passes the
token check and re-plans; a token-less request re-plans, and the new plan
finds the snapshot (`gateway.md`, Thin devices,
and GW9 carry the plan and the deciding STM).

Action: STM: remove from `td_name_list`, delete the key, bump `SpRev`.
Deleting the origin of snapshots is allowed once every snapshot of it is
created: a snapshot lvol stays valid without the volume it was taken of.
The primary deletes the td's lvols from every slice store. Reply `td_id`.

**ListThinDevices** — one STM reads `SpConf` and every td in
`td_name_list` into `name_to_td`; a missing listed key is `ABORTED`.
`name_to_td` carries `created` and `origin_td_id`: `created` is the
client's wait primitive before snapshotting (Snapshot point-in-time,
above).

### Subsystems, namespaces

**CreateSubsystem** — Errors: the NQN rules of Common validation, the
dnv-namespace one included; `ALREADY_EXISTS` subsystem key;
`RESOURCE_EXHAUSTED` at `MaxSsCntPerSp`; `INVALID_ARGUMENT` when
`allowed_hosts` holds more than `MaxHostCntPerSs` entries or any entry
fails the host-NQN rules; `FAILED_PRECONDITION`, naming the pool, for an
NQN another pool of the cluster holds a subsystem of, unless the request
sets `share_nqn`, and with it, naming the node, while a CN holds a cntlr
of both pools; `FAILED_PRECONDITION`, naming both, for an NQN two other
pools hold, with or without `share_nqn`. The names of the pools that hold
the NQN are read in one range of the pool records before the STM, and the
one pool's record again inside it, so a pool that takes the NQN after the
range is not seen: two creates of one NQN in two pools at once can both
commit, and the cn agent's rule is then what keeps either pool's volume
from the other's hosts on a CN of both: while two pools name it, only the
cntlr that built the subsystem changes it, and the pool whose cntlr did not
build it builds nothing under it and reads its subsystem row
`RES_STATUS_ERROR` with `RES_REASON_SHARED_NQN`. Reason: a node's `dnv_tgt` holds one subsystem
per NQN, so a CN of both pools builds only one pool's at most; the move of
a volume to another pool needs the pair (Transfer + clone = cross-SP live
migration), and the gateway cannot tell a move from a mistake, so the
operator asks for it; a pair is all a move needs, and it keeps the STM's
reads to one other pool. Action: STM: `ss_id` from `next_id`; the serial
is the `ss_id` rendered with `IdKeyFmt` and the model is
`NvmeModel` ([D2]); write the `Subsystem` with an empty `ns_list`,
append to `nqn_list`, write the `CdcEntry` — the NQN, the transport confs
of the cntlrs the listing rule of [D18] lists as `nvme_tr_conf_list`, and
`allowed_hosts` —, bump `SpRev`. Reply `ss_id`.

**DeleteSubsystem** — Errors: of the NQN rules of Common validation the
`nqn` gets the length check alone; `NOT_FOUND` nqn; `FAILED_PRECONDITION`
`ns_list` non-empty (`allowed_hosts` never block, they go implicitly).
Action: STM: remove from `nqn_list`, delete the `Subsystem` and its
`CdcEntry`, bump `SpRev`. dnv-cdc sends a discovery-log-change AEN to the
hosts whose discovery log the deletion changes (`cdc.md` DS6); hosts that
follow the discovery log (Host view) disconnect automatically. Reply
`ss_id`.

**ListSubsystems** — STM read of `nqn_list` and each `Subsystem` into
`nqn_to_subsystem`.

**UpdateSubsystemHosts** — STM: update `Subsystem.allowed_hosts` and
`CdcEntry.allowed_hosts`, set the entry's `nvme_tr_conf_list` by the
listing rule of [D18], bump `SpRev`; a missing `CdcEntry` is written back,
rebuilt as `CreateSubsystem` writes it, with the new hosts. Reply `ss_id`.

**CreateNamespace** — Errors: `NOT_FOUND` nqn or td; `RESOURCE_EXHAUSTED`
when `ns_list` holds `MaxNsCntPerSs` namespaces or more; `INVALID_ARGUMENT`
`ns_idx` zero or `NvmeNsidAll`, the two NSIDs NVMe reserves (the second
names every namespace, and no target makes a namespace of either), or above
`MaxNsCntPerSs`, an NSID the subsystem a cntlr makes does not hold (its
NSIDs run from 1 to `MaxNsCntPerSs`, each namespace in the ANA group of its
index), all judged before any read, `ns_idx` already used in this
subsystem, a supplied `dev_uuid` or `dev_nguid` malformed, or a supplied
`dev_uuid` or `dev_nguid` that another namespace of the pool carries (letter
case ignored: every cntlr gives the namespace's gate its uuid, SPDK
registers no second bdev of one uuid, and two namespaces of one NGUID are
one device to a host); `FAILED_PRECONDITION` for a place (`nqn`, `ns_idx`)
a transfer still names as its origin, and for a td that a transfer's
origin namespace lies on (Transfers, The origin is its td's only
namespace). Defaults: an empty `dev_uuid` is a generated RFC 4122 version
4 uuid, an empty `dev_nguid` a generated random NGUID in hex, neither
compared. Callers supply both only when the namespace must impersonate an
existing one — the transfer and clone flow of Transfer + clone = cross-SP
live migration. Across pools the gateway compares nothing, since that flow
makes the destination pool's namespace with the source's identity; two
namespaces of one identity on one controller node leave the second without
its gate, an error row that names the cause (`cnagent.md` CN49).
`suspended` is stored as sent (the proto3 default false); true creates the
namespace already suspended (Namespace suspend semantics), which is how the
clone destination namespace of Transfer + clone = cross-SP live migration
is created.
Action: STM: `ns_id` from `next_id`; append to the subsystem a `Namespace`
with `ns_id`, `ns_idx`, `td_id`, `dev_uuid`, `dev_nguid` and `suspended`
as requested, bump `SpRev`. Reply `ns_id`. `ns_idx` is the NVMe NSID.
Every cntlr makes the namespace's gate, whose UUID is the namespace's,
over the td's volume on the primary and with no base on a standby, and the
namespace over the gate (Primary cntlr). ANA group ids are not stored —
each namespace is the one member of an ANA group of its own, whose id is
its `ns_idx`, so a role change sets the listener's ANA state for that
group alone. Several namespaces may lie on one td: each has a gate of its
own over the td's volume (`cnagent.md` CN49), and to a host they are
devices of their own over the same blocks; dnv orders nothing between
them.

**DeleteNamespace** — Errors: of the NQN rules of Common validation the
`nqn` gets the length check alone; `NOT_FOUND` nqn or `ns_idx`;
`FAILED_PRECONDITION` while a transfer names the namespace as its origin
(Transfers). Action: STM: remove the `ns_idx` entry, bump `SpRev`. Reply
`ns_id`.

**UpdateNamespaceDev** — repoints the namespace at another td
(`td_name`), for example to expose a snapshot in place of the origin.
Errors: `NOT_FOUND` nqn, `ns_idx` or td; `FAILED_PRECONDITION` while a
transfer names the namespace as its origin, for a td a transfer's
origin namespace lies on (Transfers), and for a td whose `size` is not the
size of the td the namespace points at, the message naming both sizes.
STM: update `td_id`, bump `SpRev`; the primary gives the namespace's gate
the new td's volume as its base, the namespace and its identity
unchanged, so the switch is invisible to the host at one size. Reason for
the size rule: the host keeps the size it read, so a smaller td would fail
the host's IO past its end, and telling the hosts of a new size belongs to
growing a volume, a step dnv does not have. A snapshot of the namespace's
td takes that td's size (Thin devices), so it passes. The namespace holds
its td by `td_id`, which no key names, so a plan walks `td_name_list` for
it in a read-only snapshot, and the deciding STM reads that one td, after
checking that the namespace still points at it, and plans again when it
does not (`gateway.md` GW9): a walk inside the STM would compare every td
of the pool and pass `EtcdMaxTxnOps` toward `MaxTdCntPerSp`. Reply
`ns_id`.

**UpdateNamespaceSuspended** — STM: set `suspended`, bump `SpRev`, also
when the stored flag already equals the requested one, since the
choreography below relies on the bump reaching the cntlrs. Suspended ⇒
every cntlr parks the namespace: its ANA state inaccessible, its gate
failing every IO and its queue drained (Namespace suspend semantics);
resumed ⇒ the reverse. The transfer and clone choreography of Transfer +
clone = cross-SP live migration uses it. Reply `ns_id`.

### Clones

`DeleteClone` latches, or the sp worker latches once the primary's report
shows the clone detached from its source (`dnv-worker.md` CLD13), and the
sp worker drains (`dnv-worker.md`, The clone drain). Every clone mutator
but `DeleteClone` — `UpdateCloneTrConf` and `AppendCloneBitmap` — fails
`FAILED_PRECONDITION` when `Clone.deleting` is true (`dnv-worker.md` CLD1);
`CreateClone` needs no check of its own, the surviving `Clone` key keeping
same-name creation refused until the drain's last transaction
(`DeleteClone` below says with which code).

```mermaid
flowchart BT
    subgraph pc["Primary Cntlr — clone destination"]
        SRC["clone source controller<br/>(multipath, the cntlr's clone-source host NQN)"]
        V0["member view 0"]
        V1["member view 1 …"]
        LV0["slice 0 store: the volume's lvol,<br/>its external parent a view"]
        LV1["slice 1 store: the volume's lvol …"]
        ST["stripe"]
        G["namespace gate"]
        T["host-facing subsystem"]
        SRC --> V0
        SRC --> V1
        V0 -.->|"reads of clusters not yet copied"| LV0
        V1 -.-> LV1
        LV0 --> ST
        LV1 --> ST
        ST --> G
        G --> T
    end
    XS["source NVMe-oF namespace<br/>(e.g. a transfer's XferNqn)"] ==> SRC
    T ==>|"ANA optimized"| H["host"]
    G2["leg controllers, mirrors, concats"] --> LV0
    G2 --> LV1
```

*Fig. `090Clone` — while a clone fills a td, each slice's lvol of the td
reads a cluster it does not hold yet from the source, through the source's
controller and, for a pool of several slices, a member view that maps the
source onto that slice; the hydrator copies the clusters the source holds
into the lvols in the background, and the clone detaches from the source
once its copy is whole.*

**CreateClone** — Errors: `INVALID_ARGUMENT`, judged before any read, when
`src_tr_conf` is empty or longer than `MaxCntlrCntPerSp` or has an entry
that is empty, has a member left blank or names a transport dnv does not
take (Common validation), `src_nqn` is invalid or lies in the dnv
namespace and is no transfer NQN (Common validation), `src_ns_idx` is zero
or `NvmeNsidAll`, neither of which names one namespace of the source (the
primary reads the source namespace by this nsid; a transfer's is 1,
Transfers),
`src_slice_cnt` is outside one to `MaxSliceCntPerSp` (unlike
`CreateStoragePool`'s own `slice_cnt`, a `src_slice_cnt` of zero is
refused, not defaulted — it describes a source that already exists),
`src_stripe_unit` is not a power of two from `MinStripeUnit` to
`MaxStripeUnit` or its product with `src_slice_cnt` is over
`MaxNvmeTcpCmdBytes`, `src_cluster_size` is not a power of two from
`MinStoreClusterSize` to `MaxStoreClusterSize` — a pool's own bounds, so
that every pool this cluster accepts is a legal source —, or `hydrate_conf`
breaks its bounds (Common validation); `INVALID_ARGUMENT` when the source
is a transfer of this cluster and `src_slice_cnt`, `src_stripe_unit` or
`src_cluster_size` differs from its pool's own, the pool read by the NQN's
pool id and the message naming both, since a number within the bounds but
wrong would map the source's has-data bitmap onto the wrong clusters (a
source of another cluster, outside dnv's names, or of a pool that is gone
keeps the caller's numbers); `RESOURCE_EXHAUSTED` at `MaxCloneCntPerSp`;
`ALREADY_EXISTS` clone key; `NOT_FOUND` `dst_td_name`;
`FAILED_PRECONDITION` for the destination td already targeted by another
clone, for a destination td that a transfer's origin namespace lies on, the
message naming the transfer, as the clone would fill it under the
transfer's export, which would serve its holes (Transfers), and for a
destination with a snapshot not yet `created` (Thin devices) — a slice of
it taken after the copy began would hold part of the copy, the message
naming the snapshot. Defaults: `hydrate_conf` per Common validation,
resolved and stored concrete; `auto_resume` as sent.
Precondition (not verifiable by the control plane, [D3]; the primary
checks it): the destination td must be **empty** — freshly created and
never written, with no snapshot; a cluster the source does not hold is not
copied, so it would read the destination's own data. The primary refuses a
clone whose destination holds data in any slice or has a snapshot: an
error row on the clone (`RES_REASON_CLONE_REFUSED`), nothing copied, the
volume built as one with no clone and serving what it holds
(`cnagent.md` CN14). And the source's size must be the destination's; the
primary refuses any other, with the same error row on the clone
(`cnagent.md` CN18). A refused clone's `auto_resume` unparks nothing
(Namespace suspend semantics): a namespace stored `suspended` stays parked
while the clone is refused. The clone's forced delete clears that flag
(`DeleteClone`, below), and the namespace then serves the volume as it is,
so such a namespace is deleted first. A volume's size splits into whole
clusters per slice (Thin devices), so a source of its size gives each
slice's lvol whole clusters
of external parent, as SPDK's blobstore needs. Action: the refusal of an
uncreated snapshot walks every td of the SP, so a planning snapshot makes
it, with every other refusal, and the deciding STM runs the refusals of
what it reads again and holds the plan to the pool's `sp_id` and revision
instead (`gateway.md` GW9). It checks
the `sp_id` for the reason `DeleteThinDevice` does (Thin devices): a pool
created again under the same name starts its `SpRev` at one, so its
revision alone could match the plan's, while its tds are ones the plan's
walk never read. STM: take `clone_id` from `next_id`; write the `Clone`
with the source's addresses, NQN, namespace and geometry, `dst_td_id`, the
resolved `hydrate_conf` and `auto_resume`; append to `clone_name_list`,
bump `SpRev`, and, for a source that is a transfer of another pool of this
cluster, that pool's `SpRev` too: its worker derives the hosts the
transfer admits from the clones of it (Transfers). No DN and no CN is read
or charged: the copy lands in the destination volume's own lvols. Reply
`clone_id`.

On the primary cntlr the clone's build ends in the stack of fig. `090Clone`.
The primary attaches the source's controller, over every path of the source
— the listeners of the source pool's current cntlrs for a transfer of this
cluster, which the worker derives when it builds the request
(`SyncupCntlrRequest.clone_id_to_src_paths`), else `src_tr_conf_list` — as
the cntlr's clone-source host NQN (`dataplane.md` DP21), which carries no
term, so a failover of the destination pool leaves it valid; it makes each
slice's lvol of the destination a clone whose external parent is the
source's namespace `src_ns_idx`, through a member view of the source for a
pool of several slices (an lvol made before the clone, empty, is given that
parent), so the volume serves at once, every cluster the lvol does not hold
yet read from the source. It sets those parents only for a clone whose
record is not `parented`, and only in a pass that finds every slice's store
up and no slice refused (Precondition, above); once every slice's lvol is
an esnap clone of the source, the primary reports the clone `parented`
(`CntlrInfo.CloneInfo`), and the sp worker writes `Clone.parented`
(`dnv-worker.md` CLD15), which is never cleared. The hydrator then copies the clusters the source
holds, `hydrate_conf.batch` clusters a call and `hydrate_conf.pause_ms`
apart, skipping every cluster the clone's has-data bitmap marks as never
written (AppendCloneBitmap, below), makes a final check, and detaches the
lvols from the source under the suspend of every gate of the volume, after
which the volume needs its source no more and the primary reports the clone
`detached` (`CntlrInfo.CloneInfo`, with the clusters copied of the clusters
to copy). The primary detaches only a clone whose record is `parented`, or
one being deleted. Each destination-td namespace that is not effectively
suspended serves through its gate meanwhile; `auto_resume` is what
overrides a stored `suspended` true (Namespace suspend semantics). A new
primary attaches the source again before the stores load, so the lvols
open with their parent, and the hydrator resumes from the clusters the
lvols already hold, so the copy goes on from where it stopped (Clone metadata
durability); a slice of a `parented` clone whose lvol has no external
parent is a detached slice, which no primary gives a parent again. Below
`SP_LEVEL_NO_CLONE` the hydrator runs; at that level and above it does not,
and the copy waits.

Admission: `MaxCloneCntPerSp` binds, and nothing on a DN or a CN does.

**DeleteClone** — Errors: `FAILED_PRECONDITION` when `force` is false and
the copy is not proven whole — checked outside the STM through
`GetCntlrInfo` of the primary, whose typed clone state
(`CntlrInfo.clone_id_to_clone_info`) must read the clone `detached`, which
the primary reports only once every cluster is copied and its final check
has held; it answers from the agent's latest observation of the cntlr
(Live-state reporting); an unreachable agent is `FAILED_PRECONDITION` too,
and so is an SP with no primary cntlr while `force` is false (nobody to
prove the copy with). An observation is proof enough because a copy only
advances: one that lags the node shows no more of the copy than the node
holds, so the worst a late observation gives is a refusal the caller
repeats; an agent that holds no observation of the cntlr yet reports no
clone state, which refuses. A delete of a clone whose `deleting` is
**already** true returns OK with no writes, no revision bump and **no
agent call**, with or without `force`; a stale revision token is still
`ABORTED` ahead of it (`dnv-worker.md` CLD3). Action: the deciding STM
latches and writes nothing beyond the latch (`model.LatchClone`):
`Clone.deleting` true, `suspended` false on every namespace whose `td_id`
is the clone's `dst_td_id`, and one `SpRev` bump. It does not delete the
`Clone` key, touch a chunk key or shrink `clone_name_list`: the key and its
list entry survive until the drain's last transaction, and the resume
rides the latch so that it and the clone's `deleting` flag in the cntlrs'
requests land in one bump (`dnv-worker.md` CLD4); `gateway.md`, Clones
carries the two phases out. With `force` the primary then detaches the
volume from its source without the final check: the volume keeps the
clusters copied and reads zeros in the others, and the clone's record
goes once the primary has reported that detach, or once the volume is
deleted (the teardown, below).
Reply `clone_id`.

**The worker's latch.** The sp worker latches a clone itself once the
current primary's latest report shows it detached, by the proof above,
with the same transaction, `model.LatchClone` (`dnv-worker.md` CLD13):
every clone, with no flag. Reason: a detached clone needs its source no
more, and its record keeps its source's transfer from being deleted
(Transfers) and its paths and hosts in two pools' requests. So a clone
leaves by itself once its copy is whole, its destination's namespaces
resumed; `DeleteClone` without `force` starts the same latch at once, and
with `force` stops a clone whose copy is not whole, whose destination then
holds the clusters copied so far and reads zeros in the others once the
primary has detached it. A `DeleteClone` of a clone the worker
latched is the no-op above, and of one whose drain removed it
`NOT_FOUND`, as for every absent object; one whose clone was drained and
created again under the name between its first read and its deciding STM
is `ABORTED`, with or without `force`, as what that read found, the proof
included, is of the old clone. A call that needs a live clone —
`AppendCloneBitmap`, `UpdateCloneTrConf` — may likewise find a whole
copy's clone `deleting` or gone; the copy needs neither then.

The teardown is the sp worker's clone drain (`dnv-worker.md`, The clone
drain): from the first post-latch fan-out the clone stays in every cntlr's
`clone_list`, flagged `deleting`, and out of the primary's chunk-push
plans, while the pool holds its destination. The primary stops its
hydrator, detaches every slice's lvol from the source under the suspend of
the volume's gates — without the final check for a copy that is not whole
—, drops the member views and the source controller and reports the clone
`detached` (`cnagent.md` CN52), at every level that keeps the stores, and
a new primary attaches the source before its stores load and detaches
likewise. Only then, or once the clone's volume is deleted,
does the worker delete the chunk keys in batches and then the `Clone` key
together with its `clone_name_list` entry, and the cn agent's sweep
removes the clone's has-data files (Teardown by sweep; `dnv-worker.md`
CLD5, CLD9, CLD14). The record is what keeps the source's paths, and its
transfer's admission and existence (Transfers), for as long as the volume
may read the source. A volume whose lvol opened without its source cannot
be detached until the source is back and the primary has loaded the store
again (`cnagent.md` CN52, Known limits); its clone waits for that, as one
of a pool with no primary or at a level that keeps no store waits for a
primary or a level that keeps the stores, and the volume's delete ends
every such wait.

Consequences, all of them following from the `Clone` key and its
`clone_name_list` entry surviving until the last transaction: `DeleteClone`
returns while the clone still exists, so an observer polls `GetClone` until
`NOT_FOUND`; a same-name `CreateClone` keeps failing until then —
`ALREADY_EXISTS`, or `RESOURCE_EXHAUSTED` on an SP the surviving entry
holds at `MaxCloneCntPerSp`, that ceiling being the length of
`clone_name_list` and checked ahead of the name, which is also why an
**unrelated** `CreateClone` on a full SP fails for the whole drain; a
second `CreateClone` onto the **same** destination td keeps failing
`FAILED_PRECONDITION`, because that scan walks `clone_name_list`;
`DeleteThinDevice` of a deleting clone's destination td is accepted once
no namespace lies on it, and ends the wait for the primary's detach: the
worker drains a clone whose volume is deleted (Thin devices;
`dnv-worker.md` CLD14); and `DeleteStoragePool` keeps refusing while any
clone drains — its refusal names the first kind of object the pool still
holds, checking thin devices first. A top-down teardown is therefore:
delete the clone; poll `GetClone` until `NOT_FOUND`, deleting the clone's
volume first where the primary's detach does not come, which lets the
drain end; then delete the td, unless it is gone already, and the SP.

**GetClone** — STM read.

**UpdateCloneTrConf** — Errors: `INVALID_ARGUMENT` for the list rules of
`CreateClone`'s `src_tr_conf`; `NOT_FOUND` clone; `FAILED_PRECONDITION`
while the clone's `deleting` is true. STM: replace `src_tr_conf_list`, bump
`SpRev` (used when a source outside this cluster moved); the primary's
source controller takes the new paths, and a path the list does not hold goes.
The list is a replacement and never a merge, so no later pass connects a
gone address again. A source that is a transfer of this cluster needs no
call: its paths are derived from its pool's cntlrs (CreateClone, above).

**AppendCloneBitmap** — Errors: `FAILED_PRECONDITION` when the clone's
`deleting` is true (`DeleteClone` is the only RPC allowed to act on a
deleting clone, and a racing append could otherwise write a chunk key
behind the drain — which is also what makes the drain's final emptiness
guard stable, `dnv-worker.md` CLD1); `INVALID_ARGUMENT` empty `bitmap`;
`INVALID_ARGUMENT` a `bitmap` longer than `CloneBmChunkBytes` (stateless,
judged on this request alone); `INVALID_ARGUMENT` `src_slice_idx` at or
above `Clone.src_slice_cnt`; `INVALID_ARGUMENT` `bm_idx` at or above
`MaxCloneBmCnt`; `INVALID_ARGUMENT` an optional `src_start_cluster` sent
beside a `bm_idx` other than zero or an `offset`, one that is not a
multiple of 8, one that falls past the last chunk, or one whose page would
cross the end of its chunk;
`FAILED_PRECONDITION`, naming the stored chunk's length,
when the optional `offset` is present and is neither that length nor the
place where the same bytes already stand; `RESOURCE_EXHAUSTED` when the
stored chunk plus the new page would exceed `CloneBmChunkBytes` — the
chunk's ceiling reached by previous appends.
A request that carries `src_start_cluster` takes its place from it, the
first cluster of the source slice the page covers, as the bitmap read's
reply names it: the chunk and the offset its bit falls on, byte
`src_start_cluster`/8 of the slice's bitmap in chunks of
`CloneBmChunkBytes`, as if it carried that `bm_idx` and `offset`, so a
caller that copies the reply's place cannot put the page at a wrong one.
Action: STM: append the bytes to the `CloneBitmap` key of
(`src_slice_idx`, `bm_idx`) (created if absent), bump `SpRev`. The `Clone`
record is not rewritten. A request that carries `offset` appends only at
the stored chunk's length, and when its bytes already stand at the offset
it names it answers OK and writes nothing, no revision bump included,
judged before the ceiling: a page whose answer was lost can be sent again
and the chunk's later bits stay where they are. Without `offset` the page
lands at the chunk's end whatever was sent before (Known limits). These
are the **source bitmaps**: bit *k* of source slice `src_slice_idx`
covers one cluster of `src_cluster_size` bytes of that slice's store, and
**1 = the source holds no data there, so the cluster is skippable**
(Has-data bitmap math). Read
as this paragraph says below, they are a pure optimization delivered
through `PushCloneBitmap` (Bitmap push protocol): a bit that arrives only
spares the copy of a cluster the hydrator has not copied yet, and a
cluster no bit marks is copied, so the copy never depends on them. **The
gateway reads a source bitmap only once no namespace of the pool can write
the source**: `GetThinDeviceBitmap` is refused until the source pool's
primary reports every namespace on the thin device parked and drained
(Bitmap reads); a transfer's own export is not checked (Known limits).
For a transfer's origin, the only namespace of its volume (Transfers),
that is once the primary has applied the transfer's `auto_suspend` park of
it, which can be after `CreateTransfer` has replied; a thin device no
namespace exports is read at once. A page read while the source still
took writes would mark as never written every cluster the source wrote
afterwards, and the clone would read zeros there. A source that keeps
taking writes, one under a transfer with `auto_suspend` false among them,
gets no bitmap and is copied whole. A thin device a clone fills is
refused too, as its clone still writes it.

A slice's bitmap is split into up to `MaxCloneBmCnt` fixed-capacity chunks
of `CloneBmChunkBytes` each: chunk (s, b) holds the bytes of source slice
s's bitmap from offset b·C on, at most C of them, C being
`CloneBmChunkBytes`. Positions across chunks are fixed by `bm_idx` alone —
no chunk's meaning depends on any other chunk's existence or length — so a
caller may append to any (s, b) at any time, in any order, and may leave
chunks unsent entirely; an absent chunk is semantically all-zero
(all clusters holding data) and a short chunk's missing tail reads as
holding data, both the safe direction. **Within** one chunk a page lands
at the chunk's current length, so the pages of one chunk must arrive in
slice-bitmap order — the per-slice append contract scoped down to a chunk,
which exists because callers page the source bitmap through
`GetThinDeviceBitmap` and because etcd values are size-limited. A chunk
already pushed and acknowledged may keep growing ([D8]).

The `Clone` record carries no chunk count: the set of a clone's chunks is
the set of its `CloneBitmap` keys (Key table), which is what the drain and
`PushCloneBitmap` read.

### Transfers

```mermaid
flowchart BT
    subgraph prim["Primary Cntlr (source SP) — transfer active"]
        VOL["volume of the origin td<br/>(stripe, or the lvol of one slice)"]
        XG["transfer gate"]
        NX["transfer subsystem<br/>XferNqn"]
        NG["origin namespace gate<br/>(parked)"]
        NP["host-facing subsystem<br/>(origin namespace)"]
        VOL --> XG
        XG --> NX
        VOL -.-> NG
        NG --> NP
    end
    subgraph stby["Standby Cntlr (source SP)"]
        XGS["transfer gate<br/>(no base)"]
        NXS["transfer subsystem<br/>XferNqn"]
        NGS["origin namespace gate<br/>(no base)"]
        NS2["host-facing subsystem"]
        XGS --> NXS
        NGS --> NS2
    end
    NX ==>|"NVMe-oF, admitted hosts = the destination cntlrs' clone-source hosts"| DST["destination SP primary's clone"]
    NXS -.->|"ANA inaccessible"| DST
    NP -.->|"ANA inaccessible"| H["hosts"]
    NS2 -.->|"ANA inaccessible"| H
```

*Fig. `100Transfer` — after `CreateTransfer` with `auto_suspend` true the
origin namespace is parked everywhere; the transfer subsystem, whose gate
fails writes, is the only live reader of the bytes, served by the primary.*

**CreateTransfer** — Errors: `ALREADY_EXISTS`; `RESOURCE_EXHAUSTED` at
`MaxXferCntPerSp`; `NOT_FOUND` for an `ori_nqn` or an `ori_ns_idx` the SP
does not hold; `FAILED_PRECONDITION` for an origin whose td another
namespace of the SP also lies on (below), and for an origin whose td is a
clone's destination, for as long as the clone's record exists, the message
naming the clone: the transfer would export a volume whose copy is not
whole, the clusters the clone has not copied yet included;
`INVALID_ARGUMENT` for the NQN rules of Common validation on `ori_nqn`,
the dnv-namespace one included, and for the host-NQN rules on
`allowed_hosts`, where callers put the hosts of a destination in another
cluster. Action: STM: `xfer_id` from `next_id`, write the `Transfer`,
append the name to `xfer_name_list`, bump `SpRev`; reply `xfer_id`. Every
cntlr builds the transfer: the primary a transfer gate whose base is the
origin td's volume, exported as subsystem `XferNqn` on its listener — one
namespace, nsid 1 in ANA group 1 whatever the origin's `ori_ns_idx`, so a
clone of the transfer names 1 as its `src_ns_idx`, with the nguid and uuid
of `common.XferNsIdentity`, made from the
cluster, pool and transfer ids, the cntlids of its slot, and as admitted
hosts the record's `allowed_hosts` and the clone-source host NQNs of every
cntlr of each pool of this cluster that clones from the transfer, which the
worker derives when it builds the pool's request
(`SyncupCntlrRequest.xfer_id_to_clone_hosts`), so that a destination pool
of this cluster needs no host list kept by hand and a failover or a new
cntlr there needs no call; an empty list admits no host —, and each
standby the same subsystem over a gate with no base, its ANA state
inaccessible (fig. `100Transfer`, right half). Reason for an identity of
its own: a host of the volume holds the origin's uuid and nguid, and a
Linux host refuses, over fabrics, a namespace whose uuid or nguid another
subsystem of the machine holds (the NVMe host core's check of duplicate
ids); every cntlr derives the same identity, so a destination that connects
through several of them still sees one device ([D2]).
Iff `auto_suspend`, the origin namespace is effectively suspended on every
cntlr (Namespace suspend semantics): each cntlr, the primary included,
parks it — its ANA state inaccessible, its gate failing every IO and its
queue drained —, each from its own request, so the destination clone is the
only reader of the bytes and nothing writes them.

While a transfer lives its origin is the transfer's: every cntlr builds
its transfer from the origin namespace, the primary's transfer gate taking
the volume of the origin's td as its base, so `DeleteNamespace` and
`UpdateNamespaceDev` of the origin are refused `FAILED_PRECONDITION`, and
`CreateNamespace` refuses the place (`ori_nqn`, `ori_ns_idx`) while a
transfer names it. Reason: a deleted origin leaves every cntlr reporting
the transfer in error and the destination reading errors, and a repointed
one moves a live copy to another td, so a clone would end as a mix of two
devices with no error; a new namespace at a place a transfer still names
would become that transfer's origin unasked. The guard reads the pool's
transfer list and each listed transfer in the same STM; a transfer created
or deleted meanwhile rewrites that list, so the commit fails and the STM
runs again.

**The origin is its td's only namespace.** A transfer's origin is the only
namespace of the SP on its td while the transfer lives: `CreateTransfer`
refuses an origin whose td another namespace lies on, and
`CreateNamespace` and `UpdateNamespaceDev` refuse a namespace onto a td a
transfer's origin lies on, each `FAILED_PRECONDITION`. Reason: the
transfer parks the origin namespace alone, so host writes through a second
namespace of the td would change the source in the middle of the clone's
copy, which the clone misses with no error. Each check reads the pool's
transfers and their origins' subsystems, or the pool's subsystems, all in
the same STM.

`UpdateNamespaceSuspended` stays allowed: a suspend parks only the origin's
own namespace, and the volume the primary's transfer gate serves does not
change.

**DeleteTransfer** — `force` false **finalizes** a completed hand-over:
the STM additionally sets `suspended` true on the origin namespace, so the
source stays parked after the transfer record disappears. `force` true
**aborts**: `suspended` is left false, so the next syncup restores normal
service (the origin's gate out of its park, its ANA state optimized).
Errors: `FAILED_PRECONDITION`, with or without `force`, while
a clone record of this cluster names the transfer as its source,
`deleting` or not, the message naming the clone and its pool: until the
primary of the clone's pool has detached the clone's volume from the
source, the clusters its copy has not reached yet read the source, and
would read errors with no way back. The record goes only by the clone
drain, which runs once the primary reports that detach or once the volume
is deleted (Clones; `dnv-worker.md` CLD14). The worker latches
a clone once it has detached, and `DeleteClone` latches one at once, with
`force` for a copy the operator abandons, so an abort runs `DeleteClone`
with `force` first, polls `GetClone` until `NOT_FOUND`, then runs
`DeleteTransfer` with `force`. No record links a transfer to its clones,
so they come from one range over the cluster's clone records before the
deciding STM, which re-plans when the pool's revision moved since that
read (`gateway.md` GW9): a clone created since bumped it, and so did the
drain's last transaction of one that went (Clones). Action:
STM: remove the name from `xfer_name_list`, delete the `Transfer`, set
`suspended` when finalizing, bump `SpRev`; a missing origin subsystem or
namespace on the finalize path is skipped, not an error (`gateway.md`
GW16); the cntlrs drop the transfer subsystem and its gate. Reply
`xfer_id`.

**GetTransfer** — one STM read. **UpdateTransferHosts** — STM: replace the
record's own `allowed_hosts`, bump `SpRev` (a destination in another
cluster changed its hosts); a destination pool of this cluster needs no
call, its clone-source hosts being derived (CreateTransfer, above).

### Migrations

The data-plane procedure is under Migration. A migration moves one leg of
a slice's group to another disk node while the volume keeps serving: a new
leg on the destination, which the primary's mirror takes in the old leg's
place by its replace, the copy running through the primary. It is a
repair of a healthy leg, by the same mechanism (Repairs).

**CreateMigration** — Errors, in this order, every one but the last
answered before the scan for a DN: `RESOURCE_EXHAUSTED` at
`MaxMigrCntPerSp`; `ALREADY_EXISTS` for a name already in `migr_name_list`,
so a re-send of a created migration hears it rather than a refusal of its
leg or a scan's shortfall, unless that migration filled the pool to
`MaxMigrCntPerSp`, when the ceiling answers first; `FAILED_PRECONDITION`
when `sp_level` is at or above `SP_LEVEL_NO_MIRROR`: from there up no
mirror is built, so a migration would never copy and a cancel without
force would never end it; `NOT_FOUND` when `src_side_id` is in no leg of a slice's
group — a repair's or a migration's new leg is no leg of its group before
its finish, so its side is not found (Repairs); `FAILED_PRECONDITION`
when the group has a repair or a migration, the message naming it: a
group's legs change one at a time; `RESOURCE_EXHAUSTED` when no DN is a
candidate (Per-operation allocation).

Action: a planning snapshot makes the refusals above and reads the group;
allocate one DN for the new leg (Per-operation allocation), the group's
DNs black-listed and their locations kept out at tier 1. The deciding STM,
`model.CreateMigration`, makes the checks again, drops a pick when the
group, as it reads it, occupies a DN the plan's read did not, as a changed
candidate, and the scan and the STM re-run as a unit from a fresh read of
the group (`gateway.md` GW9): the scan's black list and tier-1 locations
come from that earlier read, so a new leg hung off the group since could
put the pick on its DN or in its failure domain; it re-validates the pick
itself, a DN deleted, disabled or short of extents since the scan reading
as changed too. In the STM: the `migr_id`, the new leg's leg id and its
side id from `next_id`, in that order; a `Migration` written with
`migr_id`, `src_side_id`, `dst_side_id`, its `new_leg` — a full leg with
the group's next free `leg_idx` and one `Side` on the destination DN, its
`addr_port`, `nvme_tr_conf` and `dn_id` copied from the DN and
`provisioned` false ([D15]) —, `state` `MIGR_STATE_COPYING` and
`try_to_abort` false, its name appended to `migr_name_list`; the
destination DN's bookkeeping — the side in its `side_ptr_list`, the
group's `ext_cnt` taken from its `free_ext_cnt`, its capacity key per
Capacity index keys, its `DnRev` bumped —; a `SpRev` bump, since every
cntlr's request carries the migration. Reply `migr_id` and `new_leg_id`.
The destination makes the new side and the sp worker flips it provisioned
(Side provisioning protocol); the primary then attaches the new leg, once
its side confirms the pool's fence, and replaces the old leg with it, the
old leg serving as a member until the replace has made the new leg
healthy (Migration).

**Admission.** The DN candidate scan covers the extents. A migration
charges no CN: the new leg takes the old leg's place, so the pool's
footprint does not change. `MaxMigrCntPerSp` bounds the migrations of one
pool, and a group has at most one repair or migration at a time.

**The state.** The sp worker alone writes `Migration.state`, from the
primary's typed reading of the group's mirror (`MirrorInfo`, in
`CntlrInfo.grp_id_to_mirror_info`): `MIGR_STATE_COPYING` moves to
`MIGR_STATE_WHOLE` once a report shows the mirror running with the new
leg's slot healthy and no slot holding the old leg, and to
`MIGR_STATE_ABORTED` once a report answering a request that carries the
abort flag shows the mirror running with no slot holding the new leg. No
state follows those two.

**FinishMigration** — Errors: `FAILED_PRECONDITION` unless the migration
is `MIGR_STATE_WHOLE`: an aborted one is to be cancelled, which gives its
new side back, and a copying one is not whole yet, `GetMigration` showing
the copy; decided from the record before the deciding STM, and again in
it (`model.FinishMigration`). With the pool's primary, the primary's
latest report then proves the finish again, between the planning read and
the deciding STM: `FAILED_PRECONDITION` when the primary's agent does not
answer, answers a code or holds no observation; and, when its report lists
a mirror of the group that is not stopped or being deleted, asking again
while the report is of a revision below the pool's or that mirror does not
run (starting, stopping, frozen), and naming both slots when the running
mirror does not hold the new leg healthy and the old leg in no slot. A
report with no mirror of the group, or one stopped or being deleted,
whatever its revision, and a pool with no primary leave the stored state
to decide. `ABORTED` when the pool or the migration of
that name at the decision is another one than the first read found, by
its id, and, once a report was read, when the pool's revision moved since
the planning read, whatever the token (`gateway.md` AG4). There is no
forced finish. Reason: the sp worker writes `MIGR_STATE_WHOLE` only from a
report of the running mirror holding the new leg healthy and the old leg
in no slot, which is the copy's proof, but the record trails the mirror: a
forced start from the old leg after the state became WHOLE runs the mirror
on the leg the finish frees, which a mark may not name (Repairs,
ForceStartGroup) but a mark written before the migration became whole, a
start the agent made then, or a record that lost a write can still leave.
The running mirror's report is the proof the finish acts on, so a finish
never frees a copy the mirror still needs; a migration that never becomes
whole is ended by a cancel, a forced one when the group's mirror does not
run (CancelMigration, below). A finish with no running mirror decides on the
stored state, and frees the old leg's side: with the new leg and the
group's other legs lost that side holds the last, stale copy, so a whole
migration of a group that does not run is not finished (`operations.md`).
The sp worker's finish ahead of a leg repair makes the same test on the
report it holds (`dnv-worker.md` AR8). Action: STM: the
new leg takes the old leg's place in the group's `leg_list`, with its
`leg_idx`; the old leg's side goes back to its DN (pointer out, extents
back, capacity key per Capacity index keys, `DnRev`); a forced-start mark
that names the old leg and every lineage confirmation of it leave the
group with it; delete the `Migration` and remove the name from
`migr_name_list`; bump `SpRev`. The old DN's agent sees the pointer
disappear and removes the side's export and lvol. It takes a pool at any
level that is not being deleted. Reply `migr_id`.

**CancelMigration** — in two steps, as a repair's abort is (Repairs).
Errors: `FAILED_PRECONDITION` for a `MIGR_STATE_WHOLE` migration: its old
leg has left the mirror, so only the finish ends it; and, while the flag
is not yet set, when the group's forced-start mark names the new leg.
Action: on a `MIGR_STATE_COPYING` migration the STM sets `try_to_abort`
and bumps `SpRev`; a flag already set is answered OK with no write and no
bump. The primary then fails the new leg while its copy runs, and the sp
worker moves the migration to `MIGR_STATE_ABORTED` once its report shows
the new leg in no slot (The state, above); a new leg the replace has
already made healthy stays, and the migration ends `MIGR_STATE_WHOLE`
instead, for `FinishMigration`. On a `MIGR_STATE_ABORTED` migration the
STM ends it: the new leg's side goes back to its DN (pointer out, extents
back, capacity key, `DnRev`), the record and its name go, and `SpRev` is
bumped — the write the sp worker's pass makes too. Reason for the two
steps: the record trails the mirror, so a cancel judged from the record
alone could free the only up-to-date copy, on a one-leg pool every write
acknowledged since the replace. It takes a pool at any level that is not
being deleted. Reply `migr_id`.

With `force` it ends a `MIGR_STATE_COPYING` migration whose group's
mirror does not run, where neither `MIGR_STATE_WHOLE` nor
`MIGR_STATE_ABORTED` can ever be written: the group's healthy leg is away
for good, the pool has no working primary, or the pool sits at
`SP_LEVEL_NO_MIRROR` or above. It is two-phase (`gateway.md` AG4): the
planning read finds the group of the moved side and the pool's primary,
and, outside any transaction, one `GetCntlrInfo` to the primary decides.
The cancel goes on when the pool has no primary; when the primary gives no
reading — its agent does not answer, answers a code other than OK and the
leftover code, an agent that is starting among them, or holds no
observation —; or when its report answers a request at or past the pool's
revision and shows the group's mirror not running: no entry, stopped,
frozen or being deleted. It is refused, `FAILED_PRECONDITION` with nothing
written, while the report shows the mirror starting, running or stopping,
the states in which it runs on its legs, at any revision, the message
naming the cancel without force; while the report shows it not running
but answers a request below the pool's revision, the message asking again;
and while the group's forced-start mark names the new leg, as the
unforced cancel is, since the end would drop the mark the operator chose
to start the group from. The deciding STM (`model.ForceCancelMigration`)
checks the state again and ends the migration as an aborted one ends — the
new leg's side back to its DN, every mark of the new leg dropped from the
group, the record and its name deleted, `SpRev` bumped — held to the
planning read's revision whatever the token: a pool that changed in
between is `ABORTED` and nothing is written. On a `MIGR_STATE_ABORTED`
migration it ends it as the unforced cancel does, reading no agent, and a
`MIGR_STATE_WHOLE` one stays refused: `MIGR_STATE_WHOLE` is written only
from a report of the running mirror that holds the new leg healthy and the
old leg in no slot, so the new leg is a member a cancel would free; the
finish ends it, and the pool's delete drains it. The reply of a forced
cancel that ended a copying migration carries `loss`: "the new leg may
hold the only whole copy of the group" and the condition that let it
through. The read and the write are not atomic: a mirror can start
between them with no bump of the pool, the window being the read's round
trip; a mirror that starts then holds the freed leg's slot, which the
primary's leg step takes out once the request no longer names the leg
(Migration). The sp worker never forces (`dnv-worker.md` AR8). What the
forced cancel risks is in Known limits.

**GetMigration** — one read-only snapshot reads the `SpConf`, the
`Migration`, the group whose leg it moves and the pool's primary; it
carries no token. Then, outside the snapshot, one `GetCntlrInfo` to the
primary, with no counters. The reply is the record as stored, its `state`
and abort flag included, which tells whether a finish or a cancel can end
it yet, and, from the primary's latest report, the group's `MirrorInfo`,
in which the new leg's slot shows the copy (its fill's mode, done and
total), with the report's stamp. The report is best effort: a pool with
no primary, an agent that does not answer and a report with no mirror of
the group leave the mirror and the stamp unset, and the record is
answered all the same.

**The copy.** No bitmap of the leg travels: the mirror fills the new leg
from its healthy legs, the regions to copy taken from the clusters the
slice's store uses, which the primary reads from its store (Migration).

### Repairs

A repair replaces one bad leg of a slice's group by a new leg on another
disk node: the pool's primary puts the new leg in the bad leg's place in
the group's mirror by the mirror's replace, the new leg filling from the
mirror's healthy legs (Terminology and object model); its stages, what the
primary and the sp worker do with it, its finish and its cancel are the
procedure Repair. A repair is a record of its own that names the bad leg,
which stays in the group's `leg_list` until the finish, and carries the new
leg, a full `Leg` with its one side, until the finish puts it in the bad
leg's place. The calls find `grp_id`, which is unique in the pool, among the
pool's slices; the repair records its slice (`Repair.slice_id`), and a group
never moves to another slice, so the record stays true for the repair's
life. A deleting pool is refused by every call that writes, by the rule of
`service Gateway` — RPC specifications, and its drain deletes its repairs
(`dnv-worker.md` SPD15). A call that writes carries the revision token
(`gateway.md` GW6). A call that the repair's stage does not allow is
refused `FAILED_PRECONDITION` with the stage in its message.

A group's legs change one at a time: a group with a repair or a migration
refuses `CreateRepair` and `CreateMigration` (Migrations), naming the open
one. Reason: the mirror replaces one leg at a time, and a second change
would race the first for its place in the mirror. The group's `rep_name`
names its repair, so the transaction that creates one checks the group
without a scan; a migration names its group through the side it moves.

A repair whose `rep_name` starts with the reserved prefix (Common
validation) is the sp worker's repair; any other is an operator's repair.
`CreateRepair` creates an operator's repair only: it refuses the prefix,
and the sp worker creates its own through the same model operation
(`dnv-worker.md` AR8). Two rules tell the kinds apart. First, the create's
level gate: a worker's repair is refused at an `sp_level` at or above
`SP_LEVEL_NO_STORE`, where reactions stop (Automatic reactions), and an
operator's at or above `SP_LEVEL_NO_MIRROR`, where no mirror is built for
the new leg to join (SpLevel). Reason: the worker's create is a reaction;
an operator's own call is no reaction, and it needs only a running mirror.
Second, the worker's create is refused while the group's
`operator_in_charge` flag is set (`model.ReasonGrpOperatorInCharge`), and an
operator's never is. Reason: the sp worker's pass holds its create under the
flag (`dnv-worker.md` AR8), and a pass built from a snapshot older than the
flag must not slip through. The other calls that address a repair take a
pool at every level and a repair of either kind, so that an operator can
still finish, abort or cancel any repair at the levels where reactions stop.

An operator takes a group over from the worker with the group's
`operator_in_charge` flag (UpdateGroupOperatorInCharge): they set the flag,
abort the worker's repair and cancel it once it is ABORTED, create their
own, finish it, and clear the flag. The flag may be set before the worker's
repair exists, and then the worker creates none. While it stands the worker
creates no repair of the group (`dnv-worker.md` AR8), asks for no scrub of
it (`dnv-worker.md` AR16), and withdraws no stuck grow of it (`dnv-worker.md`
AR6); an operator's own `WithdrawGrow` of the group is refused
`FAILED_PRECONDITION` until the flag is cleared (WithdrawGrow). Failover,
the grows and the other reactions run, and the pool's IO goes on, so a
level keeps its one meaning,
the layers of the pool it switches off (SpLevel). The worker still drives a
worker's repair that exists (`dnv-worker.md` AR8): its drive step may cancel
the aborted repair first, which the operator's cancel then meets as
`NOT_FOUND`, and a repair whose replace the mirror made whole before the
abort reached the primary stays and ends whole, finished by the drive step
or by the operator. Reason for the flag: without it the worker would create
its repair again at once after the cancel. An operator who has raised the
level to where reactions stop sets the flag before lowering it again, which
leaves the worker no pass in which to create its repair.

**CreateRepair** — inputs `rep_name`, `grp_id`, `bad_leg_id_list`, which
names exactly one leg, and `dn_selector`, the `NodeSelector` whose lists
filter the new leg's scan (Finding DN candidates, Per-operation
allocation). Errors, in the order a request meets them: `INVALID_ARGUMENT`
when `rep_name` breaks Common validation, the reserved prefix included,
when `bad_leg_id_list` holds other than one leg id, or when `dn_selector`
breaks its rule; the pool's resolution, deleting gate and token
(`gateway.md` GW5, GW6); `FAILED_PRECONDITION` at an `sp_level` at or above
`SP_LEVEL_NO_MIRROR`; `INVALID_ARGUMENT` for a pool of one leg per group,
whose new leg would have no other leg to be copied from, the message saying
to move a healthy leg with a migration; `ALREADY_EXISTS` for a name already
in `repair_name_list`; `NOT_FOUND` when `grp_id` is in no group of the
pool's slices; `FAILED_PRECONDITION` when the group has a repair or a
migration (above); `NOT_FOUND` when the bad leg is not in the group's
`leg_list`; `ABORTED` for a bad leg whose record holds other than one side,
a lost invariant; `FAILED_PRECONDITION` for a bad leg with no `err_epoch`,
the message saying to use a migration: a healthy leg is moved, which copies
it through the mirror while it serves, not repaired; and
`RESOURCE_EXHAUSTED` when no disk node is a candidate for the new leg
(Per-operation allocation). The leg's health is its epoch, which the sp
worker sets from the primary's report of the leg (`dnv-worker.md` HL2), so
the call reads no report.

Action. The new leg is one disk node, planned in every round from a fresh
read of the group (Per-operation allocation): the group's disk nodes are the
scan's black list and their locations its first tier, and the pick needs
room for the group's `ext_cnt`. The deciding STM is handed the disk nodes
that read found in the group, and refuses as candidate changed, so that its
caller plans the round again (`gateway.md` GW9), a group that holds a disk
node outside them and a pick deleted, disabled, not formatted or left short
of extents since the scan. It takes three ids from `next_id`, the `rep_id`,
the leg id and the side id in that order; the new `Leg` takes the next
unused `leg_idx` of the group and one `Side` written `provisioned` false
([D15]; Side provisioning protocol) that carries its disk node's `dn_id` and
NVMe/TCP listener; the disk node is charged the group's `ext_cnt` and its
pointer, with its capacity key and `DnRev`. The STM writes the `Repair`,
`REP_STAGE_CREATED` with `try_to_abort` false and its `slice_id`, sets the
group's `rep_name`, lists the name in `repair_name_list`, and bumps `SpRev`.
A new leg takes no controller node budget. Reply `rep_id` and `new_leg_id`.

**FinishRepair** — it frees the bad leg's side, so the replace must be
proven whole first, and only the primary's report knows that; the call is
two-phase (`gateway.md` AG4). Errors: the pool's resolution, deleting gate
and token; `ABORTED` for a stored `ClusterConf` that is not concrete, whose
bins the release's capacity keys need (`gateway.md` GW11); `NOT_FOUND` for a
name not in `repair_name_list`; `FAILED_PRECONDITION` for a stage other than
`REP_STAGE_STARTED`, naming the stage; `FAILED_PRECONDITION` for a pool with
no primary; and, outside any STM, `FAILED_PRECONDITION` unless the primary's
latest report (`GetCntlrInfo`, which answers from the agent's observation)
gives the repair's verdict whole (`CntlrInfo.RepairInfo.whole`: the new leg
healthy in the mirror and the bad leg gone from it), when the primary's
agent does not answer (`gateway.md` AG3), and when the report's `revision`
is below the pool's, naming both, as such a report may describe the mirror
from before the pool's last change; then, in the STM,
`FAILED_PRECONDITION` when the repair under the name carries another
`rep_id` than the one the planning snapshot read (`repair id changed`: a
repair cancelled and made again under the name meanwhile). A report only
ever shows less of a copy than the node holds, and the pool's revision only
moves on, so its proof is one the caller can trust and its refusal one the
caller repeats. Action: the STM puts the new leg in the bad leg's position
in `leg_list` with the bad leg's `leg_idx`, keeping its own leg id, side,
`uuid` and `err_epoch`; gives the bad leg's side back to its
disk node, the group's `ext_cnt` and the pointer, with the node's capacity
key and `DnRev`; drops a forced-start mark of the group that names the bad
leg and every lineage confirmation of the bad leg, since the leg leaves the
group, while a mark that names the new leg stays, the leg keeping its id in
its new place; deletes the `Repair` and its list entry; clears the group's
`rep_name`; and bumps `SpRev`. The bad leg's disk node then removes the side
(Teardown by sweep). Reply `rep_id`.

**CancelRepair** — Errors: the pool's resolution, deleting gate and token;
`ABORTED` for a stored `ClusterConf` that is not concrete; `NOT_FOUND` for a
name not in `repair_name_list`; `FAILED_PRECONDITION` for a stage other than
`REP_STAGE_ABORTED`, naming the stage. Action: STM: the new leg's side gives
its disk node back the group's `ext_cnt` and its pointer, with the node's
capacity key and `DnRev`; a forced-start mark that names the new leg and
every lineage confirmation of it go;
the `Repair` and its list entry go, the group's `rep_name` is cleared, and
`SpRev` is bumped. Reason for the stage: ABORTED says that the primary's
running mirror holds the new leg in no slot, so taking the leg away changes
nothing the mirror holds. Reply `rep_id`.

**TryToAbortRepair** — Errors: the pool's resolution, deleting gate and
token; `NOT_FOUND` for a name not in `repair_name_list`;
`FAILED_PRECONDITION` for an ABORTED repair, naming the stage; and, while
the flag is not yet set, `FAILED_PRECONDITION` when the group's forced-start
mark names the repair's new leg: the abort takes that leg out of the group,
so the mark could never act, and the operator withdraws the mark with
`ForceStartGroup`'s cancel first, or lets the forced start finish. Action:
STM: set `try_to_abort` on the CREATED or STARTED repair and bump `SpRev`;
the fan-out carries the flag to the cntlrs, and the primary fails the new
leg while it still fills. A new leg the replace has already made healthy
stays, and the repair then ends whole. The sp worker moves the repair to
ABORTED once a report that answers a request carrying the flag shows the
running mirror holding the new leg in no slot (Repair; `dnv-worker.md`
AR11). A repair whose flag is already set is answered OK with no write and
no bump, a token the request carried still being checked first (`gateway.md`
GW6). Reply `rep_id`.

**ForceStartGroup** — inputs `grp_id`, `leg_id`, `extra_leg_id_list`,
`cancel` and `override_list`: the forced start of the group's mirror from
the legs the operator names — the named leg and the further legs — which the
pool's primary runs under a new term (Repair), passing the kinds of refusal
`override_list` names (`ForcedStartOverride`: `OLDER_LEG`, `COPY_TARGET`),
or, with `cancel`, the withdrawal of the group's mark. The mirror keeps
healthy those of the given legs its newest superblock calls healthy and
leaves every other leg out, which comes back by a full compare.

Errors, in the order a request meets them: `INVALID_ARGUMENT` when `leg_id`
is set with `cancel` or zero without it, when `extra_leg_id_list` or
`override_list` is set with `cancel`, when an entry of `override_list` names
no refusal (`NONE` or a number the enum does not declare) or a kind is
named twice, and when a further leg is zero, a leg is named twice, or the
legs are more than a mirror holds (`MaxLegCntPerGrp`); the pool's
resolution, deleting gate and token; `FAILED_PRECONDITION` at an `sp_level`
at or above `SP_LEVEL_NO_MIRROR`, where no mirror is built, so no primary
could start one; `NOT_FOUND` when `grp_id` is in no group of the pool's
slices; then, for each leg, `NOT_FOUND` when it is neither in the group's
`leg_list` nor the new leg of its open repair or migration,
`FAILED_PRECONDITION` when it is the new leg of an ABORTED repair or
migration, which the abort took out of the group, and `FAILED_PRECONDITION`
when it is the bad leg of the group's STARTED repair or the leg its WHOLE
migration moved, naming the repair or the migration: the finish frees
either, and a start from it could run the mirror on a leg the finish then
frees — the record of a STARTED repair cannot tell a whole replace, which
took the bad leg out of the mirror, from one whose new leg still fills, so
every STARTED repair's bad leg is refused, and a WHOLE migration's old leg
has left the mirror; `FAILED_PRECONDITION` when
the pool has no primary, and when its primary is disabled, the message
saying to enable it or let its failover run first: the worker moves the
role off a disabled primary with no threshold wait, a healthy one by a
planned handover once its term is served (Planned handover), to a term
past the mark's, at which the mark never acts (`dnv-worker.md` AR5); then,
for every other group of the pool that carries a standing mark, which the
call carries to its term (Action, below), `FAILED_PRECONDITION` when a leg
of that mark meets one of the legs' refusals above, naming the group, the
mark's legs and its term and saying to withdraw the mark or to wait for
the worker's clear. A request with `cancel` meets the pure
checks, the resolution, the group's look-up and nothing after them.

**The loss guard.** Between its planning read and its deciding STM, outside
any STM (`gateway.md` AG1, AG3), a start that is no cancel reads what no
record holds. The primary's agent runs the dry run of this very start
(`InspectGrp`): it reads every leg's superblock and asks the mirror's own
dry run of the start, which decides as the start would and writes nothing
(`cnagent.md` CN31), so a dry run that refuses — a mirror of the group that
runs on the primary, the mirror's refusal of the start (a fork, the term, a
given leg it cannot read, no healthy leg among the given ones, a name in
use) — refuses the call, and so does each
refusal of its list that the request's overrides do not name: `OLDER_LEG`, a
leg the start leaves out that holds a newer superblock (a larger term, then
generation) than every leg the start is given, or that cannot be read and
reads healthy in a superblock that shows a given leg out, so the start may
lose writes acknowledged on it; `COPY_TARGET`, a given leg that is the new leg
of the group's open repair or migration, whose copy may not have ended. A
primary that does not answer refuses the call, `FAILED_PRECONDITION`: its
silence proves nothing about the legs. Then, at once under one deadline of
the gateway's agent budget, the gateway reads every other cntlr of the pool
and asks the primary's dry run of every mark the call carries, with that
mark's own legs and overrides, so a controller node that does not answer
costs the call one budget, however many there are (`gateway.md`, Repairs).
Every other cntlr of the pool must
prove that it holds no mirror of the group, since a deposed primary that still
held one would write the legs' superblocks beside the forced start: its agent
answers code zero, holds an observation of the cntlr and a request at or above
the pool's term, reports no `stack_left`, and reports no mirror of the group
in a state other than none, stopped or deleting; the first that fails is
`FAILED_PRECONDITION`. A cntlr whose call ends Unavailable or
`DEADLINE_EXCEEDED` is passed over: its node is down or cut off, and the term
the start gives the primary fences the legs against it (Failover). Any other
error of the call refuses. Last, every carried mark must pass its own dry
run, judged with its own overrides, and the same proof of the other cntlrs
for its group; the first that does not refuses the call,
`FAILED_PRECONDITION`, naming its group, its legs and its term and saying
to withdraw it or to wait for the worker's clear. Reason: the carry makes a
mark act at a term it was not judged for. A mark written for a group that
has since started by itself would, carried with no check, start that group
by force from the mark's legs and leave its other healthy legs out; its dry
run refuses it, since its group's mirror runs, so a second forced start in
the pool waits until the worker has cleared that mark, or the operator
withdraws it.

The deciding STM checks again the level, the group, the primary and its
being enabled, and the legs: each one the mark may name, each once, at most
a mirror's worth, and a new leg of the open repair or migration among them
only with `COPY_TARGET`; and the same of every mark it carries, a carried
mark that fails refusing the call, `FAILED_PRECONDITION`. It is held to the
planning snapshot's revision, token or not: the dry runs and the reports
judged the primary, the term and the carried marks of that snapshot, and a
failover or a mark's write since, which bumps the revision, would have the
STM re-promote a cntlr no dry run judged or carry a mark no dry run judged;
a token-less request whose pool moved is `ABORTED`, saying to ask again,
and one with a token is the stale revision of `gateway.md` GW6.

Action. Without `cancel`, STM: bump `SpRev` and make the revision it commits
the primary's `primary_revision`, the pool's new term, the primary marked
settling, as a new primary is, its `err_epoch` cleared and its
`primary_epoch` written with the call's clock, so that the new term is
judged afresh, the failover does not move the role past the mark's term
before the agent acts on it, and the bound of a term not served counts from
the start (`dnv-worker.md` HL2, AR5, HL10); write
the group's `forced_start`, the named leg, that revision, the further legs
and `override_list` as the request names it, replacing a mark that stands;
and set the revision of every other standing mark of the pool to that
revision, nothing else of a carried mark changing. Reason for the carry:
the primary acts on a mark only at the term it names, and every forced
start gives the pool a new term, so a mark left at its own term would never
act. The marks ride to every cntlr in their groups' records. The primary's
agent never serves its old term again, so it tears its stack down and acts
on every mark at the new term (Repair, Forced start). The sp worker clears a
mark once the primary reports that its node force-started the group at the
mark's revision (`CntlrInfo.grp_id_to_forced_term`), whatever the mirror
does since, and records that term as the group's forced term
(`dnv-worker.md` AR13); a finish that takes a named leg out of the group
drops the mark too. With `cancel`, STM: clear the mark and bump `SpRev`; a
group with no mark is answered OK with no write and no bump, a token the
request carried still being checked first (`gateway.md` GW6); a cancel
promotes nothing, reads no report, carries nothing and takes every level,
since a mark that stands acts once the level is lowered and must be
possible to withdraw where it cannot be written. Reply `grp_id`,
`revision`, the mark's revision and the pool's new term, zero for a cancel,
and `carried_grp_id_list`, the groups whose marks it carried. No confirm flag guards the call: its name, and its help
in `dnvctl`, say what it destroys, as for the delete calls, and each
override passes its kind of refusal only when named.

**ConfirmLegWipe** — inputs `grp_id`, `leg_id`, `forced_term` and
`forced_generation`: a person's confirmation of the wipe of a leg the
lineage rule holds. After a forced start, a leg whose superblock carries the
record of a forced start from which the running mirror's lineage does not
descend is held by the primary: neither added nor re-added, its leg row
`RES_STATUS_PENDING` with `RES_REASON_LINEAGE_HELD`, and listed in the
report's `held_leg_list` with that record (Live-state reporting); the worker
never repairs such a leg (`dnv-worker.md` AR8). A leg whose superblock the
primary cannot read when the mirror refuses its re-add is held the same
way, listed with no record (`forced_term` zero); since a confirmation names
a record, none releases it (Known limits). With a confirmation of
exactly that record in the group (`Group.lineage_ok_list`), the primary
removes the leg from the mirror and adds it back with `wipe`, so it copies
in full from the mirror. Errors: `INVALID_ARGUMENT` for a zero `grp_id`,
`leg_id` or `forced_term`; the pool's resolution, deleting gate and token;
`NOT_FOUND` when `grp_id` is in no group of the pool's slices; the leg's
refusals of `ForceStartGroup` that a leg of the group meets (a leg of the
group's `leg_list` or the new leg of its open repair or migration, not of
an ABORTED one), the bad leg of a STARTED repair and the leg a WHOLE
migration moved being confirmed as any other;
`FAILED_PRECONDITION` for a pool with no primary; and, outside any STM,
`FAILED_PRECONDITION` unless the primary's latest report lists the leg held
by exactly the record the request names, and when its agent does not
answer, so that a person confirms what the primary reports and nothing else.
Action: STM: put the confirmation, with the `SpRev` revision the write
commits, on the group, replacing one of another record of the same leg, and
bump `SpRev`; a confirmation the group already carries is answered with its
revision and no write. The group thus carries at most one confirmation per
leg. The confirmation rides to every cntlr in the group's record; the sp
worker drops it once a report at or past its revision shows the leg
filling or healthy in the group's running mirror, or finds the leg out of
the group: neither in its `leg_list` nor the new leg of its repair or
migration while that is not ABORTED, so a new leg's confirmation waits,
as a member's does, for the primary to add the leg back (`dnv-worker.md`
AR13), and a finish or a cancel that takes the leg out of the group drops
it too. A stale confirmation is harmless: a forced-start
record is unique. Reply
`grp_id`, and `revision`, the confirmation's.

**UpdateGroupOperatorInCharge** — inputs `grp_id` and `operator_in_charge`,
the value the group's flag takes: set, it takes the group over from the
worker, and cleared, it gives the group back (above). Errors: the pool's
resolution, deleting gate and token; `NOT_FOUND` when `grp_id` is in no
group of the pool's slices. The call takes the pool at every `sp_level`,
since an operator sets the flag at a level where reactions stop before
lowering it, and every pool, since every group is a mirror. No finish,
cancel or other step clears the flag, only this call: while it stands the
worker creates no repair of the group, however long the operator leaves it.
Action: STM: set the group's `operator_in_charge` to the request's value
and bump `SpRev`, as every write of a slice does; a group that already holds
that value is answered OK with no write, a token the request carried still
being checked first (`gateway.md` GW6). The sp worker reads every record
afresh at the start of each pass (`dnv-worker.md` AR1) and sees the flag
there. Reply `grp_id`.

**InspectGroup** — inputs `grp_id`, and `leg_id`, `extra_leg_id_list` and
`override_list` for the dry run: a read-only look at a group's mirror
through its primary, for an operator choosing the legs of a forced start. It
takes no token and runs at every `sp_level` and on a pool being deleted, as
a read does. Errors: `INVALID_ARGUMENT` for the legs and the overrides as
`ForceStartGroup` refuses them, and for an `override_list` or an
`extra_leg_id_list` with no `leg_id`, since only a dry run reads them;
`NOT_FOUND` for the pool or the group; `FAILED_PRECONDITION` when the pool
has no primary; `ABORTED` when the primary's agent refuses a call or does
not answer (`gateway.md` AG3). The gateway reads the group's legs, the new
leg of its open repair or migration that is not ABORTED, the pool's revision
and its primary from the records, and, with a leg, the refusals
`ForceStartGroup`'s planning read would make of that start (a pool being
deleted, the level, the legs, a disabled primary, a carried mark's leg),
keeping the first for the dry run; then it asks the primary's agent for
its latest report
(`GetCntlrInfo`) and for its read of the group (`InspectGrp`). Reply: the
cntlr asked; per leg of `leg_list` and the new leg, the agent's read — whether
the leg is attached, its superblock read or why there is none, its role
(`LegRole`: a member, the joining new leg and the leg it takes the place of,
or a leaving new leg whose abort is asked for) and its decoded superblock
(the array UUID, the leg's UUID, term, generation, the orderly-stop mark, the
forced-start record and the member table) — with the leg's disk node, its
and its side's health epochs and its row from the primary's report; a leg
the records hold and the primary's held request does not yet is listed with
no read; the group's mirror (`MirrorInfo`); the report's stamp; the revision
of the request the primary holds and the pool's revision, so a reader sees a
request still on its way, which the start acts on; and, with a leg, the dry
run (`ForcedStartDryRun`): the refusal the start would meet, in
`ForceStartGroup`'s order — the gateway's planning refusal, whole and word
for word the call's, else the agent's own, the mirror's dry run's
included, else the loss guard's reads of the other cntlrs and of the marks
the call carries —, the list of every refusal an override passes that the
checks met, each with its kind, its text cut to the row text cap
(Live-state reporting) and whether the request's overrides name it, the
legs the start would keep healthy (`kept_leg_id_list`), the given legs the
mirror refuses by name, which the start leaves out and goes on without,
each with the mirror's words (`refused_leg_list`), the legs the start
leaves out, and the other groups whose standing marks the call would
carry (`carried_grp_id_list`); the agent's findings stand beside a gateway
refusal. Nothing is written: the mirror's dry run opens the legs read-only
and registers nothing. Reasons: the choice of a forced start's legs rests
on the legs' superblocks, which no row shows, and the dry run runs the
start's own checks, so what it says is what the start does with the node
and the request as they are at the read, but for what a dry run cannot see
(`cnagent.md`, Known limits) and for the term it judges at, a lower bound
of the start's, which refuses only while the agent's request is behind the
pool (`applied_revision` below `sp_revision`); it recommends no leg, since
the choice weighs what the operator knows of the outage. Reason for the list: the
operator names each override, so one dry run shows every refusal the start
would meet, not the first alone.

**GetRepair** — one snapshot reads the `SpConf` and the `Repair` it lists,
so the two agree; no token and no deleting gate. `NOT_FOUND` for a name not
in `repair_name_list`, and a listed name whose key is missing is `ABORTED`
(Key table). Reply `rep_name` and the `Repair` as stored, its stage and its
abort flag included; `InspectGroup` shows the new leg's fill.

**ListRepairs** — one snapshot reads every `Repair` that
`repair_name_list` names; a listed key that is missing is `ABORTED`. The
list is bounded by the pool's groups, one repair each (Cardinality limits),
so it is not paged. Reply `name_to_repair`.

### Bitmap reads

**GetThinDeviceBitmap** — inputs `td_name`, `slice_idx`, `start_cluster`
and `cluster_cnt`: which clusters of one slice's part of a volume hold data,
in clusters of the slice store's cluster size. The reply carries the
request's `slice_idx` and `start_cluster` beside the bitmap, so that a
clone's `AppendCloneBitmap` takes its place from the reply. Errors:
`NOT_FOUND` td; `FAILED_PRECONDITION` when the pool has no primary cntlr;
`INVALID_ARGUMENT` for a `slice_idx` at or above the pool's slice count
(judged after the td and the primary); `INVALID_ARGUMENT` for a
`start_cluster` that is not a multiple of 8 or lies past the slice's part of
the volume (the td's `size` over the slice count, in the pool's store
clusters, as the agent sizes it), for a `cluster_cnt` past what is left of
that part, and for a `cluster_cnt` that is not a multiple of 8, save zero
and a window that ends where that part ends; `FAILED_PRECONDITION` for a td
a clone fills, whose hydrator still writes it (Clones); `FAILED_PRECONDITION`
for a td with a namespace of the pool that the desired state does not keep
effectively suspended (its `suspended` set, or a transfer with
`auto_suspend` naming it; Namespace suspend semantics); and, while such a
namespace does not read parked and drained in the primary's report,
`FAILED_PRECONDITION`; `ABORTED` when the agent's read fails. Reason for the
window: a page that starts off a byte cannot be placed at a byte of a chunk,
and a short page before the last puts its pad bits in the middle of one
(below); the count is compared with what is left, never summed with the
start, which could wrap. Reason for the park: a bitmap read while the
volume can still change marks as holding no data a cluster written after
it, and the clone would read zeros there (Clones).

The gateway resolves the primary cntlr's CN, the clones and the namespaces
on the td and the pool's revision in one snapshot. Then, outside it and when
the td has a namespace, it calls the agent's `GetCntlrInfo`: the reply must
answer code zero, at a request whose revision is at or above the pool's
revision the snapshot read, and every such namespace's gate must read
`parked_drained` (`CntlrInfo.GateInfo`: the gate failed and drained every IO
under the held request). Only the primary's gates serve a namespace's IO
(Primary cntlr, Standby cntlr), so its park is enough. The report answers
from the primary's latest observation, so a park that has not reached it yet
is refused and the caller reads again; a park the desired state has since
lifted is refused already by the snapshot; and the revision test keeps out
a report of an older request, under which `parked_drained` may describe a
park lifted and set again since, with host writes between. A transfer's
export reads the volume through a transfer gate attached read-only, which
fails writes, so no host writes the volume through it. Then it calls the
agent's `GetThinDeviceBm`. The agent
refuses the read unless every namespace of the volume on its node is parked
and drained under its held request, and the gateway answers that refusal
`ABORTED`: a namespace just deleted, or pointed at another volume, is gone
from etcd while the primary serves it until its next converge, so the
gateway's check cannot see it, and for a volume with no namespace in etcd
the gateway reads no report at all. Otherwise the agent reads the clusters
the slice's store holds allocated for the volume's lvol in that slice
(`bdev_lvol_get_allocated_clusters`): bit k, for cluster `start_cluster`
plus k of the slice's part, is **1 iff the cluster holds no data**. A zero
`cluster_cnt` reads to the end of the part. Callers page through it and feed
`AppendCloneBitmap` on the destination. A caller that pages in reads aligned
to the source clusters one chunk covers — eight times `CloneBmChunkBytes`,
one bit per cluster — maps each page to its chunk statelessly, its `bm_idx`
being `start_cluster` divided by that span, which is all it takes to
satisfy the within-a-chunk append order of Clones without tracking any
cursor.

**Wire convention.** Every bitmap RPC — `GetThinDeviceBitmap`, the agent's
`GetThinDeviceBm`, `AppendCloneBitmap` and `PushCloneBitmap` — uses **1 =
holds no data, skippable**, while the store natively answers **allocated =
holds data**; the agent inverts once at the boundary, and the gateway passes
the bytes through verbatim (`gateway.md` GW14). The **bit order** is
normative too: bits are **LSB-first within each byte** — bit i is bit i mod
8 of byte i div 8 — and the trailing pad bits of the last byte are zero. The
pages of one clone chunk join by plain byte concatenation (Clones), which
holds only while every page but the last covers a number of clusters that is
a multiple of 8: a bitmap read pads the last byte of its reply with zero
bits and a page carries no cluster count, so a page over a count that is not
a multiple of 8, appended before the chunk's last page, would put its pad
bits in the middle of the chunk and shift every later bit. So
`GetThinDeviceBitmap` reads no such page but the slice's last
(GetThinDeviceBitmap above).

## Agent services and agent behavior

These sections, and the agents' steps in Procedures, are the contract of
the two agent roles: `integtest/agentfake` derives its reports from it for
the worker's and the gateway's suites. How each role meets it is its role
document's (`dnagent.md`, The dn role — package `dnagent`; `cnagent.md`).

### Common agent rules

* **Local store.** The agent persists, per synced object, the serialized
  **last accepted request**, at the point the Revision gate below gives, as
  a flat protobuf file: `SyncupDnRequest` at `LocalDnPath`,
  `SyncupSideRequest` at `LocalSidePath`, `SyncupCnRequest` at
  `LocalCnPath`, `SyncupCntlrRequest` at `LocalCntlrPath` — plus one file
  per received clone bitmap chunk at `LocalCloneBmPath` (Agent local-store
  paths, Bitmap push protocol). Beside the requests it keeps the records its
  role needs across a restart of itself or of `dnv_tgt`, each a protobuf
  file written the same way: on a DN the fence of each pool at
  `LocalFencePath` (`PoolFence`: term, host, confirmed; Failover); on a CN
  the term each cntlr's primary stack is built under at `LocalStackTermPath`
  (`StackTerm`: term, served, and the `dnv_tgt` instance under which the
  agent entered the term), and what it created of each pool before the
  report of it reached the record at `LocalMadePath` (`MadeObjects`:
  mirrors, stores, lvols, snapshot takes, and the forced-start attempts per
  group and term), so that it never creates the same object twice; and per
  agent the instance of its role's `dnv_tgt` it last converged under
  completely (`TgtInstance`, the files `StoreFileTgtDn` and
  `StoreFileTgtCn`; `dataplane.md` DP20). While the store's disk refuses
  writes, a node's read also saves a probe file at `LocalDnProbePath` or
  `LocalCnProbePath`, which nothing loads. Every write goes to a temp file
  in the same dir, fsync, rename, fsync the dir (until then a crash can undo
  the rename). A request whose save fails is refused (Revision gate below)
  and its file left unchanged, save when only that last fsync failed, after
  the rename put the refused request in place (`dnagent.md` SH5). A write
  that does not succeed can leave its temp file behind, as one whose process
  dies between the write and the rename does (`osclient.md`, ReadFile /
  WriteFile / WriteFileDirect). The committed file is the only truth: the
  next start deletes such a file unread (`dnagent.md` SH6), since what it
  holds is no committed state and the worker sends again whatever the
  committed files lack. The stored request contains the revision, so no
  separate revision record exists. In memory each side's and each cntlr's
  current request is an atomic pointer, so another object's pass reads it
  whole beside the converge that replaces it; a node's request is replaced
  under the node write lock, or, for a cn request that only adds cntlrs,
  under the node read lock and the CN's own object lock (`cnagent.md`
  CN1). On start the agent checks its role's `dnv_tgt` (`dataplane.md`
  DP19), a cn agent only once every term and made file loads, since it
  skips none of them (`cnagent.md` CN37); it then loads every request,
  chunk and record of its role's kinds under its prefix and reconciles the
  node to it (full idempotent re-apply), its gRPC listener already open and
  the agent answering that it is starting until that reconcile ends
  (`dnagent.md` SH1, SH33) — except that it skips, neither loading nor
  deleting them, the files that may belong under a file it cannot load: a
  file that did not load names no object, so it proves no owner gone. When
  an object disappears from its parent's pointer list, the agent ends it in
  that same pass (`dnagent.md` SH7): a cn agent drops the cntlr's request
  file, its chunk files, its in-memory entry and its object lock **before**
  anything of it is removed, and the sweep (Teardown by sweep) removes its
  resources by name in that pass; a dn agent removes the side's leg
  subsystem and lvol, which the side's request names exactly, and drops its
  file, its entry and its lock only once both are gone, keeping all of them
  while a removal fails (`dnagent.md` DN32). A file no memory entry names,
  such as one a restart left unloaded (`dnagent.md` SH7 says which), stays
  until a later restart decodes it and finds the pointer absent, when a dn
  agent removes the side; a cn agent keeps such a file, its revision the
  cntlr's revision floor (`cnagent.md` CN2). No record of an object is kept
  as a list of removals owed — the very thing that lets a failed teardown
  be forgotten. A pool's fence record is the one
  record of a pool kept beside its requests on a DN, and it goes once
  nothing of the pool is left on the node; on a CN a pool's made file and
  its cntlrs' term files go the same way, once no held request names the
  pool (`cnagent.md` CN21).
* **Revision gate.** A `Syncup*` request with a revision **lower** than
  the stored one is rejected (`AgentReply.code` non-zero, `details`
  explains). Equal revision: re-apply idempotently (workers retry), and save
  and apply again a request whose parts the worker derives when it builds
  the request — a primary's `leg_id_to_fence`, `xfer_id_to_clone_hosts`,
  `clone_id_to_src_paths` — and that changed at an equal revision (sp role).
  Higher: accept, subject to the conf gate below. A cn agent also refuses a
  `SyncupCntlr` whose `term` is below the term it holds for the cntlr, the
  one its term file (`StackTerm`) holds, with `ReplyCodeStaleTerm`:
  an agent never serves an old term again (Failover). When a request is
  persisted is the agent docs' rule — every request once its gates admit it,
  before it becomes the desired state and before its converge (`dnagent.md`
  SH5). A request whose save fails is refused, not accepted (`dnagent.md`
  SH5, SH9). `PushCloneBitmap` carries no revision and passes no such gate;
  Bitmap push protocol says why.
* **Conf gate.** Agents resolve no conf defaults of their own (Common
  validation): a geometry or a timer an agent invented is one the rest of the
  cluster does not share, and the stores, mirrors, stripes and gates would be
  built against it. A request carrying a value the control plane does not
  write — `SyncupDn`'s `extent_size` zero (`agent.ValidateExtentSize`); a zero
  among the defaultable members of `SyncupCntlr`'s `bdev_conf`, the four of
  `store_conf`, the stripe unit, a `redund_mirror` absent or its leg count or
  region size zero, and the four timers of `lease_conf`
  (`agent.ValidateBdevConf`); on a cn, an NQN of `nqn_to_subsystem`, an
  allowed host, a transfer's clone-source host, a leg's fence host or a
  clone's `src_nqn` that breaks the NQN rule, or a clone `src_nqn` in the dnv
  namespace that decodes as no transfer NQN (`agent.ValidateCntlrNqns`); on a
  dn, a side's `ext_cnt` zero or past what a 64-bit size holds (`dnagent.md`
  DN35), or its fence with a zero term or a host NQN that does not decode as
  the cntlr host NQN of the request's cluster and pool at the fence's own term
  (`agent.ValidateSideFence`; Naming) — is refused with its own
  `AgentReply.code` (`ReplyCodeInvalidConf`, `dnagent.md` SH9) **after** the
  revision gate and **before** the request is persisted or becomes the desired
  state, so nothing converges, nothing is persisted, and the restart reconcile
  cannot replay it; the reply echoes the revision the agent still holds, so
  the worker sees that the agent did not accept the request. A persisted file
  carrying such a value never becomes live either, and both roles get there
  the same way: the file is **loaded**, never skipped, and refused inside the
  converge, which then converges and sweeps nothing of that DN and its sides,
  of that side, or of that cntlr — a conf fault must not destroy resources.
  Reason for the fence's check: the dn agent persists a fence before any call,
  removes every other host from the pool's leg subsystems on that basis and
  admits its host, so a fence of another shape would cut the pool's primary
  off its legs, and its stored term would refuse the true fence after it.
* **Full sync.** Every `Syncup*` request carries the complete desired
  state of its object — there is no partial mode.
  `SyncupDn.side_pointer_list` and `SyncupCn.cntlr_pointer_list` are
  authoritative: pointers in the request but not local ⇒ add; local but
  not in the request ⇒ end the object in that pass as Local store above
  says per role, its resources removed by name (Teardown by sweep). Ids are
  never reused, so a deleted side or cntlr never comes back, an etcd
  restore aside (etcd backup and restore). There is no to-be-deleted list:
  a list of removals still owed is memory of a failure, and the agent
  keeps none — what has to go is recomputed from the live node on every
  pass. The embedded object lists inside `SyncupSide` and `SyncupCntlr`
  are authoritative the same way, and what they do not name is swept,
  never diffed against the request applied before it. Clone bitmap chunks
  are the one thing that never rides in a `Syncup*` request; they travel
  only over `PushCloneBitmap` (Bitmap push protocol).
* **RPC shapes.** `Syncup*`, `PushCloneBitmap`, `Get*Info`, `GetDnSize` and
  `GetCnSize`, `GetThinDeviceBm`, `InspectGrp` and `GetCnStore` are unary;
  the four `Check*` RPCs are the only bidirectional streams (Check streams).
  `Syncup*`, `PushCloneBitmap`, `Get*Info` and `Check*` replies embed
  `AgentReply` with its `code` and `details` (zero is OK). `Syncup*`,
  `Get*Info` and `Check*` replies also carry the object's `*Info`, a
  `revision` and an `obs_stamp` (Live-state reporting). Once the agent has
  started (`dnagent.md` SH33), a `Get*Info` or `Check*` reply about an
  object the agent holds answers from the agent's latest observation of it:
  the code, the `revision` and the `*Info` — on a `Check*` reply as
  `show_info` asks (Check streams) — are that observation's, and the stamp
  names it. Once the agent has started, a `Syncup*` reply carries the
  revision of the request the agent holds for the object; when the agent
  accepted the request, its gates admitting it and its save holding
  (Revision gate), its code and `*Info` are what its converge reached, its
  stamp is that of the observation the converge stored, and its `save_time`,
  which every such reply carries, is when the agent saved the request
  (`dnagent.md` SH28). The exact reply fields are listed per RPC under
  `service DiskNodeAgent` and `service ControllerNodeAgent`.
  `PushCloneBitmapReply` carries only `AgentReply`, and `GetCnStoreReply` an
  `AgentReply` beside the held state, with no `*Info`, `revision` or stamp,
  since it reports no observation; `GetDnSize`, `GetCnSize`,
  `GetThinDeviceBm` and `InspectGrp` return only their payload (`size` and
  `host_name`, `bitmap`, the group's read) and report failure through the
  gRPC status, but for a failed read of the host name, which leaves
  `host_name` empty and fails nothing (`dnagent.md` SH34). While the agent
  starts, and while it does not accept the `dnv_tgt` it reaches
  (`dataplane.md` DP19), every `Syncup*`, `PushCloneBitmap`, `Get*Info`,
  `Check*` and `GetCnStore` reply carries `ReplyCodeStarting`, the first
  four no observation and the last no CN, a `Syncup*`, `Get*Info` or
  `Check*` one a zero `revision` and no `*Info` whatever request the agent
  holds, and `GetDnSize`, `GetThinDeviceBm` and `InspectGrp` end with
  gRPC's Unavailable, while `GetCnSize` answers (`dnagent.md` SH33;
  `cnagent.md` CN3). A worker issues the `Syncup*` calls for one object
  sequentially — the next revision only after the previous call returned.
* **Error capture.** Every call to `dnv_tgt` runs under the client's
  timeouts (`dataplane.md`, Timeouts); failures are captured into the
  affected resource's `ResInfo` as `RES_STATUS_ERROR` with what failed in
  `details` rather than crashing the reconcile — the agent always converges
  as much as it can and reports the rest, and a row carries a `reason` where
  a rule gives one (Live-state reporting). An agent's calls to `dnv_tgt`
  never take the gRPC call's context, so a syncup the worker cancels never
  cuts a sequence of calls in half. An OS command an agent runs, its
  gather's among them, is bounded by `CmdSoftTimeout` and `CmdHardTimeout`
  (`agent.CmdCtx`), and one they end did not answer: its caller treats it
  as a failed call, never as an absence (`osclient.md`, RunCommand).
* **Waits inside a converge.** A poll a converge runs — a fence's wait
  until the controllers of the hosts it removed are gone, a host removal's —
  stops `InCallPollBound` into the call, leaves its row `RES_STATUS_PENDING`
  and hands the rest to a background waiter of its object, at most one per
  object, which ends `BackgroundPollBound` after the poll began. When its
  wait ends, the waiter takes the object's locks, reads the held request and
  the persisted state again, and records its result (a fence's record
  written confirmed, a host removal's outcome logged) only if both are
  unchanged; otherwise it ends without writing. A new primary's
  lease wait (Failover) never holds the call: its waiter starts at once, the
  pool's row reads pending, and the waiter re-checks the role, the term and
  the stack before it writes the term served (Failover, new_primary step 5;
  `cnagent.md` CN50). The result shows in the next observation, and the
  worker reads a pending row as "not yet", never as a failure
  (`dnv-worker.md` HL2). A single long call, as a store's load, runs to its
  end inside the converge, holding the object's lock; a later syncup of that
  object waits for the lock and may time out, which the worker retries as it
  retries any syncup.
* **Bitmap durability.** Received `PushCloneBitmap` chunks are persisted
  per chunk under `LocalCloneBmPath`; the applied sets reported through
  `bm_info_list`'s `chunk_id_list` are derived from the files present, so
  they survive agent restarts and the worker does not have to push again
  after one — save a chunk whose own file, or whose owner's or that owner's
  parent's, the restart could not load: it stays out of the applied set —
  left on disk or deleted — so the worker pushes it again if it still wants
  it. A push whose save fails applies nothing and is refused, so the worker
  pushes the chunk again. Applying a chunk again is always harmless: a chunk
  only tells the hydrator which clusters it may skip. Bitmap push protocol
  gives the whole protocol.

### `service DiskNodeAgent`

* `GetDnSize` returns the size in bytes of the `--disk` device — an `aio`
  file's or block device's, or a `pcie` drive's namespace, read through the
  disk's controller or, before the disk node's ids exist, a probe controller
  attached, read and detached at once (`dataplane.md` DP21) — and the
  machine's host name, empty when its read failed (`dnagent.md` SH34). The
  gateway calls it before registration and turns the size into
  extents, one extent fewer than the disk holds, the store's own metadata
  taking the first (Disk nodes); `dn_id` in the request is for logging only.
* `SyncupDn` carries `revision`, `side_pointer_list`, `extent_size` (the
  cluster's `dn_bin_conf.extent_size`: the cluster size of the disk node's
  store, Disk node), `formatted` (`DnConf.formatted`: the node reported its
  store once; while it is false the agent may create a store over a disk on
  which none loads, and once it is true a store that does not load is an
  error row, never a new store) and `nvme_tr_conf` (the listener address
  the record gives the node, which the agent's own must match, else its
  listener row is an error). It ensures the Disk node base state — the disk
  bdev, the adapter for a disk of 512-byte blocks where the agent runs with
  one, and the disk node's store, adopted, loaded, or created only as
  `formatted` allows — and diffs the pointer list per Common agent rules. Reply `agent_reply`,
  `revision`, `dn_info`, `obs_stamp` and `save_time`.
* `SyncupSide` carries one `side_pointer`, `revision` and `side_conf`
  (`ext_cnt`, `sp_level`, `provisioned`, `fence` and `grp_id`). It is
  rejected if the pointer is unknown (`SyncupDn` must introduce it first).
  It converges the side's part of Disk node: the side lvol of `ext_cnt`
  extents (Side provisioning protocol); its leg subsystem, built only for a
  provisioned side at a level below `SP_LEVEL_NO_SIDE`; and the pool's fence
  on the node, `side_conf.fence`, the pool's term and the host NQN of the
  pool's primary of that term, absent only while the pool has no primary
  (Failover, sides).
  Reply `agent_reply`, `revision`, `side_info` (Live-state reporting:
  the lvol row, the export row, the pool's typed fence on the node and the
  `ready` mark), `obs_stamp` and `save_time`.
* `GetDnInfo` and `GetSideInfo` return the agent's latest observation of
  the DN or the side from memory, without changing anything, reading the
  node or starting a read (`agent_reply`, `revision`, the info,
  `obs_stamp`; Live-state reporting). A `GetDnInfo` with `read_io_stats`,
  which only `InspectDiskNode` sets, also reads the disk bdev's counters at
  the call (`disk_io_stat`, a `BdevIoStat`), which no observation keeps.
* `CheckDn` and `CheckSide` are the health streams, one per DN or per
  side, with the protocol of Check streams. Request: the ids, `revision`,
  `show_info` and `trace_id` (the sending round's id); reply:
  `agent_reply`, `revision`, `dn_info` or `side_info`, and `obs_stamp`.

### `service ControllerNodeAgent`

* `GetCnSize` returns the capacity budget in bytes this CN is willing to
  host, zero meaning "use the default", the largest; typically from local
  config; and the machine's host name, as `GetDnSize` does.
* `SyncupCn` carries `revision`, `qos_ratio` and `cntlr_pointer_list`. It
  makes no object: it checks that the process has a transport for the
  agent's host-facing listener address (Controller node, common); it
  accepts and persists `qos_ratio` and programs no limit; and it diffs the
  pointers.
  Reply `agent_reply`, `revision`, `cn_info`, `obs_stamp` and `save_time`.
* `SyncupCntlr` carries one `cntlr_pointer`, `revision`, `bdev_conf`,
  `sp_level`, `cntlr` (the cntlr's record: its role, its slot and its
  listener), `id_to_slice` (the pool's slices keyed by the `slice_id`
  rendered with `IdKeyFmt`, their groups, legs and sides embedded, each leg
  with its disk node's NVMe/TCP listener; a group carries its forced-start
  mark, its lineage confirmations and its scrub request), `td_list`,
  `nqn_to_subsystem`, `clone_list`, `xfer_list`, `name_to_repair` and
  `name_to_migration` (the pool's repairs and migrations by name; the cntlr
  finds a group's repair through `Group.rep_name` and a migration's group
  through its `src_side_id`), `term` (the pool's term: the
  `primary_revision` of the pool's primary, sent to every cntlr of the pool,
  standbys included), `release` (a standby's, in a planned handover, from
  its `Cntlr.release_phase`; NONE otherwise), and three parts the worker
  derives from other records' reports and records when it builds the
  request: `leg_id_to_fence` (a primary's: the fence each leg's side
  confirmed at this term for this cntlr's host NQN of the term, and nothing
  older; the primary attaches only the legs it names),
  `xfer_id_to_clone_hosts` (the clone-source host NQNs each transfer's
  subsystem admits beside its `allowed_hosts`) and `clone_id_to_src_paths`
  (the paths to each clone's source) (sp role). It
  converges Primary cntlr or Standby cntlr; a change of role follows
  Failover. Reply `agent_reply`, `revision`, `cntlr_info`, `bm_info_list`
  (the applied clone-bitmap chunks, one `BitmapInfo` per clone, its applied
  set carried as `chunk_id_list` of `(src_slice_idx, bm_idx)` pairs, Bitmap
  push protocol), `obs_stamp` and `save_time`.
* `PushCloneBitmap` delivers one `CloneBitmap` chunk (`cntlr_pointer`,
  `clone_id`, `src_slice_idx`, `bm_idx`, `bitmap`) to the **primary**
  cntlr's agent, per Bitmap push protocol: persist the chunk at the
  `LocalCloneBmPath` of its pair, for the clone's hydrator to read. Safe at
  any time for a chunk read when Clones says ([D3]). Reply `agent_reply`
  only.
* `GetCnInfo` and `GetCntlrInfo` return the agent's latest observation of
  the CN or the cntlr, as `GetDnInfo` does (`agent_reply`, `revision`, the
  info, `obs_stamp`). A `GetCntlrInfo` with `read_io_stats`, which only
  `InspectCntlr` sets, also reads each leg's and each namespace gate's
  counters at the call (`io_stat`, a `CntlrIoStat`).
* `GetThinDeviceBm` serves the gateway's `GetThinDeviceBitmap` (Bitmap
  reads): on the primary, for one volume and one slice, a window of the
  clusters of the slice's lvol of the volume, from the store's allocated
  clusters, in the wire convention **1 = holds no data**. It refuses the
  read unless every namespace of the volume on the node is parked and
  drained under the held request.
* `InspectGrp` serves the gateway's `InspectGroup` and `ForceStartGroup`'s
  loss guard (Repairs): on the primary, the group's mirror, and for each
  leg of the group and the new leg of its repair or migration whether it is
  attached, its role and its decoded superblock (`dnv_mirror_read_superblock`);
  with a leg, the dry run of a forced start from that leg and the further
  legs, passing the overrides the request names. It writes nothing and
  starts nothing.
* `CheckCn` and `CheckCntlr` are the health streams, one per CN or per
  cntlr, with the protocol of Check streams. Request: the ids, `revision`,
  `show_info` and `trace_id` (the sending round's id); reply:
  `agent_reply`, `revision`, `cn_info` or `cntlr_info`, and `obs_stamp`.
* `GetCnStore` serves the gateway's restore check (Controller nodes,
  CheckControllerNodeRestore): the desired state the agent holds for one
  CN, or every CN of a cluster for a zero `cn_id` — each CN's `revision`
  and `cntlr_pointer_list`, and a summary of each held cntlr request, its
  `revision`, role, `td_list`, NQNs, the largest side id and the count of
  sides of the legs of its groups and of its repairs' and migrations' new
  legs, and the `ns_id` of every namespace it holds and of every one it
  parks. It reads nothing of the node; an agent that holds no CN the request
  asks for answers `ReplyCodeUnknownObject`. Reply `agent_reply` and
  `cn_list`.

### Side provisioning protocol

A new side is a thick lvol of its disk node's store, `ext_cnt` extents of
the store's cluster, made from extents an earlier side, of any pool, may
have written; those bytes stay on the extents, and nothing on the disk node
zeroes them (Disk node). No host reads them: a host reads a pool only
through its volumes, thin lvols of the slice stores whose controller node
zeroes each new cluster before its first use (zero-on-allocate,
`dataplane.md` DP7), and the only places the nodes read at a fixed offset of
a side — the mirror's superblock area and, on the metadata group's legs,
the slice store's metadata region — are written before they are read: a
mirror's create writes zeros over the start of its data area, where a new
slice's first load reads the store's super block, then its superblocks
over the legs, wiping those of other arrays and of its own create that
never completed (Group on-leg layout), and a store's create writes zeros
over its metadata region
([D15]). This holds for every new side: made with the pool,
by a grow or an auto-grow, as a repair's new leg, or as a migration's new
leg.

**Protocol and gate.** Every new `Side` is written `provisioned` false
([D15]): `CreateStoragePool`, `GrowSlice`, `CreateRepair` and
`CreateMigration` alike, and the sp worker's grows and repairs. The dn agent
creates the side's lvol at the size the request gives, or adopts a thick lvol
of exactly that size that stands under the side's name; an lvol of another
shape is an error row and is left alone, and a side is never resized. It
reports `SideInfo.ready` while the lvol stands with that size. The sp worker
flips `Side.provisioned` true, bumping `SpRev`, from an accepted reply that
reports the side ready (sp role; `dnv-worker.md` RW18), in the record that
holds the side: the slice, or the repair or migration whose new leg it is. The
lvol is made only before the flip: once the side is provisioned an absent
lvol is an error row and is never made again (`dnagent.md` DN36). The
flip's fan-out re-syncs the side, which then exports it, and the cntlrs; the
primary attaches the leg once its side also confirms the pool's fence at the
pool's term (Failover). While the gate is closed the side's export row reads
`RES_STATUS_PROVISIONING`, as does its leg's row on the primary; a mirror,
a store or a volume that waits for that leg reads `RES_STATUS_PENDING`; and
`RES_STATUS_ERROR` stays confined to the side's own rows. The lvol
is made at every `sp_level`, `SP_LEVEL_DISABLE` included (SpLevel): it is
bottom-layer provisioning, and the level decides only the export. A new leg's
side is a new side like any other, so a repair's or a migration's copy starts
only once its side is provisioned. Reason for the gate: the flag is the
control plane's proof that the side exists with its size, which no other
reader needs to probe, and a leg is never attached over a side its disk node
has not made yet.

**Key invariant.** *Ready is a property of the side's allocation, not of
the disk extent* — extents freed and allocated again to a new side make a
new lvol, unprovisioned again, whatever they held before. The disk node
builds nothing from groups — it reads no side's `grp_id` — and
holds each side's lvol and the fence record of each pool; the sp worker
reads the side's readiness from its reply alone.

### Live-state reporting

`ResInfo` carries `res_name`, `status`, `details`, `reason` and `epoch`,
with `ResStatus`:

* `RES_STATUS_UNKNOWN` — no answer from the node, or one from an
  observation too old (`dnv-worker.md` HL7); set by *workers*, and by the
  gateway's status read on a row it has no current reading for: a pool or
  its id-to-name record it cannot read, a pool with no primary, a primary it
  cannot read, a primary's report too old, or one behind its pool while its
  health epoch is set, and a copying migration whose group's mirror the
  primary's report lacks (Clusters, GetClusterStatus); never by the agent
  itself.
* `RES_STATUS_MISSING` — the agent has not created it: a build still to
  come, a resource its pool's level suppresses, or an object that waits on
  a clone's source the node does not read as ready. The row's reason marks
  the two last (`RES_REASON_SP_LEVEL`, `RES_REASON_SOURCE_FAULT`), and the
  settle of `dnv-worker.md` HL2 waits for neither. A row alone brings no
  new `Syncup*`: the worker re-sends one on a reply's code, which a verdict
  sets for what a re-sent `Syncup*` would build or rewrite (`dnagent.md`
  SH31).
* `RES_STATUS_ERROR` — tried and failed, or there and unable to serve IO;
  `details` says why, or carries the failed call's error, cut to the row
  text cap below — *needs intervention*.
* `RES_STATUS_OK` — there and serving; with `RES_REASON_DIFFERS` it is
  there and differs from what the desired state wants in a way a converge
  rewrites and that leaves no primary without its optimized path, the
  difference in `details`.
* `RES_STATUS_PROVISIONING` — deliberately not created or being prepared:
  a side not provisioned yet, on its export row and on its leg's row on the
  primary (Side provisioning protocol): **healthy, not ready, no action
  needed**.
* `RES_STATUS_PENDING` — waiting on something else before it can be judged
  or built: a fence whose old controllers are not gone yet, a host removal
  whose controllers are not gone yet, a mirror start that waits for legs, a
  new primary's lease wait, a leg the lineage rule holds, a snapshot take
  that waits for its barrier, with `RES_REASON_SOURCE_FAULT` an object that
  waits on a clone's source the node does not read as ready (below), or,
  with `RES_REASON_SHARED_NQN`, the subsystem row of a shared NQN (below).
  A poll that outlives the call goes on in a background waiter of the
  object, and the row stays pending until its result is reported (Common
  agent rules, Waits inside a converge). It sets no health epoch: on a leg
  it neither sets nor clears one, and a side or a cntlr whose only row not
  ok is pending reads as a clean round (`dnv-worker.md` HL2). The object's
  verdict names a pending row whose wait a converge ends, so the worker
  sends its `Syncup*` again.

**No status text crosses the wire.** Every decision of the control plane
reads a typed field or a row's status and reason, never a row's `details`:
the status of an SPDK object comes from its listing's typed fields, and the
agent turns those into the rows and the typed fields below. `details` is
text for people.

**The row text cap.** Every text an agent writes into a row or beside one
is at most `AgentTextMax` bytes: a row's `details`, a repair verdict's
refusal, an `InspectGrp` dry run's refusal and each text of its list of
refusals, and the `details` of every `AgentReply` but the leftover answer.
A longer text keeps its head, which says what failed and names the object,
and its end, where a call's cause is, with "..." between
(`agent.CutAgentText`, over `common.CutRowText`); the agent's log record of
the call keeps it whole (`log.md`). The gateway cuts the text of its own
refusal it lists beside the agent's in a dry run with the same cut (Repairs,
`InspectGroup`). The leftover answer is bounded by its construction instead
(Teardown by sweep), so its head and its names stay whole. A scrub's list of
the regions whose legs differ is bounded the same way: a report gives the
list for the one group of the pool whose scrub the request asks for, and
every other mirror's reading carries the count alone (`dnv-worker.md` AR16).
Reason: the widest cntlr report and inspect reply, every such text at the
cap, then fit `GrpcMaxMsgSize` at the limits of Cardinality limits and
Common validation (Known limits), and every reply and read that passes agent
text on carries it cut. The gateway's status read cuts a text it composes
around an agent's by the same cut (`common.CutRowText`), so a row of it
holds no more (Clusters, GetClusterStatus).

`epoch` is the unix seconds of the last status change; a change of
`details` or of `reason` alone does not move it. The `revision`
returned next to an `*Info` by a `Syncup*` is that of the request the
agent holds for the object — the last one it accepted (`dnagent.md` SH8) —
whatever the outcome of its converge.

An **observation** is the real state of one DN, side, CN or cntlr as its
agent last read it: the rows of its `*Info`, the code that says whether the
object is clean or what is left over, the revision of the request the
agent held for the object while the converge or read that made it ran, the
time by the node's clock when that converge or read ended, and the trace
id of the call whose converge or read made it (`dnagent.md` SH28, SH29).
The end of a converge stores one, unless the converge's call is cut off,
and so does the end of a background read, which a check round starts,
unless a syncup cancelled it (`dnagent.md` SH29, SH30). A
`Check*` round and a `Get*Info` answer at once from the latest one and
read nothing themselves, but for the counters an inspect call's
`GetCntlrInfo` or `GetDnInfo` asks for, read at the call beside the
observation and kept in no observation: their `agent_reply`, `revision` and
`*Info` are the observation's, and their `obs_stamp` gives its time and
trace id, the agent's clock as it answers and the start of a converge of
the object in flight. Every stamp also gives the time the agent started, by
the node's clock, and whether the node's `dnv_tgt` of the agent's role
started since the agent's local store last saved an instance
(`data_plane_restarted`, `dataplane.md` DP20), true for the rest of the
agent process's life once seen; while the agent's startup reconcile runs
every round and info read answers `ReplyCodeStarting` with no observation
(`dnagent.md` SH33), by which the worker holds its verdict for a bounded
time, unless the data plane restarted (`dnv-worker.md` HL8). A round or an
info read of an object the agent does not hold refuses it as unknown
(`dnagent.md` SH25); its stamp carries no observation time, nor does the
stamp of one about an object the agent holds but has not observed yet. When
the agent accepts a `Syncup*` request, its reply's `obs_stamp` gives the
observation its converge stored, and its `save_time` when the agent saved
the request; a reply that refuses the request, at a gate or because its save
failed (Common agent rules, Revision gate), carries neither, and no `*Info`
or bitmap info (`dnagent.md` SH28); the refusal of an agent still starting
carries no `*Info` and no save time either, and a stamp that gives only its
answer and start times. The worker judges an observation by its age, which
it takes on the node's own clock from the times the agent's stamps carry
(`dnv-worker.md` HL7). Reason: an answer that read the node itself, or
waited for a converge's lock to read it, would make a busy node miss the
worker's rounds; the cost is that a change on the node that no converge
makes reaches the worker one round later.

**The rows and the typed fields.** Map keys are the obvious owner ids.

* `DnInfo`: the rows `disk_info` (the disk bdev, and its adapter where the
  agent has one, as `dnv_tgt` opened them, and the latest probe read of the
  disk, `RES_STATUS_ERROR` while it failed: `dnagent.md` DN50),
  `listener_info` (the agent's NVMe/TCP listener),
  `local_store_info` (the agent's local store: `RES_STATUS_ERROR`, with the
  latest refused write's error, from a save the disk refused until a later
  save or probe holds) and `lvstore_info` (the disk node's store), which the
  dn role reads for the node's health (`dnv-worker.md` HL1); the store's
  typed fields beside an OK `lvstore_info` row (`lvstore`, a `StoreInfo`);
  the node's `dnv_tgt` (`data_plane`: its version, API version, instance
  and build, product or test, `dataplane.md` DP18);
  and the **disk counts** (`disk_counts`), a part that holds numbers and no
  status: the store's data clusters and its free clusters, one cluster being
  one extent, under the names of the record's `total_ext_cnt` and
  `free_ext_cnt`. The agent sends the counts only beside an OK
  `lvstore_info` row and leaves them out otherwise, so a reader tells a
  count not known from a zero. They are no row and set no `err_epoch`
  (`dnv-worker.md` HL1): the dn role compares their free extents with the
  record's `free_ext_cnt` (dn / cn roles; `dnv-worker.md` RW13), nothing
  writes them to etcd, and `InspectDiskNode` returns them as the agent
  reports them, to set beside the record `GetDiskNode` returns (Disk
  nodes).
* `CnInfo`: the rows `listener_info` (the agent's host-facing listener) and
  `local_store_info`, and `data_plane`.
* `SideInfo`: the rows `side_info` (the side's lvol) and `export_info` (its
  leg subsystem, with its namespace, its listener and its admitted host,
  `RES_STATUS_MISSING` with `RES_REASON_SP_LEVEL` at `SP_LEVEL_NO_SIDE` and
  above, and `RES_STATUS_ERROR` for a fence the node refuses: a lower term
  than it holds, or its term with another host); the pool's typed fence on
  the node (`fence`: term, host NQN, confirmed: every other host removed
  from the pool's leg subsystems on the node, every controller of another
  host and every older controller of this host gone, then this host
  admitted; Failover); and `ready` (Side provisioning protocol).
* `CntlrInfo`: the rows `leg_id_to_leg` (each leg's controller to its side's
  subsystem), `grp_id_to_mirror`, `slice_id_to_concat`, `slice_id_to_store`,
  `td_id_to_volume` (each volume's lvol in each slice, `slice_id_to_lvol`, and
  its stripe, `stripe_info`, for a pool of more than one slice),
  `ns_id_to_gate`, `ns_id_to_namespace`, `ss_id_to_subsystem`,
  `xfer_id_to_gate`, `xfer_id_to_subsystem`, `xfer_id_to_namespace` and
  `clone_id_to_source`; and typed fields, which are no rows and which no
  health rule reads as rows: per group the mirror's reading
  (`grp_id_to_mirror_info`, `MirrorInfo`: its state, term and generation,
  whether its start decided clean and whether it ran with force, its lease
  (held, serving), its resync, its scrub (active, progress, the regions whose
  legs differ, and the request it saw end, `done_epoch`), and each slot: the
  leg, the slot's UUID, its state, its fill (catch-up, compare or copy, with
  its progress), the failure that took the leg out with its NVMe status, and
  what an out leg missed; and the last fill of the instance that stopped
  for want of a readable source, `fill_stop`: the leg being filled, the
  healthy leg whose read failed, the region and the count of such stops);
  per group, on a primary, the largest term at which its node's forced
  start of the group's mirror acted (`grp_id_to_forced_term`, from the
  node's made file; `cnagent.md` CN60); per slice the store's typed fields
  (`slice_id_to_store_info`, `StoreInfo`: cluster size, data clusters, free
  clusters, metadata pages in use and in all, the metadata region's size and
  the size the store may grow to); per namespace and per transfer the gate's
  (`GateInfo`: mode, state, and `parked_drained`, the gate failed and drained
  every IO under the held request); per clone its copy's (`CloneInfo`:
  clusters hydrated of the total, `detached`, every lvol of the clone free of
  its source, `degraded`, an lvol opened without its source, and
  `parented`, every slice's lvol of the clone's volume made an esnap clone
  of its source, which its detach does not undo); per repair
  the primary's verdict (`rep_id_to_repair_info`, `RepairInfo`: `started`, the
  new leg holds a slot of the mirror; `refusal`, why the primary does not add
  the new leg; `whole`, the new leg healthy and the bad leg gone from the
  mirror), given only while the group's mirror runs; `term_served`, the term
  the cntlr serves at, its term file naming the term served after the lease
  wait or its skip and its listener optimized for every attached namespace not
  parked; `released`, the term of a request in HOLD whose release has ended
  (Failover, Planned handover); `held_leg_list`, the legs the lineage rule
  holds with the forced-start record each carries; `stack_left`, a
  standby's sweep left a mirror, a concat, a store, a stripe or a gate with a
  base of the cntlr, so a promotion would serve nothing until the removal goes
  through; and `unreached_leg_id_list`, on a cntlr whose request does not
  make it the primary, the member legs whose listener its agent's dial did
  not reach (`cnagent.md` CN60). The sp worker reads the typed fields as
  fields: the legs' health from the primary's mirror slots (`dnv-worker.md`
  HL2), auto-grow from the store's fields (`dnv-worker.md` AR6), the stages
  of repairs and migrations from the verdicts and the slots (`dnv-worker.md`
  AR11), the created flags (sp role), the handover's phases from `released`
  and `term_served` (`dnv-worker.md` RW22), a term not served from
  `term_served` (`dnv-worker.md` HL10), the scrub from the mirror's
  `done_epoch` (`dnv-worker.md` AR16), the clone latch and the clone
  drain's wait from `detached` (`dnv-worker.md` CLD13, CLD14), the record of
  a clone's start from `parented` (`dnv-worker.md` CLD15), the
  clear of a forced-start mark and the group's forced term from
  `grp_id_to_forced_term` (`dnv-worker.md` AR13), and the failover's
  candidates from `stack_left` and `unreached_leg_id_list`
  (`dnv-worker.md` AR5); the status read names a fill's `fill_stop`
  (`gateway.md` GW20).

`reason` (`ResReason`) is the cause of a row's status where a rule gives
one; a control-plane decision reads it where the list below says so, and
otherwise it tells the operator:

* `RES_REASON_NONE` on a row no rule gives a reason.
* `RES_REASON_SP_LEVEL` on every `RES_STATUS_MISSING` row the pool's level
  suppresses, the cn agent's and a side's export row at `SP_LEVEL_NO_SIDE`
  and above, and `RES_REASON_SOURCE_FAULT` on every row the cn agent writes
  because a clone's source is not ready, whatever its status (`cnagent.md`
  CN18), a reading of this node and not a fault proven on the source's: the
  settle of `dnv-worker.md` HL2 reads such a row, and a suppressed one, as
  built.
* `RES_REASON_DIFFERS` on an `OK` row of an object that is there and differs
  without leaving a primary short of its optimized path, as a listener's
  ANA state that differs from the wanted one, the wanted one not optimized;
  one wanted optimized that is not reads `RES_STATUS_ERROR` instead. The
  object's verdict names the row, so the worker re-sends its `Syncup*`
  (`dnagent.md` SH31); no health rule reads it, so such a row is healthy.
* `RES_REASON_PARKED` on the `OK` row of a parked namespace
  (`Namespace.suspended`): its listener's ANA state inaccessible and its
  gate failing every IO.
* `RES_REASON_SHARED_NQN` on a host-facing subsystem row of a cntlr whose
  NQN the stored request of another cntlr of its node also names:
  `RES_STATUS_PENDING` for the cntlr that builds the subsystem and
  `RES_STATUS_ERROR` for any other, whose health epoch then follows as for
  any error row, so the worker's cntlr replacement moves it; that other
  cntlr's namespace and gate rows under the NQN read `RES_STATUS_ERROR`
  with the same reason (not built); no health rule reads the reason, and
  the gateway's status read gives the pending row a text of its own
  (`gateway.md` GW20).
* `RES_REASON_VOLUME_LOST` on the `ERROR` lvol row of a created volume whose
  lvol a slice's store does not list: its data is gone from that slice, and
  the agent never creates the lvol again; `RES_REASON_VOLUME_NOT_ADOPTED` on
  the `ERROR` lvol row of a volume not yet created whose lvol name the store
  lists as something other than an empty plain lvol, which the agent does
  not adopt; and `RES_REASON_STORE_LOAD_FAILED` on the `ERROR` store row of a
  slice whose store the record says is created and whose base holds no
  valid store (the load answered EILSEQ, ENXIO or EINVAL) or holds a store
  of another name, over which the agent never creates a store; a load
  refused for any other cause, or not answered, is an `ERROR` row with no
  reason, which the verdict names (`cnagent.md` CN13);
  `RES_REASON_VOLUME_DEGRADED` on the `ERROR` lvol row of a created volume
  whose lvol lists degraded (an esnap clone that opened without its source,
  or another lvol listed degraded) while no clone of the request that the
  agent does not hold detached names the volume: it has no bdev and can
  never be detached (Clones; `cnagent.md` CN14); and `RES_REASON_CLONE_REFUSED` on
  the `ERROR` source row of a clone the primary does not start, its
  destination holding data or its source's size not the volume's (Clones).
  `dnv-worker.md` HL2 reads the five: the stores live on the pool's legs,
  and every primary reads the same clone source, so every primary meets the
  same rows, and a failover or a replacement would move nothing but the
  host paths.
* `RES_REASON_NO_SPACE` on the `OK` store row of a store with no free
  cluster: a write that allocates waits in its namespace's gate for a grow,
  up to the pool's gate hold, while the pool can grow, and fails with
  Capacity Exceeded at once where it cannot (`cnagent.md` CN66); auto-grow
  adds data groups before that (`dnv-worker.md` AR6), and the row needs no
  reaction of its own;
  `RES_REASON_MD_PAGES_LOW` on the `OK` store row whose metadata pages in use
  reach the warning mark of its total: the snapshots and volumes the store
  can still hold run short, since its metadata region does not grow (Known
  limits).
* `RES_REASON_LEASE_LOST` on the mirror row of a mirror whose lease is not
  held: the cntlr is deposed and tears its stack down, and the failover
  moves the pool, or with no other candidate gives the same cntlr a new term
  (Failover, The fence watch; `dnv-worker.md` AR5).
* `RES_REASON_LINEAGE_HELD` on the `PENDING` row of a leg the lineage rule
  holds (Repairs, ConfirmLegWipe): the worker repairs no such leg
  (`dnv-worker.md` AR8).
* `RES_REASON_BELOW_FORCED_TERM` on the `PENDING` mirror row of a group
  whose ordinary start waits because every given leg's newest superblock
  is older than the group's last forced start (Repair, Forced start): the
  status read lists it as a group row (`gateway.md` GW20).
* `RES_REASON_DATA_PLANE_RESTARTED` on a primary's `ERROR` rows after its
  node's `dnv_tgt` restarted under the term it built its stack under: the
  cntlr keeps the standby shape until a request at a higher term comes, and
  the failover moves the pool, or with no other candidate gives the same
  cntlr a new term (A data-plane restart; `dnv-worker.md` AR5).

An agent sets a reason from what its own pass established, never from a
row's text.

`RES_STATUS_PROVISIONING` **never** sets `err_epoch` (dn / cn roles, sp
role) and never counts as a bad status for the capacity keys (Capacity
index keys). Only a side's own provisioning carries it: the side's export
row and its leg's row on the primary.

### Bitmap push protocol

The has-data bitmaps of Clones reach the data plane exclusively through one
**unary** RPC, `PushCloneBitmap` of `ControllerNodeAgent`, never through
`Syncup*`:

* **Chunk source:** the `CloneBitmap` keys in etcd, addressed by the pair
  `(src_slice_idx, bm_idx)`: `src_slice_idx` below `src_slice_cnt`, itself
  at most `MaxSliceCntPerSp`, and `bm_idx` below `MaxCloneBmCnt` chunks
  **per slice**.
* **Chunk meaning:** each chunk is a **self-positioned** slice of source
  slice `src_slice_idx`'s bitmap, one bit per cluster of the source's store:
  chunk (s, b) holds the bytes of slice s's bitmap from b × C on, for its own
  length of at most C = `CloneBmChunkBytes` (Clones); `AppendCloneBitmap`
  may keep growing it within C.
* **Receiving agent:** the CN hosting the **primary** cntlr, whose
  hydrator alone copies the clone.
* **Request fields:** `cluster_id`, `cn_id`, `cntlr_pointer`, `clone_id`,
  `src_slice_idx`, `bm_idx`, `bitmap` (no `revision`: below).
* **Local chunk file:** `LocalCloneBmPath` of the cluster, cn, sp, clone
  and the pair.
* **Applied-set report:** `SyncupCntlrReply.bm_info_list`, one `BitmapInfo`
  per clone, `res_id` the `clone_id`, the applied set in `chunk_id_list` as
  `(src_slice_idx, bm_idx)` pairs.
* **Use:** the hydrator reads every present chunk through the source's and
  the volume's geometry, and copies no cluster a chunk marks as holding no
  data (Clones).

**Why chunked, why positioned.** A whole clone bitmap might be too large for
one etcd value (`GetThinDeviceBitmap` is paged for the same reason), so it
is cut into chunks, and each chunk's address fixes its position so the
receiver can place it. `src_slice_idx` picks the source slice and `bm_idx`
fixes the chunk's byte offset within that slice's bitmap at the fixed
quantum C, independently of any other chunk's existence or length. Chunks
are therefore order-independent among each other, gap-tolerant, and
growable in place; skipping the all-zero chunks of a mostly-written slice is
a legitimate optimization, not a protocol violation. An absent chunk reads
as all-zero (= every cluster holds data) and a short chunk's missing tail
reads as holding data — always the safe direction, a cluster copied instead
of skipped.

C is sized so that a grown chunk value plus the rev-bump put stays inside
etcd's default request-size cap, so a clone append asks nothing of
`EtcdMaxRequestBytes`, and every `PushCloneBitmap` message far inside
`GrpcMaxMsgSize`; `MaxCloneBmCnt` chunks bound the bitmap of one slice, and
`MaxSliceCntPerSp` slices of them bound one clone's bitmaps, measured
against etcd's default storage quota. With the defaults the bitmaps are far
smaller: the chunking exists for the value-size and message-size limits, not
because bitmaps are inherently huge.

**The push, end to end.** A push is one `PushCloneBitmapRequest` carrying
the cluster and node ids, the object's addressing ids (`cntlr_pointer` and
`clone_id`), the chunk address (`src_slice_idx` and `bm_idx`) and the raw
chunk bytes. It carries **no revision and is gated on none**: the chunk is
position-addressed data under an id that is never reused, applying it never
advances the agent's stored revision, and an agent that does not know the
object refuses the push by name — so a push planned against a report that a
newer desired state has replaced is either still correct or refused, and a
revision gate would only ever discard work the next round is about to redo.
The worker learns what is missing from the applied sets the `SyncupCntlr`
replies carry — the chunks etcd holds that the set does not list, compared
as whole pairs — and pushes them one chunk per request, one in flight per
clone, in ascending address order (deterministic only: the chunks are
positioned), to the CN hosting the primary cntlr; calls for different clones
are independent. A failure ends that clone's plan and is remembered
nowhere: the object's next accepted `Syncup*` reply reports its applied set
again, and what is still missing is planned again from that (`dnv-worker.md`
BM1 to BM6); a reply that refuses the request, at a gate or for a failed
save (`dnagent.md` SH9), gives the worker no applied set (`dnv-worker.md`
RW5).

**The agent's contract.** Its only gate is the object's identity and the
chunk's address, never a revision: a `clone_id` it does not know, or a chunk
address the clone cannot hold, is refused with a non-zero `code`. A chunk
equal, byte for byte, to the one it holds at that address is answered OK and
neither saved nor applied again. Otherwise it **persists before it
applies**: the chunk goes to its `LocalCloneBmPath` file first, with the
atomic, durable replace of Common agent rules, and a save that fails refuses
the push with `ReplyCodeSaveFailed`; only a saved chunk counts as applied,
and the clone's hydrator reads it at its next pick of clusters, an absent
chunk, a short chunk's tail and a slice holding no chunk all reading as
holding data. A chunk that arrives before the clone's hydrator runs, or
while the primary does not serve the clone, is kept and read once the
hydrator runs, by a new primary or after an agent restart among others.

**Grown clone chunks ([D8]).** `AppendCloneBitmap` may append more bytes
to a chunk `(src_slice_idx, bm_idx)` already pushed and
acknowledged — up to the chunk's `CloneBmChunkBytes` ceiling. The worker
therefore memoizes, per clone, `src_slice_idx` and `bm_idx`, the etcd mod
revision of the chunk it last pushed, and pushes again a chunk whose mod
revision advanced past it (`dnv-worker.md` BM5); the agent overwrites the
stored file whenever a received payload differs from it. If the child that
pushes changes — a worker change (crash, shard re-ownership), or a restart
of the child on the same worker (`dnv-worker.md` RW14) — the memo is lost,
and a chunk that grows afterwards while staying in the acknowledged set may
keep its shorter version at the agent — accepted: a source bitmap read when
Clones says is a pure optimization that never affects correctness (Clones);
the only cost is copying some clusters that could have been skipped. A
failed persist of a grown chunk refuses the push, so the memo keeps its
older mod revision and the worker pushes the chunk again.

### Check streams

The four `Check*` RPCs — `CheckDn`, `CheckSide`, `CheckCn` and
`CheckCntlr` — are the only bidirectional streams of the agent services.
They carry no desired state — `Syncup*` does that — and exist so a worker
can watch an object's state cheaply: a round answers at once from the
agent's latest observation of the object (Live-state reporting) and can
start the background read that makes the next one, which a `Get*Info`
never does (`dnagent.md` SH28, SH29), save while the agent starts, when
every round answers that it is starting (`dnagent.md` SH33):

* **One stream per object.** The owning worker keeps one `CheckDn` per DN,
  one `CheckSide` per side of an SP (`dnv-worker.md` RW14), one
  `CheckCn` per CN and one `CheckCntlr` per cntlr open for as long as it
  owns the object (Membership and shard ownership). A worker's open streams
  therefore grow with the objects its shards hold (Known limits). Rounds are
  **worker-initiated**: one request per health round, exactly one reply per
  request, never an unsolicited agent message. The round interval is the
  object kind's field of `ClusterConf.health_check_conf` (`dn_interval`,
  `cn_interval`, `side_interval`, `cntlr_interval`, in seconds; a request's
  zero becomes `DefaultHealthCheckInterval` at `CreateCluster`, within
  `MinHealthCheckInterval` and `MaxHealthCheckInterval`, Common validation —
  a **stored** zero is invalid and costs the object its whole round, not a
  default).
* **Request:** the object ids (`cluster_id` and `dn_id` or `cn_id`, plus
  `side_pointer` or `cntlr_pointer`), `revision` — the worker's current
  **desired** revision for the object (`dnv-worker.md` RW4; the agents
  ignore this request field, and the mismatch check below is the worker
  comparing the *reply's* revision against desired) —, `show_info`, and
  `trace_id`: the id of the worker round that sent it, under which the
  agent answers the round and runs the background read the round starts,
  because the stream's metadata names only the round that opened it
  (`grpc.md` T3; `dnagent.md` SH29).
* **Reply:** `agent_reply`, `revision` and the `*Info` of the agent's
  latest observation of the object — so `revision` is the revision of the
  request the agent held for the object while the converge or read that
  made that observation ran — and its `obs_stamp` (Live-state reporting):
  * `show_info` true ⇒ the agent fills the observation's complete
    `*Info`;
  * `show_info` false ⇒ the `*Info` is filled on the stream's first reply
    that has an observation to carry, and whenever the observation's
    `*Info` differs from the last one sent on this stream — protobuf
    equality, so any changed row, `details`, `epoch` or typed field counts,
    a side's `ready` mark and its fence included, which the sp worker's
    flip and relay read (sp role) — and is left unset otherwise
    (`dnagent.md` SH26).
* **Revision check, and the re-sync it drives.** The worker re-issues the
  object's `Syncup*` when the reply's `revision` differs from the
  **desired** one or when `agent_reply.code` is non-zero at all,
  `ReplyCodeLeftover` included — which is the whole of the sweep's retry
  machinery (Teardown by sweep; `dnv-worker.md` RW4 and RW5) — save on a
  reply whose observation is too old, which re-issues nothing (Health,
  below), and on a reply that the agent is starting, which re-issues
  nothing either (`dnv-worker.md` HL8).
* **Health.** The worker turns a broken stream, a missing reply within the
  round timeout, a reply whose observation is too old, or `RES_STATUS_ERROR`
  entries in the `*Info` into the `err_epoch` updates of dn / cn roles and
  sp role (`RES_STATUS_UNKNOWN` is what the worker records itself while the
  stream is dead, Live-state reporting). A reply whose observation is too
  old counts as a missing reply; how old is too old, and why, is
  `dnv-worker.md` HL7, which also makes the first round after a pause in the
  worker's rounds of an object give no verdict on an observation that ended
  before that round. A reply that the agent is starting is no verdict while
  the agent has been starting for less than the cluster's start hold,
  counted from the first of its starts since the worker last judged a round
  of the object, and a missing reply once it has been starting longer, and
  the end of each start is a pause in the worker's rounds; an agent whose
  stamp says its node's data plane restarted gets no such hold, since its
  node holds nothing of what it served (`dnv-worker.md` HL8). An enabled
  primary whose agent refuses a `SyncupCntlr` newer than the request it
  holds, with an invalid conf or a failed save, is unhealthy on the rounds
  that answer, accepted, from the older request; a refused re-send of the
  request it holds makes no round unhealthy (`dnv-worker.md` HL9). The
  `Check*` replies are the primary health signal; the `Syncup*` replies are
  the secondary one.

### Teardown by sweep

Creation is driven by the desired state alone; **removal is driven by the
difference between the desired state and the live node**. An agent never
derives what to remove from what it remembers — not from the plan it
applied last time, not from a list of removals it owes, not from a flag
saying that one failed. It lists what its node's `dnv_tgt` actually holds,
subtracts what the desired state wants, and removes the rest. This is the
contract both roles share.

The reason is that a removal derived from "applied plan minus new plan" is
forgotten the instant the new plan is stored, so a removal that failed is
never attempted again — the object stays in `dnv_tgt` with nothing left
anywhere that names it. The node cannot forget in that way: while the
object is there, the next listing finds it.

* **Actual minus desired, at two scopes.** *Node-level*, in `SyncupDn` and
  `SyncupCn` and at startup, under the node write lock: everything
  belonging to a side or a cntlr whose pointer has left the parent's list,
  plus the objects no side or cntlr can be read off at all. *Object-level*,
  inside one side's or cntlr's own converge, under the node read lock plus
  that object's own lock, so the objects of one node converge
  concurrently: that object's resources minus its **wanted set**, which is
  what the converge's build would ensure for the stored request, with every
  object a wait merely postpones left in the set — a leg whose fence is not
  confirmed yet, or a mirror that waits for its legs, is wanted although the
  build skips it, or the pass that is about to build it would sweep it away
  first. The node-level pass never touches a side that *is* in the pointer
  list on the dn, nor the objects of a cntlr that *is* in it on the cn, even
  when its own file is missing: the pointer arrives before the object's
  `Syncup*` (Common agent rules), and after a lost local store the objects
  must be adopted again by that `Syncup*`.
* **Attribution by name first, and "not mine" is not "nobody's".** Two
  questions are asked of every object a listing finds, in this order: *is
  it mine*, then *does anything still want it*. Every object dnv makes in
  `dnv_tgt` is named from ids — the cluster, the node and the pool — so its
  name, or for a leg subsystem, whose name carries no node, its namespace, a
  side lvol of the agent's own store, or else its only listener, the
  agent's own, says which agent it belongs to (Naming; `dataplane.md` DP21,
  DP22), and a host-facing subsystem with the user's NQN is attributed by
  the requests the agent holds and otherwise by its dnv model and serial.
  Several agents share one `dnv_tgt` — a disk node machine runs a dn agent
  per disk on one DN-role process — so an object attributed to another
  agent is **foreign** and is never touched, and only one that no object
  of this agent's requests can account for is **unowned** and removable:
  "I cannot attribute it" followed by a removal takes a healthy sibling's
  object, and skipping the first question is how a sweep does exactly
  that. A name that does not decode exactly is not dnv's and is never
  touched: the parsers are strict.
* **An orphan waits out a grace.** An object that a syncup of this agent
  process dropped goes in that pass: on a cn agent through its prompt set
  (`cnagent.md` CN21), on a dn agent as the dropped side (`dnagent.md`
  DN32). Any other unowned object of the agent's own names, one that no
  request accounts for and no syncup of this process dropped, is removed
  only once `OrphanGrace` has passed since this agent process first listed
  it, on the agent's monotonic clock; an agent restart starts every grace
  again. Reason: such an object may be a build in flight between two calls,
  of this agent or of another agent of the same `dnv_tgt`, which a sweep
  must not take from under it.
* **The object ends at pointer removal; the parent's list is persisted
  first.** An object whose pointer has left the list is ended in the same
  pass, as Common agent rules says per role, and the parent's own request is
  persisted **before** the sweep, not after it: a sweep's calls can wait
  — a host removal waits until the host's controllers are gone, a store's
  unload until its writes end — and a request cancelled in that wait would
  skip a save made after the sweep, leaving the next startup to rebuild the
  object from the old list. With the new list on disk first, a crash
  mid-sweep is nothing worse than a startup sweep (`dnagent.md` SH5, SH7).
* **A listing that did not answer licenses no removal.** "Actual minus
  desired" with an unanswered listing subtracts to *remove nothing*, which
  looks like the safe direction and is not: an empty actual is also the
  shape of "there is nothing left", so every removal gated on ABSENCE
  rather than on presence fires — the hold rule below never triggers, and
  an object goes as though nothing above it held it. A listing that did
  not answer (`nvmf_get_subsystems`, `bdev_get_bdevs`,
  `bdev_lvol_get_lvstores`, `bdev_lvol_get_lvols`,
  `bdev_nvme_get_controllers`, `dnv_mirror_get`, `dnv_concat_get`,
  `dnv_gate_get`, `dnv_stripe_get`, `dnv_stripe_view_get`) is therefore
  reported as a failed listing — the verdict is not clean — and licenses no
  removal derived from it; recording a failure is not the same as acting on
  one, and nothing downstream reads the failure list before removing.
* **"Gone" is never inferred from a call that did not answer.** A call
  that **did not answer** — timed out, its connection lost — has told the
  caller nothing at all, and in particular has not said the object is
  absent: `dnv_tgt` may well have completed it (`dataplane.md` DP14). So
  no such error decides. An answer that the call removed the object, or
  that the object is not there, does, or a fresh listing, and a listing
  that did not answer either reads as *unknown*, which counts as still
  present. On the DN a side's lvol goes before its record only on a
  verified removal, since extents a live lvol still holds are not free.
* **Top-down, and an object goes only once nothing above it holds it.**
  The layers are the stacks of Disk node and Primary cntlr read
  downwards: on a cn the gates, the stripes, the volume lvols, the stores,
  the member views, the concats, the mirrors, the controllers and the
  subsystems; on a dn the leg subsystems, then the side lvols. Every
  unwanted object is attempted in that order, but one that an object above
  it still holds stays — a stripe a gate holds, a mirror a concat holds, a
  leg controller a mirror holds, a side lvol a leg subsystem exports: a
  mirror pulled out from under a store, or a leg controller from under a
  running mirror, is destructive, while a pass that simply runs again next
  round costs nothing. What stays is reported as a leftover without being
  touched. A store goes unloaded clean while the cntlr serves at its held
  term and abandoned otherwise, and a mirror stopped in order only under a
  served term and deleted otherwise (Failover).
* **The verdict is recomputed, and kept only to be reported.** "Something is
  left" is the result of one comparison, never a flag. A converge's sweep
  makes it as it removes; the background read a check round starts reads the
  node afresh and runs the same comparison with nothing touched
  (`dnagent.md` SH29). Each keeps its verdict only as the code of the
  object's observation (Live-state reporting), which the agent reports and
  never acts on, and a `Check*` round or a `Get*Info` answers from the
  latest one, removing nothing. A change that no converge makes shows in the
  verdict once a read has found it, and a converge's observation carries its
  own sweep's code. A leftover that has since gone stops being reported once
  a read or a converge finds it gone, and one that is still there keeps
  being reported without anything having remembered it.
* **A leftover travels as `ReplyCodeLeftover`.** It is the one per-resource
  outcome that cannot ride in the `*Info` rows of Live-state reporting:
  those rows are keyed by the ids of *wanted* objects, and a leftover is by
  definition something nothing wants. The code means **accepted with
  residue** — the desired state is stored and the converge built what it
  could — and is not a rejection: the worker reads the reply's rows exactly
  as for code zero and re-issues the object's `Syncup*` on a round whose
  reply carries it, save a round whose observation is too old, as Check
  streams says (`dnv-worker.md` RW4, RW5), and nothing on the agent
  re-drives a sweep because something is left. The startup case needs no
  recovery step, because the startup reconcile stores an observation of
  each object it converges, and the first `Check*` that finds the agent's
  start ended answers from it, with whatever that reconcile's sweep left on
  the node, unless a later converge has stored another; a round during the
  reconcile answers that the agent is starting (`dnagent.md` SH33).
  `details` names the leftovers, each by the kind of `dnv_tgt` object it is
  (`agent.LeftoverKindMirror` and its siblings) and its name, at most
  `maxLeftoverNames` of them, and reports, in at most as many failure lines,
  each naming what failed whole and its error cut to `AgentTextMax`
  (Live-state reporting), a listing that did not answer the same way — an
  answer the agent cannot trust cannot prove the node clean — as it does
  each role's conditions that only a `Syncup*` cures (`dnagent.md` SH31).
  The agent log carries the full list (`log.md`, Leftovers), so a lingering
  leftover is visible on every pass that finds it rather than once.

## Workers

The worker contract: how the `dnv-worker` instances share the work, what
each role watches and drives, and the automatic reactions. `dnv-worker.md`
owns the worker and its mechanics; this section states what the other
components rely on.

### Membership and shard ownership

Membership is heartbeat-based and uses no etcd lease ([D17]). Each
`dnv-worker` process mints one random seed per incarnation and, for every role
it carries, keeps its registration (`WorkerReg`, Key table) refreshed every
vote interval and watches the registry of that role; an observer judges a
registration live or dead by its own clock since the put it last saw, never by
the stored epoch, and commits a change into its **effective membership** only
once the change has held for its grace time, a join's or a leave's; a leave's
is the shorter by default, so that a dead worker's shards are driven again
sooner. A flapping worker thus never becomes effective and never blocks others
(`dnv-worker.md` VW3, VW5). Per role and shard the effective member with the
largest ticket — a hash of its seed, the role and the shard code — owns the
shard: deterministic on every worker, no coordinator, and a membership change
moves only the shards whose winner changed (`dnv-worker.md` VW9). A worker
acts only on the shards it owns, and it **fences** itself — stops driving
everything and rejoins as a fresh identity — when its own heartbeat stops
reaching etcd or stops being echoed by the watch of one of its roles, when
a peer, or its own observer, has committed it dead, or when it reaches etcd
but none of its agents while another worker is live (`dnv-worker.md` VW5,
VW8).

### dn / cn roles

For each owned shard a dn-role worker watches the shard's `DnRev` keys
(`DnRevPrefix`), a cn-role worker its `CnRev` keys (`CnRevPrefix`); the key
yields the node's id and the value its revision and `addr_port` ([D10]).
The worker reads the node's desired state — the `DnConf` or `CnConf` keyed
by that `addr_port`, plus the `ClusterConf` — and calls `SyncupDn` or
`SyncupCn` at that `addr_port` with that revision; the sides' and cntlrs'
details are the sp role's to push (`dnv-worker.md` RW13). A put whose only
change is `addr_port` (a moved node, Revision keys and the sync fan-out)
therefore re-syncs the node at its new endpoint without the worker ever
seeing the node disappear; on a delete the worker stops syncing and
health-checking the node (`dnv-worker.md` SW3). The worker also keeps a
`CheckDn` or `CheckCn` stream (Check streams) open to every owned node,
and from its rounds and the syncup replies it maintains `DnConf.err_epoch`
or `CnConf.err_epoch` and the node's capacity key (Capacity index keys) in
STMs that bump no revision: unhealthy sets the epoch and deletes the key,
recovered clears the epoch and recreates the key (`dnv-worker.md` HL1,
MD4). A round whose reply carries a `revision` other than the desired one
or a non-zero code re-issues the `Syncup*`, save a round whose observation
is too old and one that the agent is starting, which issue none
(`dnv-worker.md` RW4, HL7, HL8).
`RES_STATUS_PROVISIONING` is **not** a bad status and never sets
`err_epoch` or removes a capacity key ([D15], Live-state reporting).

**The format mark.** A disk node's record starts with `DnConf.formatted`
false, and while it is false the node takes no side and has no capacity
key (Disk nodes). The dn role sets it, in a write that bumps the node's
`DnRev`, from an accepted reply of the node that reports its store
(`lvstore_info` OK), and nothing clears it (`dnv-worker.md` RW13). The flag
rides in every `SyncupDn` from then on: an agent creates a store only over a
disk node not marked formatted, so a store that does not load
stays an error row, never a fresh store over data (`service DiskNodeAgent`).

**The disk counts.** From a disk node's disk counts (Live-state
reporting) the dn-role worker also compares the node's own free extents
with the record's and logs a disagreement that two compares in a row find,
each from a round whose observation is new to the worker (`dnv-worker.md`
RW23); it writes nothing for it (`dnv-worker.md` RW13).

### sp role

An sp-role worker watches the `SpRev` keys of each owned shard
(`SpRevPrefix`); the key yields `cluster_id` and `sp_id`, the value the
revision and `sp_name` — the `SpConf` key suffix, so this path needs no
`sp_id_to_name` lookup ([D10]). On a bump it loads the SP and fans out
`SyncupSide` to **every side** of the SP, the sides of the new legs of its
repairs and migrations included, and `SyncupCntlr` to **every cntlr**, with
the new revision; each request always carries the full desired state
(Common agent rules), and each side's DN and each cntlr's CN is resolved by
reading the `DnConf` or `CnConf` at the record's endpoint (`dnv-worker.md`
RW14).

**The term and the fence in every request.** The pool's term is the
`primary_revision` of its primary, the revision of the transaction that
gave that cntlr the role under its current term; no primary's term is zero,
since a pool's first primary takes the revision of the pool's create. Every
`SyncupCntlr` carries the term, standbys' included, and every `SyncupSide`
carries the pool's fence: the term and the primary's host NQN of that term
(Naming), absent only while the pool has no primary (`dnv-worker.md` RW15,
RW16). A side's reply reports the pool's typed fence on its node
(Live-state reporting), and the coordinator keeps each side's latest one.

**The relay of confirmations.** Every `SyncupCntlr` of the primary carries
`leg_id_to_fence`: for each leg of its request, a group's or a new leg of a
repair or a migration, whose side last reported its fence confirmed at the
request's term and the primary's host NQN of that term, that fence; and
nothing older. The primary attaches only the legs it names (Failover). The
part is derived from the sides' reports when the request is built, so it
changes at an equal revision, and the agent saves and applies again a
request of an equal revision (Common agent rules; [D24]); when the
coordinator sends the primary's request again, and which fence it keeps
for a side it cannot drive, is `dnv-worker.md` RW24's. The two other
derived parts, each transfer's clone-source hosts (the clone-source host
NQN of every cntlr of every pool of the cluster that clones from the
transfer) and each clone's paths to its source (the listeners of the
source pool's current cntlrs, for a source in the cluster), follow other
pools' records, and every transaction that changes them bumps this pool's
revision too, so a change the request shows at an equal revision is sent
the same way (`dnv-worker.md` RW16).

**The holds.** The fan-out holds requests back in three waits, in order.
The **demotion hold** hands a cntlr the fan-out makes a standby — after a
failover, a takeover or a planned handover — its demotion first, and
holds every side request and every other cntlr request until each demoted
cntlr has reported it applied, or for `DemotionHoldTimeout` at most, and
for a planned handover's old primary, whose demotion carries its release
in HOLD, for `HandoverReleaseTimeout` at most; a
cntlr replacement of the primary deletes the old cntlr, so nothing reports
for it and its hold runs to the bound, so that the old CN's teardown
usually comes before the sides fence it (`dnv-worker.md` RW22). The
**fence round** hands every side of the pool its request with the pool's
fence at once, and holds the cntlr requests until every side whose disk
node answers has confirmed it, or for `FenceRoundIntervals`
`cntlr_interval`s at most (`dnv-worker.md` RW24). The **sides-first
hold** then holds the cntlrs' requests until the sides it waits for have
reported the revision applied, or for one `cntlr_interval` at most
(`dnv-worker.md` RW14). The fence round's wait is part of the write safety
of Failover; the demotion hold and the sides-first hold narrow what hosts
see, and safety does not rest on them. The failover's transaction writes
its revision into the old primary's record (`Cntlr.demoted_revision`), and
a replacement of the primary its revision and the deleted primary's id into
the new primary's record (`Cntlr.replaced_revision`,
`Cntlr.replaced_cntlr_id`), so a worker that takes the pool over, or
restarts, mid-way runs the same hold (`dnv-worker.md` RW22, Known limits).
The worker judges no reachability: a reachable old primary that applies
its demotion within the bound stops taking host IO on its listener before
any side fences it, and the bound lets the hosts of an unreachable one
drop the path the failover withdrew from the discovery records ([D18];
Failover).

Bitmap chunks travel over the dedicated `PushCloneBitmap` call instead of
the `Syncup*` requests (Bitmap push protocol): the replies' `bm_info_list`
tells the worker which chunks the primary's agent already holds, and it
pushes the missing chunks, one call in flight per clone, in address order
(`dnv-worker.md` BM2, BM3).

The `Syncup*` replies and, continuously, the `CheckSide` and `CheckCntlr`
streams the sp role keeps open to every side and every cntlr of its SPs
(Check streams) feed health: `err_epoch` is set and cleared on the `Cntlr`,
`Leg` and `Side` records accordingly, those of a repair's or a migration's
new leg in its `Repair` or `Migration`, in STMs that bump no revision. A
leg's health comes from the **primary's** report alone: its controller row,
and its slot of the group's running mirror — an `ERROR` controller row, a
slot out, failing or removed, and a member of the group, or the new leg of
a started repair, that the running mirror holds in no slot set
`Leg.err_epoch`; a healthy slot clears it; a slot that fills, and a mirror
that does not run or is not reported, neither set nor clear it. A standby
holds no leg. A side's own stream and rows turn into
`Side.err_epoch`, its export row's error included, which a fence the node
refuses gives; a fence not confirmed yet is the node's wait, which the fence
round bounds (`dnv-worker.md` HL2). When a cntlr's write moves it into or out
of the listing of [D18], the same STM rewrites the SP's discovery records,
still bumping no revision: an enabled standby leaves them when its
`err_epoch` is set and returns when it is cleared, while an enabled primary
stays listed either way. `RES_STATUS_PROVISIONING` entries never set
`err_epoch` on any of the three ([D15], Live-state reporting), and a
`RES_STATUS_PENDING` leg row neither sets nor clears `Leg.err_epoch`
(Live-state reporting).

**The provisioned flag** ([D15], Side provisioning protocol). The sp role fills
`SideConf.provisioned` from the etcd `Side.provisioned`; it flips
`Side.provisioned` true, bumping `SpRev`, when an accepted reply reports the
side `ready`, in the record that holds the side, the slice, a repair or a
migration (`dnv-worker.md` RW18). The normal fan-out then re-syncs the sides,
which then export them, and the cntlrs, whose primary attaches a flipped
side's leg once its fence is confirmed; there are no long gRPC deadlines and
no Check-round exemptions — every RPC stays short.

**The created flags.** The records that say an object is made in the
data plane are set from reports, never from a plan, each in a write that
bumps `SpRev`, so the next fan-out carries it. A reply from **any** cntlr of
the SP may complete a td: its volume rows are only ever filled by a cntlr
acting as primary, and the lvols live in the slice stores on the legs. When
an accepted reply's volume rows for a td cover exactly the SP's slices,
every lvol row `RES_STATUS_OK`, the worker sets `ThinDevice.created`
(`dnv-worker.md` RW19, MD6); the bump re-fans the SP, which is how `created`
reaches the cn agent, which then never creates the td's lvols again and
attaches a snapshot volume's namespace only once it is set (Thin devices).
It cannot loop: the re-sync's reply, reporting the same rows `OK`, finds no
candidate. From the primary's report the pass also sets `Group.created` on
every group whose mirror runs, `Slice.store_created` on every slice whose
store reports its typed fields, and each leg's `Leg.uuid` from its slot of a
running mirror (`dnv-worker.md` AR15): a mirror runs, and a store reports its
fields, only once it exists, and a group or slice id is never used
again, so a report of any revision proves it; the primary starts, never
creates, the mirror of a created group, never creates the store of a
created slice, and finds by the uuid a slot whose leg's controller is gone.
Each flip is idempotent and observation-driven, so a worker restart or a
shard-ownership change (Membership and shard ownership) needs no recovery
step: the new owner's first round on a Check stream carries the complete
`*Info`, and the first later reply the worker judges — a `Syncup*` reply
that round brings, or the first round that answers from an observation made
after it (`dnv-worker.md` HL7) — flips whatever is complete and still false.

### Automatic reactions

Agents only report; the worker alone reacts. Every reaction is an ordinary
STM mutation that bumps `SpRev` (`dnv-worker.md` MD6), so the data-plane
choreography is the same as for the equivalent manual RPC; the withdrawal
of a stuck grow, whose manual twin is `WithdrawGrow` (WithdrawGrow),
removes a group whose mirror no cntlr has created (`dnv-worker.md` AR6).
The sp role evaluates the reactions per SP on its own cadence and applies
at most one per pass (`dnv-worker.md` AR1, AR2); none runs for an SP with
`sp_level` at or above `SP_LEVEL_NO_STORE`, nor while the worker reaches
no agent, a disabled cntlr is never a candidate, replaced or repaired, and
a `deleting` SP runs a step of its drain instead (`dnv-worker.md` AR3). A
threshold is breached when the pass's clock minus `err_epoch` is at least
the SP's `event_threshold` field of that kind, a zero field meaning its
default (Common validation;
`dnv-worker.md` AR4). A breach fires a reaction — the failover of an
unhealthy primary, the withdrawal of a stuck grow, a cntlr replacement, a
leg repair on either of its clocks — only on an object whose latest health
verdict by this worker's coordinator of the SP is unhealthy, and the
failover only once the primary's last two health verdicts from check
rounds, counted as `dnv-worker.md` RW23 says, are both unhealthy, with no
clean answer, of a round or of a syncup, since the earlier of them — or
once its unhealthy verdicts from syncup replies, no counted round and no
clean answer between, have lasted `cntlr_unhealthy`, or once the
coordinator's latest verdict on it is that of a term not served
(`dnv-worker.md` HL10). A coordinator has no verdict when it starts,
after a restart and after a handoff alike; the clock still runs from the
stored `err_epoch`, and the disabled trigger needs no verdict
(`dnv-worker.md` AR10). An epoch that an
earlier owner left, or that another observer wrote, therefore fires nothing
before this worker has judged the object itself. That judgment reads the
agent's report, and the agent answers from its latest observation, which
only a converge or a read that a round starts renews (Live-state reporting;
`dnagent.md` SH29). After a pause in the worker's rounds of an object
(`dnv-worker.md` HL7), such as a worker restart, a fence, a handoff or the
end of an agent's start, a round that answers from an observation that ended
before the first round after the pause gives no verdict on what it reports
and drives only the re-sync, until the observation is too old and the
round is a missed round (`dnv-worker.md` HL7). No failover on its
threshold, withdrawal of a stuck grow, cntlr replacement or leg repair
therefore rests on what such an observation reports, though a missed round
counts in a failover run as any other does (`dnv-worker.md` AR10). While an
agent answers that it is starting, for at most the cluster's start
hold from the first of its starts since the worker last judged a round of
the object, a round of it ends a cntlr's failover run, keeps the cntlr from
a failover and a replacement, and keeps a side off the side clocks of the
withdrawal of a stuck grow and of leg repair, each until the round after the
one that ends the start, or an earlier verdict on the object, its health
epoch standing; an agent whose node's data plane restarted gets no such
hold, and its starting rounds are missed rounds (`dnv-worker.md` HL8). A
primary whose agent refuses a syncup newer than the request it holds, with
an invalid conf or a failed save, reads unhealthy and is failed over, and a
cntlr so refused is no failover candidate while the refusal stands; a
refusal the primary shares with every healthy, enabled standby moves no
role, by a failover or by a replacement (`dnv-worker.md` HL9, AR5, AR7).
The reactions:

* **Failover** (`dnv-worker.md` AR5): an unhealthy primary — or a
  `disabled` one, with no threshold wait (Cntlrs) — gives the role to a
  healthy, enabled cntlr whose agent does not refuse its syncups, answers
  for the cntlr and reports no stack its sweep left (`stack_left`); this
  *is* the failover trigger of Failover. A disabled primary that is healthy
  and answers hands its role over by a planned handover once its report
  carries its term served; one that has not reported it within
  `FenceRoundIntervals` `cntlr_interval`s is taken over (Planned handover).
  A primary whose every error row is of the shared state of the pool's
  stores and of a clone's source — a volume a store lost, a volume not
  adopted or degraded, a clone the primary refuses to start, or a store
  that is not valid (a created slice whose base holds no valid store, or a
  store of another name) — moves no role, since every primary meets the
  same rows on the same legs and the same clone source
  (`dnv-worker.md` HL2). A primary with no candidate whose report, at its
  term or past it, says it lost that term — `RES_REASON_DATA_PLANE_RESTARTED`
  after its node's data plane restarted, or `RES_REASON_LEASE_LOST` once
  its lease is lost — is promoted again under a new term instead (Failover,
  The fence watch; A data-plane restart).
* **Auto-grow** (`dnv-worker.md` AR6): from the store's typed fields in the
  primary's report, a slice whose data use (one less the share of free
  clusters among its data clusters) is at or above
  `StoreConf.low_water_mark_pct` is grown by a data group, an internal
  `GrowSlice` (GrowSlice), up to the pool's `max_data_groups`; a grow whose
  new group's sides do not provision, their disk node having died while it
  made them, can be withdrawn and grown again on other disk nodes, under the
  conditions of `dnv-worker.md` AR6. A slice's
  metadata region does not grow: a store whose metadata pages in use reach
  the warning mark gets a warning row (`RES_REASON_MD_PAGES_LOW`) and a log
  record, and no grow (Known limits). Auto-grow is best-effort, so a pool
  can fill: a write that allocates in a full store waits in its gate for the
  grow, up to the pool's gate hold, and fails with Capacity Exceeded when
  the hold ends first or the slice cannot grow (Known limits).
* **Cntlr replacement** (`dnv-worker.md` AR7): a cntlr that stays unhealthy
  — a non-primary one, or the primary of an SP with no failover candidate
  — is replaced on a fresh CN by an internal `ReplaceCntlr`, one
  transaction doing what `DeleteCntlr` and `CreateCntlr` do without
  `DeleteCntlr`'s not-primary and disabled preconditions, the rewrite of
  the discovery records by [D18] included (`dnv-worker.md` MD6). It
  deletes the old cntlr rather than demoting it, a new primary taking a new
  term; a replacement of the primary still holds the sides for the demotion
  hold's time (sp role). A cntlr whose `release_phase` is not `NONE`, the
  old primary of a handover under way, is not replaced. A healthy cntlr is
  never replaced, so a replacement of the primary is a takeover; the role
  leaves a healthy primary only by its disable's planned handover
  (Planned handover).
* **Leg repair** (`dnv-worker.md` AR8): a leg of a slice's group unhealthy
  for `leg_unhealthy`, or unhealthy while its side has been unhealthy for
  `side_unhealthy`, gets a worker's repair (Repair) with a fresh new leg,
  by an internal `CreateRepair`, in a pool of more than one leg per group,
  while the group's `operator_in_charge` flag is clear (Repairs), no
  forced-start mark stands on it, the lineage rule does not hold the leg,
  the group's mirror runs on the primary by a report of the pass's revision
  or later, the leg's slot in that mirror does not fill, another leg of the
  group is healthy in it, and the group has no repair. A group with a
  migration gets its migration ended first in its safe direction: finished
  once WHOLE and, while its mirror runs, proven whole again by the
  primary's current report, cancelled while it copies, deleted once
  ABORTED, through the same writes as the gateway's `FinishMigration` and
  `CancelMigration`
  (Migrations); while the migration's own new leg replaces the bad leg, or
  its abort runs, the repair waits. The next pass repairs the leg. The
  worker then drives its own repair: it finishes it once the primary's
  report of the pass's revision or later shows the replace whole; it tries
  to abort it while it is CREATED when its bad leg reads healthy again, when
  its new leg stays unhealthy on the same clocks, or when another leg of the
  group does while no other leg is healthy to copy from, and while it is
  STARTED when the mirror has dropped its new leg and that leg stays
  unhealthy on those clocks; and it cancels it once ABORTED. Each of those
  steps, like the create, is the
  pass's one action. A group with an operator's repair is left to it, since
  a group has one repair at a time (Repairs); a pass that would otherwise
  create a worker's repair for the group logs the wait. A leg the lineage
  rule holds is logged and never repaired (`dnv-worker.md` AR18). No
  reaction starts a migration (`dnv-worker.md`, Automatic reactions —
  `worker/reaction.go`).
* **The scrub schedule** (`dnv-worker.md` AR16): the worker asks the
  primary for each group's scrub once per `ScrubConf.interval_days` (The
  scrub).

The worker never deletes user data on its own (`dnv-worker.md` AR9): the
finish of its repair frees the bad leg's side only once the primary's
report shows the replace whole, and its end of a migration frees the moved
leg's side only once the migration is WHOLE.

## Procedures

The agents' steps below are their contract (Agent services and agent
behavior).

### Failover

An SP has several cntlrs; exactly one is primary. A failover switches the
primary from one cntlr (**old_primary**) to another (**new_primary**) and
involves three kinds of participants: the two cntlrs and the **sides**. The
trigger is only ever an etcd change (Automatic reactions, or
`UpdateCntlrEnabled`). There are two kinds: a **takeover**, of a primary
that is unhealthy, unreachable or disabled while not healthy, which gives
the old primary no say; and a **planned handover**, of a healthy primary an
operator disables, which holds the hosts' IO on the old primary while the
new one is built and then flips the paths (Planned handover). Both run the
same transaction and the same fence round; they differ in what the old
primary is told.

**The term.** The pool's term is the new primary's `primary_revision`: the
revision of the transaction that gave it the role under its current term.
The failover's transaction (`model.Failover`, or `model.HandOver` for a
planned handover) flips both cntlrs' primary flags, writes its own revision
as the new primary's `primary_revision`, marks the new primary settling,
writes the revision into the old primary's `demoted_revision`, which the sp
role's demotion hold reads (sp role), and rewrites the SP's discovery
records by [D18]. Every request of the pool carries the term from then on,
standbys' included, and every agent refuses a request below the term it
holds and never serves an older term again (Common agent rules, Revision
gate). The primary's host NQN carries the term (Naming): each cntlr has one
host NQN per term, so the fence of a term admits exactly one primary's
host, and the same cntlr under an older term is fenced like any other host.
The new primary stays settling until it has reported its stack built and
its term served; until then a failover of it for being unhealthy waits
`cntlr_unhealthy` instead of `primary_unhealthy` when that is the longer,
unless it is disabled (`dnv-worker.md` HL2, AR5).

The transaction's fan-out then runs the sp role's three holds, in order
(sp role, The holds): the demotion of **old_primary** first, then the
**fence round** over every side of the pool at once, then the sides-first
hold before **new_primary**. The fence round is part of the write safety
below; the other two holds narrow what hosts see.

**old_primary** — on a `SyncupCntlr` that makes it a standby, at the new
term. In a takeover, the request carries no release: the agent tears down,
as deposed, everything it built under the older term before it builds
anything — it freezes the pool's mirrors, unloads the stores with the
unload that writes nothing, deletes the objects above and below them — and
ends in the standby shape of Standby cntlr: its listener's ANA state
inaccessible and its gates with no base, which fail every IO with a path
status, so the hosts retry on another path. Then it writes the new term to
its term file. In a planned handover the request carries the release HOLD
instead (Planned handover).

**The fence watch.** A primary's agent also runs its own loop, every
`CnFenceCheckInterval`, over each pool it is primary of: a frozen mirror,
or a lease the mirror does not hold, starts the deposed teardown on the
node, whatever the worker says. A controller node cut off from the worker
gets no call, so this loop is the only actor there. The lease of that term
is lost on the node for good: the cntlr keeps the standby shape under the
term, and its report says the lease lost (`RES_REASON_LEASE_LOST`), an
unhealthy row of its own, until a request at a higher term comes (Standby
cntlr). The node's `dnv_tgt` keeps the lost lease for the life of its
process, and the agent's converge reads it there too — a pool's gate that
follows it, a mirror's start it refuses — so an agent restart does not end
the deposition, and its report says the same (`cnagent.md` CN34). Its pool
then fails over by the failover reaction after
`primary_unhealthy` and two counted unhealthy rounds, as for any primary
with error rows; when the pool has no other candidate, the worker promotes
the same cntlr again under a new term, as after a data-plane restart
(`model.RepromotePrimary`; A data-plane restart; `dnv-worker.md` AR5), and
the cntlr builds afresh under that term.

**sides** — on a `SyncupSide` that carries the pool's new fence, the term
and new_primary's host NQN of that term, in one parallel round over every
side of the pool. The fence is the pool's on each disk node, which keeps one
record of it per pool and judges each request's fence against it: a lower
term, or the stored term with another host, is refused; a higher term is a
new fence. A new fence is recorded, unconfirmed, before any call to
`dnv_tgt` that changes something; then every host is taken off every leg
subsystem of the pool on the node, the node waits until no controller of
another host and none of the new host's older ones remain, admits the new
host alone and records the fence confirmed, which every side of the pool
reports (`SideInfo.fence`).
The agent **never confirms on a timeout**: a wait past `InCallPollBound`
goes on in a background waiter, the row stays `RES_STATUS_PENDING` (Common
agent rules, Waits inside a converge), and the next syncup resumes a fence
the waiter gave up on. After a `dnv_tgt` restart the pool's exports admit
only the host of a confirmed record (A data-plane restart). The rules —
the decisions, the lock that keeps two syncups of one pool from running the
fence at once, and what a refused or absent fence does to the record — are
`dnagent.md`'s (DN38 to DN46).

**new_primary** — on a `SyncupCntlr` that makes it primary at the new term,
carrying in `leg_id_to_fence` the confirmations the sides reported at that
term and its host NQN, and nothing older (sp role, The relay of
confirmations):

1. Refuse a request below its term file's term; tear down anything built
   under a lower term; write the term to its term file, with the
   `dnv_tgt` instance it is entered under.
2. Build the host side: the subsystems, a gate per namespace with the
   pool's lease group and the term, the namespaces, and the listener, its
   ANA state inaccessible until step 6.
3. Attach the confirmed legs only, as this term's host NQN: a leg is
   confirmed iff the request carries its confirmation at the current term
   for this cntlr's host NQN of that term. The cntlr makes no fence call of
   its own.
4. Make sure all groups are available ("Make sure all groups are
   available"): start each group's mirror over its confirmed legs, the
   metadata group's first, and then the concats, the slice stores, the
   volumes and the stripes (Primary cntlr). A leg confirmed later — a disk
   node that comes back — reaches the primary by the coordinator's re-send
   of its request, and the running mirror takes it back.
5. Wait, before serving, one lease plus the pool's margin, counted on the
   agent's own monotonic clock from its receipt of the request that
   completed the confirmations of every leg given to a start or a create at
   this term. The wait is skipped only when every leg of the pool is
   confirmed at the term in this request and every mirror runs at the term
   from a clean start, not forced: the instances that last ran those mirrors
   stopped them in order, which a planned handover gives. The wait guards
   against an old primary still alive that answers a host command needing no
   leg IO, such as a read of a cluster never written, which the fence on the
   disk nodes does not stop before its lease ends; a node on which no mirror
   of the pool runs fails at its gates every IO bound for the stack below
   them, whatever its agent does, so mirrors stopped in order leave the old
   primary nothing to answer. Neither the slice store's clean flag, which
   only the first metadata write after a load clears, nor the old primary's
   report of its release is such evidence. The wait does not hold the call:
   the `SyncupCntlr` answers at once with a pending row naming the wait, and
   a background waiter ends it, which goes on only if the role, the term and
   the stack are unchanged (Common agent rules, Waits inside a converge). No
   time taken on another node is ever compared with a local clock.
6. Write `served` into its term file, set the listener's ANA state
   optimized for the attached namespaces that are not parked
   (`nvmf_subsystem_listener_set_ana_state`), and report `term_served` at
   the term.

**What makes the fan-out write-safe.** Each wait of the fan-out ends at its
bound whether the reports it waits for came or not, so mid-failover the old
primary can still hold a live connection to a leg while the new primary
already owns another. Three mechanisms make that harmless, and all three
are load-bearing:

* **The fence on the disk node, per leg.** A leg is attached by the new
  primary only once its side has confirmed the new term's fence: every
  other host removed from the pool's leg subsystems on the node, and every
  controller of another host, and every older controller of the new host,
  gone. So a leg the new primary writes takes no write of the old primary
  any more, and the stored term refuses an older fence ever after, also
  across an agent restart. The cntlrs' leg controllers run with no retries
  below the mirror, so a write that failed on a fenced leg is never resent
  behind the mirror's back (`dataplane/mirror/design/CONTRACTS.md`).
* **The term and the lease in the mirror.** Mirrors started under one term
  share a lease: each leg's contact is stamped when an IO is submitted, a
  mirror whose healthy legs are all fenced loses its lease within one lease
  of the newest successful leg IO it sent, and then every mirror of its
  term freezes and its gates fail host IO with a path status; a gate checks
  the lease's expiry on each IO and again at its completion, so nothing
  below the gate completes with success once the lease has ended (Standby
  cntlr; `dataplane.md` DP23). The new primary's wait of step 5 outlasts
  that lease: the send of every fenced leg's newest successful IO precedes
  its confirmation. The superblocks carry the term and a generation, so the
  start of a
  mirror under the new term reads which legs hold the newest data and
  never starts from a stale leg alone ("Make sure all groups are
  available").
* **The fence round covers every side at once.** The round hands every side
  of the pool the new fence in one parallel round, so the legs the old
  primary could still reach are fenced together; the promotion waits for
  every side whose disk node answers, and a side that confirms only later
  is attached only then.

What is left is a leg whose disk node the round could not reach, which the
old primary may still write: the new primary does not attach it, and the
mirror's start rule waits for a leg that the newest superblock it reads
calls healthy rather than start without it, so the group waits, its row
pending, until the leg's side confirms the fence or an operator's forced
start leaves the leg out (Repairs, ForceStartGroup; Known limits).

**What hosts see at a failover.** The common failover — a dead CN — is a
pause from the host's side: its paths drop, IO queues in the host's
multipath, and the new primary's optimized listener releases it once its
stack is built and its term served (new_primary step 6). What the pause is
made of is `dataplane.md`, Known limits (A crash takeover pauses the hosts'
IO). Hosts never see IO errors from the new primary's build: it serves
only over a stack built on confirmed legs. An old primary that is still
running stops taking host IO in every case, and the worker need not know
which case it is in:

* One that applies its demotion inside the demotion hold tears down as
  deposed (**old_primary**): its listener inaccessible and its gates with
  no base, so hosts retry on another path and queue for the new primary's
  optimized listener — a pause, not errors.
* One that keeps running while only its **control-plane** connectivity is
  lost never answers, so the demotion hold runs to its bound. Its address
  is out of the discovery records by then — taken out by the failover's
  own transaction, or by the disable that triggered the failover ([D18]) —
  and dnv-cdc has told the hosts; a host that follows the discovery log
  (Host view) drops the path. Whatever the host does, the sides' fence cuts
  the old primary off its legs, its mirrors lose their lease, and its gates
  fail every IO with a path status, so a host retries on its other paths;
  its fence watch then tears its stack down. A host whose only path is to
  the deposed primary waits until it has a path to the new primary.

#### Planned handover

When the primary is to stop serving while healthy and reachable — an
operator disables it (`UpdateCntlrEnabled`; Cntlrs), to move its role or
to replace the cntlr — the role moves so that a host that keeps its path
to the old primary sees no moment with every path inaccessible
(`dnv-worker.md` AR5, RW22):

1. **The served term first.** The worker starts the handover only once the
   primary's report carries `term_served` at its term, and logs that it
   waits. A primary that has not reported it within `FenceRoundIntervals`
   `cntlr_interval`s — its start stays pending, as on a missing leg — is
   taken over instead, with no HOLD and no FLIP: a mirror is stopped in
   order only under a served term, so an unserved term only deletes its
   mirrors at a release and no orderly stop is lost.
2. **HOLD.** `model.HandOver` commits the failover's transaction with the
   old primary's `Cntlr.release_phase` `HOLD_SENT`, so its standby request
   carries the release HOLD at the new term. The transaction refuses an old
   primary whose record carries an `err_epoch` by then, which the next pass
   takes over, and one an operator enabled again by then, which keeps the
   role (`dnv-worker.md` AR5). The old primary's agent keeps its listener
   optimized, suspends every gate with a queue and a deadline, the gate's
   own bound, whose action fails the queue with the ANA Inaccessible path
   status, and releases every layer below the gates on the stack of the
   term it served: the stripes deleted, the stores unloaded clean, the
   clones torn down, the concats deleted, the mirrors stopped in order, the
   legs detached. Only then does it write the new term to its term file and
   report `released` at the new term. The demotion hold waits for that
   report, or for `HandoverReleaseTimeout` at most, which stays below the
   gates' deadline and leaves the rest of it to the fence round and the
   promotion: a round that ends promptly lets the promotion follow before
   the gates give the queued IO up, and one that runs to its bound can
   outlast it, the gates then failing the queued IO with the path status
   (`dnv-worker.md` RW24). A release that takes longer is cut off by the
   fence round, and the new primary starts unclean.
3. **The fence round and the promotion,** as for a takeover. The new
   primary's mirrors start clean, so it skips the lease wait when the
   round confirmed every leg (new_primary step 5) and serves at once,
   reporting `term_served`.
4. **FLIP.** Once the old cntlr has reported `released` and the new
   primary `term_served`, the old primary's request carries the release
   FLIP: its listener becomes inaccessible and its gates fail their queued
   IO with the path status at once, so the hosts retry on the new primary's
   path, optimized already; its gates end with no base, which ends the
   handover.

The worker moves the old cntlr's `Cntlr.release_phase` through these steps
from the reports and derives the release of its request from it; the phase
is stored on the record, so a worker that takes the pool's shard over
mid-handover resumes from it (`dnv-worker.md` RW22). `DeleteCntlr` and a
cntlr replacement refuse the old cntlr while its phase is not `NONE`
(Cntlrs), so its record, the phase with it, outlives the handover. An old
primary whose node stops answering mid-handover has its phase ended at
`NONE` by the worker once the new primary serves its term and the old
cntlr's check rounds have gone unanswered for `cntlr_unhealthy`, the
threshold at which the worker gives up on a cntlr, at a level where the
worker's reactions run (`dnv-worker.md` RW22, AR3): there is nothing left
to hold, the new primary serving and the fence round having fenced the old
cntlr off the legs. If its agent answers again, the old cntlr is a standby
whose request carries no release, so it tears down whatever it still holds
as deposed and ends in the standby shape (Standby cntlr), its gates with
no base failing what they queued with a path status and its listener
inaccessible; one cut off before its HOLD reached it tears its stack down
by its own fence watch meanwhile. A takeover — a primary unhealthy or
unreachable — is the failover above, with no HOLD and no FLIP; the old
primary, if alive, tears down by its own fence watch or when it next
learns its demotion.

The disable is the one way the role leaves a healthy primary. The gateway
has no other move of the role; a controller node's `disabled` flag only
gates scheduling and moves no cntlr (Controller nodes); and the worker's
cntlr replacement takes only a cntlr unhealthy for `cntlr_unhealthy`
(Automatic reactions), so its replacement of a primary is a takeover. A
replacement of a healthy primary is the operator's, by hand: `CreateCntlr`
of the new cntlr, the disable of the old one, whose planned handover moves
the role to the standby the failover's election takes, and `DeleteCntlr`
of the old one once its phase is `NONE` again (Cntlrs).

#### "Make sure all groups are available"

The primary builds each group's mirror only from legs it attached at its
term, confirmed by their sides (Failover), and an agent never creates over
something that may exist:

* **Start, not create.** A mirror that does not run is started
  (`dnv_mirror_start`) when the group's record (`Group.created`, which the
  sp worker sets once the primary reports the mirror running, sp role) or
  the agent's `made-` record says the mirror exists, **or** any attached
  leg carries a superblock of the group's array UUID (read with
  `dnv_mirror_read_superblock`). The start
  follows the mirror's own rule over the legs' superblocks
  (`dataplane/mirror/design/DESIGN.md`): the newest term and generation
  decide which legs hold the data, a stale leg never starts alone, and a
  start that lacks a leg that may hold newer data waits for it, its row
  pending. A superblock read that fails or does not answer counts as "carries
  one", so the group waits, never as "none".
* **Create only over nothing.** Only when none of these holds, with every
  leg of the group attached, is the mirror
  created (`dnv_mirror_create` with `wipe`), which overwrites whatever
  superblock a leg holds: there, superblocks of other arrays only, the
  leftovers of deleted pools on reused extents. A create that never
  completed is recognised and made again, over its own first-generation
  superblocks: neither record says
  created, every leg of the group is attached and read, every
  superblock of this array found is the first generation without the
  orderly-stop mark, and at least one leg carries none or another array's.
  Every create, also one made again, zeroes the start of the mirror's data
  area on every leg before its first superblock, where the slice store puts
  its super block (Group on-leg layout); a create made again loses nothing,
  since the mirror registers its bdev only once every leg carries its
  first superblock. The agent records each create in its `made-` record
  before it builds on it or reports it, so it never creates the same
  mirror twice.
* **The metadata group first.** The metadata group's mirror holds the
  slice store's metadata region and is the concat's first member, so it is
  started first; the store is then adopted or loaded from the concat, and
  created only on a slice whose store neither the record
  (`Slice.store_created`) nor the `made-` record shows created, when the
  load says no valid store is there; a created slice whose base holds no
  valid store is an error row (`RES_REASON_STORE_LOAD_FAILED`), never a new
  store. A store whose create never completed holds nothing (no lvol can
  be made before the create's last write, which gives the store its uuid
  and name) and reads as no valid store, so it is created again.
* **The forced start.** Only an operator's forced start overrides the
  start rule (Repair, Forced start).
* **Members afterwards.** In a running mirror the agent takes back a leg
  of the group the mirror holds out — a re-add, which copies the regions
  the leg missed or compares the regions that hold data — replaces a leg by
  a repair's or a migration's new leg, and holds a leg whose superblock
  carries another lineage's forced-start record until a person confirms its
  wipe (Repairs, ConfirmLegWipe). The agent gives each mirror the regions
  that hold data, read from the store's used clusters
  (`bdev_lvol_get_lvstore_used_clusters`), so its resync, fill and compare
  touch only those.

The mirror's lease and the legs' failure reasons are the ongoing liveness
check on top of this: a leg whose IO fails or misses the leg deadline is
failed and reads out in the mirror's slots, which the worker reads as the
leg's health and the automatic reactions act on (Automatic reactions).

### A data-plane restart

A `dnv_tgt` that stops and starts again is a new instance
(`dataplane.md` DP20): every object it held is gone. The agents of its role
see the new instance at their next converge or background read, or at their
start, and every stamp of theirs says the data plane restarted, so the
worker applies no start hold to them (`dnv-worker.md` HL8).

* **A controller node's.** Every stack of the node is gone, the primaries'
  included. A primary whose request names a term its term file holds under
  another instance is lost: it keeps the standby shape, its rows (its host
  side's and the lost stack's but its legs', so that a pool with no
  host-facing subsystem shows the loss too) `RES_STATUS_ERROR` with
  `RES_REASON_DATA_PLANE_RESTARTED`, until a
  request at a higher term comes, since the agent never serves an older
  term again. A standby builds no stack under any term, so it is never
  lost: its next converge makes its host side again. The agent saves the
  new instance only after its first complete converge, which a lost cntlr's
  is not. The lost primary's rows are unhealthy rows of the cntlr, so each
  pool whose primary is on the node fails over by the failover reaction
  after `primary_unhealthy` (Automatic reactions). When a pool has no other
  candidate, the worker promotes the same cntlr again under a new term
  (`model.RepromotePrimary`: the cntlr stays the primary, takes the
  revision its transaction commits as its `primary_revision`, is marked
  settling and has its `err_epoch` cleared, in one STM); the new term's
  fence round fences the sides to its host NQN of that term, and it builds
  afresh.
* **A disk node machine's.** Every leg of the machine's disk nodes is out:
  the primaries' mirrors fail those legs and serve on the others. Each dn
  agent builds its objects again from its local store (`dnagent.md` DN25):
  it loads its store,
  creates the exports of its provisioned sides, and admits on them only the
  confirmed host of each pool's fence record. The primaries take the legs
  back by a re-add. The worker drives nothing for it. A disk node whose
  local store is lost as well, with no controller and no other host on the
  pool's leg subsystems, takes the syncup's fence as confirmed (`dnagent.md`
  DN45 and Known limits).

### Migration

A migration moves one leg of a slice's group to another disk node while the
group serves, by the mirror's replace through the primary: the copy runs
through the primary's controller node, from the group's healthy legs to the
new leg, and every copy is kept throughout (Migrations). A repair replaces a
bad leg the same way (Repair).

1. **Create.** `CreateMigration` writes the `Migration` record, state
   `MIGR_STATE_COPYING`, with its new leg: a full `Leg` with one side on the
   destination disk node, written `provisioned` false, which lives in the
   record until the finish. The group's legs change one at a time (Repairs).
   A migration is refused from `SP_LEVEL_NO_MIRROR` up, where no mirror runs
   to replace a leg in.
2. **The new side.** The destination's dn agent makes the side's lvol and
   reports it ready; the sp worker flips the side provisioned in the
   migration record (Side provisioning protocol). The side, like every side
   of the pool, carries the pool's fence; once it confirms, the coordinator
   relays the confirmation to the primary and sends its request again (sp
   role, The relay of confirmations).
3. **The replace.** The primary attaches the new leg and replaces the moved
   leg with it in the group's mirror (`dnv_mirror_replace_leg`, with `wipe`
   and no deadline): the new leg fills, copying the regions that hold data,
   and receives every write meanwhile, however long the copy takes; once it
   is healthy, the moved leg leaves the mirror. A new leg that fails before
   that is dropped and the moved leg stays. `GetMigration` shows the fill
   from the primary's latest report.
4. **WHOLE.** The sp worker moves the record to `MIGR_STATE_WHOLE` once the
   primary's report shows the group's mirror running with the new leg
   healthy and no slot holding the moved leg (`dnv-worker.md` AR11).
5. **Finish.** `FinishMigration` takes only a WHOLE migration, and, while
   the group's mirror runs on the primary, only once the primary's report
   at or past the pool's revision still shows the new leg healthy and the
   moved leg in no slot (Migrations): the new leg takes the moved leg's
   place in the group's `leg_list`, with its `leg_idx`, and the moved leg's
   side goes back to its disk node, whose agent then removes it (Teardown
   by sweep). Until the finish the moved leg is in no slot of the running
   mirror, so its health epoch is set (`dnv-worker.md` HL2), and after
   `leg_unhealthy` the sp worker's repair of it finishes the migration
   first (`dnv-worker.md` AR8). A role change before the finish does not
   stop the group: the new primary's start leaves the moved leg out, its
   own copy saying it was removed, and runs on the others (`cnagent.md`
   CN12).

**Cancel.** `CancelMigration` on a COPYING migration sets its abort flag:
the primary takes the new leg out of the mirror while its fill runs, and a
new leg the replace has already made healthy stays, the migration then
ending WHOLE. The sp worker moves the record to `MIGR_STATE_ABORTED` once a
report that answers a request carrying the flag shows the running mirror
holding the new leg in no slot; `CancelMigration` on an ABORTED migration,
or the sp worker's pass, then deletes the record and frees the new leg's
side. Reason for the two steps: the record trails the mirror, so a cancel
judged from the record alone could free the only up-to-date copy.

**Forced cancel.** When the group's mirror does not run, a COPYING
migration ends only by `CancelMigration` with `force`, whose proof is the
primary's report, or by the pool's delete (Migrations). The request then
no longer names the new leg: with no mirror of the group on the node, the
primary's sweep detaches the leg's controller, and a later start is given
the request's legs alone, the mirror's rule deciding from the newest
superblock among them (`dataplane.md`). A new leg whose copy had not ended
is in no slot of any superblock, and nothing is left to do. One that had
become healthy and is still called so makes the start refuse, the healthy
leg missing, and the group starts only by a forced start that leaves the
freed leg out — the loss the cancel's reply states. One that had become
healthy and then failed is held out by the newest superblock: the start
sets its slot out, with its leg UUID and no bdev, and the primary's leg
step removes that slot by its UUID (`cnagent.md` CN43); a mirror that
started between the gateway's read and its write holds the
freed leg's bdev, and the leg step's rules for a slot of a leg the
request names nowhere apply.

The migration needs no fence of its own and no hand-off between disk
nodes: the new leg is a leg of the pool like any other, fenced by the
pool's term, attached only by the primary, and the copy reads the group's
other legs through the mirror. A failover during the copy hands the
migration to the new primary with the rest of the request: the new leg's
side confirms the new term's fence as every side does, and the new
primary's mirror takes the replace up from its slots. A leg repair of the
group's other legs waits for, or ends, the migration first in its safe
direction (Automatic reactions).

### Repair

A repair (Repairs) replaces a bad leg of a group by a new leg on another
disk node, through the mirror's replace on the pool's primary ([D22]). An
operator creates one with the calls of Repairs that `gateway.md`, Repairs,
carries out, and the sp worker's leg repair creates its own, under a name
with the reserved prefix (The worker's repairs, below). The gateway reads
no report to move a stage, so the stage moves come from the sp worker,
which reads the primary's; and only the worker carries desired state to
the cntlrs, through its syncups, so it carries every repair to them, while
the gateway calls a cn agent only to read what it holds or reports — a
size, a report, a group's superblocks, a bitmap, its stored requests
(`gateway.md`, Agent calls). The worker moves the
stage of every repair (`dnv-worker.md` AR11), and it finishes, cancels and
tries to abort its own repairs (Automatic reactions; `dnv-worker.md` AR8).
The operator finishes, cancels and tries to abort a repair of either kind,
at every level, and takes a group over from the worker with the group's
`operator_in_charge` flag (The worker's repairs).

**What a repair takes.** The bad leg is a leg of the group's `leg_list`
that carries a health epoch: a healthy leg moves by a migration, not a
repair (Migration). The group holds no other repair and no migration, so
the mirror replaces one leg at a time ([D22]), and has more than one leg,
since a one-leg group has no other leg to copy from ([D26]). The new leg
is a fresh leg with one side, on a disk node the group does not use,
placed by the allocation rules of Per-operation allocation, CreateRepair.

**The worker's repairs.** Only the sp worker can create a repair whose
name carries the reserved prefix (`RepNameReservedPrefix`): the gateway
refuses the prefix in the name `CreateRepair` takes (Common validation),
and the model refuses such a create at the levels where reactions stop and
while the group's `operator_in_charge` flag is set
(`CreateRepairLevelGate`; Repairs). An operator's repair is refused only
at the levels that build no mirror for the new leg to join, since an
operator's own call is no reaction. A worker's repair whose new leg fails,
before its copy or during it, the mirror dropping the new leg and keeping
the bad one, is aborted by the worker, and once ABORTED it is cancelled
and the group's next repair created in one transaction, whose plan keeps
the failed new leg's disk node out (`CancelAndCreateRepair`;
`dnv-worker.md` AR8), so the group gets its leg back with no operator's
call. The operator
drives a worker's repair with the gateway's calls, which address a repair
by a name that may carry the prefix, and takes a group over from the
worker with the group's flag, as Repairs says.

**Stages.** `CreateRepair` writes `REP_STAGE_CREATED`. The sp worker moves
a CREATED repair to `REP_STAGE_STARTED` once the current primary's verdict
says the new leg holds a slot of the group's mirror, and a CREATED or
STARTED repair to `REP_STAGE_ABORTED` once a report answering a request
that carries the abort flag shows the running mirror holding the new leg
in no slot. No stage follows those two: a finish ends a STARTED repair, a
cancel an ABORTED one, and a drain a repair at any stage (Deletes, below).
`FinishRepair` takes a STARTED repair whose replace the primary reports
whole, `CancelRepair` an ABORTED one and `TryToAbortRepair` a CREATED or a
STARTED one, and nothing else (Repairs). Reason: a finish frees the bad
leg's side, which is safe only once the mirror holds the new leg healthy
and the bad leg in no slot; a cancel frees the new leg's side, which is
safe only once the mirror holds the new leg in no slot.

**The abort protocol.** `TryToAbortRepair` sets `try_to_abort`, which
nothing clears, and bumps `SpRev`; the fan-out carries the flag to the
cntlrs, and the primary fails the new leg while it fills, and keeps a new
leg the replace has already made healthy. So the race has two orders, and
both end well: when the replace completes before the flag reaches the
primary, the new leg stays a healthy member, the bad leg has left the
mirror, the repair reads whole, and its finish follows: the operator's, or
the worker's for its own repair (`dnv-worker.md` AR8); otherwise the
primary fails the new leg, or never adds it, and the next report that
answers a request carrying the flag shows the mirror holding it in no
slot. Reason: the record trails the mirror, so the flag alone cannot tell
the worker which side of the race it is on, and the report can ([D22]).
The stage move, `SetRepairStage`, moves only a repair that still carries
the `rep_id` the verdict named, and to ABORTED only while the stored flag
is set, so a verdict moves only the repair it answers, and only once; it
takes no revision token, the worker converging on what etcd holds. A flag
not yet set is refused while the group's forced-start mark names the
repair's new leg, since the abort takes that leg out of the group (Forced
start, below).

**What the primary does.** The primary's steps are its role's; the other
parts rely on this much of them.

* It attaches a repair's new leg as it attaches the group's legs: once the
  new leg's side is provisioned and its fence confirmed at the pool's term
  ([D27]), and reports a leg row and the leg's slot for it, so the sp
  worker judges a new leg as it judges a leg.
* For a repair whose flag is clear, it replaces the bad leg with the new
  leg in the group's mirror. A healthy bad leg goes by the mirror's
  replace: the mirror adds the new leg, fills it from the group's healthy
  legs, the bad leg receiving every write meanwhile, and removes the bad
  leg once the new one is healthy (`dataplane/mirror/design/DESIGN.md`).
  An out bad leg goes by an add of the new leg and the bad leg's remove
  once the new one is healthy, or by the remove first when the mirror has
  no slot free for the add; while the bad leg's slot is failing or removed
  the new leg waits (`cnagent.md` CN43). The fill reads and writes through
  the primary, at the pool's fill rate (`fill_rate_mib_s`), over the
  regions the slice's store holds data in.
* A primary that takes over a pool in the middle of a replace judges the
  new leg by its superblock, so that a replace completed under the old
  primary is never taken for one not begun.

**What the primary reports.** Beside its rows (Live-state reporting) the
primary reports, per repair and keyed by `rep_id`, whether the new leg
holds a slot of the group's mirror (`started`), whether the replace is
whole, the new leg healthy and the bad leg in no slot (`whole`), and the
refusal, a text for people that is empty when there is none, when it holds
the repair back. It gives that verdict only while the group's mirror runs,
so a verdict of no slot always means "the running mirror holds no such
leg", never "no mirror yet" ([D22]). The refusal is no row and sets no
row to error: the sp worker logs why a repair waits, from the verdict or,
with no verdict, from the group's mirror row (`RepairWaitReason`;
`dnv-worker.md` AR17), and the status read lists the same reason
(Clusters, GetClusterStatus). Reason: an error row would set the cntlr's
health epoch and fail the primary over for a refusal the next primary
repeats; the operator aborts and cancels the repair instead.

**What the sp worker does.** Its leg repair creates the worker's repairs
and finishes, cancels and tries to abort them, each step a reaction
(Automatic reactions; `dnv-worker.md` AR8); it never repairs a leg the
primary reports held by the lineage rule (The lineage hold, below). For every
repair of a pool the worker carries the record in the primary's request
(`name_to_repair`); drives the new leg's side as a side of the pool, with
its own side request, the pool's fence and its provisioned flip (Side
provisioning protocol); relays the new leg's fence confirmation to the
primary as it relays the group's legs' ([D24]); keeps the new leg's
health epoch from the primary's slot of it and the epoch of its side from
the side's own rounds, in the `Repair`; and moves the stage from the
current primary's latest report (`dnv-worker.md` RW14 to RW18 and HL2 for
the fan-out and the health epochs, AR11 for the stage moves). The
sides-first hold waits for a new leg's side as for any side of the pool.

**Finish.** `FinishRepair` puts the new leg in the bad leg's place in
`leg_list`, with its `leg_idx`, keeping the new leg's id, side, slot UUID
and health epoch, gives the bad leg's side back to its disk node, deletes
the repair's record and clears the group's `rep_name`; a forced-start mark
that names the bad leg and every lineage confirmation of it leave the
group with it (Repairs). The proof is the primary's report of an
observation made at the pool's revision or later, which the gateway checks
before the call and the worker before its own finish, and the call pins
the `rep_id` its caller read. Reason: once the replace is whole the bad
leg holds nothing the mirror needs, and a mark that names a leg the group
no longer holds could never act; a report from before the pool's last
change, or of a repair made again under the name since, may show a whole
replace that is not the record's.

**Cancel.** `CancelRepair` gives the new leg's side back to its disk node,
with every lineage confirmation of the new leg, and deletes the record.
Reason: an ABORTED repair's new leg is in no slot of the running mirror,
so taking it away changes nothing the mirror holds.

**Forced start.** A forced start is the operator's start of a group's
mirror that the mirror will not start by itself, because a leg its newest
superblock calls healthy is gone; it loses whatever only the legs it
leaves out held. The operator chooses the legs with `InspectGroup`, which
shows the group's mirror as the primary reports it, every leg's superblock
as the primary reads it — its array, its term and generation, the orderly
stop, the forced-start record, the member table — and, from the legs the
call names, the dry run, which asks the mirror's own dry run of the start:
the legs the start would keep, the legs it would leave out, those the
mirror refuses by name, the refusals it meets, and the other groups whose
standing marks the call would carry (Repairs). `ForceStartGroup` writes the group's
forced-start mark — the named leg, the further legs (`extra_leg_id_list`),
the overrides the operator passes (`override_list`) and the revision its
write commits — and in the same transaction makes the pool's primary its
primary again under that revision, a new term ([D20]), settling, its
health epoch cleared, so that the new term is judged afresh. A mark is
refused at the levels that build no mirror, on a pool with no primary or a
disabled one, for a leg that is neither a leg of the group's `leg_list`
nor the new leg of its open repair or migration, for the bad leg of the
group's STARTED repair and the leg its WHOLE migration moved, which the
finish frees, and for such a new leg, a copy target that holds only what
its fill reached, without `FORCED_START_OVERRIDE_COPY_TARGET`. The write
carries every other standing mark of the pool to its term, since a mark
acts only at the term it names, and a carried mark is judged as a new one
is, its legs, its dry run and the other cntlrs' reports for its group, so
that it is refused while its group's mirror runs. The loss guard is the gateway's
(Repairs, ForceStartGroup): the primary's dry run must name no refusal
that no override passes, every refusal it lists must be passed by name —
`FORCED_START_OVERRIDE_OLDER_LEG` for a left-out leg whose superblock is
newer than every given leg's, or that cannot be read and stands healthy in
a superblock that calls a given leg out, and the copy-target override for
a new leg — and every other cntlr of the pool that answers must report no
mirror of the group, at code zero, at or above the pool's term, with no
stack left; a cntlr that does not answer is passed over, since the new
term fences its legs ([D27]). The gateway holds its write to the revision
of the snapshot the guard read, so any write in between refuses it and the
operator asks again. Reason for naming each override: an override given
for one refusal passes no other, so passing a copy target never also
passes a left-out leg with newer data.

The primary acts on a mark once, at the term the mark names: only from a
request whose term is the mark's revision, and it records the attempt
before the start, so a second attempt at the same group and term is never
made once a call may have written; a refusal of the mirror that wrote
nothing drops the attempt, and the next converge of the term tries again
([D21]; `cnagent.md` CN42). The mirror's forced start takes the given legs
that the newest superblock calls healthy, marks every other leg out,
records the force in every later superblock, and resyncs
(`dataplane/mirror/design/DESIGN.md`). The primary's agent records a
forced start that acted in its made file and reports, by group, the
largest term it force-started the group at
(`CntlrInfo.grp_id_to_forced_term`; Live-state reporting). The sp worker
clears the mark once that report names the mark's revision for the group
(`dnv-worker.md` AR13), whatever the mirror does since, and records the
term as the group's forced term (`Group.forced_term`), which only rises;
each write raises `SpRev`, so every cntlr is handed the group as written.
Every ordinary start of the group then passes that term as a floor: the
mirror refuses an ordinary start whose newest superblock among the given
legs is older, and the agent reports the group's mirror row pending with
`RES_REASON_BELOW_FORCED_TERM`, which the status read lists. Reason for the
floor: a forced start's record lives only in the superblocks written after
it, on the legs it kept, and the start rule reads nothing but the given
legs, so an ordinary start given only the legs the forced start left out
would serve the lineage the operator gave up, and the kept legs, when they
returned, would be overwritten as stale. Every leg the forced start kept
carries a superblock of that term or newer, so a start given one of them is
not affected; a start given only legs the forced start left out waits for
one, or for another forced start. The floor is written only from a report
of the node that ran the forced start, so a primary lost before one such
report leaves no floor (Known limits). Reason for the worker and not the
mark's write: a mark that was refused, withdrawn or left behind the term
proves no start, and a floor written for it would name a term no
superblock carries. A finish
clears a mark that names the leg it takes out of the group, and an abort is
refused while the mark names the new leg it takes out. The operator
withdraws a mark with `ForceStartGroup` and `cancel`, at any level, which
promotes nothing. Reasons: a mark that stayed would hold the group's
repairs and scrubs (`dnv-worker.md` AR8, AR16), and the next forced start
of the pool would carry it to its term and start the mirror again from the
named legs, which may be stale by then, a start its dry run refuses only
while the group's mirror runs (Repairs, ForceStartGroup); and the term the
mark is acted at is new, so neither an old primary nor a cntlr of an older
term can act on it.

**The lineage hold.** When the mirror refuses a leg's re-add because
another lineage wrote the leg (`ESTALE`), the
primary reads the leg's superblock before it removes the leg and adds it
again with a wipe: a superblock that carries a forced-start record no
confirmation of the group names, or one the primary cannot read, holds the
leg out of the mirror, reported in `held_leg_list` (with no record for an
unread one) and by a `PENDING` leg row with `RES_REASON_LINEAGE_HELD`.
`ConfirmLegWipe` writes a
person's confirmation of exactly that leg and forced record onto the group
(`lineage_ok_list`), after the gateway has read the hold from the
primary's report, and the primary then wipes the leg and adds it again,
which the mirror fills whole. A group carries one confirmation per leg.
The sp worker never repairs a held leg (`dnv-worker.md` AR8), logs the
held set once per change (`dnv-worker.md` AR18), and drops a confirmation
as `dnv-worker.md` AR13 says (Repairs, ConfirmLegWipe). Reason: a forced-start record on a
leg marks a lineage that the running mirror's may not contain, so the leg
may carry the only copy of writes acknowledged under it, which only a
person can weigh against the running mirror's; the rule holds more legs
than it needs and lets some through (Known limits).

**Repairs and migrations.** A group holds a repair or a migration, never
both ([D22]): `CreateRepair` refuses a group with a migration, and
`CreateMigration` a group with a repair; a repair's new leg is no leg of
the group before its finish, so no migration moves it (Migrations).
Reason: a migration and a repair would change one group's legs at once,
which the mirror's replace does one at a time.

**Deletes.** The sp drain deletes a pool's repairs before its slices,
giving back the side of every new leg: a side goes back by its group's
`ext_cnt`, which is gone once the group is (`dnv-worker.md` SPD15).

### The scrub

A cluster's `scrub_conf.interval_days` (Common validation) sets how often
each group of a pool of mirrors of more than one leg gets the mirror's
scrub: the sp worker keeps each group's schedule in its record
(`Group.scrub`, a `ScrubSchedule`) and asks the primary for one scrub at a
time per pool, which the schedule's write itself holds to
(`dnv-worker.md` AR16, MD6). The primary has the group's mirror compare
its healthy legs over the regions its data bitmap names, region by region
at the pool's fill rate, writes parked and reads going on in the region it
compares (`dataplane/mirror/design/DESIGN.md`), and reports the scrub done
at the request's epoch (`MirrorInfo.Scrub.done_epoch`); the worker then
ends the request and sets the group's next time; which groups suit a
scrub, and when a request ends unanswered, are the schedule's, which runs
only where reactions run (`dnv-worker.md` AR16). A scrub repairs nothing: it
counts the regions whose legs differ and records the first ones up to a
cap, the worker logs the count once per change, and the status read shows it
(Clusters, GetClusterStatus); the report carries the mismatching regions of
the scrubbed group alone, the others' counts only, so that the widest report
stays within `GrpcMaxMsgSize`. The count includes regions whose legs differ
only in space the store never wrote: the mirror compares whole regions of
its data bitmap, a region is in the bitmap once one store cluster in it is
in use (`cnagent.md` CN46), and the legs are equal only in the clusters the
store has given out, each zeroed through the mirror as it is given, since a
disk node zeroes nothing and a discard leaves the legs undefined ([D15]);
so a count above zero is no sign of damage by itself. A read error during
a scrub takes that leg out as any read error does; the primary re-adds it,
copying the regions it
missed, the failed one among them, and a leg whose errors go on is replaced
by leg repair (Known limits). Reason: the mirror puts nothing back in place,
so without a scrub a region one leg holds wrongly is found only when a read
meets it, possibly once the other copy is gone. A zero turns the scrub off.
A slow leg with IO reads healthy: nothing measures a leg's speed below its
deadline (Known limits).

### Transfer + clone = cross-SP live migration

A clone's source can be *any* NVMe-oF namespace; when the source is a dnv
transfer, the pair performs live migration of a volume between SPs, even
across clusters (figs `090Clone` and `100Transfer`, Clones and Transfers).
Setup for moving a subsystem and namespace from sp1 to sp2:

* sp2 gets an identical subsystem (the same NQN, `CreateSubsystem` with
  `share_nqn`, which refuses while a CN holds a cntlr of both SPs, and the
  same allowed hosts) and namespace (the same `ns_idx`, and the same nguid
  and uuid, passed to `CreateNamespace`, Subsystems, namespaces), created
  suspended, on a **fresh, empty** thin device [D3], so hosts aggregate
  sp1's and sp2's exports into one multipath device. Within one etcd the
  cdc lists sp2's subsystem to the hosts (`cdc.md` DS1), and across
  separate etcd installations the hosts need a discovery connection to the
  other cluster's cdc, or a connect by address.
* The cntlrs of sp1 and sp2 must use disjoint cntlid slots (cntlid slots)
  and must not share CNs. If they do, rotate a cntlr: `CreateCntlr` first,
  with a slot neither SP uses and a `cn_selector` that black-lists the
  other SP's CNs, which `UpdateStoragePoolCntlidSlotList` adds to the
  pool's list first when the list holds none; then, once it is built,
  `UpdateCntlrEnabled` to disabled on the old cntlr, whose planned handover
  moves the primary role when the old cntlr holds it ([D25]), and
  `DeleteCntlr` once the handover has ended, so that the SP keeps its cntlr
  count and a cntlr that can take the role back until the new one serves
  (Cntlrs, Planned handover). An SP at `MaxCntlrCntPerSp`
  cntlrs, where `CreateCntlr` refuses one more, deletes first, which needs
  another enabled cntlr to hold the primary role, and keeps one cntlr fewer
  meanwhile. Once both SPs hold the NQN, `CreateCntlr` and the worker's
  cntlr replacement keep a cntlr of either off the other's CNs (Finding CN
  candidates), and a CN that still holds a cntlr of both changes neither's
  subsystem: the cntlr that built it keeps it as built, and the other
  builds nothing and reads an error with `RES_REASON_SHARED_NQN`, so the
  worker moves it off the node.
* `CreateTransfer` on sp1 (`ori_nqn` and `ori_ns_idx`, `allowed_hosts`
  only for a destination in another cluster, `auto_suspend` true). Every
  cntlr of sp1 then exports the origin's volume under the transfer's own
  NQN (`XferNqn`) and namespace identity (`XferNsIdentity`), behind a gate
  that fails writes: the primary attaches it to the volume read-only and
  sets its listener optimized, a standby keeps it with no base and
  inaccessible. The transfer admits the hosts the request names and, for
  each pool of this cluster that clones from it, the clone-source host NQN
  of every cntlr of that pool, which the worker derives when it builds
  sp1's requests ([D24]). With `auto_suspend` the origin namespace is
  parked on every cntlr (Namespace suspend semantics), so the source no
  longer changes.
* `CreateClone` on sp2 (`src_nqn` the transfer's `XferNqn`, `src_ns_idx`
  1, the transfer's one namespace, the source geometry `src_slice_cnt`,
  `src_stripe_unit` and `src_cluster_size` — sp1's slice count, stripe
  unit and store cluster size —, `dst_td_name`, `auto_resume` true, and
  the hydration's batch and pause, `hydrate_conf`; `src_tr_conf_list` only
  for a source outside this cluster). The clone takes no extent: the copy
  lands in the destination volume's own lvols. For a source of this
  cluster the commit bumps sp1's `SpRev` too, so sp1's primary admits sp2's
  cntlrs at once, and sp2's primary reaches the source through every
  current cntlr of sp1, which the worker derives at each build of sp2's
  requests, whatever failovers sp1 has had since ([D24]). sp2's primary
  attaches the source under its clone-source host NQN, which carries no
  term, makes each slice's lvol of the destination volume an external
  clone of the source, through a view of the source's share for that slice
  when the pool has several slices, and serves it at once: a cluster not
  copied yet reads from the source. With `auto_resume` the sp2 namespace
  serves then, its stored flag notwithstanding (Namespace suspend
  semantics), and moves optimized: hosts move to sp2's paths with no
  change on their side. The operator creates the clone once sp1's primary
  reports the origin parked, so no two pools serve the volume's writes at
  once.
* The copy: sp2's primary hydrates, slice by slice, every cluster of the
  volume that the source bitmaps it holds do not mark never written, in
  batches with a pause between them (Has-data bitmap math; Clones). The
  optional bitmap fast-path: per sp1 slice, `GetThinDeviceBitmap` (paged)
  → `AppendCloneBitmap` with that slice as `src_slice_idx` on sp2 → the
  worker's `PushCloneBitmap` (Bitmap push protocol) → the sp2 primary
  persists each chunk at `LocalCloneBmPath`; the gateway answers each page
  only once sp1's primary reports the origin parked and drained at the
  pool's revision, so no page is read while the source takes writes
  (Bitmap reads; Clones; [D3], [D7]). A chunk takes effect whenever it
  arrives before the detach; an append after the copy is whole may find
  the clone `deleting` or gone (Clones); the copy needs no chunk then.
* When the copy is whole, sp2's primary checks that every cluster it had
  to copy is held, detaches the volume's lvols from the source with every
  gate that reads them suspended, and reports the clone detached; the sp2
  worker then latches the clone by itself (Clones; `dnv-worker.md` CLD13):
  the sp2 namespace's `suspended` goes false, the clone's chunk keys are
  drained, and `GetClone` answers `NOT_FOUND` once the drain ends. A
  `DeleteClone` on sp2 without `force` latches it at once once its primary
  reports it detached. The operator waits for `GetClone` on sp2 to answer
  `NOT_FOUND`, then runs `DeleteTransfer` with `force` false on sp1, which
  retires the source (`suspended` true) and is refused while a clone
  record of this cluster names the transfer, naming the clone.
  `CreateTransfer` refuses the sp2 namespace while the clone's record
  lives (Transfers), so moving the volume on to a third SP waits for that
  `NOT_FOUND` too.
* To abort instead: **first retire the sp2 namespace** with
  `DeleteNamespace` — not merely suspend it, because the clone's latch
  sets `suspended` false on the destination td's namespaces (Clones), which
  would resume it optimized over the partial copy and hand the host a
  second, divergent path; then `DeleteClone` with `force` true on sp2,
  which latches the clone with no proof; sp2's primary detaches the volume
  from the source, which keeps the clusters copied and reads zeros in the
  others, and the drain removes the clone's record (Clones); poll
  `GetClone` on sp2 until `NOT_FOUND`, then `DeleteTransfer` with `force`
  true on sp1, which is refused while the record stands. sp1 resumes
  serving; the sp2 td and its partial bytes remain until deleted. Where the
  wait does not end — no primary of sp2 answers, or its volume opened
  without its source — `DeleteThinDevice` of the sp2 td ends it, the
  destination-td guard reading no deleting clone (Thin devices), so sp1's
  origin does not stay parked behind a dead pool. **Aborting after hosts flip
  to sp2 discards every write served through sp2**: with `auto_resume` the
  sp2 namespace became the serving path once sp2's primary started the
  copy, shortly after `CreateClone`, its writes live
  only on the abandoned sp2 td, and sp1 resumes from its retained copy,
  which stopped receiving writes at `CreateTransfer` with `auto_suspend` —
  so an abort is lossless only while nothing has written through sp2.

### Has-data bitmap math

Definitions for one volume: `slice_cnt` slices, a stripe unit `unit`
striping the volume over the slices when there are several, and
per-slice bitmaps of one bit per store cluster of `cluster` bytes.
Constraints, which `CreateClone` validates for a source
(`validateCloneGeometry`; Clones) and which the geometry of every SP
created under the geometry rules of Common validation meets too (Storage
pools), so that any such SP can be a clone source: `slice_cnt` from one
to `MaxSliceCntPerSp`; `unit` a power of two from `MinStripeUnit` to
`MaxStripeUnit`, and `unit` times `slice_cnt` at most
`MaxNvmeTcpCmdBytes`; `cluster` a power of two from `MinStoreClusterSize`
to `MaxStoreClusterSize`. The address mapping of a logical byte offset
*off* of a volume of more than one slice:

```
chunk          c = off div unit
slice            = c mod slice_cnt
slice offset     = (c div slice_cnt) × unit + (off mod unit)
```

and of a volume of one slice, the slice offset is *off*. A slice offset
lies in the slice's store cluster *slice offset* div `cluster`.

**The skip function.** Given a source geometry A (its `slice_cnt`, `unit`
and `cluster`, and per-slice bitmaps, *never written = 1*) and the
destination's own geometry: a cluster *r* of a destination slice covers a
byte range of the volume, through the destination's address mapping, and
may be skipped iff every source cluster that range maps to through A's
address mapping is marked never written. The **primary** of the clone's
pool hydrates every destination cluster that may not be skipped, and,
before it detaches the clone, checks that each of them is held. A cluster
that no chunk covers may not be skipped. The destination's cluster may be
larger than A's stripe unit or cluster; its range then spans several
source clusters, of one or several source slices, and all of them must be
marked never written.

**Wire and local conventions.** Every bitmap of the `Gateway` service, of
etcd and of the agents' bitmap calls — `GetThinDeviceBitmap`,
`AppendCloneBitmap`, the stored `CloneBitmap`, `GetThinDeviceBm` and
`PushCloneBitmap` — carries one bit per store cluster of its slice, and a
set bit means **never written, skippable**: the source volume holds no
cluster there. Bit addressing is **LSB-first within each byte** — bit *i*
is bit *i* mod 8 of byte *i* div 8 — and the trailing pad bits of the last
byte are zero (Bitmap reads). Reason for the sense: a bit set says that a
cluster need not be copied, so a chunk that is lost, never sent or shorter
than the source's leaves its clusters to the copy, which costs a copy and
never data ([D7]).

### Clone metadata durability

A clone's progress is the destination volume's own lvols: a cluster the
copy has hydrated is a cluster the lvol holds, in the slice store's
metadata, which lives on the slice's metadata group, a mirror whose legs
are sides on DNs. So a failover, a cntlr replacement, a CN restart, a lost
CN and an agent restart all leave it in place, and the hydration goes on
from what the lvols hold. Whenever a primary builds a clone — a new
primary, the primary after a restart of its `dnv_tgt`, or one whose stores
the level or a sweep took down — it attaches the clone's source before it
loads the slices' stores, so that the external clones open with their
source, and it then hydrates the clusters the lvols do not hold yet. A
store loaded while the source cannot be reached opens the clone with no
source (`CloneInfo.degraded`): it hydrates nothing, and its gate holds its
IO, until the source is back and the primary loads that slice's store
again. The steps, their order and the rows are the cn role's; at
`SP_LEVEL_NO_CLONE` and above the primary hydrates nothing, and from
`SP_LEVEL_NO_STORE` up no volume is there to hold the copy (SpLevel).

**A source that cannot be reached stops the copy, not the clone.** A
cluster not copied yet reads from the source, so while the source cannot
be reached such a read fails up to the destination's gate, which holds it
for the pool's gate hold and then fails it with a path status; the
clusters copied already serve as any cluster does. The hydration tries
again, and a source whose path stays silent past the hydration's call
timeout has the primary reset its own connections to it, so that the
source's controller reconnects (Clones): a node-local reset, in which the
cn agent aborts its `dnv_tgt`'s TCP sockets to the source with the OS's
`ss`, an OS command under the Error capture bound (`cnagent.md` CN53).
Reason: a clone of an
unreachable source loses nothing it holds, and the copy goes on from the
lvols once the source is back.

**The source bitmaps are no part of it.** Read when Clones says, they mark
only clusters the source never wrote ([D3]), so they may keep arriving
through `PushCloneBitmap` after IO has started, and any chunks already
persisted at `LocalCloneBmPath` are read again by the agent whenever it
builds the clone, with no worker involvement; a chunk lost or never sent
only costs a copy.

### Namespace suspend semantics

A namespace is **effectively suspended** on a cntlr when its record says
`suspended`, or when it is the origin of a transfer with `auto_suspend`;
either way it is not when its volume is the destination of a clone with
`auto_resume` whose copy started — its record `parented`, or every slice's
lvol on the primary an esnap clone of its source — and that the primary
does not refuse (Clones, Precondition), until that clone's latch: the
request carries a latched clone, flagged `deleting`, until the clone drain
removes its record once the primary has reported its volume detached, or
until that volume is deleted (Clones; `dnv-worker.md` CLD5, CLD14), but a
deleting clone unparks nothing, its latch having cleared the destination's
flags already. A reader of the records alone (the gateway's restore check,
the agent's `GetCnStore`) takes every `auto_resume` clone not latched as
filling its volume, `parented` unread: a start the primary's listings show
before the record carries it, and a refusal, are the destination's own
listings, which no record carries. The primary's park, the one hosts meet,
only ever parks more than that reader's (`cnagent.md` CN41). An effectively
suspended namespace is kept **parked**: the cntlr's listener reports it ANA
inaccessible, its gate fails every IO, and the primary drains it, so that
no write the gate took before the park is still in flight, and reports it
parked and drained (`CntlrInfo.GateInfo.parked_drained`) at the request's
revision; a namespace that is not effectively suspended gets the normal
behavior of Primary cntlr and Standby cntlr. Users set the flag
(`CreateNamespace`'s `suspended`, `UpdateNamespaceSuspended`), and so do
the transfer and clone finalizations (Transfers, Clones). Hosts wait
against the ANA state, which the target enforces, so their IO queues
rather than fails while a path stays. A bitmap read of a volume needs
every namespace of the volume parked and drained on the primary at the
pool's revision (Bitmap reads), since only then does no host write change
the clusters it reads.

### SpLevel

Levels gate agent behavior top-down for disaster recovery: each step
removes one more layer until `SP_LEVEL_DISABLE` leaves only the bottom
storage layer — on a DN, each side's lvol and the pool's fence record. The
ladder, each level including the restrictions of the ones before it:

* `SP_LEVEL_READONLY`: every user-facing namespace's gate fails writes;
* `SP_LEVEL_NO_CLONE`: no clone hydrates;
* `SP_LEVEL_NO_STORE`: no concat, no slice store, no stripe and no volume; the
  subsystems, namespaces, legs and mirrors stay, and hosts wait on a path
  status;
* `SP_LEVEL_NO_MIRROR`: no mirror; the legs stay attached;
* `SP_LEVEL_NO_MIGRATION`: as `SP_LEVEL_NO_MIRROR`;
* `SP_LEVEL_NO_SIDE`: no leg; the disk nodes export no side, and the
  subsystems and namespaces stay;
* `SP_LEVEL_DISABLE`: nothing but the side lvols and the fence records on
  the disk nodes.

Agents treat the level as part of the desired state (it rides in every
`SyncupSide` and `SyncupCntlr`): raising it tears layers down, lowering it
rebuilds them. `UpdateStoragePoolLevel` sets it (Storage pools), and a
row a level suppresses reads `RES_STATUS_MISSING` with `RES_REASON_SP_LEVEL`, which the worker's
settle reads as built. The calls that need a running mirror are refused
from `SP_LEVEL_NO_MIRROR` up: an operator's `CreateRepair`,
`CreateMigration` and a forced-start mark (`ForceStartGroup`); the
worker's reactions stop from `SP_LEVEL_NO_STORE` up (`dnv-worker.md`
AR3), and so does its creation of a repair.

`SP_LEVEL_READONLY` means exactly one thing: **every user-facing namespace
of Subsystems, namespaces serves reads and fails writes with an IO
error.** Nothing else. It is enforced **on the CN only**, by the
namespace's gate on the primary, set to fail writes; never on the DN
([D11]). An effectively suspended namespace is exempt at every level:
parked, it serves no reads to keep and no writes to fail (Namespace
suspend semantics). The disk nodes cannot fail writes at all — the
mirrors' superblock writes, resync and fills and the stores' metadata
writes must keep flowing at these levels — so the DN's behavior below
`SP_LEVEL_NO_SIDE` is identical to `SP_LEVEL_READWRITE`. Clone hydration is
likewise **not** paused at `SP_LEVEL_READONLY`: hydration is
infrastructure IO, not user IO. A CN that has not yet converged to the
level keeps serving writes until it syncs (Known limits).

### cntlid slots

NVMe multipath requires distinct CNTLIDs among the controllers a host
aggregates. dnv partitions the cntlid space of a subsystem into
`CntlidSlotCnt` slots of `CntlidSlotSize` ids each from `CntlidSlotBase`
(`CntlidRange`): a subsystem takes its slot's range at its create, and the
target gives every controller of the subsystem an id in that range, both
ends included, so no two slots share an id. Rules:

* Every **cntlr** of an SP uses a slot distinct from every other cntlr of
  the same SP, from `SpConf.cntlid_slot_list`, and its host-facing
  subsystems and its transfer subsystems take that slot's range, so the
  controllers a host holds to one subsystem through the pool's cntlrs
  never share an id.
* Every **leg subsystem** takes the range of `DnLegCntlidSlot`: no host
  aggregates the paths of a leg, which admits one host at a time, the one
  its fence names ([D27]).
* Two SPs joined by transfer and clone must use disjoint slot sets across
  their cntlrs (Transfer + clone = cross-SP live migration) — their
  host-facing subsystems share NQNs.

### Running without the control plane

Every program of the control plane keeps its state in etcd (System
overview), so while etcd is unreachable the control plane changes nothing,
and the data plane goes on serving what it last applied:

* **Agents** keep serving from what they built in their `dnv_tgt`. An agent
  needs no call to keep what it has built, and one that restarts meanwhile
  reads its objects back and rebuilds from its store what is missing,
  answering that it is starting until it has (Common agent rules;
  `dnagent.md` SH33). A primary's mirrors hold their lease by their own leg
  IO, not by any call (`dataplane.md` DP23), so a primary that still
  reaches its legs serves on.
* **Hosts** keep the paths they have, and their IO goes on through them: no
  discovery record changes, so nothing that follows the discovery log drops
  a path (Host view).
* **The cdc** keeps serving its last known state (`cdc.md` DS10). An
  instance that starts meanwhile answers no host until its first scan has
  landed (`cdc.md` CM4), so it never tells a host that it has no subsystem.
* **The gateway** completes no call that needs etcd: a call waits for etcd
  for at most its etcd budget (`dnv-worker.md` EU5) and then fails
  `ABORTED` (UNEXPECTED_ERROR → `ABORTED`), unless its caller's deadline
  ends it first; a call still waiting when the gateway's etcd client has
  reconnected is served. A write that fails this way can still have
  landed, since etcd can have applied a commit already sent when the
  connection broke or the budget ended.
* **A worker** fences itself once its heartbeat has not reached etcd for as
  long as `dnv-worker.md` VW8 tolerates, and then drives nothing until one
  join grace window after its first put lands again (`dnv-worker.md` VW7); a
  worker whose heartbeat lands again sooner, such as over a leader
  election, does not fence, though one etcd member that stops answering
  can fence every worker at once (`dnv-worker.md`, Known limits). No health
  epoch, flip, reaction or drain step can commit meanwhile, so a fault meets
  no reaction: a primary that fails is failed over only once a worker
  drives its pool again and has judged it unhealthy itself (Automatic
  reactions), and a pool that fills gets no auto-grow while etcd is away,
  so a write that needs a new cluster fails once its slice's store has none
  free (Known limits).

When etcd answers again, each program comes back by itself once its own
etcd client has reconnected, on that client's own schedule, and no
operator step is needed. The gateway answers its next call. The cdc
resumes its watch, or rescans and sends an AEN to every host whose view
moved (`cdc.md` DS10). A worker that fenced drives again no sooner than
one join grace window after its new seed's first successful put
(`dnv-worker.md` VW7), and an incarnation that starts while etcd is away
can fence once more first (`dnv-worker.md` VW8). Once it drives, it opens
every check stream afresh and re-syncs only an object whose agent reports
another revision or a non-zero code (`dnv-worker.md` RW4); its flips and
drains resume, and a threshold reaction fires only once the worker's own
verdicts call for it (`dnv-worker.md` AR10). Its loops start afresh, so
the first round on an object gives no verdict on an observation that aged
while no worker drove it, and the outage alone sets no health epoch
(`dnv-worker.md` HL7; Automatic reactions). Its first fan-out of each pool
runs the fence round again ([D27]; `dnv-worker.md` RW24), so the primary
it finds holds a relay of confirmations the coordinator has seen itself.
Nothing is replayed and nothing is lost: the revision keys are durable, so
what is committed and not yet driven converges then (`dnv-worker.md`,
Known limits).

### etcd backup and restore

A backup is etcd's own snapshot of its data, and a restore is etcd's
restore tool run on one; dnv adds nothing to either, and dnv's suites and
tutorials run etcd as one member, save the worker suite's three-member
mode, which stops, compacts and fills an etcd of three members but backs
up and restores none (`dnv-worker.md`, Integration test plan), so a backup
and restore of an etcd of several members is untested. A restore needs an
order, because the restored desired state is older than the nodes: the
agents' stores, the disks and the `dnv_tgt` processes hold what the
cluster built after the backup, and the id counters (Globals: id
allocation + shard buckets) are back at values the cluster has handed out
since.

Before the restore every worker, every cdc, every gateway and the
controller plugin of every CSI driver that calls the gateways stop, and the
agents keep serving their nodes: a worker would hand out ids from the
restored counters, since a grow, a leg repair and a cntlr replacement all
take new ids, and a controller plugin would retry a volume create as soon
as a gateway answers, before the id step. Then, in this order:

1. Restore etcd with etcd's restore tool (`etcdutl snapshot restore` on
   etcd 3.6) and start it as every etcd serving dnv is deployed
   (Components: invocation reference), then start the gateways.
2. Run the id step, `AdvanceClusterIds` (Clusters), for every cluster
   before any other call but `ListClusters`, which names the clusters, and
   `ListWorkers`, which reads no cluster. It moves every id counter of the
   cluster, its globals' and each pool's, forward by `IdStepStride`, far
   more ids than a cluster hands out between a backup and its restore, so
   no id handed out after the backup is handed out again. Without it a new
   object could take the ids of one made after the backup while a node
   still holds that object's remains — a side's lvol and a pool's fence
   record on a disk node, a volume's lvols in a slice store, an object or
   an export in `dnv_tgt` — and the node would take those remains, data
   included, for the new object's. A cluster created after the backup is
   not in the restored state: no call names it, and every pool of it is
   lost unseen.
3. Run the restore check, `CheckControllerNodeRestore` (Controller nodes),
   for every controller node of the restored state and every one added
   since the backup, which the restored state does not name, while the
   agents still hold their pre-restore requests. Its rows say which pools
   are the same, which lose thin devices, which may break, which are lost
   whole, and which cntlrs come back; a pool is read from its row with the
   highest held revision. A pool none of whose controller nodes answers is
   not seen, a pool whose every row is behind, not loaded or not held shows
   no loss, and no row lists the sides a disk node frees at step 5 (below).
   A volume that is to be kept can be read off while the agents still serve
   it: no worker runs, so each node keeps the objects and exports of its
   pre-restore requests and a host connected to the pool still reads it.
   Kubernetes keeps its records of every volume of a pool that is lost
   whole, every volume made since the backup with the CSI driver; the
   operator deletes them or makes the volumes again. On every pool with a
   row read MAY_BREAK, the hosts' IO stops before step 5 starts a worker,
   since the hazards below that change the set of sides or the primary act
   from the workers' first syncups; the check's rows are the only record of
   them that a dnv call can read, since step 4 clears the stores that held
   who served, keeping their files aside where nothing reads them.
4. For each agent: stop it, copy the files of its local store (Agent
   local-store paths) aside, the only record of what the workers told the
   node before the restore, delete them, start it. A kept store refuses
   every syncup until etcd's revision reaches the agent's (`dnv-worker.md`
   RW5); a cleared one accepts the restored revision. The startup
   reconcile of a cleared store converges nothing, since the store holds
   no file: the agent rebuilds from the restored desired state when the
   workers of step 5 send their syncups (`dnv-worker.md` RW4, RW5). A disk
   node's agent adopts what its `dnv_tgt` still holds under the names the
   restored state gives, and, its fence records cleared, takes the
   restored state's fences as new (`dnagent.md` DN45). A controller node's
   cleared store holds no term file, so at the first syncup of each cntlr
   that is the primary the term step finds the stack on the node with no
   term file and tears it down by the deposed teardown, which loses the
   lease of the pool's group at that term on the node; the build that
   follows is deposed (`cnagent.md` CN35, CN57, CN34). Every pool whose
   primary held a stack so goes down once the workers start and serves
   again only after a failover or a re-promotion under a new term
   (`dnv-worker.md` AR5), with the pause and the compare of the legs of a
   crash takeover (Known limits, A crash takeover pauses the hosts' IO;
   `cnagent.md`, Known limits). The rest of the controller node's objects,
   the host-facing subsystems and the released gates, are adopted.
5. Start the workers and the cdc, let clients call the gateways again, and
   take a new backup: a later restore of a backup from before this id step
   would take the counters back below the ids handed out since, and its own
   step would hand those out again.

A restore loses or breaks what changed after the backup:

* A disk node frees every side the restored state does not name, so what
  the cluster created after the backup is lost with its data.
* A primary's sweep removes every volume lvol of its slice stores that its
  restored `td_list` does not name, so every thin device created after the
  backup is lost with its data, with no undo.
* A pool that gained groups after the backup by a grow, an operator's or an
  auto-grow, or whose legs a migration, a repair or a leg repair moved, goes
  back to its old layout and breaks: its slice stores span groups the
  restored record lacks, or its records name legs whose sides their disk
  nodes have freed.
* A pool whose term moved after the backup — by a failover, a handover,
  a cntlr replacement, a forced start or a promotion after a data-plane
  restart — goes back to the restored primary under the restored term,
  while the mirrors' superblocks carry the newer term. The first worker
  holds no demotion for the newer primary and hands every side the
  restored primary's fence at once, which the disk nodes, their fence
  records cleared, take as a new fence: the newer primary's legs are
  fenced and its gates fail its hosts' IO with a path status. A mirror
  refuses a start under a term below the newest term on its legs
  (`dataplane/mirror/design/DESIGN.md`), so the pool's groups stay down
  until the pool's term passes the newer one (Known limits, A restore
  takes a pool's term back).
* A namespace parked or deleted after the backup, such as a transfer's
  origin whose volume moved to a pool of another etcd, before or after the
  move's end deleted it, serves again in the restored state, and hosts
  then reach two serving copies of one volume under one multipath device,
  or a namespace over a volume that is gone.
* An object deleted after the backup comes back. One whose parts a node
  has freed reads as an error until it is deleted again: a side whose lvol
  is gone (its side row's `sideLvolMissing`, `dnagent.md` DN36), a volume
  with `RES_REASON_VOLUME_LOST`. One whose parts are
  still there comes back working: a namespace or a subsystem over a volume
  that still exists is exported to its hosts again. The operator deletes
  each such object again.
* A side the restored state names with another extent count than the lvol
  its disk node holds reads an error row and is left alone: the conflict.
  Its leg then reads unhealthy, and a repair, the worker's or an
  operator's, replaces it; the repair's finish frees the side. A controller
  node holds no side, so the conflict never arises on one.
* A node added after the backup is not in the restored state, and what it
  built stays on it until removed by hand. Added again it takes a new id,
  so a disk node's agent finds its disk's store under the old id's name,
  which it never formats over: the operator removes that store by hand
  before the node takes sides again.
* A node deleted after the backup comes back in the restored state: it reads
  unhealthy while no agent answers for it, and healthy, taking new sides or
  cntlrs, while its agent still runs; either way it stays until it is
  deleted again.
* A revision token taken before the restore can match a restored `SpRev`,
  `DnRev` or `CnRev` once that revision climbs back to the same number, and
  the token check compares numbers only (`gateway.md` GW6), so every client
  discards the tokens it holds and reads again. A term handed out after the
  backup can be handed out again the same way ([D20]; Known limits).

Reason: the order and the id step close the hazard of a new object taking
the remains of one made after the backup, data included; the others follow
from restoring an older desired state over newer nodes, and are stated so
that an operator can weigh a restore against them; the restore check names,
pool by pool, what the restore loses on the pools it sees while the agents
still hold it: once step 4 clears their stores, no call reads it, the
copies set aside included.

### Upgrade in lockstep

dnv's programs upgrade in **lockstep**: every dnv program of an etcd
installation stops — its gateways, workers and cdc instances, the agents of
every cluster it holds, and the controller plugin and the node plugins of
every CSI driver that talks to its gateways, a stopped node plugin leaving
the connections of its staged volumes in place (`csi.md` CSI16), and their
mounts, which a stop never touches, so that those volumes serve through the
upgrade — every binary is replaced by the one of the new build, `dnvctl`
included, and only then does any program start again. The installation is
the unit, not a cluster, because its gateways, workers and cdc instances
serve every cluster it holds (`dnv-worker.md` SW6; `cdc.md` DS1). etcd is
no dnv program and keeps its data, and before any program of the new build
starts, it runs as that build requires (Components: invocation reference).
`dnv_tgt` serves throughout: an agent's stop and start never touch IO
(`dataplane.md` DP4), and `dnv_tgt` itself is upgraded machine by machine,
on its own schedule (`dataplane.md` DP5); an agent checks the `dnv_tgt` it
connects to and refuses one whose RPC version its build does not accept,
staying starting until one it accepts answers (`dataplane.md` DP18, DP19).
There is no rolling upgrade of the other programs, and no two builds of them
ever run in one etcd installation at once. Reason: no message between dnv
programs carries a build version and nothing checks one, so two builds that
differ in a message would misread each other with no error — a field one of
them lacks is ignored when it arrives and read as zero when it is missing;
with one build at a time, only what the nodes and etcd hold, and what the
CSI plugins handed Kubernetes — a volume's id and its publish and volume
contexts (`csi.md`, The volume model, CSI10) — crosses from one build to the
next, and the rules below keep it readable. Nothing checks a build between
the Go programs: neither the worker nor the gateway asks an agent for its
version, and no program refuses a peer of another build. Reason: an agent
that refused a worker for its build would read to that worker as a node
that misses its rounds, and the worker's reactions would fail over
primaries and replace cntlrs as for a failed node (Automatic reactions);
the operator checks the build instead, below.

No build replaces a newer one: a downgrade is not supported, and it can
lose data. An older build ignores the fields a newer one added, in what it
reads and in what it rewrites, which keeps such a field with the value it
had; and the newer build may have written what the older one cannot read at
all. Reason: each rule below lets a build read what an older build wrote,
and none lets a build read what a newer one wrote; a check of the build
would be the only way to refuse the older one, and there is none (Known
limits).

Every worker stops before any agent does, and the workers start last, once
the agents have started again, their startup reconciles ended
(`dnagent.md` SH1, SH33); the gateways and the cdc instances stop and
start in any order. Reason: to a running worker a stopped agent is a
failed node, and its reactions would fail over primaries, replace cntlrs
and repair legs that only wait for their agent (Automatic reactions;
`dnv-worker.md` AR10). Before the workers start, the operator checks that
every program runs the new build: each binary's `--version` shows the
build the node holds, and each process's start record the build it runs
(Components: invocation reference). Reason: a program whose process has
not started again still runs the old build from a file the new one
replaced, so `--version` alone cannot show it.

Every agent keeps its local store across the upgrade and, at start, reads
back what its `dnv_tgt` holds and rebuilds from its store what its node
should hold, as after any restart (`dnagent.md` SH33). Reason: the store is
the desired state an agent rebuilds from while it starts (Common agent
rules). So a build takes over whatever an older build left of the kinds of
object it builds, as it is: it finds what the nodes hold and etcd's records
by the names of Naming and the keys of etcd data model, which it keeps for
those kinds; it reads every message the older build stored, in etcd or in
a local store, and every volume id and context an older build's plugins
handed Kubernetes; and neither its conf gates nor its readers refuse a
value the older build stored (Common validation). It changes a message of
the schema only by adding fields, enum values and messages and by removing
them, never by renumbering a field or an enum value, giving a new one the
number of a removed one, or changing a field's name, type, cardinality,
presence or oneof: a stored value would then decode silently into the wrong
field, or into none, and a renamed field changes the JSON dnvctl prints. A
field or enum value removed after a release keeps its number and its name
reserved, and a removed message is one no build reads any more. Every
message of the schema is held so, not only those etcd stores: an agent
stores its syncup requests, which carry most of the others, and dnvctl
prints the rest by their field names. The freeze test holds the schema to
the layout of each release that records one (`layout.md`, Protobuf
generation). A field a build adds reads zero in what an older build wrote,
so it adds only a field whose zero is right there: a count it adds starts
at zero, and a mark it adds reads as not set.

A kind of object a build does not build, it does not take over either: an
object in `dnv_tgt` under a name this build's parsers do not decode
belongs to no agent, so no sweep removes it (Naming; `dataplane.md` DP21).
Such an object stays until the operator removes it. Reason: it holds
nothing a build reads, and code that knows its name would serve objects no
build makes.

## dnv-cdc

`dnv-cdc` serves the NVMe-oF Central Discovery Controller, the well-known
discovery subsystem `NvmeDiscoveryNqn`, to hosts over NVMe/TCP. `cdc.md`
owns it: the discovery service model (DS1 to DS12), the etcd watcher (WV1
to WV7) and the NVMe/TCP discovery service (NP1 to NP14). An instance
serves the ranges it is configured with — a range is the shard codes that
share one first hex digit — by watching the cdc prefix and filtering on
each key's shard code (`cdc.md` DS2). For each `CdcEntry` it owns — the
gateway writes them as host-facing subsystems and cntlrs change, and the
sp worker as a cntlr's health changes and at a failover, a handover or a
cntlr replacement, every writer by the listing rule of [D18] (Subsystems,
namespaces; Cntlrs; sp role) — it renders the discovery log records
(`cdc.md` DS3), shows each host exactly the entries whose `allowed_hosts`
name it (`cdc.md` DS4), and sends a discovery-log-change AEN to the hosts
whose rendered log changes (`cdc.md` DS6, DS7). Hosts that follow the
discovery log, through nvme-stas or an equivalent (Host view), then
connect and disconnect automatically, which is what makes
`DeleteSubsystem`, `CreateCntlr` and `UpdateCntlrEnabled` transparent to
hosts, and what takes a failed-over primary's path away from them, while
the demotion hold keeps the fence of its legs back when it does not answer
its demotion (Failover).

Redundancy is twins, not fail-over: the instances configured for one range
all serve it, and hosts hold discovery connections to every cdc endpoint
(`cdc.md` DS2; the placement is `cdc.md`, `cmd/dnv-cdc`). An instance
answers no host until its first scan of etcd has landed, and from then on
keeps serving its last known state through etcd outages (`cdc.md` CM4,
DS10). A twin that has lost etcd therefore keeps listing a path the
records have withdrawn, and nvme-stas keeps a path for as long as any
discovery controller it reads lists it (Known limits).

## Components: invocation reference

Each binary is a thin `main` over its library package (`layout.md`,
`cmd/` wiring) and binds flags, an optional config file and the
environment through viper, so every daemon flag but `--version` is also a
config key and an environment variable. The flags, their defaults and the
environment prefixes are the code's and each binary's `--help`'s; the
component documents state the ones their rules depend on. The three
control-plane processes run co-located on any number of control-plane
servers (fig. `070Cluster`).

**The version.** Every program answers `--version` on its root command
alone with one line on stdout, its name and its build's version, and exits
0 before it binds a flag, reads a config or dials anything. The version is
`common.BuildVersion`: the module version Go stamps into the binary, the
one `go version -m` prints — the tag for a release build, a pseudo-version
naming the commit for another build from a checkout whose `.git` is a
directory — or "(devel)" for a build that carries none. Go takes the
version from the nearest directory, at or above the module's, whose `.git`
is a directory: a build in a git worktree, whose `.git` is a file, carries
the commit of the checkout whose folder holds the worktree, when one does,
not the worktree's own, and else none. The flag
has no short form, since `-v` reads as verbose, and no subcommand takes it,
so `dnv-agent dn --version` starts no agent but is refused; no config key
or environment variable sets it. Every daemon's start record carries the
same version (`log.md`, Agent start; `dnv-worker.md` CM6; `gateway.md` GW2;
`cdc.md` CM4; `csi.md`, Log records). Reason: before the workers start
again after an upgrade, the operator checks with `--version` that every
node holds the new binary and with the start records that every process
runs it (Upgrade in lockstep); `--version` reads the file on disk, and a
process that started before the new file replaced its own still runs the
old build.
`dnv_tgt` is no Go program: it answers its own version, with the version of
the RPCs it serves, to `dnv_tgt_get_info` (`dataplane.md` DP18), so its
version is the running process's; the node check shows the version a
role's process answers and warns when the process runs a file replaced
since its start (`dnagent.md` CM5).

**The log level.** Every daemon and `dnvctl` take `--log-level` (`debug`,
`info` or `warn`; `info` for a daemon, `warn` for `dnvctl`), and a daemon
sets Debug on SIGUSR1 and its start log level again on SIGUSR2 while it
runs, logging each such signal at Warn (`log.md` R6, R13). Reason: at the
default log level a check round that changes nothing logs nothing, so a log
holds the changes, the events and the faults, and an operator who needs a
node's reads turns them on in the running process, with no restart.

* `dnv-gateway` (`gateway.md`) — the stateless server of the `Gateway`
  gRPC service: it listens for users and CLIs, reads and writes etcd, and
  dials the agents only for the calls System overview lists.
* `dnv-worker` (`dnv-worker.md`) — the vote, shard and revision workers of
  the roles it runs, any subset of `dn`, `cn` and `sp` (`dnv-worker.md`
  CM1): it reads and writes etcd and dials the agents.
* `dnv-agent dn` and `dnv-agent cn` (`dnagent.md`, `cnagent.md`) — two
  subcommands of one cobra root command, beside the node check, `dnv-agent
  check dn` and `check cn`, and the gather, `dnv-agent collect`, one-shot
  tools that start no server (`dnagent.md` CM1, CM5, CM6); a dn agent runs
  for each disk of a disk node machine and the cn agent once on a
  controller node machine. An agent serves its gRPC service to the workers
  and the gateway, drives its role's `dnv_tgt` over that process's local
  socket, serves one NVMe/TCP listener of that process from its four
  transport flags, and keeps its local store (Agent local-store paths). It
  never talks to etcd, and never to another agent. The node's transport
  conf, the `nvme_tr_conf` the operator gives `CreateDiskNode` or
  `CreateControllerNode`, is the address other nodes and hosts dial to
  reach that listener (Disk node; Controller node, common). On a disk node
  it must equal the agent's own listener: a dn agent whose listener is not
  the record's `nvme_tr_conf` reports its listener row an error
  (`dnagent.md` DN31), and such a node stays unhealthy (`dnv-worker.md`
  HL1). On a controller node the record's address may differ from the
  agent's own flags when a proxy that forwards sits in between; the operator
  keeps the two consistent, and nothing in dnv compares them. The dn agent
  also takes the disk it keeps its store on; the cn
  agent takes the capacity budget `GetCnSize` replies, the per-node input
  of the CN extent count (Size → extents). The dn agents of one machine
  share its DN-role `dnv_tgt`, each with its own disk, its own gRPC port,
  its own NVMe/TCP listener port and its own local store folder
  (`dataplane.md` DP3); a machine that holds both roles runs a `dnv_tgt` of
  each role (`dataplane.md` DP1), and its dn and cn agents may share the
  default local-store prefix, since the two roles' store kinds are
  disjoint (`dnagent.md` CM2), while the install kit's units give each dn
  instance a store of its own (below).
* `dnv_tgt` (`dataplane.md`) — the SPDK process that serves a node's data
  plane, one for each role of a machine, started by its unit with its
  role's start-up config after the node's preparation (`dataplane.md` DP1,
  DP6 to DP8), and built from `dataplane/` in a product build, the one a
  node runs and the release ships, and a test build (`dataplane.md` DP9).
  Its lifetime is independent of its agents' (`dataplane.md` DP4). The
  node check of a role reads back the node's preparation, the process's
  settings files and the process itself (`dnagent.md` CM5).
* `dnv-cdc` (`cdc.md`) — the discovery controller (dnv-cdc): it reads etcd
  and listens for hosts on its NVMe/TCP endpoint; its placement is
  `cdc.md`, `cmd/dnv-cdc`.
* `dnv-csi controller` and `dnv-csi node` (`csi.md`) — the CSI driver's
  two plugins, one program with one subcommand per plugin (`csi.md`, The
  driver): the controller plugin dials one gateway, the node plugin the
  cdcs and its host's kernel, and neither talks to etcd or to an agent.
* `dnvctl` (`dnvctl.md`) — the operator CLI: one command per
  `service Gateway` RPC, sent to one gateway (`dnvctl.md` CT1).

**etcd.** etcd holds all desired state. It is deployed with `--max-txn-ops`
at `EtcdMaxTxnOps` or higher and `--max-request-bytes` at
`EtcdMaxRequestBytes` or higher, server flags dnv cannot set from the
client side; `gateway.md`, Constants this document owns, states the first
and the transactions that size it, `dnv-worker.md`, Constants this document
owns, the second and the transaction that sizes it. etcd also runs with
automatic compaction of its history (`--auto-compaction-retention`):
nothing in dnv compacts it, every write keeps the old value in etcd's
history, and etcd refuses writes once its database reaches its storage
quota. Its release is 3.5.13 or later, the release that fixed the missing
progress notification for a watch that saw no event, and its watch progress
notification interval is at most a third of `DefaultEtcdWatchSilence`,
which etcd's default interval satisfies, because the etcd client ends a
watch that hears nothing for that long (`dnv-worker.md` EU3). What runs
while etcd does not answer, how it is backed up and restored, and how dnv
is upgraded are Running without the control plane, etcd backup and restore
and Upgrade in lockstep.

**The install kit.** What an operator installs on a machine beside the
binaries is, in `deploy/`:

* under `deploy/systemd/`, one unit for each daemon on a machine: a
  template for the dn agent with one instance for each disk, and units for
  the cn agent, the gateway, the worker and the cdc; the template of
  `dnv_tgt`, with one instance for each role of the machine, and the node
  preparation that runs before either (`dataplane.md` DP6, DP8); an example
  unit for one etcd member that carries the requirements of the etcd
  paragraph above; and, no daemon's, `dnv-filter.service`, which loads the
  firewall table of `deploy/nftables/` ([D19]) from `/etc/dnv/` before
  network-pre.target and after the nftables package's unit, so before the
  system's network services set the interfaces up, though an initramfs
  that sets the network up gives the machine its address earlier, and
  before the daemons' units, which start after network-online.target and do
  not wait for it to succeed, and whose stop deletes that table alone,
  since the nftables package's unit empties the whole rule set at its stop
  and its start. Reason: a reboot takes the table away, and a node is open
  to the hosts until it is loaded again.
* under `deploy/dnv/`, one config example for each daemon's unit and one
  for `dnvctl`, each a YAML file whose keys are flags of its program;
  YAML, since viper takes a config file's format from its name's extension
  and refuses an extension it does not know; and the start-up config and
  the settings of each role's `dnv_tgt` and the node preparation's script
  and settings (`dataplane.md` DP6 to DP8).
* under `deploy/modules-load.d/`, `dnv-host.conf` for a host, naming the
  module the node plugin's start check names (`csi.md` CSI13). Reason: no
  dnv program on a host loads a module, and a module loaded by hand is gone
  after a reboot. A machine of the disk node or the controller node role
  needs no module list: its data plane runs in `dnv_tgt`, and the node
  preparation loads vfio-pci itself where a `pcie` drive needs it
  (`dataplane.md` DP8).

Tests hold the kit to the code: the host's module file to the node
plugin's start check, and the kit to no other module list and no udev
rule; the config keys to the flags and each example to its program's own
checks of the values it requires, each unit's start line to its program
and its config example, the agents' stores to the rules below, the etcd
example to `EtcdMaxTxnOps` and `EtcdMaxRequestBytes`, the worker's stop
timeout to its drain; the agents' units to the order and the stop below
and to their role's `dnv_tgt` instance and its socket; the `dnv_tgt` units,
start-up configs and settings to the roles' settings, each start-up config
accepted by its role's check of the process and refused by the other
role's (`dataplane.md` DP6 to DP8, DP19); and the firewall table to the
ports of the examples it keeps the hosts off and leaves open ([D19]). What
the units assume:

* Each daemon is `/usr/local/bin/<program>` and reads its config file under
  `/etc/dnv` through `--config`. The agents run as root, since each drives
  its `dnv_tgt` through a socket only root reaches, and so does the node
  check; the gateway, the worker and the cdc run as a user systemd makes
  for the unit, since none of them needs root or keeps a file.
* `dnv_tgt` is `/usr/local/bin/dnv_tgt` too, the release's product build
  (`dataplane.md` DP9), and runs as root (`dataplane.md` DP6). Unlike the
  Go programs, which are static, it takes its runtime libraries from the
  node, which installs them: libaio, OpenSSL 3 with the zlib and zstd its
  library needs, libkeyutils, libnuma and libuuid, beside the C library;
  the release refuses a `dnv_tgt` that needs any other (`DNV_TGT_LIBS`;
  `layout.md`, Directory tree). It is built for the x86-64-v3 level, the
  target the data plane's bootstrap builds SPDK for by default, so a node's
  processor has AVX2 and the rest of that level.
* An agent starts once the network is up. A daemon that exits with an
  error is started again: an agent or a gateway whose listener cannot open
  on an address the machine does not hold yet. A listener an agent cannot
  build in its `dnv_tgt` is a row of its report and leaves the agent
  running, and an agent whose `dnv_tgt` does not answer, or answers as a
  process it does not accept, stays starting (`dataplane.md` DP19). The
  start comes after a wait that keeps a daemon which fails again and again
  within systemd's default start limit, past which systemd starts it no
  more. The cost: the wait is longer than a controller node that holds a
  primary may stay unanswered (`operations.md`, A planned restart of an
  agent), so after a crash of a cn agent each primary on its node can fail
  over where its pool has a standby (`dnv-worker.md` AR5), though its
  `dnv_tgt` serves on throughout (`dataplane.md` DP4).
* The unit of each dn instance names the instance's own local store, a
  folder outside the default store, which the unit makes; the cn agent's
  store is the default. Reason: two agents of one role that share a store
  adopt each other's records (Disk node; `dnagent.md` CM2), and a store's
  listing takes every name that starts as a store kind does, a folder's
  too (`dnagent.md` SH6), so a store folder inside the default store, named
  as a kind starts, would be read there as a state file of the agent that
  keeps that store. An agent that ran with a store elsewhere keeps its
  state under its unit only once its files are moved into the unit's folder
  before its first start there; started on the empty folder, it starts as
  after a lost store.
* The dn instances of one machine share its DN-role `dnv_tgt`, and so one
  `location`: each is created with none, which takes the machine's host
  name, or with one that all the machine's disk nodes share. Reason: a stop
  of that process takes every leg of the machine out at once
  (`dataplane.md` DP4, DP5), so two legs of one group must never sit on one
  machine, which allocation keeps by `location` (Finding DN candidates):
  a shared `location` keeps the legs of a new group, and the new leg of a
  repair or a migration, off the machines of the group's legs while
  another location has a free disk node (Disk nodes; Per-operation
  allocation).
* The worker's unit waits on a stop longer than the worker's longest drain
  (`dnv-worker.md` CM5): its heartbeat's last put and one delete for each
  role, each within `DefaultEtcdOpTimeout`, then the join of its shard
  workers within `DefaultWorkerSyncupTimeout` plus
  `DefaultWorkerPushTimeout`, which is longer than systemd's default stop
  timeout. Reason: a kill before the end cuts a syncup or a push in
  flight.
* On a machine that runs them together, an agent's unit is ordered before
  the worker's, and the gateway's, the worker's and the cdc's after etcd's.
  The order is of the processes: a stop of them together, at a shutdown,
  stops the worker before the agents, the stop order of Upgrade in
  lockstep, and before etcd, so that its stop reaches etcd; a start of them
  together, at a boot, starts the worker's process once the agents'
  processes have started, not once their startup reconciles have ended
  (`dnagent.md` SH33). What keeps a worker started so from acting on an
  agent still in its startup reconcile is the worker itself: a fresh worker
  drives nothing for its first grace window (`dnv-worker.md` VW7), and a
  round whose agent answers that it is starting holds its verdict for up to
  the start hold, save an agent that reports its data plane restarted
  (`dnv-worker.md` HL8). An agent's unit wants its role's `dnv_tgt`
  instance and is ordered after it: an agent's start, an automatic restart
  included, starts that process when it does not run, since an agent with
  no process stays starting (`dataplane.md` DP19), and a stop of the two
  together, at a shutdown, stops the agent first, so that no pass of it
  runs against a process that is going away. It never binds itself to
  that unit, so that the restart of either leaves the other running
  (`dataplane.md` DP4). Across machines, at an upgrade, and for a unit
  started or stopped alone, the operator keeps the order of Upgrade in
  lockstep.
* An agent's stop signals the agent's own process alone, and kills what is
  left of its unit once that process has exited. Reason: the agent's stop
  ends the child processes it started and waits for them (`dnagent.md`
  SH27), which a signal to all of them at once would end under it, read as
  their failure; and the kill after its exit leaves no child to outlive the
  unit into the next start. A second signal to the agent ends it at once,
  without that stop (`dnagent.md` CM4).
* The daemons log to the journal, which on a stock install shares a
  filesystem with the stores and etcd's data, so the operator keeps the
  journal apart or caps it (`operations.md`, The logs).

The kit enables no unit, since the start at boot is the operator's choice,
and for an agent each choice has a cost. A machine that reboots loses its
data plane: its `dnv_tgt` starts as a new instance with nothing built, its
agents report the restart, and the worker applies no start hold to them
(`dnv-worker.md` HL8), so on a controller node each primary of the node
fails over where its pool has a standby, or is promoted again under a new
term where it has none (`dnv-worker.md` AR5), while a disk node's agent
rebuilds its sides' exports from its store and the primaries add its legs
again. An agent left off stays stopped after a reboot until the operator
starts it, and the worker reacts at the pools' thresholds as to a failed
node: on a controller node, it fails over each primary whose pool has a
standby and replaces the node's cntlrs (`dnv-worker.md` AR5, AR7); on a
disk node, it repairs each leg the node's sides hold onto another disk
node, a copy of the regions that hold data, where the leg's group keeps
another healthy leg (`dnv-worker.md` AR8). In a pool of one leg per group
no reaction replaces the leg, and each group with a leg on the node serves
no IO until the agent is back. A disk node holds no primary, so its
agent's start at boot delays no failover.

## Recorded design decisions

Each decision states the rule it shapes and its reason; the rest of this
document and the component documents cite it by its id.

* **[D2] Subsystem identity.** A host-facing subsystem's serial is its
  `ss_id` rendered with `IdKeyFmt` (`NvmeSerial`), and its model is the one
  fixed dnv model string (`NvmeModel`) — both stable across cntlrs, so
  hosts see one device. The same constant is the model of every leg
  subsystem and every transfer subsystem the agents build, and the MN of
  the cdc's Identify (`cdc.md` NP7), so the value cannot drift between
  them.
* **[D3] Empty destination td.** A clone's destination td must never have
  been written before the clone (the precondition of Clones). The copy
  hydrates only the clusters the source's bitmaps do not mark never
  written (Has-data bitmap math), and once the clone is detached every
  other cluster reads what the destination's own volume holds there —
  zeros only in a volume never written. The control plane cannot verify
  it; the primary does, from its stores' listings, and refuses a clone
  whose destination holds a cluster or has a snapshot, starting no copy
  (Clones). The contract is satisfied trivially by creating the td right
  before `CreateClone`.
* **[D5] Location copies in capacity values.** `DnConf.location` and
  `CnConf.location` are authoritative; a node's capacity key's value
  carries a copy of its location, so that allocator scans stay read-only
  range scans for the failure-domain rule. A `location` never changes,
  and every operation that changes an input of the capacity rule re-puts
  the node's capacity key inside its own STM (`MaintainDnCapacity`,
  `MaintainCnCapacity`; `dnv-worker.md` MD4).
* **[D7] Clone-chunk durability.** Every `PushCloneBitmap` chunk an agent
  receives is persisted as its own file under `LocalCloneBmPath` before the
  agent answers, a save that fails answering an error, and the applied set
  reported in `bm_info_list` is derived from the files, so an agent
  restart never forces a re-push — save for a chunk whose own file, or
  whose owner's or that owner's parent's, the restart could not load
  (Common agent rules) — and a build of the clone after a restart reads
  them again (Bitmap push protocol, Clone metadata durability). The worker
  pushes a clone's chunks to the pool's primary alone, so a new primary
  receives them again from the worker. A chunk only marks clusters the
  copy may skip, so a chunk that is lost, never sent, or shorter than the
  source's costs a copy and never data. The accepted gap: a clone chunk
  grown by `AppendCloneBitmap` after its last push is re-delivered only
  while the pushing worker keeps its in-memory revision memo
  (`dnv-worker.md` BM5) — which only costs avoidable copying.
* **[D8] Grown clone chunks.** `AppendCloneBitmap` may grow an
  already-acknowledged chunk `(src_slice_idx, bm_idx)` up to its
  `CloneBmChunkBytes` ceiling; the worker re-pushes when it observes growth
  — the memo it keeps for that, and the key the memo is kept under, are
  `dnv-worker.md` BM5 — and a worker change, or a restart of the pushing
  child (`dnv-worker.md` RW14), can leave the shorter version at the agent
  — accepted, because a source bitmap read when Clones says only ever
  costs extra copying, never correctness ([D7]; Bitmap push protocol,
  Clone metadata durability).
* **[D9] `creation_epoch` in `cluster_id`.** Hashing only the name would
  make `cluster_id` a pure function of a user-chosen string: a cluster
  deleted and recreated under the same name would reuse the whole key space
  and every derived node-local name (the names of the objects dnv makes in
  `dnv_tgt`, the NQNs, the local-store files), so any leftover etcd key or
  leftover object of the old incarnation would be silently adopted by the
  new one. Mixing in a gateway-stamped `creation_epoch` (unix nanoseconds)
  makes each incarnation a distinct id, at the cost of one `ClusterConf`
  read before any other key can be formatted (cluster_id derivation, STM
  discipline). The epoch lives in `ClusterConf` rather than in the key so
  that `cluster_name` stays the user-facing handle and `ListClusters` keeps
  working off a plain name prefix.
* **[D10] Id-keyed revision keys.** `DnRev`, `CnRev` and `SpRev` are keyed
  by `dn_id`, `cn_id` and `sp_id`, not by the `addr_port` or `sp_name`
  that keys the matching `DnConf`, `CnConf` or `SpConf`; the mutable handle
  lives in the value. The key is then immutable for the object's whole
  life, so relocating a node or renaming an SP — however that is driven —
  stays a single put on the rev key rather than a delete and a put, which a
  watching worker would otherwise have to interpret as one object leaving
  and another arriving, with a revision starting over and a spurious
  teardown in between. It also makes a watch event self-contained: the
  worker learns where to dial (`addr_port`) or which `SpConf` to read
  (`sp_name`) straight from the value it just received (Revision keys and
  the sync fan-out, dn / cn roles, sp role). `SpName` (`sp_id_to_name`)
  stays needed because reaching `SpRev` from an `sp_id` alone would require
  knowing the SP's `shard_code`, which only `SpConf` — reached by name —
  carries.
* **[D11] Read-only is a CN-only mechanism.** `SP_LEVEL_READONLY` means
  "every user-facing namespace serves reads and fails writes", and is
  implemented by the namespace's gate on the primary, set to fail writes
  (SpLevel). Nothing below the gate fails a write at that level: the
  mirrors' superblock writes, their resync and fills, a repair's copy, the
  slice stores' metadata writes and a clone's hydration keep flowing, and
  the disk nodes, which hold no namespace, behave at every level below
  `SP_LEVEL_NO_SIDE` exactly as at `SP_LEVEL_READWRITE`. Reason: a write
  refused below the stores would fail the infrastructure IO the volumes'
  data rests on — a store's metadata, a mirror's record of a leg's
  failure — while the gate is the one place every host write passes and no
  infrastructure write does.
* **[D15] The tenant promise rests on thin volumes and zero-on-allocate; a
  disk node zeroes nothing; `RES_STATUS_PROVISIONING`.** A host reads a
  pool's data only through the pool's volumes, thin lvols in the slice
  stores, and the store is what keeps another pool's bytes from it (System
  overview): an lvol reads zeros from a cluster it has not allocated, and
  the controller node's `dnv_tgt` zeroes each data cluster it allocates
  before the write that allocates it completes (zero-on-allocate,
  `dataplane.md` DP7), so a host never reads, through a volume, bytes an
  earlier owner of the cluster left. What a recycled extent holds stays in
  a leg's data area, where no store reads it before writing it: a
  mirror's fill copies a new leg from the group's healthy legs, the copy
  running through the primary (Repair), so every copy below a store
  carries each cluster the store has written. A forced start from an
  older copy breaks that condition for its group (Known limits). A damaged
  mask of a disk node's store, which a clean load takes as read, can give
  a new side an extent that a side of another pool holds, and so breaks
  it too (`dataplane.md`, Known limits). Root on a
  node can read those bytes from the raw leg or disk, as it can read
  anything on its node, and the promise does not cover that (Known
  limits). Zeroing serves only the places where the design assumes zeros:
  a mirror's create writes its superblock area and zeros over the start of
  its data area, where the slice store's first load reads its super block
  (so a new slice's store is never taken from what reused extents hold),
  and a slice store's create writes zeros over its metadata region; a disk
  node never zeroes a side
  (`dataplane.md` DP7). Reason: zeroing a side would write every extent of
  every new side, and no reader of a leg reads a block it has not written
  through the stack, so the zero-on-allocate of the store above serves
  every reader. A side's `provisioned` flag, which the sp worker flips once
  its disk node reports the side's lvol ready (Side provisioning protocol;
  `dnv-worker.md` RW18), gates what is built on it; while a side is not
  ready, its export row on its disk node and its leg's row on the primary
  report `RES_STATUS_PROVISIONING` — *healthy, not ready, no action
  needed* — which **never** sets `err_epoch`, and a mirror, a store or a
  volume that waits for that leg reads `RES_STATUS_PENDING`, which sets
  none either; `ERROR` means *needs intervention*,
  which is why a side the record holds `provisioned` and the node does not
  hold (data loss on a lost or foreign disk) stays `ERROR` (`dnagent.md`
  DN36) and feeds Automatic reactions rather than looking transitional.
* **[D17] Worker membership by heartbeat, grace windows and sha256 tickets;
  no lease.** A worker refreshes its registration key (`WorkerReg`, Key
  table) every vote interval; observers judge liveness by their own
  monotonic clock since the last put they saw, a registration not refreshed
  for the dead threshold being dead; every observed transition must hold
  for its grace time, a leave's by default shorter than a join's, before it
  changes the observer's effective membership;
  ownership is the largest sha256 ticket of seed, role and shard among
  effective members; and a worker whose own heartbeat stops reaching etcd
  or stops being echoed by the watch of one of its roles, or whose key a
  peer has deleted, or whose own observer commits it dead, fences itself
  and rejoins as a fresh identity (`dnv-worker.md` VW3, VW5, VW8, VW9).
  Why not a lease: a lease expiry is a single server-side event
  with no notion of "stable" — a worker flapping at the keep-alive boundary
  reshuffles ownership on every flap, and a newly started worker takes its
  shards instantly while the old owners still hold them. The explicit
  scheme makes appear, disappear and reappear first-class, testable
  transitions with one damping rule, keeps a dead worker's last heartbeat
  visible to operators, and depends on no lease keep-alive semantics. Why
  observer-local time rather than the stored epoch: comparing a writer's
  wall clock with a reader's makes correctness depend on NTP — a clock
  running ahead would let one worker claim every shard while the others
  keep theirs, undetected; the epoch in the value is therefore
  informational. The costs, all accepted: a key a
  scan finds untracked needs a whole dead threshold before it can be
  declared dead; a fresh worker drives nothing for its first join grace
  window;
  ownership changes overlap or gap by a few seconds across workers, safe
  for the reasons and within the bounds of `dnv-worker.md` VW7; and dead
  keys are garbage-collected by their observers instead of expiring — which
  is also what lets a worker detect that the fleet has given up on it (it
  sees its own key deleted) and rejoin as a fresh identity.
* **[D18] The discovery records list the enabled primary and every standby
  a failover may elect.** A cntlr's address is in its SP's discovery
  records — the `nvme_tr_conf_list` of every `CdcEntry` of the SP, one
  entry per subsystem — while the cntlr is enabled and either is the
  primary or has a zero `err_epoch`. That is the listing rule. It lives in
  one place, `model` (`CdcListed`, `CdcTrConfList`), and every writer of the
  records applies it: the gateway's subsystem and cntlr calls (Subsystems,
  namespaces; Cntlrs), and the sp worker's health write for a cntlr, its
  failover, its handover and its cntlr replacement (sp role, Automatic
  reactions). Each writer sets the whole list from the cntlrs its own
  transaction reads, in `cntlr_id_list` order, and never adds or drops a
  single address, so no interleaving of writers can leave a list the rule
  does not give; a gateway writer puts a missing entry back, and a worker
  writer leaves it missing (Cntlrs). The reasons: a serving primary is never
  taken away from hosts, so a primary with an error that no failover fixes
  keeps its path and the IO it still serves; the health epoch exists
  already, so the rule needs no new field; and the rule names exactly the
  standbys the failover may elect (`dnv-worker.md` AR5), so a host that
  follows the records holds a path to every cntlr that can become its next
  primary and to no standby that cannot.

  The consequences. A new cntlr is listed from its creation, enabled and
  with a zero `err_epoch`: a host that connects to it before its agent has
  built the subsystem only retries, and listing it only once built would
  need a field for a harmless case. The failover's own transaction takes out
  an old primary that has an `err_epoch`, so hosts that follow the discovery
  log drop its path, and for one that does not answer its demotion they drop
  it while the demotion hold still keeps the sides back (Failover), save a
  node of the Kubernetes driver that holds no path to a listed cntlr showing
  the volume's namespace (`csi.md` CSI15). Its next clean verdict lists it
  again as a standby, if it is enabled; a clean reply at a revision older
  than the one the worker drives gives no verdict, so that an old primary
  that resumes is not listed while it still exports its namespaces
  optimized (`dnv-worker.md` HL2). An enabled standby leaves the records
  when its `err_epoch` is set and returns when it is cleared: hosts drop and
  re-add a path that is ANA inaccessible anyway, with IO untouched, and
  nothing damps that churn, which shows in the worker's health records and
  points at the sick standby. An enable lists a cntlr at once only when it
  is the primary or its `err_epoch` is zero, and any other at the worker's
  next clean verdict on it. A health write still bumps no revision
  (Revision keys and the sync fan-out): dnv-cdc watches the `CdcEntry` keys
  themselves, and no agent's desired state moves.
* **[D19] Hosts reach only the controller nodes' NVMe/TCP listeners and
  the cdc; every other port of dnv sits on a back network.** The host
  network carries what a host uses: its discovery connections to the cdc
  and its paths to the controller nodes' host-facing listeners. A
  controller node's listener also carries its transfers (Controller node,
  common), so the primary of a cloning pool reaches a transfer's
  controller node over the host network, and any other clone source where
  that source sits (Clones). The back network carries the rest, in two
  parts a deployment may split or join: the leg network, where a pool's
  primary attaches its legs at the disk nodes' NVMe/TCP listeners (Primary
  cntlr), and the control network, where `dnvctl` and the CSI controller
  plugin dial the gateway, the gateway and the workers dial the agents'
  gRPC endpoints, and the gateway, the workers and the cdc dial etcd. Each
  agent reaches its own `dnv_tgt` over the node's local socket alone
  (`dataplane.md` DP6). The reason: nothing in dnv but the subsystems' host
  lists checks a caller. The gateway, the agents' gRPC servers and etcd
  take any client (Known limits), and a leg subsystem admits the host NQN
  its fence names, which anyone who learns it can claim (Naming), so the
  network alone keeps a host, and a tenant with root on one, from
  rewriting desired state or reading and writing raw legs; the host network
  is the one a tenant's machine sits on, and it needs no more than a host
  uses.

  The consequences. Every address a peer dials is either a record written
  at create (`DnConf.nvme_tr_conf`, copied into each `Side.nvme_tr_conf`;
  `CnConf.nvme_tr_conf`, copied into each `Cntlr.nvme_tr_conf` and the
  discovery records; a node's `addr_port`), which no call changes, or a
  flag of the dialer (`--gateway-address`, `--etcd-endpoints`,
  `--cdc-addresses`), or, for a host's cdc, the host's own settings; a
  clone's `src_tr_conf_list` is the one address a call changes (Clones).
  A controller node's leg and clone-source connections, and its agent's
  test dials, bind the address its cn agent's `--leg-src-addr` names
  when it names one (`cnagent.md` CN-CM1), and the routing table
  still picks the interface; every other dial binds none. The gRPC
  dials and the node plugin's connects bind no source address and no
  interface, so on a machine on two networks the routing table picks the
  network, and since Linux takes a packet for any local address on any
  interface, a listener bound to a back address answers a packet that
  arrives on the host interface: such a machine filters its input by
  interface, and forwards nothing from the host network to the back
  network, which no host may route to. The hosts dial the cdc and the cdc
  dials etcd, so every machine that runs the cdc, alone or beside the
  gateway or etcd, is on both networks (`cdc.md`, `cmd/dnv-cdc`). A
  machine that runs both roles runs two `dnv_tgt` processes
  (`dataplane.md` DP1): its disk node agents' listeners belong on the back
  network and its controller node agent's on the host network, each on an
  address and port of its own (`dnagent.md` CM2). The CSI controller
  plugin's machine is on the control network, since it dials the gateway
  (`csi.md` CSI7). In Kubernetes the hosts are nodes, and the example
  network policy is what keeps a tenant's pod off dnv (`csi.md` CSI20):
  where the cluster's network software masquerades a pod's connection to
  another machine with its node's address, as k3s's flannel does, a
  firewall cannot tell a tenant's pod from the driver's, and where it
  keeps the pod's address, a rule on the gateway's machine that refuses the
  pod network refuses the controller plugin too, whose pod is on that
  network (`deploy/controller.yaml`). The rule is the deployment's: no dnv
  program sets a firewall rule or checks an address.
  `deploy/nftables/dnv-filter.nft` is the example table, and the
  procedure is the operations doc's (`operations.md`, The networks).
* **[D20] A pool's term is the revision that made its primary.** The
  transaction that makes a cntlr a pool's primary — the pool's create, a
  failover, a planned handover, a cntlr replacement of the primary, a
  forced start, the promotion again of the same cntlr after its data plane
  restarted — writes the revision it commits as the cntlr's
  `primary_revision`, the pool's term; a primary's term is never zero.
  Every `SyncupCntlr` of the pool carries the term, a standby's included,
  and every `SyncupSide` carries it in its fence ([D27]). An agent never
  goes back to a lower term: a cn agent refuses a request whose term is
  below the one it holds for the cntlr (`ReplyCodeStaleTerm`) and never
  serves an old term again, and a disk node refuses a fence of a lower
  term. Reasons: etcd gives each revision once, in increasing order, so
  terms grow and no two promotions share one, with no counter of their own
  to keep; the term is written in the transaction that moves the role, so
  no reader sees a role without its term; and the mirror refuses a start
  under a term below the newest its legs carry
  (`dataplane/mirror/design/DESIGN.md`), so a term that only grows is what
  lets a new primary start the pool's mirrors. Cost: a restore of etcd
  takes the revisions back (Known limits).
* **[D21] Creation is non-destructive: the record says what an agent has
  made, and an agent never creates over what may exist.** The dn role and
  the sp worker set a mark in the record once an agent reports the object
  made, and never clear it: `DnConf.formatted` once a disk node reports
  its store, `Group.created` once the primary reports the group's mirror
  running, `Slice.store_created` once it reports the slice's store, and
  `ThinDevice.created` once it reports the volume's lvol in every slice
  (`dnv-worker.md` RW19). An agent adopts, starts or loads what it finds
  before it makes anything, and makes an object only where the record says
  it has never been made and the agent finds it absent: a disk node takes
  no side before its store is reported and creates its store only on a
  node never formatted; a primary starts a group's mirror whenever the
  record says it is created or one of its legs carries the group's
  superblock, and so wipes, at a create, only superblocks of other arrays
  or of its own create that never completed; a
  slice's store is loaded, and created only where the record and the
  agent's own note of what it made say it never has been; a snapshot
  volume's namespace is attached only once the record says the snapshot is
  created; and a forced start is tried once per group and term once its
  call may have written (Repair, Forced start).
  Reasons: a
  report reaches etcd after the object exists, so an agent can have made
  an object whose mark is not yet stored, and a crash can come anywhere
  between; the answer SPDK gives for "nothing there" is also what a
  damaged object answers, so an answer alone never licenses a create; and
  a create over a real object destroys its data. Cost: an object the
  record calls made and the node has lost reads an error row
  (`RES_REASON_VOLUME_LOST`, `RES_REASON_STORE_LOAD_FAILED`) until an
  operator acts, never made again by message (Known limits).
* **[D22] A group's legs change one at a time, by the mirror's replace on
  the primary, and an abort takes two steps.** Every change of a group's
  legs is a repair's or a migration's: a new leg on another disk node takes
  the place of one leg of the group, the primary's mirror fills it from the
  group's healthy legs, and the old leg leaves the mirror once the new one
  is whole (Repair; Migration). A group holds at most one repair or one
  migration at a time. A finish needs the replace whole, as the primary
  reports it, and frees the old leg's side. An abort sets a flag the
  primary acts on — it fails the new leg only while it fills, and keeps a
  new leg the replace has made whole — and the record and the new leg's
  side go only once a report answering a request that carries the flag
  shows the running mirror holding the new leg in no slot, save two ends
  that wait for no such report: the operator's forced cancel of a migration
  whose group's mirror does not run, which frees the new leg when the pool
  has no primary, when the primary gives no reading, or when it reports the
  mirror not running, and takes the risk Known limits states (Migrations,
  CancelMigration); and the drain of a pool being deleted, which deletes
  its repairs and migrations once its cntlrs are gone (`dnv-worker.md`
  SPD15, SPD16). Reasons: one mechanism serves a repair and a migration,
  and the copy runs through the primary, which holds every write, so no
  write of the hosts can bypass it; the record trails the mirror, so a cancel judged from the record
  alone could free the only up-to-date copy after a replace that completed
  before the worker wrote its end; and the primary gives a repair's
  verdict only while the group's mirror runs, so a primary that has just
  taken over and runs no mirror yet is never read as an abort. Costs: a
  leg change copies every region that holds data through the primary's
  controller node, and a cancel that races a completed replace ends whole
  rather than cancelled.
* **[D23] Decisions read typed fields, never text.** A report carries,
  beside each object's row, the typed fields of the data plane's own status
  — a mirror's state, term, lease and slots, a store's clusters and
  metadata pages, a gate's mode and state, a clone's hydration, a side's
  fence, the terms served and released — and every decision of the worker
  and the gateway reads those fields and the rows' status and reason; a
  row's details are text for people (Live-state reporting). Reasons: the
  text a data-plane object prints is no contract and moves with its build;
  a typed field states the one fact a decision needs, and the fake agent
  derives the same fields from its requests (`dnv-worker.md`, Integration
  test plan).
* **[D24] A cntlr's request can change at an equal revision.** Part of a
  `SyncupCntlr` is derived when the worker builds it rather than stored in
  the pool's records: the fence confirmations it relays to the primary
  (`leg_id_to_fence`), the hosts a transfer admits for the pools that clone
  from it, and the paths of a clone's source of this cluster, which other
  pools' records give. These change without the pool's revision: the
  worker re-sends a request when such a part changes, and after any failed
  send of such a change, and an agent saves and applies again a request at
  the revision it holds (`dnv-worker.md` RW24). Reasons: a revision bump
  for each confirmation would send every request of the pool to every node
  again in the middle of a failover's fence round, and the other pools'
  records are no part of this pool's revision. Cost: the revision alone
  does not prove that an agent holds the request the worker sent it; the
  primary's leg rows show which legs it attached.
* **[D25] A planned handover holds, then flips; its phase lives on the old
  cntlr's record.** An operator's disable of a healthy primary that serves
  its term — the one way the role leaves a healthy primary, whether to
  move it or as a step of replacing the cntlr by hand, the worker's
  replacement taking only an unhealthy cntlr — moves the role by a planned
  handover: the old primary holds the hosts' IO and stops its mirrors in
  order, the new one is fenced in and built, and only once it serves does
  the old one's listener go inaccessible (Planned handover); the stage is
  stored on the old cntlr's record (`Cntlr.release_phase`; `dnv-worker.md`
  AR5, RW22), which `DeleteCntlr` and a cntlr replacement keep until the
  handover has ended. A handover whose old primary stops answering ends
  once the new primary serves and the old cntlr has gone unanswered for
  `cntlr_unhealthy`, at a level where the worker's reactions run. Reasons:
  a host that keeps its path to the old primary sees no moment with every
  path of the pool inaccessible, and so a pause, never an error; the
  mirrors stopped in
  order let the new primary start them clean and skip the lease wait
  ([D27]); the stored phase lets a worker that takes the pool over mid-way
  send the same release again, never none; a primary that never reports
  its term served, as one whose start waits for a leg, has stopped no
  mirror in order and is taken over instead once the wait passes
  `FenceRoundIntervals` `cntlr_interval`s; and an old primary that does
  not answer once the new one serves has nothing left to hold, while its
  phase would keep its record and its controller node. Costs: a handover
  takes the old primary's release, the fence round and the new primary's
  build, during which the hosts' IO queues; a host that follows the
  discovery log drops the old primary's path at the disable and waits on
  inaccessible paths until the new primary serves (Known limits); an old
  primary whose node
  stops answering mid-way keeps its phase for `cntlr_unhealthy`, and for
  as long as the pool's level stops the worker's reactions; and one that
  answers but never reports its release, or the end of its FLIP, keeps it
  until it does (`dnv-worker.md`, Known limits).
* **[D26] Every group is a mirror of one to three legs.** A pool's
  redundancy is its leg count alone (`RedundMirror`), and a pool of one leg
  per group runs a mirror of one leg (Common validation). Reasons: the
  mirror's region size gives every group its data offset and the alignment
  of its data size, the same for every pool (Size → extents); the mirror's
  terms and lease fence every primary, one leg or three ([D27]); and a
  one-leg group's leg moves by the same replace as any other ([D22]). A
  repair of a one-leg group is refused, since no other leg holds the data;
  such a leg moves by a migration while it serves.
* **[D27] Failover fencing is a term: a stored term and host removal on
  the disk nodes, a term and a lease in the mirror.** A pool's term
  ([D20]) is carried to every side of the pool as its fence, the term
  with the host NQN the pool's primary connects its legs under at that
  term, one host NQN per cntlr and term (Naming; `dataplane.md` DP21). A
  failover moves the term, and the sp worker hands every side of the pool
  the new fence in one round, all at once (`dnv-worker.md` RW24): each disk
  node takes every other host off the pool's leg subsystems and confirms
  the fence only once their controllers are gone, never on a timeout, and
  the new primary attaches only the legs whose confirmation the worker
  relays to it and serves only after its lease wait (Failover, sides and
  new_primary). The old primary's mirrors serve only within one lease of
  their newest successful leg IO, and past it its gates fail every IO with
  a path status, whatever its node does
  (`dataplane/mirror/design/DESIGN.md`); its own watch of its mirrors'
  lease tears its stack down without any call from the worker, and it
  never serves an old term again. Reasons: the host removal ends the old
  primary's leg IO at the disk node, whatever the old primary does, and
  the target's duplicate-host policy keeps a host's reconnect out until
  its old connection's IO has ended (`dataplane.md` DP7); the lease bounds
  what an old primary that receives nothing, a partitioned one above all,
  can acknowledge once its legs are fenced; the new primary's wait covers
  that bound on its own clock alone, since no time taken on one node is
  ever compared with another node's clock; the stored term keeps a fence
  monotonic across agent restarts; and a host NQN per term keeps a cntlr's
  own earlier stack out of a fence that names its new term. So no order
  among the sides is needed, and the round fences them in parallel. Toward
  hosts the failover also withdraws the old primary's address from the
  discovery records ([D18]), and the sp role's demotion hold and
  sides-first hold narrow what hosts see, so that an old primary that
  answers moves its paths inaccessible before its legs are fenced (sp role,
  The holds); neither is a correctness dependency. The costs, accepted: the
  pause of a crash takeover, a disk node that does not confirm within the
  round's bound, whose leg stays out of the new primary, and a host whose
  only path leads to a deposed primary, which waits (Known limits).

## Known limits

These are the limits of the design, each with its mechanism, stated so
that scale, recovery and security expectations are explicit rather than
discovered. A limit the design leaves unbuilt says so ("Not built"), and so
does one no run has shown ("Not run") and a defect the design knows of and
keeps ("A known issue"); whether dnv accepts a limit or fixes it is
`scope.md`'s. A limit of one component is stated in that component's
document and only pointed to here.

* **One primary per SP is the volume throughput ceiling.** Every td of an
  SP is served by its single primary cntlr; slices shard *within* that CN,
  never across CNs. The aggregate bandwidth of one volume is one CN's.
  Scale-out is by storage pool: spread SPs, and so their primaries, across
  CNs.
* **Revision granularity is the SP.** Any `SpRev` bump re-fans the complete
  desired state to every side and every cntlr of the SP (Common agent
  rules, full sync; sp role). During initial provisioning
  each side's `provisioned` flip is itself a bump, so a large SP's
  bring-up costs O(sides × (sides + cntlrs)) syncups; the sp role's
  allowance to batch several flips into one STM (`dnv-worker.md` RW18) is
  the mitigation.
  Steady state is one fan-out per transaction that changes the SP's
  desired state — a user mutation, or a worker transaction such as the
  created flip (next bullet) — and none for health bookkeeping (Revision
  keys and the sync fan-out); a relayed fence confirmation re-sends the
  primary's request alone ([D24]).
* **One more fan-out per td creation.** Every created flip bumps `SpRev`
  (sp role, `dnv-worker.md` RW19), so creating a td costs two full fan-outs
  of the SP instead of one; batching the flip keeps bulk creation at one
  extra fan-out per reply, or per `MaxFlipCreatedPerTxn` tds for a reply
  that completes more.
* **Each count of a pool grows something.** The worker holds one check
  stream per object it owns (Check streams). A disk node's `dnv_tgt` holds,
  per side, a side lvol and a leg subsystem with its namespace and
  listener; a controller node's holds, per cntlr, a subsystem per
  subsystem with a namespace and a gate per namespace, and a transfer
  subsystem with its gate per transfer, and, on the primary alone, a leg
  controller per leg of the pool and per new leg of a repair or a
  migration, a mirror per group, a concat and a store per slice, a volume
  lvol per volume and slice, a stripe per volume of several slices, and,
  per clone, a source controller and the views of the source over the
  destination's slices (Data-plane device stacks). The cntlr syncup and the
  pool get reply grow with the pool's groups and legs, and the cntlr report
  with them, with the volumes times the slices and with the namespaces
  (Live-state reporting); every dnv gRPC server and client takes messages
  up to `GrpcMaxMsgSize` (`grpc.md`, Wiring), and unit tests hold the
  three under it at the limits of Cardinality limits and Common
  validation, a report carrying the mismatching regions of the one group
  whose scrub its request asks for and only the counts of the others' (The
  scrub), the widest page of the status read too, whose rows a cap per pool
  and the node ceilings bound, save the worker rows, one per registration
  that reads gone, which only the registry's keys bound, so the test sizes
  `MaxListCnt` of them per role (`dnv-worker.md` VW6; Clusters,
  GetClusterStatus; Worker registry), the restore check's replies
  (Controller nodes, CheckControllerNodeRestore), and the reply of a
  cntlr's inspect call, the report beside the IO counters of each leg and
  each namespace, whose error texts the agent cuts to `IoStatErrorMax` so
  that it fits with the rows' text, which with every text beside the rows
  the agent cuts to `AgentTextMax` (Live-state reporting). One part has no
  such limit: a bitmap read's reply, which grows with the clusters it asks
  for, so a caller pages through a large volume (Bitmap reads). One etcd
  request grows with the slices and clones it writes; the widest, a
  write of every slice of a pool at the widest shape, sizes
  `EtcdMaxRequestBytes` (`dnv-worker.md`, Constants this document owns).
* **The cntlr-set transactions grow with the pools that clone from the
  pool's transfers.** `CreateCntlr`, `DeleteCntlr` and the worker's cntlr
  replacement (`model.ReplaceCntlr`) bump, in their own transaction, the
  `SpRev` of every pool that holds a clone of one of the pool's transfers
  (Cntlrs; `gateway.md` GW21), each such pool read by its id-to-name
  record, its `SpConf` and its rev key, which is written too: four
  compares a pool. Their counts at the pool's widest shape hold one such
  pool per transfer (`gateway.md`, Constants this document owns), and
  nothing caps how many pools clone from one transfer: about 410 such pools
  fit `EtcdMaxTxnOps` beside a pool at its widest shape, about 500 beside a
  small one, and past that etcd refuses each of the three transactions on
  every try, so a dead cntlr of that pool is not replaced, and no cntlr of
  it is created or deleted, until enough of those clones end. A known
  issue.
* **One subsystem per leg, store metadata on one thread, and a scale no
  run measures.** Every leg is a subsystem of its own on its disk node, so
  the subsystems of a disk node machine, the queue pairs and the memory
  they take, and the connections to one `dnv_tgt` bound what one machine
  serves (`dataplane.md`, Known limits). A slice store's metadata, its
  loads and its creates of lvols and snapshots, runs on one thread of the
  controller node's `dnv_tgt`, so the loads of many stores at a failover
  follow one another. Not built: subsystems per pool and disk node, and a
  store's metadata over several threads. Not run: eight to sixty-four pools
  on one controller node, and thirty-two slices with mirrors of two legs or
  more.
* **A CSI volume costs the cluster a pool** (`csi.md`, The volume model).
* **A pool needs as many disk nodes at create as its groups have legs
  together.** `CreateStoragePool` puts every leg of the pool on a disk node
  of its own, through a black list that grows with every pick
  (Per-operation allocation), and each slice has a metadata group and a
  data group of the pool's leg count each, so a cluster with fewer disk
  nodes than the pool has legs is refused `RESOURCE_EXHAUSTED` whatever its
  disks hold. The legs of each group need as many `location`s, and a disk
  node's default `location` is its machine (Disk nodes), so the disk nodes
  of one machine, all created with no `location`, place no pool of more
  than one leg per group at all, whatever their count; the refusal counts
  the disk nodes with room it found in distinct locations, against the legs
  a group needs. `GrowSlice` black-lists no disk node of the pool's — a
  grow's black list is the request's own selector and nothing else — and
  spreads the new group's legs over distinct disk nodes through the
  candidate scan's one-per-location rule (Finding DN candidates), so a
  grown group may share disk nodes with the pool's other groups.
* **A pool survives the loss of fewer disk nodes than a group has legs,
  and not every loss of as many.** A group's legs sit on as many disk
  nodes, so no disk node holds more than one copy of a group; losing every
  leg of one group loses that slice's store, and with it every volume of
  the pool, since every volume is striped over all slices (Primary cntlr).
  The sets of disk nodes whose loss does that are at most the pool's group
  count, one per group, so for as many failures as a group has legs, drawn
  at random among N disk nodes, the chance is at most that count over the
  number of such sets N disk nodes hold; a repair whose copy ends between
  the losses restores the redundancy (Repair). The same holds for machines
  as long as each machine's disk nodes share one `location`, the default
  (Disk nodes): no allocation round puts two legs of one group in one
  `location`, but a repair or a migration can (below), and a stop of a
  machine's DN-role `dnv_tgt` takes out every leg of every disk node of the
  machine at once (`dataplane.md` DP4, DP5).
* **A primary can share a machine with a leg.** `CreateStoragePool` keeps
  the legs out of the first primary's `location` only as a first
  preference (Per-operation allocation, CreateStoragePool — DNs): a group
  that tier 1 leaves short takes a leg in that `location` at tier 2, as
  every group of two legs does on a cluster of two machines that each run
  disk nodes, and a pool the preferred scans refuse is placed by the plain
  scans, which keep no `location` out. Nothing else keeps a leg and the
  primary apart: a failover makes a standby primary wherever the legs are
  (`dnv-worker.md` AR5), and a cntlr replacement (`dnv-worker.md` AR7), an
  operator's `CreateCntlr`, a grow, a repair and a migration each place by
  their own rules, which keep a cntlr out of the other cntlrs' `location`s
  and a leg out of its group's, never one out of the other's (Per-operation
  allocation). When one machine holds a pool's primary and a leg of a group
  and stops, the old primary records no failure of that leg, so the newest
  superblock of the group still calls it healthy, and the mirror refuses a
  start without it (`dataplane/mirror/design/DESIGN.md`): the new primary's
  start of that group waits, and the pool with it, for the machine to come
  back or for an operator's forced start (Repair, Forced start).
* **With fewer machines than a group's placement needs, a repair or a
  migration can put two legs of a group on one machine.** The new leg of a
  repair and the destination of a migration keep out of the group's
  `location`s at tier 1 only (Per-operation allocation): when no other
  `location` has a disk node with room, tier 2 places them in one the
  group holds. With the machine as the default `location` this tier is
  reached whenever the cluster's other machines are full, and the group
  then loses both legs with that machine, or with a stop of its DN-role
  `dnv_tgt`. Two machines that report one host name, their nodes created
  with no `location`, are one location, which reaches this tier sooner: the
  new leg can then land on the machine of the group's surviving leg where
  distinct names would have offered the other machine (Disk nodes). The
  cntlrs of a pool, at its create and at a cntlr replacement, can share a
  machine the same way.
* **A host name does not always name a machine.** A node created with no
  `location` takes the host name its agent reports (Disk nodes). An agent
  in a container reports the container's name, and a machine renamed
  between two creates gives its disk nodes two names: the disk nodes of one
  machine then count as two locations, and allocation can give one group
  two legs on that machine, which a stop of the machine's DN-role
  `dnv_tgt` takes out at once (`dataplane.md` DP5). The other way round,
  machines that report one name, as machines made from one disk image
  often do, count as one location, and allocation keeps a group's legs off
  all of them but one while another location has room. A `location` never
  changes, so such a node is emptied, deleted and created again with a
  location of its own (Disk nodes).
* **The status read sees only what etcd and the primaries hold, and what
  the standbys reach.** It reads each pool's primary's report, and of each
  enabled standby with no health epoch only what it reaches (Clusters,
  GetClusterStatus), so a standby's or a side's own trouble shows only
  once the worker sets its health epoch; a worker that is gone shows only
  as a hint by the gateway's clock at the default vote interval, since the
  registry's epochs decide nothing (Worker registry); no record holds the
  time of a repair, a migration, a clone, a lost record or a refused grow,
  so their rows carry no age but a report row's; and a pool shows at most
  `MaxStatusRowPerSp` rows, with a count of the rest. Its bounds are per
  request (`gateway.md` GW20): a read holds at once the reports of up to
  `StatusFanOut` pools, their primaries' and the standbys' it calls, each
  as wide as a cntlr report at the limits, so reads that run at once add
  up, and a read loads every pool of its page as the sp worker's fan-out
  loads it, node records included (`dnv-worker.md` MD3).
* **Nothing limits recovery load across pools.** The reaction pass takes
  one action per pool per interval and holds nothing across pools
  (`dnv-worker.md` AR2): a dead disk node starts a repair, a copy of the
  regions that hold data through its pool's primary, in every group whose
  leg it held where the group keeps another healthy leg, and a dead
  controller node fails over every primary it held, each pool's at about
  the same time. A pool's
  fill rate (`fill_rate_mib_s`) caps the copies of that pool's mirrors, and
  nothing caps the sum over the pools that copy at once onto one disk node
  or through one controller node.
* **The agent node lock has head-of-line blocking.** A pending node write
  (`SyncupDn`/`SyncupCn`) blocks every new node-read acquisition behind the
  slowest in-flight object converge. A converge's calls to `dnv_tgt` are
  each bounded by its timeout (`dataplane.md` DP13), but a store's load
  runs to its end inside its converge, its bound growing with the store's
  metadata pages, so one slow load delays every other object's converge by
  as much, and while a node write that marks the node waits the agent
  starts no background read (`dnagent.md` SH30), so the observation of
  every object it holds ages meanwhile and can grow too old
  (`dnv-worker.md` HL7). A `SyncupDn` or `SyncupCn` that the worker
  re-sends at the revision the agent holds keeps no read of a side or a
  cntlr from ending (`dnagent.md` SH30). What bounds it: object locks keep
  steady-state concurrency, and a poll inside a converge stops within the
  call and hands its rest to a background waiter of its object, which
  holds no lock while it waits.
* **A store that does not load stays down.** A created slice whose base
  holds no valid store reads `RES_STATUS_ERROR` with
  `RES_REASON_STORE_LOAD_FAILED` on every primary that tries it, and no
  agent ever creates a store over it
  ([D21]), so the pool's volumes on that slice stay down while every
  failover and replacement meets it again, which only `dnv-worker.md` AR5's
  and AR7's second refusals bound; a disk node whose store does not load
  serves no side. Not built: an offline checker or a repair of a store's
  metadata.
* **The fabric is trusted.** dnv authenticates no user and no host beyond
  its NQN: gRPC is plaintext (`grpc.md`, Wiring), dnv's etcd client
  presents no client certificate and no username or password, so etcd must
  accept such clients and stay on a trusted network, and data-plane access
  control is the subsystems' host lists — a spoofable identifier: a leg
  subsystem admits the host NQN its fence names ([D27]), and a host-facing
  subsystem the hosts its records allow. dnv has no NVMe in-band
  authentication, no TLS and no host reservations; the layer above
  authenticates its users (System overview). Not built. The [D15]
  guarantee is that a host never reads, through a pool's volumes, bytes
  another pool wrote; it does not defend against an attacker on the back
  network ([D19]), nor against root on a node, which can read the old
  bytes of a recycled extent from the raw leg or disk. Deploy on an
  isolated, trusted fabric. The agents' gRPC ports are open the same way:
  whoever reaches one can send a syncup the agent accepts, since its gates
  check the revision, the term, the object, a few geometry values and the
  form of the NQNs, and nothing else (`dnagent.md` SH8, SH9), so such a
  caller can store a desired state that removes the node's sides or
  cntlrs, or fences a pool's legs to a host of its choosing. Hosts must
  reach the controller nodes' NVMe/TCP listeners and the cdc, and need
  nothing else; the disk nodes' NVMe/TCP listeners, the agents' gRPC
  ports, the gateway and etcd belong on a back network that hosts cannot
  route to, and a deployment keeps hosts off them by its network and its
  firewall alone ([D19]). Root on a host can claim any host NQN, so the
  host lists bind no one who holds a host; the promise does not cover
  that, so keeping tenants apart also needs hosts on which no tenant has
  root.
* **In a Kubernetes cluster every pod reaches dnv's ports unless the
  operator blocks it** (`csi.md`, Deployment): the trust in the network
  above is then trust in every pod of the cluster. The example network
  policy keeps the pods of each namespace that applies it off every address
  of the dnv machines but the API server's port where a dnv machine runs
  it, where the cluster's network software enforces egress policies
  (`csi.md` CSI20); a namespace without it, or a pod on its node's own
  network, still reaches them.
* **Durability rests on drives that keep no volatile write cache.** A
  volume reports no volatile write cache, so a host flushes nothing, and a
  write the volume acknowledges is durable only where every drive under
  its legs writes durably at its completion and writes a 4 KiB block whole
  (The write cache). The node check reads a drive's volatile write cache as
  the kernel or the drive's controller reports it and fails one, unless a
  flag passes it with a warning (`dnagent.md` CM5); a drive that reports
  wrongly, a cache switched to write through by hand, and the device under
  an `aio` disk's file are not seen. Nothing checks a drive's 4 KiB
  atomicity or its Write Zeroes, and the requirements on hosts are
  published and not checked: a drive outside the other requirements, one
  that reports no write cache while it keeps one, and a host outside its
  requirements are accepted silently (`scope.md`). Not built.
* **An unclean start compares every region that holds data.** A mirror
  keeps no durable record of the regions its writes in flight touch, so a
  start after a crash, every crash takeover's among them, has every region
  that holds data compared across the legs before its first read there,
  and the pool reads slower until the resync ends, which on a large pool
  takes hours (`dataplane/mirror/design/DESIGN.md`). Not built: a durable
  activity log in the mirror.
* **A leg's IO error takes the whole leg out, and a scrub repairs
  nothing.** The mirror fails a leg at a read or write error while another
  leg of its group is healthy, and puts
  nothing back in place, so one bad region of a leg leaves its group a copy
  short until the primary re-adds the leg, which copies the regions the leg
  missed, the failed one among them (`cnagent.md` CN43), and a leg whose
  errors go on costs a repair, a copy of the regions that hold data onto a
  new leg (Repair); a scrub
  counts and records the regions whose legs differ and changes none of them
  (The scrub). Not built: a repair in place of a read error, and a repair
  of what a scrub finds.
* **An unreadable block on a group's last healthy leg is held, never
  returned as a media error.** The mirror never fails its group's last
  healthy leg (`dataplane/mirror/design/DESIGN.md`), so a read error there
  goes up to the namespace's gate, which holds the namespace's IO on it;
  the agent's gate watch resumes that hold once per hold and a converge
  once per check round (`cnagent.md` CN65, Known limits), a read that
  fails again holds the gate again, and the gate's age cap on a held IO
  (`dataplane/gate/design/DESIGN.md`), or the hold's deadline where no
  converge resumes the hold first, fails it with a path status, which the
  host retries. No row names the block
  until a fill copies from that leg; the fill then stops at it, its row
  naming the region (`cnagent.md` CN43), so the group gets no second copy
  back while the block stays unreadable.
* **A transfer without `auto_suspend` exports a volume that can still
  change.** A transfer exports its origin's volume read-only to the hosts
  it admits (Transfers), and only `auto_suspend` parks the origin's
  namespace (Namespace suspend semantics); without it the origin keeps
  taking its hosts' writes while a clone copies it, and a cluster the copy
  has passed keeps the bytes it read. Nothing checks it: the operator
  gives `auto_suspend`, or transfers a volume no host writes.
* **A clone bitmap page sent again without its position is stored
  twice.** `AppendCloneBitmap` places a page only when the request names
  its position (Clones). Without it the page lands at the end, so a caller
  that lost the answer to a page that did commit, and sends it again,
  stores it twice, and a `stale revision` refusal invites that repeat,
  since the page's own commit raised the revision. Every later bit of that
  clone chunk then moves, so clusters the source wrote can read as never
  written and the copy skips them, with no error: the detached clone reads
  zeros there. dnvctl always sends the position, the offset or the start
  cluster (`dnvctl.md`, `clone` — `ctl/clone.go`), so only a caller of the
  API that leaves it out meets this.
* **Some inputs of a clone are taken as typed.** A clone maps every source
  bitmap page through the three layout numbers of its `CreateClone` and
  through the page's `src_slice_idx` and place (Clones). The gateway
  bounds each, and a page's `src_start_cluster` has the gateway work out
  its chunk and offset (AppendCloneBitmap). Nothing else checks them: the
  layout numbers, a page's `src_slice_idx` and `src_start_cluster`, which
  nothing ties to the bitmap read the page came from, and a page placed by
  `bm_idx` and `offset`. A wrong value within the bounds maps the bitmap
  onto the wrong clusters: a cluster the source wrote reads as never
  written, the copy skips it and the detached clone reads zeros there,
  with no error. Reason: a source of another cluster can sit in another
  etcd, and a page carries nothing of its read.
* **A clone whose source has another size than its volume is refused
  late.** `CreateClone`'s precondition asks that the source's size be the
  destination's (Clones). The gateway does not read the source's size and
  does not check it, so it accepts such a clone; the primary refuses it
  once the source's namespace is attached: an `ERROR` row on the clone
  (`RES_REASON_CLONE_REFUSED`), nothing copied, the volume built empty,
  until the clone is deleted with `force`. Reason: a source of another
  cluster can sit in another etcd, so its size is the operator's to give; a
  transfer of the same cluster could be read, and is not.
* **A clone deleted with force whose source vanishes before the detach can
  leave its volume unusable** (`cnagent.md`, Known limits; CN52). The clone
  then stays in deletion (`dnv-worker.md` CLD14) until the operator deletes
  the volume, which ends the wait (Thin devices).
* **QoS is not enforced** (Controller node, common): `CreateCluster`
  refuses a `qos_ratio` that is not all zero (Common validation), and the
  cn agent keeps the ratio its syncup carries and enforces nothing.
* **A forced start from older copies restores one group, not the pool.**
  Each group is a mirror of its own under its slice's store, and the
  slice's metadata group, which holds the store's metadata, is apart from
  its data groups, so a forced start leaves the pool's other groups as they
  are. After a data group starts from legs that left its mirror earlier,
  each cluster the store rewrote in that group since reads the legs' older
  bytes, and each cluster the store first allocated there since reads what
  the legs hold at that place, which the store never wrote there and which
  may be another pool's bytes ([D15]): the copy below the store then
  misses clusters the store has written. A metadata group started
  from an older copy gives the other mix inside the store, older metadata
  over data groups that kept their newer writes: a cluster allocated since
  reads as unallocated, zeros; a cluster freed and allocated again since
  reads what another volume wrote there later; and a volume created since
  is lost, which its row reports (`RES_REASON_VOLUME_LOST`). Neither mix of
  bytes reads as an error (Repair, Forced start).
* **A forced start whose primary is lost before it reports the start leaves
  no floor.** The group's forced term is written from the primary's report
  of its own made file (Repair, Forced start): when the node that ran the
  forced start loses the primary role before one report of it is read, no
  later primary reports the term, the group's `forced_term` stays below it
  and its mark behind the pool's term, so an ordinary start given only the
  legs that forced start left out is refused by no floor, and the kept
  legs, when they return, are re-added under the older lineage. The mark is
  carried by the next forced start of the pool or withdrawn
  (`dnv-worker.md`, Known limits).
* **A group whose forced start's legs are all away waits, though older
  legs are attached.** Every ordinary start passes the group's forced term
  as its floor (Repair, Forced start), so while every leg the last forced
  start kept is away, the mirror refuses a start from the legs that are
  there, the group's mirror row reads `PENDING` with
  `RES_REASON_BELOW_FORCED_TERM`, and the group, its pool with it, waits
  until such a leg returns or an operator forces a start again from the
  legs that are there, a new forced start with its own loss. Reason: a
  start from the left-out legs would serve the older lineage and later
  copy it over the forced start's legs.
* **A group whose other legs are lost during a started repair cannot be
  started from the repair's bad leg.** A forced-start mark may not name the
  bad leg of a STARTED repair (Repairs, ForceStartGroup), since the record
  cannot tell a whole replace from one whose new leg still fills, and a
  repair ends only under a running mirror; such a group waits for a leg
  that a mark may name to return.
* **A leg whose superblock cannot be read stays held with no way to
  confirm it.** The primary holds a leg whose re-add the mirror refuses as
  stale when it cannot read the leg's superblock, and lists it held with
  no record (Repair, The lineage hold), which the status read's row of the
  leg says. `ConfirmLegWipe` confirms only a named record, and the worker never repairs a held leg (`dnv-worker.md`
  AR8), so the group runs a copy short until the superblock reads again,
  in a later pass, or an operator moves the group off the leg with a repair
  or a migration (`CreateRepair`, `CreateMigration`). A known issue.
* **The lineage hold holds too many legs and too few.** The mirror copies a
  forced start's record into every later superblock it writes, those of
  legs it adds with a wipe included, so after any forced start of a group
  every later refused re-add of a leg of that group waits for a person's
  confirmation (Repair, The lineage hold). And a leg that another forced
  start wrote, back after the pool took a newer term in its absence,
  carries an older superblock than the mirror's own, so the mirror takes it
  back by a full compare, which overwrites that lineage's writes, and no
  one is asked; a leg refused for another reason is wiped without its
  superblock being read (`dataplane/open_questions.md`). A known issue.
* **A wipe can wipe an out member of the same mirror.** A replace or an add
  with a wipe overwrites a leg whose superblock says it is an out member of
  the same mirror, whose slot then stays out with no device for good; no
  data is lost, the slot being out, and the agents meet it only where they
  replace or add onto a leg of the group's own, which they never do: they
  re-add a member and replace onto a new side
  (`dataplane/open_questions.md`). A known issue.
* **A slice's metadata region does not grow.** A slice's store is created
  with a metadata region sized for `max_data_groups` data groups at the
  pool's `md_ratio` (Size → extents), and no call grows it: a grow adds
  data groups alone, and a slice takes no more than `max_data_groups` of
  them. So the volumes and snapshots of a slice have a ceiling, a few tens
  of snapshots of a volume the size of the pool at the defaults; the worker
  warns once the store's metadata pages in use pass `MdPagesWarnPct`
  (`RES_REASON_MD_PAGES_LOW`; `dnv-worker.md` AR6), and a snapshot or a
  volume past the ceiling fails its slice's create. Not built: a growth of
  the metadata region.
* **A pool can run out of space.** Auto-grow is best-effort — a grow can
  find no DN candidates, a slice at `max_data_groups` data groups takes no
  more (GrowSlice; `dnv-worker.md` AR6 and Known limits), and nothing
  reserves space ahead — so a pool's data space can run out before a grow
  lands. A write that needs a new cluster of a full store waits in its
  namespace's gate, with every IO of the namespace, for the pool's gate hold
  at most while the pool can still grow, and fails with Capacity Exceeded
  when the hold ends first (a Linux host sends it again up to five times, so
  a grow of up to about six gate holds is covered); where no slice can grow
  any more the write fails at once, and where a store is stuck while other
  slices can still grow (`cnagent.md` CN66) the first such write fails after
  about a second and the later ones at once. The clusters already allocated
  keep serving, and the store's row reads `RES_REASON_NO_SPACE`. A
  `low_water_mark_pct` above a hundred percent switches auto-grow off
  (Common validation). A grow also waits, and no later grow of the slice
  runs, while its new group is not ready (a disk node that does not report
  the new side ready): the worker takes the group back only when that disk
  node carries a health epoch
  (`dnv-worker.md` AR6), the status read lists the wait past
  `side_unhealthy` (Clusters), and an operator's `WithdrawGrow` takes it
  back.
* **A host discard frees store space only where it covers whole clusters.**
  A volume's lvol frees whole clusters only, and the stripe hands each slice
  its share of a discard, so a host discard frees a cluster on a slice only
  where its share there covers that whole cluster, which, with a stripe unit
  below the cluster, takes a host range of nearly the slice count times the
  cluster. A discard on a volume with a hidden snapshot below it, as a
  volume that has been snapshotted has, frees no cluster, since the snapshot
  keeps every cluster it shares, and the discarded range may go on reading
  its old bytes until the origin or the snapshot volume is deleted; and a
  discard of a cluster a clone has not copied yet is not remembered: the
  cluster reads the source's bytes once the copy reaches it (Clone metadata
  durability). A cluster the store frees is unmapped below it, and the
  mirror sends the unmap to its healthy and filling legs with no result it
  defines (`dataplane/mirror/design/DESIGN.md`), but a disk node's disk
  takes it only as a `pcie` drive with the command or an `aio` image file
  made with fallocate, never as a block device through the kernel
  (`dnagent.md` DN28), and a side's lvol is made and deleted clearing
  nothing (`dnagent.md` DN36): space freed in a pool
  can stay in use on a thin disk below it.
* **A snapshot's delete holds its volume's IO for the merge.** The delete
  of a snapshot whose hidden snapshot one volume's lvol still reads has
  the hidden snapshots' collection (`cnagent.md` CN48) delete that hidden
  snapshot, and the slice store fold its metadata into that lvol, one
  metadata write after another, with the lvol's IO frozen inside the store
  until the fold ends: no gate holds that IO and no deadline bounds the
  wait, which for a large volume is thousands of metadata writes through
  the mirror. A known issue.
* **Controller node budgets cap a cluster's group space.** Every cntlr of
  a pool, a standby as much as the primary, charges its controller node
  the full size of the groups of the pool's slices (Terminology and object
  model; Per-operation allocation), and only those. The budget is set once,
  at `CreateControllerNode`, from the `GetCnSize` reply (Size → extents;
  Controller nodes), and no call changes it, so the budgets, divided by
  the pools' cntlr counts, cap the group space of a cluster whatever its
  disks hold. A node whose agent states no budget takes the largest,
  `MaxCnCap`, so the cap binds a cluster whose operator set budgets, or one
  whose group space passes its controller nodes' count times `MaxCnCap`
  over the cntlr count. Only emptying, deleting and creating a node again
  gives it another budget. The capacity read names the budget when it is
  the limit a cluster reaches first (Clusters, GetClusterCapacity); an
  auto-grow refused for want of budget shows as the worker's `reaction
  skipped` record (`dnv-worker.md` AR6) and as a grow row of the status
  read (Clusters, GetClusterStatus), the pass going on to the reactions
  after it when its own check finds the shortfall (`dnv-worker.md` AR2),
  while an operator's `GrowSlice` is refused `RESOURCE_EXHAUSTED`
  (GrowSlice).
* **An object the record calls made is never made again by message.** A
  volume the record calls created whose lvol a slice store does not hold
  reads `RES_STATUS_ERROR` with `RES_REASON_VOLUME_LOST` on every converge,
  and a created slice whose base holds no valid store reads
  `RES_REASON_STORE_LOAD_FAILED`, since no agent creates over what may
  exist ([D21]); each is an operator-intervention event, next to the
  missing store checker above, and what it costs in failovers and
  replacements is `dnv-worker.md`, Known limits.
* **A restore takes a pool's term back.** A term is a revision ([D20]),
  and a restore takes the cluster's revisions back to the backup's, so the
  promotions after it write terms that promotions before it wrote, and
  terms below the ones a pool's term moved to after the backup. The
  restore's steps delete every agent's local files (etcd backup and
  restore), with them every kept term and fence record: the disk nodes take
  the restored fences as new, and each controller node, holding no term
  file, tears down the stack of each primary on it at the first syncup of
  its cntlr and loses that term's lease (`cnagent.md` CN35, CN57), so every
  pool whose primary held a stack serves again only after a failover or a
  re-promotion under a new term (`dnv-worker.md` AR5). The mirrors'
  superblocks keep the newer term, and a mirror refuses a start under a
  term below the newest on its legs
  (`dataplane/mirror/design/DESIGN.md`), so a pool whose term moved after
  the backup starts no group until a promotion of the pool commits at a
  revision past that term. The restore's steps raise no revision. The
  restore check (Controller nodes, CheckControllerNodeRestore) does not
  give such a pool MAY_BREAK when its primary is the same cntlr as at the
  backup, after a forced start, a new term in place or a failover there
  and back: `breakReasons` compares the primary flag of the agent's stored
  summary of the cntlr (`StoredCntlr`) with the restored record's, and the
  summary carries no term, so the pool reads OLDER. A known issue.
* **A crash takeover pauses the hosts' IO** (`dataplane.md`, Known
  limits; [D27]). A known issue.
* **A disk node that does not confirm its fence keeps its leg out.** The
  fence round waits for an answering side's confirmation for
  `FenceRoundIntervals` `cntlr_interval`s at most, and the new primary
  attaches only confirmed legs ([D27]): a group whose newest superblock
  calls such a leg healthy waits for it, and with it the pool, until its
  disk node confirms or an operator forces the start (Repair, Forced
  start).
* **A disk node that lost its local store takes a fence with no stored
  term**, and with it the fence of an older term (`dnagent.md`, Known
  limits).
* **A planned handover whose old primary answers but never reports its
  release, or the end of its FLIP, does not end** (`dnv-worker.md`, Known
  limits): its old cntlr keeps its phase, and with it its record, its
  request in HOLD and never FLIP, or in FLIP, until the release, or the
  FLIP's end, is reported or its agent stops answering; the worker ends a
  handover whose old primary does not answer only at a level where its
  reactions run, and while it reaches the agents.
* **A planned handover pauses the hosts that follow the discovery log.**
  The disable that starts it takes the old primary out of the discovery
  records at once (Cntlrs, UpdateCntlrEnabled; [D18]), while the old
  primary's release in HOLD keeps its listener optimized and queues its
  hosts' IO (Planned handover). A host that follows the log drops that
  path soon after, nvme-stas once its collection of the log's changes ends
  (`dnv-worker.md` RW22) and a node of the Kubernetes driver once it holds
  a path to a listed cntlr that shows the volume's namespace (`csi.md`
  CSI15), and its other paths, to standbys, read inaccessible until the
  new primary serves: for the worker's next pass over the pool, the
  release, the fence round and the new primary's build. A host that holds
  its IO while no path serves waits that long, and one whose kernel fails
  IO while no path serves fails it (`scope.md` entry "A host whose kernel
  fails IO while no path serves can fail IO at a takeover"). A known issue.
* **A planned handover whose old primary releases slowly waits the lease
  and compares the legs** (`dnv-worker.md`, Known limits). Accepted: the
  wait for the release ends before the old gates' deadline (`dnv-worker.md`
  RW22), so that the fence round and the promotion fit inside it when the
  round ends promptly; a round that runs to its bound can outlast it, and
  the gates then fail the queued IO with a path status, which the hosts
  retry on the new primary (`dnv-worker.md` RW24).
* **A host whose only path leads to a deposed primary waits.** Once the old
  primary's lease ends, its gates fail every IO with a path status
  ([D27]), so a host whose only path leads there — a pool of one cntlr, or
  a host that follows no discovery log or keeps a stale view (below) —
  waits until it holds a path to the new primary, or, in a pool with no
  other candidate, until the same cntlr serves again under the new term
  the worker gives it (Failover, The fence watch).
* **A path status under an optimized listener makes hosts retry in a
  loop** (`dataplane/gate/design/DESIGN.md`). A gate that fails IO with a
  path status while its listener reads optimized makes a host send the IO
  again at once, in a loop, for as long as it lasts: the longest case is a
  takeover whose old primary still answers, from its lease's end until the
  new primary is optimized. It costs processor time on the host and on the
  old primary, and no error.
* **A host's reset during a hold costs every host of the namespace a
  retry** (`dataplane/gate/design/DESIGN.md`). A host that resets or
  disconnects its controller during a hold makes the target reset the gate
  after ten seconds, and the held IO of every host of the namespace then
  completes aborted, which a host tries again in place and counts against
  its retry limit.
* **A stale discovery view keeps a withdrawn path.** A cdc twin that has
  lost etcd keeps serving its last known records (dnv-cdc; `cdc.md` DS10),
  a failed-over primary's address among them. So does a twin whose watch
  etcd stops serving while etcd still answers (`cdc.md` DS10).
  nvme-stas keeps a path for as long as any discovery controller it reads
  still lists it, and a host holds discovery connections to every cdc
  endpoint (`cdc.md` DS2). A host running nvme-stas whose discovery
  connections include such a twin keeps the old primary's path past the
  fence (Failover). A twin that reaches etcd again catches up by itself
  (`cdc.md` DS10), and so does one whose watch etcd stopped serving, at its
  next full read, within `DefaultCdcFullReadInterval` seconds (`cdc.md`
  WV7).
  A stop of the twin is no way out: a node of the Kubernetes driver holds
  every drop while a cdc of its list cannot be read (`csi.md` CSI15), and
  nvme-stas hosts keep the device of every subsystem they use while every
  cdc is killed, down for a few seconds and started again (the cdc suite's
  ha case: `cdc.md`, Integration test plan), so a stop does not make
  nvme-stas drop a path at once; how long it keeps the log of a discovery
  controller it cannot reach is not known. The operator's steps are
  `operations.md`, A host that keeps a withdrawn path.
* **An nvme-stas host drops every path stacd made when stafd stays
  away.** stacd reads a stafd it cannot reach as an empty discovery log,
  and its start, or its next reconfiguration — the pass in which it
  matches its connections to the logs, which a reload, a discovery
  controller stafd reports removed, a log-page change, a connection audit
  where its disconnect scope enables one, or one of its soak timers
  starts — disconnects every connection it made from discovery and keeps
  only those its own configuration names, which
  "disconnect-scope=only-stas-connections", the tutorial's setting, makes
  a real disconnect. stafd going away starts no reconfiguration by itself
  and only lengthens stacd's settle time, and stafd's return starts one
  after that longer settle, so a quick stafd restart is survived unless a
  reload, such an audit or a soak timer already running brings a
  reconfiguration meanwhile, or stacd starts while stafd is down; stacd's
  own stop keeps its connections, so stopping stacd before stafd is the
  safe order (`operations.md`, Restart nvme-stas). Read in the nvme-stas
  2.3.1 source.
* **A path that nothing following the discovery log manages is never
  dropped.** A path connected by hand on a host that runs no nvme-stas or
  equivalent, or a controller named in nvme-stas's own configuration
  rather than discovered, stays when the records withdraw its cntlr, so
  that host keeps a failed-over primary's path past the fence (Host view,
  Failover), until the operator drops it (`operations.md`, A host that
  keeps a withdrawn path).
* **A host that still holds a lost cntlr's path can refuse the path of its
  replacement.** A cntlr replacement keeps the lost cntlr's cntlid slot
  (`dnv-worker.md` AR7; cntlid slots), and the replacement's controller
  node can give the host's connect the CNTLID the host's controller to the
  lost cntlr holds. The host's kernel refuses a controller whose CNTLID
  another controller of the subsystem holds unless that one is being
  deleted, and a controller to a node that is gone keeps reconnecting
  until its loss timeout. So the host gets no path to the replacement
  until it drops the lost path. A host that follows the discovery log drops
  it once the records withdraw the lost cntlr (Host view). A node of the
  Kubernetes driver drops it only once it holds a listed cntlr's path that
  shows the volume's namespace (`csi.md` CSI15), and the replacement's path
  cannot be that one, so a node that holds no other such path, as on a pool
  of one cntlr, whose replacement no failover precedes (`dnv-worker.md`
  AR7), keeps the lost path, which its connect lets reconnect for ever
  (`csi.md` CSI14): the volume's IO waits with no error until that path
  ends, by a reconnect refused with DNR or the operator's `nvme
  disconnect -d` of that controller, and the mount does not survive that
  end (A mount does not survive the loss of its last path, below). The way
  out is the operator's: that disconnect on the node, after which a later
  pass of the follower connects the replacement, and then a new mount of
  the new device, which the old mount does not follow (`csi.md` CSI14;
  `operations.md`, A one-cntlr Kubernetes volume after a cntlr
  replacement). A path connected by hand stays (above).
* **A Kubernetes node's cdc list that leaves out a cdc drops the paths of
  that cdc's volumes** (`csi.md` CSI15). The node plugin follows the cdcs of
  its own configuration alone, so a list that leaves out every cdc of a
  range that serves volumes staged on the node reads, once the listed cdcs
  answer, as a detach of each of those volumes: the plugin drops their
  paths, and their mounts do not survive it (A mount does not survive the
  loss of its last path, below). A listed cdc whose range narrows does the
  same to the volumes that leave its range while a node's list names no cdc
  that took them. The list names a cdc of every range, and a change of it
  takes a restart of both plugins, so a change of the cdcs starts the new
  cdcs with their ranges while the old ones still serve every volume,
  writes the list of every cdc that still serves after the change, the new
  ones and the old ones that stay, restarts the plugins, and only then
  narrows an old cdc's range or stops it (`operations.md`, Change the cdc
  addresses of the Kubernetes driver). The list leaves out each cdc the
  change stops: a listed cdc that cannot be reached holds every path drop
  on the node, a failed-over primary's among them.
* **A kernel wait on a cntlr or a cdc that does not answer stalls every
  stage on a Kubernetes node.** The node plugin runs its connects, its
  discovery connects and log reads, and the last unstage's drop of the
  discovery connections one at a time (`csi.md` CSI14, CSI15). The command
  bound of its connects and reads ends a TCP connect and the wait for a
  connection's first message, and no wait the kernel holds whatever the
  signal: a Connect command to a cntlr or a cdc that takes the TCP
  connection and does not answer, a discovery log read on a persistent
  discovery connection whose cdc keeps the connection and does not answer,
  and the delete of a connection to such a cdc. Each holds every stage and
  every pass of the node for up to the kernel's admin timeout, a log read
  until the error recovery of its connection ends it, once the
  connection's keep-alive fails or, while the cdc still answers the
  keep-alives, once the read's admin timeout passes; the distribution
  kernel of the test machines starts that recovery half a keep-alive period late,
  where the kernel's own source starts it at once, so such a wait comes to
  about a minute or a little more. So a cdc twin whose machine stops
  without closing its connections costs every node one such wait, besides
  holding the drops while it is away, and a cntlr or a cdc process that
  answers keep-alives and nothing else costs it once per pass.
* **A mount does not survive the loss of its last path.** The node
  plugin's connect never gives up reconnecting, so its mount survives an
  outage of every path, the kernel holding its IO and reconnecting onto the
  same device, and the plugin keeps a path the cdc withdrew until a listed
  cntlr's path shows the volume's namespace, or until the cdcs list no
  cntlr for the subsystem, as after a detach or the disable of a pool's
  only cntlr (`csi.md` CSI14, CSI15). A cntlr replacement on a pool of one
  cntlr keeps the mount only while the old path lasts that long, and only
  where the replacement's controller node gives the host a CNTLID other
  than the one the old path holds, without which the replacement's path
  never joins (A host that still holds a lost cntlr's path can refuse the
  path of its replacement, above). A host whose connect sets no
  controller-loss limit, nvme-stas's among them, keeps the kernel's
  default, past which the kernel deletes the controller. And a refusal
  with DNR ends a path's reconnects for good on any host. Once the last
  controller is gone, a later connect makes a new namespace device, which
  the mount does not follow. The way out is `csi.md` CSI14's. For a
  filesystem volume the operator stops the volume's pods on the node and
  starts them again once the kubelet's unstage has unmounted the dead
  mount: a new pod's publish binds the standing mount with no read of the
  device under it, and a stage over that mount takes it as it is (`csi.md`
  CSI17). For a block volume a new pod gets the new device (`operations.md`,
  A Kubernetes mount that lost its last path). A host of any other kind
  mounts the new device again by hand.
* **A volume none of whose cntlrs comes back waits for ever on a
  Kubernetes node.** The node plugin's connect never gives up, so the
  kernel never deletes the volume's controllers and IO to the volume
  waits, with no error, while no cntlr answers. A pod blocked in such IO
  cannot be killed and stays terminating, so the kubelet never unstages
  the volume. The way out is the operator's: `nvme disconnect -n` of the
  volume's subsystem NQN on the node fails the waiting IO, after which the
  pod stops and the unstage runs (`csi.md` CSI14; `operations.md`, A
  Kubernetes mount that lost its last path).
* **A fault only a host sees never fails over.** Reactions read the agents'
  reports and the stored records, never a host (Automatic reactions;
  `dnv-worker.md` AR1), so a primary whose agent answers the worker while
  hosts cannot reach its `nvme_tr_conf` address, or its controller node's
  data interface, stays the primary and stays listed in the discovery
  records ([D18]); the host's IO queues while a standby's path is left, and
  otherwise fails at the kernel's reconnect limit on a host whose connect
  sets none, or waits with no error on a node of the Kubernetes driver,
  whose connect never gives up (`csi.md` CSI14). The way out is the
  operator's: disabling the primary starts a planned handover where an
  enabled standby with a zero health epoch exists (`dnv-worker.md` AR5;
  [D25]). Since that rule takes, of those it does not pass over, one
  whatever the hosts see, and a standby's disable starts no failover, the
  operator first disables each such standby that a host using the pool
  cannot reach, and disables the primary only while such a standby that
  every such host reaches is left; the operator enables each disabled
  cntlr again once every such host reaches it, since a disabled cntlr is
  never a candidate and an enabled one is. With no such standby a disable
  starts no failover and takes the primary out of the discovery records
  (Cntlrs), so a host that follows the log drops its last path. So where
  none that every such host reaches is left, the operator disables nothing
  more and enables again each standby it disabled (`csi.md`, The node
  plugin; `operations.md`, A fault only a host sees).
* **Many pools built at once age the disk nodes' side reports.** A disk
  node that builds the sides of many new pools at once answers the check
  rounds of the sides it has built with observations that can grow too old
  (`dnv-worker.md` HL7): each new side brings a `SyncupDn` newer than the
  DN's held request, which marks the node, cancels every read and waits for
  the node write lock behind the side converges in flight, so no side's
  read starts while one stands (`dnagent.md` SH30). A side whose rounds
  miss sets its health epoch. It starts no reaction while the side
  threshold, which leg repair counts from that epoch (`dnv-worker.md` AR8),
  is longer than such a build's stretch, as the default is by far; a side
  threshold set shorter would repair healthy legs while pools build. A
  Kubernetes cluster makes this shape when it creates many volumes at once
  (`csi.md`, Known limits).
* **A fault of a clone's source does not itself move the role**
  (`dnv-worker.md`, Known limits): the clone's source row
  (`clone_id_to_source`) reads `RES_STATUS_MISSING` with
  `RES_REASON_SOURCE_FAULT`, which sets no health epoch, so through that
  row neither a fault at the source nor one in the primary's own path to it
  fails the primary over or replaces it while the copy waits. While the
  source cannot be reached, a read of a cluster not copied yet fails with a
  path status once the gate's hold ends (Clone metadata durability), and a
  store loaded meanwhile opens the clone with no source, which serves
  nothing until the source is back. A clone whose copy the current primary
  has reported detached is latched by the worker's next pass that reads the
  report and passes the pass's gates (`dnv-worker.md` CLD13), and its
  drain takes the record that names the source away (`dnv-worker.md`
  CLD14). What is left is a copy no
  such pass read detached — the role moved or the CN restarted before it,
  or a gate of the pass held it — whose new build needs the source again.
* **Read-only reaches a CN only with its converge.** A CN that has not yet
  converged to a revision carrying `SP_LEVEL_READONLY` keeps serving
  writes until it syncs; there is no DN-side enforcement point that could
  close the gap ([D11], SpLevel).
* **Worker membership tolerates, but does not repair, a partitioned
  observer** ([D17]; `dnv-worker.md`, Known limits).
* **Undriven windows are part of the membership design** (`dnv-worker.md`,
  Known limits): revision keys are durable, so convergence is delayed, not
  skipped.
* **An operator's open repair keeps the worker from repairing its group**
  (`dnv-worker.md`, Known limits).
* **An operator's repair takes only a leg with a health epoch.**
  `CreateRepair` refuses a bad leg whose `err_epoch` is zero, in the
  gateway's planning read and in its deciding STM (Repairs), and reads no
  report: the epoch is the sp worker's, written from the primary's report
  of the leg (`dnv-worker.md` HL2). A leg the primary
  already reports failed is therefore repaired by hand only once the
  worker has written its epoch; until then a migration moves it, which
  fills the new leg from the group's healthy legs as a repair does
  (Migrations). Accepted.
* **A new leg the primary never reports keeps its repair CREATED**
  (`dnv-worker.md`, Known limits).
* **A copy that never ends, or never starts, keeps its repair, or its
  migration, open**, as a replace whose data bitmap is never answered
  does, or one whose new leg the primary's wipe guard keeps out
  (`cnagent.md` and `dnv-worker.md`, Known limits): no clock bounds a
  replace, and an operator's cancel ends it, with force when the group's
  mirror does not run (Migrations).
* **A forced cancel of a migration frees its new leg with no word from the
  mirror.** `CancelMigration` with `force` ends a migration that copies
  when the pool has no primary, when the primary gives no reading, or when
  the primary's report at or past the pool's revision shows the group's
  mirror not running (Migrations); it reads the mirror's state, never its
  superblocks. When the copy had ended before the mirror stopped, the
  newest superblock calls the freed leg healthy, and it held every write
  since: a start from the group's other legs then refuses, the healthy leg
  missing, and the group starts only by a forced start that leaves the
  freed leg out (override `OLDER_LEG`), which is where the writes since
  are lost (Migration; Repairs, ForceStartGroup). No path starts such a
  group without that forced start, whose dry run names the leg left out,
  and the cancel's reply states the risk. Accepted: the forced cancel is
  the one way out of a migration whose mirror cannot run while the pool is
  kept.
* **A reaction pass reads the pool from etcd every interval**
  (`dnv-worker.md`, Known limits).
* **A slow leg reads healthy.** The mirror fails a leg whose IO goes
  unanswered past the pool's leg deadline (`dataplane.md` DP23), and
  nothing measures a leg's speed below it, so a leg that answers slowly
  slows its group's writes and reads healthy (The scrub). A leg with
  little or no IO is the exception: its contact, the send of its newest IO
  that succeeded, then comes from the lease poll's probes, which go out
  one at a time once the contact is a quarter lease old, so when every
  probe takes about half the lease or more, at a pool's default timers
  close to the deadline, a lease poll can find the contact a lease old
  before the next probe answers. That poll then fails the leg
  (`LEG_FAIL_REASON_LEASE`) while another healthy leg is left, and, when
  it is the last, loses the pool's lease, so the primary is deposed
  (`dataplane/mirror/docs/DESIGN_ISSUES.md` issue 21; `dataplane.md`,
  Known limits).
* **A node deleted with `force` keeps the leftovers.** A forced
  `DeleteDiskNode` or `DeleteControllerNode` asks no agent, and the stop of
  a deleted node's revision worker sends no last syncup (`dnv-worker.md`
  SW3), so the node's `dnv_tgt` keeps every object its agent's last sweep
  had not removed, and its agent rebuilds what its stored request names at
  every start until the node's files of the store are deleted (Disk
  nodes); the operator stops the agent, removes the node's objects by hand
  and deletes the node's files of the store, which other nodes' agents may
  share (`operations.md`, Leftovers on a node). A delete without `force`
  proves the node clean from its agent's latest observation (Disk nodes).
  The deleted node's request stays in the agent's local store either way,
  and is converged at every start until the node's files of the store are
  deleted.
* **A downgrade can lose data** (Upgrade in lockstep): no build replaces a
  newer one, yet nothing checks a build between the Go programs, so an
  older build started over what a newer one wrote runs. It ignores the
  fields the newer build added, and keeps them unchanged in a record it
  rewrites, so a rule a field of the newer build carries is lost.
* **What one machine cannot show is not run.** The system suites run on
  one lane machine, its nodes processes on it (`e2e_integtest.md`), so no
  run shows several machines on a real network, a power cut, a machine's
  reboot, for which killing every process of a node stands in, a host of
  the newest kernel series, soak runs, or Kubernetes on several machines.
  The `pcie` disk kind runs in unit tests alone: no run drives an NVMe
  drive through SPDK's own driver. Not run.
* **What dnv does not have.** An offline checker of a store, interrupt mode
  for a disk node's `dnv_tgt`, a zero-on-allocate of its own for each
  store, a metrics endpoint, authentication of users and hosts, host
  reservations, pools CSI volumes share, and several active cntlrs of one
  volume. Not built.
