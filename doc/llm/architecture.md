# architecture.md — dnv design

This document owns the design of dnv as a whole: the system overview, the
object model, the data-plane device stacks, naming, the etcd data model,
allocation, common validation, the `service Gateway` API contract, the
agent contract both roles share, the worker contract, the procedures that
span components, the recorded design decisions [D1] to [D19] and the
known limits. It leans on the component documents for how
each component carries its part out — `gateway.md` for the gateway,
`dnv-worker.md` for the workers with `model` and `etcdutil`, `dnagent.md`
and `cnagent.md` for the agent and its two roles, `cdc.md` for discovery
and `dnvctl.md` for the CLI —, on `log.md`, `grpc.md` and `osclient.md` for
logging, the interceptors and OS access, on `layout.md` and
`dependencies.md` for packages and modules, on `pb/schema.proto` for every
message, and on `glossary.md` for the vocabulary.

## System overview

dnv is a distributed block-storage system. It aggregates the raw disks of
many **disk nodes (DN)** into **storage pools (SP)**, runs the volume logic
(thin provisioning, striping, redundancy, snapshots, cloning, live
migration) on **controller nodes (CN)**, and exports virtual volumes to
**hosts** over **NVMe-oF** with native NVMe multipath and ANA. The control
plane keeps all desired state in **etcd**; stateless control-plane
processes (gateway, workers, cdc) and per-node agents converge the data
plane to that desired state. See fig. `070Cluster`.

dnv can be the data plane of a multi-tenant block storage system, for
example behind Kubernetes or OpenStack Cinder. It knows no tenants and
authenticates no user: the layer above authenticates its users and decides
which storage pools, subsystems and hosts serve each of them. What dnv
promises that layer, and the caller's steps that can break the promise,
are `scope.md`'s: the data of one storage pool is never readable from
another storage pool, unless that layer exports it there itself, for
example with a transfer (Transfers). The extents a pool frees can go to the
sides of any other pool with the bytes they hold, and dm-thin keeps those
bytes from every host ([D15]): a host reads a pool only through its thin
devices, a thin device reads a block it has not provisioned as zeros, and
dnv's thin pools write a block whole before a host can read any of it. The
promise is about what a host can read, not about the network or the nodes:
the fabric under dnv and the root user of every node are trusted (Known
limits).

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
                          ▲            ▲                            ▲
                          └── SyncupCn/SyncupCntlr        SyncupDn/SyncupSide
                              + CheckCn/CheckCntlr        + CheckDn/CheckSide
                                   │                                │
              dnv-gateway ──▶ etcd ◀── dnv-worker (roles dn,cn,sp) ─┘
                                   ▲
                              dnv-cdc (discovery)
```

The processes all bind flags, a config file and environment variables
through viper (Components: invocation reference):

* `dnv-gateway` serves the `Gateway` gRPC service to users and CLIs. It
  reads and writes etcd, and calls agents only for `GetDnSize` and
  `GetCnSize`, the `Get*Info` behind its `Inspect*` RPCs, behind the
  `force` false proof of `DeleteDiskNode` and `DeleteControllerNode` that
  the node is clean (Disk nodes, Controller nodes), behind the
  `force` false hydration checks of `DeleteClone` and `FinishMigration`
  (Clones, Migrations), behind `ForceStartGroup`'s check that the
  group's array does not run (Repairs) and behind `GetThinDeviceBitmap`'s
  check that the volume's namespaces are parked, `GetThinDeviceBm` for
  that read (Bitmap reads), `GetCntlrInfo` and `InspectGrp` behind
  `InspectGroup`, `GetCntlrInfo` behind `CreateRepair`'s read of the
  bad leg's row (Repairs), `GetCntlrInfo` of each pool's primary and of
  each enabled standby with no health epoch, and `GetSideInfo` of a
  migration's destination behind `GetClusterStatus`
  (Clusters), and `GetCnStore` behind `CheckControllerNodeRestore`, the
  restore check (Controller nodes). The worker never calls `Get*Info`: it
  watches through
  `Check*` (Check streams, dn / cn roles). `gateway.md` owns it.
* `dnv-worker` is one binary with the roles `dn`, `cn` and `sp`, any subset
  per instance. It watches the revision keys in etcd, shards the work by
  shard code, drives agents through the unary `SyncupDn`, `SyncupSide`,
  `SyncupCn`, `SyncupCntlr`, `PushCloneBitmap` and `PushMigrBitmap`
  (Bitmap push protocol) and `GetLegBm` for a migration's bitmap
  (`dnv-worker.md` BM7), and watches them through the `CheckDn`,
  `CheckSide`, `CheckCn` and `CheckCntlr` streams (Check streams). It also
  performs health checking and the automatic reactions — primary election,
  replacements, thin-pool auto-grow, leg repair (Automatic reactions).
  `dnv-worker.md` owns it.
* `dnv-agent dn` and `dnv-agent cn` run on every DN and CN and serve
  `DiskNodeAgent` and `ControllerNodeAgent`. The agent owns the local
  device-mapper, mdadm and nvmet state — on a DN also the [D13] on-disk
  extent metadata; dnv uses no LVM anywhere ([D13], [D14]) — and persists
  the last accepted request per object, and every received bitmap chunk, as
  protobuf files in its local store (Common agent rules, Bitmap push
  protocol, Agent local-store paths). `dnagent.md` and `cnagent.md` own it.
* `dnv-cdc` is the NVMe-oF Central Discovery Controller: it watches the
  `cdc` keys and serves discovery and AENs to hosts (dnv-cdc). `cdc.md`
  owns it.
* `dnvctl` is the CLI over the `Gateway` service, owned by `dnvctl.md`.

## Terminology and object model

Every numeric id is a uint64, rendered with `IdKeyFmt` in keys and device
names unless stated otherwise. The shard code and the thin-device `dev_id`
and `ori_id` (with their `SpConf.next_dev_id` counter) are uint32: the
shard code is a key field of `DnRev`, `CnRev`, `SpRev` and `CdcEntry`,
rendered with `ShardCodeFmt` (Key grammar, Key table), while `dev_id` and
`ori_id` are rendered into no key or device name. `block_size` unqualified
always means the SP's `DmPoolConf.data_block_size`.

* **cluster** — The namespace for everything else. Identified by
  `cluster_name`; `cluster_id` is the fnv64a hash of `cluster_name` followed
  by `creation_epoch` (cluster_id derivation), where `creation_epoch` is
  stamped once at `CreateCluster`. Deleting and recreating a cluster under
  the same name therefore yields a **different** `cluster_id`. One etcd
  installation can host many clusters.
* **DN, disk node** — A machine contributing one raw block device
  (`--disk`). The device carries the [D13] dnv disk format; capacity is
  handed out as **extents** from its data area.
* **CN, controller node** — A machine running the volume logic. It
  contributes no persistent storage and holds no clone's metadata — a
  clone's dm-clone keeps it on the clone's clone meta group, on DNs — but
  has a capacity budget in extents. Every cntlr of a pool, a standby as
  much as the primary, charges its CN the pool's whole group size, so the
  CNs' budgets divided by a pool's cntlr count bound the group space a
  cluster can hold, whatever its disks hold; a CN whose agent states no
  budget gets the largest, `MaxCnCap` (Size → extents), and the capacity
  read names the budget when it is the limit a cluster reaches first
  (Clusters, GetClusterCapacity).
* **extent** — The allocation unit for both DN space and CN budget, of
  `ClusterConf.dn_bin_conf.extent_size` bytes (default
  `DefaultDnExtSize`). Counts are always rounded **down**.
* **SP, storage pool** — The unit of volume service. It owns cntlrs, slices,
  thin devices, subsystems, clones, transfers, migrations, repairs and
  retired legs, and is identified by `sp_name` (user visible) and `sp_id`
  (internal, used in device names and keys; reverse lookup through
  `sp_id_to_name`).
* **cntlr** — One SP instance on one CN. Exactly one cntlr of an SP is
  **primary**: it runs the full device stack and serves IO. The others are
  **standby**: they keep the leg connections, export dm-error and are ANA
  inaccessible. `cntlr_cnt` runs from `MinCntlrCntPerSp` to
  `MaxCntlrCntPerSp`, default `DefaultCntlrCntPerSp`. Figs
  `020ControllerNode`, `030PrimaryCntlr` and `050StandbyCntlr` (Controller
  node, common; Primary cntlr; Standby cntlr).
* **slice** — A vertical shard of an SP. Each slice is one dm thin-pool on
  the primary, and thin devices are striped (raid0) across all slices.
  `slice_cnt` runs from one to `MaxSliceCntPerSp` and is fixed at SP
  creation. Fig. `040Slice` (Primary cntlr).
* **group** — A unit of pool space on DNs, made of legs. A slice's
  groups feed its pool: each slice has at least one **meta group**, which
  backs the thin-pool metadata device, and at least one **data group**,
  which backs the thin-pool data device; `GrowSlice` appends groups to a
  slice. A clone's clone meta group (below) is a group of the clone and of
  no slice. A group is either a single leg (`RedundNone`) or the legs of
  an md-raid1 (`RedundMdRaid1`), which the primary assembles (Primary
  cntlr). Every leg of a group reserves a small
  **meta region** at its start — md superblock, write-intent bitmap and
  health block (Group on-leg layout: meta region, data region, health
  block); the remaining **data region** is what a slice's group gives the
  pool.
* **leg** — One replica of a group, listed in the group's `leg_list`,
  backed by exactly one **side** normally and by two sides while that leg
  is being migrated. A leg of an md-raid1 group is replaced by a repair,
  and the leg a finished repair replaced is kept as a retired leg (both
  below).
* **side** — The DN-resident part of a leg, charged to its DN in extents:
  one side device `DnSideName` (a dm-linear over the side's [D13] extent
  runs) plus, per cntlr, a dm-error, a dm-linear and an nvmet subsystem
  exported to that cntlr's CN. Figs `000DiskNode` and `010Side` (Disk
  node).
* **thin device (td)** — A user volume: one dm-thin volume per slice plus
  one raid0 (dm striped) across the per-slice thin volumes on the primary.
  Snapshots are thin devices with `ori_id` set. `created` marks a td whose
  thin volume the primary has reported `OK` in every slice (sp role), and
  `torn` a snapshot whose slices the cn agent saw taken at two different
  moments, set at most once and never cleared; only a created td can be
  snapshotted, and an origin cannot be
  deleted while a snapshot of it is uncreated (Thin devices).
* **subsystem (ss), namespace (ns)** — The host-facing NVMe-oF objects. A
  namespace binds an `ns_idx` (NSID) of a subsystem to a thin device. Fig.
  `060VirtualVolume` (Host view).
* **clone** — A pull-copy of an external NVMe-oF namespace into a local
  thin device through dm-clone, on the primary cntlr. Fig. `090Clone`
  (Clones).
* **clone meta group** — The one group a clone owns (`Clone.meta_grp`),
  `CloneMetaGrpExtCnt` extents per side, which `CreateClone` requires to
  have room for the clone's dm-clone metadata (Clones): one leg or the legs
  of an md-raid1, as the pool's redundancy gives a group.
  Its sides are sides of the pool, charged to their DNs and pointed at from
  their `DnConf`, and its group, leg and side ids come from
  `SpConf.next_id` with every other id of the pool. It belongs to no slice:
  the model's operations on it are functions of their own, which take the
  clone's name and `clone_id` (`dnv-worker.md` MD6), the gateway finds it
  by its ids among the pool's clones when no slice holds them, and no
  cntlr's footprint counts it. Reason: a footprint
  stands for the pool space a cntlr's CN may serve to hosts, the workload it
  will carry, and the group's extents are room for a copy's dm-clone
  metadata, which is no part of that space. The sp worker drives its sides
  as it drives a slice's — their requests, which carry the group's length
  to zero (Side provisioning protocol) and the cntlrs a failover's fence
  reads, their check rounds and health epochs, and their `provisioned`
  flip — so each DN's agent builds, zeroes and exports its side like any
  side (`dnv-worker.md` RW14, RW15, RW18, HL2), and leg repair runs over
  its legs as over a slice's group's (`dnv-worker.md` AR8). A repair
  takes it as it takes a slice's group (Repairs).
  The cn agent, whose cntlr request carries the clone with its group,
  builds it as it builds a slice's group: every cntlr connects and wraps
  its legs, its repair's new leg included, and the primary
  assembles its md array,
  under md names of its own (md names), or builds its group device, so the
  primary reports the group's row and a row per leg, by which the worker
  judges its legs (`cnagent.md` CN10, CN12, CN28). The group's device is
  the metadata device of the clone's dm-clone, so a new primary or a
  rebooted CN creates the dm-clone again over the metadata the group
  holds, and the copy goes on from where it was (`cnagent.md` CN18; Clone
  metadata durability); the primary builds the clone only once every side
  of the group's `leg_list` is provisioned ([D15]). The clone drain's last
  transaction gives its sides back with the clone, the sides of its
  repair's new leg and of its retired legs included (`dnv-worker.md`
  CLD9).
* **transfer (xfer)** — The source-side counterpart of a clone: it exports
  a local namespace's raid0 over a dedicated subsystem so that another SP,
  possibly of another cluster, can clone from it. Fig. `100Transfer`
  (Transfers). Clone plus transfer is the cross-SP live migration of a
  volume (Transfer + clone = cross-SP live migration).
* **migration (migr)** — The side-level live move of one leg's data from
  one DN to another through dm-clone on the destination DN. Fig.
  `080Migration` (Migration).
* **repair** — The replacement of one leg of an md-raid1 group, its **bad
  leg**, by a **new leg** that the primary adds to the group's running
  array: a `Repair` record of its own, named by `rep_name`, that carries
  the new leg, a full `Leg` with its side, until `FinishRepair` puts the
  new leg in the bad leg's place. The bad leg stays in the group's
  `leg_list` until then. A group has at most one repair, which its
  `rep_name` names, and a repair has one bad leg and one new leg. Its
  stage, `rep_stage`, moves from CREATED to STARTED or to ABORTED
  (Repair); the move to ABORTED marks the bad leg for a whole copy when md
  did not hold it in sync and may have held a new leg of the repair
  (`Leg.recopy_revision`; `dnv-worker.md` AR11). It records the parent of its group, the slice by `slice_id`
  or the clone by `clone_name`, exactly one of the two, which stays true
  for its life because a group never moves to another parent (Repairs).
  A repair whose `rep_name` starts with the reserved prefix is the sp
  worker's repair; any other is an operator's repair (Common validation,
  Repairs).
* **retired leg** — The leg a finished repair replaced: a `RetiredLeg`
  record under the leg's own id, out of the group's `leg_list` and listed
  in the group's `retired_leg_id_list` and the pool's. Its side stays on
  its DN with its extents and the data as it was when the leg left the
  array — a whole copy only where the leg was in sync when it left, with
  no copy onto it pending (Known limits) — save what md wrote on it while
  it was the new leg of a repair that was then cancelled, which its
  `partial` mark records when the worker saw md hold it, and a forced
  start's zero of its
  superblock, when that forced start kept it and the leg left before md
  added it (Repair; Known limits); its `retired_epoch` is the
  time of the finish. It is no leg of the group: no cntlr connects it and
  no migration moves it. A later operator's repair of the same group may
  take it back as its new leg; the retire timer, `DeleteRetiredLeg`, the
  finish of a worker's repair of the group at the bound, or its pool's or
  its clone's drain deletes it, the timer and that finish never one that
  carries `keep` (Retired legs, Repair).
* **forced start** — An operator's start of an md-raid1 group's array from
  one leg they name, for an array md will not start by itself: the
  group's **forced-start mark**, `Group.forced_start`, holds the named leg
  and the `SpRev` revision its write committed until it is cleared or
  withdrawn, and the primary acts on it while it stands, from a request
  that counts as delivered (Repairs, `ForceStartGroup`; Repair, Forced
  start).
* **operator in charge** — An operator's take-over of an md-raid1 group's
  repair from the sp worker: the group's flag, `Group.operator_in_charge`,
  which the operator sets and clears, keeps the worker from creating a
  repair of the group and from ending a bad leg's migration
  (`dnv-worker.md` AR8), auto-grow from withdrawing a stuck grow of it
  (`dnv-worker.md` AR6) and the operator's `WithdrawGrow` from taking it
  back (WithdrawGrow), the worker from asking for the group's md check
  (`dnv-worker.md` AR16), and the primary from assembling a broken array of
  the group again (`cnagent.md` CN12, The re-assembly) and from running a
  check it started for the worker, while it stands (Repairs,
  `UpdateGroupOperatorInCharge`).
* **array made** — The flag that an md-raid1 group's array has run,
  `Group.array_made`: the sp worker sets it from the first report of the
  primary that reads the group's row `OK` (`dnv-worker.md` AR15), and
  nothing clears it. The primary never creates an array for a group
  that carries it ("Make sure all groups are available").
* **fence-last leg record** — `Group.fence_last_leg_id`: the leg of an
  md-raid1 group that a failover's fence round fences last, as the sp
  worker last read it from the primary's report, zero for none. The worker
  writes it when its reading changes, in a write that bumps no revision,
  as no agent reads it, and a worker whose reports have not read the group
  since it started, as after a restart or a handoff, starts from it
  (`dnv-worker.md` RW24).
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
* **creation_epoch** — The unix time in nanoseconds of the moment the
  cluster was created, stored in `ClusterConf.creation_epoch`.
  Gateway-generated (not a request field), immutable, and the second input
  of the `cluster_id` hash (cluster_id derivation). Unrelated to
  `err_epoch`, which is in unix **seconds**.
* **err_epoch** — The unix seconds at which a worker found the object
  unhealthy after last seeing it healthy; zero while it is healthy. It
  stays put while the object stays unhealthy (`dnv-worker.md` HL3), save
  that the sp worker's reaction pass writes its own time over a pool's
  epoch its clock reads in the future, of a cntlr, a leg or a side of a
  group, or a repair's new leg, and leaves a node's and a retired side's
  (`dnv-worker.md` AR4), and the
  automatic reactions measure their thresholds, the `EventThreshold`, from
  it (Automatic reactions). A node with a nonzero `err_epoch` also loses
  its capacity key (Capacity index keys), and a cntlr with one leaves its
  SP's discovery records unless it is the primary ([D18]).
* **settling** — `Cntlr.settling`: true from the moment a cntlr becomes
  primary — created as one by `CreateStoragePool`, promoted by a failover,
  created as one by a sole-primary replacement, or re-enabled by
  `UpdateCntlrEnabled` while still primary (Cntlrs) — until the worker
  first observes it clean in that role, enabled, at the revision it drives
  and with its stack built, the rows its `sp_level` suppresses and the
  clone rows its node keeps missing because it does not read the clone's
  source as ready aside (`cnagent.md` CN18 says which clone rows,
  `dnv-worker.md` HL2 which rows read as built), or until a failover
  demotes it first. While it is set, the failover judges an unhealthy
  primary by `cntlr_unhealthy` instead of `primary_unhealthy` when that is
  the longer; a `disabled` one still fails over at once (`dnv-worker.md`
  AR5). It is health bookkeeping of the same kind as `err_epoch`: set by
  the op that makes the cntlr primary, cleared by the worker's clean
  health verdict that proves the role, in a write that bumps no revision,
  or by the failover that demotes it.
* **demoted_revision** — `Cntlr.demoted_revision`: the revision of the
  failover that made the cntlr a standby, written by that failover's
  transaction and cleared by the sp worker, in a write that bumps no
  revision, once its demotion hold for the cntlr ends, or, where a fence
  round follows the hold, once that round ends (`dnv-worker.md` RW22,
  RW24), or by a failover that makes the cntlr the primary again. The
  worker's alone: the cntlr's request leaves it out.
* **replaced_revision**, **replaced_cntlr_id** — `Cntlr.replaced_revision`
  and `Cntlr.replaced_cntlr_id`: on a primary a replacement created in
  place of the primary it deleted, the replacement's revision and the
  deleted primary's cntlr id, written by that replacement's transaction
  and cleared by the sp worker, in a write that bumps no revision, once
  its demotion hold for the deleted primary ends, or, where a fence round
  follows the hold, once that round ends (`dnv-worker.md` RW22, RW24), or
  by a failover, on the cntlr it demotes and on the one it promotes. Zero
  when none is pending. The
  worker's alone: the cntlr's request leaves them out.
* **primary_revision** — `Cntlr.primary_revision`: the revision of the
  failover that made the cntlr the primary, its **term**, written by that
  failover's transaction, which sets the old primary's to zero, or the
  revision of the replacement that created it as the primary, written by
  that replacement's transaction; zero for a standby and for a primary
  neither made, a pool's first primary and any record an older build
  wrote, and zero means no term (Upgrade in lockstep). A cn agent builds a
  primary's stack under one term, and removes what an earlier term left
  before it builds under another, save a stack whose namespaces serve
  while it keeps no term, which it takes (`cnagent.md` CN35).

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
    │   └── data_grp_list: (same shape)
    ├── ThinDevice(td_name), Subsystem(nqn)+Namespace,
    │   Transfer(xfer_name), Migration(migr_name)
    ├── Clone(clone_name)                      (+ bitmap keys)
    │   └── meta_grp: Group ── leg_list: Leg ── side_list: Side
    ├── Repair(rep_name) ── new_leg_list: Leg ── side_list: Side
    │                        (its Group's rep_name names it)
    ├── RetiredLeg(leg_id) ── side: Side
    │                        (its Group's retired_leg_id_list lists it)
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
* per node: `MaxSideCntPerDn` sides on a DN, `MaxCntlrCntPerCn` cntlrs on a
  CN; `DnCloneMetaUnitCnt` units of a DN's clone-metadata area, which the
  control plane counts (Metadata units);
* per group and slice: `MaxAllocLegPerGrp` legs, the allocator's per-group
  leg count; one repair, which has one bad leg and one new leg (Repairs);
  `MaxRetiredLegPerGrp` retired legs (Retired legs); and
  `MaxGrpCntPerSlice` groups
  in **each** of a slice's two group lists (md names, GrowSlice); a clone
  meta group has as many legs as the SP's redundancy gives every group of
  it, one or `MaxAllocLegPerGrp`, each side of `CloneMetaGrpExtCnt`
  extents (Clones);
* bitmaps: `MaxCloneBmCnt` chunks per source slice bitmap of a clone and
  `MaxMigrBmCnt` pieces per migration bitmap, each piece but the last
  `MigrBmPieceBytes`; `CloneBmChunkBytes` is one clone chunk's capacity
  **and** its positioning quantum (Bitmap push protocol);
* transactions: `EtcdMaxTxnOps` is the `--max-txn-ops` every etcd serving
  dnv must be started with, sized by the widest shape of
  `CreateStoragePool` (Storage pools, Components: invocation reference;
  `gateway.md`, Constants this document owns) and pinned by a test;
  `EtcdMaxRequestBytes` is the `--max-request-bytes` every etcd serving
  dnv must be started with, sized by the worker's widest write of
  `array_made` and pinned by a test (`dnv-worker.md`, Constants this document owns);
  the sp drain's batches, the created flip's transaction, the clone
  flip's and the worker's write of `array_made` are bounded transactions
  over etcd's default `--max-txn-ops` too (`gateway.md`, Constants this
  document owns; `dnv-worker.md` SPD13, SPD15, RW19, MD6, AR15). `MaxDelGrpPerTxn` is the groups one sp
  drain batch removes (`dnv-worker.md` SPD10), `MaxDelRepPerTxn` and
  `MaxDelRetiredLegPerTxn` the repairs and the retired legs one batch of
  its repair and retired-leg phases removes (`dnv-worker.md` SPD15),
  `MaxDelBmPerTxn` the clone
  bitmap chunk keys one clone drain batch deletes (`dnv-worker.md` CLD8),
  and `MaxFlipCreatedPerTxn` the tds one created-flip transaction carries
  (sp role, `dnv-worker.md` RW19);
* messages: `GrpcMaxMsgSize` is the largest message every dnv gRPC server
  and client sends or takes (`grpc.md`, Wiring);
* cntlid slots: `CnCntlidSlotCnt`, the slots of the cntlid partition on
  CNs and DNs alike (cntlid slots); the gateway refuses a `cntlid_slot` or
  `cntlid_slot_list` value at or above it;
* ids: `MaxThinDevId`, the largest thin id dm-thin takes, and
  `IdStepStride` and `ThinIdStepStride`, how far the id step moves the id
  counters (Clusters);
* conf bounds: `MinChunkBlockCnt`, `MaxChunkBlockCnt` and
  `DefaultChunkBlockCnt` for `redund_md_raid1.bitmap_chunk_block_cnt`
  (Common validation); `MinAllocDnBatchSize`, `MaxAllocDnBatchSize` and
  `DefaultAllocDnBatchSize` for `alloc_conf.dn_batch_size`, and
  `MinAllocCnBatchSize`, `MaxAllocCnBatchSize` and `DefaultAllocCnBatchSize`
  for `alloc_conf.cn_batch_size` (Per-operation allocation, Common
  validation);
* `ShardBucketSize`, the number of shard codes and the length of every
  global's `shard_bucket`; `MaxListCnt` and `DefaultListCnt`, the bound and
  the default of a paged list's `count`.

## Data-plane device stacks

The data plane is built from stock Linux pieces: the device-mapper targets
error, linear, striped (raid0), thin-pool, thin and clone, md-raid1, and the
kernel nvmet target and nvme host. Every device dnv creates has a
deterministic name (Naming), so agents are fully idempotent and
crash-restartable. The port link is the last step of building every
nvmet subsystem, on either node kind, after its attributes, its allowed
hosts and its namespaces: on the DN any failure before it holds the link
back, while on the CN a namespace that fails to build does not. Teardown
runs in reverse, the port link first (`dnagent.md` SH19). The CN's host-facing and transfer subsystems and
a DN's side exports carry a cntlid range, a serial and a model, and their
namespaces an identity; a migration-source export carries none of them,
only its allowed host and its namespace's "device_path" and ANA group.
Every subsystem, that one included, has "attr_allow_any_host" written "0"
with its attributes, before its host links are made
(Primary cntlr, step 6). A later ANA transition rewrites only the
namespace's "ana_grpid" ([D4]).

### Disk node

```mermaid
flowchart BT
    subgraph dn["Disk Node"]
        VG["extent area ([D13] data area)"]
        S0["Side"]
        S1["Side …"]
        VG --> S0
        VG --> S1
    end
    S0 ==>|"ANA optimized"| P0["CN of its SP's primary cntlr"]
    S0 -->|"ANA non-optimized"| B0["CNs of its SP's standby cntlrs"]
    S1 ==>|"ANA optimized"| P1["primary cntlr CN …"]
    S1 -->|"ANA non-optimized"| B1["standby cntlr CNs …"]
```

*Fig. `000DiskNode` — one DN: its extent area hands extents to the sides it
hosts; every side exports one path per cntlr of its SP.*

Per DN, once (created by the dn agent at the first `SyncupDn`):

1. The **dnv disk format** [D13] on the `--disk` device, at fixed byte
   offsets that are constants of `common/constants.go`:
   * the header block at `DnHeaderOffset`, `DnHeaderSize` bytes: a
     self-describing header — a magic, a format version, a checksum and a
     `DnDiskHeader` carrying `cluster_id`, `dn_id`, `extent_size`, a random
     64-bit `format_uuid` and the three layout fields `data_offset`,
     `clone_meta_offset` and `clone_meta_size`, which a read holds to the
     constants: a header whose layout fields differ is refused like one of
     a format version the build does not read, and never formatted over
     (`dnagent.md` DN5);
   * the two alternating **volume-table** slots at `DnTableSlotAOffset` and
     `DnTableSlotBOffset`, each `DnTableSlotSize` bytes — a magic, the
     header's `format_uuid`, a monotonic `seq`, a checksum and a
     `DnDiskTable`. Every mutation writes the slot that is *not* the newest
     valid one, so a torn write can only damage the older copy;
   * the clone-metadata area at `DnCloneMetaOffset`, `DnCloneMetaSize`
     bytes in units of `DnCloneMetaUnit`: dm-clone metadata space for the
     migrations whose **destination** side lives on this DN. A slot is a
     contiguous run of whole units and every migration costs at least two
     of them, the fixed dm-clone metadata base alone filling one, so the
     area bounds the destination roles one DN can hold; the control plane
     counts its units per DN (Metadata units; Migrations, `dnagent.md`
     DN13);
   * the extent area from `DnDataOffset`. Extent *i* lives at
     `DnDataOffset` plus *i* times `extent_size`; the offset is fixed rather
     than extent-aligned on purpose, so the usable size, the disk size minus
     `DnDataOffset`, is a pure constant subtraction `GetDnSize` can answer
     before `extent_size` is known.

   The two envelopes are fixed; `agent/dnagent/diskmeta.go` holds their byte
   layout. Each checksum covers its envelope and its body alike — a slot's
   `seq` included, so one flipped bit there cannot make the stale slot
   outrank the live one and roll the whole volume table back. A slot is
   valid only when its magic, checksum and size check, its body parses and
   it carries the header's `format_uuid`, which is what makes a slot left
   over from an earlier format of the same disk lose, whatever its `seq`;
   among the valid slots the higher `seq` wins. The format writes slot A
   before the header, so a valid header implies a valid slot, and a valid
   header with no valid slot is a hard error, never a silently empty table.
   A header that names another cluster, dn or extent size is a foreign
   disk, which is never overwritten, and a corrupt header, or one written
   under a format version the build does not read ([D13]), is never
   formatted over either (`dnagent.md` DN5 is the procedure).

   The on-disk table — not the agent's local store — is authoritative for
   extent placement, so a node that loses `--local-store` but keeps its disk
   rebuilds exactly the same devices.
2. Exactly **one** nvmet port, built from the agent's `--tr-type`,
   `--adr-fam`, `--tr-addr` and `--tr-svc-id` flags. `DnConf.nvme_tr_conf`,
   given to `CreateDiskNode`, is the address other nodes dial to reach this
   port, and it may differ from those flags (Components: invocation
   reference): the control plane copies it into `Side.nvme_tr_conf`
   (Storage pools), which a CN dials to reach that DN's sides (Primary
   cntlr, step 1) and a migration destination dials to reach its source
   (Migration). Every subsystem this
   DN ever exports — all side subsystems and all migration-source
   subsystems — attaches to this single port. The port is one per
   **agent**, not one per kernel: it lives at the configfs id
   `NvmetPortId` unless the agent is started with `--nvmet-port-id`
   (`dnagent.md` CM2). Several dn agents may therefore share one kernel,
   each taking a distinct port id and a transport address of its own (a
   different `--tr-addr` or `--tr-svc-id`), because two DNs answering on
   one address would be indistinguishable to the CN dialing them. Each also
   needs its own `--disk` and its own `--local-store` prefix: the names of
   Agent local-store paths do carry `cluster_id` and `dn_id`, but the store is
   read back by **kind** prefix alone, so two dn agents sharing a prefix
   would adopt and converge each other's records at startup (`dnagent.md`
   CM2, SH6). Agents that keep the default id co-own the default port
   instead, which is what lets a dn and a cn agent on one node share one
   port: `EnsurePort` is probe-first and writes only what differs
   (`dnagent.md` SH19). A deployment gives the two ports of their own
   instead: hosts reach every controller node's port, and a shared one
   would export the sides on it ([D19]). Sharing a kernel also carries one
   placement rule — the `SideToCnNqn` note under **Per side** below.

Per **side** (one per hosted leg replica):

* A **side device** `DnSideName` (dm kind `DmKindDnSide`): one dm-linear
  whose targets concatenate the extent runs the volume table allocated to
  (`sp_id`, `side_id`), `ext_cnt` extents of the `Group` in total.
  Provisioning must follow the Side provisioning protocol: the record is
  created with the request's length to zero and a zeroed count of zero,
  the assembled device is zeroed from its start up to that length, batch
  by batch, with `blkdiscard --zeroout` through the dm-linear, the count is
  persisted after each batch, and no per-CN export stack is converged
  until the side's `provisioned` flag is true **and** the count has
  reached the length ([D15]). Everything above the side device — the
  per-CN stacks, the migration endpoints — sees one ordinary single-device
  backing reference.
* Per cntlr of the SP, primary and standbys (the side learns their CN ids
  from `side_conf.primary_cn_id` and `standby_id_list` of the
  `SyncupSideRequest`): a dm-error device `DnErrorName`, a dm-linear device
  `DnLinearName` whose table points at the **side device** for the primary
  cntlr's CN and at the **dm-error** device for every standby CN, and an
  nvmet subsystem `SideToCnNqn` of the cluster, sp, leg and cn on the DN's
  port, admitting that CN alone and exposing one namespace backed by the
  dm-linear in the ANA group of the CN's role [D4] — the optimized group
  for the primary's, the non-optimized group for a standby's, short of a
  migration phase or an `sp_level` that moves it (Migration, SpLevel).
  `dnagent.md` DN10 builds the stack and sets its attributes. A standby
  path therefore exists but errors out — a pre-connected placeholder that
  makes failover fast.

    The NQN names the **leg**, not the side, and carries no dn component
    (NQNs), so while a leg is being migrated its src and dst sides — on two
    different DNs — export the same subsystem NQN toward the same CN. For
    the CN's kernel to merge them into one multipath namespace instead of
    rejecting a duplicate, both sides present the same namespace identity —
    the same nsid, and the "device_uuid" and "device_nguid" that
    `DnNsIdentity` derives from (`cluster_id`, `sp_id`, `leg_id`) — and,
    per cntlid slots, cntlid ranges that do **not** overlap.

    That identical NQN is also what stops two dn agents sharing a kernel
    from holding the two sides of one leg. A distinct `--nvmet-port-id`
    gives each agent its own port, but nvmet subsystems are **not** under
    the port — a subsystem's configfs directory is kernel-global and the
    port only links to it — so both agents would converge that one subsystem
    and its one namespace, each writing its own side device into the same
    "device_path", and either one's teardown would run `RemoveSubsystem`
    against the whole of it. No other dn-side name names an object the two
    would fight over: `DnSideName`, `DnErrorName`, `DnLinearName`,
    `DnMigrMetaDmName`, `DnMigrSrcName`, `DnMigrFinalName`, `MigrSrcNqn`,
    `DnHostNqn`, `LocalDnPath`, `LocalSidePath`, `LocalMigrBmPath` and
    `LocalDnProbePath` all carry `dn_id` (dm device names, NQNs, Agent
    local-store paths), and the ANA groups are nested under the port. Two
    dn-built names carry no `dn_id` and are harmless all the same:
    `CnHostNqn` of the cluster and cn, whose kernel-global host directory
    both agents merely create — with `mkdir -p`, and no code path anywhere
    removes a host — and the namespace identity `DnNsIdentity` of the
    cluster, sp and leg above, which lives inside the one subsystem the NQN
    rule already covers.

    Only a **migration** ever gives a leg two sides, so the rule is a
    placement one, not an agent-flag one. A migration's destination is never
    a DN whose stored `host_name`, the host name its agent reported at the
    DN's create, is the source DN's (Migrations), whatever their
    `location`s. Beside it, when every DN of one kernel shares one
    `location`, the first tier of Per-operation allocation keeps a
    migration destination (and a repair's fresh new leg) off the source's
    kernel. An omitted `location` is the host name of the node's machine
    (Disk nodes), so the DNs of one kernel share it unless the operator
    names another. Two things bound the location's part. A DN created with
    a `location` other than its kernel's DNs', or on a machine renamed
    between two creates, is a failure domain apart; and even under a shared
    `location` the second tier of Per-operation allocation rescans without
    the exclusion rather than refuse to place, so it holds only while some
    other domain still has a free DN. The host name's part holds at any
    location and any tier, but a host name does not name a kernel in every
    case. It misses a kernel when an agent in a container reports the
    container's name, when a machine renamed between two creates gives its
    DNs two names, and for a DN that stores none: one created before the
    field, one whose agent's read failed, and one whose machine reports a
    name every unnamed machine shares (`localhost`, `localhost.localdomain`,
    `(none)`), which is stored as none. So the operator keeps the rule too
    (Known limits). And it joins kernels: two machines that report one name
    get no migration between them at all, whatever their locations, until
    their DNs are emptied, deleted and created again under names of their
    own (Disk nodes).

```mermaid
flowchart BT
    subgraph side["Side (one per hosted leg replica; cn0 = primary CN, cn1 = standby CN)"]
        LV["side device (dm-linear over<br/>the extent runs)<br/>DnSideName"]
        E0["dm-error (cn0)<br/>DnErrorName"]
        L0["dm-linear (cn0)<br/>DnLinearName"]
        N0["nvmet subsystem for cn0<br/>SideToCnNqn(cluster,sp,leg,cn0)"]
        E1["dm-error (cn1)<br/>DnErrorName"]
        L1["dm-linear (cn1)<br/>DnLinearName"]
        N1["nvmet subsystem for cn1<br/>SideToCnNqn(cluster,sp,leg,cn1)"]
        LV --> L0
        L0 --> N0
        E1 --> L1
        L1 --> N1
        E0 -.->|"table target when cn0 goes standby"| L0
        LV -.->|"table target when cn1 goes primary"| L1
    end
    VG["extent area ([D13] data area)"] --> LV
    N0 ==>|"ANA optimized"| CN0["cn0 (primary cntlr's CN)"]
    N1 -->|"ANA non-optimized"| CN1["cn1 (standby cntlr's CN)"]
```

*Fig. `010Side` — one side and its per-CN export stacks. Failover only
reloads the dm-linear tables and flips ANA (dashed alternatives).*

Failover and migration only ever *reload* the dm-linear tables and flip ANA
states; the exported namespace object never changes, so the CNs' NVMe
connections survive.

Additionally, while this DN hosts the **source** side of a migration (its
`SyncupSide` carries `migr_src_conf` with `dst_provisioned` true,
Migration): a dm-linear `DnMigrSrcName` on top of
the side device, exported through the subsystem `MigrSrcNqn` (same port)
whose allowed hosts are the `DnHostNqn` of `migr_src_conf.dst_dn_id`. While
it hosts the **destination** side (`migr_dst_conf`): an nvme host connection
to the `MigrSrcNqn` of the cluster, `migr_dst_conf.src_dn_id`, sp and
migration at `migr_dst_conf.src_nvme_tr_conf` (hostnqn `DnHostNqn`); a
dm-clone metadata **slot** in the [D13] clone-metadata area — whole
`DnCloneMetaUnit` units, taken before the side zeroes (Migration), with its
head zeroed before its record is persisted so whatever an earlier
migration left there can never be misparsed as a dm-clone superblock —
fronted by a wrapper dm-linear
`DnMigrMetaDmName` (dm kind `DmKindDnMigrMeta`), because the dm-clone
target reads its metadata device from sector zero and takes no offset
argument; and a dm-clone device
`DnMigrFinalName` (dest the local side device, source the connected nvme
device, region size `migr_dst_conf.block_size`). The per-cntlr dm-linears of
the destination side sit on top of the dm-clone (primary CN) or the dm-error
(standbys). See fig. `080Migration` and Migration; the agent's sequence is
`dnagent.md` DN12 and DN13.

### Controller node, common

```mermaid
flowchart BT
    subgraph cn["Controller Node"]
        P0["Primary Cntlr<br/>(of sp a)"]
        P1["Primary Cntlr<br/>(of sp b)"]
        S0["Standby Cntlr<br/>(of sp c)"]
        S1["Standby Cntlr<br/>(of sp d)"]
    end
    LA["sides of sp a"] --> P0
    LB["sides of sp b"] --> P1
    LC["sides of sp c"] --> S0
    LD["sides of sp d"] --> S1
    P0 ==>|"ANA optimized"| H["hosts"]
    P1 ==>|"ANA optimized"| H
    S0 -.->|"ANA inaccessible"| H
    S1 -.->|"ANA inaccessible"| H
```

*Fig. `020ControllerNode` — one CN hosts up to `MaxCntlrCntPerCn` cntlrs of
different SPs, in a mix of primary and standby roles.*

Per CN, once (created by the cn agent at the first `SyncupCn`):

1. Exactly **one** nvmet port, built from the same four flags as a disk
   node's. `CnConf.nvme_tr_conf`, given to `CreateControllerNode`, is the
   address hosts dial to reach this port, and it may differ from those
   flags (Components: invocation reference): the control plane copies it
   into the `Cntlr.nvme_tr_conf` of every cntlr this CN hosts and serves it
   to hosts in the discovery log while the SP's discovery records list that
   cntlr ([D18]; dnv-cdc). Every host-facing subsystem and every
   transfer subsystem of every cntlr on this CN attaches to the port. As on
   a disk node the port is one per **agent**, at the configfs id
   `NvmetPortId` unless `--nvmet-port-id` says otherwise
   (`dnagent.md` CM2); a cn agent that keeps the default co-owns the
   default port with a dn agent on the same node, which a deployment never
   does, since hosts reach every controller node's port ([D19]). Unlike
   the dn case,
   distinct port ids do **not** make two cn agents on one kernel safe, so
   run at most one: the host-facing subsystem NQN is the one the user
   passed to `CreateSubsystem` and every cntlr of that SP exports it
   (Primary cntlr, step 6; Host view; cntlid slots), `XferNqn` carries no
   node id (NQNs), and `CnMdArrayName` and `CnCloneMdArrayName` — the
   superblock names given to `mdadm --name` — carry neither cluster nor cn
   id (md names). Placement
   does not reliably separate them either: Per-operation allocation keeps
   the cntlrs of one SP in distinct `location`s only at tier 1, so two cn
   agents of one kernel registered under one `location` can still take two
   cntlrs of an SP once a pick finds no CN with room outside the domains
   that SP's cntlrs already hold — which any SP with more cntlrs than the
   cluster has domains with room reaches — and a cntlr replacement, which
   excludes only the surviving cntlrs' domains (`dnv-worker.md` AR7), can
   land on the other cn agent of the failed cntlr's kernel even at tier 1.
   The default `location`, the host name of the machine (Controller nodes),
   puts both cn agents of one kernel in one `location`.
2. **QoS**: `SyncupCnRequest.qos_ratio`, a copy of `ClusterConf.qos_ratio`
   (dn / cn roles), is accepted and stored, and nothing enforces it: the cn
   agent persists it with the request and programs no limit (`cnagent.md`
   CN6; Known limits).

A CN hosts up to `MaxCntlrCntPerCn` cntlrs of different SPs; at most one
cntlr **per SP** per CN.

### Primary cntlr

```mermaid
flowchart BT
    subgraph pc["Primary Cntlr"]
        SL0["slice 0<br/>(per-td dm-thin volume)"]
        SL1["slice 1 …"]
        R["raid0 (dm-striped)<br/>CnRaid0Name"]
        NS["dm-linear ns-dev<br/>CnNsDevName"]
        T["nvmet target subsystem"]
        E["dm-error<br/>CnErrorName"]
        SL0 --> R
        SL1 --> R
        R --> NS
        NS --> T
        E -.->|"reload target on failover / standby"| NS
    end
    G0["leg connections<br/>(nvme-of to sides)"] --> SL0
    G1["leg connections …"] --> SL1
    T ==>|"ANA optimized"| H["host"]
```

*Fig. `030PrimaryCntlr` — the primary's per-td path for one thin device.*

Bottom-up, everything below is created and owned by the cn agent when
`SyncupCntlr` says `Cntlr.primary` is true ("Make sure all groups are
available"); its legs and groups are those of the SP's slices and of its
clones' clone meta groups (Terminology and object model):

1. **Legs.** For each provisioned side of each leg, the new legs of
   repairs included —
   a side whose `provisioned` is false exports nothing yet and is skipped
   (`cnagent.md` CN10): `nvme connect` to the `SideToCnNqn` of the
   cluster, sp, leg and this CN at `Side.nvme_tr_conf`, with the hostnqn
   `CnHostNqn` of the cluster and cn and the flags of `dnagent.md` SH20,
   the fast IO fail timeout among them the pool's
   `event_threshold.leg_fast_io_fail_tmo` (Common validation).
   Because every side of a
   leg exports that one NQN with one namespace identity (Disk node, NQNs),
   the connections of a leg land in a single subsystem: the kernel presents
   **one** nvme multipath namespace device per leg, with one controller (one
   path) per connected side, and routes IO down the optimized path. A
   single-side leg is simply that device with one path; during a migration
   the same device gains the destination side as a second path and the ANA
   flip switches IO over — no device change, nothing above the leg notices
   [D1]. The **leg device** is a cn-local dm-linear wrapper over that
   multipath namespace device, and it is what md and the group devices
   consume as the leg ([D1] gives the reasons).
   The agent runs the health-check IO of Group on-leg layout: meta region,
   data region, health block, against every connected leg, repairs' new
   legs too, and reports per leg in `CntlrInfo.leg_id_to_leg` (`cnagent.md`
   CN10, CN11).
2. **Groups.** `RedundNone`: the group device is a dm-linear over the
   single leg's **data region**, at the offset `meta_blocks` times
   `block_size` (Group on-leg layout: meta region, data region, health
   block). `RedundMdRaid1`: an md-raid1 `CnMdDevName`/`CnMdArrayName`, or
   for a clone meta group `CnCloneMdDevName`/`CnCloneMdArrayName` (md
   names), over the member leg devices, with an internal write-intent
   bitmap and the create options of `cnagent.md` CN12. The assembly rules
   (create vs assemble vs add) are in "Make sure all groups are available".
   A repair's new leg is connected, wrapped and health-checked as a leg
   is, and joins the array only under the rules of Repair.
3. **Per slice** (fig. `040Slice`): a dm-linear concat `CnPoolMetaName` over
   the slice's meta group devices (in `meta_grp_list` order) and a dm-linear
   concat `CnPoolDataName` over its data group devices; a dm thin-pool
   `CnPoolFinalName` whose metadata device is the pool meta, whose data
   device is the pool data and whose block size is `block_size`, with a
   low-water mark derived from the data device's blocks and
   `DmPoolConf.low_water_mark_pct` so that the dm event fires exactly when
   the pool's **usage** exceeds `low_water_mark_pct` percent, the condition
   the auto-grow acts on (Automatic reactions). Both values come from the
   `dm_pool_conf` of the `SyncupCntlrRequest`'s `bdev_conf`. A zero
   `low_water_mark_pct` is invalid: the control plane stores
   `DefaultPoolLowWatermarkPct` instead (Common validation), and the agent
   refuses the whole `SyncupCntlr` rather than defaulting it itself (Common
   agent rules). Above one hundred percent the agent passes a zero
   low-water mark — no dm events — as the value only means "auto-grow off"
   (Automatic reactions; `cnagent.md` CN13). The pool table carries no
   feature argument but `no_discard_passdown` while a leg of the slice has
   two sides (Migration, Host discards stop at the pool), so the pool
   never skips block zeroing ([D15]).
4. **Per thin device and slice**: a dm-thin volume `CnThinDevName`, created
   with the pool message "create_thin" of `dev_id` or "create_snap" of
   `dev_id` and `ori_id` — sent only while `ThinDevice.created` is false; a
   created td's volume is attached with a bare `dmsetup create`
   (`cnagent.md` CN14) — of virtual size `ThinDevice.size` over
   `slice_cnt`.
5. **Per thin device**: a dm-striped raid0 `CnRaid0Name` across its
   per-slice thin volumes (slice order `slice_idx`), with the chunk
   `DmRaid0Conf.stripe_size`, and a dm-error `CnErrorName` of the same size,
   the permanent reload target. **Per namespace** (Subsystems, namespaces):
   a dm-linear `CnNsDevName` of the cluster, cn, sp and `ns_id` — **the**
   namespace backing device — whose table points at its td's raid0
   (normal), at the dm-clone `CnCloneFinalName` (while a clone targets that
   td, fig. `090Clone`), or at the dm-error (standby, failover, parked — the
   state of any ns-dev pointed at its td's dm-error, Namespace suspend
   semantics, which includes every effectively suspended namespace); at a
   read-only level the table over the raid0 or the dm-clone is a dm-flakey
   one that fails writes, not a dm-linear ([D11], SpLevel).
   Namespaces backed by the same td each have their own `CnNsDevName` over
   the same raid0 (`cnagent.md` CN15, CN16).
6. **Host-facing nvmet**: per `Subsystem` an nvmet subsystem on the CN's
   port, with "attr_cntlid_min" and "attr_cntlid_max" from
   `Cntlr.cntlid_slot`, `serial` and `model` from the etcd `Subsystem`, and
   the allowed hosts as configured. The allowed hosts are the only admission
   gate of every subsystem dnv builds, host-facing or dnv-internal, a
   transfer subsystem included, whose record's list is used verbatim: a
   subsystem admits exactly the hosts its list names, and an empty list
   admits no host. A storage export defaults to deny: a `Subsystem` created
   without hosts, to have its namespaces attached before any host is let in,
   stays closed, its `CdcEntry` shown to no host (`cdc.md` DS4), until its
   hosts are granted. nvmet checks the list only when a host connects, so
   every converge of every cntlr, primary or standby, also ends each nvmet
   connection of each subsystem it steps, the pool's or a transfer's, whose
   host is off its list, where the agent runs in cut mode, which its start
   check decides by the causes it finds (the cut, `cnagent.md` CN33; a
   transfer whose origin the request no longer names is not stepped, its
   device demoted to an error table, `cnagent.md` CN17): an empty list
   closes the subsystem to every new connection, and the next converge ends
   the connections still there, before its ns-dev and transfer device steps,
   save one that shows only after that converge's last listing, which the
   following converge ends (`cnagent.md` CN33, Known limits). A cntlr on
   which that subsystem is not safe — its kernel list may admit a host off
   the list, or its cut did not hold — moves every namespace of the
   subsystem to inaccessible and keeps it there for that converge, save one
   whose move fails, which keeps its group with no data put under it, so on
   a serving primary it keeps serving, a removed host still connected
   included, until a later converge cuts that host or moves the namespace
   (`cnagent.md` CN16, CN33, Known limits). On a controller node whose
   agent runs without the cut (`--ignore-host-disconnection`, `cnagent.md`
   CN-CM1) a host already connected keeps its controller until it
   disconnects (Known limits). Host-facing and internal subsystems share
   one rule. dnv never sets "attr_allow_any_host", a mode no dnv flow
   needs: an agent writes it "0" before it links a subsystem's hosts,
   because nvmet refuses a new host link while it is set, and the same
   write closes a subsystem found with it set (`EnsureSubsystem`). Per
   `Namespace`: an nvmet namespace whose nsid is `ns_idx`, whose
   "device_path" is the namespace's own `CnNsDevName`, whose "uuid" and
   "nguid" come from the etcd record, and
   which is a member of the fixed optimized ANA group [D4] only on an
   enabled primary below `SP_LEVEL_DISABLE`, and only while it is not
   effectively suspended and its td's backing chain is not
   provisioning-deferred ([D15]), and it joins that group only in a
   converge that leaves its `CnNsDevName` on a device that serves, or on
   the dm-error the level selects, and never while its subsystem is not
   safe in that converge (`cnagent.md` CN16, CN33) — otherwise of the
   inaccessible group
   (Subsystems, namespaces); suspended ⇒ the ns-dev is parked on its td's
   dm-error and the namespace moved to the inaccessible group everywhere
   (Namespace suspend semantics; `cnagent.md` CN16).
7. **Clones, transfers and migrations** hosted by the SP, per Procedures.

```mermaid
flowchart BT
    subgraph slice["Slice (RedundMdRaid1 example: 1 meta group + 2 data groups, 2 legs each)"]
        TD["dm-thin volume<br/>(one per td)"]
        TP["dm thin-pool<br/>CnPoolFinalName"]
        PM["pool meta concat (dm-linear)<br/>CnPoolMetaName"]
        PD["pool data concat (dm-linear)<br/>CnPoolDataName"]
        MG0["md-raid1<br/>meta group 0"]
        DG0["md-raid1<br/>data group 0"]
        DG1["md-raid1<br/>data group 1"]
        ML0["leg"]
        ML1["leg"]
        DL0["leg"]
        DL1["leg"]
        DL2["leg"]
        DL3["leg"]
        TP --> TD
        PM --> TP
        PD --> TP
        MG0 --> PM
        DG0 --> PD
        DG1 --> PD
        ML0 -->|"data region"| MG0
        ML1 -->|"data region"| MG0
        DL0 -->|"data region"| DG0
        DL1 -->|"data region"| DG0
        DL2 -->|"data region"| DG1
        DL3 -->|"data region"| DG1
    end
    X["nvme-of side connections<br/>(each leg backed by one DN)"] --> ML0
    X --> ML1
    X --> DL0
    X --> DL1
    X --> DL2
    X --> DL3
```

*Fig. `040Slice` — the per-slice stack of step 3. Every leg starts with its
meta region (md superblock, write-intent bitmap and health block; Group
on-leg layout: meta region, data region, health block); only the data
region becomes an md member or pool space.*

### Standby cntlr

```mermaid
flowchart BT
    subgraph sc["Standby Cntlr"]
        L0["leg"]
        L1["leg …"]
        E["dm-error<br/>CnErrorName"]
        NS["dm-linear ns-dev<br/>CnNsDevName (table → dm-error)"]
        T["nvmet target subsystem"]
        E --> NS
        NS --> T
    end
    S0["sides (nvme-of)"] -->|"ANA non-optimized"| L0
    S1["sides …"] -->|"ANA non-optimized"| L1
    T -.->|"ANA inaccessible"| H["host"]
```

*Fig. `050StandbyCntlr` — pre-connected but dark: legs stay connected, the
exported namespaces error out.*

A standby keeps only: the leg nvme connections and leg wrappers (Primary
cntlr, step 1) — whose health it reports from transport liveness, since it
cannot run the block probe (`cnagent.md` CN11) —, the per-td
`CnErrorName` and the per-namespace `CnNsDevName` (table → dm-error), and
the host-facing nvmet objects with every namespace in the inaccessible ANA
group [D4], and the connection to each clone source that a cntlr stored on
the node still names, which a demoted primary keeps (`cnagent.md`
CN21). It has
**no** md arrays, pools, thin volumes or raid0s ("cleanup all resources that
a primary shouldn't have"). For a transfer it also keeps the
dm-error-backed `CnXferFinalName` and the transfer subsystem counterparts
(fig. `100Transfer`, right half; Transfers).

### Host view

```mermaid
flowchart BT
    subgraph host["Host"]
        MP["nvme-of multipath device"]
    end
    subgraph cn0["Controller Node 0"]
        PC["Primary Cntlr"]
    end
    subgraph cn1["Controller Node 1"]
        SC["Standby Cntlr"]
    end
    subgraph dn0["Disk Node 0"]
        EA0["extent area"] --> SD0["Side"]
    end
    subgraph dn1["Disk Node 1"]
        EA1["extent area"] --> SD1["Side"]
    end
    SD0 ==>|"optimized"| PC
    SD1 ==>|"optimized"| PC
    SD0 -->|"non-optimized"| SC
    SD1 -->|"non-optimized"| SC
    PC ==>|"ANA optimized"| MP
    SC -.->|"ANA inaccessible"| MP
```

*Fig. `060VirtualVolume` — one virtual volume end to end: the same subsystem
NQN and namespace identity from every cntlr, aggregated by the host
kernel.*

A host discovers the SP's subsystems through dnv-cdc and connects, through
nvme-stas or an equivalent that follows the discovery log, to the port of
every cntlr the SP's discovery records list: every enabled cntlr that is
the primary or has a zero `err_epoch` ([D18]). The kernel aggregates the
paths into one nvme multipath device because all cntlrs export the same
subsystem NQN and the same namespace identity ("nguid" and "uuid"), with
distinct cntlids guaranteed by cntlid slots. Primary path ANA optimized,
standby paths inaccessible. Following the discovery log is the host's part
of a failover: it is what drops a failed-over primary's path, and for an
old primary that does not answer its demotion within the demotion hold
it does so before the sides fence that primary (Failover); a node of the
Kubernetes driver drops it only once it holds a path to a listed cntlr
that shows the volume's namespace (`csi.md` CSI15). A path that nothing
following the discovery log manages is never dropped (Known
limits).

### The write cache a path reads

A host reads whether a namespace has a volatile write cache when it scans
the namespace: at its connect, at each reconnect or reset of its
controller, and at a rescan of the controller's namespaces. It never reads
it at an ANA change. A controller node reads its paths to the legs the
same way. nvmet marks a namespace as having no volatile write cache while
the namespace's device has none, and a device-mapper device takes the
write cache of the devices its table names only when that table is loaded.
A path that reads "write through" sends no flush: the host's block layer
completes a flush routed to it at once and sends a write marked FUA as a
plain one. So a device that stands in for a serving one reports the write
cache the serving one has, and a role change finds nothing to read again:

* A td's `CnErrorName` reports a write cache. Its table is two error
  targets, and the last, `common.DmErrorWcSectors` long, names the cn
  agent's write cache loop device (`cnagent.md` CN15). An error target that
  names a device takes that device's write cache and sends it no IO, so
  every IO still fails. Every ns-dev over the dm-error then reports a
  write cache, as the raid0 over thin devices it stands in for does: a
  standby's, a disabled cntlr's, a parked one, a provisioning-deferred one,
  one whose dm-clone does not serve, one at a level at or above
  `SP_LEVEL_NO_THINPOOL`, and a clone destination's at or above
  `SP_LEVEL_NO_CLONE` (`cnagent.md` CN16). A host reads each of them as
  having a write cache from its first scan. A td of `common.TdSizeFloor`
  or less is too small for the two targets and gets one, which reports no
  write cache; `CreateThinDevice` makes no new td that small (Thin
  devices), so only one an older build made, or a snapshot of one taken
  at its size, has it.
* A disk node's per-CN `DnErrorName` reports the node's disk's write
  cache: the last of its two error targets names the disk (`dnagent.md`
  DN10). A standby's leg path then reads what the side's own device, a
  dm-linear over the same disk, reports once a failover opens it.
* A primary scans again each leg path that reads "write through" while its
  disk node's target reports a write cache, before the arrays start, and
  loads the leg's wrapper again; and its reads look again at a leg with a
  path that is not open yet (`cnagent.md` CN10, The write cache of a leg's
  path). This covers a path read over an older agent's one-target error
  table, a disk node whose kernel's error target takes no device, and a
  migration's new side, whose dm-clone the cutover puts under the path and
  which reports a write cache whatever the disk's.
* A one-target device-mapper device that reads "write through" over a
  device that reads "write back" is loaded again with the same table: an
  ns-dev over an older agent's one-target `CnErrorName` (`cnagent.md`
  CN16), and a leg's wrapper after its path's rescan.

The error target takes a device from Linux 6.7 on. An older kernel loads
the table, ignores the device and reports no write cache (Known limits, A
flush through a path read on an older kernel or before an upgrade is not
sent).

### Group on-leg layout: meta region, data region, health block

Every leg's side device of a group is split into a **meta region**
(`meta_blocks` blocks of `block_size`) followed by the **data region**
(`data_blocks` blocks). Both counts are computed automatically — never
configured — and stored in the `Group`; `model/ops.go` holds the
arithmetic. The group spans `ext_cnt` extents of `extent_size` bytes. The
two regions together are the side's **leg span**, every whole block its
extents hold, which a controller node's leg device covers (Primary
cntlr): the whole side whenever `extent_size` is a multiple of
`block_size`, and in any case all of it but a tail shorter than one block.
A `RedundMdRaid1` group's meta region is one block for the md superblock, the
blocks that hold the internal write-intent bitmap — the md bitmap superblock
plus one bit per bitmap chunk of the group, a chunk being
`RedundMdRaid1.bitmap_chunk_block_cnt` blocks, rounded up to whole blocks —
and one block for the health block; a `RedundNone` group's meta region is
the health block's one block alone. The data region is the rest.

The meta region must be large enough for the md superblock and the internal
write-intent bitmap, **plus the health block used for the leg health
check**: the last `LegHealthBlockSize` bytes of the last meta block. The
**primary** cntlr's cn agent periodically writes and reads back this block
through each connected leg device — repairs' new legs included — (a synced
buffered write and an O_DIRECT read-back of a magic, writer id and
timestamp payload, [D6]) to decide whether the leg is
healthy, covering the whole path CN → side → side device even when md would
otherwise mask a member failure. A **standby** cntlr cannot run the block
probe — its path to every side deliberately terminates in the side's
dm-error (Disk node), so block IO through it can never succeed — and
instead reports leg health from transport liveness: a live controller per
side with the expected "ana_state" (`cnagent.md` CN11); that is what
failover readiness actually needs from a standby. md never touches this
area: the superblock sits at its fixed offset in block zero, the bitmap
right after it (the bitmap's block reservation is an upper bound), and
member data starts at the data offset of `meta_blocks` times `block_size`.
On migration the meta region is copied verbatim like any other bytes (the
md superblock must move with the data, Migrations).

## Naming

The formats below are normative and match `common/name_fmt.go`, whose
`NameFmt` builds its dm, NQN and local-store names from the prefixes of
`common/constants.go`: `DmPrefix` for dm names, `NqnPrefix` for NQNs, and
the agent's `--local-store` directory (default `DefaultLocalStorPrefix`)
for the local store. In the layouts below {dm}, {nqn} and {prefix} stand
for those prefixes. Unless noted, every id
field is rendered with `IdKeyFmt` and the fields are joined by "-" (an
NQN's by ":"); a dm name's kind field is the two-character code of
dm-device kinds, an NQN's a bare hex digit (NQNs). Two of the formats
deserve their rationale up front: a side subsystem is keyed by `leg_id` and
carries **no** `dn_id`, so the two sides of a leg export one and the same
NQN from their two DNs (NQNs, Migration); a transfer NQN carries no node id
either — every enabled cntlr of the SP exports the same transfer subsystem
(Transfers), so the destination clone can pull through any of them.

The {cluster} component of every name below is the `cluster_id`, never the
`cluster_name`. Because `cluster_id` folds in `ClusterConf.creation_epoch`
(cluster_id derivation), a cluster deleted and recreated under the same name
produces a disjoint set of dm-device, NQN and local-file names, so a new
incarnation never collides with leftovers of the old one on a node that was
not cleaned up. The cluster-free names are the mdadm superblock names
`CnMdArrayName` and `CnCloneMdArrayName` (md names): they fold in only
`sp_id`, which restarts at one in every cluster, so a recreated cluster can
reproduce a superblock name byte for byte. The exposure is bounded — every
create and assemble names its member devices explicitly ("Make sure all
groups are available") and every new side has its meta region, where an md
superblock sits, zeroed before it enters an array (Side provisioning protocol) — but a stale array of a
previous incarnation on an uncleaned node is not distinguishable by its
superblock name alone.

### dm-device kinds

The kind is a **role letter plus a hex digit** (Teardown by sweep): `d` for
a dn-agent device, `c` for a cn-agent one. The letter is not decoration. One
kernel can host both agents, and `dn_id` and `cn_id` come from two separate
counters (`DnGlobal.next_id`, `CnGlobal.next_id`; Globals: id allocation +
shard buckets) that hand out the same numbers, so a bare digit would leave a
dn side device and a cn raid0 of the same digit with the same field count
and nothing for a parse to separate them by. An agent decides what to
remove by reading back the names the kernel holds (Teardown by sweep), so
the hazard is mis-attribution: a name decoded into the wrong role is a
device torn down by the wrong agent. Non-attribution is the safe failure: a
name that carries a dnv prefix but decodes to nothing is dropped by every
attribution path — a failed `ParseDmName` keeps the device out of each
agent's own set, an md array with such a member is never stopped, and an
NQN in the dnv namespace that does not decode is attributed only by a held
cntlr request that names it (`IsDnvNqn`; `cnagent.md` CN21) — so no agent
ever sweeps one by reading it.

The kinds are the `DmKind` constants. DN side: `d0` error, `d1` linear,
`d2` migr-src, `d3` migr-final (dm-clone), `d4` side (the [D13] extent-run
concat), `d5` migr-meta (the dm-clone metadata wrapper). CN side: `c0`
pool-meta, `c1` pool-data, `c2` pool-final (thin-pool), `c3` thin-dev, `c4`
raid0, `c5` error, `c6` ns-dev, `c7` clone-final (dm-clone), `c8`
xfer-final. The CN kinds `c9` (the leg wrapper `CnLegName`) and `ca` (the
`RedundNone` group device `CnGrpName`) are cn-agent-internal and are
defined in
`cnagent.md`, Names and constants in `common`; they follow the same
{dm}-{cluster}-{cn}-{kind}-… layout as the rows of dm device names.

### dm device names

These are the `dmsetup` names; a device's node path is `DmPath` of its
name, under /dev/mapper.

| function | layout |
|---|---|
| `DnErrorName` | {dm}-{cluster}-{dn}-d0-{sp}-{side}-{cn} |
| `DnLinearName` | {dm}-{cluster}-{dn}-d1-{sp}-{side}-{cn} |
| `DnMigrSrcName` | {dm}-{cluster}-{dn}-d2-{sp}-{migr} |
| `DnMigrFinalName` | {dm}-{cluster}-{dn}-d3-{sp}-{migr} |
| `DnSideName` | {dm}-{cluster}-{dn}-d4-{sp}-{side} — the side's data device ([D13]) |
| `DnMigrMetaDmName` | {dm}-{cluster}-{dn}-d5-{sp}-{migr} — the wrapper over the dm-clone metadata slot |
| `CnPoolMetaName` | {dm}-{cluster}-{cn}-c0-{sp}-{slice} |
| `CnPoolDataName` | {dm}-{cluster}-{cn}-c1-{sp}-{slice} |
| `CnPoolFinalName` | {dm}-{cluster}-{cn}-c2-{sp}-{slice} |
| `CnThinDevName` | {dm}-{cluster}-{cn}-c3-{sp}-{td}-{slice} |
| `CnRaid0Name` | {dm}-{cluster}-{cn}-c4-{sp}-{td} |
| `CnErrorName` | {dm}-{cluster}-{cn}-c5-{sp}-{td} |
| `CnNsDevName` | {dm}-{cluster}-{cn}-c6-{sp}-{ns} — one per **namespace**, not per td (Primary cntlr, Subsystems, namespaces) |
| `CnCloneFinalName` | {dm}-{cluster}-{cn}-c7-{sp}-{clone} |
| `CnXferFinalName` | {dm}-{cluster}-{cn}-c8-{sp}-{xfer} |

The leg wrapper of Primary cntlr is agent-internal — it is CN dm kind `c9`,
`CnLegName` in `cnagent.md`, Names and constants in `common` — and, like
kind `ca`, is not part of the cross-component contract [D1].

`common.ParseDmName` is the reverse of this table, and `common.ParseNqn` the
reverse of the NQN table (NQNs); a sweep reads through them the owner a name
the kernel handed back carries. Both are strict on purpose: their own
prefix, a kind this build knows, and exactly the id count that kind carries,
each a full `IdKeyFmt` field. A name that does not decode exactly is "not a
dnv name" rather than a partly-read one, because the caller's next move is a
removal. A subsystem in a cn's nvmet tree whose NQN does not decode is a
host-facing one, which the cn agent attributes to no pool while two held
requests name it (`cnagent.md` CN16, A shared NQN), else by the held
request that still names it or else by the namespaces it is built out
of, and with none of those, at node level only, by its hosts and port
links, then its model when it has one and its age when it has neither;
one dnv did not make that
holds a namespace device, an allowed host or a port link, an operator's own
export on the same kernel, is foreign and never touched (`cnagent.md` CN21);
one carrying the dnv prefix is touched only while a held request names it
(dm-device kinds); a connection on the cn whose NQN is in no dnv namespace,
or is a transfer of another cluster, is judged at node level only, by its
controllers' host NQN, and one in the dnv namespace that does not decode is
never judged (`cnagent.md` CN21); and any NQN on the dn that does not decode
is left alone and never judged (`dnagent.md` DN6). Every dm kind of both
roles carries the **sp id first**, which is what lets a sweep group a node's
devices by storage pool without consulting any stored plan (Teardown by
sweep).

### md names

`getShortId` of a cluster id and a node id is the low half of the fnv64a
hash of the two ids, each rendered with `IdKeyFmt` and concatenated. The
slice field of both md names of a slice's group is the group's slice index
with its high bit set when the group is a **meta** group, the plain slice
index otherwise; slice and group fields are two hex digits each. A slice
index stays below that bit, so a data group's slice field is never a meta
group's, and a test fails if `MaxSliceCntPerSp` is raised until a slice
index reaches it.

* `CnMdDevName` of a cluster, cn, sp, slice index, group index and meta flag
  is {short}{sp}{slice}{grp}: the short id of the cluster and the cn in
  eight hex digits, then the sp id, the slice field and the group index,
  with no separators — so that even as the kernel disk name of a named array
  (the name behind an "md_" prefix) it stays within the kernel's disk-name
  limit ("DISK_NAME_LEN"). It names the node path, `MdPath` of the name,
  under /dev/md.
* `CnMdArrayName` of an sp, slice index, group index and meta flag is
  {dnv}-{sp}-{slice}-{grp}, where {dnv} is `DnvPrefix`: the array's mdadm
  `--name`, its superblock name, within mdadm's name limit. Its exact form
  (`CnMdArrayNameGlob`: the prefix, then fields of their fixed lengths,
  bare or after a "homehost:") is what the md assembly mask and the md
  array rule of Components: invocation reference match, so that only the
  agent assembles dnv arrays and no stock rule acts on what a host wrote
  into one. The exact form, not the prefix alone, since a node's own array
  carries its host's name first ("dnv-cn0:0" on a host called dnv-cn0),
  which a match of the prefix would take for dnv's.

The group index is the group's index inside its `meta_grp_list` or
`data_grp_list` (stable: a surviving group is never renumbered, because
groups are appended at the tail and removed only from the tail, by the
drain of a deleting SP, `dnv-worker.md` SPD10, or by the sp worker's
withdrawal of a grown group no array was ever built from, `dnv-worker.md`
AR6). Its two
hex digits bound it, so `GrowSlice` refuses to append to a list that
already holds `MaxGrpCntPerSlice` groups (GrowSlice): the index always fits
its field, and a test fails if the ceiling is raised past what the field
can carry.

A clone meta group (Terminology and object model) has no slice and no
place in a list, so its md names have a form of their own, with two hex
digits "ff" in both the slice and the group field:

* `CnCloneMdDevName` of a cluster, cn, sp and group id is
  {short}{grp}ffff, where {short} is the low half of the fnv64a hash of the
  cluster, the cn and the sp ids, each rendered with `IdKeyFmt` and
  concatenated, in eight hex digits, then the group id and the two fields —
  the length of `CnMdDevName`, so the same disk-name limit holds. The group
  id needs sixteen hex digits and is unique only in its pool, so the sp
  joins the hash rather than taking sixteen digits of its own, which the
  limit has no room for.
* `CnCloneMdArrayName` of an sp is {dnv}-{sp}-ff-ff, in the exact form the
  udev rules match (`common.CnMdArrayNameGlob`) and within mdadm's name
  limit as `CnMdArrayName` is.

Neither form is ever a slice group's name: a slice field is at most the
last slice index of `MaxSliceCntPerSp` with the meta bit, and a group field
at most the last index of `MaxGrpCntPerSlice`, both below "ff", and a test
fails if either ceiling is raised to reach it. Every clone meta group of an
sp has the one superblock name, and two clone meta groups of two sps on one
CN have the same device name only when their short ids are equal and they
hold the same group id. Reason: an array is found by its members' dm names
and told apart by its UUID, never by either name (`cnagent.md` CN12), and
every create and assemble names its members, so a shared superblock name
changes nothing; a device-name collision makes the second group's create
or assembly fail while the first array runs under the name (`cnagent.md`
CN12), a loud failure on one CN, never a silent one.

### NQNs

The NQN kinds are the `NqnKind` constants: `0` DnHost, `1` CnHost, `2`
SideToCn, `3` MigrSrc, `4` Xfer. The fields of an NQN are joined by ":".

| function | layout and use |
|---|---|
| `DnHostNqn` | {nqn}:0:{cluster}:{dn} — the hostnqn a DN uses when it connects out (a migration destination pulling from the source). |
| `CnHostNqn` | {nqn}:1:{cluster}:{cn} — the hostnqn a CN uses toward sides and transfer targets, and toward any other clone source (a migration source is reached by the destination's dn agent, with `DnHostNqn`); also what users put into `Transfer.allowed_hosts`. |
| `SideToCnNqn` | {nqn}:2:{cluster}:{sp}:{leg}:{cn} — the subsystem a side exports to one CN. Keyed by the **leg**, with no dn component: during a migration the leg's source and destination sides sit on two different DNs and export this identical NQN, so the CN's kernel aggregates the two exports into a single nvme multipath namespace and ANA decides which path carries IO (Migration, [D1]). Outside a migration a leg has one side and the subsystem exists once. |
| `MigrSrcNqn` | {nqn}:3:{cluster}:{dn}:{sp}:{migr} — the subsystem the migration source side exports to the destination DN. |
| `XferNqn` | {nqn}:4:{cluster}:{sp}:{xfer} — the subsystem a transfer exports; no node id, so every enabled cntlr of the SP exports the identical subsystem (Transfers) and the destination clone may pull through any of them. The destination SP's user passes it as `Clone.src_nqn`. |

### Agent local-store paths

The agent's persistent state (Common agent rules, Local store) lives as flat
protobuf files under the `--local-store` directory, {prefix} below (default
`DefaultLocalStorPrefix`, a directory that must exist before the agent
starts, `dnagent.md` SH3). The default is not /var/tmp, where the stock
tmpfiles rule of some distributions deletes files that nothing has touched
for weeks: a request's or a chunk's file is written only when the gates
admit it, and read only at startup and by the disk node's format gate over a
blank header (`dnagent.md` DN5), so the file of an object that stays quiet
that long would go while its agent runs, and the next restart would find it
lost. A request whose save failed only at the directory sync is refused, yet
its file then holds it (Common agent rules, Local store). {src_slice_idx}
and {bm_idx} are both rendered with `BmIdxFmt`.

| function | path | content |
|---|---|---|
| `LocalDnPath` | {prefix}/dn-{cluster}-{dn} | the last accepted `SyncupDnRequest`, or a newer refused one |
| `LocalSidePath` | {prefix}/side-{cluster}-{dn}-{sp}-{side} | the last accepted `SyncupSideRequest`, or a newer refused one |
| `LocalCnPath` | {prefix}/cn-{cluster}-{cn} | the last accepted `SyncupCnRequest`, or a newer refused one |
| `LocalCntlrPath` | {prefix}/cntlr-{cluster}-{cn}-{sp}-{cntlr} | the last accepted `SyncupCntlrRequest`, or a newer refused one |
| `LocalMigrBmPath` | {prefix}/migr-bm-{cluster}-{dn}-{sp}-{migr}-{bm_idx} | one received `PushMigrBitmapRequest` chunk (Bitmap push protocol) |
| `LocalDnProbePath` | {prefix}/probe-dn-{cluster}-{dn} | the probe a dn agent's read saves while its store's disk refuses writes, and its store test saves at a fixed interval while it does not (`dnagent.md` DN18); never loaded |
| `StoreFileBootDn` | {prefix}/boot-dn | the kernel's boot id at the dn agent's last start, a wrapped string (`dnagent.md` SH33) |
| `StoreFileBootCn` | {prefix}/boot-cn | the kernel's boot id at the cn agent's last start, a wrapped string (`dnagent.md` SH33) |
| `LocalCnProbePath` | {prefix}/probe-cn-{cluster}-{cn} | the probe a cn agent's read saves while its store's disk refuses writes, and its store test saves at a fixed interval while it does not (`cnagent.md` CN28); never loaded |
| `LocalTornPath` | {prefix}/torn-{cluster}-{cn}-{sp}-{cntlr} | a cntlr's torn marks (`TornMarks`, `cnagent.md` CN14), saved while the cntlr holds one and removed once it holds none |
| `LocalStackTermPath` | {prefix}/term-{cluster}-{cn}-{sp}-{cntlr} | the term a cntlr's primary stack was built under (`StackTerm`, `cnagent.md` CN35), saved when a primary builds under a new term and removed once a standby's sweep left nothing |
| `LocalCloneBmPath` | {prefix}/clone-bm-{cluster}-{cn}-{sp}-{clone}-{src_slice_idx}-{bm_idx} | one received `PushCloneBitmapRequest` chunk (Bitmap push protocol); a clone chunk is addressed by the PAIR, so the name carries two index segments where the migration name carries one |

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
  hence a fresh etcd key space and fresh node-local names — `getShortId`
  (md names), the dm names (dm device names) and the NQNs (NQNs) all fold in
  `cluster_id`; the mdadm superblock names `CnMdArrayName` and
  `CnCloneMdArrayName` alone do not (Naming records that carve-out).
  Leftover keys of a previous incarnation can never be mistaken for the
  new one's, node-local objects are disjoint
  by name apart from that carve-out, and a re-created cluster never inherits
  stale agent state.
* **`creation_epoch` is immutable.** It is not a `CreateClusterRequest`
  field and no RPC updates it; rewriting it in etcd orphans every other key
  of the cluster.

### Key table

| message | key | notes |
|---|---|---|
| `ClusterConf` | {p} cluster_conf {cluster_name} | the only **name**-keyed message; holds `creation_epoch` (the second `cluster_id` input, cluster_id derivation) and the cluster-wide QoS, bdev, bin, alloc, health-check, md check and start hold confs |
| `DnGlobal` | {p} dn_global {cluster_id} | `next_id`, `shard_bucket` |
| `CnGlobal` | {p} cn_global {cluster_id} | idem |
| `SpGlobal` | {p} sp_global {cluster_id} | idem |
| `DnRev` | {p} dn_rev {shard_code} {cluster_id} {dn_id} | watched by dn-role workers; value = `addr_port` + `revision` |
| `CnRev` | {p} cn_rev {shard_code} {cluster_id} {cn_id} | watched by cn-role workers; value = `addr_port` + `revision` |
| `SpRev` | {p} sp_rev {shard_code} {cluster_id} {sp_id} | watched by sp-role workers; value = `sp_name` + `revision` |
| `DnConf` | {p} dn_conf {cluster_id} {addr_port} | includes `location` and `used_meta_units` (Metadata units) |
| `CnConf` | {p} cn_conf {cluster_id} {addr_port} | includes `location` |
| `DnCapacity` | {p} dn_capacity {cluster_id} {bin_idx} {free_ext_cnt} {addr_port} | allocation index (Capacity index keys); value = the copies of `location` and `used_meta_units` [D5] |
| `CnCapacity` | {p} cn_capacity {cluster_id} {free_ext_cnt} {addr_port} | allocation index (Capacity index keys); value = the copy of `location` [D5] |
| `CdcEntry` | {p} cdc {cluster_id} {shard_code} {sp_id} {ss_id} | the shard code is the SP's; watched by dnv-cdc; its `nvme_tr_conf_list` lists the cntlrs of [D18] |
| `SpConf` | {p} sp_conf {cluster_id} {sp_name} | |
| `Cntlr` | {p} cntlr {cluster_id} {sp_id} {cntlr_id} | |
| `Slice` | {p} slice {cluster_id} {sp_id} {slice_id} | groups, legs and sides embedded |
| `ThinDevice` | {p} thin_device {cluster_id} {sp_id} {td_name} | |
| `Subsystem` | {p} subsystem {cluster_id} {sp_id} {nqn} | namespaces embedded |
| `Clone` | {p} clone {cluster_id} {sp_id} {clone_name} | carries `meta_grp`, its clone meta group, legs and sides embedded |
| `CloneBitmap` | {p} clone_bitmap {cluster_id} {sp_id} {clone_name} {src_slice_idx} {bm_idx} | one chunk of source slice `src_slice_idx`'s bitmap, self-positioned at byte `bm_idx` times `CloneBmChunkBytes` within it (Bitmap push protocol); `src_slice_idx` is below `src_slice_cnt`, itself at most `MaxSliceCntPerSp`, and `bm_idx` is below `MaxCloneBmCnt` |
| `Transfer` | {p} transfer {cluster_id} {sp_id} {xfer_name} | |
| `Migration` | {p} migration {cluster_id} {sp_id} {migr_name} | carries `meta_units`, the destination's metadata units, written by `CreateMigration` (Metadata units), and `cutover_pending`, which `CreateMigration` writes set and only the sp worker's cutover clears (Migration) |
| (none) | {p} migration_bitmap {cluster_id} {sp_id} {migr_name} {bm_idx} | one chunk of an older build's migration bitmap, `bm_idx` below `model.LegacyMigrBmCnt`; this design neither writes nor reads it, and `model.EndMigrationIn` deletes it with its migration (Upgrade in lockstep) |
| `Repair` | {p} repair {cluster_id} {sp_id} {rep_name} | its new leg embedded, with its side; listed in `SpConf.repair_name_list` and named by its group's `rep_name` (Repairs) |
| `RetiredLeg` | {p} retired_leg {cluster_id} {sp_id} {leg_id} | keyed by the leg's own id, its side embedded; listed in `SpConf.retired_leg_id_list` and in its group's `retired_leg_id_list` (Retired legs) |
| `SpName` | {p} sp_id_to_name {cluster_id} {sp_id} | reverse lookup for admin and log analysis; needed because `SpRev`, which also carries `sp_name`, can only be addressed with the SP's shard code [D10] |
| `WorkerReg` | {p} worker {role} {seed} | the worker registry; value = the writer's heartbeat `epoch` (unix seconds, informational — liveness is judged by the observer's own clock); refreshed every `--vote-interval`, whose default is `DefaultVoteWorkerInterval`, **no lease**; deleted by its owner on shutdown or fence, or by peers once committed dead (Membership and shard ownership; `dnv-worker.md` VW2, VW4, VW6, VW8 and CM5); the gateway's `ListWorkers` reads the whole registry for the operator (Worker registry) |

An **invariant key** is one the data model guarantees present while its
parent exists: the rev keys, the globals, the record of every object a
conf lists, the `Repair` and `RetiredLeg` records a group's `rep_name` and
`retired_leg_id_list` name — every transaction that creates or deletes one
of those keys changes the group's link and the pool's list with it —, and the
node conf a stored side or cntlr names, which no node delete removes while
the node hosts one. A read that reaches one through
its parent and finds it absent has found a lost invariant: the gateway
answers it `ABORTED` (UNEXPECTED_ERROR → `ABORTED`), or
`FAILED_PRECONDITION` where a `model` operation, the call's deciding STM,
made the read, and never `NOT_FOUND`, which is for an object
the request itself names (`gateway.md` GW7).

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
`SpConf.next_id` counter, which starts at `SpFirstId`. `CreateRepair` takes
one id, the `rep_id`, for a new leg it takes from a retired leg, which keeps
its leg id and side id, and three for a fresh new leg: the `rep_id`, the leg
id and the side id, in that order (Repairs). Thin-device `dev_id`s come from
`SpConf.next_dev_id`, which starts at one (an `ori_id` of zero means "no
origin"), and are never reused, an etcd restore aside (below). A `dev_id` is
also dm-thin's device id, whose width dm-thin limits: no pool hands out one
above `MaxThinDevId` (Thin devices).

The three globals' `next_id` and each pool's `next_id` and `next_dev_id`
are the cluster's **id counters**. After a restore the id step,
`AdvanceClusterIds`, moves each of them far forward, past every id handed
out since the backup unless a counter handed out more than the step moves
it by, as a pool's thin ids can (Clusters).

No `next_id` hands out the largest 64-bit value, because the counter cannot
store the value past it. A call that needs more ids than its `next_id` has
left below that value is refused `FAILED_PRECONDITION` and writes nothing,
and the worker's grow, cntlr replacement and leg repair, whose repair
takes an id and its fresh new leg a leg id and a side id, fail the same
precondition inside their transaction and write nothing either. A pool
whose counter is spent still serves, fails over and drains, since none of
those takes an id. A counter the id step moved onto the largest value
refuses every create that draws from it from then on, and only a restore
moves it back. The refusal sits
at the create and not in the id step, because every create moves a counter
and a raw etcd write can set one; a counter that wrapped instead would hand
out the lowest ids again while live objects hold them.

### Revision keys and the sync fan-out

The rev keys are addressed by **id**:
{p} dn_rev {shard_code} {cluster_id} {dn_id}, and likewise {cn_id} and
{sp_id}. Their values hold the `revision`, which starts at one on creation,
**plus the mutable handle the watching worker needs**: `DnRev.addr_port` and
`CnRev.addr_port` (the agent's gRPC endpoint, the `DnConf` or `CnConf` key
suffix) and `SpRev.sp_name` (the `SpConf` key suffix) [D10]. Rules:

* Any STM that changes agent-visible desired state of a DN, CN or SP bumps
  the matching revision **once**, even if it touched many sub-keys.
* `err_epoch` and capacity-key maintenance never bump revisions: they gate
  control-plane scheduling and, for a cntlr, its place in the discovery
  records ([D18]), whose `CdcEntry` keys dnv-cdc watches directly, so no
  agent needs to hear of either. Nor does a write that changes only a
  DN's `used_meta_units` (Metadata units): no agent reads the count, so a
  DN whose only change is its used units is written and its capacity key
  rewritten, and its revision stays; nor does a write of a retired leg's
  `keep` flag, which no agent reads either (Retired legs,
  UpdateRetiredLegKeep), nor the sp worker's write of a repair's partial
  marks (Retired legs; `dnv-worker.md` AR11). Every `SpConf` or sub-object
  mutation of
  `service Gateway` — RPC specifications bumps `SpRev` unless the RPC's
  spec says otherwise.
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
`location`, and a DN's also a copy of its `used_meta_units`, so a scan needs
no extra point read for a node's failure domain or for a DN's free metadata
units (Metadata units); `DnConf` and `CnConf` are authoritative [D5]. A DN's
value that does not carry the used units reads as nothing used.

**Presence rule.** A node has a capacity key **iff it is currently
allocatable**. The capacity key is absent while any of these holds:

* DN: `side_ptr_list` holds `MaxSideCntPerDn` entries or more; CN:
  `cntlr_ptr_list` holds `MaxCntlrCntPerCn` entries or more;
* `err_epoch` is nonzero (unhealthy);
* `disabled` is set;
* DN: `free_ext_cnt` is below the level of bin 0 (DN bins); CN:
  `free_ext_cnt` is zero.

Whichever STM changes one of those inputs (allocation or free of extents,
pointer-list growth or shrink, a worker setting or clearing `err_epoch`)
also deletes or rewrites the capacity key in the same transaction —
delete-if-present, recreate-when-allocatable (`dnv-worker.md` MD4 implements
the rule). A DN's metadata units are no input of the rule: a DN whose
metadata area is full keeps its key, because it still takes work that
needs no units, and a transaction that changes only its used units
rewrites the value of the key where it is (Metadata units). Consequently
the allocator (Allocation) never has to filter by health or flags:
everything it can see is eligible (it still applies the black and white
lists, location dedupe, the per-SP CN exclusion and, for a DN scan that
asks for metadata units, the floor of free units).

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
cluster is concurrently deleted or recreated. `GrowSlice`,
`WithdrawGrow` and the repair calls whose deciding STM is a `model`
operation — `CreateRepair`,
`FinishRepair`, `CancelRepair`, `TryToAbortRepair`, `DeleteRetiredLeg`,
`ForceStartGroup`, `UpdateGroupOperatorInCharge` and
`UpdateRetiredLegKeep` — are the exceptions:
they make that read in a planning snapshot, `CreateRepair` with a fresh new
leg in a fresh one each round of its candidate unit (`gateway.md` GW5,
GW9). `AdvanceClusterIds` commits one
transaction for its cluster and then one per pool, which take the cluster
id the first one derived (Clusters). `CheckControllerNodeRestore`, a read,
reads the cluster and the node in one snapshot, then each pool in a
snapshot of its own and the thin devices of some pools in a plain range
(Controller nodes). Network calls to agents (`GetDnSize` and
`GetCnSize`, the `Get*Info` behind `Inspect*`, behind the `force` false
proof of the node deletes (Disk nodes, Controller nodes), behind the
`force` false hydration checks of Clones and Migrations, behind
`ForceStartGroup`'s check of the group's array and behind `CreateRepair`'s
read of the bad leg's row (Repairs), the bitmap reads, the inspect of a
group, the status read's calls (Clusters), the restore check's
`GetCnStore`) must happen **outside** the STM, before or after it; when
such a call needs `cluster_id`, a plain pre-read of `ClusterConf` provides
it and the in-STM read stays authoritative.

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
(`ClusterConf.dn_bin_conf.extent_size`, default `DefaultDnExtSize`).
Counts round **down**. A DN's `total_ext_cnt` is the `GetDnSize` reply
divided by `extent_size`, rounded down; the agent already reports the
data-area bytes, the disk size less `DnDataOffset` ([D13]), so no further
subtraction exists. A CN's `total_ext_cnt` is its capacity budget divided
by `extent_size`, rounded down, where the budget comes from `GetCnSize`: a
zero reply takes `DefaultCnCap`, which is `MaxCnCap`, the largest budget, a
reply above `MaxCnCap` is clamped to it, and a non-zero reply below
`MinCnCap` is treated like a zero. Reason for the largest: a budget is a
limit an operator sets on purpose, and one left unset should not cap a
cluster unseen; the capacity read names the budget when it binds (Clusters,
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

Input: `candExt`, the free extents each candidate needs; `candUnits`, the
free metadata units each candidate's clone-metadata area must still have,
zero for no floor (Metadata units); `candCnt`, how many candidates are
wanted; the black and white lists of `addr_port`s of the `NodeSelector`
(an empty white list admits every DN, and the black list always excludes,
even a white-listed DN); and `excludeLocs`, the `location`s the caller
already occupies. Health, flags, fullness and side-count eligibility are
already enforced by key presence (Capacity index keys).

1. Start the taken locations as `excludeLocs` (empty for every operation
   Per-operation allocation leaves on the plain scan), and the candidates
   as none.
2. Pick the smallest bin b whose range can hold `candExt`, skipping every
   bin whose next level is at most `candExt`. For bin b through bin 3:
   range-scan that bin's `DnCapacity` keys **descending**, largest free
   first; for each DN, stop this bin when its free count is below
   `candExt`; skip the DN when the lists filter it out, when its capacity
   value leaves it fewer free units than `candUnits`, or when its
   `location` is already taken; else it joins its `location`'s equals at
   its free count. The DNs of one free count lie next to each other in the
   bin, a run: where the run ends — at the next free count or at the end
   of the bin — take each `location` that has equals in the run, in the
   order the scan met them, as taken, and one of its equals, drawn at
   random, as a candidate; return as soon as `candCnt` candidates are
   collected. The skip for want of units passes over one DN and never ends
   the bin, because the key order says nothing about units, and it comes
   before the DN joins its location's equals, so a DN without room neither
   shuts a DN of its location that has room out of the scan nor is drawn.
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

The same as Finding DN candidates but without bins, without the draw and
without `candUnits`, a location's first CN in key order being its
candidate: one descending scan over the cluster's `CnCapacity` keys, with
the taken locations seeded from `excludeLocs` (which every CN pick of
Per-operation allocation fills, at tier 1, with the `location`s of the SP's
other cntlrs); it skips black-listed, non-white-listed and
duplicate-location CNs and CNs that already host a cntlr of the same SP.
The draw spreads a machine's disks, and a controller node has none; a CN
counts no metadata units, since no copy keeps its metadata there. A cntlr
pick for a pool that holds subsystems — CreateCntlr and the worker's cntlr
replacement (`dnv-worker.md` AR7) — also black-lists the CNs of the cntlrs
of every other pool of the cluster that holds a subsystem of an NQN the
pool holds (`model.SharedNqnCnAddrs`, read from the cluster's pool records
outside the STM). Reason: such a CN holds one kernel subsystem for the NQN,
which only one pool's cntlr at most built and which no cntlr changes while
both are there (`cnagent.md` CN16, A shared NQN).
A pool create holds no subsystem yet, and a subsystem committed in another
pool after the read is met by the cn agent's own refusal.

### Per-operation allocation

* **CreateStoragePool — CNs.** The CN picks come first, before the DN
  scans, so that those know where the primary is; when both would refuse,
  the CN scan's refusal is the answer. `candExt` is the sum of `ext_cnt`
  over **all** groups of the SP; `requiredCnt` is one and `candCnt` is
  `alloc_conf.cn_batch_size`; repeat `cntlr_cnt` times, a random pick that
  is then black-listed. The first pick is the cntlr the STM makes primary.
  Placement is **two-tier**, as for CreateMigration
  below: **tier 1** also excludes the `location`s of the CNs picked so far,
  and **tier 2** rescans without that exclusion (the black list still
  applies) when tier 1 yields no candidate — so the cntlrs of one SP land in
  distinct failure domains as long as a domain none of them holds yet has a
  CN with room, and a cluster with fewer such domains than `cntlr_cnt`
  still places them when it has `cntlr_cnt` CNs with room. The picks'
  locations come out of the scan itself ([D5]).
* **CreateStoragePool — DNs.** For every group to create (per slice, one
  meta group and one data group): `candExt` is that group's `ext_cnt` — the
  initial **data** group of each slice uses `init_ext_cnt`, and the initial
  **meta** group of each slice always one extent, the first rung of the
  meta ladder (GrowSlice). `requiredCnt` is the legs per group — one under
  `RedundNone`, `MaxAllocLegPerGrp` under `RedundMdRaid1` (`dnv-worker.md`
  SPD1) — and the scan width `candCnt` is `requiredCnt` times
  `alloc_conf.dn_batch_size`. Get candidates (Finding DN candidates); fewer
  than `requiredCnt` is `RESOURCE_EXHAUSTED`; pick `requiredCnt`
  **randomly** from the list; add the picked DNs to the black list; continue
  with the next group. The growing black list means every leg of the SP
  lands on a distinct DN. The groups are scanned in the order the STM mints
  them (`gateway.md` GW15), per slice the meta group first, and a short
  group of the plain scans never sends the scan back to an earlier pick
  (only a pick whose capacity key moved reruns the scan, `gateway.md` GW9,
  and a short group of the preferred scans below reruns every pick as the
  plain scans): a group the plain scans leave short refuses the whole
  create, though another draw for an earlier group could have left it
  room, so a cluster that could hold the pool can refuse a create that a
  repeat then builds (`csi.md` CSI11).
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
  controller node would refuse, every time, a `RedundMdRaid1` pool with
  more legs than two of its machines have disk nodes. So the preference
  never refuses a create the plain scans place.
* **GrowSlice** — like the DN flow for exactly one group, the new one. Its
  black list is seeded with the request's own `NodeSelector.black_list` and
  nothing else, and the gateway never appends to it: one scan-and-pick
  round serves the whole group, so a brand-new group normally scans against
  an empty list, and its legs still land on distinct DNs because the
  taken-locations rule of Finding DN candidates already left the candidate
  list they are drawn from with one entry per DN and per location. DNs that
  already carry another group of the slice or SP stay allowed on purpose: a
  grow spreads the new group, it does not avoid the slice's existing ones.
  Meta-group sizes follow the meta ladder (GrowSlice).
* **CreateClone** — like the DN flow for exactly one group, the clone's
  clone meta group: `candExt` is `CloneMetaGrpExtCnt`, `requiredCnt` the
  legs per group of the SP's redundancy, as for CreateStoragePool's groups.
  The request carries no `NodeSelector`, so the black list is empty, and no
  location is excluded: the taken-locations rule of Finding DN candidates
  puts the legs in distinct locations, and fewer candidates than
  `requiredCnt` is `RESOURCE_EXHAUSTED`. The DNs that already carry the
  pool's other groups stay allowed. Reason: the clone meta group is a new
  group, and a preference against the pool's own DNs would make a small
  cluster refuse a clone it has room for. No CN is a candidate: the clone
  meta group is in no cntlr's footprint (Terminology and object model). The
  STM drops the picks as a changed candidate when the cluster id or the leg
  count is no longer the one the scan was drawn for, as CreateStoragePool's
  does (`gateway.md` GW9).
* **CreateMigration** — one DN; `candExt` is the group's `ext_cnt` and
  `candUnits` the migration's metadata units (Metadata units); the
  black list starts with the group's DNs, those of every leg and side of
  the group (below), and with every DN whose stored `host_name` is the
  source DN's (Migrations), which do not join the locations below.
  Placement is **two-tier**, because a black list of `addr_port`s excludes
  DNs and not failure domains: **tier 1** scans with the `location`s of
  those same DNs excluded as well (they seed `excludeLocs`, so a DN merely
  *sharing* a domain with a leg is skipped too); when tier 1 yields fewer
  candidates than `requiredCnt` — the DNs the operation must actually
  place, never the oversampled `candCnt` — **tier 2** rescans without the
  location exclusion (the black list still applies), so a cluster with too
  few domains places the destination instead of refusing. Tier 2's
  candidates are **merged behind** tier 1's rather than replacing them, so a
  distinct-domain DN tier 1 did find is never dropped by a tier-2 scan that
  fills `candCnt` out of the excluded domains. A tier-2 candidate whose
  `location` tier 1 already offers is left out: each scan makes its own
  draw among a location's equals (Finding DN candidates), and the merged
  list keeps one DN per location, as each scan's does. The resulting
  same-domain placement is visible in the stored topology; it is not
  logged separately.
  The locations are read before the STM, which is sound because `location`
  is immutable (Disk nodes) and because the STM drops the pick when the
  group, as the STM reads it, has gained a DN since the read the scan was
  planned from (the scan and the STM then re-run from a fresh read of the
  group, Migrations; `gateway.md` GW9): a side hung off the group meanwhile
  is the only way the set of domains to exclude can grow. That re-check,
  like the in-STM re-validation of the pick itself, stays address-based.
  The STM also drops a pick whose DN's record no longer has the
  migration's units, as every pick with a unit floor is dropped (Metadata
  units).
* **CreateRepair** — a fresh new leg is one DN, with the same black-list
  seeding from the group's DNs and the same two tiers as CreateMigration,
  but no DN passed over for its host name, since a new leg is no second
  side of a leg, the request's
  `dn_selector` filtering the scan, and no unit floor: a new leg takes no
  metadata units. It is planned in every round from a fresh read of the
  group and of its DNs' locations, and its deciding STM,
  `model.CreateRepair`, is handed the DNs that read held: it drops the
  pick as candidate changed when the group, as the STM reads it, holds a
  DN outside them — a migration destination hung off it since — and when
  the pick was deleted, disabled or otherwise taken out of allocation, or
  left short of extents, since the scan (Repairs; `gateway.md` GW9). The
  scan's black list and first-tier locations come from that read, so a DN
  the group gained since could put the pick on its DN or in its failure
  domain. A new leg taken from a retired leg allocates nothing: its side
  keeps its extents on its DN, which must hold no leg of the group but the
  bad leg, so that the group's legs sit on different DNs after the finish.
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

A group's DNs, the set those placements keep a new side out of and judge
their gain check against, are the DNs of every side of its legs and of
the new leg of its repair, which its `rep_name` names;
the model's checks that a group holds or gained a DN read the same set.
Reason: a new leg becomes a leg of the group at its finish, and a group's
legs must sit on different DNs after every finish (Repair).

Free-extent bookkeeping happens in the same STM as the pick: each leg's DN
loses the group's `ext_cnt` from its `free_ext_cnt`, and each cntlr's CN
the sum of `ext_cnt` over all the groups of the SP's slices, the footprint,
which counts no clone meta group (Terminology and object model); the
capacity keys are maintained per Capacity index keys; a delete reverses
both. A migration's metadata units are booked the same way, in the
transactions Metadata units names.

A DN's `free_ext_cnt` moves only with its side pointers: the transaction
that takes a side's extents from the DN adds the side's pointer to its
`side_ptr_list`, the one that gives them back removes it, and either one
bumps the DN's `DnRev` (Revision keys and the sync fan-out);
`CreateDiskNode` starts the count at the total, with an empty list and the
first revision. One revision of a DN therefore has one free count, which
is what the dn role's compare of a disk node's own count with its record
rests on (`dnv-worker.md` RW13).

### Metadata units

A migration's dm-clone keeps its metadata in a **metadata area** of the
node that builds it, the [D13] clone-metadata area of its destination's DN
(Disk node), which is handed out in whole units of `DnCloneMetaUnit`, each
copy holding one contiguous run of them. The control plane counts the units
it has charged to every DN, so that the gateway refuses a copy a DN has no
room for instead of letting the DN build it, fail and report an error. A
clone keeps its dm-clone metadata on its clone meta group (Terminology and
object model), whose sides are DN extents counted as any group's are, so no
unit is counted for a clone, and a CN counts none.

**The formula.** The units a copy needs are the dm-clone superblock,
`CloneMetaBaseBytes`, plus one byte per region, rounded up to whole units —
one byte where dm-clone's bitmap needs one bit, a generous bound. A region
is one pool block, so the regions are the copy's bytes over `block_size`,
rounded down: a copy smaller than one block needs one unit, and a copy of
one region or more at least two. The copy's bytes are the moved group's
`ext_cnt` times the cluster's `extent_size`. `common.CloneMetaUnits` is the
one implementation: the gateway charges a migration by it, and the dn agent
sizes a migration's run by it (`dnagent.md` DN13). It rounds up
`common.CloneMetaBytes`, the same budget in bytes, which the bound of a
clone meta group computes over the destination td's `size` and compares
unrounded with the data a side of the group holds (Clones). Reason: one
owner of the arithmetic, so what the control plane counts is what a DN
takes, and the bound of a clone meta group is the same budget.

**The ceiling.** A DN's ceiling is its clone-metadata area in units,
`DnCloneMetaUnitCnt`. It belongs to the node and is shared by every
migration charged to the node, across every SP on it, so `MaxMigrCntPerSp`
bounds none of it.

**The counters.** `DnConf.used_meta_units` counts the units charged to the
DN. A migration's own units are written on its record as
`Migration.meta_units` by the create and never change: every later
transaction reads them there, so a release gives back exactly what the
create charged. `CreateMigration` charges the destination DN the
migration's units in the transaction that creates it; `FinishMigration`
and `CancelMigration` release them from it in theirs.

A release stops at zero. A write that changes only a DN's used units bumps
no revision (Revision keys and the sync fan-out). The sp drain releases no
units: an SP that still lists a migration cannot be deleted (Storage
pools). Reason: this is how the free extents are kept — each change books
its own units in its own transaction, and nothing walks the SPs to add
them up.

**The scan skip.** The value of a DN's capacity key carries a copy of its
`used_meta_units` (Capacity index keys, [D5]), and a scan given a floor of
free units passes over a DN whose value leaves it fewer — the ceiling less
the used units, none once they reach it (Finding DN candidates). The
gateway's `CreateMigration` asks for the migration's units; every other scan
asks for none (Per-operation allocation). The capacity key proves a pick's
free extents and nothing about its units, since a write that changes only
units leaves the key where it is, so the deciding transaction checks the
room again on the DN's record: a pick that has filled up since the scan is a
changed candidate (`gateway.md` GW9), and the next round's scan passes it
over. A call whose scan comes up short because of the floor — the same scan
without it would have found enough DNs — is refused `RESOURCE_EXHAUSTED`
with a message saying no node has metadata room. Units are no input of the
presence rule: a full DN keeps its key, because it still takes work that
needs no units — the legs of a new SP, a grow, a repair's new leg, a clone
meta group. Reason: a refused node writes nothing, so a scan
that read only free extents would pick it again in every round, and the
index already carries what a scan needs.

**Contiguous runs.** A migration's units stay one contiguous run of its
DN's area, taken first fit, so an area whose free units lie in runs too
short can refuse a migration the count allowed, and so can a DN whose
sweep has not yet freed a run the count already gave back (a release can
commit before the DN tears the copy down, Teardown by sweep: those of
`FinishMigration` and `CancelMigration` commit before the DN learns of the
change). That refusal is a wait, not a fault: the dn agent reports the
waiting destination's rows `RES_STATUS_PROVISIONING`, their details saying
that the copy waits for metadata room and carrying the area's own text,
which sets no health epoch (Live-state reporting), and once a run comes
free a read names the side, so the converge the worker's re-send brings
takes the run (`dnagent.md` DN13, DN16). An area that did not answer, and a run larger than the
whole area, which can never fit, read `RES_STATUS_ERROR`. Reason: no disk
format change; the count keeps the refusal rare, and as provisioning it is
harmless. A migration destination takes its run before it zeroes
(Migration).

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
  Reason: dnv serves and tests NVMe over TCP only; an agent hands a DN's
  or a clone source's `tr_type` to the kernel with every connect, and the
  kernel matches the transport's name exactly, so "TCP" fails every
  connect; and dnv-cdc renders no other words into a discovery log entry
  (`cdc.md` DS3). A conf stored before the rule keeps its words (Known
  limits).
* NQNs (every NQN field but the `nqn` of `DeleteNamespace` and
  `DeleteSubsystem`, below): at most `MaxNqnLength` bytes, no "..", and a
  match for `ValidNqnPattern` — "nqn.", a date, a lower-case domain, a ":"
  and a suffix of letters, digits, ".", "_", ":" and "-". The pattern
  leaves out "/" and whitespace, and ".." is refused beside it, because a
  subsystem's NQN and an allowed host's each name a configfs directory. The
  pattern requires a ":" after the domain part, so the well-known discovery
  NQN, `NvmeDiscoveryNqn`, can never validate — `CreateSubsystem` needs no
  separate rejection for it.
* A subsystem's NQN must in addition lie outside the dnv namespace where a
  user picks one, `CreateSubsystem.nqn`, and where a transfer is built on
  one, `CreateTransfer.ori_nqn`: an NQN that starts with `NqnPrefix` and a
  ":" (`IsDnvNqn`, NQNs) is `INVALID_ARGUMENT` there. The agents attribute
  a subsystem by parsing its NQN (Teardown by sweep), so such a name would
  be judged as one dnv minted: the cn agent would never sweep one shaped
  like a side export's NQN after `DeleteSubsystem`, and would sweep one
  shaped like a transfer NQN naming another SP of this cluster as that SP's
  transfer export while a host still uses it. `CreateClone.src_nqn`, in
  turn, may lie in the dnv namespace only when it decodes as a transfer NQN
  (`XferNqn`, `IsCloneSrcNqn`; another SP's, NQNs), and the cn agent's
  cntlr gate holds a stored clone to the same rule (`cnagent.md` CN8): the
  cn agent removes a clone source once its clone has gone only when it is a
  transfer of this cluster, judged by its NQN, or a transfer of another
  cluster or one in no dnv namespace, judged at node level by its
  controllers' host NQN (`cnagent.md` CN21), so any other source in the dnv
  namespace would stay connected for good. Host NQNs
  (`Transfer.allowed_hosts` carries `CnHostNqn`s) and the `nqn` of
  `UpdateSubsystemHosts`, `CreateNamespace`, `UpdateNamespaceDev` and
  `UpdateNamespaceSuspended`, which address an existing subsystem, take
  only the NQN rule above. A subsystem already stored in the dnv namespace
  can therefore still be updated if its NQN passes the NQN rule, and
  emptied and deleted in any case (next bullet); only a transfer cannot be
  built on it. The rule does not change how the cn agent judges such a
  subsystem, though (Teardown by sweep). When its NQN decodes to nothing,
  the cn agent attributes it by a claim alone: while a cntlr request it
  holds names the subsystem, the subsystem is that cntlr's SP's, so the
  sweep — the only remover of a namespace that left `ns_list` (`cnagent.md`
  CN21) — removes a namespace `DeleteNamespace` takes out of it, and the
  whole subsystem at `SP_LEVEL_DISABLE` (SpLevel). One that decodes as any
  dnv kind other than a transfer of this cluster, such as one shaped like a
  side export's NQN, is never attributed, claimed or not. Such a subsystem,
  and one that decodes to nothing once no cntlr request the agent holds
  names it — after `DeleteSubsystem`, or when that cntlr leaves the CN — is
  removed by no sweep of the cn agent, nor is a namespace in it: a
  namespace `DeleteNamespace` takes out of one that decodes stays enabled
  on every CN that had it, and the cn agent leaves its nvmet subsystem
  there, still linked to that CN's port and holding every namespace it
  still has. Each such namespace keeps its ns-dev open, so that SP's sweep
  on that CN stops at the ns-dev layer on every pass and leaves the SP's
  unwanted objects in every lower layer in place (Teardown by sweep); once
  that cntlr or the SP is deleted, that is the rest of that SP's stack on
  that CN. And one that decodes as a transfer NQN of this cluster naming
  another SP is still swept as that SP's transfer export while a host uses
  it.
* `DeleteNamespace.nqn` and `DeleteSubsystem.nqn` take neither rule, only
  the length check: non-empty and at most `MaxNqnLength` bytes. Each names
  an exact subsystem key, and a string no subsystem is stored under is
  `NOT_FOUND` there. A subsystem stored under an NQN these rules refuse —
  for example an upper-case domain, a "+" or "@" in the suffix, "/", "..",
  whitespace, or the dnv namespace — can therefore still be emptied and
  deleted, and its SP after it (`DeleteStoragePool` refuses while
  `nqn_list` is non-empty, Storage pools); the bullet above says what the
  CNs keep of one in the dnv namespace. For an NQN that fails the NQN rule
  this is the only path that accepts such an NQN: every other RPC that
  names such a subsystem refuses it with `INVALID_ARGUMENT`.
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
  rule below, which also names the two stored messages it exempts), save
  `md_check_conf.interval_days` and `start_hold_conf.seconds`, whose zero
  in a present message turns the md check, or the start hold, off (below). The list `count` is different: it reaches no
  create RPC and is stored nowhere — the
  paged list RPCs resolve it per request, cut one page with it and throw it
  away (page_token; `gateway.md` GW4). The bounds and the defaults are
  constants of `common/constants.go`, save the stripe's default, which
  follows a cluster's block and, for a pool, its cluster's stored stripe
  and its slice count (below), and a clone's hydration defaults, which are
  the dm-clone target's own:
  * `dn_bin_conf.extent_size`: `MinDnExtSize` to `MaxDnExtSize`, a whole
    number of `DnExtSizeUnit`, default `DefaultDnExtSize`. Reason
    for the unit: a disk node builds a side's device from its runs of
    extents, each run floored to sectors on its own while the side's upper
    devices are sized whole, so at a size that is not a whole number of
    sectors the runs of a side of two or more runs can sum a sector or more
    short of the side, as the size and the runs' extent counts fall, and
    the kernel refuses its upper tables, and at a whole number of sectors
    that is not one of 4 KiB the runs miss the 4 KiB physical blocks; the
    unit puts every run on whole sectors and on a 4 KiB physical block, and
    no caller sends another size. A cluster's extent
    size never changes, and no reader judges a stored one (Known limits);
  * `alloc_conf.dn_batch_size`: `MinAllocDnBatchSize` to
    `MaxAllocDnBatchSize`, default `DefaultAllocDnBatchSize`, and
    `alloc_conf.cn_batch_size` likewise with `MinAllocCnBatchSize`,
    `MaxAllocCnBatchSize` and `DefaultAllocCnBatchSize`;
  * `dm_pool_conf.data_block_size`, a power of two:
    `MinDmPoolDataBlockSize` to `MaxDmPoolDataBlockSize`, a pool's own block
    at most `MaxNvmeTcpCmdBytes` as well (the block's bound below), default
    `DefaultDmPoolDataBlockSize`. `MaxDmPoolDataBlockSize` is the bound a
    clone source's block is held to (Clones);
  * `dm_pool_conf.low_water_mark_pct`: no bounds; default
    `DefaultPoolLowWatermarkPct`, which a zero selects. It is never
    rejected: a value above 100 is accepted and switches the auto-grow of
    Automatic reactions **off** (`pb/schema.proto`); the agent then passes
    a zero `low_water_mark` to the thin-pool table — no dm events;
  * `dm_raid0_conf.stripe_size`, a multiple of `MinDmRaid0StripeSize`:
    `MinDmRaid0StripeSize` to `MaxDmRaid0StripeSize`. A cluster's default
    is the conf's `data_block_size`, at most `MaxDmRaid0StripeSize`
    (`model.DefaultStripeSize`). Reason: a whole aligned block written in
    one request then reaches one slice's dm-thin unsplit, and dm-thin skips
    the zero fill of a block one write covers whole ([D15]); and one aligned
    host block is one pool block for a discard (Known limits). A pool that
    names no stripe takes its cluster's stored stripe, whether or not it
    names a block (Storage pools), narrowed to the largest power of two
    whose product with the pool's slice count is within the stripe's
    product bound below (`model.FitStripe`), and a stripe that already fits
    is kept. So a cluster's stored stripe is the largest a pool that names
    none takes, and a pool whose block is smaller than the stripe it would
    take names its stripe too, or is refused. Reason for the narrowing: a
    cluster's stored stripe cannot tell a stripe its operator named from the
    default it stored, so refusing an inherited stripe would refuse every
    pool that names none and whose slice count times the cluster's stripe
    is over the bound; powers of two keep the narrowed stripe a divisor of
    every block at least as large, as the geometry rules require of every
    stripe. A pool whose
    narrowed stripe is below its block gives up the two gains of the
    reason above (Known limits). A stripe the request names is never
    narrowed: the operator asked for it, and the bound below judges it;
  * `redund_md_raid1.bitmap_chunk_block_cnt`: `MinChunkBlockCnt` to
    `MaxChunkBlockCnt`, default `DefaultChunkBlockCnt`;
  * the `DmCloneConf` hydration pair, of a clone and of a migration alike:
    `hydration_threshold` from one to `MaxCloneThreshold` and
    `hydration_batch_size` from one to `MaxCloneBatchSize`; defaults
    `DefaultMigrThreshold` and `DefaultMigrBatchSize` for a migration and,
    for a clone, the dm-clone target's own (below);
  * the four `EventThreshold` thresholds, in seconds — `primary_unhealthy`,
    `cntlr_unhealthy`, `side_unhealthy` and `leg_unhealthy`: any non-zero
    value, no maximum; defaults `DefaultPrimaryUnhealthy`,
    `DefaultCntlrUnhealthy`, `DefaultSideUnhealthy` and
    `DefaultLegUnhealthy`;
  * `EventThreshold.leg_fast_io_fail_tmo`, in seconds, the fast IO fail
    timeout every leg connection of the pool is made with (`cnagent.md`
    CN10; Known limits, the entry on a disk node that dies):
    `MinLegFastIoFailTmo` to `DefaultNvmeFastIoFailTmo`, default
    `DefaultNvmeFastIoFailTmo`;
  * `health_check_conf.dn_interval`, `cn_interval`, `side_interval` and
    `cntlr_interval`, in seconds: `MinHealthCheckInterval` to
    `MaxHealthCheckInterval`, default `DefaultHealthCheckInterval`;
  * `md_check_conf.interval_days`, the days between two md checks of a
    group (The md check): at most `MaxMdCheckDays`, zero for no check;
    a `CreateClusterRequest` without the message gets
    `DefaultMdCheckDays`, and one with it keeps its value, zero included;
  * `start_hold_conf.seconds`, how long from an agent's start the worker
    holds its verdict on the agent's objects while the agent answers that
    it is starting (`dnv-worker.md` HL8): at most `MaxStartHoldSeconds`,
    zero for no hold; a `CreateClusterRequest` without the message gets
    `DefaultStartHoldSeconds`, and one with it keeps its value, zero
    included;
  * the list `count`: at most `MaxListCnt`, default `DefaultListCnt`.
* **Geometry rules.** Beyond the bounds above, `CreateCluster` and
  `CreateStoragePool` hold the geometry of the `bdev_conf` they store to
  four rules (`INVALID_ARGUMENT` otherwise), each refusing up front what
  dm-thin, dm-clone, mdadm or `CreateClone` would otherwise refuse, or mdadm
  mishandle, only once an SP with that geometry exists, and then for ever,
  because an SP's stored geometry never changes (Storage pools).
  `data_block_size` is a power of two: `MinDmPoolDataBlockSize` is the unit
  dm-thin demands of its block, so a power of two at or above it is a
  multiple of that unit, and the block is the dm-clone region of every
  clone into the SP and of every migration of one of its sides (Clones,
  Migration), which dm-clone refuses unless it is a power of two.
  `stripe_size` is a multiple of `MinDmRaid0StripeSize` and at most
  `MaxDmRaid0StripeSize`, and `data_block_size` is a multiple of
  `stripe_size` — the source rules of raid0 bitmap math that `CreateClone`
  enforces (Clones); under a power-of-two block that makes the stripe a
  power of two too. Under `redund_md_raid1` the md bitmap chunk,
  `bitmap_chunk_block_cnt` times `data_block_size` bytes (Group on-leg
  layout: meta region, data region, health block), is a power of two, which
  mdadm demands of `--bitmap-chunk`, and at most `maxMdBitmapChunk`, the
  largest chunk mdadm turns into bytes without overflowing the signed int it
  keeps the chunk in. That ceiling follows mdadm's source: the next power of
  two overflows that int, the one after it wraps
  it to zero, which mdadm then refuses, and md stores the chunk as a 32-bit
  byte count. So every SP created under these rules is a legal clone
  source, and its block is a region dm-clone takes wherever the SP is the
  destination of a clone or a migration. A zero member is unset here as
  well, so a request is judged by a rule between two members only when it
  sets both; every rule is then judged again on the `bdev_conf` the create
  RPC stores — `CreateCluster`'s resolved against the constants and, for
  the stripe, the block,
  `CreateStoragePool`'s merged over `ClusterConf.bdev_conf` and resolved,
  an inherited stripe narrowed (Storage pools) — because only that message
  shows what an omitted member becomes. An SP therefore cannot inherit a
  member these rules refuse, even from a cluster whose stored conf breaks
  them. An SP whose stored geometry
  breaks them keeps it, and no RPC judges a stored SP's `bdev_conf` against
  them: `CreateClone` still refuses one whose stripe or block breaks the
  source rules of raid0 bitmap math as a source, and one whose
  `data_block_size` is not a power of two still fails, at its dm-clone,
  every clone into it and every migration of one of its sides.
* **The stripe's product.** `CreateStoragePool` holds a pool's
  `stripe_size` times its slice count, the slice count after its default,
  to at most `MaxNvmeTcpCmdBytes`, the most data one NVMe/TCP command may
  carry to a node's kernel target (`INVALID_ARGUMENT` otherwise). A stripe
  the request names is judged before any read, the message naming the
  product, the bound, the reason and the largest stripe that fits
  (`model.FitStripe` of the named stripe); an inherited stripe is narrowed
  to fit (the stripe bullet above) and never refused; and the merged conf
  is judged again, as the guard of what is stored. Reason: the product is
  the optimal IO size dm-stripe reports for every volume of the pool,
  nvmet passes it to the host, and a host lets one request grow to it where
  it is over the host's own default largest request, while nvmet over TCP
  refuses a command that carries more than the bound with an IO error that
  is not retried (Known limits). A refusal and not a warning, since a
  larger product gives hosts IO errors on the kernels in use; the bound is
  the kernel's, not a dnv setting. `CreateClone` holds a clone's dm-clone
  to the same bound (Clones). A stored pool whose product is over the bound
  keeps it, as it keeps the rest of its geometry, and no RPC judges it but
  `CreateClone`, which refuses a clone into or out of it wherever its
  dm-clone would report more (Clones; Known limits).
* **The block's bound.** `CreateCluster` and `CreateStoragePool` hold
  `data_block_size` to at most `MaxNvmeTcpCmdBytes` (`INVALID_ARGUMENT`
  otherwise), the message naming the block, the bound and the reason.
  Reason: the block is the region of every migration of one of the pool's
  sides, and that migration's dm-clone reports at least one region as its
  optimal IO size (Clones), which its export passes to the controller
  node's leg path; that path then lets one request grow to the block,
  which the disk node's kernel refuses over TCP above the bound (Known
  limits). It is judged with the geometry rules: on the request, so a
  block the request names is refused before any read, and on the conf the
  create stores. A block a pool inherits from its cluster is refused, never
  narrowed, the message saying the block is the cluster's and to name one:
  only a cluster created before the bound stores a larger block, and a
  narrowed block would change the pool's md bitmap chunk in bytes and the
  geometry its operator chose. So such a cluster refuses every pool create
  that names no block, every create of the CSI driver included, since a
  storage class names no block (`csi.md` CSI12). A pool stored
  before the bound keeps its block, as it keeps the rest of its geometry:
  `CreateClone` refuses every clone into it (Clones) and `CreateMigration`
  every migration of one of its sides (Migrations). Reason for refusing the
  migration rather than warning: a refusal keeps the pool's IO from the
  commands the kernel refuses, by default. So no call moves a healthy leg
  of such a pool in place: a repair replaces only an unhealthy leg, or one
  whose row the primary's report marks of another identity (Repairs), and
  a `RedundNone` pool has no repair. The way out is to
  move the pool's volumes into a new pool within the bound, by a transfer
  in the old pool and a clone in the new one (Transfer + clone = cross-SP
  live migration), which the old pool's block does not stop:
  `CreateTransfer` judges no geometry, and `CreateClone` holds a source's
  block to `MaxDmPoolDataBlockSize` alone, beside the clone's optimal IO
  size (Clones; Known limits).
* **The md bitmap's room.** Under `redund_md_raid1`,
  `CreateStoragePool` holds the md bitmap chunk to at least the smallest
  chunk mdadm takes for every group the pool can make (`INVALID_ARGUMENT`
  otherwise): the first meta group of one extent, which is also the size
  of every clone meta group in the pool (Clones); each group the meta
  ladder adds, up to its cap (GrowSlice); and the data group of
  `init_ext_cnt` extents, which every data grow repeats. A group's size
  here is its data region, `data_blocks` times `data_block_size` (Group
  on-leg layout: meta region, data region, health block), the size of its
  md array. mdadm 4.5 (`super1.c`) gives the internal bitmap of a 1.2 array
  it creates a fixed room by that size alone, whatever room the data offset
  leaves: 4 KiB up to 8 GiB of data, 64 KiB above that, 128 KiB from
  200 GiB plus 64 KiB on. Less the bitmap's 256-byte superblock, the room
  holds one bit per chunk and one more, so a chunk of `C` bytes fits a
  group of `D` bytes when `D/4096 + 1`, divided by `C/4096` and rounded up,
  is at most `(room - 256) × 8`, and mdadm refuses a smaller chunk ("Given
  bitmap chunk size not supported"); the lab confirmed it with mdadm 4.5
  on both sides of the two steps between the rooms and of one chunk's
  edge in the 4 KiB room. Every group is judged, not the largest alone:
  the room grows in steps, so a smaller group can need a larger chunk than
  a larger one. Reason: an SP's geometry and its cluster's `extent_size`
  never change, so a first group mdadm refuses leaves the pool unbuilt,
  and a grow whose group mdadm refuses fails at its md create, for ever,
  while the thin pool fills and runs out of data space, or its metadata
  fills and turns it read-only. The message says, as the geometry rules'
  does, that it concerns the conf merged over the cluster's, and that the
  chunk count is the cluster's when the request names none; it names the
  group that needs the largest chunk, its data bytes, mdadm's room and
  that chunk, and the smallest `bitmap_chunk_block_cnt` that fits every
  group, or says that none within its bound does at this block, so a
  larger block or fewer extents is needed. It is judged on the conf the
  create stores, before the scans and once more in the deciding STM,
  there after the STM's `ClusterConf` is validated, as the geometry rules
  are. The default chunk, `DefaultChunkBlockCnt`
  blocks of the default 1 MiB block, fits groups up to about 127 TiB. A
  pool stored before the rule keeps its chunk.
* `EventThreshold.leg_unhealthy` must be greater than
  `EventThreshold.side_unhealthy` after the defaults above are resolved
  (`INVALID_ARGUMENT` otherwise): the leg repair of Automatic reactions
  fires on the side threshold when the DN itself looks dead and on the leg
  threshold when only the cntlr's path is bad, so the leg threshold is the
  longer wait by construction (`dnv-worker.md` AR8).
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
* `EventThreshold.leg_fast_io_fail_tmo`, when it is not zero, lies in its
  range above (`INVALID_ARGUMENT` otherwise), whatever the cluster's
  intervals; a zero is no value set and is judged by nothing, so a create
  that leaves it out is never refused. The range only shortens the window
  of the default: a longer one would hold a write at a dead leg past the
  time a host's own "nvme_core.io_timeout" may fire and the host retries,
  which is queueing dnv does not do, and a bound drawn from the check
  interval would sit below the default at the shortest interval and have
  no ceiling at the longest. No value turns the window off: the kernel
  would then hold a dead leg's IO for as long as the disk node stays away.
* `qos_ratio` must be all zero: a `QosRatio` with `strict` set or a
  non-zero `bytes_per_iops` or `bytes_per_bps` is `INVALID_ARGUMENT`, and
  an absent or all-zero one is stored as sent. Nothing enforces QoS
  (Controller node, common), so a stored non-zero ratio would only mislead
  whoever reads it back. The rule judges the request alone: no reader
  refuses a stored ratio, whatever it holds, since a worker that refused a
  cluster's stored conf would send no syncup to any node or pool of that
  cluster (`dnv-worker.md` RW9).
* `bdev_feature_list` must be empty (`INVALID_ARGUMENT`
  otherwise); `RedundConf` accepts only `redund_none` and
  `redund_md_raid1`.
* `ClusterConf.creation_epoch` is never user input — no request message
  carries it, `CreateCluster` stamps it (Clusters) and no range check
  applies. It is in unix nanoseconds, not the unix seconds of `err_epoch`.
* **Defaults are resolved once, at the create RPC, and the stored conf is
  concrete.** The rungs are `gateway.md` GW11's; an SP's stored conf is
  none of them, being the geometry later RPCs compute with. Where a member
  has no default its proto3 zero stands and keeps meaning
  "unset" (`qos_ratio`, Controller node, common) — but a defaultable member
  is settled on the **write** path and never again: `CreateCluster`
  resolves a `ClusterConf` (Clusters) and `CreateStoragePool` an SP's
  `bdev_conf` (Storage pools), and the resolved message is what lands in
  etcd (`gateway.md` GW11 carries this out). Order inside that RPC is
  load-bearing: the bounds above are checked on the **raw** request, where
  a zero still means "give me the default", and only the accepted request
  is resolved — resolving first would make every bound check a tautology.
* A zero read back **out of** etcd is therefore invalid, not "unset".
  Every reader refuses the object rather than substituting (the next
  bullet's exempt messages and an `md_check_conf` or `start_hold_conf`
  zero aside): the gateway
  with `ABORTED` (UNEXPECTED_ERROR → `ABORTED`), the worker by skipping that
  object's pass (one Error record, nothing sent, retried next round;
  `dnv-worker.md` RW9, RW14 and AR1), an agent by refusing the `Syncup*`
  (Common agent rules). Two reasons, both about geometry rather than
  tidiness: a consumer that forgets to resolve computes with zeros instead
  of failing, and a stored zero pins the geometry to whatever default the
  **reading** binary carries — so changing a constant would re-geometry
  live storage pools and move the bin ladder every capacity key was written
  under (DN bins). There is no compatibility shim, `md_check_conf` and
  `start_hold_conf` aside (next bullet): a cluster whose stored conf holds
  zeros is refused loudly
  and must be recreated.
* Two stored messages are deliberately exempt, because they are policy
  timers and knobs rather than geometry — nothing is formatted or addressed
  with them: `EventThreshold` is stored exactly as sent (so an operator
  reads back what they asked for) and resolved member-wise when read
  (Automatic reactions; the sp worker resolves `leg_fast_io_fail_tmo` as it
  builds the `SyncupCntlr` request, `dnv-worker.md` RW16), and the
  `DmCloneConf` hydration pair is stored as
  sent too — the sp worker resolves a migration's as it builds the
  `SyncupSide` request (`dnv-worker.md` RW15), while a zero in a clone's
  simply leaves the dm-clone target's own default in place (Clones).
  `md_check_conf` is a policy knob too, but not exempt: `CreateCluster`
  resolves it, an absent one to `DefaultMdCheckDays` and a present one as
  given, its zero included (`gateway.md` GW11). Its read differs as well:
  its zero, or its absence in a conf a build before the md check stored,
  is no corruption but no check (The md check), and the stored-conf
  validator refuses only a value above `MaxMdCheckDays`.
  `start_hold_conf` is one too, resolved the same way, an absent one to
  `DefaultStartHoldSeconds`. Its zero is no hold, while its absence in a
  conf a build before the hold stored reads as `DefaultStartHoldSeconds`
  (`model.ResolveStartHoldSeconds`), so such a cluster keeps a hold; the
  stored-conf validator refuses only a value above `MaxStartHoldSeconds`.
* `CmdSoftTimeout` and `CmdHardTimeout` bound the shell commands an agent
  runs, a child blocked in an uninterruptible kernel wait aside, and a cn
  array build runs under `MdBuildTimeout` in place of the first
  (`dnagent.md` SH15). A command
  they end did not answer: its resource reports `RES_STATUS_ERROR` with
  the command's output in `details`, cut to the row text cap (Live-state
  reporting), never an absence (`dnagent.md` SH15).
  The CSI node plugin bounds its connects and its discovery reads the same
  way, never a disconnect; a command the bound ends is a failed call, and a
  connect is then judged by what sysfs shows (`csi.md` CSI14).
  `osclient.md`, RunCommand, owns the two signals and the caveat.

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
SPD5).

### Clusters

**CreateCluster** — the only RPC that computes `cluster_id` without
reading `ClusterConf` first, because it is the RPC that mints
`creation_epoch`.
Errors: `ALREADY_EXISTS` if the `ClusterConf` of `cluster_name` exists or
any of the `DnGlobal`, `CnGlobal` and `SpGlobal` of the `cluster_id`
exists (the hash-collision guard), checked inside the STM;
`INVALID_ARGUMENT` when `dn_bin_conf`'s shifts are set to anything that is
not a ladder (DN bins — all four zero asks for the default and is
accepted), when `dn_bin_conf.extent_size` is not a whole number of
`DnExtSizeUnit` or `data_block_size` is over the block's bound (Common
validation), when the resolved `bdev_conf` breaks a geometry rule of
Common validation (a member the request omitted is judged as its
default, its constant or, for the stripe, the stripe its block gives, and
the message says the defaults were filled in), or when
`qos_ratio` is not all zero (Common validation).
Defaults: the defaults of Common validation for every `ClusterConf`
member, applied **here** and stored concrete — `ClusterConf` is
write-once, so this is the only chance its members ever get to be
resolved (Common validation; `gateway.md` GW11). The stored stripe is the
largest a pool that names none takes: such a pool takes it narrowed to its
slice count (Common validation). `creation_epoch` is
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
the request omitted meets them only as its default: its constant or, for
the stripe, the stripe its block gives. One STM creates `ClusterConf` (the
**resolved** members plus the stamped `creation_epoch`), and `DnGlobal`,
`CnGlobal` and `SpGlobal`, each at its first `next_id` with every
`shard_bucket` entry zero (Globals: id allocation + shard buckets). Reply
`cluster_id`. Nothing downstream resolves again, save the start hold of a
conf a build before the hold stored, whose absent `start_hold_conf` reads
as `DefaultStartHoldSeconds` (`model.ResolveStartHoldSeconds`): a zero read
back out of this key is corruption and is refused, not substituted, save an
`md_check_conf` zero, which means no check, and a `start_hold_conf` zero,
which means no start hold (Common validation).
`ClusterConf` is **write-once**: `qos_ratio`, `bdev_conf`, `dn_bin_conf`,
`alloc_conf`, `health_check_conf`, `md_check_conf` and `start_hold_conf`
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
more ids than a cluster hands out between a backup and its restore, while a
pool that creates and deletes thin devices can hand out more thin ids than
`ThinIdStepStride` (Known limits). On a cluster that was not restored it
only skips ids. It carries no token.
Errors: `NOT_FOUND` cluster; `ABORTED` if a global key is missing;
`FAILED_PRECONDITION` when a `next_id` cannot move by `IdStepStride`
without wrapping, the message naming the counter.
Action: one STM reads `ClusterConf`, derives `cluster_id`, and moves the
`next_id` of `DnGlobal`, `CnGlobal` and `SpGlobal` by `IdStepStride`. Then
a keys-only range of the cluster's `sp_conf` prefix, outside any STM,
lists its pools, and one STM per pool moves the pool's `next_id` by
`IdStepStride` and its `next_dev_id` by `ThinIdStepStride`, never past the
first thin id above `MaxThinDevId` and never backward; a pool deleted
since the range is skipped. A counter that holds zero moves from its first
value. The globals move first, so that a pool created while the step runs
draws an `sp_id` above every old one and needs no step of its own. One
transaction per pool keeps every transaction small whatever the pool
count: one transaction over every pool of a cluster of
`MaxSpCntPerCluster` pools would pass `EtcdMaxTxnOps` (Cardinality
limits). No revision moves, since no agent reads a counter (Revision keys
and the sync fan-out). A call that fails part-way leaves what it moved
moved and is run again, which moves every counter once more. Reply the
`cluster_id` and the number of pools moved.

**GetClusterCapacity** — the capacity read: what a cluster can still place
for pools of one shape, and the records that answer is computed from; the
one answer for capacity, which the layer above reads (`csi.md` CSI11).
Errors: `INVALID_ARGUMENT` for a shape no `CreateStoragePool` takes — a
`leg_cnt` above `MaxAllocLegPerGrp`, a `cntlr_cnt` above
`MaxCntlrCntPerSp`, a `slice_cnt` above `MaxSliceCntPerSp` — judged before
any read; `NOT_FOUND` cluster; `ABORTED` for a stored conf its validator
refuses (Common validation) and for a missing `SpGlobal`.
Defaults: a zero `leg_cnt` takes the legs of the cluster's stored
`bdev_conf`, a zero `cntlr_cnt` `DefaultCntlrCntPerSp` and a zero
`slice_cnt` `DefaultSliceCntPerSp`, as `CreateStoragePool` takes them.
Action: no STM. A plain `ClusterConf` read derives `cluster_id` and the
stored conf is judged, since the answer counts disk nodes by its bin ladder
and turns extents into bytes by its extent size; a plain `SpGlobal` read
gives the pool count, the sum of its shard buckets, pools being deleted
included; then two plain ranges, the cluster's `dn_conf` prefix and its
`cn_conf` prefix, run outside any STM, as the paged lists' ranges do
(page_token): a transaction cannot range, and the reply is a figure, not an
invariant, so the reads may straddle a write, and a node created or deleted
between them is a change such a read is allowed to straddle. The reply
carries `cluster_name` defaulted, the cluster's `extent_size`, one entry
per node keyed by `addr_port` — for a disk node its `location`, `disabled`,
`err_epoch`, `total_ext_cnt`, `free_ext_cnt` and the count of its side
pointers; for a controller node the same with the count of its cntlr
pointers — and the space answer for the shape, computed from those records
(`model.ClusterSpaceOf`):

* the counts as resolved, and the pool count;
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
  reached: the smaller of two bounds. On the disk side, the largest size
  whose disk nodes, those with at least that many free extents, pass the
  location count above for every group of the pool at that size; on the
  controller side, the free extents of the controller node that would carry
  the last cntlr, the cntlr-count-th fullest, over the slice count, rounded
  down, less the meta group's extent. With every disk node in a location of
  its own this is the worst case over the gateway's draws, where the
  earlier groups take the fullest disk nodes (Per-operation allocation);
  where a location holds several disk nodes, a draw can still leave a data
  group short of locations, the create is refused, and a repeat can build
  it.

The answer is an estimate, as its records are: `free_ext_cnt` is the
ledger's count, which moves only with the node's pointers (Per-operation
allocation), so a side charged but not yet provisioned, both sides of a
migration, a repair's new leg, a retired leg and a side awaiting its drain
step all count as used; the shares treat free space as divisible, while a
group takes whole extents on one disk node per leg, and every leg of a pool
takes a disk node of its own, so where a few disk nodes hold most of the
free space, pools of small groups use the disk nodes up before the space
and place less than the share; and a cntlr charges its
controller node the pool's footprint, so a cluster's room is bounded by its
controller nodes' budgets (Size → extents) as well as by its disk nodes.
The read ranges and decodes every node record of the cluster and replies
an entry per node, and at the debug log level the etcd door logs each
record it decodes (`log.md`, etcd), so on a cluster at the node ceilings
this is a heavy read meant for an occasional poll, not a hot path.

**GetClusterStatus** — the status read: what is wrong in a cluster, a page
of pools at a time, computed at the read from etcd and the latest reports
of the pools' primaries and of their candidate standbys. It stores nothing and writes nothing; a pool's
detail is the inspects'.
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
record that does not decode. Each pool
of the page is loaded as the sp worker loads it, in a snapshot of its own
(`dnv-worker.md` MD3), and its primary's latest report is read with one
`GetCntlrInfo`, beside one of each enabled standby with no health epoch,
the failover's candidates, and a `GetSideInfo` of each migration's
destination past its cutover; no other standby and no other side is
called, so their trouble shows by their health epochs, and their inspects
give the rest. A pool's rows are:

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
  call; a stored conf the sp worker refuses, a `bdev_conf` the readers
  refuse or a group whose counts give its sides no length to zero
  (`dnv-worker.md` AR1); a level above read-write;
  a disabled primary, whose row adds that no failover follows while none
  of its cntlrs is enabled, or while the pool's level is one at which the
  worker runs no reaction, `SP_LEVEL_NO_THINPOOL` and above
  (`dnv-worker.md` AR3);
* a slice's thin pool whose row reads OK and whose status line says it is
  out of data space, or read-only without needs_check, that is out of
  metadata space, whatever its grow;
* a grow of a slice past its mark that the worker cannot run, by the
  checks of the sp worker's grow in their order (`dnv-worker.md` AR6): a
  pending grow, a data grow the pool's volumes do not need and a grow the
  disk nodes have room for are not listed; a full group list, the
  metadata ceiling, a slice with no data group, a controller node short of
  budget and no disk node with room are;
* a grow that waits: the newest grown group of a kind of a slice has a
  leg whose every side is not `provisioned`, and its `grow_epoch` lies
  more than the pool's `side_unhealthy` before the read, whatever the
  pool's use; the row names the group and WithdrawGrow. It reads etcd
  alone, so a pool with no report lists it too; a group with no
  `grow_epoch`, made by a pool's create, a clone or a grow before the
  field, is not timed, and a pool at `SP_LEVEL_NO_THINPOOL` or above,
  where WithdrawGrow refuses, lists none;
* a report row that reads `RES_STATUS_ERROR`, a leg's row with an identity
  reason, a subsystem's or a transfer's subsystem row that reads
  `RES_STATUS_PENDING`, which a host taken off its list that keeps its
  connection gives, and under which the primary's converges make the
  subsystem dark, save a namespace whose move fails (`cnagent.md` CN33),
  or, with `RES_REASON_SHARED_NQN` and a text of its own, a subsystem whose
  NQN a cntlr of another pool on the node names too (`cnagent.md` CN16, A
  shared NQN), and a clone's row that waits for its source, or whose copy
  serves while its source reads a fault (Live-state reporting);
* a health epoch of a cntlr, a leg, a side, a clone meta group's leg or
  side, a repair's new leg or its side, or a retired leg's side; a leg's
  row is one row with its sides' epochs, its report row and the bad blocks
  md records on its member;
* a group whose array is not whole, unless every leg of its list that md
  does not hold in sync has a row of its own; a group whose add the primary
  refuses; the operator in charge of a group's repair; a forced-start mark
  that stands, whose clear, a step of the worker's pass (`dnv-worker.md`
  AR13), waits while the worker runs no pass for the pool, and whose text,
  over a running array the primary's reading names no start of the mark
  for, says that it acts at the array's next stop (`cnagent.md` CN12);
* an open repair, with its stage, what the primary's report says it waits
  for and who acts next: for a created one, the primary, then the worker's
  stage move (`dnv-worker.md` AR11), a step of the worker's pass, which
  waits while the worker runs no pass for the pool; for a started or an
  aborted one, the worker's drive step for a repair of the worker's in a
  pool whose reactions run, and otherwise the operator's cancel or finish
  — for an operator's repair, and for a worker's in a pool at a level that
  stops reactions or one whose pass the worker refuses, under a stored
  conf the pass refuses or with a record the pool's lists name missing
  (`dnv-worker.md` AR1, AR3, MD3) — save in a pool whose revision key is
  absent, which leaves the pool no worker and which the gateway's cancel
  and finish read first and refuse without (`gateway.md` GW6), so there a
  started or an aborted repair, the worker's or the operator's, waits for
  the key; and, outside such a pool, it says when a worker's repair's
  finish is refused because every retired leg of the group carries keep at
  the bound (Repairs), since the steps that bound's text names, a keep's
  clear and a retired leg's delete, are refused without the key too;
* a migration whose cutover is pending, with the primary's path row to
  the new side, and, while the primary's pool row of the leg's slice does
  not read OK with a status line that keeps a host's discards, that fact
  (`dnv-worker.md` RW18), and past its cutover one whose copy is whole and waits for
  its finish (in a pool whose revision key is absent, for the key, which
  the gateway's finish reads first and refuses without), whose copy row
  reads `RES_STATUS_ERROR`, or whose destination gives no reading of its
  copy — a copy that runs is not listed;
* a clone being deleted, its one row standing for its teardown: the read
  lists none of the primary's rows of it, of its meta group, of its legs
  or of its repairs' new legs, none of those legs' health epochs, none of
  its repairs and none of its group's rows and marks, while the health
  epochs of its group's retired legs, until the drain's final step deletes
  them, and the report's path rows are listed as in any pool; its drain
  runs ahead of the pass's gates (`dnv-worker.md` CLD7), so of the cases
  that stop the pass three alone hold it: a cluster conf the worker cannot
  use, missing from its cache or not valid, which fails the drain's final
  step (`dnv-worker.md` CLD7) and which no row shows, since the read does
  not see the worker's cache and answers `ABORTED` itself on a stored conf
  that does not validate; an absent revision key, which leaves the pool no
  worker and which the clone's row names; and a missing record the drain's
  last step reads, the repair its group names or a retired leg its group
  lists (`dnv-worker.md` CLD9, MD6), which that record's lost-record row
  names while the clone's row says nothing of the wait;
* a torn thin device (Thin devices);
* a candidate standby whose latest report reads `RES_STATUS_ERROR` on every
  leg of a group of its slices or of a clone not being deleted, one row per
  such group (`model.UnreachedGroups`), which the failover passes over
  while another candidate stands once two reports in a row at its plan's
  revision read so (`dnv-worker.md` AR5), so a row after one such report
  can name a standby the failover would still choose; and, of the
  candidate standbys that reach a leg of every group, or of all where none
  does, each whose latest report reads more legs in error
  (`model.ErrorLegs`) than another's, one row naming both counts, which
  the failover passes over too, the read comparing as AR5 does but for a
  refusing agent's, which only the worker knows, for one report standing
  for two, and for the controller nodes' health epochs, which AR5 reads
  and the read does not, and leaving out of that comparison a reply with no
  report and a report whose sweep left a stack; a standby whose call fails
  gives no row.

A pool's rows are ordered by what they say — lost records, the report,
the pool, its thin pools' space, their error rows and grows, its cntlrs'
health, its legs, its groups, its repairs, migrations and clones, its other
report rows, its torn devices, its standbys that reach no leg of a group
or read more legs in error than another — so that a leg's row comes before every
group's, and a node's fault shows by the legs it holds before the groups
they touch; then oldest first. At most
`MaxStatusRowPerSp` rows of a pool are listed, then one row that counts the
rest. A row carries its pool, its kind, its object in words and as ids and
names, the status of the report row it shows, its reason, its text cut to
the row text cap (Live-state reporting) and its age where a time records
it: a report row's by the node's clock, a health epoch's and a
registration's by the gateway's, and a waiting grow's from its group's
`grow_epoch`, by the clock of the gateway or the worker that grew it. No record holds the time of a repair, a
migration, a clone, a lost record or a refused grow, so such a row carries
an age only where it shows a report row: a pending cutover's path row, a
clone's row of its source's fault. The reply carries the defaulted
name, the rows, the token, the count of pools read and the gateway's clock
at the read. The read bounds its agent calls per request (`gateway.md`
GW20): a node that does not answer costs one agent budget per read, and
under a client's deadline a page ends early rather than answering nothing:
a pool whose work the read's own deadline cut is left for the next page,
the token going before it, save the page's first, which is kept, so that a
page always moves on; there each read the deadline cut, and no other, says
the read's time ran out. A healthy cluster at rest lists nothing; a change
in flight lists itself while it runs: a pool just made, or a cntlr just
made its primary, whose agent holds no state or observation of it yet, a
primary just disabled until its failover, a migration whose cutover is
pending, an open repair, and a pool or a clone being deleted until its
drain ends. A standby just made lists nothing, as its agent holds no
report of it yet. Reason: computed at the read, with no status key, nothing can go
stale and no write path gains a write; it lists what an operator acts on;
and the cap keeps a page within `GrpcMaxMsgSize` (Known limits).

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
a member left blank (Common validation), or if the
reported disk size yields a `total_ext_cnt` below one;
`FAILED_PRECONDITION` when the request names no `location` and the host
name `GetDnSize` reports is no valid `location` — empty, as from an agent
older than the field or a failed read, too long, or outside the name rule
of Common validation, as the kernel's `(none)` of a machine never named —
the message saying to pass a `location`; `ABORTED` if the
`DnGlobal` is missing or `GetDnSize` fails.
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
reports that name. Two machines that report one name are one location,
and no migration moves a side from a DN of one to a DN of the other, since
the stored `host_name` takes them for one kernel (Migrations): a
new group still never has two legs in it, but a repair's new leg, a
migration's destination and a pool create's first preference find no
other location sooner, and their second tier can then place a leg on the
machine of the group's other leg or of the primary (Per-operation
allocation; Known limits). So every machine needs a host name of its own:
a `location` naming the machine keeps the failure domains apart, but two
machines that report one name still get no migration between their disk
nodes. A disk node or
a controller node v0.1.0 created with no `location` keeps its `addr_port`
as its `location`, a failure domain of its own and not its machine's, as
no code rewrites a stored `location`: only emptying, deleting and creating
the node again puts it in its machine's location. No RPC
changes a node's `location` after creation, so a `location` read outside a
transaction never goes stale — the premise of the location reads of
Per-operation allocation.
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
equal to `total_ext_cnt`, and the reported host name as `host_name`, kept
for the migration's pass-over of the source's machine, Migrations, and
never changed, empty when the agent's read failed and for `localhost`,
`localhost.localdomain` and `(none)`); write the `DnCapacity` key at the computed
`bin_idx` iff the node is allocatable (Capacity index keys); write the
`DnRev` key with the first revision and `addr_port` set to the node's
endpoint — its appearance makes the owning dn worker start syncing and
health-checking the node; update `DnGlobal`. Reply `dn_id`. Later changes
to `disabled` go through `UpdateDiskNodeDisabled` below (and
`UpdateControllerNodeDisabled` for CNs, Controller nodes).

**DeleteDiskNode** —
Errors: `NOT_FOUND` cluster or dn; `FAILED_PRECONDITION` while
`side_ptr_list` is not empty, with `force` too (move the legs off by a
migration or a repair, or delete the owning SPs or clones first; a retired
leg's side counts, and the message names `DeleteRetiredLeg`, with the
dnvctl command that runs it, as the way to free one, Retired legs); `FAILED_PRECONDITION`,
without `force`, while the node's agent does not prove the node clean
(below); `ABORTED` for a missing `DnGlobal`, a stale `DnRev` token, or,
without `force`, a node that changed during the proof.
Action: without `force`, a planning snapshot makes every check of the
deciding STM first, so a refusal about the request or the store comes
before any agent call; then, outside any STM, one `GetDnInfo` asks the
node's agent for its latest observation of the node, which proves the node
clean only when its code is zero, an observation exists, its revision is
the node's stored `DnRev` revision, and its disk counts are present and
show an empty volume table — no side record, every extent free and every
clone-metadata unit free. The code alone proves no empty table: while an
export of a pool reads young, the sweep keeps a dropped side's device and
record and names neither (`dnagent.md` DN6, An sp waits for its exports),
and counts are sent only from a table the agent has confirmed as this
node's (`dnagent.md` DN18), so a node whose disk is failed or foreign
never reads clean. A revision below the stored one is a desired state the
agent has not applied, so the sweep that empties the node may not have
run; one above it is an agent that holds a newer state than etcd, as
after an etcd restore. An agent that does not answer proves nothing. The
refusal passes the agent's code and details on, the details cut to the
row text cap (Live-state reporting), and names `force`. Then the
deciding STM makes the checks again and requires the cluster id, the
`dn_id` and the `DnRev` revision the planning snapshot read, whatever the
token: a token-less delete would otherwise take a node whose state moved
during the call, or one deleted and created again at the address, for the
one the agent proved. With `force`, one STM and no agent call: the node
goes with what its agent still holds. The STM reads the `DnConf` (for the
`dn_id` and `shard_code` the id-keyed `DnRev` key is built from), deletes
the `DnRev` (the worker stops the node's syncups and check rounds and
sends no last syncup, `dnv-worker.md` SW3), the `DnConf` and the
`DnCapacity` key if present (Capacity index keys), and decrements the
node's `shard_bucket` entry of `DnGlobal`. Reply `dn_id`. Reason for the
proof: a node deleted before its agent has swept keeps every device,
export and record the sweep had not removed, with no worker left to send
the syncup that removes them. The agent keeps the node's request in its
local store and converges it again at every start (`dnagent.md` DN2): after
a clean delete that is the empty node, its port and the disk's header;
after a forced one, everything the stored request still names, exports
included, over extents the cluster counts as free. No code removes an
nvmet host entry, which `EnsureSubsystem` makes for each allowed host: a
deleted node's machine keeps the entries of the hosts its exports let in,
and every machine that exported to the node keeps the entry of the node's
host NQN (`operations.md`, Remove a node). And the disk's header still
names the node, so the agent refuses the disk as a foreign one under any
new node id (`dnagent.md` DN5). To add the disk again, once no side device
or clone-metadata wrapper maps it (`dnagent.md` DN5), in this order: stop
the agent, zero the disk's header block, delete the dn agent's files of
its local store (the dn kinds `StoreKindDn`, `StoreKindSide`,
`StoreKindMigrBm` and `StoreKindDnProbe`, `dnagent.md` SH6), never the
files of a cn agent that shares the
folder (`dnagent.md` CM2), start the agent, and create the node (etcd
backup and restore; `operations.md`, Reuse a disk from an old node). An
agent started with the old store would format the blank disk under the old node id
(`dnagent.md` DN2) or, while that store holds a provisioned
side its stored node still lists, refuse to format it (`dnagent.md` DN5).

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
alone, reads the disk's block counters at the call (`dnagent.md` DN16),
and return its `revision`, `DnInfo`, stamp and those counters; an agent still starting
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
  zero.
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
  request in its local store (`cnagent.md` CN2).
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
  `Slice`, `Clone` and `Repair` records and the `RetiredLeg` record of
  each retired leg its counted groups list, the `Cntlr` record of the row's
  cntlr when `cntlr_id_list` names it, and its `Migration`, `Subsystem` and
  `Transfer` records (MAY_BREAK, below), and the
  thin devices of such a pool in one range of their prefix outside any
  STM. Reply: the
  held nodes with their revisions, the restored node's id and revision,
  and a row per cntlr a held node's pointer list names and per cntlr the
  restored node names that the agent does not hold, each with the pool's
  `sp_id`, the `cntlr_id`, the node, the pool's name, the held and the
  restored revision, the held role and NQNs, whether the restored node
  names the cntlr, the largest side id and the count of sides of the held
  and, for a pool held ahead, of the restored layout, whether the held
  request lacks the side id of a retired leg, a verdict, and for a row
  read MAY_BREAK one text for each of its causes (`break_reason_list`). A verdict is
  the cntlr's: a standby can hold an older request than its primary, and
  its lists then name as lost a thin device deleted later. A pool is read
  from its row, on any controller node, with the highest held revision,
  the cntlr the worker told last; a row behind, not loaded or not held
  holds nothing of the pool to read.
  * SAME: the held revision is the restored one: what this cntlr was told
    does not change.
  * OLDER: the held revision is above it, over the same set of sides, and
    none of the causes MAY_BREAK lists below holds. The
    restore loses every change of the pool since the backup, and the
    layout stands. The row lists the thin devices lost, each with its thin
    id and whether that id is at or above the pool's `next_dev_id` as the
    id step left it (etcd backup and restore), so that a new volume of the
    pool can take it again (Known limits, A restore can hand out a pool's
    thin ids again), and the thin devices of the restored pool the agent
    does not hold, deleted since, which come back as records: one whose
    thin id the primary's sweep has deleted reads as a lost thin id with no
    data until deleted again (`cnagent.md` CN14), and one whose thin id the
    pool still holds comes back working (etcd backup and restore).
  * MAY_BREAK: as OLDER, with one of the causes below, the first of which
    is another set of sides, so the restored layout may break. The set counts every place a side sits: every leg of the
    slices' meta and data groups and of the meta group of each clone that
    is not latched, the clones the worker sends a cntlr (`dnv-worker.md`
    CLD5); the new legs of each open repair whose parent group is one of
    those, the repairs the worker sends a cntlr; and the side of each
    retired leg those groups list, which sits outside the group's legs, by
    its side id: the worker carries each retired leg's side id in the cntlr
    request (`retired_leg_id_to_side_id`), the agent keeps it with the
    request (`cnagent.md` CN32), and the check reads it from the restored
    `RetiredLeg` record. Side, leg and group ids come from one counter per
    pool, which only counts up. So a side made after the backup — by a
    grow, a repair, a migration or a clone — raises the largest side id,
    in a group's legs or retired with its leg; a side removed after it — by
    a finished or a cancelled migration, a cancelled repair's fresh new
    leg, a withdrawn grow, a deleted or given-back retired leg or a drained
    clone — lowers the count unless a side was also made; and a repair's
    finish, which moves its new leg into its group and the bad leg to the
    retired legs, a retired leg taken back as a repair's new leg, and one
    the repair's cancel gives back as a retired leg move a side inside the
    set, which stands and reads older. A
    held request that lacks the side id of a retired leg its groups list,
    as one from a worker before `retired_leg_id_to_side_id`, marks its row
    (`held_side_ids_incomplete`) and reads may break when held ahead, since
    its largest side id can miss a side made after the backup and retired
    since. Three changes since the backup keep the set of sides and give
    MAY_BREAK too, read from the restored records beside the held summary
    (`cnagent.md` CN32), since each makes a node serve otherwise than the
    restored state says once the workers start (etcd backup and restore):
    a `Migration` of the pool whose `cutover_pending` the restored state
    holds set, since the cutover may have run since the backup and the
    controller node's request does not carry it; a held role of the row's
    cntlr, `primary`, other than the restored `Cntlr` record's, a cntlr
    that `cntlr_id_list` does not name being no primary; and a namespace
    the restored state holds and does not park, by the rule of `cnagent.md`
    CN16 over its `Subsystem`, `Transfer` and `Clone` records, the clones
    the worker sends a cntlr, that the held request keeps parked
    (`parked_ns_id_list`) or does not hold at all (`ns_id_list`), deleted
    since the backup, as at the end of a move to a pool of another etcd
    (Transfer + clone = cross-SP live migration). Each cause gives one text
    in `break_reason_list`, in this order: the set of sides, a missing side
    id, the pending cutovers, the role, the parked namespaces and the
    deleted namespaces; a text names its migrations by name and its
    namespaces by `ns_id`, and each is cut to the row text cap; a row read RECORD_LOST carries none. The
    verdict is cautious: a migration made after the backup and not yet cut
    over gives it, although its source side still holds every write, and
    so does a cutover pending at the backup that has not run since, and a
    held summary with no `ns_id_list`, from an agent before the field,
    reads every restored namespace as deleted. One case it does not see: a
    cutover the worker made after the backup, whose new revision reached
    the sides and not yet the cntlrs when the failure came, the cntlrs
    still holding the backup's revision,
    leaves every row read SAME (`dnv-worker.md` RW14 sends the cntlrs a
    new revision only after the sides apply it).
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
    request of it: the startup reload skipped its file (`cnagent.md` CN2),
    the agent refused every request of it, at its gates or for a failed
    save (`dnagent.md` SH5), or the request never arrived. The node's
    request names a cntlr before the cntlr's first syncup (`cnagent.md`
    CN8), and the worker holds a cntlr's syncup until the pool's sides
    apply the state, for up to one interval (`dnv-worker.md` RW14), so a
    cntlr made just before the failure, often of a pool made after the
    backup, can read not loaded.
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
    pool held ahead a `Slice`, `Clone`, `Repair`, `RetiredLeg`, `Cntlr`
    (the row's, when `cntlr_id_list` names it), `Migration`, `Subsystem`,
    `Transfer` or thin device record, a name of `td_name_list` with no
    record among them —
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
default below, as `cntlr_cnt` does); when `init_ext_cnt` is zero; when a
group is too small to hold its own meta blocks (Group on-leg layout: meta
region, data region, health block; `model.GroupBlocks` refuses a group
whose total blocks do not exceed its meta blocks) — the data group of
`init_ext_cnt` extents, or the fixed one-extent meta group when the
cluster's `extent_size` holds that few `data_block_size` blocks — or when
`init_ext_cnt` times `extent_size` overflows a uint64; when
`cntlid_slot_list` has duplicates, values at or above `CnCntlidSlotCnt`,
or fewer entries than `cntlr_cnt`; and for any violation of Common
validation in `bdev_conf` or `event_threshold`, the `bdev_conf` geometry
rules being judged on the merged conf the SP stores as well, and
`primary_unhealthy` against the cluster's `cntlr_interval` (step 2); and
when a `stripe_size` the request names times the slice count is over
`MaxNvmeTcpCmdBytes`, judged before any read (Common validation, the
stripe's product); and when `data_block_size` is over
`MaxNvmeTcpCmdBytes`, a named one before any read and an inherited one on
the merged conf, whose message says the block is the cluster's (Common
validation, the block's bound); and, under md-raid1, when the md bitmap
chunk is smaller than mdadm takes for one of the groups the pool can make
(Common validation, the md bitmap's room).
Defaults: `cntlr_cnt` is `DefaultCntlrCntPerSp`; `slice_cnt` is
`DefaultSliceCntPerSp`; `cntlid_slot_list` is every slot below
`CnCntlidSlotCnt`; `bdev_conf` is taken member-wise from
`ClusterConf.bdev_conf`, whose stripe is stored concrete (Clusters), then
from the constants, a stripe the request does not name then narrowed to
the slice count (Common validation) (a `redund_conf` unset in
both the request and the cluster conf means `redund_none`; dnvctl defaults
it to `redund_md_raid1` on the CLI). What is stored is the result of that
merge, every defaultable member
concrete (Common validation), which is why resolution runs after the
merge and never before it (`gateway.md` GW11). `event_threshold` is stored
as sent and resolved when read (Common validation, Automatic reactions).
Action:
1. Pre-STM: apply the request-level defaults above (`cntlr_cnt`,
   `slice_cnt`, `cntlid_slot_list`) — the substituted `slice_cnt` is the
   one everything below is built from, so a defaulted SP has
   `DefaultSliceCntPerSp` slices in `slice_id_list` and that many `Slice`
   keys. Plan the groups: per slice one **meta** group of one extent (the
   first rung of the meta ladder, GrowSlice), then one **data** group of
   `init_ext_cnt` extents, in that order — **extent counts only**. The
   groups' `meta_blocks` and `data_blocks` are not computable yet: the
   on-leg layout needs the resolved `bdev_conf` and the cluster's stored
   `extent_size`, which step 2 is the first to hold (Common validation).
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
   that pre-read, an inherited stripe narrowed: the result gives the scan
   its leg count, and the geometry rules, the stripe's product and, at
   the pre-read's `extent_size`, the md bitmap's room judge it
   right there (`INVALID_ARGUMENT`, and the
   message says it concerns the merged conf: a member the request omitted
   is inherited, and only the merge shows whether it meets the ones the
   request set), so a request whose merge breaks a rule is
   `INVALID_ARGUMENT`, not `RESOURCE_EXHAUSTED`, even while the cluster
   lacks the DNs or CNs the scan would need. The primary threshold of
   Common validation is judged next, against that pre-read's
   `cntlr_interval`, for the same reason. Then, in the STM's order, a
   plain read that finds the `sp_conf` key is `ALREADY_EXISTS`, so a
   create re-sent for a pool that took the cluster's last place is told
   that its pool exists, and last before the scan, a plain read of
   `SpGlobal` whose `shard_bucket` sum is at `MaxSpCntPerCluster` is
   `RESOURCE_EXHAUSTED`, a count ceiling answered ahead of the scan
   (`gateway.md` GW9), and one whose sum is below it but whose `next_id`
   has no id left is `FAILED_PRECONDITION` (Globals: id allocation + shard
   buckets). The STM's own checks of the name, the count and the counter
   below still decide, since only they see a pool created after these
   reads. In the STM, in this order:
   merge and resolve `bdev_conf` against the `ClusterConf` this
   transaction read, an inherited stripe narrowed as before, **before any
   id is minted**, and refuse the picks right there if the leg count or the
   `cluster_id` moved since the scan; the geometry rules, the stripe's
   product and the md bitmap's room on that resolved `bdev_conf`
   once more
   (`ClusterConf` is write-once, so for an unchanged `cluster_id` this
   repeats the pre-read's verdict, but this read is the authoritative
   one), and the primary threshold against that `ClusterConf`; the
   `sp_conf` existence check; allocate `sp_id` and `shard_code`
   from `SpGlobal`, this read judging once more its `shard_bucket` sum
   against `MaxSpCntPerCluster` and whether its `next_id` has an id left;
   validate that `ClusterConf` (Common
   validation) and
   compute every group's `meta_blocks` and `data_blocks` (Group on-leg
   layout: meta region, data region, health block) from the resolved
   `bdev_conf` and the cluster's stored `extent_size`; verify every DN and
   CN pick (Per-operation allocation) against the capacity key the scan
   drew it from, and charge it; write the `SpConf` (`next_id` advanced
   past all consumed ids, `next_dev_id` at its first value, `bdev_conf`
   resolved, `event_threshold` as sent, `cntlid_slot_list`, `sp_level`
   `SP_LEVEL_READWRITE`, `deleting` false, the id and name lists filled);
   the `SpName`; one `Cntlr` per picked CN, created in pick order — the
   first created, the smallest `cntlr_id`, gets `primary` and `settling`
   true (Terminology and object model), the rest `primary` false; all
   `disabled` false; `cntlid_slot` the next unused entry of
   `cntlid_slot_list` in list order, since cntlid slots requires all cntlr
   slots of one SP distinct; `addr_port` and `nvme_tr_conf` copied from
   the CN; one `Slice` per slice (`slice_idx` from zero, groups, legs with
   `leg_idx` from zero, one `Side` each: `addr_port` and `nvme_tr_conf`
   copied from the picked DN, `cntlid_slot` the first entry of
   `cntlid_slot_list` — sides of different legs may share slots, cntlid
   slots —, `provisioned` false ([D15]: every new `Side` is written
   unprovisioned and is flipped by the sp worker, sp role), a zero
   `err_epoch`); update every picked DN's `side_ptr_list`, `free_ext_cnt`
   and `DnCapacity` key (Capacity index keys) and bump each `DnRev` once;
   likewise every picked CN (`cntlr_ptr_list`) and its `CnRev`; write the
   `SpRev` key with the first revision and `sp_name` set to the requested
   name; update `SpGlobal`.
3. Reply `sp_id`. Workers then converge: dn workers push the new side
   pointers (`SyncupDn`), sp workers push the side and cntlr configs
   (`SyncupSide`, `SyncupCntlr`), and the primary builds its stack
   (Primary cntlr).

Step 2's STM is the transaction `EtcdMaxTxnOps` is sized by (Cardinality
limits, Components: invocation reference): etcd counts the STM's reads
plus its writes, every factor of its widest shape is a ceiling constant,
and tests pin the budget (`gateway.md`, Constants this document owns).

The SP does **not** serve immediately: every side it just created is
`provisioned` false, so the DN agents build the side devices and zero the
part of each that must read as zeros (Side provisioning protocol) while
the CN stacks stay deferred and report `RES_STATUS_PROVISIONING` —
healthy, not ready, no action needed. How long the SP waits depends on
the disks' zeroing rate and on how much the DN agents zero: the whole leg
span of a meta group's side, and only the meta region and first data block
of a data group's side. Progress is visible through `InspectSide`
(`SideInfo.zeroed_bytes` and `zero_bytes`) and through `GetStoragePool`
(each `Side.provisioned`); the sp worker flips the flags and the normal
watch fan-out brings the SP up (sp role).

**DeleteStoragePool** — the RPC latches the SP, and the sp worker's drain
takes it apart (`dnv-worker.md`, The sp drain).
Errors: `FAILED_PRECONDITION` if any of `td_name_list`, `nqn_list`,
`clone_name_list`, `xfer_name_list` and `migr_name_list` is non-empty
(user-created objects first; cntlrs, slices, groups, legs and sides were
created implicitly and are deleted implicitly, and the pool's repairs and
retired legs are deleted by the drain too, their sides with them,
Repair). A delete of an SP whose
`deleting` is **already** true returns OK with no writes and no revision
bump — the drain is running, and a second bump would only invalidate
every client's token; a stale revision token is still `ABORTED` first
(`dnv-worker.md` SPD3).
Action: one STM reads the `SpConf` and the `SpRev` (the token check),
checks the five lists, puts the `SpConf` with `deleting` true and bumps
`SpRev`; nothing else is written. The SP, its cntlrs, its slices and every
extent they charge survive the reply. Reply `sp_id`.

The teardown itself is the sp worker's drain (`dnv-worker.md`, The sp
drain), which the SP's next reaction pass starts and which then carries
itself from one commit to the next in steps of a constant size — the
cntlrs first, then the repairs and then the retired legs, a batch of one
parent's at a time, then one slice's groups at a time, then the SP's own
keys (`dnv-worker.md` SPD9 to SPD12, SPD15) — because no single
transaction could be
proven legal for an SP whose slices `GrowSlice` grows. What one would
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
repairs and retired legs are not in the reply beyond their names and ids
in its `SpConf`: `ListRepairs` and `ListRetiredLegs` read them (Repairs,
Retired legs).

**ListStoragePools** — the `sp_conf` prefix of the `cluster_id`, returning
the `sp_name`s (page_token; `gateway.md` GW10).

**UpdateStoragePoolCntlidSlotList** — Errors: `INVALID_ARGUMENT` for an
empty list, duplicates, values at or above `CnCntlidSlotCnt`, or a list
missing a slot in use by any cntlr or side of the SP, the sides of its
clones' clone meta groups included. The sides of repairs' new legs and the
retired sides are not read: a new side takes its slot from the list when
it is created, no agent checks a slot against the list, and a slot only
has to differ from the other side of its own leg (cntlid slots), which
those sides do not have; and reading those keys too would not fit one
transaction. Action: STM write and `SpRev` bump. Reply `sp_id`.

**UpdateStoragePoolLevel** — Action: an STM sets `SpConf.sp_level` and
bumps `SpRev`; workers propagate it to every side and every cntlr of the
SP (the field rides in both `Syncup*` requests). The levels are
ordered, each including all restrictions of the levels before it; SpLevel
gives their meaning and their purpose, staged disaster recovery and
maintenance.

**FindStoragePoolNames** — no STM beyond one snapshot read: for each
requested `sp_id`, read its `SpName` key and put the pairs found into the
reply map. **Ids omitted from the reply are unknown ids** — the caller
reads absence as "no such `sp_id`", and the call itself never fails on
unknown ids. This is the reverse lookup admin tooling and log analysis
use, since keys and device names carry `sp_id`, not `sp_name`.

**InspectStoragePool** — the read of a pool's space: how full its thin
pools are and how far its thin devices overcommit it.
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
space its data groups give its thin pool, their `data_blocks` times the
pool's block size, and, from the primary's row of that thin pool, its data
and metadata sizes and use, read off the row's `dmsetup status` line, the
slice unread when the row is absent or does not parse, a failed pool's
among them; for the pool, its thin devices, snapshots included, and their
summed size, the data space of its slices, the data in use of the slices
read, the summed size over the data space as a whole percent, the
overcommit, and the extents its groups hold, its footprint, which each
cntlr takes from its controller node's budget (Size → extents). The reply
of an agent that holds no observation of the cntlr is not refused: its
slices are unread and the records' half is whole. Nothing is written.

### GrowSlice

Errors: `NOT_FOUND` when `slice_id` is not in `SpConf.slice_id_list`;
`INVALID_ARGUMENT` when `is_meta` is false and `ext_cnt` is zero, or
`is_meta` is true and `ext_cnt` is not zero — the request's `ext_cnt` is
only this data-or-meta **exclusivity signal**, and group sizes are
computed (below); `FAILED_PRECONDITION` when `is_meta` is true and the
slice's meta total has already reached the dm-thin metadata ceiling, when the
slice's group list of the requested kind already holds
`MaxGrpCntPerSlice` groups (the width of md names, a count that the
gateway answers ahead of the candidate scan; on a live slice only the
withdrawal of a stuck newest group, auto-grow's, `dnv-worker.md` AR6, or
an operator's, WithdrawGrow, frees a place, and otherwise groups leave a
slice only by a deleting SP's drain, `dnv-worker.md` SPD10), when the
newest group of the requested kind is a grown one, the slice holding two
or more of the kind, with a leg whose every side is still not
`provisioned`, the message naming the group and WithdrawGrow, answered by
the gateway from its planning read and decided again in the STM
(`model.GrowSlice`, `ReasonGrowNotReady`), so that a grow with no token
cannot land over a group grown in between, or when `sp_level` is at
or above `SP_LEVEL_NO_THINPOOL` (the model op's level gate refuses: pools
are suppressed at those levels, so there is nothing to grow; the same gate
guards `CreateRepair` under the sp worker's name, Repairs);
`RESOURCE_EXHAUSTED` when there are no DN
candidates (Per-operation allocation) or when any cntlr's CN has a
`free_ext_cnt` below the new group's `ext_cnt`. That last code is the
gateway's pre-check answer (`gateway.md`, Storage pools and GrowSlice, and
GW7): a CN whose budget falls short only between that pre-check and the
deciding STM is refused in-STM by `chargeSpCns`, which can only fail as a
precondition, so the caller sees `FAILED_PRECONDITION` for the same
shortfall.

**Meta ladder.** The sizes of a slice's meta groups are fixed by rule,
not by the caller: the first meta group, created with the SP, is one
extent, and each further meta grow appends a group whose `ext_cnt` equals
the slice's current meta total in extents, so the additions double. Meta
growth stops once the total meta size, the meta total times
`extent_size`, reaches the dm-thin metadata ceiling (`metaSizeCap`), the
largest metadata device dm-thin uses, and further meta growth is refused.
The total meta size is never smaller than the pool's metadata device, the
concat of the meta groups' data regions (Primary cntlr; Group on-leg
layout: meta region, data region, health block), so a slice below the
ceiling has a metadata device below it too. The ceiling is judged on the
total before a grow, so the rung a grow adds may carry the total past it.
When the rung carries the metadata device past the ceiling as well,
dm-thin uses only the leading part of that device, with a kernel warning
only past a line somewhat above the ceiling, and the rest of the device
stays allocated and unused. This is accepted: the excess is smaller than
the rung, a refusal of the rung would leave the pool short of metadata
room, and a rung cut to fit would make the ladder irregular. The ceiling
is dm-thin's exact maximum and not its warning line, so that every grow
it allows adds metadata room the pool then reports, and the grow's
pending rule (`dnv-worker.md` AR6) clears. On a pool that already reports
dm-thin's maximum, this ceiling, or the `MaxGrpCntPerSlice` refusal on a
full meta list, and not the pending rule, refuses the next meta grow.

Action: allocate legs for one new group. `is_meta` selects the list, and
the new group's size is always computed, never taken from the request: a
**data** grow appends a group of the slice's **first data group's**
`ext_cnt` — the original allocation unit, exactly like the auto-grow of
Automatic reactions (`gateway.md`, Storage pools and GrowSlice) — and a
**meta** grow's `ext_cnt` comes from the ladder. In the STM, with the SP's
stored `bdev_conf` and the cluster's `extent_size` both validated at the
top of the transaction (Common validation), compute `meta_blocks` and
`data_blocks` (Group on-leg layout: meta region, data region, health
block) and append a `Group` — its `grp_id`, `ext_cnt`, `meta_blocks`,
`data_blocks`, legs and sides, every new `Side` written `provisioned` false
([D15]), and its `grow_epoch`, the caller's clock, the gateway's or the
worker's, which the status read times a waiting grow by (Clusters) — to
the slice; update the involved DNs and their `DnRev`s and the
budget of every cntlr's CN and its `CnRev`; bump `SpRev`. Agents extend
the pool-meta and pool-data linear tables and resize the thin pool online
— but the growth is **deferred on the CN** while the new group still
contains a provisioning leg: the concat and the pool keep their old,
effective size and keep reporting `OK` at that size, and the grow
completes by itself once the leg clears (Side provisioning protocol,
Automatic reactions). A group whose leg never clears can instead be taken
back, by the sp worker under the conditions of `dnv-worker.md` AR6, or by
an operator (WithdrawGrow). A grow over a grown group that is not ready is
refused (Errors above): the concat stops at the first group of the list
that is deferred (`cnagent.md` CN9), so the new group would never join the
pool, and it would bury the waiting group, which only a withdrawal of the
newest group takes back. A first group refuses no grow: it is never taken
back, and a group grown over one that still zeroes joins once it is done.
The per-kind "one grow per pool at a time" pending
rule (`dnv-worker.md` AR6) binds only the sp worker's own auto-grow, which
judges "pending" by the primary's reported usage, and so does its covered
rule, which stops a data grow once the slice's data covers the pool's thin
devices; a user-driven `GrowSlice` is explicit operator intent, holds no
such report and is **not** so gated (`gateway.md`, Storage pools and GrowSlice) — a grow
stacked over groups the pool does not count yet, which are ready or a
first group, is absorbed by the deferred growth above, though every
stacked group's DN extents are charged immediately. Reply `slice_id` and
`grp_id`.

### WithdrawGrow

An operator takes back the newest grown group of one kind of a slice while
it is not ready, in a planning snapshot and then the deciding STM of the
`model` operation (`gateway.md`, Storage pools and GrowSlice), the step the
worker's withdrawal (`dnv-worker.md` AR6) takes only when the group's disk
node carries a health epoch: a disk node
that keeps answering its rounds while it zeroes very slowly, or fails to,
keeps the grow waiting, and with it every later grow of that kind of the
slice. Errors: `NOT_FOUND` when `slice_id` is not in the pool;
`INVALID_ARGUMENT` for a zero `grp_id`; `ABORTED` for a stale token (GW6
of `gateway.md`), and for a stored `bdev_conf` or `ClusterConf` that fails
Common validation; `FAILED_PRECONDITION` when `sp_level` is at or above
`SP_LEVEL_NO_THINPOOL`, where no grow runs and no group is taken back
(the model op's level gate), when the slice holds one group of the kind, which is never taken back, when `grp_id` is not the newest group
of the kind, when every leg of the group has a side `provisioned`, so a
cntlr may have built it and its pool may hold data in it, when a leg has
two sides, a migration in flight, and when the group carries a repair, a
retired leg, a forced-start mark or an operator in charge (`dnv-worker.md`
MD6, `WithdrawGrow`). Action: one STM, the worker's `WithdrawGrow` without
its pool total (`model.WithdrawGrowAsked`): it re-checks every condition,
takes the group off the tail of its list, gives every side back to its
disk node and the CN of every current cntlr the extents the group costs
it, and bumps `SpRev`. It holds no report of the pool and needs none: a
`provisioned` flag only ever turns true, and no cntlr builds a group while
one of its legs has every side not provisioned (`cnagent.md` CN9), so no
array of the group, and no pool, ever held it. Reply `slice_id` and
`grp_id`.

### Cntlrs

**CreateCntlr** —
Errors: `RESOURCE_EXHAUSTED` when `cntlr_id_list` is at or above
`MaxCntlrCntPerSp` or no CN is eligible (Finding CN candidates,
Per-operation allocation — the presence of a capacity key already implies
healthy, enabled and not full); `INVALID_ARGUMENT`
when `cntlid_slot` is not in `SpConf.cntlid_slot_list` or is already used
by another **cntlr** of the SP (cntlid slots).
Action: pick a CN (Per-operation allocation). In the STM, a pick is
dropped when the SP, as this STM reads it, has a cntlr on a CN the scan's
read of its cntlrs did not hold, and the scan and the STM re-run as a unit
from a fresh read (`gateway.md` GW9): the scan's CN exclusion and tier-1
locations come from that earlier read, so a cntlr committed since could
have the pick land in its failure domain or on its CN. The STM then writes
the new `Cntlr` (`primary` false, `disabled` false, a zero `err_epoch`),
appends its id, does the CN bookkeeping — the footprint, in which no clone
meta group counts (Terminology and object model) — with its `CnRev`,
rewrites every
`CdcEntry` of the SP by the listing rule of [D18], which lists the new
cntlr from its creation, and bumps `SpRev`. A subsystem whose `CdcEntry`
is missing gets it back here, rebuilt as `CreateSubsystem` writes it
(Subsystems, namespaces); `DeleteCntlr`, an `UpdateCntlrEnabled` that
changes the flag and `UpdateSubsystemHosts` put a missing entry back the
same way. The sp worker's writers of the entries — its health write for a
cntlr (sp role), its failover and its cntlr replacement (Automatic
reactions) — do not: they rewrite only the entries that exist and leave a
missing one missing (`dnv-worker.md` MD6). The sp worker's next
`SyncupSide` round tells every side of the SP about the new
standby (`side_conf.standby_id_list`), and the sides grow a dm-error,
dm-linear and nvmet export for it (Disk node). Reply `cntlr_id`.

**DeleteCntlr** —
Errors: `NOT_FOUND` when the id is not in the list; `FAILED_PRECONDITION`
when `primary` is true or `disabled` is false (disable first, so that a
failover has already happened before the record disappears).
Action: STM: remove the id and the `Cntlr` key; the CN bookkeeping (the
footprint back, its `CnRev`);
rewrite every `CdcEntry` of the SP by the listing rule of [D18], which
leaves the deleted cntlr out; bump `SpRev`.
The sides drop the export, and the cn agent tears down its stack. Reply
`cntlr_id`.

**UpdateCntlrEnabled** —
Action: an STM sets `Cntlr.disabled` to the negation of the request's
`enabled`; an enable of a cntlr that is still `primary` also sets
`settling` (Terminology and object model: its cn agent held the standby
shape while it was disabled and now builds the primary stack, the work of
a promotion); the STM then rewrites every `CdcEntry` of the SP by the
listing rule of [D18] and bumps `SpRev`. A disable takes the cntlr out of
the entries at once; an enable lists it at once only when it is the
primary or its `err_epoch` is zero, and any other at the sp worker's next
clean verdict on it (sp role). Idempotent. A disabled cntlr leaves primary
eligibility and its namespaces go ANA-inaccessible; disabling the current
primary triggers the primary re-election of Automatic reactions, whose
fan-out hands the disabled primary its demotion first (sp role);
disabling the last enabled cntlr is allowed but stops IO. No warning is
given: dnvctl issues no RPC the operator did not type (`dnvctl.md` CT8).
Reply `cntlr_id` and `enabled`.

**InspectCntlr** — read the `Cntlr` in an STM for its `addr_port`;
outside the STM call `ControllerNodeAgent.GetCntlrInfo` with the
`cluster_id`, `cn_id`, `sp_id` and `cntlr_id`, asking the agent for the
counters an inspect call reads (`cnagent.md` CN23); an agent failure is
`ABORTED`. Reply `applied_revision` — the revision of the agent's latest
observation of the cntlr, to diff against the desired `SpRev` of
`GetStoragePool` —, the `CntlrInfo`, `obs_stamp` and `obs_age`, all with
the semantics of `InspectDiskNode`, and `io_stats`: each leg's and each
namespace device's block counters and each leg's last probe round's
times, read at the call, the raw material for finding a slow leg. No
other caller of `GetCntlrInfo` asks for them, and no health rule reads
them.

**InspectSide** — locate the side by scanning the SP's slices in the STM
(bounded by the SP's slices, groups and legs), when no slice holds it the
clone meta groups of the SP's clones, and when no clone holds it the new
legs of the SP's repairs and then its retired legs, whose sides the DNs
host as they host a leg's (Repair), and get its DN; outside the STM call
`DiskNodeAgent.GetSideInfo` with the `cluster_id`, the `dn_id` and the side
pointer, whose leg is the one the side was found in: a slice's or a clone's
leg, a new leg, or the retired leg by its own id. Reply `applied_revision`,
the `SideInfo`, `obs_stamp` and `obs_age`, as `InspectCntlr` replies. Both Inspect RPCs
are the way to watch clone and migration hydration: a clone's until the
worker latches it (Clones) or `DeleteClone`, a migration's before
`FinishMigration`.

### Thin devices

**CreateThinDevice** — Errors: `ALREADY_EXISTS` td key; `RESOURCE_EXHAUSTED`
when `td_name_list` holds `MaxTdCntPerSp` tds or more;
`FAILED_PRECONDITION` when the pool's `next_dev_id` is above
`MaxThinDevId`: the pool has spent every thin id dm-thin takes (Globals: id
allocation + shard buckets), and a new thin device needs another pool, a
refusal checked before anything is minted and writing nothing; `NOT_FOUND`
`ori_name` set but absent; `FAILED_PRECONDITION` `ori_name` set and the
origin's `created` false (checked after `NOT_FOUND`); `FAILED_PRECONDITION`
`ori_name` set and the origin is the destination of a clone (any
`Clone.dst_td_id` of the SP, found by `DeleteThinDevice`'s
`clone_name_list` walk in the same STM; checked after `created`; the
details name the origin and the clone). While the
clone hydrates, the destination's thin volumes hold only the regions
hydrated so far, dm-clone serving the rest from the source (Clones), so a
snapshot would capture a partial copy; this RPC makes no agent call, so
hydration is invisible to it: the refusal holds while the `Clone` key
exists, drain included, and like the `created` one it writes nothing. A
snapshot accepted before `CreateClone` named its origin is the clone's
refusal (Clones); `INVALID_ARGUMENT`
`size` zero without `ori_name`, or `size` not a multiple of `slice_cnt`
times the SP's `DmRaid0Conf.stripe_size` (dm-striped needs equal,
chunk-aligned members), or a `size` the request names of
`common.TdSizeFloor` or less, two `DmErrorWcSectors` blocks (a device
that small cannot report a write cache while it serves no data, The write
cache a path reads; `cnagent.md` CN15), a snapshot that takes such a size
from its origin being let through.
Defaults: `ori_name` empty (a fresh device, not a snapshot); when
`ori_name` is set and `size` is zero, `size` is the origin's size (a
snapshot may also be created larger). Action: STM: `td_id` from `next_id`,
`dev_id` from `next_dev_id` (advanced), `ori_id` the origin's `dev_id` or
zero; write the `ThinDevice` with `created` false, append to
`td_name_list`, bump `SpRev`. Reply `td_id` and `dev_id`. The primary
creates one thin volume per slice — a `create_thin` or `create_snap` pool
message while `created` is false, a bare `dmsetup create` once the flag is
set — plus the raid0 and the dm-error of Primary cntlr; namespace devices
are per `Namespace` and appear with it (Subsystems, namespaces).

**Snapshot point-in-time.** A td is striped across every slice, so a
snapshot is crash-consistent only if all `slice_cnt` `create_snap` messages
capture one instant. The primary therefore quiesces the origin td's raid0
(`CnRaid0Name`) around the whole per-slice sequence, so that no host write
lands between two slices' messages; `cnagent.md` CN14 is the agent-side
spec, bounds of the suspension included ([D12]). A snapshot whose messages
one pass did not all send — the primary stopped between two of them, or the
pass skipped a slice or a slice's message failed — is finished by a later
pass and is **torn**: its slices date from different instants. The cn agent
marks it torn in its report when one pass makes a slice's thin id while
another slice's id already exists, or makes ids in two slices without the
quiesce, which failed; a message the soft timeout killed counts as one that
made its id (`cnagent.md` CN14). It saves the mark in its local store at
once and reports it in any role until the request shows it, and the sp
worker writes it into `ThinDevice.torn` from the first drain of reports
that shows it, created or not, and the created flip keeps it (sp role;
`dnv-worker.md` RW19): `torn` is set at most once and never cleared, and
`ListThinDevices` returns it. The one remedy is to delete and re-create the
snapshot. The mark is lost when the cntlr that saw the tear never reports
again, when its agent crashes between the run's last message, once every
slice holds the id, and the save (a crash earlier in the run leaves a slice
to make, and the run that makes it marks the tear again), or when a save
that fails is followed by an agent restart before the worker records it;
the snapshot then reads `torn` false (Known limits). Reason: nothing else tells the
operator which snapshot needs the remedy.

**Materialization.** `ThinDevice.created` is written false here and set
true exactly once by the sp worker, when a cntlr has reported that td's
thin volume `RES_STATUS_OK` in **every** slice of the SP (sp role);
`ThinDevice.torn` is written false here too and set, if at all, only by
the sp worker from a cn agent's mark (Snapshot point-in-time). `created`
is never cleared: a pool holds a thin id until a
delete message of its `dev_id` reaches it — sent by the td's own deletion
or, when that fan-out also demoted the applying cntlr (or suppressed its
pool) so that CN14's pool-presence gate skipped the message, by the CN14
**activation sweep** at the next re-creation of the pool device
(`cnagent.md` CN14) — so a later bad row is a health event (`err_epoch`),
not evidence the id is gone. The delete message, and the discard before
it, run only under a request that counts as delivered (`cnagent.md` CN8,
CN14): the startup reconcile from a local file keeps each thin volume its
request does not list whose pool it still wants, with its id, until the
worker's request decides. A
delete message that fails is followed in
the same pass, under a request that counts as delivered (`cnagent.md`
CN8), by a sweep of that pool's ids, and an id that sweep does not reach
waits for the next sweep of that pool's ids that gets through
(`cnagent.md` CN14).
A td deleted and re-created under the same name is a different td — new
`td_id`, new `dev_id`, `created` false — and `dev_id`s are never
reused, so an old snapshot's `ori_id` can never resolve to it. The
refusal's details (`msgOriginNotCreated`) tell the caller to wait for
`ListThinDevices` to report `created` true, and nothing is written — no
key, no `next_id` or `next_dev_id` consumed, no `SpRev` bump. A snapshot
*of a snapshot* follows the same rule: the **immediate** origin must be
created, and that snapshot's own materialization is what later makes it
eligible as an origin.

**Snapshot creation is the only gated operation.** `create_snap` is the
one operation with a kernel-level dependency on the origin's id already
being in each slice pool. `CreateNamespace` and `UpdateNamespaceDev` on an
uncreated td are allowed — CN16's backing rule never consults `created`:
the primary builds the td's thin volumes, its raid0 and the ns-dev over
that raid0 in one converge (over the dm-clone instead, once it serves,
when a clone targets the td; an ns-dev whose raid0 failed to appear reads
`RES_STATUS_ERROR`, it
does not park), and the ns-dev parks on the td's `CnErrorName` only where
the CN16 backing rules park it anyway — a [D15]-deferred chain, an
effectively suspended namespace, a standby or disabled cntlr, a
suppressing `sp_level`, or a clone that targets the td while its dm-clone
does not serve, the normal state through the clone's build (`cnagent.md`
CN16).
`CreateClone` with an uncreated destination is allowed ([D3]: the
destination td is empty by construction). `GetThinDeviceBitmap` does not
read `created`, and a slice whose pool does not hold the id yet fails in the agent,
which reports the `dev_id` absent from the metadata snapshot (`cnagent.md`
CN26) — surfacing as `ABORTED` like any other agent RPC failure
(UNEXPECTED_ERROR → `ABORTED`).

**The client's wait primitive** is `ListThinDevices`: poll until the td
reads `created` true, then snapshot it. A snapshot of a td that a clone
targets is refused until that clone has also been deleted and drained,
which `DeleteClone` starts (refused until the copy is proven complete,
unless forced) or the sp worker once the primary reports the copy whole
(Clones); the client then polls `GetClone` until
`NOT_FOUND` (Clones). A client whose snapshot request carries a token
re-reads it from `GetStoragePool` after its last poll: the flip bumps
`SpRev` (sp role), and so do the clone's latch and the last transaction
of its drain (Clones, `dnv-worker.md` CLD12), while neither
`ListThinDevices` nor `GetClone` returns a revision, so a request carrying
a token read before the last of those writes is refused `ABORTED` ("stale
revision", Revision keys and the sync fan-out). `CreateThinDevice` never
blocks (STM discipline keeps every RPC short). Typical latency is one
fan-out — the `SpRev` bump of `CreateThinDevice` sends `SyncupCntlr` to the
primary, whose reply already reports every slice `OK` in the common case,
so the flip follows that reply; that `SyncupCntlr` waits up to one
`health_check_conf.cntlr_interval` while a side `dnv-worker.md` RW14 waits
for has not accepted the bump (sp role, sides first). When the reply does
not report every slice `OK`, the flip follows the first later reply that
does. A `SyncupCntlr` that a round re-sends on a non-zero code (Check
streams) can be that reply. A row that only a background read finds `OK` shows on the
first round after such a read ends, and the first read that can store an
observation of the cntlr after the reply is one that a round after the
reply starts (`dnagent.md` SH29, SH30). With no converge in flight and a
read that ends within an interval, that row shows within about two
`cntlr_interval` of the reply.

**Interaction with `SpLevel` and provisioning.** At an `sp_level` that
suppresses pools the thin rows read `RES_STATUS_MISSING` with the level's
reason (`cnagent.md` CN19; Live-state reporting), so no td of that SP ever
flips and every snapshot request is refused until the level is restored and
a converge reports the rows `OK`. A td created while a slice is still
provisioning-deferred ([D15]) reads `RES_STATUS_PROVISIONING` in that slice
and flips when the last slice clears. Both are the intended meaning of "not
created yet".

**DeleteThinDevice** — Errors: `FAILED_PRECONDITION` if the `td_id` is
referenced by any `Namespace.td_id` of any subsystem of the SP (read
`nqn_list` and every `Subsystem` in the same STM — bounded by
`MaxSsCntPerSp` times `MaxNsCntPerSs`, cheap) or by any `Clone.dst_td_id`;
`FAILED_PRECONDITION` if any td of the SP has this td's `dev_id` as its
`ori_id` and `created` false, with details naming the blocking snapshots
(`msgSnapshotNotCreated`). A converge's sweep
phase runs before its build phase (`cnagent.md` CN9, CN21), so an origin
leaving `td_list` in the converge that would first materialize its
snapshot sends the delete message of the origin's `dev_id` before
`create_snap` and loses the snapshot for good; the guard is what makes that
unreachable. A snapshot with `created` true does **not** block, and
because the match is on `dev_id`, which is never reused, no stale snapshot
can block a same-name recreate.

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
`dev_id` is never reused. Deleting the origin of snapshots is allowed —
dm-thin snapshots stay valid — once every snapshot of it is created. The
primary applies it with the delete message of the `dev_id` per slice pool.
Reply `td_id`.

**ListThinDevices** — one STM reads `SpConf` and every td in
`td_name_list` into `name_to_td`; a missing listed key is `ABORTED`.
`name_to_td` carries `created` and `torn`: `created` is the client's wait
primitive before snapshotting (with `GetClone` for a clone's destination),
and a snapshot that reads `torn` is one to delete and re-create (Snapshot
point-in-time, above).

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
from the other's hosts on a CN of both (`cnagent.md` CN16, A shared NQN). Reason: the kernel holds one subsystem
per NQN, so a CN of both pools builds only one pool's at most (`cnagent.md`
CN16, A shared NQN); the move of a volume to another pool needs the pair
(Transfer + clone = cross-SP live migration), and the gateway cannot tell
a move from a mistake, so the operator asks for it; a pair is all a move
needs, and it keeps the STM's reads to one other pool. Action: STM: `ss_id` from `next_id`; the serial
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
when `ns_list` holds `MaxNsCntPerSs` namespaces or more;
`INVALID_ARGUMENT` `ns_idx` zero or `NvmeNsidAll`, the two NSIDs NVMe
reserves (the second names every namespace, and nvmet makes a namespace of
neither), judged before any read, `ns_idx` already used in this subsystem,
or a supplied `dev_uuid` or `dev_nguid` malformed; `FAILED_PRECONDITION`
for a place (`nqn`, `ns_idx`) a transfer still names as its origin, and for
a td that a transfer's origin namespace lies on (Transfers, The origin is
its td's only namespace). Defaults: an empty
`dev_uuid` is a generated RFC 4122 version 4 uuid, an empty `dev_nguid` a
generated random NGUID in hex. Callers supply both only when the namespace
must impersonate an existing one — the transfer and clone flow of Transfer
+ clone = cross-SP live migration. `suspended` is stored as sent (the
proto3 default false); true creates the namespace already suspended
(Namespace suspend semantics), which is how the clone destination
namespace of Transfer + clone = cross-SP live migration is created.
Action: STM: `ns_id` from `next_id`; append to the subsystem a `Namespace`
with `ns_id`, `ns_idx`, `td_id`, `dev_uuid`, `dev_nguid` and `suspended`
as requested, bump `SpRev`. Reply `ns_id`. `ns_idx` is the NVMe NSID.
Every cntlr creates the namespace's own dm-linear `CnNsDevName` of its
`ns_id` (Primary cntlr) and the nvmet namespace on top of it. ANA group
ids are not stored — every namespace joins one of the three fixed
node-local groups of [D4].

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
STM: update `td_id`, bump `SpRev`; agents reload the namespace's own
`CnNsDevName` onto the new td's raid0 (a dm reload — the nvmet
"device_path" never changes, so the switch is invisible to the host at
one size). Reason for the size rule: nvmet is not told of a new size and
the host keeps the size it read, so a smaller td would fail the host's IO
past its end; telling nvmet takes its revalidation on every cntlr at every
converge, which belongs to growing a volume, a step dnv does not have. A
snapshot of the namespace's td made with no `size` takes that td's size
(Thin devices), so it passes; one made larger is exposed through a
namespace of its own. The namespace holds its td by `td_id`, which no key
names, so a plan walks `td_name_list` for it in a
read-only snapshot, and the deciding STM reads that one td, after checking
that the namespace still points at it, and plans again when it does not
(`gateway.md` GW9): a walk inside the STM would compare every td of the
pool and pass `EtcdMaxTxnOps` toward `MaxTdCntPerSp`. Reply `ns_id`.

**UpdateNamespaceSuspended** — STM: set `suspended`, bump `SpRev`.
Suspended ⇒ every cntlr parks the namespace's `CnNsDevName` on its td's
dm-error and moves the namespace to the `inaccessible` ANA group; resumed
⇒ the reverse. The transfer and clone choreography of Transfer + clone =
cross-SP live migration uses it. Reply `ns_id`.

### Clones

`DeleteClone` latches, or the sp worker latches once the primary's report
shows the copy whole (`dnv-worker.md` CLD13), and the sp worker drains
(`dnv-worker.md`, The clone drain). Every clone mutator but `DeleteClone` — `UpdateCloneTrConf`,
`AppendCloneBitmap`, and the repair calls that write, `DeleteRetiredLeg`
and `UpdateRetiredLegKeep` on its clone meta group (Repairs, Retired legs)
— fails
`FAILED_PRECONDITION` when `Clone.deleting` is true (`dnv-worker.md` CLD1);
`CreateClone` needs no check of its own, the surviving `Clone` key keeping
same-name creation refused until the drain's last transaction
(`DeleteClone` below says with which code).

```mermaid
flowchart BT
    subgraph pc["Primary Cntlr — clone destination"]
        SL0["slice 0"]
        SL1["slice 1 …"]
        R["raid0 of the dst td<br/>CnRaid0Name"]
        MLV["clone meta group device<br/>(md-raid1 or CnGrpName)"]
        SRC["nvme host device<br/>(connected to the source ns)"]
        DC["dm-clone<br/>CnCloneFinalName"]
        NS["dm-linear ns-dev<br/>CnNsDevName"]
        T["nvmet target subsystem"]
        E["dm-error<br/>CnErrorName"]
        SL0 --> R
        SL1 --> R
        R -->|"dest"| DC
        SRC -->|"source"| DC
        MLV --> DC
        DC --> NS
        NS --> T
        E -.->|"reload target"| NS
    end
    XS["source NVMe-oF namespace<br/>(e.g. a transfer's XferNqn)"] ==> SRC
    T ==>|"ANA optimized"| H["host"]
    G["leg connections"] --> SL0
    G --> SL1
    G -->|"clone meta legs"| MLV
```

*Fig. `090Clone` — while a clone targets a td, the `CnNsDevName` of each
namespace backed by that td is reloaded onto the dm-clone; dm-clone pulls
missing regions from the source and hydrates in the background, and keeps
its metadata on the clone's clone meta group, whose legs are sides on DNs.*

**CreateClone** — Errors: `ALREADY_EXISTS` clone key; `INVALID_ARGUMENT`
when the source is a transfer of this cluster and `src_slice_cnt`,
`src_stripe_size` or `src_block_size` differs from its pool's own, the pool
read by the NQN's pool id and the message naming both, since a number
within the bounds below but wrong would map the source's bitmap onto the
wrong regions (a source of another cluster, outside dnv's names, or of a
pool that is gone keeps the caller's numbers); `RESOURCE_EXHAUSTED`
at `MaxCloneCntPerSp`, or when there are fewer DN candidates (Finding DN
candidates) than the clone meta group has legs (Per-operation allocation);
`NOT_FOUND` `dst_td_name`;
`FAILED_PRECONDITION` the destination td already targeted by another
clone, a destination td that a transfer's origin namespace lies on, the
message naming the transfer, as the clone would fill it under the
transfer's export, which would serve its holes (Transfers), a destination
with a snapshot not yet `created` (Thin devices) — a
slice of it made after the copy began would hold part of the copy, the
message naming the snapshot — a destination whose
dm-clone metadata one side of a clone meta group cannot hold — the message
names the largest destination one side holds — or a clone whose dm-clone
would report an optimal IO size over `MaxNvmeTcpCmdBytes` (the optimal IO
size paragraph below), the message naming both products, the size, the
pool's block and the bound; `INVALID_ARGUMENT` when
`src_tr_conf` is empty or longer than `MaxCntlrCntPerSp` or has an entry
that is empty, has a member left blank or names a transport dnv does not
take (Common validation), `src_nqn` is
invalid or lies in the dnv namespace and is no transfer NQN (Common
validation), `src_ns_idx` is zero or `NvmeNsidAll`, neither of which names
one namespace of the source (the primary builds no clone stored with
either, `cnagent.md` CN18), `src_slice_cnt` is outside one to `MaxSliceCntPerSp` (unlike
`CreateStoragePool`'s own `slice_cnt`, a
`src_slice_cnt` of zero is refused, not defaulted — it describes a source
that already exists), `src_stripe_size` is not a positive multiple of
`MinDmRaid0StripeSize` at most `MaxDmRaid0StripeSize`, `src_block_size` is
not a positive multiple of `MinDmPoolDataBlockSize` at most
`MaxDmPoolDataBlockSize`, or `src_block_size` is not a multiple of
`src_stripe_size` (the source rules of raid0 bitmap math). Defaults:
`dm_clone_conf` per Common validation; `auto_resume` as sent.
Precondition (not verifiable by the control plane, a documented contract,
[D3]): the destination td must be **empty** — freshly created and never
written; [D3] says why. Action: allocate the clone's clone meta group on
DNs (Per-operation allocation), which makes the RPC a candidate unit
(`gateway.md` GW9). The refusal of an uncreated snapshot walks every td of
the SP, so the plan makes it and the deciding STM holds the plan to the
cluster, the pool's `sp_id`, the leg count and the pool's revision
instead. It checks the `sp_id` for the reason `DeleteThinDevice` does
(Thin devices): a pool created again under the same name starts its
`SpRev` at one, so its revision alone could match the plan's, while its
tds are ones the plan's walk never read. STM:
after the refusals of the ceiling, the name, the destination, the bound and
the optimal IO size, take `clone_id`, the group's `grp_id`, and per
leg a `leg_id` and its `side_id` from `next_id`, in that order; write the `Clone`
with its clone meta group — the legs the SP's redundancy gives
a group, each one `Side` of `CloneMetaGrpExtCnt` extents written
`provisioned` false ([D15]) with the first slot of `cntlid_slot_list`, laid
out as a group of that size (Group on-leg layout: meta region, data region,
health block); each leg's DN charged as a new group's legs
are, its extents, its side pointer, its capacity key and one `DnRev` bump;
append to `clone_name_list`, bump `SpRev`. No CN is read or charged: the
group is in no cntlr's footprint (Terminology and object model), and the
clone's dm-clone keeps its metadata on the group. Reply `clone_id`.

The bound: a destination is refused unless its dm-clone metadata, the
budget of Metadata units in bytes (`common.CloneMetaBytes`, unrounded),
fits the data region of one side of the group, the md layout having taken
its meta region. Reason: every clone meta group has one shape,
`CloneMetaGrpExtCnt` extents per side, which have room for the metadata of
any realistic volume at the default block size; the bound depends on the
extent and on the block, a region being one block, so it is lowest at the
smallest extent and the smallest block. It is a property of the request against
the pool's own geometry, which no capacity frees, hence
`FAILED_PRECONDITION`.

The optimal IO size: a clone's dm-clone is held to the bound of Common
validation, the stripe's product. `CreateClone` judges the dm-clone's
optimal IO size after the metadata bound, from the source geometry the
request names and the destination pool's stored one. That size is the
kernel's: the least
common multiple of the source's `src_stripe_size` times `src_slice_cnt`
and the pool's stripe times its slice count, where that multiple is at
least one region, the pool's block, and a whole number of regions, else
the block. Reason: a host that reads the identity of the clone's
namespace while the dm-clone serves under it takes that size, and keeps it
after the clone ends until it reads the identity again, so the clone's
hosts would send commands the controller node refuses although each pool
alone keeps the bound. The price: pools whose slice counts are powers of
two clone into each other freely at the defaults, but a clone that
involves another slice count can be refused, a one-slice volume into some
such pools among them, and every clone into a pool whose block is over the
bound is refused.

On the primary cntlr the clone's build ends in the stack of fig.
`090Clone`: the dm-clone `CnCloneFinalName` — its metadata the device of
the clone's clone meta group, its md array or its `CnGrpName` (Primary
cntlr, step 2), its destination the destination td's `CnRaid0Name`, its
source the connected source namespace, its region one `block_size` of
this SP — with each destination-td namespace that is not effectively
suspended reloaded onto it and moved to ANA `optimized`; `auto_resume` is
what overrides a stored `suspended` true (`cnagent.md` CN16). An
effectively suspended namespace stays parked, live, on the td's dm-error
and `inaccessible` (nothing is dm-suspended, so there is no resume step —
Namespace suspend semantics). `cnagent.md` CN18 is the sequence. The
primary builds none of it until every side of the clone meta group's
`leg_list` is provisioned ([D15]): until then, below `SP_LEVEL_NO_CLONE`,
the clone's two rows read `RES_STATUS_PROVISIONING`, which sets no health
epoch, and the destination td's namespaces wait in the inaccessible group,
deferred with the clone (`cnagent.md` CN16, CN18); at that level and
above the level wins: the rows report it, and the group defers no
namespace (`cnagent.md` CN9, CN19). A new primary and a rebooted CN
assemble the group and create the dm-clone again over the metadata it
holds, and a restarted agent keeps the dm-clone it finds (`cnagent.md`
CN2), so the copy goes on from where it was (Clone metadata durability).

Admission: the DNs of the clone meta group, the bound and
`MaxCloneCntPerSp` bind, and nothing on a CN does.

**DeleteClone** — Errors: `FAILED_PRECONDITION` when `force` is false and
hydration is not complete — checked outside the STM through `GetCntlrInfo`
of the primary (`clone_id_to_dm_clone.details` carries the dm-clone
status), which answers from the agent's latest observation of the cntlr
(Live-state reporting); an unreachable agent is `FAILED_PRECONDITION` too,
and so is an SP with no primary cntlr while `force` is false (nobody to
prove hydration with). An observation is proof enough because a copy only
advances: one that lags the node shows no more of the copy than the node
holds, so the worst a late observation gives is a refusal the caller
repeats; an agent that holds no observation of the cntlr yet reports no
row, which refuses. A delete of a
clone whose `deleting` is **already** true returns OK with no writes, no
revision bump and **no agent call**, with or without `force`; a stale
revision token is still `ABORTED` ahead of it
(`dnv-worker.md` CLD3). Action: the deciding STM latches and writes
nothing beyond the latch: `Clone.deleting` true, `suspended` false on
every namespace whose `td_id` is the clone's `dst_td_id`, and one `SpRev`
bump. It does not delete the `Clone` key, touch a chunk key or shrink
`clone_name_list`: the key and its list entry survive until the drain's
last transaction, and the resume rides the latch so that it and the
fan-out exclusion land in one bump (`dnv-worker.md` CLD4); `gateway.md`,
Clones carries the two phases out. Reply `clone_id`.

**The worker's latch.** The sp worker latches a clone itself once the
current primary's latest report shows its copy whole, by the proof above,
with the same transaction, `model.LatchClone` (`dnv-worker.md` CLD13):
every clone, with no flag. Reason: a whole copy needs its source no more,
while a dm-clone that stayed would need the source at every rebuild — a
role move, a CN reboot, a level step — and take the volume out of service
while the source is away (Known limits). So a clone leaves by itself once
its copy is whole, its destination's namespaces resumed and then served
by the destination's raid0; `DeleteClone` without `force` starts the same
latch at once, and with `force` stops a clone whose copy is not whole. A
`DeleteClone` of a clone the worker latched is the no-op above, and of
one whose drain removed it `NOT_FOUND`, as for every absent object; one
whose clone was drained and created again under the name between its first
read and its deciding STM is `ABORTED`, with or without `force`, as what
that read found, the proof included, is of the old clone. A
call that needs a live clone — `AppendCloneBitmap`, `UpdateCloneTrConf` —
may likewise find a whole copy's clone `deleting` or gone; the copy needs
neither then.

The teardown is the sp worker's clone drain (`dnv-worker.md`, The clone
drain): from the first post-latch fan-out the clone is absent from every
cntlr's `clone_list` and from the primary's chunk-push plans, so the cn
agent's sweep (Teardown by sweep) removes its stack, the array or group
device and the legs of its clone meta group included, and its
`LocalCloneBmPath` files by name and disconnects a source no other clone on
the node uses: a transfer of the cluster by its NQN, and at node level a
source in no dnv namespace or a transfer of another cluster that one of its
controllers opened with the node's host NQN (`cnagent.md` CN21;
`dnv-worker.md` CLD5), while the worker deletes the chunk keys in batches
and then the `Clone` key together with its `clone_name_list` entry, giving
the sides of its clone meta group back to their DNs in that transaction,
the sides of the group's repair and retired legs with them, as it deletes
their records, which takes their pointers out of the DNs' records. The sp
worker drives those sides until then, and each DN's agent then sees its
side's pointer disappear and tears the side down (`dnv-worker.md` CLD5,
CLD9).

No migration moves a leg of a clone meta group: `CreateMigration` refuses
one of its sides `FAILED_PRECONDITION` naming the clone (Migrations), and
the cn agent's leg bitmap read, which only a migration uses, refuses one of
its legs (Bitmap reads). Reason: a clone is a copy in flight, and
moving a leg of its group by migration would need a clone-keyed twin of the
whole migration path, while a leg of an md-raid1 clone meta group is
replaced by a repair, which takes a clone meta group as it takes a slice's
and refuses one whose clone is being deleted (Repairs).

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
`DeleteThinDevice` of the destination td, and a `CreateThinDevice`
snapshotting it (Thin devices), keep failing for the same reason; the
draining clone's clone meta group keeps its DN extents until then, so a
scan for other groups sees those DNs that much fuller; and
`DeleteStoragePool` keeps refusing while any clone drains — its refusal
names the first kind of object the pool still holds, checking thin devices
first, and a draining clone's destination td cannot be deleted while the
clone exists, so the thin-device refusal is the one a caller meets. A
top-down teardown is therefore: delete the clone, poll `GetClone` until
`NOT_FOUND`, then delete the td or the SP.

**GetClone** — STM read.

**UpdateCloneTrConf** — Errors: `INVALID_ARGUMENT` for the list rules of
`CreateClone`'s `src_tr_conf`; `NOT_FOUND` clone; `FAILED_PRECONDITION`
while the clone's `deleting` is true. STM: replace `src_tr_conf_list`, bump
`SpRev` (used when the source SP's cntlrs moved); the primary reconnects.

**AppendCloneBitmap** — Errors: `FAILED_PRECONDITION` when the clone's
`deleting` is true (`DeleteClone` is the only RPC allowed to act on a
deleting clone, and a racing append could otherwise write a chunk key
behind the drain — which is also what makes the drain's final emptiness
guard stable, `dnv-worker.md` CLD1); `INVALID_ARGUMENT` empty `bitmap`;
`INVALID_ARGUMENT` a `bitmap` longer than `CloneBmChunkBytes` (stateless,
judged on this request alone); `INVALID_ARGUMENT` `src_slice_idx` at or
above `Clone.src_slice_cnt`; `INVALID_ARGUMENT` `bm_idx` at or above
`MaxCloneBmCnt`; `INVALID_ARGUMENT` an optional `src_start_block` sent
beside a `bm_idx` other than zero or an `offset`, one that is not a
multiple of 8, one that falls past the last chunk, or one whose page would
cross the end of its chunk;
`FAILED_PRECONDITION`, naming the stored chunk's length,
when the optional `offset` is present and is neither that length nor the
place where the same bytes already stand; `RESOURCE_EXHAUSTED` when the
stored chunk plus the new page would exceed `CloneBmChunkBytes` — the
chunk's ceiling reached by previous appends.
A request that carries `src_start_block` takes its place from it, the
first block of the source slice the page covers, as the bitmap read's
reply names it: the chunk and the offset its bit falls on, byte
`src_start_block`/8 of the slice's bitmap in chunks of
`CloneBmChunkBytes`, as if it carried that `bm_idx` and `offset`, so a
caller that copies the reply's place cannot put the page at a wrong one.
Action: STM: append the bytes to the `CloneBitmap` key of
(`src_slice_idx`, `bm_idx`) (created if absent), bump `SpRev`. The `Clone`
record is not rewritten. A request that carries `offset` appends only at
the stored chunk's length, and when its bytes already stand at the offset
it names it answers OK and writes nothing, no revision bump included, judged before
the ceiling: a page whose answer was lost can be sent again and the chunk's
later bits stay where they are. Without `offset` the page lands at the
chunk's end whatever was sent before (Known limits). These are the **source bitmaps**: bit *k* of
source slice `src_slice_idx` covers `src_block_size` bytes of that slice's
local address space; **1 = the source never wrote there, so the region is
skippable**. Read as this paragraph says below, they are a pure
optimization delivered through
`PushCloneBitmap` (Bitmap push protocol) and are safe to apply at any
time, one that arrives once the ns-devs map the dm-clone included (Bitmap
push protocol, The apply pauses the writers), and the copy's durability
never depends on them (Clone metadata durability). **The gateway reads a
source bitmap only once no namespace of the pool can write the source**:
`GetThinDeviceBitmap` is refused until the source pool's primary reports
every namespace on the thin device parked (Bitmap reads); a transfer's own
export is not checked (Known limits). For a
transfer's origin, the only namespace of its volume (Transfers), that is
once the primary has applied the transfer's `auto_suspend` move of it
(`cnagent.md` CN16), which can be after `CreateTransfer` has replied; a
thin device no namespace exports is read at once. A page read while the
source still took writes would mark as never written every block the
source wrote afterwards, and the clone would serve zeros there. A source
that keeps taking writes, one under a transfer with `auto_suspend` false
among them, gets no bitmap and is copied whole. A thin device a clone
fills is refused too, as its dm-clone still writes it.

A slice's bitmap is split into up to `MaxCloneBmCnt` fixed-capacity chunks
of `CloneBmChunkBytes` each: chunk (s, b) holds the bytes of source slice
s's bitmap from offset b·C on, at most C of them, C being
`CloneBmChunkBytes`. Positions across chunks are fixed by `bm_idx` alone —
no chunk's meaning depends on any other chunk's existence or length — so a
caller may append to any (s, b) at any time, in any order, and may leave
chunks unsent entirely; an absent chunk is semantically all-zero
(all-written) and a short chunk's missing tail reads as written, both the
safe direction. **Within** one chunk a page lands at the chunk's current
length, so the pages of one chunk must arrive in slice-bitmap order — the
per-slice append contract scoped down to a chunk, which exists because
callers page the source bitmap through `GetThinDeviceBitmap` and because
etcd values are size-limited. A chunk already pushed and acknowledged may
keep growing ([D8]).

The `Clone` record carries no chunk count: the set of a clone's chunks is
the set of its `CloneBitmap` keys (Key table), which is what the drain and
`PushCloneBitmap` read.

### Transfers

```mermaid
flowchart BT
    subgraph prim["Primary Cntlr (source SP) — transfer active"]
        SL0["slice 0"]
        SL1["slice 1 …"]
        R["raid0 of the origin td<br/>CnRaid0Name"]
        LX["CnXferFinalName<br/>(dm-linear on the raid0)"]
        NX["nvmet subsystem<br/>XferNqn"]
        LP["CnNsDevName (parked)"]
        NP["nvmet target<br/>(origin ns)"]
        SL0 --> R
        SL1 --> R
        R --> LX
        LX --> NX
        LP --> NP
    end
    subgraph stby["Standby Cntlr (source SP)"]
        LEGS["legs …"]
        EX["CnXferFinalName<br/>(dm-error backed)"]
        NXS["nvmet subsystem<br/>XferNqn"]
        ES["dm-error"]
        LS["CnNsDevName"]
        NS2["nvmet target<br/>(origin ns)"]
        EX --> NXS
        ES --> LS
        LS --> NS2
    end
    SIDES["sides"] --> LEGS
    NX ==>|"nvme-of, allowed_hosts = dst cntlrs"| DST["destination SP primary's clone"]
    NXS -.->|"ANA inaccessible"| DST
    NP -.->|"ANA inaccessible"| H["hosts"]
    NS2 -.->|"ANA inaccessible"| H
```

*Fig. `100Transfer` — after `CreateTransfer` with `auto_suspend` true the
origin namespace is parked everywhere; the xfer subsystem is the only live
reader and writer of the bytes, served by the primary.*

**CreateTransfer** — Errors: `ALREADY_EXISTS`; `RESOURCE_EXHAUSTED` at
`MaxXferCntPerSp`; `NOT_FOUND` for an `ori_nqn` or an `ori_ns_idx` the SP
does not hold; `FAILED_PRECONDITION` for an origin whose td another
namespace of the SP also lies on (below), and for an origin whose td is a
clone's destination, for as long as the clone's record exists, the message
naming the clone: that td's raid0 has holes below the dm-clone until the
copy is whole, and the transfer would export them, so a third pool's copy
would read zeros there. Should a record written before this refusal hold
such a pair, the primary holds the transfer on its error table and
inaccessible (`cnagent.md` CN17), which stops new damage but does not repair
it: a copy that already read through the transfer took zeros for regions not
yet filled and marked them copied, so it is aborted and done again;
`INVALID_ARGUMENT` for the NQN rules of Common validation on
`ori_nqn`, the dnv-namespace one included, and for the host-NQN rules on
`allowed_hosts`, where callers put the destination cntlrs' `CnHostNqn`s.
Action: STM: `xfer_id` from `next_id`, write the `Transfer` with
`own_identity` set, append the name to `xfer_name_list`, bump `SpRev`;
reply `xfer_id`. Every cntlr
creates the xfer stack (`cnagent.md` CN17), a disabled cntlr in the
standby shape: the primary builds `CnXferFinalName`, a dm-linear on the
origin td's raid0, and exports it as subsystem `XferNqn` on the CN's port
— nsid `ori_ns_idx`, the nguid and uuid of `common.XferNsIdentity`,
made from the cluster, pool and transfer ids (the origin namespace's
`dev_nguid` and `dev_uuid` for a record without `own_identity`, one made
before the field), `allowed_hosts` from the record, verbatim — an empty list admits no host
(Primary cntlr) —, the cntlid bounds of `Cntlr.cntlid_slot`; the standbys
and a disabled cntlr export the same subsystem backed by a dm-error
`CnXferFinalName`, with ANA inaccessible (fig. `100Transfer`, right half).
Reason for an identity of its own: a Linux host refuses, over fabrics, a
namespace whose uuid or nguid another subsystem of the machine holds (the
NVMe host core's check of duplicate ids), so on a machine that is a host of the
volume and a controller node of the destination pool the clone would find
no source; every cntlr derives the same identity, so a destination that
connects through several of them still sees one device ([D2]), and a
record made before the field keeps the origin's identity, so a transfer
that runs keeps it across an upgrade.
Iff `auto_suspend`, the origin namespace is effectively suspended on every
cntlr (the effective suspend of `cnagent.md` CN16): each cntlr, the
primary included, parks the namespace's `CnNsDevName` on its td's dm-error
and holds the namespace in the inaccessible ANA group, each from its own
request, so the destination clone is the only reader and writer of the
bytes (Namespace suspend semantics).

While a transfer lives its origin is the transfer's: every cntlr builds its
xfer stack from the origin namespace, the primary's mapping the origin's td
where it serves the transfer and each standby's error table taking its size
from it, so `DeleteNamespace` and `UpdateNamespaceDev` of the origin are
refused `FAILED_PRECONDITION`, and `CreateNamespace` refuses the place
(`ori_nqn`, `ori_ns_idx`) while a transfer names it. Reason: a deleted
origin leaves every cntlr reporting the transfer in error and the
destination reading errors, and a repointed one moves a live copy to another
td, so a clone would end as a mix of two devices with no error; a new
namespace at a place a transfer still names would become that transfer's
origin unasked. The guard reads the pool's transfer list and each listed
transfer in the same STM; a transfer created or deleted meanwhile rewrites
that list, so the commit fails and the STM runs again.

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
own ns-dev, and the td the primary's xfer stack maps does not change.

**DeleteTransfer** — `force` false **finalizes** a completed hand-over:
the STM additionally sets `suspended` true on the origin namespace, so the
source stays parked after the xfer object disappears. `force` true
**aborts**: `suspended` is left false, so the next syncup restores normal
service (the ns-dev reloaded onto the raid0, ANA back). Action: STM: remove
the name from `xfer_name_list`, delete the `Transfer`, set `suspended` when
finalizing, bump `SpRev`; the agents drop the xfer subsystem and its dm
devices. Reply `xfer_id`.

**GetTransfer** — one STM read. **UpdateTransferHosts** — STM: replace
`allowed_hosts`, bump `SpRev` (a destination cntlr moved to another CN).

### Migrations

The data-plane procedure and its figure, fig. `080Migration`, are under
Migration.

**CreateMigration** — Errors, in this order, every one but the last
answered before the scan for a DN: `RESOURCE_EXHAUSTED` at
`MaxMigrCntPerSp`; `ALREADY_EXISTS` for a name already in `migr_name_list`,
so a re-send of a created migration hears it rather than a refusal of its
leg or a scan's shortfall, unless that migration filled the pool to
`MaxMigrCntPerSp`, when the ceiling answers first; `FAILED_PRECONDITION`
when the pool's `data_block_size` is over `MaxNvmeTcpCmdBytes`, which only
a pool stored before the block's bound has (Common validation), the message
naming the block and the bound; `NOT_FOUND` when `src_side_id` is in no leg
of the SP — a repair's new leg is no leg of its group before its finish,
and a retired leg is no leg, so their sides are not found (Repairs, Retired
legs); `FAILED_PRECONDITION` when it is a side of a clone meta group, which
no migration moves (Clones), or of the bad leg of a repair, which the
repair replaces (Repair), or when the owning leg already has two sides (a
migration is already running on it); `FAILED_PRECONDITION` when
`cntlid_slot_list` holds no slot different from the source side's (cntlid
slots: such an SP cannot migrate this leg at all; `gateway.md`,
Migrations); `RESOURCE_EXHAUSTED` when no DN is a candidate (Per-operation
allocation) — a DN without room in its clone-metadata area for the
migration's units is no candidate, and a refusal for want of that room says
no DN has metadata room (Metadata units).

Action: allocate one DN (Per-operation allocation), with every DN whose
stored `host_name` is the source DN's on the black list beside the group's
DNs, but not among the tier-1 locations (Disk node, the `SideToCnNqn` note
under Per side): two dn agents of one kernel export the two sides of one
leg as one subsystem and one namespace, so each would take them from the
other, the leg would have no steady path, and the source side's removal at
the finish could take the export the destination serves through. When the
scan then finds no DN, and another DN shares the source's host name, the
`RESOURCE_EXHAUSTED` says so. The deciding STM drops a pick whose DN's
record, as it reads it, carries the source DN's host name, as a changed
candidate (`gateway.md` GW9): a DN created on the source's machine after
the plan listed the machine's DNs, or deleted and created again at the
pick's address. The source DN's own host name cannot change while it
holds the source side. The deciding STM also drops
a pick when the group, as that STM reads it, occupies a DN the scan's read
of the group did not, and the scan and the STM re-run as a unit from a fresh
read of the group (`gateway.md` GW9): the scan's black list and tier-1
locations come from that earlier read, so a side hung off the group since —
a migration of its other leg, a repair's new leg — could put the
pick on its DN or in its failure domain. A pick whose DN's record no longer
has room for the migration's units is dropped the same way (Metadata units).
In the STM: `migr_id` and `dst_side_id` from `next_id`; a new `Side`
appended to the leg's `side_list`, with a `cntlid_slot` from
`cntlid_slot_list` different from the source side's — the only slot
constraint sides have (cntlid slots) —, `addr_port` and `nvme_tr_conf`
copied from the destination DN, and `provisioned` false ([D15]); a
`Migration` written with `migr_id`, `src_side_id`, `dst_side_id`, the
request's `dm_clone_conf`, its `meta_units` and `cutover_pending` set, its name appended to `migr_name_list`; the
destination DN's bookkeeping — the side in its `side_ptr_list`, the group's
`ext_cnt` taken from its `free_ext_cnt`, the migration's units added to its
`used_meta_units`, its capacity key per Capacity index keys, its `DnRev`
bumped —; a `SpRev` bump. Reply `migr_id`. The destination side therefore
takes its clone-metadata run and then provisions (Side provisioning
protocol) before any migration machinery starts (Migration, Phase 0); until
the sp worker's cutover, which comes only after it flips the destination
provisioned, `migr_src_conf.dst_provisioned` false keeps the source side
serving untouched (Migration, which carries the data-plane choreography).
Only the cutover clears `cutover_pending`, and nothing sets it again.

**Admission.** The DN candidate scan covers extents and metadata units.
The destination DN's [D13] clone-metadata area — `DnCloneMetaSize` bytes
of `DnCloneMetaUnit` units per **DN**, shared by every destination role
the node hosts across every SP — gives each migration a run of a fixed
base plus one byte per region of the side, rounded up to whole units, so
the area bounds the concurrent destination roles of one DN, the more
tightly the larger the side and the smaller the block size; the gateway
counts the area's units and creates no migration whose destination lacks
the room (Metadata units). `MaxMigrCntPerSp` bounds none of this. A
destination whose area still has no free run for it (Metadata units,
Contiguous runs) takes no run, zeroes nothing and reports its rows
`RES_STATUS_PROVISIONING` with the area's text, so the source keeps serving
as if no migration had started (`dnagent.md` DN13).

**FinishMigration** — Errors: `FAILED_PRECONDITION` while the migration's
`cutover_pending` is set, with `force` or without, decided from the record
before any agent call, its message saying that the cutover has not started
and to cancel the migration instead; `FAILED_PRECONDITION` when `force` is
false and hydration is incomplete, which is checked outside the STM through
`GetSideInfo` of the **destination** side
(`migr_dst_info.dm_clone_info.details`), which answers from the agent's
latest observation of the side, proof enough for the reason `DeleteClone`
gives (Clones); an agent that does not answer that call is
`FAILED_PRECONDITION` too (`gateway.md` AG3); `ABORTED` when the pool or
the migration of that name at the decision is another one than the first
read found, by its id, whatever `force` (`gateway.md` AG4). `force` skips the hydration
proof and nothing else, so a forced finish after the cutover succeeds at
any copy level, and the leg then serves the destination's recycled bytes
where the copy had not reached (System overview; Known limits). Reason:
before the cutover the source
still serves the leg and the destination holds no copied byte, so a finish
then would drop the side that serves for one that holds nothing; a cutover
that never comes is ended by a cancel (Migration). Action: STM:
remove the **source** `Side` from the leg, the destination side becoming
its only one; the source DN's bookkeeping (pointer out, extents back,
capacity key per Capacity index keys, `DnRev`); the destination DN's
metadata units back, the migration's `meta_units` leaving its
`used_meta_units` — a write that changes only units, so the destination's
`DnRev` stays (Metadata units); delete the `Migration` and remove the
name from `migr_name_list`; bump `SpRev`. The destination agent reloads its per-cntlr dm-linears from the
dm-clone straight onto the side device and drops the dm-clone, the
metadata wrapper and its slot, the nvme host connection and the
migration's `LocalMigrBmPath` files (`dnagent.md` DN13); the source DN agent sees the pointer disappear and tears the side
down. Reply `migr_id`.

**CancelMigration** — Errors: `FAILED_PRECONDITION` once the migration's
`cutover_pending` is clear, unless `force` is set, decided from the record
alone. Reason: from the cutover's transaction on, the destination may
serve and hold the only copy of the leg's writes since, and a cancel throws
it away: the source then serves its content as of the cutover, so this
leg loses every write since, and a block the pool first mapped after the
destination began to serve reads the source's old extent bytes, possibly
another pool's. The gateway cannot tell whether the destination has served
without a call to an agent, and the flag is in etcd and exact, so it
refuses from the cutover on; `force` is the operator's way out, and The
forced cancel, below, is what it costs. Action: the mirror rollback: the
STM removes the **destination** `Side` and the `Migration`, returns the
destination DN's extents and the migration's metadata units, and bumps
`SpRev` and the destination's `DnRev`. The source side returns to normal
service on the next `SyncupSide` (ANA back, the migration export dropped),
or, before the cutover, simply keeps serving; the destination agent tears
its stack down, the `LocalMigrBmPath` files included. A cancel before the
cutover needs no force, and it is how an operator ends a migration whose
cutover never comes (Migration). Reply `migr_id`, and for a forced cancel
after the cutover `copy_again` and `loss` (below).

**The forced cancel.** A cancel after the cutover does three things more.
First, its write marks the leg: `Leg.recopy_revision`, the `SpRev`
revision the write commits. The leg's content is the source's as of the
cutover. The primary then reads whether the leg's one side alone serves it
on its node, the leg row reading `RES_STATUS_OK` with
`RES_REASON_LEG_PATH_NOT_SOLE` while another controller of the leg's
subsystem, as the destination's, could take its IO now or after a
reconnect (`cnagent.md` CN28). In an md-raid1 group of more than one leg md counts the leg whole,
so reads would return its old bytes, while the other leg holds the writes
since: the primary takes the leg's member out of the array, zeroes its md
superblock and adds it fresh, and md copies the whole leg from a member in
sync (`cnagent.md` CN12, The recopy); it does so only while the leg's own
side alone serves the leg on its node, so the copy never goes to the
destination. The worker clears the mark once a report of the primary at or
past the mark's revision names the recopy with the leg in sync, or, in any
other group, reads the leg served by its own side alone (`dnv-worker.md`
AR13). Until the primary's recopy begins, a read can still return the
leg's old bytes: a few seconds, from the source's return until the
primary's converge, which the answer's wait covers. Second, the reply
says what the cancel cost: `copy_again`, from the write, when the primary
is to copy the leg again, and `loss`, a text, where the writes since the
cutover are lost on the leg, or may be: a pool that keeps one leg per
group, a primary's report, read before the write outside the transaction,
that holds no other leg of the group in sync, one that did not answer, or
a pool with no primary to ask.
That report only words the reply; the transaction decides. Third, after
the write it waits until the primary uses the old side's path alone: until
the primary's report, at or past the cancel's revision, reads the leg's
row `RES_STATUS_OK` with no reason and, where the primary is to copy the
leg again beside another leg in sync, names the cancel's revision as the
recopy it began (`GrpInfo.leg_id_to_recopy_revision`), trying again each
second, for at most `MigrCancelWaitSeconds`, so a host write after the
answer lands on the source and a read after it no longer meets the leg's
old bytes. Before the answer, the primary can still write the leg to the
destination, which the cancel throws away. Where the leg is copied again,
the wait also ends, with no report read, once the leg in etcd no longer
carries the cancel's mark: the sp worker cleared it, which it does only
once a report at or past the mark's revision shows the copy done with the
leg in sync (`dnv-worker.md` AR13); a later write replaced it, a repair's
move to ABORTED, which marks only a bad leg md does not hold, or a second
forced cancel, whose own wait follows its own copy; or the leg left the
pool's groups. Reason: the primary names the recopy only while the mark
stands, so a small leg copied between two tries would leave no report
that names it, and the wait would run to its bound though the copy is
done. At the bound it answers
`DEADLINE_EXCEEDED`, the cancel committed, naming the cancel's revision
and carrying the `loss`, and the operator checks with `dnvctl cntlr
inspect`, before any write, that `applied_revision` reaches that revision
and the leg row reads OK with no reason, as a report from before the
cancel, when the leg had two sides, reads that too. A forced cancel thus
loses nothing a host was told was done in an md-raid1 group with another
leg in sync, when no host writes until its answer; in a pool that keeps one
leg per group the writes since the cutover are lost, which the reply's
`loss` says (`scope.md` entry "A forced migration cancel after the cutover
loses the writes since, where no other leg holds them").

**GetMigration** — one STM read; the reply is the record as stored, its
`cutover_pending` included, which tells whether a finish can succeed yet.

**The migration bitmap.** No call of the gateway carries it, and this
design keeps none of it in etcd (an older build's keys of it are deleted
when the migration ends, Upgrade in lockstep). The sp worker reads the leg's bitmap once the copy may
start (Migration; `dnv-worker.md` BM7) and pushes it to the destination DN in pieces
(Bitmap push protocol; `dnv-worker.md` BM7). The pieces concatenate, in
`bm_idx` order, into one bitmap over the **leg's data region**: bit k
covers `block_size` bytes, and **1 means never written, hence
skippable**. The destination agent shifts the bitmap by the leg's
`meta_blocks` (`migr_dst_conf.meta_blocks`: the meta region — md
superblock, bitmap, health block — must always be copied, Group on-leg
layout: meta region, data region, health block) and discards the fully
skippable dm-clone regions (`dnagent.md` DN15).

### Repairs

A repair replaces the bad leg of an md-raid1 group by its new leg
(Terminology and object model); its stages, what the primary and the sp
worker do with it, its finish and its cancel are the procedure Repair. The
calls take the group of a slice or a clone's clone meta group alike:
`CreateRepair` looks `grp_id`, which is unique in the SP, up among the
slices and then among the clones, and the repair records the parent it
found, which every later call that writes the group reads, checking that
it still holds the group; on a clone meta group the clone's record is
written where a slice's would be. `ForceStartGroup`, which writes the
group, its repair's `keep` fields and its retired legs' `keep`, and
`UpdateGroupOperatorInCharge`, which writes the group alone, look their
`grp_id` up the same way. Reason: one call
for both kinds of group is less to get right than a twin per kind, and a
group never moves to another parent, so the record stays true for the
repair's life. A clone being deleted is refused `FAILED_PRECONDITION` by
every call that writes
(`dnv-worker.md` CLD1): the clone drain's final transaction gives the
group back with its repair. A deleting pool is refused by the same calls,
by the rule of `service Gateway` — RPC specifications, and its drain
deletes its repairs (`dnv-worker.md` SPD15). A call that writes carries the
revision token (`gateway.md` GW6). A call that the repair's stage does not
allow is refused `FAILED_PRECONDITION` with the stage in its message
(Repair).

A repair whose `rep_name` starts with the reserved prefix (Common
validation) is the sp worker's repair; any other is an operator's repair.
Five rules tell them apart. First, `CreateRepair`'s level gate: it refuses
a worker's repair at an `sp_level` at or above `SP_LEVEL_NO_THINPOOL`, and
an operator's only at or above `SP_LEVEL_NO_REDUND`. Reason: the worker's
create is a reaction, and no reaction runs at the levels where reactions
stop (Automatic reactions); an operator's own call is no reaction, and it
needs only a group array for the new leg to join, which every level below
`SP_LEVEL_NO_REDUND` builds (SpLevel). Second, `CreateRepair` refuses a
worker's repair while its group's `operator_in_charge` flag is set
(`model.ReasonGrpOperatorInCharge`), and never refuses an operator's repair
for the flag. Reason: the sp worker's pass holds its create under the flag
(`dnv-worker.md` AR8), and a pass built from a snapshot older than the flag
must not slip through. Third, a worker's repair always takes a fresh new
leg, and may take one while its group is at the retired-leg bound. Fourth,
the finish of a worker's repair at that bound gives back the group's oldest
retired leg that does not carry `keep`, and is refused when every one
carries it (FinishRepair). Fifth, the bad leg's health: a worker's repair
may take a bad leg with no health epoch when the primary's report names
md's bad-block ranges on its member (The md check), and an operator's
repair one whose row the report gives an identity reason, whatever its
epoch (an undecided one only with `force_undecided`), which its create
records as `keep_bad_legs` so that the finish retires the leg with `keep`
(A leg of another identity). The other calls that address a repair take a
pool at every level and a repair of either kind, so that an operator can
still finish, abort or cancel any repair at the levels where reactions
stop.

An operator takes a group over from the worker with the group's
`operator_in_charge` flag (UpdateGroupOperatorInCharge): they set the flag,
abort and cancel the worker's repair, create their own, finish it, and
clear the flag. The flag may be set before the worker's repair exists, and
then the worker creates none, or after, and then the operator aborts the
worker's repair while it is CREATED and cancels it once it is ABORTED.
Reason: without the flag the worker would create its repair again at once
after the cancel, and no call changes a pool's `event_threshold` once it is
made; the flag is the group's, not a level or a flag of the pool, so that
it stops five things of that group alone: the worker's create of a repair
(`dnv-worker.md` AR8), the withdrawal of a stuck grow, auto-grow's
(`dnv-worker.md` AR6) and the operator's own `WithdrawGrow` alike, which
is refused, FAILED_PRECONDITION, until the flag is cleared, the end leg repair gives a bad leg's migration
(`dnv-worker.md` AR8), the md check, which the worker does not ask for and
withdraws when it stands (`dnv-worker.md` AR16), and the primary's new
assembly of a broken array (`cnagent.md` CN12). Failover, auto-grow's
grows and the other reactions run, the pool's IO goes on, and a level keeps its one
meaning, the parts of the pool it switches off (SpLevel). The worker still
drives a worker's repair that exists (`dnv-worker.md` AR8): its drive step
may cancel the aborted repair first, which the operator's cancel then meets
as `NOT_FOUND`, and a worker's repair can reach STARTED before the abort or
in its race (Repair, The abort protocol), since the primary adds a repair's
new leg once it can and the stage moves follow its report (`cnagent.md`
CN12, `dnv-worker.md` AR11). Such a repair takes no abort and no cancel,
and is finished, by the drive step or by the operator. An operator who has
raised the level to where reactions stop, as for a forced start, sets the
flag before lowering it again, which leaves the worker no pass in which to
create its repair.

**CreateRepair** — inputs `rep_name`, `grp_id`, `bad_leg_id_list`, for
the new leg either `retired_leg_id`, a retired leg of the group, or, when
that is zero, `dn_selector`, the `NodeSelector` whose lists filter the
fresh new leg's scan (Finding DN candidates, Per-operation allocation),
`force`, the operator's force, which the `Repair` record keeps: the primary
then copies over a leg of another md identity, the new leg taken back and
the bad leg once the repair is aborted (Repair, What the primary does), and
`force_undecided`, which the record does not keep: it takes a bad leg the
primary cannot tell the identity of (A leg of another identity, below).
Errors, in the order a request meets them: `INVALID_ARGUMENT` when
`rep_name` breaks Common validation, the reserved prefix included, or
`bad_leg_id_list` holds other than one leg id; `FAILED_PRECONDITION` at an
`sp_level` at or above the level gate of the name's kind (above), which
for a name the gateway passes is the operator's, `SP_LEVEL_NO_REDUND`;
`INVALID_ARGUMENT` when the pool is `RedundNone`, whose groups have no
redundancy to repair; `ALREADY_EXISTS` for a name already in
`repair_name_list`; `NOT_FOUND` when `grp_id` is in no group of the pool's
slices or clones; `FAILED_PRECONDITION` when the group's clone is being
deleted, for a worker's repair while the group's `operator_in_charge` flag
is set (`model.ReasonGrpOperatorInCharge`), which comes before the
group's repair since the flag is the lasting cause of the two, or when the
group has a repair (`model.ReasonGrpHasRepair`) —
one repair per group, since two would race for one place in its array,
which the group's `rep_name` lets the transaction check without a scan —;
`NOT_FOUND` when the bad leg is not in the
group's `leg_list`; `FAILED_PRECONDITION` when the bad leg has two sides
(a migration holds the leg); then the bad leg's health, judged on its
record and on the primary's latest report (A leg of another identity,
below): `FAILED_PRECONDITION` for a leg the report marks of an undecided
identity when the request does not set `force_undecided`, the message
naming the flag, and for any leg the report marks with no identity reason
whose `err_epoch` is zero, the message saying to use a migration: a
healthy leg is moved, not repaired — or, in a pool stored with a data block
over the block's bound, which refuses every migration (Common validation),
to move the pool's volumes to a new pool —, save a worker's repair whose create
says it repairs the leg for md's bad-block ranges, which the primary's
reading names and no record holds (The md check; `dnv-worker.md` MD6).
Then,
for a new leg from a retired leg: `FAILED_PRECONDITION` for a worker's
repair, which always takes a fresh new leg, since md writes onto the new
leg, so taking a retired leg back writes over its kept copy, and only an
operator's repair makes that choice (Retired legs); `NOT_FOUND` when
`retired_leg_id` is not in `retired_leg_id_list`; `FAILED_PRECONDITION`
when it is a retired leg of another group, when its side's `err_epoch` is
set, or when its side's DN holds a leg of the group other than the bad
leg, since the group's legs sit on different DNs after the finish. For a
fresh new leg: `RESOURCE_EXHAUSTED` when the group holds
`MaxRetiredLegPerGrp` retired legs and the repair is an operator's, the
message saying to delete one (Retired legs), or when no DN is a candidate
(Per-operation allocation). A worker's repair takes its fresh new leg at
that bound too: the worker does not wait at the create for an operator to
free room, and its finish gives back the group's oldest retired leg that
does not carry `keep` (FinishRepair), or waits while every one carries
it. `CreateRepair` reads the report's row of the bad leg alone, never the
group's, so the group's row cannot gate an operator's create: a repair of
a group whose array does not run waits in CREATED until it runs, and the
operator aborts it if they change their mind (Repair).

**A leg of another identity.** `CreateRepair` reads the primary's latest
report (`GetCntlrInfo`, which answers from the agent's observation) for the
bad leg's row, whatever its health epoch, after the planning read and
before the op, every round of its candidate unit (`gateway.md` GW9); the
new leg's refusals then come after the health's, as the order above says. A
leg the running array does not take back for another identity reads with
`RES_REASON_OTHER_IDENTITY` and carries no health epoch (`cnagent.md`
CN12): the running array tells which identity is current, so the leg is
taken as the bad leg with no flag, and the repair gives the group a fresh
copy in its place; the leg keeps its own copy on its side, retired at the
finish with `keep`, which the create records on the repair
(`keep_bad_legs`), so neither the retire timer nor a worker's finish at the
bound gives it back (Retired legs). A leg of an assembly's two identities
reads with `RES_REASON_IDENTITY_UNDECIDED`: the agent cannot tell which
identity is current, and a repair moves the leg to the bad leg's tier,
which an assembly decides by last (`cnagent.md` CN12), so the array
assembles from the other leg's copy and serves that copy's data. Such a leg
is taken only with `force_undecided`, the operator's word that it is the
stale copy, and whatever its epoch: an epoch from a short fault after a
forced start must not let the other copy win unasked. The record keeps
nothing of the flag, since `force`, which it keeps, makes an abort copy
over the bad leg, while an operator who aborts such a repair wants the leg
back as it is. A report that cannot be read — a pool with no primary, or an
agent that does not answer — leaves the record's answer, so a dead leg's
repair never waits on a silent primary; the refusal of a healthy leg then
says the report was not read. A reply that carries no `CntlrInfo`, as from
an agent still in its startup pass, or no row for the leg gives no reason
and leaves the record's answer too, with no word of it in a refusal; a leg
of two identities with a health epoch is then taken with no
`force_undecided` and retired without `keep` (Known limits). The report is
read outside the op's transaction (Known limits). Reason: no record holds a
leg's identity, only the primary's reading of its superblock, and an
operator's repair is the one way to give such a group its redundancy back
without a forced start.

Action. A new leg from a retired leg allocates nothing: the retired leg's
record and its entries in the group's and the pool's lists go, and its leg —
its leg id, its `leg_idx` and its side, whose DN already holds the side's
pointer and extents — becomes the new leg; the repair keeps the retired
leg's `retired_epoch` in `new_leg_id_to_retired_epoch`, and its `keep` and
its `partial` mark, when it carries them, in `new_leg_id_to_keep` and
`new_leg_id_to_partial`, for a cancel and for the forced start's refusal,
and takes one id, its `rep_id`. That create is allowed while the group holds
`MaxRetiredLegPerGrp` retired legs, since the finish then retires one leg as
the create took one; so, with the give-back of a worker's finish, a finish
never passes the bound, and a repair waits in STARTED for room only while
every retired leg of its group carries `keep` (FinishRepair). A
fresh new leg is one DN, planned in every round from a fresh read of the
group (Per-operation allocation). The deciding STM is handed the DNs that
read found in the group, and refuses as candidate changed, so that its
caller plans the round again (`gateway.md` GW9), a group that holds a DN
outside them — a migration destination added since — and a pick deleted,
disabled or otherwise taken out of allocation, or left short of extents,
since the scan. It takes three ids from `next_id`, the `rep_id`, the leg
id and the side id in that order; the new `Leg` takes the next unused
`leg_idx` of the group and one `Side` written `provisioned` false ([D15])
with the first slot of `cntlid_slot_list`; the DN's bookkeeping and
`DnRev`. Either way the STM writes the `Repair`, `REP_STAGE_CREATED` with
`try_to_abort` false and its parent's `slice_id` or `clone_name`, sets the
group's `rep_name`, lists the name in `repair_name_list`, and bumps
`SpRev`. A new leg takes no metadata units and no CN budget. Reply
`rep_id` and `new_leg_id`.

**FinishRepair** — Errors: `NOT_FOUND` for a name not in
`repair_name_list`; `FAILED_PRECONDITION` for a stage other than
`REP_STAGE_STARTED`, naming the stage, when the group's clone is
being deleted, and for a worker's repair whose group holds
`MaxRetiredLegPerGrp` retired legs that all carry `keep`
(`model.ReasonRetiredLegsKept`), since none can make room. Action: the STM, given its caller's clock as the time,
puts the new leg in the bad leg's position in `leg_list` with the bad
leg's `leg_idx`, keeping its own leg id, side and `err_epoch`; puts the
bad leg as a `RetiredLeg` under its own leg id, with its side as it is,
the group's id, its `leg_idx`, the repair's parent, the time as its
`retired_epoch` and `keep` when the repair carries `keep_bad_legs`, which a
forced start of the group sets (Repair, Forced start), and so does an
operator's create of a repair whose bad leg it takes for an identity
reason (A leg of another identity, above), or when the bad leg carries
`keep`, which the cancel of an earlier such repair left on it
(CancelRepair), and lists it in the
group's and the pool's
`retired_leg_id_list`; deletes the `Repair` and its `repair_name_list`
entry; clears the group's `rep_name`, and its forced-start mark when the
mark names the bad leg, which the finish retires; bumps `SpRev`. The bad
leg's side stays on its DN, in its `side_ptr_list`, with its extents.
Reason for the mark: one that names a leg the forced start no longer keeps
(Repair, Forced start) can never be acted on, and while the group's array
does not run no report clears it, so it would be the group's error on every
pass and hold leg repair off the group (`dnv-worker.md` AR8) until the
operator withdrew it; a mark that names the new leg stays, the leg keeping
its id in its new place. For a worker's repair whose group holds
`MaxRetiredLegPerGrp` retired legs, the same STM
first gives back the group's oldest retired leg that does not carry
`keep`, the one with the smallest `retired_epoch` and, among equal times,
the smallest leg id,
chosen inside the transaction from the records the group lists, so the
choice never depends on the order of the list: its side gives its DN the
group's `ext_cnt` and its pointer back, with the DN's capacity key and
`DnRev`, and the `RetiredLeg` and its entries in the group's and the
pool's `retired_leg_id_list` go, as `DeleteRetiredLeg` deletes one. An
operator's repair gives none back: its fresh new leg was refused at the
bound, and a new leg taken from a retired leg left a place. So no finish
passes the bound. When every retired leg of the group carries `keep`, the
worker's finish is refused and gives nothing back, and the sp worker's
pass logs the wait (`dnv-worker.md` AR8) until an operator clears a flag
or deletes a retired leg. Reason: the worker's create does not wait for
an operator to free room, but a reaction never deletes a leg that an operator or a
forced start kept, and the retire timer never runs on a group with a
repair; at the
finish the group keeps its in-sync leg and its newer retired legs, which
hold a whole copy only where the leg was in sync when it left, with no copy
onto it pending (Known limits), and a cancelled repair costs no retired
copy, since only the finish gives one back. Reply `rep_id`, the retired
leg's id, `retired_leg_id`, and the id of the retired leg the finish gave
back, `given_back_leg_id`, zero when it
gave none back, so that an operator who finishes a worker's repair learns
which kept copy went.

**CancelRepair** — Errors: `NOT_FOUND` for a name not in
`repair_name_list`; `FAILED_PRECONDITION` for a stage other than
`REP_STAGE_ABORTED`, naming the stage, and when the group's clone is
being deleted. Action: STM: a new leg taken from a retired leg goes back
as that retired leg, with the `retired_epoch`, the `keep` and the
`partial` mark the repair kept, its own
`leg_idx`, its side as it is now and the repair's parent, listed again in
the group's and the pool's lists — a cancel never destroys the kept copy,
though md may have written on it, which `partial` then says, and a forced
start may have zeroed its superblock, while it was the repair's new leg
(Repair); a fresh new leg's
side gives its DN the group's `ext_cnt` and
its pointer back, with the DN's capacity key and `DnRev`; a repair that
carries `keep_bad_legs` leaves `keep` on each of its bad legs, which stay
in the group's `leg_list` (`Leg.keep`), so a later finish that retires
such a leg retires it kept (Retired legs); the `Repair` and
its list entry go, the group's `rep_name` is cleared, and `SpRev` is
bumped. Reply `rep_id`.

**TryToAbortRepair** — Errors: `NOT_FOUND` for a name not in
`repair_name_list`; `FAILED_PRECONDITION` when the group's clone is being
deleted, and for a stage other than `REP_STAGE_CREATED`, naming the stage:
a started copy has no way back, and an aborted repair is aborted;
`FAILED_PRECONDITION` while the group's forced-start mark names the
repair's new leg. Reason for the mark: the abort ends in ABORTED, which
takes that leg out of the group, and a mark may not name the new leg of an
ABORTED repair, so a mark that names it could never act (Repair, Forced
start); and that leg can be the group's one full member, after a forced
start from it that zeroed the other members and did not start the array.
The operator withdraws the mark with `ForceStartGroup`'s cancel first, or
lets the forced start finish. Action: STM: set `try_to_abort` and bump `SpRev`; the fan-out
carries the flag to the cntlrs, and the primary's answer moves the repair to
ABORTED, or to STARTED when it added the new leg first (Repair). A CREATED
repair whose flag is already set is answered OK with no write and no bump, a
token the request carried still being checked first (`gateway.md` GW6).
Reply `rep_id`.

**ForceStartGroup** — inputs `grp_id`, `leg_id`, `cancel` and
`override_list`: the forced start of the group's array from the leg
`leg_id` names (Repair, Forced start), passing the kinds of refusal
`override_list` names (`ForcedStartOverride`: `OLDER_LEG`, `BAD_BLOCKS`,
`PARTIAL`, `COPY_TARGET`), or, with `cancel`, the withdrawal of the group's mark. Errors, in
the order a request meets them: `INVALID_ARGUMENT` when `leg_id` is set with
`cancel`, or zero without it, when an entry of `override_list` names no
refusal (`NONE` or a number the enum does not declare) or a kind is named
twice, and when `override_list` is set with `cancel`; `FAILED_PRECONDITION` at an `sp_level` at or
above `SP_LEVEL_NO_REDUND`, where no group array is built, so no primary
could start one; `INVALID_ARGUMENT` when the pool is `RedundNone`, whose
groups have no array; `NOT_FOUND` when `grp_id` is in no group of the pool's
slices or clones; `FAILED_PRECONDITION` when the group's clone is being
deleted; `NOT_FOUND` when the leg is neither in the group's `leg_list` nor
the new leg of the group's repair; `FAILED_PRECONDITION` when it is the new
leg of a `REP_STAGE_ABORTED` repair, which the abort took out of the group
(Repair, Forced start); `FAILED_PRECONDITION`
when it is the bad leg of a `REP_STAGE_STARTED` repair, which the mark may
not name (Repair, Forced start); `FAILED_PRECONDITION`, unless
`override_list` names `PARTIAL`, when it is a new leg the group's repair
took back that carries the `partial` mark (Retired legs), since md wrote
onto it once and it is no longer the whole copy it was; `FAILED_PRECONDITION`
when the pool has no primary cntlr; `FAILED_PRECONDITION` when the
primary's latest report reads the group's row `RES_STATUS_OK`, its array
running, when that report holds no row of the group, or when the primary's
agent does not answer; and
`FAILED_PRECONDITION` when a write after the call's first read made the leg
one the mark may not name, as the stage move to ABORTED of the repair
whose new leg it is or to STARTED of the repair whose bad leg it is does,
which the deciding STM checks again (`model.ReasonLegNotNamable`), or
marked it partial, which it checks too (`model.ReasonLegPartial`). A
request with `cancel` meets the first and only the `RedundNone`, group and
clone refusals after it. Reasons: a forced start is for an array md will
not start by itself, and the primary never stops an
array that runs for one; the mark may name a repair's new leg so that an
operator can take a retired leg back with a repair and start the array from
it, which turns the loss of a group's latest leg into the restore of an
older copy, and it may name the new leg of a CREATED repair whose abort flag
is set, since after a forced start from it that zeroed the other members and
did not start the array, the leg can be the group's one full member. The gateway reads the report with `GetCntlrInfo` outside its
STMs, between its planning read and its deciding STM (`gateway.md` AG1,
AG4), as its hydration checks read theirs. A row that reads `OK` refuses,
and so do a report with no row of the group, a reply with no report among
them, and an agent that does not answer, since silence about the group
proves nothing about its array: from a failover's hand-over until the
reply to its promotion the new primary reports as a standby, with no group
row, and the fresh primary of a replacement reports nothing yet, while the
old primary's array may still run; the new primary's node holds no array
of the group, so a mark would act there at once. A primary that has built
its groups reports each group's row, so the caller only retries. A row of
any other status goes on, since the primary waits while its array runs and
is the guard that sees the node. A cancel names no leg and reads no report,
so it takes every level and a pool with no primary: a mark that stands acts
once the level is lowered, so it must be possible to withdraw it where it
cannot be written. No confirm flag guards the call: its name, and its help in
`dnvctl`, say what it destroys, as for the delete calls; `OLDER_LEG` lets
the start go on over a member that holds newer data of the same array, or
past the open repair's bad leg that does,
`BAD_BLOCKS` over a named leg's bad-block list, which the start drops
(Repair, Forced start), `COPY_TARGET` past a named new leg of the open
repair that carries such a list, and `PARTIAL` lets the mark name a taken-back leg
that carries the partial mark (Retired legs), each only when named.
Action: STM:
without `cancel`, set the group's `forced_start` to the leg's id, the
`SpRev` revision the same STM's bump writes and `override_list` as the
request names it, never a force, replacing a mark
that stands, and set `keep` on every retired leg the group lists, `keep`
for each new leg the group's repair took back from a retired leg, at any
stage, so `CancelRepair` gives it back kept, and `keep_bad_legs` on that
repair while it is CREATED or STARTED (Repair, Forced start); the mark's
own cancel clears none of them;
with `cancel`, clear the mark and bump `SpRev`, and answer a group with no
mark OK with no write and no bump, a token the request carried still being
checked first (`gateway.md` GW6). The mark rides to every cntlr in its
group's record, which is why each write bumps `SpRev`. Reply `grp_id`, and
`revision`, the mark's revision, zero for a cancel.

**UpdateGroupOperatorInCharge** — inputs `grp_id` and `operator_in_charge`,
the value the group's flag takes: set, it takes the group over from the
worker, and cleared, it gives the group back (above). Errors, in the order
a request meets them: `INVALID_ARGUMENT` when the pool is `RedundNone`,
whose groups have no repair to take over; `NOT_FOUND` when `grp_id` is in
no group of the pool's slices or clones; `FAILED_PRECONDITION` when the
group's clone is being deleted. The call takes the pool at every
`sp_level`, since an operator sets the flag at a level where reactions stop
before lowering it, and at those levels the flag stops nothing but the
primary's re-assembly of a broken or inactive array of the group, and its
stop of an array a failed assembly left (`cnagent.md` CN12, The
re-assembly), and a check the primary runs for a request that stands
from before the level step (`cnagent.md` CN12, The md check). No finish,
cancel or other step clears the flag, only this call: while it stands the
worker creates no repair of the group, however long the operator leaves it.
Action: STM: set the group's `operator_in_charge` to the request's value; a
group that already holds that value is answered OK with no write, a token
the request carried still being checked first (`gateway.md` GW6). The write
bumps `SpRev`. Reason: the primary reads the flag: while it stands, the
primary leaves a broken or inactive array of the group as it is instead
of assembling it again, and stops no array a failed assembly left
(`cnagent.md` CN12, The re-assembly), and starts no md check of
the group, stopping one it runs, so the flag must reach the
cntlrs in the group's record; the sp worker reads every record afresh at
the start of each pass (`dnv-worker.md` AR1) and sees it there too. A token
a caller holds is stale after the write, as after any write that bumps
`SpRev`. Reply `grp_id`.

**InspectGroup** — inputs `grp_id`, and `leg_id` and `override_list` for
the dry run: a read-only look at an md-raid1 group's members through its
primary, for an operator choosing the leg of a forced start. It takes no
token and runs at every `sp_level` and on a pool being deleted, as a read
does. Errors: `INVALID_ARGUMENT` for an entry of `override_list` that
names no refusal or a kind named twice, as `ForceStartGroup` refuses it,
and for an `override_list` set with no `leg_id`, since only a dry run reads
it; `INVALID_ARGUMENT` when the pool is `RedundNone`; `NOT_FOUND`
when `grp_id` is in no group of the pool's slices or clones;
`FAILED_PRECONDITION` when the pool has no primary cntlr; `ABORTED` when
the primary's agent does not answer, refuses the read or does not end it
within the call's time (`cnagent.md` CN31). The gateway reads the group's
legs, its open repair's new legs, its retired legs and the pool's
revision from the records, then asks the primary's agent for its latest
report (`GetCntlrInfo`) and for its read of the members (`InspectGrp`).
Reply, per member the group keeps, each leg of its `leg_list` and each
new leg of its open repair: the agent's read — whether the leg serves,
its md superblock read (identity, change count, role, copy position,
bad-block count) or why there is none, and md's state and slot for it in
the group's array — with the leg's disk node and its and its side's health
epochs from the records and its row from the primary's report; a leg the
records hold and the request the primary holds does not yet is listed
with no read; the array's state; the retired legs' ids, which no cntlr
connects, so none is read; the report's stamp; the revision of the request
the primary holds and the pool's revision, so a reader sees a request
still on its way; and, with `leg_id`, the dry run: what a forced start
from that leg would do, passing the kinds `override_list` names as
`ForceStartGroup` passes them — the first refusal `ForceStartGroup` would
make, in its order (a pool being deleted, the level, a clone being
deleted, the leg, the partial mark when `override_list` does not name
`PARTIAL`, the group's row in the report reading `OK` or absent),
else the agent's dry run, its refusal word for word the real start's,
both cut alike to the row text cap (Live-state reporting) (the refusals
of an array that runs, of an array a device holds open and of holders
that could not be read aside, which are the dry run's own, as the real
start leaves the mark waiting over a running array, fails its stop under
a holder and reads no holders before its stop), or the members it would zero, in order, a
member already blank counted among them, the assembly's update and
whether it stops an array that does not run first; and, beside either,
the list of every refusal an override passes that the checks met, passed
or not, in the order they meet them: the partial mark first, the
gateway's, then the agent's, the named leg's bad-block list, the named new
leg of the open repair that carries one, and each older member, each with
its kind, its text cut to the row text cap and whether
the request's `override_list` names its kind (`cnagent.md` CN12, CN31). A
refusal no override passes ends the agent's checks, so the agent lists
what they met before it. Nothing is written and no mdadm command runs. Reasons: the choice of a forced start's leg rests
on the members' superblocks, which no row shows, and the dry run runs the
start's own checks, so what it says is what the start does with the node
and the request as they are at the read, save that a leg the converge
would connect first reads as not serving, so the dry run says the start
waits for it; it recommends no leg, since the choice weighs what the
operator knows of the outage. Reason for the list: the operator names each
override, so one dry run must show every refusal the start would meet,
not the first alone.

**GetRepair** — STM read of the `Repair` named; `NOT_FOUND` for a name not
in `repair_name_list`, and a listed name whose key is missing is `ABORTED`
(Key table). Reply `rep_name` and the `Repair`.

**ListRepairs** — one snapshot reads every `Repair` that
`repair_name_list` names; a listed key that is missing is `ABORTED`.
Reply `name_to_repair`.

### Retired legs

A retired leg is the leg a finished repair replaced (Terminology and object
model): its side keeps the data the leg held when it left the array, save
what md wrote on it while it was the new leg of a repair that was then
cancelled, and a forced start's zero of its superblock, when that forced
start kept it and the leg left before md added it (Repair; Known limits),
so a finish loses nothing. It ends when an operator's
repair of its group takes it back as the new leg, when the operator
deletes it, when the sp worker's retire timer does, when the finish of a
worker's repair of its group gives it back as the group's oldest retired
leg that is not kept at the bound (FinishRepair), or when its pool's or its clone's drain
deletes it (Repair, Deletes). A retired leg that carries `partial` was
taken back as the new leg of a repair, and md held it but not in sync
before the repair was cancelled: md wrote its superblock and possibly part
of the array onto it, so it is no longer the whole copy it was taken back
as. The sp worker marks such a leg in the repair from the primary's report
its pass reads, and clears the mark once md holds the leg in sync, when it
holds the array's whole data (`dnv-worker.md` AR11); the cancel gives the
leg back with the mark, a repair that takes it back again carries the
mark, and a forced start refuses to name a new leg that carries it unless
its overrides name `PARTIAL` (Repairs, `ForceStartGroup`). The mark is a guard at the gateway,
but not the last one: the agent's own read of the leg's superblock at a
forced start refuses a leg md left half copied or as a spare, marked or
not (`cnagent.md` CN12; Known limits). A retired leg that carries `keep` is never
taken by the retire timer nor given back at the bound: a forced start of
its group sets it on every retired leg the group lists, `CancelRepair`
gives back a taken-back leg the forced start kept with it, and the finish
of a repair whose bad legs the forced start kept sets it on the bad leg, since
after a start from another leg any of them can hold newer data than the
restored array; the finish of an operator's repair whose bad leg
`CreateRepair` took for an identity reason sets it too, since such a leg
can hold data the array lacks, the newer copy of two identities included
(Repairs, A leg of another identity); a cancel of either repair, which
carries `keep_bad_legs`, leaves the keep on each bad leg, which stays in
the group's `leg_list` (`Leg.keep`), and a later finish of any repair that
retires that leg, a worker's included, sets it on the retired leg, so no
cancel drops it, while nothing clears a leg's keep before the leg retires:
a keep that is no longer needed, as after a later forced start wiped the
leg, is cleared on the retired leg; and an operator sets or clears it with
`UpdateRetiredLegKeep`; only the operator's delete, a take-back or a
drain ends such a leg. It is no leg: no migration moves it
(Migrations) and the leg bitmap read does not find it (Bitmap reads). A group holds at most `MaxRetiredLegPerGrp` of them: a retired
side keeps its extents and its place in its DN's `side_ptr_list`, and the
drains' transactions and the messages that carry the lists need a bound;
the retire timer and `DeleteRetiredLeg` free room under the bound, and
`CreateRepair` and `FinishRepair` say how a repair stays within it.

**ListRetiredLegs** — one snapshot reads every `RetiredLeg` that
`retired_leg_id_list` names; a listed key that is missing is `ABORTED`.
Reply `leg_id_to_retired_leg`.

**DeleteRetiredLeg** — runs at every `sp_level`: a retired leg is a member
of no array, and an operator must still be able to free room under the
bound at the levels where reactions stop. Errors: `NOT_FOUND` when
`leg_id` is not in `retired_leg_id_list`; `FAILED_PRECONDITION` when its
group's clone is being deleted. Action: STM: the side gives its DN the group's `ext_cnt`
and its pointer back, with the DN's capacity key and `DnRev`; the
`RetiredLeg` and its entries in the group's and the pool's
`retired_leg_id_list` go; `SpRev` is bumped. The DN's agent then tears the
side down (Teardown by sweep). A leg that carries `keep` is deleted as
asked. Reply `leg_id`.

**UpdateRetiredLegKeep** — inputs `leg_id` and `keep`, the value the
retired leg's flag takes. Runs at every `sp_level`, as `DeleteRetiredLeg`
does. Errors: `NOT_FOUND` when `leg_id` is not in `retired_leg_id_list`;
`FAILED_PRECONDITION` when its group's clone is being deleted. Action:
STM: set the leg's `keep` to the request's value; a leg that already holds
that value is answered OK with no write, a token the request carried still
being checked first (`gateway.md` GW6). The write does not bump `SpRev`.
Reason: no agent reads the flag, and the sp worker reads every record
afresh at the start of each pass (`dnv-worker.md` AR1), so a token a caller
holds stays valid across the flag's writes; the retire timer's delete
checks the flag again in its own transaction, so a keep written after the
pass's snapshot still holds (`dnv-worker.md` AR12). Reply `leg_id`.

### Bitmap reads

**GetThinDeviceBitmap** — inputs `td_name`, `slice_idx`, `start_block` and
`block_cnt`; the reply carries the request's `slice_idx` and `start_block`
beside the bitmap, so that a clone's `AppendCloneBitmap` can take its
place from the reply. Errors: `NOT_FOUND` td; `FAILED_PRECONDITION` when the SP has
no primary cntlr; `INVALID_ARGUMENT` `slice_idx` at or above the SP's slice
count (judged after the td and the primary); `INVALID_ARGUMENT` a
`start_block` that is not a multiple of 8 or lies past the slice's part of
the td (the td's `size` over the slice count and the pool's `block_size`,
as the agent sizes it), a `block_cnt` past what is left of that part, and
a `block_cnt` that is not a multiple of 8, save zero and a window that ends
where that part ends; `FAILED_PRECONDITION` for a td a clone fills, for a
td with a namespace of the SP that the desired state does not keep
effectively suspended (its `suspended` set, or a transfer with
`auto_suspend` naming it; `cnagent.md` CN16), and while such a namespace
does not read parked in the primary's report, the primary refuses the
cntlr or does not answer the report's call; `ABORTED` when the bitmap call
fails. Reason for the window: a page that starts off a byte cannot be
placed at a byte of a chunk, and a short page before the last puts its pad
bits in the middle of one (below); the count is compared with what is
left, never summed with the start, which could wrap. Reason for the rest:
a bitmap read while the td can still change marks as never written every
block written after it, and the clone serves zeros there (Clones). The
gateway resolves the primary cntlr's CN, the clones and the namespaces on
the td in an STM, then, outside it and when the td has a namespace, calls
the agent's `GetCntlrInfo`: every such namespace's ns-dev row must read
`RES_STATUS_OK` with `RES_REASON_PARKED` (`cnagent.md` CN28). Only the
primary's ns-dev serves a namespace's IO (Primary cntlr, Standby cntlr), so
its park is enough; the report answers from the primary's latest
observation, so a park that has not reached it yet is refused and the
caller reads again, and a park the desired state has since lifted was
refused already in the STM. A transfer's own export is not checked: a
host its `allowed_hosts` admit can still write the origin through it
(Known limits). Then it calls the agent's
`GetThinDeviceBm`. The agent refuses the read while a namespace device
of the pool on its node still maps the volume, straight or through a
clone's dm-clone, and the gateway answers that refusal `ABORTED`: a
namespace just deleted, or pointed at another volume, is gone from etcd
while the primary serves it until its next converge, so the gateway's
check cannot see it, and for a volume with no namespace in etcd the
gateway reads no report at all (`cnagent.md` CN26). Otherwise the agent
computes from a
dm-thin metadata snapshot of that slice's pool the mapping bitmap of the
td's thin volume in that slice (`cnagent.md` CN25, CN26): bit k, for block
`start_block` plus k of `block_size` bytes, is **1 iff the block is
unmapped, never written**. A zero `block_cnt` reads to the end. Callers
page through it and feed `AppendCloneBitmap` on the destination. A caller
that pages in reads aligned to the source blocks one chunk covers — eight
times `CloneBmChunkBytes`, one bit per block — maps each page to its chunk
statelessly, its `bm_idx` being `start_block` divided by that span, which
is all it takes to satisfy the within-a-chunk append order of Clones
without tracking any cursor.

**The leg bitmap.** No call of the gateway reads it: the sp worker reads
a migrating leg's bitmap from the primary cntlr's agent through `GetLegBm`
(`dnv-worker.md` BM7), and Migration says when. The agent first suspends
and resumes every thin device over the owning slice's pool that is not
suspended, so that every write a device took has its block recorded, a
write dm-thin holds back while it zeroes or copies a new block included,
which the kernel's in-flight count does not show (`cnagent.md` CN27). It
then walks the pool
metadata of that slice and translates pool-data blocks through the
pool-data linear concat and the group geometry down to this leg's **data
region** (`cnagent.md` CN27), returning bit k as **1 iff no pool block maps
there**. A leg of a slice's meta group gets an all-zero reply with no
metadata read, since thin mappings do not describe the pool metadata
device and copying too much is safe; a leg of a clone meta group, which no
migration moves (Clones), is refused (`cnagent.md` CN27).

**Wire convention.** Every bitmap RPC — `GetThinDeviceBitmap`, the agents'
`Get*Bm`, `AppendCloneBitmap`, `Push*Bitmap` — uses **1 = unwritten,
skippable**, while thin-pool metadata natively answers **mapped =
written**; agents and callers invert once at
the boundary (raid0 bitmap math), and the gateway passes the bytes through
verbatim (`gateway.md` GW14). The **bit order** is normative too: bits are
**LSB-first within each byte** — bit i is bit i mod 8 of byte i div 8 —
and the trailing pad bits of the last byte are zero. Pieces are
byte-aligned, so the bit-level concatenation of a migration's pieces is
plain byte concatenation (Bitmap push protocol, raid0 bitmap math). That
holds only while every piece but the last covers a number of blocks that
is a multiple of 8, and it does: the worker reads the leg's bitmap whole
and cuts it at multiples of `MigrBmPieceBytes` bytes (`dnv-worker.md`
BM7). The pages of one clone chunk join the same way (Clones), and there
the caller pages: a bitmap read pads the last byte of its reply with zero
bits and a page carries no block count, so a page over a block count that
is not a multiple of 8, appended before the chunk's last page, would put
its pad bits in the middle of the chunk and shift every later bit. So
`GetThinDeviceBitmap` reads no such page but the slice's last
(GetThinDeviceBitmap above).

## Agent services and agent behavior

### Common agent rules

* **Local store.** The agent persists, per synced object, the serialized
  **last accepted request**, at the point the Revision gate below gives, as
  a flat protobuf file: `SyncupDnRequest` at `LocalDnPath`,
  `SyncupSideRequest` at `LocalSidePath`, `SyncupCnRequest` at
  `LocalCnPath`, `SyncupCntlrRequest` at `LocalCntlrPath` — plus one file
  per received bitmap chunk at `LocalMigrBmPath` or `LocalCloneBmPath`
  (Agent local-store paths, Bitmap push protocol) and, on a cn, a cntlr's
  torn marks at `LocalTornPath` while it holds one and the term its stack
  was built under at `LocalStackTermPath` while it keeps one, which the
  startup reconcile loads (`cnagent.md` CN14, CN35). While the store's disk refuses
  writes, a node's read also saves a probe file at `LocalDnProbePath` or
  `LocalCnProbePath`, which nothing loads (`dnagent.md` DN18). Every write
  goes to a temp file in the same dir, fsync, rename, fsync the dir (until
  then a crash can undo the rename). A request whose save fails is refused
  (Revision gate below) and its file left as it was, save when only that
  last fsync failed, after the rename put the refused request in place
  (`dnagent.md` SH5). A write that does not succeed can leave its temp file
  behind, as one whose process dies between the write and the rename does
  (`osclient.md`, ReadFile / WriteFile / WriteFileDirect, lists every way).
  The committed file is the only truth: the next start deletes such a file
  unread (`dnagent.md` SH6), since what it held was never committed and the
  worker sends again whatever the committed files lack. The stored request
  contains the revision, so no separate revision record exists. In memory
  each side's and each cntlr's current request is an atomic pointer, so
  another object's pass reads it whole beside the converge that replaces it;
  a node's request is replaced only under the node write lock. On start the
  agent loads every other request, chunk, torn marks and term file of its role's
  kinds under its prefix and reconciles the system to it (full idempotent
  re-apply; for a clone, Clone metadata durability), its gRPC listener
  already open and the agent answering that it is starting until that
  reconcile ends (`dnagent.md` SH1, SH33) — except that it skips, neither
  loading nor deleting them, the files that may belong under a file it
  cannot load: a file that did not load names no object, so it proves no
  owner gone (`dnagent.md` DN2 and `cnagent.md` CN2 say which files that
  holds back). When an object disappears from its parent's pointer list, the
  agent drops its file or files, its chunk files, its in-memory entry and
  its object lock in that same pass, **before** anything of it is removed —
  save a file no memory entry names, such as one a restart left unloaded
  (`dnagent.md` SH7 says which): the sweep (Teardown by sweep) removes its
  object's resources by name in that pass, and such a file stays until a
  later restart decodes it and finds the pointer absent. The agent keeps no
  record of the object afterwards because it needs none: the sweep finds the
  object's resources by their names, and a record kept until they were gone
  would be a record of work owed — the very thing that lets a failed
  teardown be forgotten.
* **Revision gate.** A `Syncup*` request with a revision **lower** than
  the stored one is rejected (`AgentReply.code` non-zero, `details`
  explains). Equal revision: re-apply idempotently (workers retry).
  Higher: accept, subject to the conf gate below. When a request is
  persisted is the agent docs' rule — every request once its gates admit
  it, before it becomes the desired state and before its converge
  (`dnagent.md` SH5). A request whose save fails is refused, not
  accepted (`dnagent.md` SH5, SH9). `Push*Bitmap` carries no
  revision and passes no such gate; Bitmap push protocol says why.
* **Conf gate.** Agents resolve no conf defaults of their own (Common
  validation): a geometry an agent invented is one the rest of the cluster
  does not share, and dm, md and the on-disk headers would be built against
  it. A request carrying a value the control plane does not write —
  `SyncupDn`'s `extent_size` zero; a zero among the three always present
  defaultable members of `SyncupCntlr`'s `bdev_conf` plus the
  `bitmap_chunk_block_cnt` that exists only under an md-raid1 `redund_conf`;
  on a cn, an NQN of `nqn_to_subsystem`, an allowed host or a clone's
  `src_nqn` that breaks the NQN rule, or a clone `src_nqn` in the dnv
  namespace that decodes as no transfer NQN, which an older gateway took
  (Common validation; `cnagent.md` CN8; Upgrade in lockstep); or
  `SyncupSide`'s `side_conf.zero_bytes` zero, not a multiple of
  `DnZeroAlign`, or longer than the side's `ext_cnt` extents (Side
  provisioning protocol; `dnagent.md` DN8) — is refused with its own
  `AgentReply.code` (`ReplyCodeInvalidConf`, `dnagent.md` SH9) **after** the
  revision gate and **before** the request is persisted or becomes the
  desired state, so nothing converges, nothing is persisted, and the restart
  reconcile cannot replay it; the reply echoes the revision the agent still
  holds, so the worker sees the request was not accepted. A persisted file
  carrying such a value never becomes live either, and both roles get there
  the same way: the file is **loaded**, never skipped, and refused inside
  the converge, which then converges and sweeps nothing of that DN and its
  sides, of that side, or of that cntlr — a conf fault must not destroy
  resources (`dnagent.md` DN2 says why skipping the file instead would, and
  DN8 what still runs for a refused side; `cnagent.md` CN8).
* **Full sync.** Every `Syncup*` request carries the complete desired
  state of its object — there is no partial mode.
  `SyncupDn.side_pointer_list` and `SyncupCn.cntlr_pointer_list` are
  authoritative: pointers in the request but not local ⇒ add; local but
  not in the request ⇒ drop the object's state and let the sweep (Teardown
  by sweep) remove its resources by name. Ids are never reused, so a
  deleted side or cntlr never comes back, an etcd restore aside (etcd
  backup and restore). There is no to-be-deleted list:
  a list of removals still owed is memory of a failure, and the agent
  keeps none — what has to go is recomputed from the live node on every
  pass. The embedded object lists inside `SyncupSide` and `SyncupCntlr`
  are authoritative the same way, and what they do not name is swept,
  never diffed against the request applied before it. Bitmap chunks are
  the one thing that never rides in a `Syncup*` request; they travel only
  over the dedicated `Push*Bitmap` RPCs (Bitmap push protocol).
* **RPC shapes.** `Syncup*`, `Push*Bitmap`, `Get*Info`, `GetDnSize` and
  `GetCnSize`, `GetThinDeviceBm` and `GetLegBm`, `InspectGrp` and
  `GetCnStore` are unary; the four
  `Check*` RPCs are the only bidirectional streams (Check streams).
  `Syncup*`, `Push*Bitmap`, `Get*Info` and `Check*` replies embed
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
  `PushMigrBitmapReply` and `PushCloneBitmapReply` carry only `AgentReply`,
  and `GetCnStoreReply` an `AgentReply` beside the held state, with no
  `*Info`, `revision` or stamp, since it reports no observation;
  `GetDnSize`, `GetCnSize`, `GetThinDeviceBm`, `GetLegBm` and `InspectGrp`
  return only their payload (`size` and `host_name`, `bitmap`, the members'
  reads) and report failure through the gRPC status, but for a failed read
  of the host name, which leaves `host_name` empty and fails nothing
  (`dnagent.md` SH34). While the agent starts, every
  `Syncup*`, `Push*Bitmap`, `Get*Info`, `Check*` and `GetCnStore` reply
  carries `ReplyCodeStarting`, the first four no observation and the last
  no CN, a `Syncup*`, `Get*Info` or
  `Check*` one a zero `revision` and no `*Info` whatever request the agent
  holds, and `GetThinDeviceBm`, `GetLegBm` and `InspectGrp` end with gRPC's
  Unavailable (`dnagent.md` SH33). A worker issues the `Syncup*` calls for
  one object sequentially — the next revision only after the previous call
  returned.
* **Error capture.** Shell execution uses the command timeouts (Common
  validation); failures are captured into the affected resource's
  `ResInfo` as `RES_STATUS_ERROR` with what failed in `details` rather than
  crashing the reconcile — the agent always converges as much as it can
  and reports the rest; `dnagent.md` DN19 lists the DN's exceptions.
  `cnagent.md` CN29 says when a row also carries a
  `reason` (Live-state reporting). A DN's metadata area that has no free
  run for a migration is no failure: it is a wait, reported
  `RES_STATUS_PROVISIONING` (Metadata units). The rows of a clone and of a
  migration destination take their status otherwise: one rule decides it,
  on a converge and a background read alike, from what each reads, with
  what failed in their details (`cnagent.md` CN18; `dnagent.md` DN13, which
  says when a destination's two channels differ).
* **Bitmap durability.** Received `Push*Bitmap` chunks are persisted per
  chunk under `LocalMigrBmPath` or `LocalCloneBmPath`; the applied sets
  reported through `bm_info.bm_idx_list` and `bm_info_list`'s
  `chunk_id_list` are derived from the files present, so they survive
  agent restarts and the worker does not have to re-push after one — save
  a chunk whose own file, or whose owner's or that owner's parent's, the
  restart could not load: it stays out of the applied set — left on disk
  or deleted — so the worker pushes it again if it still wants it
  (`dnagent.md` DN2, `cnagent.md` CN2). A push whose save fails applies
  nothing; the dn agent refuses a migration's, and the cn agent acks a
  clone's (`dnagent.md` DN15, `cnagent.md` CN22). One whose save failed
  only at the directory sync, after its rename, leaves its file in place:
  the applied set keeps a clone chunk as it held it before that push, and
  holds no migration chunk at that index or above, which the push took out
  first, until a push rewrites the file or a later restart loads it
  (`dnagent.md` SH21, DN15). A migration push whose removal fails leaves
  the applied set as it was, though the removal may have deleted some of
  those chunks' files, until a push at or below their indexes takes them
  out or a restart reloads the set (`dnagent.md` SH21, DN15). Re-applying
  a chunk is always
  harmless — discarding an already-hydrated dm-clone region again is a
  no-op, which holds only because every dnv dm-clone carries
  `no_discard_passdown` ([D7]; `cnagent.md` CN18). Bitmap push protocol
  and [D7] give the whole protocol.

### `service DiskNodeAgent`

* `GetDnSize` returns the byte size of the `--disk` device's **data area**:
  the raw size minus the fixed `DnDataOffset` prefix of the [D13] format,
  and the machine's host name, empty when its read failed (`dnagent.md`
  SH34). A device at or below `DnDataOffset`, or one whose logical block
  size is not 512 bytes, is an Internal error. The gateway calls it before
  registration; `dn_id` in the request is for logging only (`dnagent.md`
  DN3).
* `SyncupDn` carries `revision`, `side_pointer_list` and `extent_size` (the
  cluster's `dn_bin_conf.extent_size`, stamped into the disk header at
  format time and immutable from then on, Disk node). It ensures the Disk
  node base state — the [D13] disk format and this agent's own nvmet port
  — and diffs the pointer list per Common agent rules. Reply
  `agent_reply`, `revision`, `dn_info`, `obs_stamp` and `save_time`.
* `SyncupSide` carries one `side_pointer`, `revision`, `side_conf`
  (`ext_cnt`, `cntlid_slot`, `primary_cn_id`, `standby_id_list`,
  `sp_level`, `provisioned`, `zero_bytes`) and — only when this side is a
  migration endpoint — `migr_src_conf` (`migr_id`, `dst_side_id`,
  `dst_dn_id`, `dst_provisioned`, `cutover_pending`: the source role,
  Migration) and/or `migr_dst_conf` (`migr_id`, `src_side_id`,
  `src_dn_id`, `src_nvme_tr_conf`, `block_size`, `meta_blocks`,
  `dm_clone_conf`, `cutover_pending`: the destination role);
  `MigrSrcConf.dst_side_id` and `MigrDstConf.src_side_id` are carried for
  the record and read by no agent. It
  is rejected if the pointer is unknown (`SyncupDn` must introduce it
  first). It converges the per-side stack of Disk node: the side device of
  `ext_cnt` extents and its zeroing state (Side provisioning protocol),
  the per-CN dm-error, dm-linear and nvmet subsystem, the primary versus
  standby table targets and ANA states, and the migration source and
  destination roles (Migration). Reply `agent_reply`, `revision`,
  `side_info` (which reports `zeroed_bytes` and `zero_bytes` on every
  reply that accepts the request, Side provisioning protocol), `bm_info`
  (the applied migration-bitmap indexes, Bitmap push protocol), `obs_stamp`
  and `save_time`.
* `PushMigrBitmap` delivers one piece of a migration's bitmap
  (`side_pointer`, `migr_id`, `bm_idx`, `bitmap`) to the
  **destination**-side agent, per Bitmap push protocol: a `bm_idx` at or
  above `MaxMigrBmCnt` is refused (`dnagent.md` DN15); a piece equal,
  byte for byte, to the one held at its index is answered OK with nothing
  removed, saved or applied; any other first removes the stored
  chunks at its `bm_idx` and above; persist the piece at
  `LocalMigrBmPath`, the push refused with `ReplyCodeSaveFailed` when
  the removal or the save fails; then recompute and discard the fully
  skippable dm-clone regions (Migrations, raid0 bitmap math). Reply
  `agent_reply` only.
* `GetDnInfo` and `GetSideInfo` return the agent's latest observation of
  the DN or the side from memory, without changing anything, reading the
  node or starting a read (`agent_reply`, `revision`, the info,
  `obs_stamp`; Live-state reporting).
* `CheckDn` and `CheckSide` are the health streams, one per DN or per
  side, with the protocol of Check streams. Request: the ids, `revision`,
  `show_info` and `trace_id` (the sending round's id); reply:
  `agent_reply`, `revision`, `dn_info` or `side_info`, and `obs_stamp`.

### `service ControllerNodeAgent`

* `GetCnSize` returns the capacity budget in bytes this CN is willing to
  host, zero meaning "use the default", the largest; typically from local
  config (`cnagent.md` CN3); and the machine's host name, as `GetDnSize`
  does.
* `SyncupCn` carries `revision`, `qos_ratio` and `cntlr_pointer_list`. It
  ensures the base state of Controller node, common — the single nvmet
  port; it accepts and persists
  `qos_ratio` and programs no limit (Controller node, common; `cnagent.md`
  CN6); and it diffs the pointers.
  Reply `agent_reply`, `revision`, `cn_info`, `obs_stamp` and
  `save_time`.
* `SyncupCntlr` carries one `cntlr_pointer`, `revision`, `bdev_conf`
  (`dm_pool_conf.low_water_mark_pct` included, Primary cntlr), `sp_level`,
  `cntlr`, `id_to_slice` (keyed by the `slice_id` rendered with `IdKeyFmt`),
  `td_list`, `nqn_to_subsystem`, `clone_list`, `xfer_list`,
  `name_to_repair`, the pool's repairs by name, save the repair of a
  deleting clone's group (Repair), and `retired_leg_id_to_side_id`, each
  retired leg's side id, which the agent keeps for the restore check and
  builds nothing from (Controller nodes, CheckControllerNodeRestore). It
  converges Primary cntlr or Standby
  cntlr; a primary-to-standby or standby-to-primary flip follows Failover
  exactly, and a clone's dm-clone is created again over the metadata its
  clone meta group holds by Clone metadata durability. Reply `agent_reply`,
  `revision`, `cntlr_info`, `bm_info_list` (the applied clone-bitmap chunks,
  one `BitmapInfo` per clone, its applied set carried as `chunk_id_list` of
  `(src_slice_idx, bm_idx)` pairs, Bitmap push protocol; `bm_idx_list` is
  for migrations only), `obs_stamp` and `save_time`.
* `PushCloneBitmap` delivers one `CloneBitmap` chunk (`cntlr_pointer`,
  `clone_id`, `src_slice_idx`, `bm_idx`, `bitmap`) to the **primary**
  cntlr's agent, per Bitmap push protocol: persist the chunk at the
  `LocalCloneBmPath` of its pair, translate through raid0 bitmap math,
  discard on the dm-clone. Safe at any time for a chunk read when Clones
  says ([D3], [D7]).
  Reply `agent_reply` only.
* `GetCnInfo` and `GetCntlrInfo` return the agent's latest observation of
  the CN or the cntlr, as `GetDnInfo` does (`agent_reply`, `revision`, the
  info, `obs_stamp`).
* `GetThinDeviceBm` serves the gateway's `GetThinDeviceBitmap` and
  `GetLegBm` the sp worker's read of a migration's bitmap (Bitmap reads;
  `dnv-worker.md` BM7), each from a dm-thin metadata snapshot, reserved,
  dumped and released after every reserve that succeeded or did not answer
  (`cnagent.md` CN25 to CN27): the per-slice td mapping bitmap, or the
  leg-projected pool mapping bitmap; `GetLegBm` first suspends and resumes
  every thin device over the pool that is not suspended (`cnagent.md`
  CN27). Reply bitmaps use the wire convention **1 = unmapped**.
* `InspectGrp` serves the gateway's `InspectGroup` (Repairs): on the
  primary, for each member an md-raid1 group keeps, whether the leg serves,
  its md superblock read and md's view of it, the array's state, and, with
  a leg, the dry run of a forced start from it (`cnagent.md` CN31). It
  runs no mdadm command and writes nothing.
* `CheckCn` and `CheckCntlr` are the health streams, one per CN or per
  cntlr, with the protocol of Check streams. Request: the ids, `revision`,
  `show_info` and `trace_id` (the sending round's id); reply:
  `agent_reply`, `revision`, `cn_info` or `cntlr_info`, and `obs_stamp`.
* `GetCnStore` serves the gateway's restore check (Controller nodes,
  CheckControllerNodeRestore): the desired state the agent holds for one
  CN, or every CN of a cluster for a zero `cn_id` — each CN's `revision`
  and `cntlr_pointer_list`, and a summary of each held cntlr request, its
  `revision`, role, `td_list`, NQNs, the largest side id and the count of
  sides of its layout, whether a retired leg of it lacks its side id, and
  the `ns_id` of every namespace it holds and of every one it parks
  (`cnagent.md` CN32). It reads nothing of the node; an agent that holds no
  CN the request asks for answers `ReplyCodeUnknownObject`. Reply
  `agent_reply` and `cn_list`.

### Side provisioning protocol

A new side is built from extents that an earlier side, of any pool, may
have written, and those bytes stay on the extents until something
overwrites them. No host reads them: a host reads a pool only through the
pool's thin devices, which read a block they have not provisioned as
zeros and write a block whole before a host can read any of it ([D15]). The
nodes, though, read metadata at fixed places of a side, and where this
design *assumes* zeros there, stale bytes break correctness (What is
zeroed, below). A discard cannot give those zeros: discard-reads-zeros is
not a hardware property — the kernel does not promise that a discarded
region reads as zeros, and NVMe read-zeroes after deallocate is
optional. Therefore **every side has the prefix its group needs zeroed
before its first export**, tracked on disk as a byte count, gated by a
CP-visible `provisioned` flag ([D15]). This holds for every new side:
made with the pool, by a grow or an auto-grow, as a repair's fresh new
leg, as a migration destination, or with a clone's
clone meta group (Clones).

**Repairs.** A fresh new leg's side is a new side like any other: its
request carries its group's length to zero, and the sp worker flips it
`provisioned` once its DN reports that length zeroed, the flip writing
its `Repair` (`FlipRepairProvisioned`); the primary adds the new leg to an
array only once its side is provisioned (Repair), since md must find no
stale superblock in a new member's meta region. A retired side keeps its record and its zeroed count from its
leg, and its side request says `provisioned` true with its group's length
to zero, so its DN zeroes nothing and keeps the side exported to the
pool's current cntlrs, none of which connects it; a retired leg a repair
takes back keeps its side as it is, the flag included.

**What is zeroed.** Every side of a group has the same length to zero
from its start (Group on-leg layout: meta region, data region, health
block):

* A side of a slice's **meta group** is zeroed over its whole leg span.
  The group holds the thin pool's metadata, and dm-thin formats a fresh
  pool only when the first block of its metadata device reads zero: a
  recycled extent can hold a previous SP's valid thin-metadata superblock,
  which a fresh pool would adopt.
* A side of a **data group** has its meta region and its first data block
  zeroed, `meta_blocks` blocks and one more, with RAID1 or without. With
  RAID1, a stale md superblock in the meta region would put the group
  assembly, which creates the array clean over legs that carry no
  superblock, in the wrong case ("Make sure all groups are available"),
  with no `--zero-superblock` escape: the primary zeroes a superblock only
  in an operator's forced start (Repair, Forced start). Without RAID1 the
  meta region is the health block alone, but a node's udev and md tools
  look for a
  superblock there all the same, and one rule for every data side costs
  one block. The first data block is the first block of the md array or,
  without RAID1, of the group device, and for a slice's first data group
  the first block of the pool's data device. Extents are reused
  lowest-first, so a new array would often start on an earlier pool's
  volume head — a partition table, an LVM label, a file system — if that
  block were not zeroed, and the controller node's udev, partition scan
  and LVM activation read it when the array appears.
* A side of a **clone meta group** has a data side's length to zero, its
  meta region and its first data block, not its whole leg span
  (`model.CloneMetaSideZeroBytes`). The length is chosen for the clone's
  dm-clone metadata, which `CreateClone` requires the group to have room
  for (Clones): dm-clone formats fresh metadata only when the first block of
  its metadata device reads zero, so a recycled extent's stale superblock
  must not survive in that block, and the meta region is in the length for
  the md reasons of a data side. dm-clone writes the rest of its metadata
  device before it reads it, so zeroing the whole span would write the
  rest of the side for no reader.

The rest of a data side is never zeroed, nor is any tail; [D15] says why
no pool reads those bytes and why a recycled tail needs no zeroing.

**Length.** The disk node knows nothing of groups. The sp worker computes
the length to zero when it builds a side's request, from the group it
holds and the pool's `block_size`, and sends it as `side_conf.zero_bytes`
(sp role; `dnv-worker.md` RW15). The length of a side of a slice's meta
group is its leg span rather than its `ext_cnt` extents: the span is whole
blocks, which are multiples of `DnZeroAlign`, as an `extent_size` is only
in a cluster created under its unit rule (Common validation), and the span
needs no extent size, so the sp worker reads no cluster conf for it. The
gateway stores
nothing for the length, and no agent carries a second copy of the leg
layout rule. A stored group whose block counts give no length, a clone
meta group included, is refused like an invalid stored geometry: the sp
worker builds no request for its pool and runs no reaction for it (`dnv-worker.md` RW14,
AR1). The dn agent records the length when it allocates the side, and its
conf gate refuses a length of zero, one that is not a multiple of
`DnZeroAlign`, and one longer than the side (Common agent rules).

**Key invariant.** *Zeroed is a property of the side's allocation, not of
the disk extent* — extents freed and reallocated to a new side start
unzeroed again, whatever happened to them before. A side's volume-table
record holds the length to zero, written when the side is allocated, and
the count of bytes zeroed from the side's start (`zero_bytes`,
`zeroed_bytes`); the zeroing is complete when the two are equal and the
length is above zero.

**Batches and timeouts.** Zeroing commands run under the ordinary command
timeouts (Common validation); there is no special zeroing timeout. A disk
needs no Write Zeroes support: where it has none, the kernel answers
`blkdiscard --zeroout` by writing zero pages, which is slower. A batch is
bounded in bytes, at most `DnZeroBatchMaxBytes`, so how long it takes
depends on the disk's zeroing rate, not on the extent size. A slower or
busier disk costs kills rather than stopping zeroing: a batch the soft
timeout kills halves the side's next batch, down to `DnZeroBatchMinBytes`
(`dnagent.md` DN9), so zeroing stalls only where the zeroing rate left to
this agent, which is what host IO and any other dn agent on the same
physical disk leave it, split `DnZeroConcurrency` ways, cannot zero that
floor inside `CmdSoftTimeout`. Zeroing has no tuning of its own: tuning
describes hardware, so it would be per-node agent configuration, while
`ClusterConf` is write-once and cluster-wide; and raising the global
timeouts stretches every command's bound, not just zeroing's.

**Protocol and gate.** The dn agent allocates the side's extent runs and
persists their record with the request's length to zero and a zeroed
count of zero, builds `DnSideName` over the runs — a migration destination
then takes its clone-metadata run, and zeroes nothing while it holds none
(Migration, Phase 0) —, zeroes from the stored
count up to the length in the background through that device —
persisting the count after each batch, so the protocol is restart-safe at
every point — and converges the per-CN export stacks **only** when the
request says `provisioned` true **and** the count has reached the length.
Allocation is permitted **only** at `provisioned` false: at true a
missing record means the data is gone (a lost or foreign disk), and
silently re-allocating would present a fresh impostor as the data-bearing
leg, so it is a hard resource error on `side_dev_info` that feeds
`err_epoch` and the replacement flows (under raid1 a repair, the sp
worker's own, which leg repair creates once the leg's thresholds pass, on a
clone meta group as on a slice's group (Automatic reactions), or an
operator's (Repair); under `RedundNone` effectively delete-SP, or for a
clone meta group the clone's delete).
**The agent trusts its own count over the flag** — the disk is
authoritative ([D13]); the etcd flag is a gate, never evidence of zeroing
still to do — **with one exception**: under `provisioned` true a count
short of the length is taken as complete and written up to the length,
and nothing is zeroed again (`dnagent.md` DN9, row 5). Reason: the sp
worker flips the flag only on a whole count (sp role), so a short count
under it is a record rolled back one save, or a hand edit, and zeroing
again would write over the data the side holds since. A record
whose extent total disagrees with `ext_cnt`, or whose length to zero
disagrees with the request's, is an error. While the gate is closed
every resource above the side device reports
`RES_STATUS_PROVISIONING`, and `RES_STATUS_ERROR` stays confined to
`side_dev_info`. `SideInfo.zeroed_bytes` and `zero_bytes` are filled on
every reply that accepts the request and on every Check round of a side
the side conf gate of `dnagent.md` DN8 admits, and a side whose stored
request that gate refuses reports an empty `SideInfo`; a reply that
refuses the request, at a gate or for a failed save, carries no
`SideInfo` (`dnagent.md` DN14, SH28). Equal values, with the length above
zero, mean the zeroing is complete, which is what the sp worker's flip
rule reads (sp role). Zeroing runs at **every** `sp_level`,
`SP_LEVEL_DISABLE` included (SpLevel): it is bottom-layer provisioning, and
so is a migration destination's taking of the run its zeroing waits for.
`dnagent.md` DN9 holds the converge matrix, the zeroing goroutine and its
batch sizing; `dnagent.md` DN18 holds the rows of the read-only probes,
those of the background read a `CheckSide` round starts (`dnagent.md`
SH29), which never allocate and never start or stop the goroutine
(`dnagent.md` DN16).

### Live-state reporting

`ResInfo` carries `res_name`, `status`, `details`, `reason` and `epoch`,
with `ResStatus`:

* `RES_STATUS_UNKNOWN` — no answer from the node, or one from an
  observation too old (`dnv-worker.md` HL7); set by *workers*, and by the
  gateway's status read on a row it has no current reading for: a pool or
  its id-to-name record it cannot read, a pool with no primary, a primary
  or a migration's destination it cannot read, a primary's report too old,
  or one behind its pool while its health epoch is set (Clusters,
  GetClusterStatus); never by the agent itself.
* `RES_STATUS_MISSING` — the agent has not created it, a build still to
  come or a resource its pool's level suppresses (`cnagent.md` CN19). A
  row alone brings no new `Syncup*`: the worker re-sends one on a reply's
  code, which a verdict sets for what a re-sent `Syncup*` would build or
  rewrite, a side's and a cntlr's on a converge and a read alike, each
  role saying which rows (`dnagent.md` SH31, DN16; `cnagent.md` CN30). A
  clone's `clone_id_to_target` row also reads it while the node reads the
  clone's source as not connected, not live or with no namespace
  (`cnagent.md` CN18). The row's reason marks a suppressed row, and a
  clone row the node keeps missing because it does not read the clone's
  source as ready (`cnagent.md` CN18 says which, and when a source still
  coming up reads so); the settle of `dnv-worker.md` HL2 waits for
  neither.
* `RES_STATUS_ERROR` — tried and failed, or there and unable to serve IO,
  a dm device left suspended among them; `details` says why, or carries
  the command output, cut to the row text cap below — *needs
  intervention*.
* `RES_STATUS_OK` — there and serving; with `RES_REASON_DIFFERS` it is
  there and differs from what the desired state wants in a way a converge
  rewrites and that leaves no primary without its optimized path, the
  difference in `details`.
* `RES_STATUS_PROVISIONING` — deliberately not created, being prepared,
  kept unprobed behind a side's provisioning gate that closed again
  (`dnagent.md` DN9), waiting for a free run in a DN's metadata area
  (Metadata units), or waiting for a migration's cutover (Migration):
  **healthy, not ready, no action needed**.
* `RES_STATUS_PENDING` — waiting on something else before it can be judged
  or built: on a cntlr's leg, the primary's prober for the leg has not
  completed a round, or none is registered yet (`cnagent.md` CN11); on a
  side, the primary's dm-linear, whose path stays closed until every other
  dm-linear of the side is proven fenced (`dnagent.md` DN10), or a migration
  source's export, whose link waits until every per-CN dm-linear of the side
  is proven fenced (`dnagent.md` DN12); on a cntlr's subsystem row, the
  pool's or a transfer's, a host the desired state removed is still
  connected after the cut's wait, after a write of "fatal" the kernel
  refused, after a failed read of a written connection's "state", or at a
  read whose listing shows it, while the rest of the row is ok (`cnagent.md`
  CN33); on a cntlr's subsystem row of a shared NQN, with
  `RES_REASON_SHARED_NQN`, the cntlr built the kernel subsystem, or has no
  namespace under the NQN, while a cntlr of another pool of its node names
  the NQN too (`cnagent.md` CN16, A shared NQN). A subsystem whose nvmet connections the agent cannot read, or whose
  stray connection a lockdown the lockdown file shows keeps from being
  ended, reads `RES_STATUS_ERROR` instead; only a read names that row, so
  its check rounds count (`cnagent.md` CN30; `dnv-worker.md` AR5, AR10). It
  sets no health epoch: on a leg it neither sets nor clears one, and a side
  or a cntlr whose only row not ok is pending reads as a clean round
  (`dnv-worker.md` HL2). The side's verdict names the pending row, so the
  worker sends its `SyncupSide` again (`dnagent.md` DN16), and so does a
  cntlr's verdict a pending subsystem row, for its `SyncupCntlr`
  (`cnagent.md` CN30).

**The row text cap.** Every text an agent writes into a row or beside one
is at most `AgentTextMax` bytes: a row's `details`, a cntlr report's group
reading refusal and its repair verdict's refusal and waits, an
`InspectGrp` dry run's refusal and each text of its list of refusals, and
the `details` of every `AgentReply` but the leftover answer. A longer text keeps its head, which says what
failed and names the object, and its end, where a command's cause is,
with "..." between (`agent.CutAgentText`, over `common.CutRowText`); what
the cut takes out is the middle, a command line or a long output, which the
agent's log record of the command keeps whole (`log.md`, OS commands and
file IO). The gateway cuts the text of its own refusal it lists beside the
agent's in a dry run's list of refusals with the same cut (Repairs,
`InspectGroup`). A note a pass puts in front of a row's own text, as a
failed step's error in front of a dm-clone row's raw status line, is cut
to the room that text leaves (`agent.JoinNote`), so the line the gateway
and the worker parse stays whole. The leftover answer is bounded by its
construction instead (Teardown by sweep), so its head and its names stay
whole. The texts the agents compose from ids, md change counts and md
identities alone fit the cap uncut at full widths, but for the error of a
forced start refused for two refusals or more, whose head names their
kinds and whose refusals the dry run lists and the agent's record of the
refused start keeps whole (`cnagent.md` CN12); a text that carries a
command's text or output, or a name of unbounded length such as a disk's
path, can be cut. Reason: the widest cntlr
inspect reply, every such text at the cap, then fits `GrpcMaxMsgSize` at
the limits of Cardinality limits and Common validation (Known limits), the
cap being the largest round value at which it does, and every reply and
read that passes agent text on carries it cut. The gateway's status read
cuts a text it composes around an agent's by the same cut
(`common.CutRowText`), so a row of it holds no more (Clusters,
GetClusterStatus).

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
The end of a converge stores one, unless the converge's call was cut off,
and so does the end of a background read, which a check round starts,
unless a syncup cancelled it (`dnagent.md` SH29, SH30). A
`Check*` round and a `Get*Info` answer at once from the latest one and
read nothing themselves, but for the block counters an inspect call's
`GetCntlrInfo` or `GetDnInfo` asks for, read at the call beside the
observation and kept in no observation (`cnagent.md` CN23, `dnagent.md`
DN16): their `agent_reply`, `revision` and `*Info` are
the observation's, and their `obs_stamp` gives its time and trace id, the
agent's clock as it answers and the start of a converge of the object in
flight. Every stamp also gives the time the agent started, by the node's
clock, and whether that start came after a reboot of its machine
(`agent_rebooted`, `dnagent.md` SH33), and while the agent's startup
reconcile runs every round and info
read answers `ReplyCodeStarting` with no observation (`dnagent.md` SH33),
by which the worker holds its verdict for a bounded time
(`dnv-worker.md` HL8). A round or an info read of an object the agent does not hold
refuses it as unknown (`dnagent.md` SH25, DN16; `cnagent.md` CN23); its
stamp carries no observation time, nor does the stamp of one about an
object the agent holds but has not observed yet. When the agent accepts a
`Syncup*` request, its reply's `obs_stamp` gives the observation its
converge stored, and its `save_time` when the agent saved the request; a
reply that refuses the request, at a gate or because its save failed
(Common agent rules, Revision gate), carries neither, and no `*Info` or
bitmap info (`dnagent.md` SH28); the refusal of an agent still starting
carries no `*Info` and no save time either, and a stamp that gives only
its answer and start times. The worker judges an
observation by its age, which it takes on the node's own clock from the
times the agent's stamps carry
(`dnv-worker.md` HL7).
Reason: an answer that read the node itself, or waited for a converge's
lock to read it, would make a busy node miss the worker's rounds; the cost
is that a change on the node that no converge makes reaches the worker one
round later.

Map keys in `SideInfo` and `CntlrInfo` are the obvious owner ids — `cn_id`
for a side's per-CN export stack; the td, slice, group, leg, namespace,
subsystem, clone and transfer ids in `CntlrInfo`, with
`td_id_to_thin_info[td].slice_id_to_dm_thin` for the per-td × slice thin
volumes; the sp worker's `created` flip reads exactly these rows, and each
td's `torn` mark beside them (sp role; Thin devices). `side_id_to_path` is
keyed by side id: a cntlr's path rows, one per side of each leg that has
two sides, which say whether its node holds a live controller to that side
(`cnagent.md` CN28); the sp worker's cutover reads the primary's row of a
migration's destination side (Migration). A pool has at most
`MaxMigrCntPerSp` migrations, so a report holds at most twice that many
path rows. A dm-clone row's `details` carry the raw `dmsetup status` line,
on a line of its own after any text of the row's, whenever the agent read
it, whatever the row's status, so hydration progress is visible through
`Inspect*` and the hydration checks of `DeleteClone` and `FinishMigration`
read it (Clones, Migrations).

`reason` (`ResReason`) is the cause of a row's status, or of a leg's
staying out, where a rule gives one; a control-plane decision reads it
where the list below says so, and otherwise it tells the operator:
`RES_REASON_NONE` on a row no rule gives a reason;
`RES_REASON_THIN_ID_LOST`, which `cnagent.md` CN14 sets on an `ERROR` row
and `dnv-worker.md` HL2 reads; `RES_REASON_OTHER_IDENTITY` and
`RES_REASON_IDENTITY_UNDECIDED`, which `cnagent.md` CN12 sets on a leg's
row, its status and details kept, for a leg the running array does not add
for another identity and for the legs of two identities an assembly meets,
which no health rule reads: they tell the operator why the leg stays out
(`cnagent.md` CN12), and `CreateRepair` reads them to take such a leg as a
repair's bad leg with no health epoch (Repairs, A leg of another identity);
`RES_REASON_THIN_ID_NOT_ADOPTED`, which `cnagent.md` CN14 sets on the
`ERROR` thin row of a new volume whose thin id it does not adopt and
`dnv-worker.md` HL2 reads; `RES_REASON_POOL_NEEDS_CHECK` and
`RES_REASON_POOL_FAILED`, which `cnagent.md` CN13 sets on an `ERROR` pool
row whose status line carries needs_check, or `Fail` or `Error` in place of
its numbers; `RES_REASON_POOL_META_DAMAGED`, which `cnagent.md` CN13 sets on
the `ERROR` pool row of a slice whose metadata its `thin_check` refused in
`thinCheckRefusals` runs in a row, and
`dnv-worker.md` HL2 reads; `RES_REASON_SHARED_NQN`, which `cnagent.md` CN16
sets on the `PENDING` or `ERROR` subsystem row of a shared NQN, which no
health rule reads and to whose `PENDING` row the gateway's status read
gives a text of its own (`gateway.md` GW20);
`RES_REASON_LEG_PATH_NOT_SOLE`, which `cnagent.md` CN28 sets on the `OK`
row of a one-sided leg with a recopy mark while its side is not known to
be the only path to it on the primary's node, which no health rule reads,
and for whose absence the gateway's forced cancel waits and the sp
worker's recopy clear looks (Migrations, The forced cancel; `dnv-worker.md`
AR13); `RES_REASON_AWAITING_CUTOVER`, which `dnagent.md` DN13 sets on a migration
destination's two `PROVISIONING` migration rows and `dnv-worker.md` RW18
reads; `RES_REASON_SP_LEVEL`, which `cnagent.md` CN19 sets on every
`MISSING` row its pool's level suppresses; and `RES_REASON_SOURCE_FAULT`,
which `cnagent.md` CN18 sets on the clone rows the cn agent keeps `MISSING`
because it does not read the clone's source as ready, CN18 saying which;
the settle of `dnv-worker.md` HL2 reads these two; `RES_REASON_PARKED`,
which `cnagent.md` CN28 sets on the `OK` ns-dev row of an effectively
suspended namespace and the gateway's `GetThinDeviceBitmap` reads (Bitmap
reads); and `RES_REASON_DIFFERS`, which both agents set on an `OK` row of
an object that is there and differs without leaving a primary short of its
optimized path. There are two such objects: a namespace wanted
non-optimized or inaccessible whose ANA group differs, as one still
optimized after a failed move to inaccessible, where one wanted optimized
that is not leaves the primary without its optimized path and reads
`RES_STATUS_ERROR` instead (`dnagent.md` DN18, SH31; `cnagent.md` CN28);
and a thin pool whose metadata total is short of its metadata device, which
a reload finishes, or that holds a metadata snapshot no live reader made,
which a release ends (`cnagent.md` CN13). The object's verdict names a
`RES_REASON_DIFFERS` row, so the worker re-sends its `Syncup*`
(`dnagent.md` SH31); no health rule reads it, so such a row is healthy. An
agent sets a reason from what its own pass established, never from a row's
text: `cnagent.md` CN29 says how the cn agent does, `dnagent.md` DN13 how
the dn agent does.

`CntlrInfo.leg_id_to_leg` reflects the health check of Group on-leg
layout: meta region, data region, health block — the block-probe IO on the
primary, transport liveness plus the expected ANA state on a standby;
`cnagent.md` CN11 says how each probe judges and when a leg reads
`RES_STATUS_PENDING`. A leg whose prober has not completed a round does
not read `RES_STATUS_OK`, because an OK clears `Leg.err_epoch` (sp role);
`RES_STATUS_PENDING` neither sets nor clears it.

`RES_STATUS_PROVISIONING` **never** sets `err_epoch` (dn / cn roles, sp
role) and never counts as a bad status for the capacity keys (Capacity
index keys): it marks a side device still zeroing (Side provisioning
protocol), a resource excluded from the *effective* desired state while a
side of its backing chain is still zeroing, or while a side's own
provisioning gate holds it back (Side provisioning protocol, [D15]) — a
clone whose destination td or clone meta group still zeroes among them
(`cnagent.md` CN18) —, the rows of a migration destination that waits for
a free run in its DN's metadata area, its side device and migration rows,
whose details say so (Metadata units; `dnagent.md` DN13), and the migration
rows of both sides of a migration whose cutover is pending (Migration;
`dnagent.md` DN12, DN13). Only those carry it — a serving thin pool keeps
reporting `RES_STATUS_OK` with its raw `dmsetup status` details even while
a grow is deferred, so the thin-pool auto-grow of Automatic reactions
keeps parsing them. `SideInfo` additionally
reports `zeroed_bytes` and `zero_bytes` on every reply that accepts the
request and every Check round of a side the side conf gate of
`dnagent.md` DN8 admits (Side provisioning protocol), which the sp
worker's flip rule reads (sp role).

`DnInfo` also carries the disk node's own **disk counts**, a part beside
its rows that holds numbers and no status: the disk's total extents, its
free extents, the number of side records its volume table holds, its free
metadata units (Metadata units), and whether those side records name
exactly the side pointers of the request the agent held when it read
them, the one whose revision the reply carries. The agent sends the part
only while it knows its volume table, as this disk node's, and its disk
size, and leaves it out otherwise, so a reader tells a count not known
from a zero (`dnagent.md` DN18). The counts are no row and set no `err_epoch`
(`dnv-worker.md` HL1): the dn role compares their free extents with the
record's `free_ext_cnt` (dn / cn roles; `dnv-worker.md` RW13), nothing
writes them to etcd, and `InspectDiskNode` returns them as the agent
reports them, to set beside the record `GetDiskNode` returns (Disk
nodes).

`CntlrInfo` also carries two maps of fields that are no rows: the
primary's verdict on each repair, keyed by `rep_id`
(`rep_id_to_repair_info`), with the refusal of a take-back beside it,
and, keyed by `grp_id` (`grp_id_to_grp_info`), the group's reading:
whether each group's running array is whole, which legs md holds in
sync and md's slot of each, the refusal of a member's add, the
forced-start mark the primary acted on, the md check it saw end, and the
count of bad-block ranges on each member that has one, all only for a
group whose row reads `OK` (`cnagent.md` CN28). No health rule reads
them, so they set no `err_epoch`; the sp worker reads them as fields
(Repair; The md check; Failover, for the fence round).

### Bitmap push protocol

The skip bitmaps of Clones and Migrations reach the data plane exclusively
through two **unary** RPCs, `PushMigrBitmap` and `PushCloneBitmap` —
never through `Syncup*`. Both follow one protocol; the table maps the
per-RPC roles:

| | `PushMigrBitmap` (`DiskNodeAgent`) | `PushCloneBitmap` (`ControllerNodeAgent`) |
|---|---|---|
| chunk source | the worker's own read of the leg's bitmap from the primary cntlr's agent (`GetLegBm`), cut into pieces of `MigrBmPieceBytes` and held in the destination side child's memory, `bm_idx` from zero below `MaxMigrBmCnt` (`dnv-worker.md` BM7) | `CloneBitmap` keys in etcd, addressed by the pair `(src_slice_idx, bm_idx)`: `src_slice_idx` below `src_slice_cnt`, itself at most `MaxSliceCntPerSp`, and `bm_idx` below `MaxCloneBmCnt` chunks **per slice** |
| chunk meaning | pieces **concatenate in `bm_idx` order** into one bitmap over the leg's data region (Migrations); a piece never changes once read | each chunk is a **self-positioned** slice of source slice `src_slice_idx`'s bitmap: chunk (s, b) holds the bytes of slice s's bitmap from b × C on, for its own length of at most C = `CloneBmChunkBytes` (Clones); `AppendCloneBitmap` may keep growing it within C |
| receiving agent | the DN hosting the migration's **destination** side | the CN hosting the **primary** cntlr (only it runs the dm-clone) |
| request fields | `cluster_id`, `dn_id`, `side_pointer`, `migr_id`, `bm_idx`, `bitmap` (no `revision`: below) | `cluster_id`, `cn_id`, `cntlr_pointer`, `clone_id`, `src_slice_idx`, `bm_idx`, `bitmap` (likewise) |
| local chunk file | `LocalMigrBmPath` of the cluster, dn, sp, migration and `bm_idx` | `LocalCloneBmPath` of the cluster, cn, sp, clone and the pair |
| applied-set report | `SyncupSideReply.bm_info` (`BitmapInfo.res_id` the `migr_id`, applied set in `bm_idx_list`) | `SyncupCntlrReply.bm_info_list` (one `BitmapInfo` per clone, `res_id` the `clone_id`, applied set in `chunk_id_list` as `(src_slice_idx, bm_idx)` pairs) |
| apply action | shift by the leg's `meta_blocks` (Migrations), then raid0 bitmap math → discard on `DnMigrFinalName` | raid0 bitmap math → discard on `CnCloneFinalName` |

**Why chunked, why ordered.** A whole clone bitmap might be too large for
one etcd value (`GetThinDeviceBitmap` is paged for the same reason), and a
migration's bitmap, read in one call, is cut into pieces so that each push,
and each file the agent saves, stays small; each part's address fixes its
position so the receiver can place it correctly. For migration pieces the
position is by concatenation: piece *k*'s first bit sits at the summed bit
length of pieces zero to *k*−1, so piece *k* is only interpretable once
every lower piece is present — delivery order matters.
Clone chunks are positioned by `(src_slice_idx, bm_idx)` alone:
`src_slice_idx` picks the source slice and `bm_idx` fixes the chunk's byte
offset within that slice's bitmap at the FIXED quantum C, independently of
any other chunk's existence or length. They are therefore order-independent
among each other, gap-tolerant, and growable in place; skipping the all-zero
chunks of a mostly-written slice is a legitimate optimization, not a
protocol violation. An absent chunk reads as all-zero (= all-written) and a
short chunk's missing tail reads as written — always the safe direction, a
region copied instead of discarded.

C is sized so that a grown chunk value plus the rev-bump put stays inside
etcd's default request-size cap, so a clone append asks nothing of
`EtcdMaxRequestBytes`, and every `PushCloneBitmap` message far inside
`GrpcMaxMsgSize`; `MaxCloneBmCnt` chunks bound
the bitmap of one slice, and `MaxSliceCntPerSp` slices of them bound one
clone's bitmaps, measured against etcd's default storage quota. With the
defaults the bitmaps are far smaller: the chunking exists for the
value-size and message-size limits, not because bitmaps are inherently
huge.

**The push, end to end.** A push is one `PushMigrBitmapRequest` or
`PushCloneBitmapRequest` carrying the cluster and node ids, the object's
addressing ids (`side_pointer` and `migr_id`, or `cntlr_pointer` and
`clone_id`), the chunk address (`bm_idx`, or `src_slice_idx` and `bm_idx`)
and the raw chunk bytes. It carries **no revision and is gated on none**:
the chunk is position-addressed data under an id that is never reused,
applying it never advances the agent's stored revision, and an agent that
does not know the object refuses the push by name — so a push planned
against a report that a newer desired state has replaced is either still
correct or refused, and a revision gate would only ever discard work the
next round is about to redo. The worker learns what is missing from the
applied sets the `SyncupSide` and `SyncupCntlr` replies carry — the clone
chunks etcd holds that the set does not list, compared as whole pairs, or
the pieces of the worker's own read of a migration's bitmap that the set
does not list or that the worker has not delivered itself, as the set may
list the chunks an older build left (Upgrade in lockstep) — and pushes
them one part per request, one in flight per migration or clone, in
ascending address order (load-bearing for a migration, whose chunks
concatenate; deterministic only for a clone), to the destination side's
DN or to the CN hosting the primary cntlr; calls for different objects are
independent. A migration's pieces are also all pushed right after the
worker's read, whatever the set lists, and again on each of its later
report rounds from the lowest piece the worker has not delivered, unless
its earlier pushes are still under way; every
migration plan runs from the lowest piece it pushes to the read's last,
as the agent takes out of its set every chunk above a piece it saves. A failure ends
that object's plan and is remembered nowhere: the object's next accepted
`Syncup*` reply reports its applied set again, and what is still missing
is planned again from that, or for a migration from its next round
(`dnv-worker.md` BM1 to BM7); a reply that refuses the request, at a gate
or for a failed save (`dnagent.md` SH9), gives the worker no applied set
(`dnv-worker.md` RW5).

**The agent's contract.** Its only gate is the object's identity and the
chunk's address, never a revision: a `migr_id` or `clone_id` it does not
know, or a chunk address its object cannot hold, is refused with a
non-zero `code` (`dnagent.md` DN15, `cnagent.md` CN22). A chunk equal,
byte for byte, to the one it holds at that address is answered OK and
neither saved nor applied again. Otherwise a migration's agent first
removes the chunks stored at the piece's index and above, files and set
alike: each chunk above it sits behind the chunk the piece replaces,
which may be of another length, and the chunk at its index must not
outlive a save that fails; a removal that fails, or a save that
fails after it, refuses the push with `ReplyCodeSaveFailed`, so the worker
pushes no later piece, which the agent would save behind a chunk the
removal left or a crash before the save's directory sync brought back
(`dnagent.md` DN15). Then it
**persists before it applies**: the chunk goes
to its `LocalMigrBmPath` or `LocalCloneBmPath`
file first, with the atomic, durable replace of Common agent rules, and
only then are the fully skippable dm-clone regions recomputed — for a
migration from the contiguous prefix of its chunks from `bm_idx` zero,
shifted by the leg's `meta_blocks` (Migrations); for a clone from every
present chunk, read in place, an absent chunk, a short chunk's tail and a
slice holding no chunk all reading as written — and discarded onto
`DnMigrFinalName` or `CnCloneFinalName` (raid0 bitmap math). A chunk whose
dm-clone does not exist yet, or is suspended, where a discard would wait
for the resume with the object's lock held, still counts as applied and is
re-applied whenever the object's converge creates, resumes or reloads the
dm-clone, by a new primary or after a CN reboot among others (Clone
metadata durability).

**The apply pauses the writers.** dm-clone takes a discard of a region not
yet copied as "copied" without looking at a copy of that region in
flight, and sends a write to a region it holds as copied straight to the
destination; a copy still in flight then lands after that write and puts
the source's bytes over it. So the agent's own discards reach a dm-clone
only while no write can reach it and no copy is in flight on it
(`agent.ApplySkipRanges`). A host's discard has no such guard on a clone:
a clone's dm-clone takes it while the clone serves (`scope.md` entry "A
host's discard during a clone's copy can undo a later write"). A
migration's dm-clone takes none once the primary's pool has reloaded: the
primary's thin pool keeps the hosts' discards from the legs while a leg has
two sides, and the cutover waits for it (Migration, Host discards stop at
the pool); a migration record with no `cutover_pending`, which an older
build wrote, cuts over at the provisioned flip with no such wait (Upgrade
in lockstep), so a host's discard can reach its new side until the reload.
The agent stops the background copy when it runs and waits, for a short
bound, until the status shows no copy in flight, going on when the bound
passes: this wait holds no IO back and keeps the pause that follows short.
Then it pauses every device whose table maps the dm-clone and that is not
suspended already — the per-CN dm-linears on a destination side, the
ns-devs on a controller node — whose suspend waits for the writes they sent
down and so for the copies those writes wait on; waits again, for no copy
in flight or the bound; discards, and waits for every discard to leave the
kernel, since one that marked its regions after the writers resume would
reopen the race; and only then resumes what it paused and starts the copy
again. Once the writers resume, a marked region is never copied, since
dm-clone copies only regions it does not hold as copied, so a chunk lands
safely while the dm-clone serves; the cost is a pause of the IO through
those devices for each apply, which lasts for the second wait, up to its
bound, and then as long as the discards take (`dnagent.md`, Known limits). A device found suspended is left as
it is: its IO waits above the dm-clone, and a resume could undo a fence in
progress. The agent sends no discard over a stack with a suspended device
mapper device below the dm-clone, where a pause or the discard itself could
wait, under the object's lock, on IO that only the converge which resumes
that device ends; nor while IO the pause does not hold, such as a udev
probe's read of the dm-clone itself, is in flight on the dm-clone, since a
discard first waits for the reads of the dm-clone's own page cache.
Whatever the agent cannot make sure of — such a stack or such IO, a device
with a table waiting, a listing that does not answer, a pause or a stop
that fails, a copy still in flight at the second bound — sends no discard,
and those regions are copied; what it paused or stopped and could not
restore the object's next converge restores.

**Grown clone chunks ([D8]).** `AppendCloneBitmap` may append more bytes
to a chunk `(src_slice_idx, bm_idx)` that was already pushed and
acknowledged — up to the chunk's `CloneBmChunkBytes` ceiling. The worker
therefore memoizes, per `res_id`, `src_slice_idx` and `bm_idx` and for
both kinds, the etcd mod revision of the chunk it last pushed, and
re-pushes a chunk whose mod revision advanced past it (`dnv-worker.md`
BM5); the agent overwrites the stored file and re-applies whenever a
received payload differs from it. If the child that pushes changes — a
worker change (crash, shard re-ownership), or a restart of the child on the
same worker (`dnv-worker.md` RW14) — the memo is lost, and a chunk that
grows afterwards while
staying in the acknowledged set may keep its shorter version at the agent
— accepted: a source bitmap read when Clones says is a pure optimization
that never affects correctness (Clones, Clone metadata durability); the
only cost is copying some regions that could have been skipped. A failed
persist of a grown chunk
is the same bounded loss: the pair stays in the applied set with its
shorter payload and the code-zero ack refreshes the memo, so the agent
keeps the shorter version until that chunk grows again. A migration's
pieces never change once read (`dnv-worker.md` BM7), so the memo's
comparison is inert for them and they have no such caveat.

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
  made that observation ran — and its
  `obs_stamp` (Live-state reporting):
  * `show_info` true ⇒ the agent fills the observation's complete
    `*Info`;
  * `show_info` false ⇒ the `*Info` is filled on the stream's first reply
    that has an observation to carry, and whenever the observation's
    `*Info` differs from the last one sent on this stream — protobuf
    equality, so any changed row,
    `details` or `epoch` counts, a side's advancing `zeroed_bytes`
    included, which the sp worker's flip rule reads (sp role) — and is
    left unset otherwise (`dnagent.md` SH26).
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
  the end of each start is a pause in the worker's rounds (`dnv-worker.md`
  HL8). An enabled primary whose agent refuses a `SyncupCntlr` newer than
  the request it holds, with an invalid conf or a failed save, is unhealthy
  on the rounds that answer, accepted, from the older request; a refused
  re-send of the request it holds makes no round unhealthy (`dnv-worker.md`
  HL9). The `Check*` replies are the primary health signal; the `Syncup*`
  replies are the secondary one.

### Teardown by sweep

Creation is driven by the desired state alone; **removal is driven by the
difference between the desired state and the live node**. An agent never
derives what to remove from what it remembers — not from the plan it
applied last time, not from a list of removals it owes, not from a flag
saying that one failed. It enumerates what the node actually holds,
subtracts what the desired state wants, and removes the rest. This is the
contract both roles share; `dnagent.md` DN6 and `cnagent.md` CN21 are the
per-role instances, and every rule that names a role's own objects,
listings or layers is stated there.

The reason is that a removal derived from "applied plan minus new plan" is
forgotten the instant the new plan is stored, so a removal that failed is
never attempted again — the object stays on the node with nothing left
anywhere that names it. The node cannot forget in that way: while the
device is there, the next enumeration finds it.

* **Actual minus desired, at two scopes.** *Node-level*, in `SyncupDn` and
  `SyncupCn` and at startup, under the node write lock: everything
  belonging to a side or an sp whose pointer has left the parent's list,
  plus the objects no side or sp can be read off at all. *Object-level*,
  inside one side's or cntlr's own converge, under the node read lock plus
  that object's own lock, so the objects of one node converge
  concurrently: that object's resources minus its **wanted set**, which is
  what the build phase would ensure for the stored request with every
  [D15] deferral that merely postpones an object left in the set — a
  provisioning leg's wrapper and a deferred group's array are wanted
  although the build skips them, or the pass that is about to build them
  would sweep them away first. The one deferral that shrinks the set
  instead is the source role of Migration, whose `dst_provisioned` gate
  makes a deferred source neither built nor wanted. The node-level pass
  never touches a side that *is* in the pointer list on the dn, nor the
  sp-scoped chain of an sp that *is* in it on the cn, even when its own
  file is missing: the pointer arrives
  before the object's `Syncup*` (Common agent rules), and after a lost
  `--local-store` the resources must be re-adopted probe-first by that
  `Syncup*`. The cn's node-level steps for unowned subsystems and source
  connections are not keyed on the pointer list, so they can remove an
  object of such an sp (`cnagent.md` CN21). What else each scope
  holds back, and until when, is `dnagent.md` DN6 and `cnagent.md` CN21.
* **Attribution by name first, and "not mine" is not "nobody's".** Two
  questions are asked of every object an enumeration finds, in this order:
  *is it mine*, then *does anything still want it*. The role letter and
  the ids of a dm name say which agent, which cluster, which node and
  which sp a dm device belongs to (dm-device kinds, dm device names), and
  a dnv-format NQN says the same of itself (NQNs); an object whose name
  carries no owner is attributed by what it is built out of — a cn's
  host-facing subsystem with no namespace device, at node level, by its
  model when it has a host or a port link and by its age when it has
  neither (`cnagent.md` CN21) — and only then judged. Several agents share one kernel — a lab node runs a dn
  agent per disk and often a cn beside them, and dm, nvmet and the nvme
  host namespace are all per kernel — so an object attributed to another
  agent is **foreign** and is never touched, and only one that no agent's
  object can account for is **unowned** and removable: "I cannot attribute
  it" followed by a removal takes a healthy sibling's object, and skipping
  the first question is how a sweep does exactly that. Which objects of
  each role carry their owner in their name, how the rest are attributed,
  which arm each one falls to and what the reads cost is `dnagent.md` DN6
  and `cnagent.md` CN21.
* **State is dropped at pointer removal; the parent's list is persisted
  first.** An object whose pointer has left the list loses its file, its
  memory entry and its object lock in the same pass, before anything of it
  is removed (Common agent rules), and the parent's own request is
  persisted **before** the sweep, not after it: a sweep can block for a whole
  failfast window on a dead remote, and a request cancelled in that window
  would skip a save made after the sweep, leaving the next startup to rebuild
  the object from the old list against sides that no longer exist. Every leg is
  connected with a fast IO fail timeout and a controller-loss timeout that
  never expires (Primary cntlr), so IO queued at a leg's multipath head fails
  at the latest when the failfast window after the loss of its last live path
  ends, the bound a pass relies on to end; while a path stays live and none can
  serve, the IO is held without limit instead (`osclient.md`, Exported raw
  helpers and the probe-IO carve-out), and a pass whose command meets it waits
  as long. With the new list on disk first, a crash mid-sweep is nothing worse
  than a startup sweep (`dnagent.md` SH5, SH7; `cnagent.md` CN7).
* **An enumeration that did not answer licenses no removal.** "Actual
  minus desired" with an unanswered listing subtracts to *remove nothing*,
  which looks like the safe direction and is not: an empty actual is also
  the shape of "there is nothing left", so every removal gated on ABSENCE
  rather than on presence fires — the layer stop rule below never
  triggers, lower layers run as though the ones above them had succeeded,
  and the live-device half of the evidence that protects a shared object
  (a dm-clone still mapping its source) vanishes node-wide. A listing that
  did not answer is therefore reported as a failed enumeration — the
  verdict is not clean — and licenses no removal derived from it; the rule
  applies per object too: a live device that will not say what it maps
  keeps everything it might map in use for that pass, because recording a
  failure is not the same as acting on one — nothing downstream reads the
  failure list before removing. Which listings each role gates its pass
  on, and what a converge whose sweep stopped this way still runs, is
  `dnagent.md` DN6 and `cnagent.md` CN21; what the dn's gate leaves open
  is `dnagent.md`, Known limits.
* **"Gone" is probe-verified, never inferred from an exit status.** A
  command that **did not answer** — killed at the soft or hard command
  timeout (Common validation), never started, ctx cancelled — has told the
  caller nothing at all, and in particular has not said the object is
  absent: the kernel operation may well have completed, an ioctl finishing
  regardless of the signal that killed its process. So the exit status
  never decides. A fresh probe does, and a probe that did not answer either
  reads as *unknown*, which counts as still present. For an nvme connection
  that probe asks for a CONTROLLER, not for the subsystem directory: after
  its last controller is deleted the kernel keeps the subsystem's entry
  under "/sys/class/nvme-subsystem", with no controller and no namespace
  node in it, for as long as something holds its multipath head open — a
  dm table or an md array over that head — and drops the entry once the
  holder lets go. Such an entry is no connection, and read as present it
  would stop the descent below the connection's layer over a connection
  that no longer exists. What each role probes with, and what it releases
  only on a verified removal — on the DN an allocation record, because
  freeing extents a live device still maps hands the same blocks to the
  next side — is `dnagent.md` DN6 and `cnagent.md` CN21; the cn's
  `nvme disconnect` is the one removal that runs off the pass's locks
  (`cnagent.md` CN10).
* **Top-down, and the descent stops at the first layer that left something
  behind.** The layers are the stacks of Disk node and Primary cntlr read
  downwards. Every unwanted object of a layer is attempted, but the layer
  below is skipped when this one left anything: a leg pulled out from
  under a live md array, or a migration source pulled out from under a
  live dm-clone, is destructive, while a pass that simply runs again next round
  costs nothing — by then the failfast window has passed and the same order
  succeeds, unless a path stays live while none can serve, which holds the IO
  without limit (`osclient.md`, Exported raw helpers and the probe-IO
  carve-out). The skipped layers' objects are reported as leftovers without
  being touched. Each role's layers, and the step each runs ahead of its first
  layer, are `dnagent.md` DN6 and `cnagent.md` CN21.
* **The verdict is recomputed, and kept only to be reported.** "Something is
  left" is the result of one comparison, never a flag. A converge's sweep
  makes it as it removes; the background read a check round starts reads the
  node afresh and runs the same comparison with nothing touched
  (`dnagent.md` SH29); which listings a cntlr's read takes is `cnagent.md`
  CN30's. Each keeps its verdict only as the code of the object's
  observation (Live-state reporting), which the agent reports and never acts
  on, and a `Check*` round or a `Get*Info` answers from the latest one,
  removing nothing. A change that no converge makes shows in the verdict
  once a read has found it, and a converge's observation carries its own
  sweep's code, a side's and a cntlr's with the rows of its build named
  too, so a condition only the read-only verdict names (`dnagent.md` DN16;
  `cnagent.md` CN30) shows once a read has run after that converge. A
  leftover that has since gone stops being reported once a read or a
  converge finds it gone, and one that is still there keeps being reported
  without anything having remembered it.
* **A leftover travels as `ReplyCodeLeftover`.** It is the one per-resource
  outcome that cannot ride in the `*Info` rows of Live-state reporting:
  those rows are keyed by the ids of *wanted* objects, and a leftover is by
  definition something nothing wants. The code means **accepted with
  residue** — the desired state is stored and the converge built what it
  could — and is not a rejection: the worker reads the reply's rows exactly
  as for code zero and re-issues the object's `Syncup*` on a round whose
  reply carries it, save a round whose observation is too old, as Check
  streams says (`dnv-worker.md` RW4, RW5), and nothing on the agent
  re-drives a sweep because something is left (`dnagent.md` DN17;
  `cnagent.md` CN10, CN30). The startup case needs no recovery step,
  because the startup reconcile stores an observation of each object it
  converges, and the first `Check*` that finds the agent's start ended
  answers from it, with whatever that reconcile's sweep left on the node,
  unless a later converge has stored another; a round during the reconcile
  answers that the agent is starting (`dnagent.md` SH33). `details` names
  the leftovers, at most `maxLeftoverNames` of them, and reports, in at
  most as many failure lines, each naming what failed whole and its error
  cut to `AgentTextMax` (Live-state reporting), an
  enumeration that did not answer the same way — an answer the agent cannot
  trust cannot prove the node clean — as it does each role's conditions
  that only a `Syncup*` cures (`dnagent.md` SH31, DN16; `cnagent.md` CN30).
  The agent log carries the full list (`log.md`, Leftovers), so a lingering
  leftover is visible on every pass that finds it rather than once.

## Workers

The worker contract: how the `dnv-worker` instances share the work, what
each role watches and drives, and the automatic reactions. `dnv-worker.md`
owns the worker and its mechanics; this section states what the other
components rely on.

### Membership and shard ownership

Membership is heartbeat-based and uses no etcd lease ([D17]). Each
`dnv-worker` process mints one random seed per incarnation and, for every
role it carries, keeps its registration (`WorkerReg`, Key table) refreshed
every vote interval and watches the registry of that role; an observer
judges a registration live or dead by its own clock since the put it last
saw, never by the stored epoch, and commits a change into its **effective
membership** only once the change has held for its grace time, a join's
or a leave's; a leave's is the shorter by default, so that a dead worker's
shards are driven again sooner. A flapping worker thus never becomes
effective and never blocks others (`dnv-worker.md` VW3, VW5). Per role and shard the effective member with
the largest ticket — a hash of its seed, the role and the shard code —
owns the shard: deterministic on every worker, no coordinator, and a
membership change moves only the shards whose winner changed
(`dnv-worker.md` VW9). A worker acts only on the shards it owns, and it
**fences** itself — stops driving everything and rejoins as a fresh
identity — when its own heartbeat stops reaching etcd or stops being
echoed by the watch of one of its roles, or when a peer, or its own
observer, has committed it dead (`dnv-worker.md` VW5, VW8).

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
MD4). From a disk node's disk counts (Live-state reporting) the dn-role
worker also compares the node's own free extents with the record's and
logs a disagreement that two compares in a row find, each from a round
whose observation is new to the worker (`dnv-worker.md` RW23); it writes
nothing for it (`dnv-worker.md` RW13). A round whose reply carries a
`revision` other than the desired one or a non-zero code re-issues the
`Syncup*`, save a round whose observation is too old, which issues none
(`dnv-worker.md` RW4, HL7).
`RES_STATUS_PROVISIONING` is **not** a bad status and never sets
`err_epoch` or removes a capacity key ([D15], Live-state reporting).

### sp role

An sp-role worker watches the `SpRev` keys of each owned shard
(`SpRevPrefix`); the key yields `cluster_id` and `sp_id`, the value the
revision and `sp_name` — the `SpConf` key suffix, so this path needs no
`sp_id_to_name` lookup ([D10]). On a bump it loads the SP and fans out
`SyncupSide` to **every side** of the SP, the sides of repairs' new legs
and the retired sides included (Repair), and `SyncupCntlr` to
**every cntlr**, with the new revision; each request always carries the
full desired state (Common agent rules), and each side's DN and each cntlr's CN
is resolved by reading the `DnConf` or `CnConf` at the record's endpoint
(`dnv-worker.md` RW14). The fan-out holds requests back in three waits, the
demotion hold, the fence round and the sides-first hold; the demotion hold
and the sides-first hold are no correctness dependency, and the fence
round's order is part of the write safety ([D16]):

* **Demotion first.** A fan-out that demotes a primary — in production
  one that follows a failover, on either of its triggers, which makes the
  primary a standby, or a cntlr replacement of the primary, which deletes
  it (below) — hands a cntlr it makes a standby its demotion at once, and
  holds every side request and every other cntlr request until each
  demoted cntlr has reported the new revision applied, or for
  `DemotionHoldTimeout` at most (`dnv-worker.md` RW22).
  The failover's transaction writes its revision into the old primary's
  record (`Cntlr.demoted_revision`), and a replacement of the primary its
  revision and the deleted primary's id into the new primary's record
  (`Cntlr.replaced_revision`, `Cntlr.replaced_cntlr_id`), so a worker that
  takes the pool over, or restarts, during the failover or the replacement
  runs the same hold, save after a failover inside a replacement's hold,
  which clears the replacement's mark (Known limits), and the hold's end,
  or the end of the fence round that follows it, clears the mark. The worker
  judges no reachability: a reachable old primary
  that applies its demotion within the bound is ANA inaccessible before any
  side fences it, and the bound lets the hosts of an unreachable one drop
  the path the failover withdrew (Failover, [D16]).
* **Fence-last legs last.** At the demotion hold's end, in each RAID1
  group, the sides of the fence-last leg — the leg md holds in sync in the
  lowest slot, by the primary's reports — are held until the other sides
  the round waits for (those the sides-first hold would wait for, and
  every side of a leg md holds in sync by those reports, whatever its
  health record, a retired side aside, and a side whose latest check
  round got no answer aside) have shown their fence at the new revision
  in their replies' rows, or for `FenceRoundIntervals` `cntlr_interval`s
  at most, so that a write md
  acknowledged is on the leg the new primary's start copies from
  (`dnv-worker.md` RW24; Failover).
* **Sides first.** The cntlrs' requests are then held until the sides
  `dnv-worker.md` RW14 waits for have reported the new revision applied,
  or for one `cntlr_interval` at most, counted from the end of the fence
  round, or of the demotion hold when no round runs, when the fan-out had
  one. The order mitigates three races;
  `dnv-worker.md` RW14 says which sides are waited for, when the hold
  releases and what it costs.

A cntlr replacement of the primary deletes the old cntlr, whose stack goes
with its CN's `SyncupCn` (dn / cn roles), so the sp role has no request to
hand that cntlr first and nothing reports for it; its fan-out still holds
the sides and the other cntlrs for the whole `DemotionHoldTimeout`, so that
the old CN's teardown usually comes before the sides fence it
(`dnv-worker.md` RW22). The replacement's transaction marks the new
primary's record with its revision and the deleted primary's id, so a
worker that takes the pool over, or restarts, before that hold ends runs
it too, unless a failover inside the hold has demoted that new primary,
which clears the mark (Known limits). A replacement of a standby holds
nothing more than the sides-first hold, unless it comes during a demotion
hold, which holds it like any other fan-out.

Bitmap chunks travel over the dedicated `PushCloneBitmap` and
`PushMigrBitmap` calls instead of the `Syncup*` requests (Bitmap push
protocol): the replies' `bm_info` and `bm_info_list` tell the worker which
chunks each agent already holds, and it pushes the missing parts, one call
in flight per migration or clone, in address order (`dnv-worker.md` BM2,
BM3).

The `Syncup*` replies and, continuously, the `CheckSide` and `CheckCntlr`
streams the sp role keeps open to every side and every cntlr of its SPs
(Check streams) feed health: `err_epoch` is set and cleared on the `Cntlr`,
`Leg` and `Side` records accordingly, those of a repair's new leg in its
`Repair` and a retired side's in its `RetiredLeg` (Repair), in STMs that
bump no revision — a failing health block (Group on-leg layout: meta region,
data region, health block) reported by the primary turns into
`Leg.err_epoch`; a side's own stream and rows turn into `Side.err_epoch`
(`dnv-worker.md` HL2). When a cntlr's write moves it into or out of the
listing of [D18], the same STM rewrites the SP's discovery records, still
bumping no revision: an enabled standby leaves them when its `err_epoch` is
set and returns when it is cleared, while an enabled primary stays listed
either way. `RES_STATUS_PROVISIONING` entries never set `err_epoch` on any
of the three ([D15], Live-state reporting), and a `RES_STATUS_PENDING` leg
row neither sets nor clears `Leg.err_epoch` (Live-state reporting).

**Provisioning gate** ([D15], Side provisioning protocol). The sp role
fills `SideConf.provisioned` from the etcd `Side.provisioned`,
`SideConf.zero_bytes` from the side's group and the pool's `block_size`
(Side provisioning protocol), `MigrSrcConf.dst_provisioned` from the
migration's **destination** side's flag while the migration's cutover is
not pending and false while it is, and both sides' `cutover_pending` from
the `Migration`; it flips `Side.provisioned` true, bumping `SpRev`, when
an accepted reply reports the side's zeroing complete (`dnv-worker.md`
RW18). The normal fan-out then re-syncs the sides, now exporting
(`dnagent.md` DN10), and the cntlrs, now connecting to a flipped side
(`cnagent.md` CN10); there are no long gRPC deadlines and no Check-round
exemptions — every RPC stays short.

**Cutover.** Beside the provisioned flip the sp role starts each
migration's cutover, once the destination side reports that it waits for
it and the primary reports a live path to that side, and that the pool of
the migration's slice keeps the hosts' discards: one transaction
clears the migration's `cutover_pending` and bumps `SpRev` (Migration;
`dnv-worker.md` RW18, MD6). The bump's fan-out hands the source side
`dst_provisioned` true, and the source starts its steps.

**Materialization flip.** A reply from **any** cntlr of the SP may complete
a td: thin rows are only ever filled by a cntlr acting as primary, and the
ids live in the shared pool metadata on the DN legs. When an accepted
reply's thin rows for a td cover exactly the SP's slices, every row
`RES_STATUS_OK`, the worker sets `ThinDevice.created`, sets
`ThinDevice.torn` in the same put when any reply of the same drain marks the
td torn, keeping a mark set before, and bumps `SpRev` (`dnv-worker.md` RW19,
MD6); a reply that marks a td torn that the drain's created flip does not
take (one whose loaded record already reads `created`, whatever the replies'
rows, or one no reply of the drain completes) has the worker set
`ThinDevice.torn` alone, with a bump of its own (Thin devices). The bump
re-fans the SP, which is how `created` reaches the cn agent (`cnagent.md`
CN14). It cannot loop: the re-sync's reply, reporting the same rows `OK`,
finds no candidate. The flip is idempotent and observation-driven, so a
worker restart or a shard-ownership change (Membership and shard ownership)
needs no recovery step: the new owner's first round on a Check stream
carries the complete `*Info`, any torn mark the agent still holds included,
and the first later reply the worker judges — a `Syncup*` reply that round
brings, or the first round that answers from an observation made after it
(`dnv-worker.md` HL7) — flips whatever is complete and still false.

### Automatic reactions

Agents only report; the worker alone reacts. Every reaction is an ordinary
STM mutation that bumps `SpRev` (`dnv-worker.md` MD6), so the data-plane
choreography is the same as for the equivalent manual RPC; the withdrawal
of a stuck grow has no such RPC, and removes a group no array was built
from (`dnv-worker.md` AR6). The sp role evaluates the reactions per SP on
its own cadence and applies at most one per pass (`dnv-worker.md` AR1,
AR2); none runs for an SP with `sp_level` at or above
`SP_LEVEL_NO_THINPOOL`, a disabled cntlr is never a candidate, replaced or
repaired, and a `deleting` SP runs a step of its drain instead
(`dnv-worker.md` AR3). A threshold is breached when now minus `err_epoch`
is at least the SP's `event_threshold` field of that kind, a zero field
meaning its default (Common validation; `dnv-worker.md` AR4). The fifth
member, `leg_fast_io_fail_tmo`, is no reaction's threshold: the worker
resolves it the same way and sends it in every cntlr's request, and the cn
agent connects the pool's legs with it (`dnv-worker.md` RW16; `cnagent.md`
CN10). A breach fires a reaction — the failover of an unhealthy primary,
the withdrawal of a stuck grow, a cntlr replacement, a leg repair on either
of its clocks —
only on an object whose latest health verdict by this worker's coordinator
of the SP is unhealthy, and the failover only once the primary's last two
health verdicts from check rounds, counted as `dnv-worker.md` RW23 says,
are both unhealthy, with no clean answer, of a round or of a syncup, since
the earlier of them. A coordinator has no verdict when it starts, after a
restart and after a handoff alike; the clock still runs from the stored
`err_epoch`, and the disabled trigger needs no verdict (`dnv-worker.md`
AR10). An epoch that an earlier owner left, or that another observer wrote,
therefore fires nothing before this worker has judged the object itself.
That judgment reads the agent's report, and the agent answers from its
latest observation, which only a converge or a read that a round starts
renews (Live-state reporting; `dnagent.md` SH29). After a pause in the
worker's rounds of an object (`dnv-worker.md` HL7), such as a worker
restart, a fence, a handoff or the end of an agent's start, a round that
answers from an observation that ended before the first round after the
pause gives no verdict on what it reports and drives only the re-sync,
until the observation is too old and the round is a missed round
(`dnv-worker.md` HL7). No failover on its threshold, withdrawal of a stuck
grow, cntlr replacement or leg repair therefore rests on what such an
observation reports, though a missed round counts in a failover run as any
other does (`dnv-worker.md` AR10). While an agent answers that it is
starting, for no longer than the cluster's start hold from the first of its
starts since the worker last judged a round of the object, a round of it
ends a cntlr's failover run, keeps the cntlr from a failover and a
replacement, and keeps a side off the side clocks of the withdrawal of a
stuck grow and of leg repair, each until the round after the one that ends
the start, or an earlier verdict on the object, its health epoch standing
(`dnv-worker.md` HL8). A primary whose agent refuses a syncup newer than
the request it holds, with an invalid conf or a failed save, reads
unhealthy and is failed over, and a cntlr so refused is no failover
candidate while the refusal stands; a refusal the primary shares with every
healthy, enabled standby moves no role, by a failover or by a replacement
(`dnv-worker.md` HL9, AR5, AR7).
The four reactions:

* **Failover** (`dnv-worker.md` AR5): an unhealthy primary — or a
  `disabled` one, with no threshold wait (Cntlrs) — gives the role to a
  healthy, enabled cntlr whose agent does not refuse its syncups; this
  *is* the failover trigger of Failover.
* **Thin-pool auto-grow** (`dnv-worker.md` AR6): a slice pool whose data or
  metadata usage passes `DmPoolConf.low_water_mark_pct`, which is not an
  `EventThreshold` field, is grown by an internal `GrowSlice` (GrowSlice); a
  grow whose new group still holds a provisioning leg completes by itself
  when the leg clears (`cnagent.md` CN13, [D15]), and one whose leg never
  clears can be withdrawn and grown again on other disk nodes, under the
  conditions of `dnv-worker.md` AR6. On a pool that reports the most
  metadata dm-thin uses, a ceiling of GrowSlice refuses every further meta
  grow, and the newest meta group of a stuck grow can still be withdrawn
  (`dnv-worker.md` AR6). A data grow stops once the slice's data
  covers what the pool's thin devices can use (`dnv-worker.md` AR6), so no
  data grow starts past that cover, though the last one can pass it by up to
  a group. Auto-grow is best-effort, so a pool can fill (Known limits).
* **Cntlr replacement** (`dnv-worker.md` AR7): a cntlr that stays unhealthy
  — a non-primary one, or the primary of an SP with no failover candidate
  — is replaced on a fresh CN by an internal `ReplaceCntlr`, one
  transaction doing what `DeleteCntlr` and `CreateCntlr` do without
  `DeleteCntlr`'s not-primary and disabled preconditions, the rewrite of
  the discovery records by [D18] included (`dnv-worker.md` MD6). It
  deletes the old cntlr rather than demoting it; a replacement of the
  primary still holds the sides for the demotion hold's time (sp role).
* **Leg repair** (`dnv-worker.md` AR8): a leg of a slice's group or of a
  clone's clone meta group unhealthy for `leg_unhealthy`, or unhealthy
  while its side has been unhealthy for `side_unhealthy`, or a leg md
  records bad-block ranges on while another leg of the group is clean —
  with no health epoch, held in sync and with no ranges (The md check) —
  gets a worker's repair (Repair) with a fresh new leg, by an internal
  `CreateRepair` — for a slice's group repaired for its bad-block ranges,
  only once a check of the group that md ran to its end with the other leg
  clean has ended within a bound, which the worker asks for when there is
  none, unless the cluster's md check interval is zero (`dnv-worker.md`
  AR8, AR16) — while the group's array runs, another leg of the group is
  healthy and held in sync, the group has no repair, no forced-start mark
  stands on it (Repair, Forced start) and its `operator_in_charge` flag is
  clear (Repairs), since the operator is acting on the group then. The
  worker then drives its own repair: it finishes it once the primary has
  reported it started; it tries to abort it while it is CREATED when its
  bad leg reads healthy again, or when its new leg or another leg of the
  group stays unhealthy on the same clocks; and it cancels it once aborted.
  The bad leg's return asks for the abort only in a pass whose primary's
  report reads the group's array running at the revision the pass read or
  later, and never for a leg repaired for its bad-block ranges while a
  clean leg stands. Each of those steps, like the create, is the pass's one
  action. A group with an operator's repair is left to it, since a group
  has one repair at a time (Repairs); a pass that would otherwise create a
  worker's repair for the group logs the wait. A bad leg with two sides, a
  migration's, gets its migration ended first in its safe direction:
  cancelled while its cutover is pending, finished once the destination's
  latest report shows its copy whole, through the same write as the
  gateway's `CancelMigration` and `FinishMigration`, `model.EndMigrationIn`
  (Migrations); after a cutover whose copy is not shown whole the worker
  does neither and logs why (Known limits). The next pass repairs a leg of
  one side. A leg that needs repair only for its bad-block ranges still
  serves, so its migration runs on and its repair waits for the migration's
  end. No reaction starts a migration (`dnv-worker.md`,
  Automatic reactions — `worker/reaction.go`).

The worker never deletes user data on its own (`dnv-worker.md` AR9): the
retire timer, a step of the pass and no reaction, deletes a retired leg
only once its group misses no leg, has no health epoch and carries no md
bad-block range on a leg, which it takes for the leg's data held twice
elsewhere (`dnv-worker.md` AR12), and the finish of a worker's repair at
the retired-leg bound gives back only a copy older than the newest one its
group keeps, while md records no bad-block range on a leg the new leg
copies from (Repairs); neither takes a
retired leg that carries `keep` (Retired legs).

## Procedures

### Failover

An SP has several cntlrs; exactly one is primary. A failover switches the
primary from one cntlr (**old_primary**) to another (**new_primary**) and
involves three kinds of participants: the two cntlrs and the **sides**. The
trigger is only ever an etcd change (Automatic reactions, or
`UpdateCntlrEnabled`), delivered by revision-ordered syncups in three
bounded waits of sp role's hold: the demotion of **old_primary** first; the
**sides** once old_primary has reported its demotion applied or
`DemotionHoldTimeout` has passed (`dnv-worker.md` RW22), in two rounds, in
each RAID1 group the fence-last leg, the leg md copies from, once the
round's other sides have reported their fence, a side whose latest check
round got no answer aside, or `FenceRoundIntervals` `cntlr_interval`s
have passed
(`FenceRoundIntervals`; `dnv-worker.md` RW24); and **new_primary** once the sides
`dnv-worker.md` RW14 waits for have reported the revision applied or one
`cntlr_interval` has passed. The demotion hold and the sides-first hold
narrow what hosts see, and safety does not rest on them; the fence round's
order is part of the write safety below, and its bound leaves a gap
([D16]; Known limits).

**old_primary** — on a `SyncupCntlr` saying it is not primary (a revision
higher than everything it has seen):

1. Move all namespaces from the optimized ANA group to the inaccessible
   one, first, so the host is told to stop using the path before the path
   stops working (`cnagent.md` CN9).
2. Reload every namespace's `CnNsDevName` dm-linear onto its td's
   `CnErrorName`; the reload's own suspend flushes the in-flight IO first
   (`cnagent.md` CN16).
3. Clean up every resource a primary should not have (raid0s, thin
   volumes, pools, pool-meta and pool-data linears, md arrays), leaving the
   standby set of Standby cntlr.

**new_primary** — on a `SyncupCntlr` saying it is primary (the highest
revision):

1. Make sure all groups are available ("Make sure all groups are
   available"). The fan-out's waits are bounded in time ([D16]), so this
   `SyncupCntlr` can land before the sides' ANA flips have reached the new
   primary; the sides-first hold (sp role, `dnv-worker.md` RW14) makes that
   rarer, not impossible. A group whose member is not yet available is
   then built by a later converge: once the members serve, the cntlr's
   read names the group's absent array, or a `RedundNone` group's
   dm-linear (`cnagent.md` CN12, CN30), and the worker re-sends the
   `SyncupCntlr` on that name (`dnv-worker.md` RW4); the agent runs no
   converge of its own for it (`cnagent.md` CN10).
2. Create the pools, thin volumes and raid0 devices (Primary cntlr, steps
   3 to 5).
3. Reload every namespace's `CnNsDevName` from its td's `CnErrorName` onto
   the td's raid0 — or onto the dm-clone, for an in-flight clone, once the
   new primary has assembled the clone's clone meta group and created the
   dm-clone over the metadata it holds, and the dm-clone serves (Clone
   metadata durability).
4. Move each namespace from inaccessible to optimized once step 3 has put
   its `CnNsDevName` on the raid0 or on a dm-clone that serves — on the
   dm-error only at the levels that remove the thin pools or the clone
   stacks (SpLevel) — and not before (`cnagent.md` CN16); nor while the
   namespace's subsystem is not safe in that converge: its list step and the
   cut of the hosts the list no longer names come before the ns-devs and a
   transfer's device, and a subsystem whose list may admit a host off it, or
   whose cut did not hold, has every namespace moved to inaccessible and
   kept there, one whose move fails getting no data put under it, so where
   the agent cuts, a host removed while the new primary was a standby is
   served nothing, save a host whose connection shows only after that
   converge's last listing, served until the next converge cuts it
   (`cnagent.md` CN16, CN33; `cnagent.md`, Known limits); where it runs
   without the cut (`--ignore-host-disconnection`, `cnagent.md` CN-CM2),
   such a host keeps its nvmet connection and is served once the namespaces
   move (Known limits, A removed host keeps its connection where the cn
   agent runs without the cut). A converge in which a member not yet
   available (step 1) kept the stack from being built leaves the namespaces
   inaccessible, and host IO waits on the path until a later converge
   (step 1) has built the stack (`cnagent.md` CN10, CN30; `cnagent.md`,
   Known limits); a transfer the new primary serves waits the same way
   (`cnagent.md` CN17).

The failover's own transaction writes its revision into the old primary's
`demoted_revision`, which the sp role's demotion hold reads (sp role), and
into the new primary's `primary_revision`, its term (`cnagent.md` CN35),
and marks the new primary settling; until it
has reported its stack built and clean as primary, a failover of it for
being unhealthy waits `cntlr_unhealthy` instead of `primary_unhealthy`
when that is the longer, unless it is disabled (`dnv-worker.md` HL2, AR5).
The same transaction rewrites the SP's discovery records by [D18]: an old
primary failed over for being unhealthy leaves them there, before either
wait of the fan-out has begun, and one failed over for being disabled
left them with its disable. Either returns to them as a standby once
enabled and clean again; the new primary was listed already, as every
candidate is.

**sides** — on a `SyncupSide` (the highest revision) showing a changed
primary. One converge pass, with no waits and no suspensions ([D12]) as
far as its reloads succeed, in this order:

1. Reload the old primary CN's dm-linear onto its dm-error device: the
   fence.
2. Reload the new primary CN's dm-linear so that it sits on the side
   device — only once every other dm-linear of the side is proven on its
   own dm-error; otherwise it stays on its own dm-error.
3. Move the old primary CN's namespace from optimized to non-optimized.
4. Move the new primary CN's namespace from non-optimized to optimized —
   only while its dm-linear serves on the side device, or heads there with
   a reload onto it cut after its load; otherwise to inaccessible, and
   while a read of its dm-linear does not answer it keeps its group
   (`dnagent.md` DN10).

The agent does all four in a single `SyncupSide` converge — the two
reloads before the two ANA writes, and within each pair the old primary's
CN first: the dn agent walks the request's standbys first and the primary
last (`dnagent.md` DN10). So for the moment between its reload and its
ANA move the old primary's path fails IO. The side never has two
writers. When a step of the fence fails, the new primary's path stays
closed. Its namespace goes inaccessible, short of the cases step 4
names, so the new primary's cntlr counts that leg unavailable, and the
cntlr's reads of it wait. The dm-linear's row names the wait, so the
worker sends the `SyncupSide` again until a converge completes the
fence. A reload fails closed (`dnagent.md`, OS
wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`): one whose load fails
leaves the device suspended on its old table, queueing its IO, which
counts as not fenced; what a failback costs after it is `dnagent.md`,
Known limits.

**What makes the fan-out write-safe, and where it is not ([D16]).**
The sp worker pushes the failover's `SyncupSide` calls in one order only:
in each RAID1 group the fence-last leg's sides — the leg whose member md
holds in sync in the lowest slot, by the old primary's reports — after the
other sides (`dnv-worker.md` RW24). Each wait of its fan-out ends at its
bound whether the reports it waits for came or not, so mid-failover the
old primary can still hold a live path to one leg while the new primary
already owns another. Two mechanisms make that harmless, save the cases the end of this
paragraph names, and both are load-bearing: (a) each side's flip
**fences first, within one DN converge** — the old primary's dm-linear
reloads onto dm-error before the same pass puts the new
primary's onto the side device, and the new primary's path opens only
once every other dm-linear of the side is proven on its dm-error
(`dnagent.md` DN10) — so a single leg never has two writers: a fence step
that fails keeps the new primary's path closed, until a later converge
completes the fence; and (b) across the legs of a
group, **md's own arbitration** decides: a leg whose superblock still
claims a clean full array is not started degraded on its own ("Make sure
all groups are available"), and once both legs are reachable the event
counts pick the newer one and resync overwrites the stale leg. dnv adds no
fencing epoch of its own, so (b) is an explicit dependency on mdadm's
behaviour ([D16]). (b) holds where md's record of a failed leg reaches a
surviving leg; a fence that cuts that record off leaves the legs equal,
and the start's resync copies the lowest in-sync slot over the others.
The fence round makes that slot's leg the one that holds every write md
acknowledged: a write in flight fails on each leg the round fences and
lands on the fence-last leg, the record of the failed legs reaches the
fence-last leg before its fence and gives it the highest event count, and
where the record is cut off all the same the resync copies the fence-last
leg. The worker keeps each group's fence-last leg in the group's record
too (`Group.fence_last_leg_id`), so a worker that restarted or took the
pool over fences it last from its first failover. A write only another
leg took can still be lost in a group whose fence no round orders,
because its fan-out runs none or the coordinator has no fence reading of
the group, from a report or its record; where a side of the round is
fenced late, as one that misses its check rounds and still serves; and
where md has brought a member into sync in a lower slot since the group's
fence reading (Known limits, A failover while the old primary serves can
lose an acknowledged write).

**What hosts see at a failover ([D16]).** The common failover — a dead CN
— is a pause from the host's side: its paths drop, IO queues, and the
new primary's optimized flip releases it once its stack is built
(new_primary step 4). A promotion that outruns the sides' ANA flips
(new_primary step 1) makes the pause longer by the rounds until a read
that starts after the flips names the group, and by the converge of the
`SyncupCntlr` the worker re-sends on that name (`cnagent.md` CN10, CN30;
`cnagent.md`, Known limits), and by one more round and converge where the
assembly's time limit ends that converge's assembly of a RAID1 group after
mdadm has added a member and before it has started the array, leaving
that array inactive until the same converge stops it and the worker's
re-send assembles it (Known limits, A promotion that outruns its sides can
leave a group's array inactive), and never turns it into IO errors: the new primary builds its
groups only over available legs, so no stack it builds reaches a side that
still exports dm-error to it (`cnagent.md` CN12), and it moves no namespace to
optimized over the dm-error, except at the levels that remove the thin pools
or the clone stacks, where hosts are meant to see IO errors (SpLevel;
`cnagent.md` CN16). In two cases an old primary that is still running stops
taking host IO before the sides fence it, and the worker need not know which
case it is in:

* An old primary that applies its demotion inside the demotion hold (sp
  role) moves its namespaces to ANA inaccessible (**old_primary** step 1)
  before any side fences it, so hosts queue their IO for the new primary's
  optimized flip — a pause, not errors.
* An old primary that keeps running while only its **control-plane**
  connectivity is lost never answers, so the demotion hold runs to its
  bound. Its
  address is out of the discovery records by then — taken out by the
  failover's own transaction, or by the disable that triggered the
  failover ([D18]) — and dnv-cdc has told the hosts; a host that follows
  the discovery log (Host view) drops the path inside the demotion hold,
  before the fence, and its IO then queues as for a dead CN; a node of the
  Kubernetes driver drops it once it holds a path to a listed cntlr that
  shows the volume's namespace (`csi.md` CSI15), and keeps it until then.

What is left is an old primary still on a host's path at the fence that has
not applied its demotion: a path nothing following the discovery log
manages, a path the Kubernetes driver keeps while its node holds no path to
a listed cntlr that shows the volume's namespace, a discovery view a cdc
instance keeps stale, or a demotion its agent cannot apply within the
demotion hold. A primary that a cntlr replacement deleted is in the same
place, with no demotion to apply, when its CN's teardown outlasts the
demotion hold, or when the pool's coordinator changes before that hold
ends after a replacement an older build committed or one whose new primary
a failover demotes inside that hold (Known limits). The md arrays of such an
old primary fail once the sides have fenced its legs ([D16], whose
write-safety, and its gap, the paragraph above explains), and the errors nvmet returns on the
still-optimized path are target-internal (DNR), not path errors — host
multipath does **not** retry them on the new primary's path, so
applications can see IO errors until the old primary applies its
demotion, tears its stack down or is stopped, or until its own fence watch
reads the fence: once a leg path is live and reads non-optimized, the
standby group, and none reads optimized, an old primary whose agent runs
moves its namespaces to ANA inaccessible with no demotion, at the watch's
next tick, or the one after a converge or a read that held the cntlr's
lock (`cnagent.md` CN34), and a host on its path then queues its IO for the
new primary's path. That ends, too, its reads of zeros for a block written through the
new primary, which its thin pool, mapping no block there, answers with no
leg. [D16] records why that residue is accepted.

#### "Make sure all groups are available"

The primary builds each `RedundMdRaid1` group from the legs that are
available to it: it creates the array only when every leg of the group is
available, none carries an md superblock and the group does not carry
`Group.array_made`, which the sp worker sets once the primary reports the
group's row `OK` — a
leg without a superblock in a group whose array
never ran is a freshly provisioned side, whose meta region Side
provisioning protocol has zeroed, while in a group whose array ran it is a
member an operator's forced start zeroed and the member reconciliation has
not added back yet, which holds data, so the group waits instead (Known
limits); a read of a
member's superblock that fails is no answer and refuses the create
(`cnagent.md` CN12, The superblock read), the superblock check
being the evidence the CN actually has ([D15]) — and otherwise assembles
the array from the legs
that carry a superblock of the identity that decides the assembly
(`cnagent.md` CN12, case 2), adding an available leg the array left out, other
than the bad leg of a CREATED or STARTED repair (Repair), once the array
runs. The assemble leaves the degraded start to mdadm: a lone
survivor whose superblock still counts a clean full array is refused, and
the group is then not available this pass. That refusal is the cross-leg
half of failover safety ([D16]) — a stale leg cannot be started alone,
and once both legs are back the event counts pick the newer one, where
md's record of the failed leg reached the other, and the resync copies the
fence-last leg, whose sides the fence round tells last, where it did not
(`dnv-worker.md` RW24; Known limits, A failover while the old primary
serves can lose an acknowledged write). md
writes a member's death into the other members' superblocks when it
fails the member, which on an idle array happens when the primary fails
it: above all by the early fail of a member whose leg is dead while
another in-sync member is a copy source (`cnagent.md` CN12, The early fail), and by
a repair's or a removal's own fail. The survivor then starts alone, and
the dead leg, whose own superblock still counts both, stays refused
alone. A group array that reads broken, which md leaves after every member
failed under IO, is stopped and assembled again the same way when the
group's record carries no forced-start mark, no operator is in charge of
the group, nothing holds the array open and the reading of its members is
clear (`cnagent.md` CN12, The re-assembly). Only an
operator's forced start overrides that arbitration, from the one leg the
operator names, and only while its mark stands (Repair, Forced start). The
cases, the guards around the create, the sysfs read of the members and
what makes a leg available are `cnagent.md` CN12. The health block (Group
on-leg layout: meta region, data region, health block) is the ongoing
liveness probe on top of this: an available leg whose probe IO fails is
reported unhealthy and feeds the automatic reactions (Automatic
reactions). The new leg of a repair that is CREATED or STARTED takes part
in the assembly: it joins the legs the array is assembled from when it carries a
superblock, and the create holds only when it carries none either
(Repair).

### Migration

```mermaid
flowchart BT
    subgraph cn0["Controller Node 0 — primary cntlr"]
        W0["leg wrapper (dm-linear)<br/>over one multipath ns<br/>(src + dst = 2 paths)"]
    end
    subgraph cn1["Controller Node 1 — standby cntlr"]
        W1["leg wrapper (dm-linear)<br/>over one multipath ns<br/>(src + dst = 2 paths)"]
    end
    subgraph dn0["Disk Node 0 (source)"]
        subgraph s0["Side 0 — src side"]
            LV0["side device"]
            MS["dm-linear migr-src<br/>DnMigrSrcName"]
            NM["nvmet subsystem<br/>MigrSrcNqn"]
            E00["dm-error"]
            L00["dm-linear (cn0)"]
            N00["nvmet for cn0"]
            E01["dm-error"]
            L01["dm-linear (cn1)"]
            N01["nvmet for cn1"]
            LV0 --> MS
            MS --> NM
            E00 --> L00
            L00 --> N00
            E01 --> L01
            L01 --> N01
        end
    end
    subgraph dn1["Disk Node 1 (destination)"]
        subgraph s1["Side 1 — dst side"]
            ND["nvme host device<br/>(connected to MigrSrcNqn)"]
            MM["dm-clone metadata wrapper<br/>DnMigrMetaDmName ([D13] slot)"]
            DC["dm-clone<br/>DnMigrFinalName"]
            LV1["side device"]
            L10["dm-linear (cn0)"]
            N10["nvmet for cn0"]
            E11["dm-error"]
            L11["dm-linear (cn1)"]
            N11["nvmet for cn1"]
            ND -->|"source"| DC
            LV1 -->|"dest"| DC
            MM --> DC
            DC --> L10
            L10 --> N10
            E11 --> L11
            L11 --> N11
        end
    end
    NM ==>|"nvme-of pull (hostnqn DnHostNqn)"| ND
    N10 ==>|"ANA optimized"| W0
    N11 -->|"ANA non-optimized"| W1
    N00 -.->|"inaccessible"| W0
    N01 -.->|"inaccessible"| W1
```

*Fig. `080Migration` — mid-migration: the leg temporarily owns two sides.
Both export the same `SideToCnNqn`, so each CN sees one multipath namespace
with two paths; ANA moved IO onto the destination path, whose dm-clone
pulls from the source. The leg wrappers are untouched by the switch.*

Starting a migration resembles a failover; the leg temporarily owns two
sides.

**Phase 0 — the destination provisions first.** `CreateMigration` writes
the destination `Side` with `provisioned` false (Migrations), so the
destination DN runs only the Side provisioning protocol: allocate the runs,
build `DnSideName`, take the migration's run in the [D13] clone-metadata
area — its record alone, the run's head zeroed before the record is
persisted — and only then zero the prefix its group needs batch by batch,
as for any side of the group. No per-CN stacks, no metadata wrapper, no
`nvme connect`, no dm-clone. While the area has no free run for it, the
destination zeroes nothing, so the sp worker never flips it and the source
serves as if no migration had started; it takes the run once units come
free (Metadata units). Reason: where a record carries no `cutover_pending`
(Upgrade in lockstep) the source cuts its own paths as soon as the
destination is provisioned, so a destination that found no room only then
would leave the leg in the migration gap (Known limits) until room came;
with the flag such a destination would hold its migration at the cutover,
which waits for the metadata wrapper over that run (below), its zeroing
spent on a copy that cannot start. The run is taken at every `sp_level`,
as zeroing is (Side provisioning protocol). What the destination's rows
report meanwhile, and at which levels, is `dnagent.md` DN13.

For the **src** side, `migr_src_conf.dst_provisioned` false is normative
and means: **behave exactly as if `migr_src_conf` were absent** — keep
serving normally, no fence, no suspension, no migration-source export —
differing only in reporting the would-be `migr_src_info` rows as
`RES_STATUS_PROVISIONING` (`dnagent.md` DN12). The sp worker sends it true
only once the destination is provisioned and the cutover has started
(below). Without this gate the source would fence the primary's path at
migration start and the leg would have **no serving path for the whole
zeroing window and the wait for the cutover**.

**Connect first.** When the sp worker flips the destination side (sp
role), the next fan-out carries `side_conf.provisioned` true on the
destination, while both sides' confs still carry `cutover_pending` and the
source's `dst_provisioned` stays false. The destination runs dst steps 1
and 2 below and stops there: its per-CN exports on dm-error, all
inaccessible, and its metadata wrapper, with no connection to the source
and no dm-clone; once step 2 holds, its two migration rows read
`RES_STATUS_PROVISIONING` with the reason `RES_REASON_AWAITING_CUTOVER`
(Live-state reporting; `dnagent.md` DN13). Every cntlr connects to the
destination's export as to any provisioned side, a second path of the
leg's multipath namespace (`cnagent.md` CN10), and reports a path row for
each side of the leg (`cnagent.md` CN28). The source serves on.

**Host discards stop at the pool.** While a leg of a slice has two sides
the primary loads the slice's thin pool with the feature
`no_discard_passdown` (`cnagent.md` CN13): a host's discard still frees
the block in the pool and goes no further, so it never reaches the legs.
Reason: past the cutover a discard that reached the destination's
dm-clone would mark its region copied with no copy, while the pool
commits the block's removal only up to a second later; a primary that
died in that second would leave a new primary whose pool still maps the
block, read from the destination, which holds a reused extent's old
bytes there. A meta group's leg takes the feature too, though no host
discard reaches the metadata device: the rule stays one line.

**The cutover.** The sp worker starts the cutover once two reports hold:
the destination's migration rows wait for it with that reason, and the
primary's path row of the destination reads OK, a live controller to it,
in the primary's own reply, read from that reply alone, whose pool row of
the migration's slice also reads OK with a status line that keeps the
hosts' discards (`dnv-worker.md` RW18). One transaction clears the migration's `cutover_pending` and bumps
`SpRev`, after it checks that the pool's level is below
`SP_LEVEL_NO_MIGRATION` and checks again that the flag is set, the
destination provisioned and the reporting cntlr still the primary and not
disabled (`dnv-worker.md` MD6). The next fan-out
carries `migr_src_conf.dst_provisioned` true on the source and
`cutover_pending` false on both sides, and both roles run the sequences
below: the source its three steps, the destination steps 3 to 5. Only the
path of a primary that is not disabled counts, so after a failover the
cutover waits for the new primary's report; a disabled primary runs the
standby shape (`cnagent.md` CN9), so its path counts no more than a
standby's. Reason: only the primary holds arrays and thin pools, so
only it can block in the migration gap, and a gap that opens with the
primary already connected ends on the disk nodes alone, whatever the
primary is doing (Known limits); waiting for every cntlr would let one
broken standby hold up every migration; and without the destination's
reason a destination whose wrapper failed would still get the cutover and
leave the leg with no usable path for as long as that failure lasted. The
source links its migration source export to its nvmet port only after its
step 1 and the suspend that starts its step 2 (src side, below), so the
destination's connect of step 3 often comes too early, and the destination
tries it again within the same pass, for longer in the pass the cutover
brings (`dnagent.md` DN13).

At `SP_LEVEL_NO_MIGRATION` and above a cutover still pending waits until
the level comes back down, the source serving meanwhile: the destination
reports no migration rows there (`dnagent.md` DN11, DN18), and the
cutover's transaction refuses at those levels (`dnv-worker.md` MD6), as
the destination's last report of its wait can predate the level's raise.
A cutover that never comes leaves the source
serving, both sides' rows showing the wait and the record its
`cutover_pending`; an operator cancels the migration, and a finish is
refused until the cutover has started (Migrations). The cost is added
**migration-start latency** — the destination's zeroing pass (Side
provisioning protocol), on an area with no free run its wait for one, and
the primary's connect and its next report — before any data moves.
`CancelMigration` during the zeroing window cancels the zeroing goroutine
and waits for it before the dm devices are removed (Side provisioning
protocol).

**src side** (driven by its `SyncupSide` carrying `migr_src_conf`:
`migr_id`, `dst_side_id`, `dst_dn_id`, `dst_provisioned` true, which comes
only with the cutover):

1. Move every per-CN subsystem's namespace to inaccessible (all cntlrs).
2. Retire every per-CN dm-linear, in two phases ([D12]):
   a. **Suspend** it where it is, and hold it suspended for at least
      `SuspendSeconds`, the cutover grace window. Its namespace is already
      inaccessible from step 1, so the only IO this absorbs is what the
      old primary still had in flight.
   b. At the end of the window, **reload** it onto its dm-error device.
      Device-mapper releases a suspended device's deferred bios against
      whatever table is live at resume, and the reload installs dm-error
      *before* resuming, so the absorbed IO is failed here rather than
      replayed onto the side's data — which is what would otherwise let
      the source silently diverge from the destination after hydration
      had already copied the region.

   The window is a floor, not a schedule, and a bound as far as the
   reloads succeed: a device is never left suspended beyond it, including
   across an agent restart that finds it suspended, because a suspended dm
   target queues IO forever and wedges any block-device scanner that
   touches it. `dnagent.md` DN12 states the rules that keep the bound —
   how a restart, a teardown or export removal inside the window and a
   level with no export layer each end it, and that only a request ending
   the source role resumes a linear onto its pre-fence table — and
   `dnagent.md`, Known limits, where it does not hold.
3. Build `DnMigrSrcName` (a linear on the side device) and export it
   through `MigrSrcNqn`, its `allowed_hosts` the `DnHostNqn` of the cluster
   and `migr_src_conf.dst_dn_id` alone.

The steps keep these numbers, but the source runs them in another order:
step 3's build first — the linear, and the subsystem with its
`allowed_hosts` and its namespace — then step 1, the suspend of step 2,
and step 3's last act, the export's link to the node's nvmet port. The
kernel finds a subsystem for a connect only through its port's links, so
the link alone puts the export in the destination's reach, and the copy
starts only after the source has run its suspends: [D12]'s reason needs
that order, since no write may reach a region of the source's data after
the copy has read it. It is a gate, not only an order: the source links
the export only in a pass where every per-CN dm-linear of the side, a
leftover of a CN the request no longer names included, is proven fenced,
suspended or on its own dm-error; a pass with one that is not leaves the
export unlinked and names it, so the worker sends the syncup again
(`dnagent.md` DN12). The build goes
before step 1 so that none of its commands sits in the migration gap
(Known limits); a build that fails stops the source's converge before
step 1 (`dnagent.md` DN12).

**dst side** (its `SyncupSide` carries `migr_dst_conf`: `migr_id`,
`src_side_id`, `src_dn_id`, `src_nvme_tr_conf`, `block_size`,
`meta_blocks`, `dm_clone_conf`, `cutover_pending`). While
`cutover_pending` is set it runs steps 1 and 2 alone (above). The steps
are logical; the agent's converge builds bottom-up and reaches the same
end state (`dnagent.md` DN13):

1. Create the per-CN subsystems and namespaces with dm-error backing, all
   inaccessible.
2. Build the wrapper dm-linear `DnMigrMetaDmName` over the dm-clone
   metadata slot Phase 0 took in the [D13] clone-metadata area.
3. `nvme connect` to the `MigrSrcNqn` of the cluster,
   `migr_dst_conf.src_dn_id`, the sp and the `migr_id` at
   `migr_dst_conf.src_nvme_tr_conf`, with the host NQN `DnHostNqn` the
   source admits. A connect that fails is tried again within its pass;
   past that pass, a step that stops is tried again by the `SyncupSide`
   the side's verdict brings, which names what the stop left not as
   wanted while a converge would act on it (`dnagent.md` DN13, DN16).
4. Create the dm-clone `DnMigrFinalName`: metadata the step-2 wrapper,
   destination the local side device `DnSideName`, source the connected
   nvme device, region size `migr_dst_conf.block_size` (the SP's
   `block_size`), hydration knobs from `migr_dst_conf.dm_clone_conf`.
5. Reload the **primary** CN's dm-linear onto the dm-clone; set that
   subsystem optimized and every other CN's non-optimized. The destination
   exports the same NQN as the source side, so to each CN it is a second
   path of the leg's existing multipath namespace (Primary cntlr): each CN
   connected to it as a newly provisioned side in the fan-out of the
   provisioned flip, before the cutover (`cnagent.md` CN10), so the ANA
   change alone moves IO from the source path to the destination path —
   no dm reload happens on the CN side.

IO then flows host → primary cntlr → destination side, whose dm-clone pulls
missing regions from the source on demand and hydrates in the background.
The dm-clone metadata lives on disk, in the [D13] clone-metadata area, so a
DN reboot resumes hydration where it left off, as a clone's copy goes on
from the metadata on its clone meta group (Clone metadata durability). The
bitmap fast-path: the sp worker reads the leg's bitmap from the primary's
cn agent (`GetLegBm`, Bitmap reads), cuts it into pieces and pushes them
with `PushMigrBitmap` (Bitmap push protocol; `dnv-worker.md` BM7); the
destination agent persists each piece at `LocalMigrBmPath` and tries to
discard the never-written regions so that they are never copied
(Migrations, raid0 bitmap math). The read usually comes after the
primary's per-CN dm-linear maps the dm-clone, though the worker does not
wait for it; the pieces land either way, any dm-linear that maps the
dm-clone paused for each apply (Bitmap push protocol, The apply pauses the
writers).
A skipped region keeps what the destination's recycled extents held, which
the pool never reads, since no pool block maps there ([D15]) — provided
the bitmap is read late enough. **The worker reads the leg bitmap only once
the source takes no more writes**: the migration's `cutover_pending` is
clear, the destination's last report, at the desired revision, shows its
dm-clone, and the primary's last report shows a live path to the
destination (`dnv-worker.md` BM7). The destination builds its dm-clone
only over the source's export (dst steps 3 and 4), which the source links
only once every per-CN dm-linear of the side is fenced (src step 3's link,
after steps 1 and 2; `dnagent.md` DN12), and every block the pool maps afterwards is written
whole through the dm-clone ([D15]), so no skip can lose it. A write the
pool sent before the fence can still be in flight then, landed on this leg
while its block is not recorded yet, since dm-thin records a new block
only once the write has ended on every leg of the group, or still held
back by dm-thin while it zeroes or copies the new block, which the
kernel's in-flight count does not show: the cn agent's read first suspends
and resumes every thin device over the slice's pool that is not
suspended, which waits for every write the device took and so for their
records (`cnagent.md` CN27).
The read also needs a usable path to the leg, and from src step 1 on that
path is the destination's: the primary's cn agent reads the bitmap from a
thin metadata snapshot of the slice's pool (`cnagent.md` CN25, CN27), the
snapshot's reservation commits the pool, and dm-thin flushes the pool's
data device, this leg included, before the commit. Known limits says what
else the migration gap blocks on the primary, and why a read can still
block.
`FinishMigration` and `CancelMigration` are specified under Migrations.

### Repair

A repair (Repairs) replaces the bad leg of a running md-raid1 group by its
new leg. An operator creates one with the calls of Repairs that
`gateway.md`, Repairs and retired legs, carries out, and the sp worker's
leg repair creates its own, under a name with the reserved prefix (The
worker's repairs, below); the primary adds the new leg to the array once
the conditions below hold, and md copies the data onto it; the finish
puts the new leg in the bad leg's place and keeps the bad leg as a retired
leg (Retired legs), whose side holds the data as it was. The gateway reads
no report to move a stage, so the stage moves come from the sp worker,
which reads the primary's; and only the worker carries desired state to
the cntlrs, through its syncups, so it carries every repair to them, while
the gateway calls a cn agent only to read a size, a report or a bitmap
(`gateway.md`, Agent calls). The worker moves the stage of every repair
and runs the retire timer
(`dnv-worker.md`, Repairs), and it finishes, cancels and tries to abort
its own repairs (Automatic reactions; `dnv-worker.md` AR8). The operator
finishes, cancels and tries to abort an operator's repair, and also a
worker's repair, under the group's `operator_in_charge` flag or at a level
where reactions stop (The worker's repairs).

**The worker's repairs.** Only the sp worker can create a repair whose
name carries the reserved prefix: the gateway refuses the prefix in the
name `CreateRepair` takes (Common validation), and the model refuses such
a create at the levels where reactions stop and while the group's
`operator_in_charge` flag is set (Repairs). Such a repair
always takes a fresh new leg, and is created even while its group holds
`MaxRetiredLegPerGrp` retired legs; its finish on a group at that bound
gives back the group's oldest retired leg that does not carry `keep` in
the same transaction, and waits in STARTED while every one carries it
(Repairs, FinishRepair). The give-back happens only at that finish, so a
worker's repair that is aborted and cancelled costs the group no retired
copy. The operator drives a worker's repair with the gateway's calls, which
address a repair by a name that may carry the prefix, and takes a group
over from the worker with the group's flag, as Repairs says.

**Stages.** `CreateRepair` writes `REP_STAGE_CREATED`. The sp worker moves
a CREATED repair to `REP_STAGE_STARTED` once the current primary reports
that the new leg holds a place in the array, copying or in sync, and md
holds nothing on the bad leg, and to
`REP_STAGE_ABORTED` once the abort flag is set and the primary confirms
the abort. No stage follows those two: a finish ends a STARTED repair, a
cancel an ABORTED one, and a drain a repair at any stage (Deletes,
below). `FinishRepair` takes a STARTED repair, `CancelRepair` an
ABORTED one and `TryToAbortRepair` a CREATED one, and nothing else
(Repairs). Reason: a finish is harmless once the bad leg's data is kept,
so the earliest safe moment is the right one, and a repair never waits in
STARTED; a started copy has no way back; and an aborted repair is aborted.

**The abort protocol.** `TryToAbortRepair` sets `try_to_abort`, which
nothing clears, and bumps `SpRev`; the fan-out carries the flag to the
cntlrs, and the primary answers in its report, per repair, with one of two
verdicts: *started*, the new leg holds a place in the array and md holds
nothing on the bad leg, or *abort
confirmed*, the new leg is no member of it, which the primary reports
after it has removed a new leg md held without a place, or, while no
array of the group is there, once its own read of each new leg's md
superblock, on a leg that serves, finds none, since md writes one onto a
member at its add (`cnagent.md` CN12, The abort). The worker turns
*started* into STARTED whatever the flag says, and *abort confirmed* into
ABORTED. So the race has two orders, and both end well: when the primary
adds the new leg in the round the flag is set, its report says started,
the repair goes to STARTED with its flag set, and its finish follows: the
operator's, or the worker's for its own repair (`dnv-worker.md` AR8);
when the flag reaches the primary first, the primary never adds that
new leg and confirms the abort. Reason: the primary may add the leg in the
round the flag was set, so the flag alone cannot tell the worker which
side of the race it is on, and the verdict can. The stage move,
`SetRepairStage`, moves only a CREATED repair that still carries the
`rep_id` the verdict named, and to ABORTED only while the stored flag is
set, so a verdict moves only the repair it answers, and only once; it
takes no revision token, the worker converging on what etcd holds.

**What the primary does.** The md steps of a repair, their order, their
error paths and their reasons are `cnagent.md` CN12's (A group's repair);
the other parts rely on this much of them.

* Every cntlr connects, wraps and probes a repair's new leg at every stage,
  whether md holds it or not, as it does the group's legs, and the primary
  reports a leg row for it (Primary cntlr), so the sp worker judges a new
  leg as it judges a leg.
* For a CREATED repair whose flag is clear, the primary adds the new leg to
  the running array under the conditions of `cnagent.md` CN12, and its add
  fails the bad leg only in a pass where the new leg can follow at once; a
  bad leg that is dead it fails earlier and keeps in the array, as any
  `leg_list` member (`cnagent.md` CN12, The early fail). It never fails a
  bad leg that still serves with an `OK` leg row, save one whose member
  carries md bad-block ranges while another `leg_list` member md holds in
  sync carries none (`cnagent.md` CN12, The md check); any other such
  repair waits in CREATED (Known limits).
* While the repair is CREATED or STARTED, no add and no put-back takes the
  bad leg back into the array. An assembly can still take it in; md then
  lets go of it only through the add, in the pass that adds the new leg,
  or, once the repair has started in md, through the primary's removal of
  a bad leg that md holds without a place (`cnagent.md` CN12).
* An assembly takes the available `leg_list` legs and the available new
  legs of a CREATED or STARTED repair that carry a superblock, and a fresh
  array is created, over the `leg_list` legs alone, only when none of
  either carries one ("Make sure all groups are available"; `cnagent.md`
  CN12). A forced start is the one other way an array starts (Forced
  start, below).
* The add of a repair's new leg taken from a retired leg compares the
  leg's md superblock with that of the member md holds in sync, both read
  by the agent itself, and refuses two kinds of leg, at every stage and in
  every pass: a leg of another identity, unless the repair carries the
  operator's force (`Repair.force`); and a leg of the same identity whose
  events count is above, force or not: the leg is not added and the bad leg stays where it is
  (`cnagent.md` CN12). Reason: a leg of another identity is of an older
  history, as a leg that left the array before a forced start from an
  older copy is, and a leg whose count is above holds newer data than the
  array; either can hold data the array lacks, and a retired leg keeps its
  data so that a take-back can use it, so the add refuses the leg rather
  than have md copy the array over it with no error. The add of a leg of
  the group's `leg_list` that the array lacks makes the same identity check
  against the running array: a leg of another identity is not added, unless
  it is a bad leg of the group's repair and that repair carries the force,
  and the primary reports the refusal beside the group's reading, which the
  sp worker logs (`dnv-worker.md` AR14). Reason: the move of a repair to
  ABORTED ends the open repair with its bad leg still in the `leg_list`, and
  after a forced start from another leg that leg keeps the old identity and
  can hold the newest data. The members a forced start zeroes include a
  repair's new leg taken from a retired leg, so the forced start, unlike the
  add, loses what such a leg held (Known limits).
* The move of a repair to ABORTED sets the recopy mark
  (`Leg.recopy_revision`, Migrations, The forced cancel) on each of its
  bad legs that the primary's confirming report does not hold in sync,
  when md may have held a new leg of it: a new leg whose side is
  provisioned, fresh or taken back, with or without its partial mark
  (`dnv-worker.md` AR11). The primary then adds such a bad leg, once it serves again and
  its repair is no longer open, fresh, its md superblock zeroed, so md
  copies it whole, and never by a plain add; a marked leg of another
  identity than the running array's is neither zeroed nor added, as the
  identity check above refuses it (`cnagent.md` CN12, The recopy).
  Reason: md copied onto the new leg while the bad leg was away and
  cleared, behind its copy, its record of the regions written meanwhile,
  so a plain add would take the bad leg back by a short copy of what that
  record still names and leave it holding old bytes where the copy had
  passed, which md then serves. An abort with no running array, one whose
  new leg md cannot have held (its side not yet provisioned), and a bad
  leg md holds in sync mark nothing: md
  copied nothing, and a whole copy would leave the group on one copy for
  as long as it ran.
* A step of a repair that fails is re-driven by the primary's read-only
  verdict, which names the member a converge would add or remove for the
  repair, so the sp worker sends the syncup again (`cnagent.md` CN30).

**What the primary reports.** Beside its rows (Live-state reporting) the
primary reports its verdict on each repair, *started* or *abort confirmed*
(The abort protocol, above), keyed by `rep_id`, and, for a repair whose
new leg it refuses to add (What the primary does), the refusal, a text for
people that is empty when there is none: the sp worker logs it on a
CREATED repair and moves no stage on it (`dnv-worker.md` AR11). The refusal
is no row and sets no row to error. Reason: an error row would set the cntlr's
health epoch and fail the primary over for a refusal the next primary repeats;
the operator
aborts and cancels the repair instead (Known limits). A verdict comes only
from a running array whose group row reads `OK`, save the abort confirmed
while no array of the group is there from the new legs' superblock reads
(The abort protocol, above); which group gives which verdict, and when, is
`cnagent.md` CN28's. Reason: that a new leg is no member of an array that
does not run proves nothing about whether md wrote to it, while a new leg
with no md superblock holds nothing md kept; and no record keeps the revision at which a repair was
created or its flag was set, so the report's revision cannot tie a verdict
to one repair: the `rep_id` key ties it to one record across a finish or a
cancel and a new create under the same name, and *abort confirmed*
answers the flag in the cntlr's own request, which ties it to the flag.
From the same arrays the primary reports, per group, whether the array is
whole, which legs md holds in sync and the forced-start mark it acted on
(`cnagent.md` CN28). Reason: the group row's text says degraded and how
far a copy has come, but that text is for people and the suites, and the
worker reads fields: the retire timer the first (`dnv-worker.md` AR12),
the healthy-leg test and the forced-start clear the second
(`dnv-worker.md` AR8, AR13), and the forced-start clear the third as well
(Forced start).

**What the sp worker does.** Its leg repair creates the worker's repairs
and finishes, cancels and tries to abort them, each step a reaction
(Automatic reactions; `dnv-worker.md` AR8). For every repair of a pool the
worker carries the record in every cntlr's request (`name_to_repair`) and
keeps the new legs' devices among what the cntlrs keep; drives the new leg's
side as a side of the pool, with its own side request, its zeroing and its
provisioned flip (Side provisioning protocol); drives every retired side
as well, provisioned, with nothing to zero and with its
exports to the pool's current cntlrs, none of which connects it; keeps the
new leg's health epoch from the primary's leg rows, and the epochs of the
new leg's side and of a retired side from their own rounds, in the
`Repair` and the `RetiredLeg`; and moves the stage from the current
primary's latest report (`dnv-worker.md` RW14 to RW18 and HL2 for the
fan-out and the health epochs, AR11 for the stage moves). Reason for the
retired sides: a disk node's sweep removes what its wanted set lacks, so a
side nobody names is a leftover, and exports kept current make a reuse
instant. Where the stage moves and the retire timer sit in the worker's
pass, at which levels they run, and that neither is a reaction or the
pass's one action, are `dnv-worker.md` AR2, AR3, AR11 and AR12's, and the
same of the forced-start clear (Forced start, below) is AR13's. The
monitor of a side or a leg writes to the record that owns the side and
starts afresh when the side moves to another record, at a finish, a cancel
or the reuse of a retired leg; the coordinator's own verdicts on new legs,
on their sides and on retired sides survive each pass as those on legs and
sides do (`dnv-worker.md` AR10). The sides-first hold waits for a new
leg's side, which every cntlr connects, and never for a retired side,
which no cntlr connects (sp role). A deleting clone's repair is left out
of the fan-out, the flip and the stage moves skip it and the retire timer keeps that
group's retired legs, while the sides of that group's new leg and retired
legs keep their side requests until the clone drain's final transaction
gives them back, as its legs' sides do (`dnv-worker.md` CLD5).

**Finish.** `FinishRepair` puts the new leg in the bad leg's place in
`leg_list`, with its `leg_idx`, and makes the bad leg a retired leg with
its side as it is and the time of the finish; the repair's record goes and
the group's `rep_name` is cleared (Repairs). The bad leg's side stays on
its DN. Reason: the bad leg's data is kept, so the finish loses nothing,
even while md still copies onto the new leg. The finish of a worker's
repair whose group is at the retired-leg bound first gives back the
group's oldest retired leg that is not kept, so the group keeps its newer
retired legs and its kept ones,
whole copies or not (Repairs, FinishRepair; Known limits). A retired leg
that left the array that runs has
an md event count behind that array's, since at the least its own failure
or removal moves the count, and the array's superblocks record it as
failed or without a place; an assembly takes a member's role from the
freshest superblock when the member's count is behind (`cnagent.md` CN12),
so one that is handed such a leg never takes it as in sync. This holds for
a leg a finish retires and for one a cancel gives back alike. A forced
start ends that chain: a leg that left the array before it can hold newer
data and a higher count than the array it starts. The forced start gives
the array a new identity (Forced start, below), so such a leg is no member
of the new array at all: the primary refuses its add (What the primary
does), and an assembly hands mdadm the members of one identity and leaves
it out (`cnagent.md` CN12).

**Cancel.** `CancelRepair` gives a fresh new leg's side back to its DN and
puts a new leg taken from a retired leg back as that retired leg, with its
old time (Repairs). Reason: a cancel must never destroy the kept copy. A
retired leg that the primary added to md before the abort flag reached it,
and that md then held without a place, comes back with the array's
superblock and maybe part of a copy on it, and one a forced start that
named another member zeroed before the abort flag reached the primary comes
back with no superblock, so neither is the copy it was when it left the
array (Known limits).

**Reuse.** An operator's repair may take a retired leg of its own group as
its new leg; a worker's repair always takes a fresh one (Repairs). The
primary adds a taken-back leg as a fresh member, so md copies it whole:
md's write-intent bitmap can lack regions written while the leg was away,
since md clears it behind a copy onto another new leg (`cnagent.md` CN12,
the take-back check).
A leg that left the array before a forced start is of the array's old
history, of another identity: the primary refuses its add unless the repair
carries the operator's force, and with it md copies the leg whole (What the
primary does).

**Forced start.** The operator chooses the leg with `InspectGroup`, which
shows what the primary reads from each member and, from a named leg, what
the start would do (Repairs). `ForceStartGroup` writes the group's
forced-start mark,
the leg it names, the kinds of refusal the operator passes and the `SpRev`
revision its write committed, in the group's record, so the fan-out hands it to every cntlr; a new primary after
a failover or a cntlr replacement acts on it as it finds its own node, which
holds no array of the group until that primary builds one (Known limits). A
primary acts on a mark only from a request that counts as delivered
(`cnagent.md` CN8). It acts on no mark from any other request, such as the
copy the startup reconcile loaded, and its agent's read names such a mark,
so the worker sends the `SyncupCntlr` again (`cnagent.md` CN12, CN30). Reason: the
stored copy, or a held request older than one the agent refused for a
failed save (`dnagent.md` SH5), can carry a mark the worker has cleared,
or the operator withdrawn, since: the request that clears it did not
reach the agent or was the one refused; a start from that
mark's leg, stale by then, would zero the member with the newest data.
The same write keeps the group's other copies: it sets `keep` on every
retired leg the group lists, on each new leg the group's repair took back
from a retired leg, which that repair's cancel then gives back kept, and
`keep_bad_legs` on the repair while it is open, whose finish then retires
its bad legs with `keep` and whose cancel leaves `keep` on each of them
(Retired legs). Reason: after
a start from another leg, each of them can hold newer data than the
restored array, which only the operator can judge, so neither the retire
timer nor the give-back at the bound takes one; the operator clears the
flag with `UpdateRetiredLegKeep` or deletes the leg once it has judged.
While the mark stands and
no array of the group runs, the primary starts the array from the named leg
alone: it stops a group array that does not run, reads the md superblock of
the named leg and of every other member the forced start keeps, the open
repair's bad leg only when it serves, zeroes the superblock of each of
those others but the bad leg and reads it back, assembles the array from the named leg with mdadm's run
and force flags, giving it a new identity, and its member reconciliation
then adds the zeroed members as fresh members, which md copies whole. When
the named leg carries a bad-block list, or mdadm wrote the new identity but
could not start the leg, the primary starts it once more with the leg's
bad-block list dropped, keeping the identity the first run wrote, so the
array never starts under its old identity, and serves no IO errors over
regions the leg holds unless the stop between the two runs fails
(`cnagent.md`, Known limits). A named leg that is not available, whose read does
not answer or that is not a full member of the old array, or another
member that is not available or whose read does not answer, the open
repair's bad leg excepted, is the group's error for the pass, before
anything is zeroed, and ends its checks. Three refusals do not end them:
a named leg that carries a bad-block list, which the start drops; a named
leg that is a new leg of the open repair and carries a bad-block list,
which can name regions md never copied onto it; and each other member that
is a full member of the named leg's identity with a higher change count,
which holds newer data, the open repair's bad leg among them while it
serves, which the start never zeroes and leaves out of the array. The
checks go on past each, and once every other check
holds, those the mark does not pass are the group's error, before
anything is zeroed: the row names their kinds first and then each, as far
as the row text cap allows, and the agent's record of the refused start
names each whole (`cnagent.md` CN12); a zero that the read back does not
prove is the group's error before the assembly. A mark passes a refusal
only when its overrides name the refusal's kind
(`ForcedStart.override_list`): `BAD_BLOCKS` the list, `COPY_TARGET` the
open repair's new leg with a list, which so needs both, `OLDER_LEG` the
older members, and `PARTIAL` a mark naming a taken-back leg with the
partial mark (`ForceStartGroup`), each the operator's choice. A mark an older gateway
wrote with its force (`ForcedStart.force`) passes every kind, since marks
stay in etcd across a lockstep upgrade (Upgrade in lockstep); no build
writes the force. Reason for naming each: an override given for
one refusal passes no other, so passing a bad-block list never also
passes a member with newer data. Reason for going on: the start's record
and the dry run name every refusal at once, and its row their kinds, so
the operator names each override knowing all of them. Reason for the
list's refusal: with the list dropped, md serves the regions it lists from
what the named leg holds there, which on a half-copied leg md marked in
sync are regions it never copied (Known limits), and only the operator can
tell that leg from the one that kept the data. Reason: mdadm answers a
read of a member that fails as it answers a member with no superblock, so
only the agent's own read tells them apart, and a zero mdadm answered with
success can have written nothing. An array that runs the primary never
stops: the mark waits. The steps, their order and their error rows are
`cnagent.md` CN12's.
The members the forced start keeps are the group's `leg_list` legs and the
new legs of its open repair, except the new legs of a CREATED repair whose
abort flag is set, which the abort takes out of the group; such a new leg
is kept when the mark names it (`cnagent.md` CN12). No forced start from
another leg zeroes such a new leg, and a mark may name it, since after a
forced start from it that zeroed the other members and did not start the
array it can be the group's one full member. A STARTED repair's new leg
is kept whatever the flag says. Reason: no abort takes a STARTED repair
back, and its finish makes that leg a `leg_list` leg, so one left as it is
would keep the superblock of the array's old identity beside the named
leg's new one: the identity check would refuse its add, and the next
assembly would find two identities among the legs that decide it and
leave the group down (`cnagent.md` CN12), though a half-copied leg holds
no data newer than the array. The open repair's
bad leg is the one the repair replaces, so no forced start that names another
leg waits for it, and none zeroes it. The mark may name it while the repair is
CREATED, but not once the repair is STARTED, and the primary refuses, as
the group's error, a mark written before that stage move that names it.
Reason: a STARTED repair's bad leg left the array before md began copying
onto the new leg, so it is older than the array, and the finish, which the
drive step makes of a worker's repair at its next pass where reactions run
(`dnv-worker.md` AR8), retires it, so an array started from it alone would
be left with no full member the group keeps. Reasons: the assembly is
handed the named leg alone, so the array starts from that leg's data
whatever the others hold; the zero makes each later add of another member a
fresh add, which md copies whole from the array, so none comes back in sync
with data of its own, and it keeps a member the pass zeroed but has not
added yet out of a later assembly's candidates, where its superblock of the
old identity beside the named leg's new one would put two identities among
the legs that decide the assembly and leave the group down (`cnagent.md`
CN12, case 2), at the price
of a full copy of each, which a
half-copied leg needed anyway; zeroing before the assembly keeps every
pass whole, since a member zeroed in a pass that then ends comes back blank
and is added fresh; and the new identity
keeps md from taking a leg of the old history back from the bitmap as in
sync while it holds other data. The primary keeps in memory the mark
whose forced start it ran, the acted mark, but not one whose start kept
the named leg's bad-block list because the stop between its two runs
failed, and reports it in the group's reading while its request carries
that mark
(`cnagent.md` CN28). The sp worker clears the mark once the current
primary's report, of an observation made at the mark's revision or later,
reads the group's row `OK`, names the mark as the acted mark, and holds a
leg md holds in sync whose own row in that report reads `OK`, the named
leg or another, at every `sp_level` (`dnv-worker.md` AR13), and its clear
raises `SpRev`, so every cntlr is handed the group without the mark.
Reasons: a mark that stayed would start the array again from the named leg
at the group's next fault, from a leg that may be stale by then; only the
primary knows whether its forced start ran, since md moves a broken array
between states while it retries a copy and a report from that window looks
like a running array, so a mark the primary never acted on stays until the
operator withdraws it or the array stops (Known limits); an array that runs on a member md
holds in sync on a leg that serves needs no more, whether or not the named
leg died after the start; the leg's own row must read `OK`, the
named leg's too, since md keeps a dead member in sync while it retries a
copy whose only source died, and the named leg is that member when the
mark is written while it is dead (`cnagent.md`, Known limits); the revision keeps a
report of an observation before the write from clearing it; and the
operator uses the forced start at the
levels where reactions stop, where no failover runs while the group is
down. `FinishRepair` clears a mark that names the bad leg it retires, and
`TryToAbortRepair` is refused while the mark names the repair's new leg,
so that an abort never ends a forced start the operator asked for
(Repairs). A forced start loses whatever
only the other members held: it is the operator's call for an array md will
not start by itself, as when the leg with the latest data died while md
copied onto a repair's new leg, a mark written while that leg is still dead
starting the array from it once it is back (`cnagent.md`, Known limits); and when that leg
is gone for good, a repair that takes a retired leg back gives the mark a
leg with an older full copy to start from, which restores that group alone
and not the pool (Known limits).

**The retire timer.** The sp worker deletes a retired leg
(`DeleteRetiredLeg`) that carries no `keep` once it has aged on a whole,
healthy group that has no repair, so a group waiting for its legs keeps
its retired legs (`dnv-worker.md` AR12).

**Repairs and migrations.** A repair's bad leg has one side, and
`CreateMigration` refuses it, as `CreateRepair` refuses a bad leg with two
sides; a new leg is no leg of the group before its finish, and a retired
leg is none at all, so no migration moves either (Migrations). Reason: a
migration and a repair would change one leg at once, the migration its
side and the repair its place in the group.

**Deletes.** The sp drain deletes a pool's repairs and then its retired
legs, both before its slices, giving back the side of every new leg, a
reused one included since the pool is going away, and every retired side:
a side goes back by its group's `ext_cnt`, which is gone once the group is
(`dnv-worker.md` SPD15). The clone drain's final transaction deletes a
clone meta group's repair and retired legs with the group (`dnv-worker.md`
CLD9).

### The md check

A cluster's `md_check_conf.interval_days` (Common validation) sets how
often each group of an md-raid1 SP's slices gets md's own check: the sp
worker keeps each group's schedule in its record (`Group.md_check`) and asks
the primary for one check at a time per SP, which the schedule's write
itself holds to (`dnv-worker.md` AR16, MD6); the
primary starts md's check, md runs it at md's own speed settings, and the
primary reports the request done once md ran the check to its end, and
starts again a check md stopped (`cnagent.md` CN12, The md check); the
worker then ends the request and sets the group's next time, as it does
for a request that has stood `MdCheckRequestBound`; the schedule runs only
where reactions run (`dnv-worker.md` AR16). The schedule is the one starter
of md's check on a node set as the design asks: a controller node masks the
system's md check timers (Components: invocation reference). md's check rewrites from
another member a sector one member cannot read: a rewrite that lands heals the sector, and one that fails records a
bad-block range on the member, which the primary's reading of the group
counts, so leg repair replaces that leg from a leg clean of such ranges;
the leg's row stays as its probe reads it, so no health rule sees the
ranges, and the leg remains a copy source of another leg's repair
(`dnv-worker.md` AR8). Reason: md fails a
failfast member on a read error and puts nothing back over the bad sector
(`cnagent.md`, Known limits), so without a check a bad region is found only
when a read meets it, possibly once the other copy is gone. A zero turns
the check off; a cluster created by a build before the check reads zero.
Clone meta groups are not checked. A slow leg reads healthy: nothing
measures a leg's speed.

### Transfer + clone = cross-SP live migration

A clone's source can be *any* NVMe-oF namespace; when the source is a dnv
transfer, the pair performs live migration of a volume between SPs, even
across clusters (figs `090Clone` and `100Transfer`, Clones and Transfers).
Setup for moving a subsystem and namespace from sp1 to sp2:

* sp2 gets an identical subsystem (the same NQN, `CreateSubsystem` with
  `share_nqn`, which refuses while a CN holds a cntlr of both SPs, and the
  same allowed hosts, granted only once the sp2 namespace is suspended, the
  third bullet, and before `CreateTransfer`) and namespace (the same
  `ns_idx`, and the same nguid and uuid, passed to `CreateNamespace`,
  Subsystems, namespaces) on a **fresh, empty** thin device [D3], so hosts
  aggregate sp1's and sp2's exports into one multipath device. The
  transfer's own `allowed_hosts` name the sp2 cntlrs alone, so only the
  identical subsystem gives the hosts a path to sp2: within one etcd the
  cdc lists it to them (`cdc.md` DS1), and across separate etcd
  installations the hosts need a discovery connection to the other
  cluster's cdc, or a connect by address.
* The cntlrs of sp1 and sp2 must use disjoint `cntlid_slot`s: two SPs
  of `MaxCntlrCntPerSp` cntlrs each fill exactly the `CnCntlidSlotCnt`
  slots (cntlid slots). If they do not, rotate a cntlr: `CreateCntlr`
  first, with a slot of its SP's list that neither SP uses, which
  `UpdateStoragePoolCntlidSlotList` adds to the list first when the list
  holds none, and a `cn_selector` that black-lists the other SP's CNs
  (the CN rule below); then, once it is built, `UpdateCntlrEnabled` to
  disabled on the old cntlr, and `DeleteCntlr` once another cntlr holds
  the primary role, so that the SP keeps its cntlr count and a cntlr that
  can take the role back until the new one serves (`operations.md`,
  Replace a cntlr by hand). An SP below `MaxCntlrCntPerSp` cntlrs always
  finds such a slot, as the two SPs' cntlrs then use fewer than
  `CnCntlidSlotCnt` slots, but not always a CN: the new cntlr needs an
  eligible CN that holds no cntlr of either SP (Finding CN candidates; the
  CN rule below). An SP at `MaxCntlrCntPerSp` cntlrs, where `CreateCntlr`
  refuses one more, deletes first, and so does an SP whose slot rotation
  finds no eligible CN, unless a CN is added first: the delete takes the
  SP off the old cntlr's CN and gives that CN the footprint back, which
  makes the CN eligible only when it holds no cntlr of the other SP (the
  CN rule below). Deleting first needs another enabled cntlr to hold the
  primary role, and the SP keeps one cntlr fewer meanwhile. Its new cntlr
  then takes a slot neither SP uses. Likewise the two SPs' cntlrs must not
  share CNs; rotate the same way if they do, the new cntlr taking the old
  one's own slot when the two SPs' cntlrs fill every slot, since both SPs
  then hold `MaxCntlrCntPerSp` cntlrs and the rotation deletes first; add
  a CN first when none is eligible, since the old cntlr's CN holds a cntlr
  of the other SP and so stays black-listed after a delete. Once both SPs
  hold the NQN, CreateCntlr and the worker's cntlr replacement keep a cntlr
  of either off the other's CNs (Finding CN candidates), and a CN that
  still holds a cntlr of both changes neither's subsystem: the cntlr that
  built it keeps it as built, and the other builds nothing and reads an
  error, so the worker moves it off the node (`cnagent.md` CN16, A shared
  NQN).
* Ensure `Namespace.suspended` false on sp1 and true on sp2 (create the
  sp2 namespace with `CreateNamespace` and `suspended` true, or
  `UpdateNamespaceSuspended` on an existing one).
* Collect the sp2 cntlrs' CN ids into a `CnHostNqn` list.
* `CreateTransfer` on sp1 (`ori_nqn` and `ori_ns_idx`, `allowed_hosts`
  that list, `auto_suspend` true). The sp1 primary then (1) moves the
  origin namespace to inaccessible, (2) parks its `CnNsDevName`, (3)
  creates `CnXferFinalName` on the raid0, and (4) exports it through
  `XferNqn` per the `Transfer`.
* `CreateClone` on sp2 (`src_tr_conf` the sp1 cntlr endpoints,
  `src_nqn` the transfer's `XferNqn`, `src_ns_idx` the `ori_ns_idx`, the
  source geometry `src_slice_cnt`, `src_stripe_size` and `src_block_size`
  the slice count, raid0 stripe and pool block size of sp1,
  `dst_td_name`, `auto_resume` true). `CreateClone` refuses a clone
  whose dm-clone would report an optimal IO size over the stripe's
  product bound (Clones), judged from the source geometry the request
  names and sp2's stored one, so the operator checks before
  `CreateTransfer` that the two pools' geometries stack within that
  bound: a refusal after it leaves sp1's origin namespace parked, with no
  path optimized, until `DeleteTransfer` with `force` true on sp1. The
  clone's clone meta group is
  allocated with it on sp2's DNs (Clones), and the sp2 primary builds the
  clone only once every side of that group is provisioned (Side
  provisioning protocol): it assembles the group, connects to the
  targets, creates the dm-clone `CnCloneFinalName` with the group's device
  as its metadata, puts the sp2 namespace's `CnNsDevName` on that
  dm-clone once it serves, its hydration enabled and its metadata
  read-write (`cnagent.md` CN16) — the parked ns-dev is live and nothing
  is dm-suspended, so there is no resume step (Namespace suspend
  semantics) — and moves that namespace optimized (`cnagent.md` CN18).
  Hosts move to sp2's paths with no change on their side; from the
  transfer's park of the origin namespace until then, the zeroing of the
  group's sides included, no path is optimized and their IO queues.
* Optional bitmap fast-path: per sp1 slice, `GetThinDeviceBitmap`
  (paged) → `AppendCloneBitmap` with that slice as `src_slice_idx` on sp2
  → the worker's `PushCloneBitmap` (Bitmap push protocol) → the sp2
  primary persists each chunk at `LocalCloneBmPath` and discards
  (raid0 bitmap math); the gateway answers each page only once sp1's
  primary reports the origin parked, so no page is read while the source
  takes writes through a namespace (Bitmap reads; Clones; [D3], [D7]). A
  chunk takes effect whenever
  it arrives: once the ns-devs map the dm-clone, they are paused for each
  apply (Bitmap push protocol, The apply pauses the writers). An append
  after the copy is whole may find the clone `deleting` or gone
  (Clones); the copy needs no chunk then.
* When hydration completes, the sp2 worker latches the clone by itself
  (Clones): the sp2 namespace's `suspended` goes false and, from the
  latch's fan-out on, the namespace is backed by the local raid0; once the
  drain ends `GetClone` answers `NOT_FOUND`. The operator runs `DeleteTransfer` with `force`
  false on sp1 (it retires the source: `suspended` true); a `DeleteClone`
  on sp2 without `force` starts the same latch at once and answers
  `NOT_FOUND` once the drain is done. `CreateTransfer` refuses the sp2
  namespace while the clone's record lives (Transfers), so moving the
  volume on to a third SP waits for `GetClone` to answer `NOT_FOUND`. To
  abort instead: **first retire the sp2 namespace** with
  `DeleteNamespace` — not merely suspend it, because `DeleteClone`
  unconditionally sets `suspended` false on the destination td's
  namespaces (Clones), which would resume it optimized over the partial
  copy and hand the host a second, divergent path, and so does the
  worker's latch should the copy become whole meanwhile; then `DeleteClone` with
  `force` true on sp2 and `DeleteTransfer` with `force` true on sp1.
  sp1 resumes serving; the sp2 td and its partial bytes remain until
  deleted, and `DeleteClone` only latches (Clones), so deleting that td
  means polling `GetClone` to `NOT_FOUND` first: the destination-td guard
  walks `clone_name_list`, which the drain shrinks in its last transaction
  (`dnv-worker.md` CLD9). **Aborting after hosts flip to sp2 discards
  every write served through sp2**: with `auto_resume` the sp2 namespace
  became the serving path at `CreateClone`, its writes live only on the
  abandoned sp2 td, and sp1 resumes from its retained copy, which
  stopped receiving writes at `CreateTransfer` with `auto_suspend` — so an
  abort is lossless only while nothing has written through sp2.

### raid0 bitmap math

Definitions for one raid0 device: `slice_cnt` underlying devices, a chunk
size of `stripe_size`, and per-underlying-device write bitmaps whose bit
granularity is `block_size`. Constraints, which `CreateClone` validates
(Clones) and which the geometry of every SP created under the geometry
rules of Common validation meets too (Storage pools), so that any such SP
can be a clone source: `slice_cnt` from one to `MaxSliceCntPerSp`;
`stripe_size` a whole multiple of `MinDmRaid0StripeSize`, at most
`MaxDmRaid0StripeSize`; `block_size` a whole multiple of
`MinDmPoolDataBlockSize`, at most `MaxDmPoolDataBlockSize`; and
`block_size` a whole multiple of `stripe_size`. The address mapping of a
logical byte offset *off*:

```
chunk          c = off div stripe_size
slice            = c mod slice_cnt
slice offset     = (c div slice_cnt) × stripe_size + (off mod stripe_size)
```

**Skip-bitmap function.** Given a source geometry A (its `slice_cnt`,
`stripe_size`, `block_size` and per-slice bitmaps, *written = 1*) and the
region size of a dm-clone: the output is a bitmap of one bit per region of
the dm-clone, where bit *r* is 1 iff region *r* need **not** be copied, iff
not *writtenA(r)*: *writtenA(r)* ORs the covered source bitmap bits after
mapping region *r*'s byte range through A's address mapping. The **agents**
applying a clone's `CloneBitmap`s and a migration's pieces (Bitmap push
protocol)
use it with the dm-clone region as the region size — the destination
`block_size`, which may exceed A's stripe size; a region then spans
several source slices and *writtenA* simply ORs across all of them. They
discard region *r* iff not *writtenA(r)*. For a migration they first
shift by the leg's `meta_blocks` (Migrations). The agent carries this out
as `dnagent.md` SH22 and `cnagent.md` CN22 say.

**Wire and local conventions.** Every bitmap of the `Gateway` service, of
etcd and of the agents' bitmap calls — `GetThinDeviceBitmap`,
`AppendCloneBitmap`, the stored `CloneBitmap`, `Get*Bm` and
`Push*Bitmap` — is **1 = unwritten, skippable**; thin-pool metadata and the formula above
use **written = 1**. A bitmap is inverted exactly once, at the
boundary. Bit addressing is **LSB-first within each byte** in **both**
conventions — bit *i* is bit *i* mod 8 of byte *i* div 8 — and the trailing
pad bits of the last byte are zero (Bitmap reads). Only the **meaning** of a
set bit is inverted at the boundary, never the bit order.

### Clone metadata durability

A clone's progress is its dm-clone's metadata, which records the regions
copied, and that metadata is on the clone's clone meta group (Terminology
and object model), a group of the pool on DNs, never on the CN ([D14]).
The group's legs are sides on DNs, so a failover, a cntlr replacement, a
CN reboot, a lost CN and an agent restart all leave the metadata in place.
Whenever a primary builds a clone — a new primary, the primary after a
reboot, or one whose dm-clone the level or a sweep removed —
it connects the group's legs and assembles the group as it does a slice's
group ("Make sure all groups are available"), then creates the dm-clone
over the group's device with hydration off. dm-clone loads the metadata
the group holds, so the copy goes on from where it was; over a fresh
group it finds the first data block zeroed (Side provisioning protocol)
and formats new metadata. The agent then applies the source chunks it
holds (Bitmap push protocol), enables hydration, and puts the destination
td's ns-devs onto the dm-clone. The order of those steps, what each keeps,
and the rows are `cnagent.md` CN18; below `SP_LEVEL_NO_CLONE` the agent
puts a td's ns-devs onto its dm-clone, and their namespaces in the
optimized group, only while the dm-clone serves — its status shows
hydration enabled and its metadata read-write (`cnagent.md` CN16); at
`SP_LEVEL_NO_CLONE` the group stays assembled while the dm-clone goes, and
a destination namespace that is not effectively suspended, an
`auto_resume` clone's included, stays optimized over the dm-error
(`cnagent.md` CN16, CN19). Hosts wait through a build, their IO queued on
the inaccessible path, as at a promotion that outruns the sides' ANA
flips (Failover), except through a build in the first pass after the
level is lowered below `SP_LEVEL_NO_CLONE`: such a namespace stays
optimized over the dm-error, and its hosts get IO errors until that
build moves its ns-dev onto the dm-clone, or, when the build does not
finish, until the end of that pass, which moves the namespace
inaccessible (`cnagent.md` CN16, CN19).

**A group that cannot be assembled stops the clone.** The primary creates no
dm-clone over a group whose row of the pass does not read `OK` (a degraded
running array's row reads `OK`; `cnagent.md` CN18 says when the row of a
running array does not): the group's row says what is wrong, the clone's
dm-clone row reads `RES_STATUS_MISSING` while no dm-clone of the clone is
up, naming the group once the source is ready (`cnagent.md` CN18), and,
while no dm-clone of the clone serves, the destination td's namespaces stay
parked and inaccessible, their hosts' IO queued, until a converge finds the
group's row `OK` again — for a group no cntlr can assemble from the legs it
has, not before a leg of its `leg_list` comes back, unless the new leg of
its open repair is whole and md recorded the other legs as failed (Repair;
Known limits); the operator may delete the clone with `force` (Clones). A
dm-clone an earlier pass built is left as it is, and one that serves goes on
serving its namespaces over a group whose row is not `OK` (`cnagent.md`
CN16, CN18). Reason: a dm-clone created over a device that is not the
group's assembled array would format new metadata there and copy the source
again over what the hosts wrote, a silent loss, while a stop with the source
intact loses nothing. For the same reason leg repair creates no repair for
a clone meta group unless another leg of its `leg_list` has no health epoch
and the primary's latest report holds it in sync, nor for one whose array
does not run (`dnv-worker.md` AR8): where the one leg left is one mdadm
will not start alone, the dead leg stays in the `leg_list`, so the group can
be assembled again once it comes back, and the clone waits stopped
meanwhile (Known limits). A repair created in one of two windows can still
leave the group down until its legs return in a way md accepts or an
operator force-starts it (Repair, Forced start): when the leg that stays
has just died and neither its health epoch, nor the group's row, nor the
legs md holds in sync show it yet, or when the report that holds a leg in
sync predates a copy onto that leg (`dnv-worker.md`, Known limits: "The
gate can read a row that is about to turn" and "The in-sync half of the
healthy-leg test reads md, which learns of a death late"). A
dm-clone leaves read-write mode when an operation on its metadata device
fails; in read-only or failed metadata mode
it reads `RES_STATUS_ERROR` and serves no namespace, and nothing the agent
does takes it back (`cnagent.md` CN18): the error moves the primary role at
its threshold, and the new primary assembles the group and creates a
dm-clone of its own over it (`cnagent.md`, Known limits).

**The durability rests on mdadm's degraded-assembly gate.** A clone meta
group under `RedundMdRaid1` is assembled by the rules of "Make sure all
groups are available": a leg whose superblock still counts a clean full
array is not started alone. Without that gate a stale leg — one that
missed metadata writes the other leg took — could come up as the group
by itself and hand dm-clone metadata older than the copy, which would
show regions copied since as not copied, and dm-clone would copy them from
the source again over what the hosts wrote there. That gate is the same
dependency on mdadm's behaviour that [D16] states for every group (Known
limits), with the same gap: where a fence cuts md's record of a failed
leg off and the leg the start copies from was not the last of the group's
legs to be fenced (`dnv-worker.md` RW24), the start's resync can copy the
stale leg over the others, with the same result (Known limits, A failover while the old
primary serves can lose an acknowledged write); a group without redundancy has one leg
and no such case.

**The source bitmaps are no part of it.** Read when Clones says, they
mark only regions the source never wrote ([D3]), so they may keep arriving
through `PushCloneBitmap` after IO has started, and any source chunks already
persisted at `LocalCloneBmPath` are re-applied by the agent whenever the
dm-clone is created again (Bitmap push protocol), with no worker
involvement; a chunk lost or never sent only costs a copy.

### Namespace suspend semantics

`suspended` true makes the namespace **effectively suspended** on every
cntlr; `cnagent.md` CN16 defines effective suspend, with its second source
and the one override. An effectively suspended namespace's `CnNsDevName`
is kept **parked** — live, its table a dm-linear over the td's dm-error —
with the namespace in the inaccessible ANA group; a namespace that is not
effectively suspended gets the normal behavior of Primary cntlr and
Standby cntlr. Users set the flag (`CreateNamespace`'s `suspended`,
`UpdateNamespaceSuspended`), and so do the transfer and clone
finalizations (Transfers, Clones). Nothing is dm-suspended, short of a park
whose load fails and leaves the ns-dev suspended on its old table
(`cnagent.md` CN16): hosts queue against the ANA state, which nvmet
enforces at the target, and a local opener of a parked ns-dev gets EIO
rather than blocking ([D12]). A park whose load fails is never followed by
the disable of the namespace over that ns-dev in the same pass: the sweep
removes an unwanted namespace only once its ns-dev is known out of
suspension, the build disables no namespace whose live device reads
suspended or does not read, as when a request gives a namespace's id to
another namespace (`cnagent.md` CN16, CN21), and the converge the worker's
re-send brings parks it again.

### SpLevel

Levels gate agent behavior top-down for disaster recovery: each step
removes one more fragile layer until `SP_LEVEL_DISABLE` leaves only the
bottom storage layer — on a DN, each side's data device `DnSideName` and
its [D13] extent record. The ladder, each level including the restrictions
of the ones before it: `SP_LEVEL_READONLY` fails user writes;
`SP_LEVEL_NO_CLONE` builds no clone dm-clone; `SP_LEVEL_NO_THINPOOL` no
thin pool; `SP_LEVEL_NO_REDUND` no group device; `SP_LEVEL_NO_MIGRATION` no
migration dm-clone; `SP_LEVEL_NO_SIDE` exports no side; `SP_LEVEL_DISABLE`
keeps only that bottom layer. Side zeroing (Side provisioning protocol) is
part of that bottom layer and keeps running at `SP_LEVEL_DISABLE`, and so
is a migration destination's clone-metadata record, the run its zeroing
waits for (Migration, Phase 0). Agents
treat the level as part of the desired state (it rides in every
`SyncupSide` and `SyncupCntlr`): raising it tears layers down, lowering it
rebuilds them.
`UpdateStoragePoolLevel` sets it (Storage pools); `dnagent.md` DN11 and
`cnagent.md` CN19 give each role's behavior per level.

`SP_LEVEL_READONLY` means exactly one thing: **every user-facing namespace
of Subsystems, namespaces — the ones backed by `CnNsDevName` — serves reads
and fails writes with an IO error.** Nothing else. It is enforced **on the
CN only**, by reloading each such namespace's `CnNsDevName` onto a dm-flakey
"error_writes" table over its normal backing (`FlakeyErrorWritesTable`);
never by a block-device read-only flag, and never on the DN ([D11]). An
effectively suspended namespace is exempt at every level: it is parked on
the td's dm-error and inaccessible (Namespace suspend semantics), so it
serves no reads to keep and no writes to fail — the CN16 parked rule is
evaluated above the dm-flakey one. Three kernel facts rule out a bdev flag
at any layer. First, nvmet opens a namespace's backing device for both read
and write ("BLK_OPEN_READ | BLK_OPEN_WRITE"), and that open fails with
EACCES on a read-only device, so no namespace can be enabled over a
read-only top device. Second, the flag fails no read, write or discard that
reaches the device as a bio, one of a namespace already enabled over it or
one device-mapper remaps onto it from above: "bio_check_ro()" runs at every
bio submission, prints a warning once per device and lets the bio through.
What the flag does refuse is a user-space write or discard to the device
node (EPERM), a zeroing of the device in the kernel (EPERM), which is how
the BLKZEROOUT ioctl and nvmet's Write Zeroes command zero, the nvmet enable
above, and md's add of a member to a running array (EROFS). Third, md starts
an array over a read-only member read-only, and a read-only array fails
every write sent to it and makes no superblock, bitmap or resync write of
its own, so a flag on a member stops the array, not only its users' writes.
The DN, moreover, cannot fail writes at all
— md superblock and bitmap writes, resync, failover assembly and the
health-block writes of Group on-leg layout: meta region, data region,
health block must keep flowing at these levels — so the DN's behavior below
`SP_LEVEL_NO_MIGRATION` is identical to `SP_LEVEL_READWRITE`. Clone and
migration hydration is likewise **not** paused: hydration is infrastructure
IO, not user IO. A CN that has not yet converged to the level keeps serving
writes until it syncs (Known limits).

### cntlid slots

NVMe multipath requires distinct CNTLIDs among the controllers a host
aggregates. dnv partitions the cntlid space through each nvmet subsystem's
"attr_cntlid_min" and "attr_cntlid_max" into slots, the same partition on
CNs and DNs: `CnCntlidSlotCnt` slots from `CnCntlidSlotBase` in steps of
`CnCntlidSlotStep`, with their DN twins `DnCntlidSlotBase` and
`DnCntlidSlotStep`. The count has no DN twin: a side's slot comes from its
pool's `cntlid_slot_list`, which the gateway holds below `CnCntlidSlotCnt`
like every cntlr's. Slot *s* starts at the base plus
*s* steps and ends one CNTLID below the next slot's start; nvmet's range
includes both ends, so a slot holds exactly one step of CNTLIDs and no two
slots share one. nvmet draws every controller id from one id space for the
whole kernel, a subsystem's "attr_cntlid_min" and "attr_cntlid_max" being
bounds inside it, and a full range answers Connect with CTRL_BUSY and
do-not-retry (Known limits). All slots come from `SpConf.cntlid_slot_list`.
Rules:

* Every **cntlr** of an SP uses a slot distinct from every other cntlr of
  the same SP (host-facing multipath aggregates them).
* A **side** uses one slot for all its per-CN exports. Sides of
  **different legs** may share slots freely — their subsystem NQNs differ,
  so no CN-side aggregation occurs. The sides of **one** leg are aggregated
  by the CN (they share an NQN; see NQNs), so while a leg is being migrated the
  source side and the destination side must use different slots —
  otherwise the two controllers the CN merges could pick the same CNTLID
  and the kernel would refuse the second path.
* Two SPs joined by transfer and clone must use disjoint slot sets across
  their cntlrs (Transfer + clone = cross-SP live migration) — their
  host-facing subsystems share NQNs.

An agent can find a subsystem it wants already live under another slot's
range, built by the cntlr that a rotation replaced on the same CN (Transfer
+ clone = cross-SP live migration); it converges that subsystem under its
own cntlr's slot. nvmet refuses an "attr_cntlid_min" above the
current "attr_cntlid_max" and an "attr_cntlid_max" below the current
"attr_cntlid_min", so no single write order converges every move: the
agent writes "attr_cntlid_max" first when the live one reads below the new
"attr_cntlid_min", and "attr_cntlid_min" first otherwise
(`EnsureSubsystem`).

### Running without the control plane

Every program of the control plane keeps its state in etcd (System
overview), so while etcd is unreachable the control plane changes nothing,
and the data plane goes on serving what it last applied:

* **Agents** keep serving from their stores. An agent needs no call to keep
  what it has built, and one that restarts meanwhile rebuilds from its store,
  answering that it is starting until it has (Common agent rules;
  `dnagent.md` SH33).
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
  can fence every worker at once (`dnv-worker.md`, Known limits). No health epoch, flip, reaction or drain step
  can commit meanwhile, so a fault meets no reaction: a primary that fails
  is failed over only once a worker drives its pool again and has judged it
  unhealthy itself (Automatic reactions), and a pool that fills gets no
  auto-grow while etcd is away, so IO that needs a new block queues, and
  fails if dm-thin's wait for free space ends before a grow lands (Known
  limits).

When etcd answers again, each program comes back by itself once its own etcd
client has reconnected, on that client's own schedule, and no operator step
is needed. The gateway answers its next call. The cdc resumes its watch, or
rescans and sends an AEN to every host whose view moved (`cdc.md` DS10). A
worker that fenced drives again no sooner than one join grace window after its
new seed's first successful put (`dnv-worker.md` VW7), and an incarnation
that started while etcd was away can fence once more first
(`dnv-worker.md` VW8). Once it drives, it opens every check stream afresh
and re-syncs only an object whose agent reports another revision or a
non-zero code (`dnv-worker.md` RW4); its flips and drains resume, and a
threshold reaction fires only once the worker's own verdicts call for it
(`dnv-worker.md` AR10). Its loops start afresh, so the first round on an
object gives no verdict on an observation that aged while no worker drove
it, and the outage alone sets no health epoch (`dnv-worker.md` HL7;
Automatic reactions).
Nothing is replayed and nothing is lost: the revision keys are durable, so
what was committed and not yet driven converges then (`dnv-worker.md`,
Known limits).

### etcd backup and restore

A backup is etcd's own snapshot of its data, and a restore is etcd's
restore tool run on one; dnv adds nothing to either, and dnv's suites and
tutorials run etcd as one member, save the worker suite's three-member
mode, which stops, compacts and fills an etcd of three members but backs up
and restores none (`dnv-worker.md`, Integration test plan), so a backup and
restore of an etcd of several members is untested. A restore needs an
order, because the restored desired state is
older than the nodes: the
agents' stores, the disks and the kernels hold what was built after the
backup, and the id counters (Globals: id allocation + shard buckets) are
back at values the cluster has handed out since.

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
   `ListWorkers`, which reads no cluster. It
   moves every id counter far forward, so no id handed out after the backup
   is handed out again, unless a counter handed out more since the backup
   than the step moves it by, which a pool's thin ids can (Clusters; Known
   limits). Without it a new object could take the ids of one made after
   the backup while a node still holds that object's remains — a side
   record on a disk, a thin id in a pool, a device or an export — and the
   node would take those remains, data included, for the new object's.
   A cluster created after the backup is not in the restored state: no
   call names it, and every pool of it is lost unseen.
3. Run the restore check, `CheckControllerNodeRestore` (Controller nodes),
   for every controller node of the restored state and every one added
   since the backup, which the restored state does not name, while the
   agents still hold their pre-restore requests. Its rows say which pools
   are the same, which lose thin devices, which may break, which are lost
   whole, and which cntlrs come back; a pool is read from its row with the
   highest held revision. A pool none of whose controller nodes
   answers is not seen, a pool whose every row is behind, not loaded or
   not held shows no loss, and no row lists the sides a disk node frees at
   step 5 (below). A volume that is to be kept can be read off while
   the agents still serve it: no worker runs, so each node keeps the
   devices and exports of its pre-restore requests and a host connected to
   the pool still reads it (`e2e_integtest.md`, The cases, upgrade).
   Kubernetes keeps its
   records of every volume of a pool that is lost whole, every volume made
   since the backup with the CSI driver; the operator deletes them or makes
   the volumes again. On every pool with a row read MAY_BREAK, the hosts'
   IO stops before step 5 starts a worker, since the three hazards below
   that keep the set of sides act from the workers' first syncups; the
   check's rows are the only record of them that a dnv call can read, since
   step 4 clears the stores that held who served, keeping their files aside
   where nothing reads them.
4. For each agent: stop it, copy the files of its local store (Agent
   local-store paths) aside, the only record of what the node was told
   before the restore, delete them, start it. A kept store refuses every
   syncup until etcd's revision reaches the agent's (`dnv-worker.md` RW5);
   a cleared one accepts the restored revision. The startup reconcile of a
   cleared store converges nothing, since the store holds no file
   (`dnagent.md` DN2; `cnagent.md` CN2): the agent rebuilds from the
   restored desired state when the workers of step 5 send their syncups
   (`dnv-worker.md` RW4, RW5).
5. Start the workers and the cdc, let clients call the gateways again, and
   take a new backup: a later restore of a backup from before this id step
   would take the counters back below the ids handed out since, and its own
   step would hand those out again.

A restore loses or breaks what changed after the backup:

* Unless its agent refuses its disk as a foreign one (below), a disk node
  frees every side the restored state does not name, so what was created
  after the backup is lost with its data.
* A primary's sweep removes every thin volume its restored `td_list` does
  not name and, while the pool is still wanted, deletes the volume's thin
  id from the pool, and the next sweep of the pool's ids that gets through
  — an activation sweep where the pool device is created again, or the
  sweep after a failed delete — deletes every id the list does not name
  (`cnagent.md` CN14, CN21), so every thin device created after the backup
  is lost with its data, with no undo.
* A pool that gained groups after the backup by a grow, an operator's or an
  auto-grow, or whose legs a
  migration, a repair or a leg repair moved, goes back to its old layout
  and breaks.
* A migration cut over after the backup has its cutover pending again. Its
  source side serves again, with its bytes as of the cutover, beside its
  destination side, which serves too, so the primary holds two serving
  paths to one leg with different bytes and its kernel uses the first,
  mostly the source's: reads return old bytes, and a block first written
  since the cutover can read the bytes of another pool ([D15]). The worker
  then cuts over again, and the writes that reached the source side in
  between are lost where the copy had already passed. The set of sides is
  the same before and after a cutover.
* A primary moved after the backup, by a failover or a cntlr replacement,
  moves back in the restored state while the kernels still serve from the
  newer one. The first worker holds no demotion for it (`dnv-worker.md`
  RW22) and hands every side the restored primary at once, with no
  demotion first and no order of fences, so a host still writing can lose
  a completed write (Known limits, A failover while the old primary serves
  can lose an acknowledged write).
* A namespace parked or deleted after the backup, such as a transfer's
  origin whose volume moved to a pool of another etcd, before or after the
  move's end deleted it, serves again in the restored state, and hosts
  then reach two serving copies of one volume under one multipath device,
  or a namespace over a volume that is gone.
* An object deleted after the backup comes back. One whose parts a node
  has freed reads as an error until it is deleted again: a side as "record
  missing" (`dnagent.md` DN9), a thin device as a lost thin id
  (`cnagent.md` CN14). One whose parts are still there comes back working:
  a namespace or a subsystem over a thin device that still exists is
  exported to its hosts again. The operator deletes each such object
  again.
* A side the restored state names with another extent count or another
  length to zero than its disk node's record shows an error row on its side
  device (`dnagent.md` DN9): the conflict. To resolve it, empty that node of
  every side the restored state puts on it: a migration moves its other
  sides away, and the conflicting side itself goes with its pool's delete,
  by a repair, an operator's or leg repair's, whose finish makes its leg a
  retired leg, followed by a delete of that retired leg, since a migration
  of it never copies, its roles converging only behind the gate that
  refuses it (`dnagent.md` DN9). Then delete the disk node, which is
  refused while it holds a side and, without `force`, until its agent
  proves it clean (Disk nodes); stop its agent; zero the disk's header
  block by hand, since the agent formats only a disk whose header carries
  no magic (`dnagent.md` DN5); delete the dn agent's files of its local
  store, never those of a cn agent that shares the folder (Disk nodes),
  start it, and add the node again. An agent started with its old store
  formats the blank disk under the old node's identity (`dnagent.md` DN2)
  or, while that store still holds a provisioned side its stored node
  still lists, refuses to format it (`dnagent.md` DN5). A controller node holds no
  disk, so the conflict never arises on one.
* A node added after the backup is not in the restored state, and what it
  built stays on it until removed by hand. Added again it takes a new id,
  so a disk node's agent refuses its disk, whose header names the old id,
  as a foreign one until the header block is zeroed by hand (`dnagent.md`
  DN5).
* A node deleted after the backup comes back in the restored state: it reads
  unhealthy while no agent answers for it, and healthy, taking new sides or
  cntlrs, while its agent still runs; either way it stays until it is
  deleted again. A disk node whose disk was formatted again since the
  backup, under the new id of a node added again at its address, is the
  exception: its agent refuses the disk as a foreign one (`dnagent.md` DN5),
  so the node reads unhealthy and its agent frees and builds nothing on the
  disk. It is resolved as the conflict above is, every side on it going the
  way the conflicting side goes there, since its agent serves none, the
  node then deleted with `force`, since an agent that refuses its disk
  never proves it clean, and what the node added again built on the disk
  is removed by hand before the header block is zeroed, since the agent
  formats no disk that a side device or a clone-metadata wrapper maps
  (`dnagent.md` DN5).
* A revision token taken before the restore can match a restored `SpRev`,
  `DnRev` or `CnRev` once that revision climbs back to the same number, and
  the token check compares numbers only (`gateway.md` GW6), so every client
  discards the tokens it holds and reads again.

Reason: the order and the id step close the hazard of a new object taking
the remains of one made after the backup, data included; a migration cut
over after the backup can still show a pool another pool's bytes (above),
which only the restore check can show, as a pending cutover in the
restored state, save the one case Controller nodes names; the others follow from restoring an older
desired state over newer nodes, and are stated so that an operator can
weigh a restore against them; the restore check names, pool by pool, what
the restore loses on the pools it sees while the agents still hold it:
once step 4 clears their stores, no call reads it, the copies set aside
included.

### Upgrade in lockstep

dnv upgrades in **lockstep**: every dnv program of an etcd installation
stops — its gateways, workers and cdc instances, the agents of every
cluster it holds, and the controller plugin and the node plugins of every
CSI driver that talks to its gateways, a stopped node plugin leaving the
connections of its staged volumes in place (`csi.md` CSI16), and their
mounts, which a stop never touches, so that those volumes serve through the
upgrade — every binary is replaced by the one of the new build, `dnvctl`
included, and only then does any program start again. The installation is
the unit, not a cluster, because its gateways, workers and cdc instances
serve every cluster it holds (`dnv-worker.md` SW6; `cdc.md` DS1). etcd is
no dnv program and keeps its data, and before any program of the new build
starts, it runs as that build requires (Components: invocation reference).
There is no rolling upgrade, and no two builds ever run in one etcd
installation at once. Reason: no message between dnv programs carries a
build version and nothing checks one, so two builds that differ in a
message would misread each other with no error — a field one of them lacks
is ignored when it arrives and read as zero when it is missing; with one
build at a time, only what the nodes and etcd hold, and what the CSI
plugins handed Kubernetes — a volume's id and its publish and volume
contexts (`csi.md`, The volume model, CSI10) — crosses from one build to
the next, and the rules below keep it readable. Nothing checks a build:
neither the worker nor the gateway asks an agent for its version, and no
program refuses a peer of another build. Reason: an agent that refused a
worker for its build would read to that worker as a node that misses its
rounds, and the worker's reactions would fail over primaries and replace
cntlrs as for a failed node (Automatic reactions); the operator checks the
build instead, below.

No build replaces a newer one: a downgrade is not supported, and it can
lose data. An older build ignores the fields a newer one added, in what it
reads and in what it rewrites, which keeps such a field with the value it
had; and the newer build may have written what the older one cannot read
at all. A cn agent of v0.1.0, for one, ignores a group's `array_made` and
can create an array over legs a forced start zeroed, which hold data
(`cnagent.md` CN12; `dnv-worker.md` AR15). Reason: each rule below lets a
build read what an older build wrote, and none lets a build read what a
newer one wrote; a check of the build would be the only way to refuse the
older one, and there is none (Known limits).

Every worker stops before any agent does, and the workers start last, once
the agents have started again, their startup reconciles ended
(`dnagent.md` SH1, SH33); the gateways and the cdc
instances stop and start in any order. Reason: to a running worker a
stopped agent is a failed node, and its reactions would fail over
primaries, replace cntlrs and repair legs that only wait for their agent
(Automatic reactions; `dnv-worker.md` AR10). Before the first agent of the
new build starts on a node, the node carries the udev rules of that build's
`deploy/udev/` (Components: invocation reference), which the operator
installs while the node's agents are stopped wherever the new build changes
a rule file or ships one the node lacks, as an upgrade from v0.1.0 does:
v0.1.0 shipped no rule file, and a node set up by its tutorial carries only
its md mask, under the name of `deploy/udev/`'s md rule but in an older
text. Reason: the new agents rebuild what the node holds and build what it
does not yet, and a node without the rules lets the system's own udev rules
assemble, probe and link what they make, as Components: invocation
reference says. Before the workers start, the
operator checks that every program runs the new build: each binary's
`--version` shows the build the node holds, and each process's start record
the build it runs (Components: invocation reference). Reason: a program
whose process was not restarted still runs the old build from a file the
new one replaced, so `--version` alone cannot show it. The e2e suite's
opt-in upgrade case upgrades a cluster of v0.1.0 to the tree's build on the
lab in this order, its udev rules and its checks of `--version` and the
start records included (`e2e_integtest.md`, The cases, upgrade).

Every agent keeps its local store across the upgrade and, at start,
rebuilds from it what its node should hold, probe-first, as after any
restart (`dnagent.md` DN2, `cnagent.md` CN2). Reason: the store is the
desired state an agent rebuilds from while it starts (Common agent rules).
So a build takes over whatever an older build left of the kinds of object
it builds, as it is: it finds what the nodes hold and etcd's records by the
names of Naming and the keys of etcd data model, which it keeps for those
kinds; it reads every message the older build stored, in etcd or in a local
store, and every volume id and context an older build's plugins handed
Kubernetes; and neither its conf gates nor its readers refuse a value the
older build stored (Common validation), with four exceptions: a `Clone` with
no `meta_grp`, which no released build writes, is refused by the worker's
writes of its legs' and sides' health epochs and skipped by its passes,
while the clone drain's batches and its final transaction take it all the
same (`dnv-worker.md` MD6); and a clone whose `src_nqn` lies in the dnv
namespace and decodes as no transfer NQN, which an older gateway took, is
refused by the cn agent's cntlr gate (`cnagent.md` CN8), so every cntlr of
that pool refuses its requests until `DeleteClone` takes the clone out of
them (`dnv-worker.md` CLD5); a clone stored with a `src_ns_idx` of zero or
`NvmeNsidAll`, which an older gateway took, is not built by the cn agent,
which reads nothing of its source and reads its target row `MISSING` naming
the number (`cnagent.md` CN18, CN28), a row and not a gate, so the pool's
other objects build; and a volume context an older build's
controller plugin handed Kubernetes carries no mark that the driver may
format the volume, so the node plugin refuses to format a blank
filesystem volume of such a context (`csi.md` CSI17), one no pod has used
yet, while one a pod used is formatted already and mounts as it is. It
changes a message of the schema only by
adding fields, enum values and messages and by removing them, never by
renumbering a field or an enum value, giving a new one the number of a
removed one, or changing a field's name, type, cardinality, presence or
oneof: a stored value would then decode silently into the wrong field, or
into none, and a renamed field changes the JSON dnvctl prints. A removed
field or enum value keeps its number and its name reserved, and a removed
message is one no build reads any more. Every message of the schema is held
so, not only those etcd stores: an agent stores its syncup requests, which
carry most of the others, and dnvctl prints the rest by their field names.
The freeze test holds the schema to each release's layout, and the sample
tests read what v0.1.0 wrote through today's readers (`layout.md`, Protobuf
generation). A field it adds reads
zero in what an older build wrote, so it adds only a field whose zero is
right there: a count it adds starts at zero. A migration whose record
carries no `meta_units` thus counts as zero units and adds nothing to any
charge or release, while the DN that builds it still takes a run for it:
until such migrations are gone, a DN's count reads below what its area
holds, and a migration the count admits may wait as provisioning for room
(Metadata units). A DN record or a DN capacity value with no
`used_meta_units` counts nothing used. A `Migration` that carries no
`cutover_pending` reads it false, a cutover that has started, which is how
the build that wrote it ran its sides: one whose destination still zeroes
at the upgrade has its source cut its paths at the provisioned flip, with
no wait for the primary's path (Migration). Reason for the flag's sense: a
field set once the cutover started would read not started in such a record,
and an upgraded worker would then tell a source that had already handed the
leg over to serve it again. A `ClusterConf` is write-once, so a cluster
keeps a `qos_ratio` an older build stored even where it is not all zero,
which `CreateCluster` refuses (Common validation): the worker copies it
into every controller-node syncup and nothing enforces it (Controller node,
common). A cluster conf with no `md_check_conf` reads as no md check, and
one with no `start_hold_conf` as the default hold (Common validation); a
cntlr request with no `leg_fast_io_fail_tmo` connects with the default
timeout, as the build that wrote it did (`cnagent.md` CN10), and one with
no `retired_leg_id_to_side_id`, which no agent builds from, gives the
restore check no side id for its retired legs, so a pool held ahead with a
retired leg reads may break until a change of the pool sends the cntlr a
request from the upgraded worker, which re-sends one only for a revision
or a code (`dnv-worker.md` RW4) (Controller nodes,
CheckControllerNodeRestore). A `Cntlr` that
carries no `demoted_revision` names no demotion that waits for its hold,
and one that carries no `replaced_revision` no replaced primary, which is
how the build that wrote it stood after any worker restart
(`dnv-worker.md` RW22). A `Cntlr` that carries no `primary_revision` has
no term, and its cn agent never tears its stack down for a term
(`cnagent.md` CN35): a primary that served before the upgrade keeps its
stack, as the build that wrote it did, until its next failover or
replacement gives a primary a term; a `CntlrInfo` with no `stack_left`
says the sweep left no stack, and a cn agent's store with no term file
keeps no term. A group that carries no `fence_last_leg_id` gives a
worker that has no reading of its own no fence-last leg, as the build that
wrote it never kept one, until the primary's next report that reads the
group, which the worker then writes (`dnv-worker.md` RW24). A group that carries no `array_made` reads as one
whose array has not run until the sp worker sets the flag at the group's
first OK row (`dnv-worker.md` AR15); until then its primary may create an
array over legs that read no superblock, as the build that wrote it could.
The worker of the new build therefore writes every pool with RAID1 of the
older build after the upgrade: one write at each report of its primary that
first reads one or more of its groups OK, so once where they all read OK in
one report, which raises the pool's revision: in a restore
of a backup taken before the upgrade, such a pool that no call touched
reads older, not the same, and loses only that flag, which the worker sets
again (`e2e_integtest.md`, The cases, upgrade); a pool without RAID1 gets no
such write and reads the same (`dnv-worker.md` AR15).
A forced-start mark that carries neither `force` nor `override_list` meets
every refusal of `cnagent.md` CN12, some of which the build that wrote it
lacked, so a start it was asked for can be refused after the upgrade, until
the operator asks for it again passing those refusals by name. A mark that
carries `force`, which a build before `override_list` wrote, passes every
kind of refusal, as that build's primary passed it; no build that has
`override_list` writes it, and a request's `force`, reserved with its
number, reads as an unknown field and passes nothing. A `Repair` that carries no `force` meets the
identity checks of `cnagent.md` CN12, which the build that wrote it lacked:
a new leg it takes back from a retired leg whose superblock carries another
array's identity is not added, and the repair waits, its verdict naming the
refusal, where that build's primary added such a leg when its md change
count was not above that of the member that keeps the data, md copying the
array over it, and refused it as holding newer data, the repair waiting
already, when the count was above; and once such a repair is ABORTED, its
bad leg of another identity is not added back, and stays out after the
cancel as any member of another identity does. So a repair that build left
open can wait after the upgrade until the operator aborts it, cancels it
and creates it again with the force, and the force has the primary copy the
array over such a leg at any count, one above the keeper's included, which
that build kept out (Known limits). A retired leg that carries no `partial`, and a
repair's new leg that `new_leg_id_to_partial` does not name, read as a
whole copy, yet a leg an older build took back from the retired legs into a
repair it then cancelled holds what md wrote on it; once a repair takes it
back again, a forced start may name it without the override `PARTIAL`
(Known limits).
Every other stored field added since v0.1.0 reads, at zero, as that build
behaved: no keep, no md check under way. An older build kept a
migration's bitmap in etcd, under keys of
the kind migration_bitmap, one per chunk at an index below
`model.LegacyMigrBmCnt`, the bound its gateway held the chunks to. This
design neither writes nor reads that kind; the transaction that ends a
migration, a finish or a cancel of the gateway or of the worker, deletes
those keys of its migration with the record (`dnv-worker.md` MD2, MD6).
Reason: every way a migration ends runs that one write, and a delete inside
it cannot be lost to a crash, which a delete by prefix after it could be,
as these transactions offer none. A migration under way at the upgrade
keeps the chunks its destination already holds, of whatever lengths the
older build was given, which the agent reloads at startup, re-applies at
the places that build gave them and lists as applied (`dnagent.md` DN2).
The worker pushes every piece of its own read right after the read,
whatever that set lists, and counts a piece as delivered only once it has
pushed it itself (`dnv-worker.md` BM2, BM7); before it saves a piece, the
agent takes out every chunk at the piece's index and above it, files and
set alike (`dnagent.md` DN15). So the first piece it saves removes every
older chunk from there on, and no piece is placed behind an older chunk of
another length, where a later bit would land at the wrong place and the
copy could skip a block the source wrote: an older chunk stays only behind
pieces equal to the older chunks before it byte for byte, at the place that
build gave it, so its bits mean there what they meant to that build.

A kind of object a build does not build, it does not take over either: a
dm device, a loop device or a mount that an older build left under a name
this build lacks belongs to no agent, so no sweep removes it. A dm device
whose kind this build does not know decodes to nothing (dm-device kinds),
and no agent looks for a mount or a loop device at all. Such an object
stays on its node until the node restarts or the operator removes it,
top-down: any dm device over a loop device first, then the loop device,
then the mount. Reason: they hold nothing a build reads, a node restart
clears them, and code that knows their names would serve objects no build
makes.

The dnv disk format is the one stored layout with a version of its own,
which its header carries ([D13]). A field joins it with no new version only
where its zero is right in what an older build wrote, as in every other
stored message; the other changes [D13] names take a new version. A disk
keeps the version it was formatted with for its whole life, so a build
reads every version a disk the build before it served can carry, or its
release notes say that disks are made again. A dn agent refuses a disk of a
version its build does not read and never formats it over, and a rewrite of
the volume table keeps the fields its build does not know (`dnagent.md`
DN5). So a build takes over every disk the build before it served, however
many upgrades ago it was formatted, unless its release notes say otherwise.

## dnv-cdc

`dnv-cdc` serves the NVMe-oF Central Discovery Controller, the well-known
discovery subsystem `NvmeDiscoveryNqn`, to hosts over NVMe/TCP. `cdc.md`
owns it: the discovery service model (DS1 to DS12), the etcd watcher (WV1
to WV7) and the NVMe/TCP discovery service (NP1 to NP14). An instance
serves the ranges it is configured with — a range is the shard codes that
share one first hex digit — by watching the cdc prefix and filtering on
each key's shard code (`cdc.md` DS2). For each `CdcEntry` it owns — the
gateway writes them as host-facing subsystems and cntlrs change, and the
sp worker as a cntlr's health changes and at a failover or a cntlr
replacement, every writer by the listing rule of [D18] (Subsystems,
namespaces; Cntlrs; sp role) — it renders the discovery log records
(`cdc.md` DS3), shows each host exactly the entries whose `allowed_hosts`
name it (`cdc.md` DS4), and sends a discovery-log-change AEN to the hosts
whose rendered log changes (`cdc.md` DS6, DS7). Hosts that follow the
discovery log, through nvme-stas or an equivalent (Host view), then
connect and disconnect automatically, which is what makes
`DeleteSubsystem`, `CreateCntlr` and `UpdateCntlrEnabled` transparent to
hosts, and what takes a failed-over primary's path away from them, before
the sides fence it when it does not answer its demotion within the
demotion hold (Failover).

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
process started before its file was replaced still runs the old build.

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
  tools that start no server (`dnagent.md` CM1, CM5, CM6); the dn agent
  runs on every DN and the cn agent on every CN. An agent
  serves its gRPC service to the workers and the gateway, converges one
  nvmet port on the node's kernel from its four transport flags, and keeps
  its local store (Agent local-store paths). It never talks to etcd. The
  node's transport conf, the `nvme_tr_conf` the operator gives
  `CreateDiskNode` or `CreateControllerNode`, is the address other nodes
  and hosts dial to reach that port (Disk node; Controller node, common).
  It may differ from the agent's own flags when a proxy that forwards sits
  in between; the operator keeps the two consistent, and nothing in dnv
  checks that they are. The dn agent also takes the raw disk it formats
  ([D13]); the cn agent takes the capacity budget `GetCnSize` replies, the
  per-node input
  of the CN extent count (Size → extents; `cnagent.md`,
  `cmd/dnv-agent cn`), and `--ignore-host-disconnection`, without which it
  refuses to start where its start check finds a cause
  (`agent.HostCutCauses`), and with which it runs there without the cut of
  a removed host's nvmet connection (Primary cntlr, step 6; `cnagent.md`
  CN-CM1, CN-CM2). A node may run a dn agent and a cn agent side by
  side: the pair may co-own one nvmet port at the default port id, with
  identical transport flags, only where every host that can reach the node
  may read and write the raw legs, as in the cn suite
  (`cnagent_integtest.md`, Topology), since hosts reach the cn agent's port
  and a co-owned one exports the sides on it to any host that claims a
  `CnHostNqn`, so a deployment gives each a port of its own ([D19]); and
  the pair may share the default local-store prefix, since the two roles'
  store kinds are disjoint
  (Disk node; Controller node, common; `dnagent.md` CM2); the install
  kit's config examples give the two ports of their own, and its units give
  each dn instance a store of its own (below). Several agents on
  one kernel need more than distinct port ids (`dnagent.md` CM2), and two
  cn agents on one kernel are never safe (Controller node, common). Each
  agent caps the IO queues of the subsystems it links to its port, when its
  cap is above zero, which bounds the TCP connections of every path to them
  (`dnagent.md` SH32).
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

**The udev rules.** Every node that runs a dnv agent carries the udev rules
of `deploy/udev/`, which keep the system's own rules off what dnv builds and
off what a host writes into it; each keys on a dnv name, so a node's own
devices keep their stock handling, as long as none of them has a dm name
that starts as the dm rule's key does (below):

* the dm rule, `58-dnv-dm.rules`, ordered after the device mapper's own
  rules, which set a device's name: for a dm device whose name starts with
  `DmPrefix` and a dash it sets the flags that keep the disk rules (udev's
  content probe and the links by content), the other rules (lvm2's and
  bcache's) and the persistent-storage rules off, with no watch, so a host's
  data in a thin volume, a raid0 or a side is never probed. It never sets
  the flag that drops the device's `/dev/mapper` link, which the agents use.
  It keys on that start alone, not on the whole form of dnv's dm names, so a
  node names no dm device of its own so: no LVM volume group named
  `DmPrefix`, or starting with it and a dash, since dm names the group's
  volumes with that start; such a device would lose its content probe and
  its links by uuid and label. Whether systemd then reads the device as
  ready, its device unit active, depends on its version's rules, as systemd
  255's mark a flagged device not ready on its add event alone; nothing dnv
  runs waits for a dm device's unit or mounts one, so either way costs
  nothing.
* the md assembly mask, `63-dnv-md.rules` (md assembly, below).
* the md array rule, `63-zz-dnv-md-array.rules`, ordered after the stock
  "63-md-raid-arrays.rules", which reads an md array's name, probes its
  start and adds links by what it found there, and before every "64-" file:
  for an array whose name has the exact form of dnv's (md names), and each
  partition the kernel finds on one, it sets the file system type to one no
  stock rule matches and clears its usage, so md's incremental assembly,
  btrfs's, bcache's and lvm2's rules skip it; it takes away the links by
  uuid, label and partition uuid the stock rule added, and any by partition
  label, and puts any other link the array shares with a device of the
  node's own below that device. Reason: a data group's array starts with
  the first block a host writes through the slice's thin pool, which can
  hold a host's md superblock, LVM label, bcache superblock, file system or
  partition table, and a link by a file system's label or uuid that a host
  chose could otherwise lead a mount of the node's own to the host's data;
  a type cleared instead would have bcache's rule probe the array, as it
  probes a device of no type.

The rules need systemd 253 or newer, the first udev that takes away a link
an earlier rule added (`SYMLINK-=`, which the md array rule uses): an older
udev drops those lines, with an error in its log, and keeps the rest, the
lowered link priority among it.

Two node settings go with them, as requirements, since no rule can key on
a dnv name for what they cover: lvm2's devices file, listing only the
node's own physical volumes, or a filter that accepts only those, so that
no LVM scan reads a device of dnv's; and mdadm.conf "AUTO -all", written
after ARRAY lines for the node's own arrays and followed by
`update-initramfs`, since it stops the incremental assembly of every array
the file does not list. "AUTO -all" keeps md's stock assembly off a leg's
NVMe device that carries no dnv superblock — every leg of a `RedundNone`
group, a new leg before its create — whose end can hold a host's 0.90 or
1.0 superblock, off a disk node's raw disk, whose last extent can end with
one, and off a clone's source; the agent's own assembly names its md device
and is not affected. Beyond md and LVM, neither the rules nor the settings
reach a clone's source: a bcache superblock, a file system or a partition
table a host wrote at its start, or at a partition's, meets the node's stock
rules (Known limits).

**md assembly.** Only the agent assembles dnv arrays, so every node that
runs a dnv agent masks udev's incremental assembly of them — a DN too,
where a migration destination's connection to its source carries the
source leg's superblock; the DN's side devices and their exports, which
carry a CN's leg superblocks through the side export, are dm devices the dm
rule keeps udev's probe off. The mask, `63-dnv-md.rules`, ordered before
the stock "64-md-raid-assembly.rules", imports the md environment itself
with an examine that names the 1.2 format — the array name does not exist
before the stock rule runs its own import, so a bare name match in an
earlier rule never fires — and sets "SYSTEMD_READY" to zero for a device
whose array name has the exact form of `CnMdArrayName` (md names), in the
bare form and in the "homehost:name" form; the cn agent
creates its arrays with `--homehost any`, and the deployed mdadm stores
such an array's name in the "homehost:name" form, "any:" before the dnv
name. Reason for the format: the plain examine reads a host's newer 0.90 or
1.0 superblock at a leg's end in place of dnv's, and would let the stock
rule take the leg (`cnagent.md` CN12, The superblock format). The mask
works because the stock rule skips a device whose "SYSTEMD_READY" is zero,
which the deployed mdadm's rules must do. The node check counts a mask in
two ways alone: this rule in effect, byte for byte the shipped text, or an
mdadm.conf that refuses every format in a strict form and names no dnv
array; it judges no other rule (`dnagent.md` CM5).

**The system's md check.** A controller node masks the two systemd timers
by which the distribution's mdadm package runs md's check on every md array
of the machine, "mdcheck_start.timer" and "mdcheck_continue.timer"
(`mdCheckTimerUnits`): a node setting, as the two above, since the
package's check takes every array it finds and nothing can key it on a dnv
name. Reason: the sp worker schedules md's check itself, one group of an SP
at a time and only on a group a check suits (`dnv-worker.md` AR16), while
the system's timers start a check on every array of the node at once,
whatever its group is in the middle of, and start with the node's first
array, whose appearance starts the unit that wants them; the primary
leaves a check it did not start to run while the group carries no request
and takes it for the request's while it does (`cnagent.md` CN12, The md
check), so a check the system began part-way into an array can end a
request as done; and md starts no recovery while a check runs, so a
repair's copy waits behind one. The mask ends the system's check of the
node's own arrays too, which the operator then runs. A disk node masks
nothing: it runs no array of dnv's, the md assembly mask keeping the
members it holds from starting one, and the timers act on running arrays
alone. The node check warns for a controller node with a timer that is
not masked (`dnagent.md` CM5).

**The install kit.** What an operator installs on a machine beside the
binaries, the two node settings and a controller node's mask of the
system's md check timers above is the udev rules above and, beside them in
`deploy/`:

* under `deploy/modules-load.d/`, one file for each role, `dnv-dn.conf` and
  `dnv-cn.conf`, each naming every module the node check lists for its role,
  those it wants loaded and those it wants the kernel to have
  (`dnagent.md` CM5), and `dnv-host.conf` for a host, naming the module the
  node plugin's start check names (`csi.md` CSI13). Reason: no agent loads
  a module, and a module loaded by hand is gone after a reboot.
* under `deploy/systemd/`, one unit for each daemon on a machine: a
  template for the dn agent with one instance for each disk, and units for
  the cn agent, the gateway, the worker and the cdc; an example unit for
  one etcd member that carries the requirements of the etcd paragraph
  above; and, no daemon's, `dnv-filter.service`, which loads the
  firewall table of `deploy/nftables/` ([D19]) from `/etc/dnv/` before
  network-pre.target and after the nftables package's unit, so before the
  system's network services set the interfaces up, though an initramfs
  that sets the network up gives the machine its address earlier, and
  before the daemons' units,
  which start after network-online.target and do not wait for it to
  succeed, and whose stop deletes that table alone, since the nftables
  package's unit empties the whole rule set at its stop and its start.
  Reason: a reboot takes the table away, and a node is open to the hosts
  until it is loaded again.
* under `deploy/dnv/`, one config example for each daemon's unit and one
  for `dnvctl`, each a YAML file whose keys are flags of its program; YAML,
  since viper takes a config file's format from its name's extension and
  refuses an extension it does not know.

Tests hold the kit to the code: the module files to the node check's lists,
each list in a run of lines of its own, and to the node plugin's start
check, the config keys to the flags and each example to its program's own
checks of the values it requires, each unit's start line to its program and
its config example, the agents' stores and their units' stop modes to the
rules below, the etcd example to `EtcdMaxTxnOps` and
`EtcdMaxRequestBytes`, and the worker's stop timeout to its drain. What the
units assume:

* Each daemon is `/usr/local/bin/<program>` and reads its config file under
  `/etc/dnv` through `--config`. The agents run as root, as the node check
  must; the gateway, the worker and the cdc run as a user systemd makes for
  the unit, since none of them needs root or keeps a file.
* An agent starts after the modules load, configfs is mounted, debugfs too
  for the cn agent, whose start check reads it (`cnagent.md` CN-CM2), and
  the network is up. A daemon that exits with an error is started again: an
  agent or a gateway whose listener cannot open on an address the machine
  does not hold yet, or a cn agent its start check refused. A port an agent
  cannot build is a row of its report and leaves the agent running. The
  start comes after a wait that keeps a daemon which fails again and again
  within systemd's default start limit, past which systemd starts it no
  more. The cost: the wait is longer than a controller node that holds a
  primary may stay stopped (`operations.md`, A planned restart of an
  agent), so after a crash of a cn agent each primary on its node can fail
  over where its pool has a standby (`dnv-worker.md` AR5).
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
  after a lost store (`dnagent.md` DN2, `cnagent.md` CN2).
* The dn instances of one machine share its kernel, and so one
  `location`: each is created with none, which takes the machine's host
  name, or with one that all the machine's disk nodes share. Reason: two dn
  agents of one kernel must never hold the two sides of one leg; the stored
  `host_name` keeps a migration's destination off the source's machine
  (Migrations), and a shared `location` does so too where the host name
  does not name the machine, while another location has a free disk node
  (Disk node, the `SideToCnNqn` note under Per side). It also keeps the legs of a new group
  on different machines, and the new leg a repair allocates off the
  machines of the group's legs while another location has a free disk node
  (Disk nodes; Per-operation allocation, CreateRepair).
* An agent's stop signal goes to its main process alone. The dn's unit
  then kills what of the unit is left, since the dn's stop waits for its
  background tasks that run children, a fence timer's callback aside
  (`dnagent.md` SH27). The cn's unit kills nothing else: the cn's stop
  waits for two of its background tasks that run children, its checks of
  thin-pool metadata and its store test loop, and its background reads,
  its path watchers' cuts and its sweep's background `nvme disconnect` may
  outlive it (`dnagent.md` SH27, `cnagent.md` CN10,
  CN13, CN28). Reason: that disconnect can
  wait out the kernel's admin timeout inside a controller's delete, which
  no signal ends, and a unit that killed the rest of itself would count its
  stop as done only once the disconnect had returned, so a restart of a cn
  agent could leave it stopped longer than a planned restart of a
  controller node that holds a primary allows (`operations.md`, A planned
  restart of an agent); left, the disconnect ends on its own beside the
  next agent. The cost: no unit kill ends a command the old cn agent left,
  so it runs to its own end beside the next agent, as after a `kill -9` of
  the agent outside systemd. After a stop, such a command is one that the
  agent's cancellation had not ended when the agent exited, such as a
  background disconnect that waits out the admin timeout; after a crash,
  which no cancellation follows, it is every command the agent had in
  flight, a path watcher's and a background read's among them.
* The worker's unit waits on a stop longer than the worker's longest drain
  (`dnv-worker.md` CM5): its heartbeat's last put and one delete for each
  role, each within `DefaultEtcdOpTimeout`, then the join of its shard
  workers within `DefaultWorkerSyncupTimeout` plus `DefaultWorkerPushTimeout`,
  which is longer than systemd's default stop timeout. Reason: a kill before
  the end cuts a syncup or a push in flight.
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
  the start hold (`dnv-worker.md` HL8). Across machines, at an upgrade, and
  for a unit started or stopped alone, the operator keeps the order of
  Upgrade in lockstep.
* The daemons log to the journal, which on a stock install shares a
  filesystem with the stores and etcd's data, so the operator keeps the
  journal apart or caps it (`operations.md`, The logs).

The kit enables no unit, since the start at boot is the operator's choice,
and for an agent each choice has a cost. The agent of a controller node
that rebooted fast, started at boot, answers that it is starting, and its
primaries then keep their role for up to the start hold while their hosts'
IO waits (`dnv-worker.md` HL8, AR10), a limit of `scope.md`. An
agent left off stays stopped after a reboot until the operator starts it,
and the worker reacts at the pools' thresholds as to a failed node: on a
controller node, it fails over each primary whose pool has a standby and
replaces the node's cntlrs (`dnv-worker.md` AR5, AR7); on a disk node, in
a pool with RAID1, it repairs each leg the node's sides hold onto another
disk node, a copy of the whole leg, where the leg's group keeps another
healthy leg (`dnv-worker.md` AR8). In a pool without RAID no reaction
replaces the leg, and the IO of each group with a leg on the node fails
while the agent is off. A disk node holds no primary, so its agent's start
at boot delays no failover.

## Recorded design decisions

Each decision states the rule it shapes and its reason; the rest of this
document and the component documents cite it by its id.

* **[D1] Leg identity and the leg wrapper.** A side subsystem's NQN names
  the *leg*, not the side, and omits the `dn_id` (NQNs), so both sides of a
  migrating leg export the same NQN with the same namespace identity (Disk
  node) from two different DNs. Kernel nvme multipath therefore merges
  them: the CN holds **one** namespace device per leg with one path per
  side, and a migration is an ANA flip between paths — md never sees a
  device change, and the switch costs no reconnect and no dm reload. The
  cost is the rule that the two sides of a migrating leg must use disjoint
  cntlid slots (cntlid slots). A cn-local dm-linear, the leg wrapper, still
  wraps that namespace device, for two reasons: md and the group devices
  consume a dnv-named member that a sweep can attribute (dm device names,
  Teardown by sweep) rather than a kernel node, whose name carries no owner
  and whose device number can change across reconnects; and its table is
  sized from the desired state, never from probing the device. It is not
  the mechanism that survives a side swap, and it stays agent-internal (dm
  device names).
* **[D2] Subsystem identity.** A subsystem's serial is its `ss_id` rendered
  with `IdKeyFmt`, and its model is the one fixed dnv model string
  (`NvmeModel`) — both stable across cntlrs, so hosts see one device. The
  same constant is the model of every side export and every transfer
  subsystem the agents build, and the MN of the cdc's Identify
  (`dnagent.md` DN10; `cnagent.md` CN17; `cdc.md` NP7), so the value cannot
  drift between them.
* **[D3] Empty destination td.** A clone's destination td must never have
  been written before the clone (the precondition of Clones). The source
  bitmaps mark the regions the source never wrote, and the primary
  discards those regions on the dm-clone (Bitmap push protocol), which
  marks them copied without copying them, so each such region then reads
  the destination's own blocks — zeros only in a thin device never written.
  The control plane cannot verify it cheaply; it is a documented contract,
  satisfied trivially by creating the td right before `CreateClone`.
* **[D4] Three fixed ANA groups per port.** Every agent's single port
  carries exactly three ANA groups, created at port setup with fixed ids
  and states dnv never uses as a transition — every port converge
  re-asserts the fixed state (`EnsurePort`), and every ANA move rewrites a
  namespace's "ana_grpid", never a group's state: `AnaGrpIdOptimized`
  (optimized; nvmet's always-present default group),
  `AnaGrpIdNonOptimized` (non-optimized) and `AnaGrpIdInaccessible`
  (inaccessible), constants of `common/constants.go`. Moving a namespace by
  rewriting its "ana_grpid" is safe on a live namespace precisely because
  the target group always exists (a
  nonexistent group id blackholes IO). The fixed set stays far below the
  kernel's per-port cap on ANA groups regardless of namespace count, and
  leaves nothing to allocate, persist (in etcd or locally) or recover after
  an agent restart. A group is nested under its port
  ("ports/{id}/ana_groups/{grp}"), so the ids mean nothing across ports —
  two agents sharing a kernel under distinct `--nvmet-port-id`s get three
  groups each — and nothing across nodes.
* **[D5] Location and unit copies in capacity values.** `DnConf.location`
  and `CnConf.location` are authoritative, and so is
  `DnConf.used_meta_units`; a DN's capacity key's value carries a copy of
  both and a CN's a copy of its location, so that allocator scans stay
  read-only range scans — the location for the failure-domain rule, a DN's
  used units for the free-unit floor of Metadata units, which gives that
  copy's reason. A `location` never changes, and every operation that
  changes an input of the capacity rule, or a DN's used units, re-puts the
  node's capacity key, copies included, inside its own STM
  (`MaintainDnCapacity`, `MaintainCnCapacity`; `dnv-worker.md` MD4).
* **[D6] Health-block payload.** The leg health probe (Group on-leg layout:
  meta region, data region, health block) writes `LegHealthMagic`, the
  writer's `cn_id` and a nanosecond timestamp with a synced buffered write
  and reads the block back with O_DIRECT, both as direct syscalls outside
  the OS client, so no command timeout bounds them: an attempt in flight
  longer than `CnLegProbeStallSeconds` reads as an error, and otherwise the
  leg keeps the result of its last completed attempt (`cnagent.md` CN11).
  Several cntlrs probing the same block concurrently is harmless: the
  content is never interpreted beyond "IO completed".
* **[D7] Push-bitmap durability.** Every received `PushMigrBitmap` and
  `PushCloneBitmap` chunk is persisted as its own file under
  `LocalMigrBmPath` or `LocalCloneBmPath`, and the applied sets reported in
  `bm_info` and `bm_info_list` are derived from the files, so an agent
  restart never forces a re-push — save for a chunk whose own file, or
  whose owner's or that owner's parent's, the restart could not load
  (Common agent rules) — and a re-created dm-clone can re-apply source
  bitmaps locally (Bitmap push protocol, Clone metadata durability). Both
  dm-clone features — `no_hydration` **and** `no_discard_passdown` — are
  mandatory
  on **every** dnv dm-clone, cn clone and dn migration alike
  (`agent/dm.go` builds the table), because a discard must stay
  metadata-only: with passdown enabled dm-clone also remaps the discard to
  the destination device, and passdown is on by default whenever the
  destination's discard granularity is at most one region — which both a
  raid0 over thin volumes (cn) and a dm-linear over a raw disk (dn)
  satisfy. Without it the idempotent re-apply this decision assumes, and
  the Common agent rules' "discarding an already-hydrated region again is
  a no-op", would destroy acknowledged writes: a chunk read from the CN
  thin metadata *before* a host write hydrated region *r* can arrive
  *after* it, and the resulting discard would reach the destination. The
  accepted gap: a clone chunk grown by `AppendCloneBitmap` after its last
  push is re-delivered only while the pushing worker keeps its in-memory
  revision memo (`dnv-worker.md` BM5) — a source bitmap read when Clones
  says never affects correctness, so a missed tail only costs some
  avoidable copying.
* **[D8] Grown clone chunks.** `AppendCloneBitmap` may grow an
  already-acknowledged chunk `(src_slice_idx, bm_idx)` up to its
  `CloneBmChunkBytes` ceiling; the worker re-pushes when it observes growth
  — the memo it keeps for that, and the key the memo is kept under, are
  `dnv-worker.md` BM5 — and a worker change, or a restart of the pushing
  child (`dnv-worker.md` RW14), can leave the shorter version
  at the agent — accepted, because a source bitmap read when Clones says
  only ever costs extra copying, never correctness (Bitmap push protocol,
  Clone metadata durability).
* **[D9] `creation_epoch` in `cluster_id`.** Hashing only the name would
  make `cluster_id` a pure function of a user-chosen string: a cluster
  deleted and recreated under the same name would reuse the whole key space
  and every derived node-local name (`getShortId`, dm names, NQNs), so any
  leftover etcd key or leftover device of the old incarnation would be
  silently adopted by the new one. Mixing in a gateway-stamped
  `creation_epoch` (unix nanoseconds) makes each incarnation a distinct id,
  at the cost of one `ClusterConf` read before any other key can be
  formatted (cluster_id derivation, STM discipline). The epoch lives in
  `ClusterConf` rather than in the key so that `cluster_name` stays the
  user-facing handle and `ListClusters` keeps working off a plain name
  prefix.
* **[D11] Read-only is a CN-only mechanism, never a bdev flag.**
  `SP_LEVEL_READONLY` means "every user-facing namespace serves reads and
  fails writes", and is implemented by reloading each `CnNsDevName` onto a
  dm-flakey `error_writes` table (SpLevel; `cnagent.md` CN16). A
  block-device read-only flag cannot work anywhere in the stack: nvmet
  opens a namespace's backing device for reading and writing, so an
  export's top device fails "echo 1 > namespaces/1/enable" with EACCES when
  it is read-only; and the flag fails no read, write or discard that
  reaches the device as a bio, from a namespace already enabled over it or
  from device-mapper remapping onto it from above, since the block layer
  only warns, once per device (SpLevel). Nor can the DN fail writes as a
  substitute: md superblock and bitmap writes, resync, failover assembly
  and the health probe of Group on-leg layout: meta region, data region,
  health block must keep flowing at every read-only level. Consequently the
  DN has **no** read-only behavior at all — every level below
  `SP_LEVEL_NO_MIGRATION` behaves there like `SP_LEVEL_READWRITE` — and
  hydration is never paused.
* **[D12] Fencing ends in a table reload onto an error target, and any
  suspension before it is bounded.** A path being decommissioned is taken
  out of service by reloading it onto its dm-error: dm-error's map
  function returns "DM_MAPIO_KILL", so the bio completes immediately with
  "BLK_STS_IOERR", which is the correct outcome for a path that is going
  away.

  The migration cutover (Migration) precedes that reload with a **bounded**
  suspension of `SuspendSeconds`, so that IO the old primary still had in
  flight is absorbed rather than instantly failed. This is safe only
  because of the ordering: device-mapper releases a suspended device's
  deferred bios against whatever table is live at resume, and the reload
  installs dm-error *before* resuming, so the absorbed IO is **errored at
  the end of the window, never replayed** onto the side's data. Replaying
  it is the outcome that matters — on a migration source it could land
  after hydration had already copied that region, silently diverging
  source and destination.

  Everything else about a suspension stays hostile, which is why the bound
  is load-bearing rather than advisory. A suspended dm target queues bios
  forever with no timeout and no error path, so (a) any block-device
  scanner that touches it blocks in uninterruptible D state — "exit_aio"
  then makes that task unkillable and the node needs a reboot — and (b)
  `dmsetup remove` on it does not succeed. The dn agent therefore suspends
  nowhere except inside this one window and the apply's pause below, and
  lets no device outlive the window —
  across a restart that finds it suspended, or under a teardown step that
  runs over it — short of a reload that fails and the cases `dnagent.md`,
  Known limits, names; `dnagent.md` DN6 and DN12 are the rules that keep
  the bound. A reload fails closed (`dnagent.md`, OS wrappers — `dm.go`,
  `nvmet.go`, `nvmehost.go`; `cnagent.md` CN16): one whose load fails
  leaves the device suspended on its old table, queueing its IO until a
  later reload or resume of it succeeds, so the bound holds only as far as
  the reloads succeed. The side failover (Failover) has no window at all:
  it reloads onto dm-error directly. The residual exposure is external
  tooling — blkid, an operator's lsblk, or udev on a node that lacks the dm
  rule (Components: invocation reference) — reading a source's linears
  during the window, or longer where that bound does not hold; no dnv agent
  scans block devices, neither running an LVM command ([D13], [D14]).

  An effectively suspended namespace (Namespace suspend semantics) — a
  stored-suspended one, or the origin an `auto_suspend` transfer names
  (Transfers; Transfer + clone = cross-SP live migration) — is not held
  dm-suspended for the life of the suspension, which would be unbounded,
  with no `SuspendSeconds` floor or ceiling, and the one place a
  block-device walker on a CN could wedge in D state. It is **parked**
  instead: its ns-dev reloaded onto the td's dm-error and resumed, the
  namespace inaccessible — with **no cutover window**, because the
  namespace is moved to inaccessible before its own ns-dev is touched
  (`cnagent.md` CN16) and nvmet refuses IO to an inaccessible namespace at
  the target, so a window would absorb nothing but a local scanner's bios;
  the reload's own flushing suspend is what keeps in-flight IO from being
  replayed. One bound on that argument is stated rather than hidden: the
  ANA write is best-effort (a failed "ana_grpid" write is logged and the
  pass continues), so a host racing that failure takes IO errors rather
  than queueing in a suspended device — fail-fast rather than an
  unkillable wedge, and the next converge rewrites the group. A namespace
  whose dm-clone does not serve is parked the same way, its namespace
  moved to inaccessible first, under the same bound (`cnagent.md` CN16,
  CN18). With the park, the CN holds no
  suspension **across** a converge pass at all, short of a `dmsetup`
  command that fails (a park whose load fails leaves its ns-dev suspended
  on its old table, and the sweep then disables no namespace over it until
  a later converge parks it: `cnagent.md` CN16 and CN21).
  What is left there is the snapshot quiesce of `cnagent.md` CN14, a
  suspend bracketed around one per-slice snapshot sequence and resumed
  before the pass returns unless that resume fails — otherwise bounded by
  construction — and the drain before a leg's bitmap read (`cnagent.md`
  CN27), a suspend and resume of each thin device it waits for. On both
  agents the apply of a bitmap chunk also pauses the devices that map the
  dm-clone (Bitmap push protocol, The apply pauses the writers;
  `agent.ApplySkipRanges`), and resumes them before the apply returns,
  short of a resume that fails: bounded the same way.
* **[D13] The DN carries a self-describing dnv disk format; the dn agent
  uses no LVM.** Three reasons keep LVM out. (a) Its label scan reads every
  block device on the node, so any dnv device in a bad state takes the
  whole node's LVM down with it — the suspended-device wedge of [D12] is
  one instance of that class, and [D12] removes only that instance. (b) A
  layout that puts a volume group on a logical volume needs
  "devices/scan_lvs = 1" in the host's "/etc/lvm/lvm.conf"; depending on
  host LVM configuration for correctness is a deployment hazard. (c) LVM
  brings global locks, per-command process spawns and version-to-version
  behavior differences into a converge path that must stay bounded by the
  command timeouts (Common validation). The DN carries instead the format
  of Disk node — a CRC-protected header block, two alternating
  CRC-protected volume-table slots (so a torn write can only damage the
  older copy), a fixed clone-metadata slot area and an extent area at
  `DnDataOffset` — all read and written natively in Go: read past the
  page cache through the `OsClient`'s `ReadBlockDirect`, the check round's
  header read and a load of the table alike, and written through its
  `WriteBlock`, which ends with a sync (`dnagent.md` DN18). A side is one aggregate
  dm-linear `DnSideName` concatenating the side's extent runs, and a
  migration's dm-clone metadata is a slot plus a wrapper dm-linear
  `DnMigrMetaDmName`. **The on-disk volume table, not the agent's local
  store, is authoritative for extent placement**: converge is
  lookup-or-allocate, so a node that loses `--local-store` but keeps its
  disk recovers exactly the layout it had — which is also why the agent's
  orphan sweep is driven by the DN's authoritative `side_pointer_list` and
  never by "this side has no local state" (`dnagent.md` DN6). A disk
  already formatted for a different cluster, dn or `extent_size` is
  refused, never overwritten (as pvcreate refuses a foreign physical
  volume), and that refusal is enforced at the metadata layer: an
  unconfirmed disk rejects every mutation, because a failed `SyncupDn`
  does not stop the `SyncupSide` calls that follow it (Common agent rules;
  `dnagent.md` DN5). The format changes by one rule. A field joins
  `DnDiskHeader` or `DnDiskTable` with no new format version only where its
  zero is the right reading in a record an older build wrote; renumbering a
  field, giving a field the number of a removed one, removing a field whose
  absence changes the meaning, changing what a field means and changing a
  layout constant each take a new version. A disk keeps the version it was
  formatted with for its whole life: the header is written once, at the
  format, and a build writes a disk's volume table in that disk's version.
  So a build reads every version that a disk the build before it served can
  carry, which is every version written since the last release whose notes
  said that disks are made again, or its own release notes say that disks
  are made again; a disk of a version the build does not read is refused,
  never formatted over (Disk node). A rewrite of the volume table
  keeps every field the build does not know, in the table and in each
  record, as it read them (`dnagent.md` DN5). Reason: a disk node's disk
  holds the data of every side on it, so a build that cannot read it takes
  that data away from every pool with a leg there unless the disk is made
  again first; and a field whose zero reads as a wrong but valid state in an
  older record could have a serving side zeroed again, or a side never
  zeroed served.
* **[D14] The CN uses no LVM either; a clone's dm-clone metadata lives on
  DNs.** A volume group would bring onto the CN exactly the failure class
  [D13] (a) keeps off the DN: a bare vgs or lvs label scan reads every block
  device on the node, and a CN holds error targets, md members and
  multipath legs with no usable path, and can hold suspended devices, which
  wedge an LVM scan in unkillable D state ("exit_aio";
  "ignore_suspended_devices" and "global_filter" do not help) — while the cn
  agent would run those scans on every converge and every read its check rounds
  start. The reasons: the [D13] (a) label-scan class is eliminated rather than
  mitigated, lvm2 is one dependency fewer, and CN naming is as deterministic as
  everything else. A clone keeps its dm-clone metadata on its clone meta group
  (Terminology and object model), a group of the pool on DNs that the primary
  assembles as it does a slice's group and gives the dm-clone as its metadata
  device (`cnagent.md` CN18), and the CN holds none of it. Reason: a clone's
  metadata must outlive the CN that runs its dm-clone, since a failover, a
  cntlr replacement, a CN reboot and a lost CN each hand the clone to a build
  that can go on with the copy only from what that metadata holds (Clone
  metadata durability). The destination thin pools' maps cannot stand in for
  it: where one block of a slice's thin pool holds parts of several dm-clone
  regions, as wherever a pool of more than one slice has a stripe smaller
  than its block, a copy or a
  host write into one region maps a block that other regions share, so a
  rebuild that read "mapped" as "copied" would mark those regions copied
  without a copy, and they would read the destination's zeros where the source
  holds data, with nothing to show it.
* **[D15] The tenant promise rests on dm-thin; a new side is zeroed where
  the design assumes zeros, behind a `provisioned` gate;
  `RES_STATUS_PROVISIONING`.** A host reads a pool's data only through the
  pool's thin devices, and dm-thin is what keeps another pool's bytes from
  it (System overview): a thin device returns zeros for a block it has not
  provisioned, and dm-thin writes a block it provisions whole — zeros
  around a write that covers only part of it — before a host can read any
  of it. dnv's thin pools therefore never skip block zeroing: the pool
  table carries no feature argument but "no_discard_passdown" while a leg
  of the slice has two sides, never "skip_block_zeroing", so dm-thin's
  default holds (`cnagent.md` CN13 builds the table), and a pool
  that skipped it would hand a host whatever a recycled extent holds
  around a partial write, as the cn suite's isolation case shows on the
  lab's kernel over legs that hold old bytes (`cnagent_integtest.md`,
  Cases, isolation).
  What a recycled extent holds stays in a leg's data region, where no pool
  reads it, as long as every copy below the pool carries each block the
  pool has written: a migration skips only regions no pool block maps,
  which is why Migration says when the worker reads a leg's bitmap, a
  forced finish of a migration before its copy is whole and a forced
  cancel of one after its cutover break the condition for its leg
  (Migrations), and a
  forced start from an older copy breaks the condition for its group
  (Known limits). Root
  on a node can read those bytes from the raw leg, as it can read anything
  on its node, and the promise does not cover that (Known limits). Zeroing
  serves only the places where the design assumes zeros: a slice's meta
  group's side is zeroed over its whole leg span, and a data group's side
  over its meta region and first data block (Side provisioning protocol
  says why, and what a clone meta group's side has to zero), with
  `blkdiscard --zeroout` before its first export. A trim cannot
  deliver those zeros: `blkdiscard`
  does not imply zeros (the kernel does not promise that a discarded
  region reads as zeros, and NVMe's read-zeroes after deallocate is
  optional). The progress is a byte count on the authoritative volume
  table ([D13]), gated by the control-plane-visible `Side.provisioned`
  flag that the sp worker flips once the agent reports the zeroing
  complete (Side provisioning protocol; `dnv-worker.md` RW18). The rest of
  a data group's side is never zeroed: no pool reads a block of it before
  writing the block whole, and zeroing it would write every extent of
  every new side. Nor is a tail: old md formats and some partition and
  file-system signatures sit at the end of a device, and a recycled extent
  at the end of a new side may hold one that a host wrote into a thin
  device of an earlier pool. No reader of a leg acts on one: the agent's
  mdadm commands that read a member's superblock name dnv's format, whose
  superblock sits in the meta region (`cnagent.md` CN12, The superblock
  format), the agent reads that place itself, and the node's udev rules and
  settings keep the system's own md assembly off it (Components: invocation
  reference). A host of a running
  pool can write the same at any time, so zeroing a tail would close
  nothing the format does not, and one zeroed prefix per side keeps the
  tracking simple. Resources deferred
  while a side underneath them zeroes report `RES_STATUS_PROVISIONING` —
  *healthy, not ready, no action needed* — which **never** sets
  `err_epoch`; `ERROR` means *needs intervention*, which is why a missing
  record at `provisioned` true (data loss on a lost or foreign disk) stays
  `ERROR` and feeds Automatic reactions rather than looking transitional.
  The zeroing runs in the background, off the agent's locks and under the
  ordinary command timeouts (Common validation; Side provisioning
  protocol; `dnagent.md` DN9); a synchronous zeroing inside one
  `SyncupSide` is not an option, because the side of a slice's meta group
  is zeroed over its whole leg span and a node-read holder plus one queued
  `SyncupDn` writer would freeze the whole DN agent. The meta-region
  zeroing is also what lets the group assembly take a leg without a
  superblock for a fresh side, and dm-thin's whole-block writes are what
  let it create that array clean over data regions that differ
  (`cnagent.md` CN12); a meta group's whole zeroing is what gives a fresh
  pool a metadata device that reads zero (`cnagent.md` CN13).
  The gate covers a clone's clone meta group as it covers a slice's
  groups: the primary builds the clone — its group's array, its dm-clone,
  its source connection — only once every side of the group's `leg_list`
  is provisioned, and until then, below `SP_LEVEL_NO_CLONE`, the clone's
  two rows report `RES_STATUS_PROVISIONING` and the destination td's
  namespaces are deferred with it (`cnagent.md` CN16, CN18); at that
  level and above the level wins: the rows report it, and the group
  defers no namespace (`cnagent.md` CN9, CN19). Reason: dm-clone formats
  new metadata only over a first data block that reads zero, and a group
  assembled over a side still zeroing could hand it a recycled extent's
  stale superblock there; dm-clone then writes each metadata block before
  it reads it, which is what lets the group's array be created clean as
  a data group's is (`cnagent.md` CN12).
* **[D16] Failover fencing has no epoch; safety = per-side fence-first flip + md
  arbitration, ordered by the fence round.** Among the nodes a failover
  moves — the cntlrs and the sides — the only coordination is the
  revisioned fan-out of sp role, unordered among the sides but for one
  order: in each RAID1 group the fence-last leg's sides last
  (`dnv-worker.md` RW24); toward hosts the failover also withdraws the
  old primary's address from the discovery records ([D18]). The fan-out
  comes in three waits, each bounded in time: the demotion hold, the fence
  round and the sides-first hold. The demotion hold hands the
  old primary its demotion first and holds the sides and the other cntlrs
  until it reports the demotion applied, for `DemotionHoldTimeout` at most
  (`dnv-worker.md` RW22): an old primary that applies its demotion within
  the bound moves its namespaces to ANA inaccessible before any side
  fences it, so hosts queue their IO instead of failing it, and for an
  unreachable one the bound is what a host that follows the discovery log
  needs to drop the withdrawn path (`dnv-worker.md` RW22 says how it is sized).
  The worker judges no reachability: an old primary that answers ends the
  demotion hold early, and one that never answers uses up the bound its hosts
  need. The
  sides-first hold then keeps back the cntlrs' requests until every side
  it waits for has reported the revision applied — every side the worker
  drives but retired sides, which no cntlr connects, and those the
  fan-out's load of the pool found unhealthy (`dnv-worker.md` RW14) — for
  one `cntlr_interval` at most, which mitigates three races: a promotion
  outrunning the sides' ANA flips, a cntlr's connect outrunning a new
  side's export, and a leg removal's disconnect on a CN overlapping the
  disk node's unlink of that side's export. It leaves
  out a side found unhealthy because waiting for one that does not answer
  would hold every change of the pool for the whole bound and let a
  failover fire inside the wait, while the wait only narrows; a side so
  found that answers after all loses only that narrowing. Neither the
  demotion hold nor the sides-first hold is a correctness dependency: at
  each bound the next requests go whether the awaited reports came or not,
  and nothing below relies on them. The fence round's order is part of the
  arbitration below, and its bound is a gap Known limits states.
  Correctness rests on two things (Failover, "Make sure all groups are
  available"): each DN converges its side's old-primary-to-dm-error and
  new-primary-to-side-device reloads in one pass, the fence first, and
  opens the new primary's path only once every other dm-linear of the side
  is proven fenced, so one leg never has two writers (`dnagent.md` DN10);
  and
  mdadm's assembly rules arbitrate across legs — a stale leg whose
  superblock claims a clean full array will not start degraded alone, and
  event counts plus resync direction repair divergence once both legs
  return. That arbitration needs md's record of a failed leg to reach a
  surviving leg, or the leg that took a write to be the one the start
  copies from: a fence can cut the record off while an old primary that
  still serves acknowledges a write, and the start then resyncs from the
  lowest in-sync slot. So the sides are fenced in two rounds, in each
  RAID1 group the leg of that slot, the fence-last leg, last
  (`dnv-worker.md` RW24): every write md acknowledged is on the fence-last
  leg, whose record wins when it lands and whose copy the resync spreads
  when it does not. The loss stays possible in a group whose fence no
  round orders, because its fan-out runs none or the coordinator has no
  fence reading of the group, from a report or the group's record; where
  a side of the round is fenced late, as one that misses its check rounds
  and still serves; and where md has brought a member into sync in a
  lower slot since the group's fence reading (Known limits, A failover
  while the old primary serves can lose an acknowledged write). md's assembly behaviour is
  therefore a load-bearing external dependency. The cn suite's redund
  case asserts two parts of it on the lab's mdadm (`cnagent_integtest.md`,
  Cases): mdadm refuses to start an array from one leg whose superblock
  still counts a clean full array, and once both legs are back a block
  only the newer leg holds reads as that leg's. Only
  `integtest/md_fence_order.sh` pins another part, which the fence round
  rests on: a start from equal superblocks copies the member in the
  lowest slot. That script is run by hand on one lab guest and by no
  suite (`layout.md`, Directory tree). On a node the node check reports the
  kernel's series and mdadm's version against the tested ones, and its md
  replay asserts the refusal, the start of a survivor and the newer leg on
  a spare machine with that node's mdadm and kernel (`dnagent.md` CM5); the
  slot-0 copy stays pinned by the script alone (Known limits). For a host
  that follows the discovery log, the demotion hold and the withdrawal close
  both edges of a failover: an old primary that applies its demotion within
  the demotion hold is inaccessible before the fence, and one the worker
  cannot reach is off the host's paths before it, save on a node of the
  Kubernetes driver, which drops it only once it holds a path to a listed
  cntlr that shows the volume's namespace (`csi.md` CSI15). Three costs
  are accepted.
  Every failover of an old primary that does not answer, a dead CN's
  among them, spends the demotion hold's bound before its sides are
  told, and its new primary comes up that much later. Every failover or
  replacement of the primary whose coordinator has a fence reading of a
  RAID1 group spends the fence round, the round trip of the slowest side
  it waits for, `FenceRoundIntervals` `cntlr_interval`s at most and
  nothing for a side
  whose latest check round got no answer, before the fence-last legs'
  sides are told, and its new primary comes up that much later too. And an old primary
  still on a host's path at the fence that has not applied its demotion —
  the residual cases of Known limits — returns DNR
  internal errors that host multipath does not fail over from, so
  applications can see EIO until it applies its demotion or is stopped.
  Closing that residue takes a fencing epoch checked on the data path (NVMe
  reservations, or a per-revision gate at the side exports).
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
  failover and its cntlr replacement (sp role, Automatic reactions). Each
  writer sets the whole list from the cntlrs its own transaction reads, in
  `cntlr_id_list` order, and never adds or drops a single address, so no
  interleaving of writers can leave a list the rule does not give; a
  gateway writer puts a missing entry back, and a worker writer leaves it
  missing (Cntlrs). The reasons: a serving primary is never taken away from
  hosts, so a primary with an error that no failover fixes keeps its path
  and the IO it still serves; the health epoch exists already, so the rule
  needs no new field; and the rule names exactly the standbys the failover
  may elect (`dnv-worker.md` AR5), so a host that follows the records
  holds a path to every cntlr that can become its next primary and to no
  standby that cannot.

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
  optimized, possibly over legs the sides have fenced (`dnv-worker.md` HL2).
  An enabled standby leaves the records when its `err_epoch` is set and
  returns when it is cleared: hosts drop and re-add a path that is ANA
  inaccessible anyway, with IO untouched, and nothing damps that churn,
  which shows in the worker's health records and points at the sick standby.
  An enable lists a cntlr at once only when it is the primary or its
  `err_epoch` is zero, and any other at the worker's next clean verdict on
  it. A health write still bumps no revision (Revision keys and the sync
  fan-out): dnv-cdc watches the `CdcEntry` keys themselves, and no agent's
  desired state moves.
* **[D19] Hosts reach only the controller nodes' NVMe/TCP ports and the
  cdc; every other port of dnv sits on a back network.** The host network
  carries what a host uses: its discovery connections to the cdc and its
  paths to the controller nodes' nvmet ports. A controller node's one
  nvmet port also carries its transfers (Controller node, common), so the
  primary of a cloning pool reaches a transfer's controller node over the
  host network, and any other clone source where that source sits
  (Clones). The back network
  carries the rest, in two parts a deployment may split or join: the leg
  network, where every cntlr, primary and standby, connects its legs on
  the disk nodes' nvmet ports (Primary cntlr, Standby cntlr) and a
  migration destination connects its source (Migration), and the control
  network, where `dnvctl` and the CSI controller plugin dial the gateway,
  the gateway and the workers dial the agents' gRPC endpoints, and the
  gateway, the workers and the cdc dial etcd. The reason: nothing in dnv
  but nvmet's allow-lists checks a caller. The gateway, the agents' gRPC
  servers and etcd take any client (Known limits), and a side subsystem
  admits a `CnHostNqn` that anyone who learns it can claim (NQNs), so the
  network alone keeps a host, and a tenant with root on one, from
  rewriting desired state or reading and writing raw legs; the host
  network is the one a tenant's machine sits on, and it needs no more
  than a host uses.

  The consequences. Every address a peer dials is either a record written
  at create (`DnConf.nvme_tr_conf`, copied into each `Side.nvme_tr_conf`;
  `CnConf.nvme_tr_conf`, copied into each `Cntlr.nvme_tr_conf` and the
  discovery records; a node's `addr_port`), which no call changes, or a
  flag of the dialer (`--gateway-address`, `--etcd-endpoints`,
  `--cdc-addresses`), or, for a host's cdc, the host's own settings; a
  clone's `src_tr_conf_list` is the one address a call changes (Clones).
  No dialer binds a source address or an interface (`NvmeHost.Connect`,
  the node plugin's connects, the gRPC dials), so on a machine on two
  networks the routing table picks the network, and since Linux takes a
  packet for any local address on any interface, a listener bound to a
  back address answers a packet that arrives on the host interface: such
  a machine filters its input by interface, and forwards nothing from the
  host network to the back network, which no host may route to. The
  hosts dial the cdc and the cdc dials etcd, so every machine that runs
  the cdc, alone or beside the gateway or etcd, is on both networks
  (`cdc.md`, `cmd/dnv-cdc`). A node that runs a dn and a cn agent gives
  each its own nvmet port, a distinct `--nvmet-port-id` and transport
  address (`dnagent.md` CM2), since hosts reach the cn agent's port, and
  the default port the two would co-own (Disk node) exports the sides on
  that address. The CSI controller plugin's machine is on the
  control network, since it dials the gateway (`csi.md` CSI7). In
  Kubernetes the hosts are nodes, and the example network policy is what
  keeps a tenant's pod off dnv (`csi.md` CSI20): where the cluster's
  network software masquerades a pod's connection to another machine with
  its node's address, as k3s's flannel does, a firewall cannot tell a
  tenant's pod from the driver's, and where it keeps the pod's address, a
  rule on the gateway's machine that refuses the pod network refuses the
  controller plugin too, whose pod is on that network
  (`deploy/controller.yaml`). The rule is the deployment's: no
  dnv program sets a firewall rule or checks an address.
  `deploy/nftables/dnv-filter.nft` is the example table, and the
  procedure is the operations doc's (`operations.md`, The networks).

## Known limits

These are the limits of the design, each with its mechanism, stated so
that scale, recovery and security expectations are explicit rather than
discovered. Whether dnv accepts a limit or fixes it, and its state, is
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
  keys and the sync fan-out).
* **One more fan-out per td creation.** Every created flip bumps `SpRev`
  (sp role, `dnv-worker.md` RW19), so creating a td costs two full fan-outs
  of the SP instead of one; batching the flip keeps bulk creation at one
  extra fan-out per reply, or per `MaxFlipCreatedPerTxn` tds for a reply
  that completes more.
* **Each count of a pool grows something.** The worker holds one check
  stream per object it owns (Check streams). A controller node holds one
  NVMe/TCP controller per leg path of each cntlr it hosts and, on a
  primary, one per transport of each clone's source, and a disk node one
  per migration it is the destination of. Per cntlr a controller node
  builds one nvmet subsystem per subsystem, one nvmet namespace per
  namespace, and an nvmet subsystem with its namespace per transfer; per
  side a disk node builds one dm device, and one dm-error, one dm-linear
  and one nvmet subsystem per cntlr of the side's pool, and a migration
  adds a dm-linear and an nvmet subsystem on its source side's disk node
  and a dm-clone and its metadata wrapper on its destination's (Disk
  node). The cntlr syncup and the pool get reply grow with the pool's
  groups and legs, and the cntlr report with them, with the thin devices
  times the slices and with the migrations, two path rows each (Live-state
  reporting); every dnv gRPC server and client takes messages
  up to `GrpcMaxMsgSize` (`grpc.md`, Wiring), and unit tests hold the three
  under it at the limits of Cardinality limits and Common validation, the
  widest page of the status read too, whose rows a cap per pool and the
  node ceilings bound, save the worker rows, one per registration that
  reads gone, which only the registry's keys bound, so the test sizes
  `MaxListCnt` of them per role, since every observer deletes a
  registration it commits dead (`dnv-worker.md` VW6; Clusters,
  GetClusterStatus; Worker registry), the restore check's two replies for
  an agent that holds two controller nodes of the cluster, as a forced
  delete and a create at the same address leave it while the agent's
  local files stay, each further such delete adding a held node past that
  bound (Controller nodes, CheckControllerNodeRestore), and the reply of a
  cntlr's inspect call, the report beside an entry of block counters per
  leg and per namespace device (`cnagent.md` CN23), whose error texts the
  agent cuts to `IoStatErrorMax` so that it fits with the rows' text,
  which with every text beside the rows the agent cuts to `AgentTextMax`
  (Live-state reporting). Two parts have no such limit: a bitmap read's reply, which
  grows with the blocks it asks for, so a caller pages through a large
  volume (Bitmap reads), and a leg's, which the worker reads whole and
  which fails once it passes `GrpcMaxMsgSize`, a leg of more than
  `MaxMigrBmCnt` times `MigrBmPieceBytes` bytes of bitmap (`dnv-worker.md`
  BM7).
  One etcd request grows with the slices and clones it writes; the widest,
  the worker's write of `array_made` over every slice and clone, a little
  above a provisioned flip over every slice, sizes `EtcdMaxRequestBytes`
  (`dnv-worker.md`, Constants this document owns).
* **No measurement backs the IO queue cap's default.** Every
  path to a subsystem holds one TCP connection per IO queue, and an agent
  caps the queues of each subsystem it links at `NvmetQidMax` unless
  `--nvmet-qid-max` says otherwise (`dnagent.md` SH32). No host with many
  CPUs has been measured for it: one volume's IO from such a host may
  want more queues per path, and a node with many paths fewer; an
  operator who measures sets the flag. A subsystem linked before the cap
  changed keeps its old cap until it is unlinked everywhere or removed.
* **A pool's IO hints are held to what a controller node takes, at a
  price.** dm-stripe reports the stripe as a device's smallest efficient IO
  and the stripe times the slice count as its optimal IO, and nvmet passes
  both to the host, which sets its read-ahead to at least twice the optimal
  IO and, where the optimal IO is over its own default largest request,
  lets one request grow to it; a filesystem maker takes its alignment from
  the same hints. nvmet over TCP refuses a command whose data is longer
  than `MaxNvmeTcpCmdBytes` with the status "Data SGL Length Invalid" and
  logs "failed to map data", on every kernel that carries the upstream
  bound of a command's data length, and the lab's kernels have no port
  setting that would tell a host a smaller largest transfer. Seen in the
  lab: a command at the bound passes, one block more is refused. So a
  pool's stripe times its slice count is held to the bound (Common
  validation, the stripe's product), and a clone's dm-clone too (Clones).
  The price: a pool whose slice count times its cluster's stripe is over
  the bound takes a stripe below its cluster's, and so below its own block
  wherever that block is at least its cluster's stripe, as at the
  defaults; there a whole block a host writes is split over slices,
  dm-thin's skip of the zero fill of a block written whole is lost
  ([D15]) and first writes cost more, and a discard frees a block only
  over a longer host range (the discard entry below). A stored
  pool whose product is over the bound keeps it, since a stored geometry
  never changes (Common validation): its hosts send reads and writes its
  controller nodes refuse unless each host holds the largest request
  (`max_sectors_kb`) of every path device of the pool's namespaces to the
  bound, which the multipath head's setting alone does not do (seen in
  the lab; the operator's steps are `operations.md`, A pool made before
  the stripe bound); and a clone into or out of it is refused wherever
  its dm-clone would report more (Clones).
* **A pool made before the block's bound keeps a block over
  `MaxNvmeTcpCmdBytes`, and no migration moves its legs.** A migration's
  dm-clone on the destination disk node has the pool's block as its region
  (Migration) and so reports an optimal IO size of at least one block
  (Clones), which its export passes to the controller node's leg path;
  that path then lets one request grow to the block, past the bound. Read
  in the kernel's sources, not seen in the lab. So the block is bounded at
  create (Common validation, the block's bound), and a pool stored before
  the bound keeps its block, since a stored geometry never changes:
  `CreateMigration` refuses every migration of one of its sides and
  `CreateClone` every clone into it. No call then moves a healthy leg of
  such a pool in place, to leave a slow disk or to empty a disk node,
  since a repair replaces only an unhealthy leg, or one of another
  identity, and a `RedundNone` pool has
  none; the operator moves the pool's volumes into a new pool within the
  bound by a transfer and a clone instead (`operations.md`, A pool made
  before the block bound). A cluster that stores a block over the bound
  refuses every pool create that names no block, the CSI driver's
  included.
* **A record stored before a request rule keeps what the rule refuses.**
  No call changes a cluster's extent size, a node's address, a namespace's
  `ns_idx` or a clone's `src_ns_idx`, and no reader judges them again but
  the cn agent, which builds no clone whose stored `src_ns_idx` names no
  one namespace (`cnagent.md` CN18) (Common validation). An extent size that is not a whole number of sectors
  builds a side of one run of extents, but a side of two or more runs can
  floor its runs to sectors on their own and sum a sector or more short of
  the side, as the size and the runs' extent counts fall, so the disk
  node's upper tables of the side are longer than it, which the kernel
  refuses, and the side is never provisioned. A size that is a whole number
  of sectors but not of `DnExtSizeUnit` builds every side, its runs off the
  4 KiB physical blocks. A node whose `tr_type` is not `tcp` cannot be
  connected to, as a disk node, and has its discovery entries skipped, as a
  controller node (`cdc.md` DS3), as has one whose `adr_fam` is neither
  `ipv4` nor `ipv6`; such a node is deleted and created again. A clone
  source whose stored `src_tr_conf` names a `tr_type` other than `tcp`
  fails every connect until `UpdateCloneTrConf`, which judges the new conf,
  replaces it. A namespace at `NvmeNsidAll` is made by no nvmet, so its
  rows read an error until `DeleteNamespace` removes it. A clone stored
  with a `src_ns_idx` of zero or `NvmeNsidAll` is built by no cn agent,
  which names the number in the clone's target row (`cnagent.md` CN18);
  such a clone is deleted and created again (Clones, CreateClone), and a
  dm-clone an older build's primary built over it copies on until its
  primary moves, its node restarts or a level step takes clones down. Read in the code, not
  seen in the lab.
* **A disk whose best or minimum IO size is over `MaxNvmeTcpCmdBytes` can
  be sent commands its disk node refuses.** A side's dm-linear takes the
  disk's best and minimum IO size, as a hardware RAID volume's stripe can
  set them, nvmet passes both to the controller node's leg path, and that
  path then lets one request grow to them, past the bound. No rule refuses
  such a disk: the node check of a disk node warns for one (`dnagent.md`
  CM5). Read in the kernel's sources, not seen in the lab.
* **A CSI volume costs the cluster a pool** (`csi.md`, The volume model).
* **A RAID1 pool needs as many disk nodes per slice at create as its meta
  and data groups have legs together.** `CreateStoragePool` puts every leg
  of the pool on a disk node of its own, through a black list that grows
  with every pick (Per-operation allocation), and each slice has a meta
  group and a data group of `MaxAllocLegPerGrp` legs each under
  `RedundMdRaid1`, so a cluster with fewer disk nodes than the pool has legs
  is refused `RESOURCE_EXHAUSTED` whatever its disks hold. The legs of each
  group need as many `location`s, and a disk node's default `location` is
  its machine (Disk nodes), so the disk nodes of one machine, all created
  with no `location`, place no RAID1 pool at all, whatever their count;
  the refusal counts the disk nodes with room it found in distinct
  locations, against the legs a group needs.
  `GrowSlice` and
  `CreateClone` black-list no disk node of the pool's — a grow's black list
  is the request's own selector and nothing else, a clone's is empty — and
  spread the one new group's legs over distinct disk nodes through the
  candidate scan's one-per-location rule (Finding DN candidates), so a
  grown group or a clone meta group may share disk nodes with the pool's
  other groups.
* **A RAID1 pool survives the loss of fewer disk nodes than a group has
  legs, and not every loss of as many.** Under `RedundMdRaid1` a group's
  legs sit on as many disk nodes, so no disk node holds more than one copy
  of a group; losing every leg of one group loses that slice's thin pool,
  and with it every thin device of the pool, since every thin device is
  striped over all slices (Primary cntlr). The sets of disk nodes whose
  loss does that are at most the pool's group count, one per group, so for
  as many failures as a group has legs, drawn at random among N disk nodes,
  the chance is at most that count over the number of such sets N disk
  nodes hold; a repair whose copy ends between the losses restores the
  redundancy (Repair). The same holds for machines as long as each
  machine's disk nodes share one `location`, the default (Disk nodes): no
  allocation round puts two legs of one group in one `location`, but a
  repair or a migration can (below).
* **A primary can share a machine with a leg.** `CreateStoragePool` keeps
  the legs out of the first primary's `location` only as a first
  preference (Per-operation allocation, CreateStoragePool — DNs): a group
  that tier 1 leaves short takes a leg in that `location` at tier 2, as
  every group of two legs does on a cluster of two machines that each run
  disk nodes, and a pool the preferred scans refuse is placed by the plain
  scans, which keep no `location` out. Nothing else keeps a leg and the
  primary apart: a failover makes a standby primary wherever the legs are
  (`dnv-worker.md` AR5), and a cntlr replacement (`dnv-worker.md` AR7), an
  operator's `CreateCntlr`, a grow, a clone's clone meta group, a repair
  and a migration each place by their own rules, which keep a cntlr out of
  the other cntlrs' `location`s and a leg out of its group's, never one out
  of the other's (Per-operation allocation). A controller node whose
  `location` no disk node shares gives the preference nothing to keep the
  legs from: one created under a rack name its machine's disk nodes do not
  carry, or one v0.1.0 created with no `location`, whose `location` is its
  `addr_port`. When one machine holds a pool's primary and a leg of a
  group and stops, the surviving leg's superblock still counts a clean
  full array, so a new primary's assemble of that group is refused, and
  the pool waits for the machine to come back or for an operator's forced
  start ("Make sure all groups are available"; [D16]).
* **With fewer machines than a group's placement needs, a repair or a
  migration can put two legs of a group on one machine.** The new leg of a
  repair and the destination of a migration keep out of the group's
  `location`s at tier 1 only (Per-operation allocation): when no other
  `location` has a disk node with room, tier 2 places them in one the
  group holds. With the machine as the default `location` this tier is
  reached whenever the cluster's other machines are full, and the group
  then loses both legs with that machine. Two machines that report one
  host name, their nodes created with no `location`, are one location,
  which reaches this tier sooner: the new leg can then land on the machine
  of the group's surviving leg where distinct names would have offered the
  other machine (Disk nodes). The cntlrs of a pool, at its
  create and at a cntlr replacement, can share a machine the same way.
* **The status read sees only what etcd and the primaries hold.** It calls
  each pool's primary and a migration's destination alone (Clusters,
  GetClusterStatus), so a standby's or a side's own trouble shows only once
  the worker sets its health epoch; a worker that is gone shows only as a
  hint by the gateway's clock at the default vote interval, since the
  registry's epochs decide nothing (Worker registry); no record holds the
  time of a repair, a migration, a clone, a lost record or a refused grow,
  so their rows carry no age but a report row's; a subsystem whose row on
  the primary reads `PENDING` while a host taken off its list keeps its
  connection gives a row but no health epoch, so no reaction follows,
  though a converge that leaves the row so has made the subsystem dark on
  the primary, save a namespace whose move failed (`cnagent.md` CN33,
  Known limits); and a pool shows at most
  `MaxStatusRowPerSp` rows, with a count of the rest. Its bounds are per
  request (`gateway.md` GW20): a read holds up to `StatusFanOut` primary
  reports at once, each as wide as a cntlr report at the limits, so reads
  that run at once add up, and a read loads every pool of its page as the sp
  worker's fan-out loads it, node records included (`dnv-worker.md` MD3).
* **Nothing limits recovery load across pools.** The reaction pass takes
  one action per pool per interval and holds nothing across pools
  (`dnv-worker.md` AR2): a dead disk node starts a repair, a full copy onto
  a fresh leg, in every `RedundMdRaid1` group whose leg it held, and a dead
  controller node fails over every primary it held, each pool's at about
  the same time. The agents write no md speed limit, so md's limits alone
  control the copies' speed: the kernel's "dev.raid.speed_limit_min" and
  "dev.raid.speed_limit_max" sysctls, which an array's own
  "md/sync_speed_min" and "md/sync_speed_max" override until the array
  stops. Read in the kernel's md source.
* **The agent node lock has head-of-line blocking.** A pending node write
  (`SyncupDn`/`SyncupCn`) blocks every new node-read acquisition behind the
  slowest in-flight object converge; a `SyncupCn` that only adds cntlrs
  takes the node read lock and is no node write, save while the store's
  latest save failed or once it no longer only adds cntlrs under that
  lock (`cnagent.md` CN7). Converges are bounded per command
  (Common validation) wherever the command's child can be killed; one
  blocked in an uninterruptible kernel wait is not (Common validation), nor
  is an in-process sysfs, configfs or device access once its syscall has
  started (`dnagent.md` SH15), the discards of a chunk apply included,
  which wait for the kernel as long as it takes (`osclient.md`,
  DiscardRanges). The cn sweep's `nvme disconnect`, whose
  delete can wait out the kernel's admin timeout, runs off the locks for
  that reason (`cnagent.md` CN10 and CN21); the disconnects that still run
  under a lock are each role's own limit (`cnagent.md`, Known limits;
  `dnagent.md`, Known limits). On a node where many commands run to their
  timeouts, one sick object can delay every other object's converge by up
  to a whole converge pass, and while a node write that marks the node
  waits the agent starts no background read (`dnagent.md` SH30), so the
  observation of every object it holds ages meanwhile and can grow too
  old (`dnv-worker.md` HL7). A `SyncupDn` or `SyncupCn` that the worker
  re-sends at the revision the agent holds keeps no read of a side or a
  cntlr from ending (`dnagent.md` SH30). What bounds it: object locks keep
  steady-state concurrency, and the zeroing loop's try-acquire rule
  (`dnagent.md` DN9) keeps the one long-running background writer out of
  that queue.
* **No thin-metadata repair path is specified.** Pool metadata is redundant
  at the block layer (meta groups can be `RedundMdRaid1`), and a primary
  runs "thin_check" before it loads a pool whose metadata carries dm-thin's
  needs_check, which dm-thin sets after a failed metadata operation, and
  clears the flag when the check passes (`cnagent.md` CN13, The
  needs-check mark): a loaded pool that reads `RES_STATUS_ERROR` with
  `RES_REASON_POOL_NEEDS_CHECK` comes back writable after a failover. There
  is no "thin_repair" flow: metadata that "thin_check" refuses reads
  `RES_REASON_POOL_META_DAMAGED` on every primary, which no failover cures
  (`dnv-worker.md` HL2). Metadata so
  corrupt that dm-thin cannot open the pool fails the pool's build on every
  primary, a row of the cntlr's own with no reason, and corruption found while the pool runs,
  whose needs_check write fails, reads `RES_REASON_POOL_FAILED`; either way
  each primary that reads the corrupt metadata meets it again, and only `dnv-worker.md` AR5's and AR7's
  second refusals bound the failovers and replacements it costs. Each is an
  operator-intervention event with no steps written: `operations.md`,
  Repair a thin pool's metadata, says to stop at damaged metadata, and its
  steps, the pool's level stepped down to the one that builds no thin pool
  and back, serve a pool with the flag whose primary does not move, the
  primary's own check running at the step back. Tried in the lab on a pool
  of one meta group whose data group broke under a commit
  (`cnagent_integtest.md`, Cases, thinrepair): at the level that builds no
  thin pool the meta group's array holds the whole metadata, its
  superblock carrying the flag; with one byte of the superblock's unused
  tail changed, the step back left the pool unloaded and its row
  `RES_REASON_POOL_META_DAMAGED` after three refusals; with the superblock
  put back, the step back checked the metadata, cleared the flag and
  brought the pool back writable with the data its last commit held.
  Metadata damaged past its superblock is not tried.
* **The fabric is trusted.** dnv authenticates no user and no host beyond
  its NQN: gRPC is plaintext (`grpc.md`, Wiring), dnv's etcd client
  presents no client certificate and no username or password, so etcd must
  accept such clients and stay on a trusted network, and data-plane access
  control is host-NQN
  allow-lists — a spoofable identifier. dnv has no NVMe in-band
  authentication and no TLS; the layer above authenticates its users
  (System overview). The [D15] guarantee is that a host never reads,
  through a pool's thin devices, bytes another pool wrote; it does not
  defend against an attacker on the back network ([D19]), nor against root on
  a node, which can read the old bytes of a recycled extent from the raw
  leg or disk. Deploy on an isolated, trusted fabric. The agents' gRPC
  ports are open the same way: whoever reaches one can send a syncup the
  agent accepts, since its gates check the revision, the object, a few
  geometry values and, on a cn, the form of the NQNs, and nothing else
  (`dnagent.md` SH8, SH9, DN4, DN8;
  `cnagent.md` CN4, CN8), so such a caller can store a desired state that
  removes the
  node's sides or cntlrs. A cn agent takes the CN it acts as from each
  call's `cn_id` (`newCntlrPlan`), and `SyncupCn` gates only the revision
  (`cnagent.md` CN4), so such a caller can also make one cn agent act as
  any CN of a cluster: connect to any SP's legs under that CN's
  `CnHostNqn` as the SP's primary (`cnagent.md` CN10), export the SP's
  thin devices to a host NQN of the caller's (`cnagent.md` CN16), and
  delete them by leaving them out of the request (`cnagent.md` CN14). The
  cn agent holds a request's NQNs to the
  gateway's rule before it builds a configfs path or a connect from one
  (`cnagent.md` CN8), and its attribute writes create no file
  (`osclient.md`, ReadFile / WriteFile / WriteFileDirect), so such a caller
  cannot make it create a directory or file at a path of its choosing; in
  nvmet's configfs tree a well-formed NQN of its choosing is still built,
  and the agent still creates its own files and devices at the paths dnv
  names (the local store, its dm and md devices). Hosts must reach the
  controller nodes' NVMe/TCP ports and the cdc, and need nothing else; the
  disk nodes' NVMe/TCP ports, the agents' gRPC ports, the gateway and etcd
  belong on a back network that hosts cannot route to, and a deployment
  keeps hosts off them by its network and its firewall alone ([D19]). Root
  on a host can claim any host NQN, so the allow-lists bind no one who
  holds a host; the promise does not cover that, so keeping tenants apart
  also needs hosts on which no tenant has root.
* **In a Kubernetes cluster every pod reaches dnv's ports unless the
  operator blocks it** (`csi.md`, Deployment): the trust in the network
  above is then trust in every pod of the cluster. The example network
  policy keeps the pods of each namespace that applies it off every address
  of the dnv machines but the API server's port where a dnv machine runs
  it, where the cluster's network software enforces egress policies
  (`csi.md` CSI20); a namespace without it, or a pod on its node's own
  network, still reaches them.
* **A pool commit in a migration gap waits for the gap to end.** A migration
  gap is the time in which the primary has no usable path to a migrating
  leg: from src step 1, which moves the source's per-CN namespaces to
  inaccessible, until the primary's path to the destination is live and
  optimized (Migration). In that gap anything that commits the thin pool on
  that leg can block. A commit flushes the pool's data device and writes its
  metadata device, which between them reach every working leg the pool sits on,
  and the leg with no usable path holds that IO: nvme queues the IO of a
  namespace that has a live controller but no usable path (`osclient.md`,
  Exported raw helpers and the probe-IO carve-out). A leg that md has failed
  out of its md-raid1 group gets none of this IO; md fails such a leg when an
  IO it sends failfast (`cnagent.md` CN12) reaches the source after src step 1,
  before the primary has read the ANA change, and the primary's member
  reconciliation puts the leg back once its path to the destination serves and
  its health probe passes (`cnagent.md` CN12, CN30). The primary's own reads of
  the pool's status, in its background reads and converges (`cnagent.md` CN28),
  carry the `--noflush` flag and commit nothing (`dnagent.md` SH17). What still
  commits the pool in a gap: a thin device's create or delete (`cnagent.md`
  CN14); every read through a thin metadata snapshot, whose reservation commits
  the pool, the bitmap reads of a thin device and of a data leg (`cnagent.md`
  CN25) and the thin id sweeps (`cnagent.md` CN14) among them; a converge's
  release of a metadata snapshot it finds held (`cnagent.md` CN13), which a
  restart after an agent died in such a read sends; a reload or
  suspend of the pool; a commit of a clone's dm-clone, which flushes the td it
  writes into and so commits the pool, whether a status read of a dm-clone
  whose copy reads whole makes it (`dnagent.md` SH17) or dm-clone makes it
  on its own once its metadata has changed, as it does while hydration
  runs; and dm-thin's own
  periodic commit once any write has mapped new blocks, a host's write or a
  clone's hydration copy into the td alike. While a commit waits, the rest of
  that pool's IO waits too, and so does a status read of the pool, which takes
  the pool's metadata lock for reading. A background read, a converge or a
  bitmap read that waits holds the cntlr's lock and the node read lock
  meanwhile (`cnagent.md` CN1), so the cntlr's other calls that take them wait
  with it — a syncup that cancels the read included, since a cancelled read
  lets go only once its waiting command returns — while its check rounds answer
  from an observation that ages and, if the wait lasts, grows too old
  (`dnv-worker.md` HL7). The gap's end needs nothing of the primary: the
  cutover comes only once the primary holds a live path to the destination
  (Migration), and the destination's last step moves that path to optimized, so
  the waiting IO goes on and the commit finishes once the disk nodes have run
  their steps. Where a step of theirs stops instead, as when the destination's
  connect to the source is still refused once its pass's retries run out, or
  the check of its side device does not answer, the gap lasts until a later
  pass runs it: the `SyncupSide` the side's verdict brings on the worker's
  next round, since that verdict names what the stop left not as wanted
  (`dnagent.md` DN13, DN16), or an agent restart's reconcile, which
  converges the held request with no save (`dnagent.md` DN2); a commit
  waits that long. Short of an agent restart, no such pass runs while no
  worker drives the pool, nor while the destination's store disk refuses
  writes, which refuses every re-sent `SyncupSide` for its failed save
  (`dnagent.md`, Known limits). The pass the cutover brings retries the
  connect longer than any other (`dnagent.md` DN13). A migration whose record
  carries no `cutover_pending` has no cutover to wait at (Upgrade in lockstep):
  its gap can open before the primary has connected the destination, and the
  converge that would connect it (`cnagent.md` CN10) needs the cntlr lock a
  waiting call holds, so the cntlr can stay blocked until the migration ends. A
  cancel, forced since such a record reads as a cutover started (Migrations),
  gives the primary back its path to the source, which lets the commit
  finish. A finish removes the source's exports. Where the primary holds a live
  path to the destination, the waiting IO goes on there once the destination,
  now the leg's only side, makes that path optimized (`dnagent.md` DN10). Where
  it holds none, as when the gap opened before its connect, the finish fails
  the IO that waits on the leg: an md-raid1 group that keeps another working
  member absorbs that error, as md completes the array's flush and charges a
  failed write to the leg, so the commit goes on; a `RedundNone` group passes
  it up, so the waiting commit fails, and dm-thin drops the block mappings made
  since the last commit and leaves the pool read-only with its needs_check flag
  set, which a failover ends, as the new primary checks the metadata and
  clears the flag before it loads the pool (No thin-metadata repair path is
  specified, above), and the pool's row reads it (`cnagent.md` CN13). On such
  a group, with no live path to the destination, a finish fails the commit and
  a cancel ends the block with the pool intact. Meanwhile a node write queued
  behind the blocked call, a `SyncupCn`, holds up every later call of that
  agent that takes the node lock (the head-of-line blocking above). The
  worker's read rule (Migration) does not keep a bitmap read out of a gap: a
  data leg's bitmap read can still block in the gap of another leg the same
  pool sits on, in its snapshot or in the suspend of a thin device whose
  writes wait there, and a thin device's bitmap read can block in the gap of
  any leg the pool it reads sits on.
* **A host a transfer admits can write its origin while a clone copies
  it.** A transfer exports its origin's volume read-write through its own
  subsystem to the hosts its `allowed_hosts` name (Transfers), meant to be
  the destination pool's controller nodes, whose dm-clone only reads it. A
  host listed there by mistake can write the volume after the source
  bitmap was read, as the gateway and the agent check the pool's
  namespaces and not the transfer's own export (Bitmap reads), and the
  clone then serves zeros
  where that host wrote a block the bitmap marked never written, and the
  old bytes where it wrote a region the copy had already read. Nothing
  checks what `allowed_hosts` name.
* **A host name does not always name a machine.** A migration's
  destination is never a DN of the source DN's stored host name
  (Migrations). An agent in a container reports the container's name, a
  machine renamed between two creates gives its DNs two names, and a DN
  created before `host_name`, whose agent's read failed, or whose machine
  reports a name every unnamed machine shares stores none: two DNs of one
  kernel can then still get the two sides of one leg, which neither then
  serves steadily (Disk node, the `SideToCnNqn` note under Per side), so
  the operator keeps the rule: no migration between two disk nodes of one
  machine. The other way round, two machines that report one name, as
  machines made from one disk image often do, get no migration between
  their DNs: the move is refused `RESOURCE_EXHAUSTED` when no other
  machine has room, until each machine has a name of its own and its DNs
  are emptied, deleted and created again (Disk nodes).
* **A clone bitmap page sent again without its position is stored
  twice.** `AppendCloneBitmap` places a page only when the request names
  its position (Clones). Without it the page lands at the end, so a caller
  that lost the answer to a page that did commit, and sends it again,
  stores it twice, and a `stale revision` refusal invites that repeat,
  since the page's own commit raised the revision. Every later bit of that
  clone chunk then moves, so blocks the source wrote can read as never
  written and the copy skips them, with no error: the clone serves zeros
  there. dnvctl always sends the position, the offset or the start block
  (`dnvctl.md`, `clone` — `ctl/clone.go`), so only a caller of the API
  that leaves it out meets this.
* **Some inputs of a clone are taken as typed.** A clone maps every source
  bitmap page through the three layout numbers of its `CreateClone` and
  through the page's `src_slice_idx` and place (Clones). The gateway
  bounds each, and for a source that is a transfer of this cluster whose
  pool still exists it reads the source pool and refuses other layout
  numbers (CreateClone); a
  page's `src_start_block` has the gateway work out its chunk and offset
  (AppendCloneBitmap). Nothing else checks them: the layout numbers of a
  source of another cluster, outside dnv's names or of a pool that is
  gone, a page's
  `src_slice_idx` and `src_start_block`, which nothing ties to the bitmap
  read the page came from, and a page placed by `bm_idx` and `offset`. A
  wrong value within the bounds maps the bitmap onto the wrong regions: a
  region the source wrote reads as never written, the copy skips it and
  the clone serves zeros there, with no error. Reason: a source of another
  cluster can sit in another etcd, a page carries nothing of its read, and
  `bm_idx` and `offset` stay for the callers of release 0.1.
* **A forced finish before the copy is whole serves the destination's
  recycled bytes.** `FinishMigration` with `force` skips the proof that the
  copy is complete and nothing else (Migrations), so after the cutover it
  succeeds at any copy level: the source side goes, the destination agent
  puts its dm-linears straight onto the side device, and every region the
  copy had not reached reads what the destination's extents held, which
  may be another pool's bytes ([D15]); only the first blocks of a new data
  side are zeroed (Side provisioning protocol).
* **What a host wrote in a clone's source reaches the controller node's
  stock rules.** The primary connects a clone's source namespace and builds
  its dm-clone directly over that NVMe device (Clones), which carries no dnv
  name, so no udev rule of Components: invocation reference reaches it, nor
  the partitions the kernel finds on it from the source volume's partition
  table. What a host wrote at the start of the source volume, or of a
  partition its table names, meets the node's stock rules. A bcache
  superblock makes the stock bcache rule register that device, which then
  holds it — a held partition holds the whole device too — and the clone
  cannot open its source. A file system or a partition table gets the
  stock persistent-storage rule's links by uuid, label, partition uuid and
  partition label, at the default priority, so a lookup of the node's own
  by a label or uuid that the host's data shares, as a mount by label or
  uuid makes, can resolve to the host's device while the clone runs; and
  the stock btrfs rule registers a btrfs with the kernel. An md superblock
  or an LVM label there is covered by the two node settings beside the
  rules, and a controller node mounts its own file systems by device path,
  or by entries that name no label or uuid a tenant could copy, a node
  requirement that keeps those links from reaching a mount. No host writes the start of any other device a dnv node
  holds that carries no dnv name: a leg's NVMe device starts with its meta
  region, which also keeps any partition table off it, and a disk node's
  raw disk with the dnv disk format, before its first extent ([D13]).
* **A damaged newest copy of the volume table rolls it back one save with
  no error.** The volume table has two slots and the agent loads the newest
  valid one (Disk node), so a slot damaged after its save, like one torn by
  a crash in the middle of its write, is skipped the same way, and the
  agent loads the older slot, one change behind, with no error and no log
  record. A torn write costs nothing a side reported, since a save commits
  and reports its count only once the write succeeded; a slot damaged after
  a committed save can, at a restart before the next save, lose the last
  step of a side's zeroed count. Under `provisioned` the agent takes such a
  count as complete and zeroes nothing (`dnagent.md` DN9), so a serving
  leg is not zeroed again; the roll-back of any other record still loads
  silently. It allocates no live extent again: a provisioned side with no
  record is refused (`dnagent.md` DN9).
* **QoS is not enforced** (Controller node, common): `CreateCluster`
  refuses a `qos_ratio` that is not all zero (Common validation), and the
  cn agent persists the ratio its syncup carries and enforces nothing
  (`cnagent.md` CN6).
* **Snapshot creation is not atomic across a primary crash, and the torn
  mark can be lost with the cntlr that saw the tear.** With the origin
  quiesce of Thin devices a snapshot is point-in-time against live IO, but
  a crash between two slices' `create_snap` messages, or a slice a pass
  skipped or whose message failed, or a quiesce that failed, still leaves a
  torn snapshot; delete and re-create it. The cn agent that finishes such a
  snapshot saves the mark and reports it in any role, and the sp worker
  records it in `ThinDevice.torn` (Thin devices). The mark is lost when the
  cntlr that saw the tear never reports again — its node never comes back,
  or loses its local store — when that agent dies between the run's last
  message, once every slice holds the id, and the save, and when the save
  fails and the agent restarts before the worker records the mark; the
  snapshot then reads `torn` false (`cnagent.md`, Known limits): a snapshot
  that reads `torn` false is not proven whole. `ThinDevice.created`
  certifies materialization, not point-in-time consistency: a torn snapshot
  still flips to `created` once every slice's volume exists.
* **A write that needs a new block is durable only after a flush or a
  commit.** dm-thin completes a write that provisions a block — to a block
  never written, or to one a snapshot shares — before it commits the
  block's mapping; a flush, or a write the host marks FUA, to a thin device
  with uncommitted changes commits the metadata first, after flushing the
  data device, so a completed fsync is durable when the primary that took
  its writes completed the flush itself and its paths to the legs read the
  write cache their disk nodes report (Data-plane device stacks, The write
  cache a path reads); a primary that dies first loses
  those writes though the host's fsync can still complete, since the host's
  kernel completes a flush cancelled on the dead path with no error, the
  request carrying no data to retry, and sends a later flush to the new
  primary, which commits nothing of the dead one's; without a flush the
  pool commits about once a second, its commit period, and a primary that
  dies before that commit loses the write, the block reading as it did
  before it, zeros for a block never written. nvmet reports a volatile
  write cache on its controllers and on every namespace whose device has
  one, so hosts flush through a path to a serving primary as they do to a
  disk with one (the next entry). Read in the kernel's
  dm-thin, nvmet, block and NVMe host sources. The end-to-end suite resets
  the primary's machine under writes to new blocks, each followed by an
  fsync (`e2e_integtest.md`, The cases, react). Every write whose fsync
  completed before the reset reads back; where the reset meets a job in
  its fsync, which the stage makes likely by slowing the pool's commits,
  the loss is seen: an fsync returns success before the failover to the
  standby, and its write does not read back from the new primary
  (`e2e_integtest.md`, Known limits, The flush stage's lost fsync is logged,
  not asserted).
* **A flush through a path read on an older kernel or before an upgrade is
  not sent.** A path keeps the write cache its host read at its last scan
  (Data-plane device stacks, The write cache a path reads). On a
  controller node whose kernel's error target takes no device, older than
  6.7, a td's `CnErrorName` reports no write cache, so a host's path to a
  standby, or to a namespace parked, deferred or waiting for its dm-clone,
  reads "write through" and keeps that reading once the namespace serves:
  the host's block layer completes a flush routed to that path at once, so
  an fsync through the new primary after a failover completes with nothing
  committed, and a write to a new block is durable only at the pool's own
  commit, about once a second, which a new primary that dies first never
  makes. The same holds for a path to a td of `common.TdSizeFloor` or
  less, one an older build made or a snapshot of one taken at its size,
  whose dm-error always has one target (The write cache a path reads),
  and for a path a host read from an agent whose
  dm-error has one target, until the host rescans the controller or
  connects again: an older build's (`operations.md`, Upgrade dnv), and
  one of this build that could not make its write cache loop device, which
  loads the one-target table and does not try again before
  `CnWcacheRetry` (`cnagent.md` CN15), its node's write cache row reading
  error meanwhile, so the node takes no new cntlr (`cnagent.md` CN28) and
  a failover passes over a standby there while a candidate on a node with
  no health epoch stands (`dnv-worker.md` AR5); the
  later reload to the two-target table does not make the host read
  again. A primary's leg path that
  reads "write through" over a target that reports a write cache is
  scanned again in the primary's converge; until the scan takes, its leg
  reads error and the primary's flushes stop at that path. Read in the
  kernel's nvmet, NVMe host, block and device-mapper sources, and seen on
  the lab, on kernel 7.0.0-43 outside the suites (cn0 and host0): a
  namespace over a dm-linear on a one-target dm-error read "write
  through" on the host's path and kept that reading after the linear's
  table moved onto a loop device with a write cache, and three host fsyncs
  then sent no flush to that device; over a dm-error whose last target
  names a loop device the path read "write back" from its connect, every
  IO failed, and after the move the three fsyncs sent three flushes. The
  end-to-end suite reads, after a failover, each optimized leg path of the
  new primary and the host's path to it, and after a migration's cutover
  the primary's path to the new side, against what its target reports
  (`e2e_integtest.md`, The cases, react and copy).
* **A failover while the old primary serves can lose an acknowledged
  write.** An old primary that has not applied its demotion, or a primary
  a cntlr replacement deleted whose CN has not torn its stack down, goes
  on serving a host still on its path (Failover, What hosts see at a
  failover). A write whose copy to one leg waits on that leg's fence and
  then fails, while its copy to another leg landed before that leg's
  fence, is acknowledged: md fails the first leg (failfast) and completes
  the write from the copy that landed. When md's record of that failure,
  its superblock and bitmap writes to the surviving leg, then fails because
  that leg is fenced too — md never fails its last member — both legs keep
  equal superblocks, and the new primary's start of the array
  (`cnagent.md` CN12, case 2) finds it not clean and resyncs from the
  lowest in-sync slot. The fence round fences that slot's leg, the
  fence-last leg, last, once the round's other sides have reported their
  fence (`dnv-worker.md` RW24), so the write lands on the fence-last leg
  and md's record of the failed legs reaches it before its fence. The loss
  stays open where the round does not order a group's fence: a failover
  or a replacement of the primary whose coordinator has no fence reading
  of the group, having had no report of the old primary that read the
  group since it started, as while the group's array row did not read
  `OK` (`cnagent.md` CN28), and no fence-last leg in the group's record,
  as for a group no worker has read since the upgrade; a replacement
  of the primary an older build committed, fanned out by a coordinator
  that has just started, which runs no demotion hold (A replacement of the
  primary an older build committed can fence the old primary first when
  the pool's coordinator changes during its demotion hold, below). And it
  stays open where a side of the round is fenced after
  the fence-last leg: one that does not show its fence within the round's
  bound of `FenceRoundIntervals` `cntlr_interval`s, one whose latest check
  round got no answer, as on a disk node whose agent is down or
  restarting, while its kernel target still serves the old primary, which
  the round does not wait for, and a migration source in the first phase
  of its cutover window, whose rows read OK while its dm-linears are only
  suspended. And it stays open
  where the fence reading is older than md: a member md brings into sync
  in a lower slot after the primary's last report that reads the group,
  by a put-back or a repair's new leg, is fenced in the round, or not
  waited for when its side has a health epoch, while the reading's
  fence-last leg is fenced last. Such a late or reversed fence loses the
  write when, of the two legs, the one fenced first is the one the start
  copies from: its fence holds the write's copy while the copy to the
  other leg lands, and the other leg's fence then falls before md's record
  of the first leg's failure reaches it. That window lasts about as long
  as the first fence holds IO: its reload, or until a later converge when
  its load fails (`dnagent.md` DN10). The resync then copies the leg that
  missed the write, and the write is lost, with no error. The same on a
  meta group would roll the thin pool back to its
  commit before, and on a clone meta group would hand dm-clone metadata
  older than the copy, so dm-clone copies regions from the source again
  over what hosts wrote there (Clone metadata durability; read from the
  code). A fan-out with no order can lose the write this way.
  `integtest/md_fence_order.sh` pins, with md alone on the lab kernel,
  that a run that begins the slot-0 leg's fence last keeps the last
  acknowledged write, whichever leg slot 0 is; the runs that begin it
  first, which the script prints and does not judge, lost that write in
  every lab run. On the lab at 32 slices the sides' syncups at a
  failover's revision converged within the round's bound; the runs timed
  the sides' reports and converges, not their fence steps (`dnv-worker.md`,
  Known limits). The cutoff case's fence writer has lost no acknowledged
  write on the lab.
* **Parts of md's assembly behaviour are pinned in the lab only.** The
  cross-leg half of failover safety ([D16], "Make sure all groups are
  available") rests on mdadm refusing to start an array from a lone
  survivor whose superblock still counts a clean full array, and, once both
  legs are back, on the event counts picking the newer leg and a resync
  overwriting the stale one; on the lab's mdadm the cn suite asserts the
  refusal and that a block only the newer leg holds reads as that leg's
  (`cnagent_integtest.md`, Cases). A deployed node's kernel and mdadm are
  checked only as far as the node check goes (`dnagent.md` CM5): it reports
  a kernel outside the tested series and an mdadm other than the tested
  one, and its md replay, run on a spare machine with the node's mdadm and
  kernel, asserts the refusal, the survivor's start, the newer leg's pick
  and a forced start from one member under a new identity, and holds the
  agent's superblock reader and its model of mdadm's start to that mdadm.
  The fence round rests as well on a start from equal superblocks copying
  the member in the lowest slot (`dnv-worker.md` RW24), which only
  `integtest/md_fence_order.sh` pins, run by hand on one lab guest's kernel
  and by no suite, since it needs a writer in flight at a fence and does not
  show it on every run; the replay leaves it out, as it leaves out the
  range a bitmap re-add copies. The rest of the forced start rests on md
  behaviour pinned in the lab only (Repair, Forced start): a run that
  writes the new identity into the member before the kernel takes it, a run
  that drops a member's bad-block list, and a zeroed member that md adds as
  a fresh one (`cnagent.md` CN12).
* **An md check of a RAID1 data group or clone meta group counts
  mismatches.** The legs of a data group or of a clone meta group are
  never zeroed past their first data block, so they may differ wherever
  the pool or the clone's dm-clone has not written ([D15]), and an md
  "check" of the array, dnv's own on a slice's group (The md check), an
  operator's, or the distribution's own on any group of a controller node
  that leaves its check timers unmasked (Components: invocation
  reference), reports mismatches there. They are harmless, since
  neither the pool nor the dm-clone reads a block it has not written
  through the array (`cnagent.md` CN12), and no rule reads the count.
* **Writes to a group wait out the keep-alive when a disk node dies, and
  IO that follows the keep-alive's expiry waits the fast IO fail timeout
  too.** A leg's connection carries its pool's fast IO fail timeout,
  `event_threshold.leg_fast_io_fail_tmo` (Common validation), and a
  controller-loss timeout that never expires (`dnagent.md` SH20). Over TCP
  against nvmet, which advertises traffic-based keep-alive, the host
  kernel checks every quarter of the keep-alive timeout and sends a
  keep-alive only when no completion came since its last check, so the
  first unanswered one goes out up to two quarters after the node died;
  it times out after one keep-alive timeout plus the timers' own delays,
  the block layer's rounding of the deadline up by about a second and the
  kernel's timer wheel firing late, so the sum of two quarters, one
  timeout and one second is no bound (the measured times below run past
  it), and the timeout takes the path out of live at once; and the
  distribution kernel the lab runs waits a quarter more before it tears
  the queues down and starts reconnecting, where the kernel's own source
  tears them down at once. The teardown fails at once the IO in flight
  that md sent failfast, as md sends every write while the array has more
  than one
  working member (`cnagent.md` CN12 gives every member the flag), so md
  fails the member there and those writes complete on the other leg; a
  flush md sent to that leg before the keep-alive timed out ends at the
  teardown as well, with no error, since the block layer's flush request
  carries no data, so the multipath code has nothing to move to the head
  and completes it as done. IO that reached the leg's multipath head after
  the keep-alive timed out, a write or a flush, failfast or not, waits in
  the head until the fast IO fail timeout, which runs from the reconnect
  the teardown starts, fails it, and so does a commit of the slice's thin
  pool whose flush that is, with the IO that waits behind it; md then
  fails the member for a failed write and completes the write on the other
  leg, and completes a flush whatever its members' flushes returned.
  Measured in the lab with the kernel's default keep-alive timeout of 5 s
  (`cnagent_integtest.md`, Cases, pause): the keep-alive timed out 5.1 to
  8.9 s after a disk node went silent and the teardown came 1.3 s later,
  6.4 to 10.2 s after the node went; a host writing one synced 4 KiB block
  at a time to a RAID1 group waited 9.0 to 10.2 s on the write in flight,
  which ended at the teardown at each fast IO fail timeout tried, 1, 5 and
  15 s, and no write failed; IO that reached a head after the keep-alive
  timed out, md's own superblock write there, waited until the fast IO fail
  timeout ended, 1.0, 5.1 to 5.4 and 15.1 to 15.4 s after the teardown. So
  the pool's setting shortens the wait of the IO that reaches a dead leg
  after the keep-alive's expiry, and a `RedundNone` group's time to its
  error, and not the wait of the IO in flight when the node died. Through
  such a death the worker's rounds on the primary answered from
  observations no older than one check interval and 0.2 s, at the default
  interval, and a `SyncupCntlr` sent while the dead legs' paths were down
  returned in 0.1 s: a dead disk node does not age the primary's reads
  toward a missed round (`dnv-worker.md` HL7). A `RedundNone` group's
  device is a dm-linear over the leg wrapper with no md between (`cnagent.md` CN12), so none of its IO is
  failfast: its data IO in flight at the teardown, and all its IO that
  reached the head after the keep-alive timed out, waits in the head until
  the fast IO fail timeout and returns the error (measured: the write in
  flight failed 13.2 s after the node went at 5 s, and 23.3 s at 15 s),
  while a flush of its in flight at the teardown ends there with no error,
  as md's does; a commit of the slice's thin pool that fails leaves the pool read-only with its
  needs_check flag set (A pool commit in a migration gap waits for the gap
  to end, above, says what dm-thin does then). A disk that stalls while
  its nvmet answers the keep-alives is bounded by none of this: its IO
  waits out the host's "nvme_core.io_timeout", the kernel's 30 s default,
  which some cloud images raise to its largest value. And no setting
  makes the loss of every leg of a group at once a pause (the next entry).
* **A group that loses every leg at once under IO is broken by md.** When
  every path of a group goes at once, as on a switch reload or a reboot of
  all its disk nodes, the transport's teardown and then the fast IO fail
  timeout fail the IO on every leg (`dnagent.md` SH20; the entry above), md
  has no member left to serve a write, marks the array broken and refuses
  every write (`cnagent.md` CN29), and a `RedundNone` group returns the
  errors to the host. When the legs return, the primary stops the broken
  array and assembles it again by itself only where no device holds it
  open, as at a level that builds no thin pool, and only on a clear
  reading of every member (`cnagent.md` CN12, The re-assembly). At a level
  that builds thin pools the pool's devices hold it, so neither the
  re-assembly nor a forced start can stop it there ("A forced start and
  the re-assembly wait on a primary whose layers above hold the broken
  array", below); where nothing holds it and its reading is not clear, only
  a forced start's stop acts on it (`cnagent.md` CN12, CN29). The broken
  group's row is an `ERROR` row of the primary's own, so
  its health epoch is set (`dnv-worker.md` HL2) and a failover
  (`dnv-worker.md` AR5) or, for a sole primary, a cntlr replacement
  (`dnv-worker.md` AR7) moves the role, and the new primary's build
  assembles the array once the legs are back; until then, or an operator's
  forced start (Repair, Forced start), the group stays down, and the worker
  repairs nothing of it (`dnv-worker.md`, Known limits). An idle array
  whose legs all died keeps running until IO reaches it, a read as well as
  a write, since md learns of a dead member from IO, and the primary's
  early fail of a member whose leg is dead waits for another in-sync
  member that is a copy source (`cnagent.md` CN12, The early fail). A broken array refuses the thin pool's commits too. When it is a
  data group and the slice's meta group still takes writes, a commit under
  writes leaves the slice's thin pool read-only with its needs_check flag
  set, as a `RedundNone` group's failed commit does (A pool commit in a
  migration gap waits for the gap to end, above), and a new primary's build
  brings the array back and, once its check of the metadata has passed and
  cleared the flag, a writable pool as of the last commit (`cnagent.md`
  CN13, The needs-check mark); when it is the meta group,
  the flag cannot be written either, so a new primary's build brings the
  pool back writable as of its last commit, without the mappings made
  since. The loss need not last: an outage of every leg's path past the
  keep-alive's expiry breaks the array. The teardown that follows the
  expiry fails at once md's superblock or bitmap write to that leg, which
  md sends failfast (`cnagent.md` CN12 gives every member the flag), so md
  fails the first member at the first leg's teardown and marks the array
  broken at the second's, that member being the last one in sync, which
  it leaves in sync with a write error (`cnagent.md` CN29); the fast IO
  fail timeout and the kernel's default reconnect delay of 10 s, which the
  agent's connection does not change, decide only when the host's waiting
  write and the pool's commit get their error. Measured in the lab for a
  `RAID1` data group with its meta group alive, under a host writing one
  synced 4 KiB block at a time into blocks the pool had not mapped, at the
  default fast IO fail timeout of 5 s, each time counted from a mark taken
  just before the cut went in (`cnagent_integtest.md`, Cases, groupcut): a
  cut of 3.3 s held the write in flight for 3.1 to 3.3 s over six runs, and
  one of 3.8 s for 6.3 to 6.4 s over three, failing none, the array clean
  and the pool writable; cuts of 8.5, 20.5 and 60.5 s each broke the array,
  md failing the first member 9.6 to 10.2 s after the cut's mark and the
  array reading broken 15.3 to 15.9 s after it; the first write failed 14.9
  to 15.5 s after it and every later one at once;
  the pool read read-only with needs_check, and every block a write of
  which the host was told was done read back as written; and a failover
  onto a controller node none of whose leg paths the cut reached assembled
  both arrays from both legs. That node checks the metadata before it loads
  the pool, clears the flag once the check passes and loads the pool
  writable (`cnagent.md` CN13, The needs-check mark), which the cn suite's
  groupcut case asserts at an 8 s cut. The end-to-end suite measured the
  cut with
  the worker running, every leg's path cut from the primary alone while the
  standby still reached them, under a host writing one 4 KiB block a
  second, with no flush, into blocks the pool had not mapped, each cut
  timed on the primary's node from just before its rule went in to just
  after it came off (`e2e_integtest.md`, The cases, react): a cut of
  3.06 s held the write in flight for 3.09 s and failed none, with no
  failover; through a cut of 8.05 s md read the array write-pending with
  no member failed, and once it ended md broke the array, the pool read
  read-only with needs_check, the write in flight failed 13.4 s after it
  was sent, the primary's reads of the two blocks written before the cut
  failed, and the broken group's row brought the failover onto the standby
  on its own, whose build assembled the array from both legs 6 s after the
  pool read needs_check. Each length is of one run; in two runs that timed the cuts less closely
  the 3 s cut failed no write either and the 8 s cut left the pool
  read-only with needs_check too.
  The meta group's whole loss is worked out from dm-thin's code.
* **A repair waits while its array does not run or its bad leg serves.**
  `CreateRepair` reads the primary's report for its bad leg's row alone,
  so it accepts a repair of a group whose array is stopped or broken; such
  a repair, and one whose pool is raised
  to a level that builds no group device, waits in CREATED until the array
  runs, which an operator's forced start can bring about (Repair, Forced
  start), and an abort of it is confirmed only then, since only a running
  array gives a verdict (Repair). A repair whose bad leg md still holds in
  its place, serving with an `OK` leg row, waits in CREATED too, until it
  is aborted: an operator's by the operator, and a worker's by the worker
  once the bad leg's health epoch clears, in a pass whose primary's report
  reads the group's array running at the revision the pass read or later
  (`dnv-worker.md` AR8). The one exception is a bad leg whose member
  carries md bad-block ranges while another `leg_list` member md holds in
  sync carries none: the primary fails it out for the new leg (`cnagent.md`
  CN12, The md check). A bad leg that md holds out of its place, as after
  md failed it, or does not hold, as after an assembly left it out, holds
  the repair back in no way: the add removes it if md holds it and adds the
  new leg, even when the bad leg reads healthy again (`cnagent.md` CN12).
  `CreateRepair` reads the bad leg's row outside the op's transaction, so a
  leg that joins the running array between the read and the op, as after a
  forced start, gets a repair that waits as one whose bad leg md holds in
  its place and serves; no data is lost.
  Meanwhile a waiting repair is the group's one repair, and the worker's
  leg repair creates no other for the group (`dnv-worker.md` AR8).
* **A forced start that ends after its zero can leave the group with no
  leg to start from.** The forced start zeroes the superblock of every
  other member it keeps before it assembles the array (Repair, Forced
  start), and nothing but the add that follows marks such a member as one
  that holds data: its data region stays as it was. When the mark goes
  before a start, as by the operator's cancel, or a zeroed member dies
  before its add, the zeroed members read as carrying no superblock. The
  primary creates no array over them, since the group's array has run
  (`Group.array_made`; "Make sure all groups are available"), and the group
  waits for a leg with a superblock, the named leg among them, which a new
  mark can name. When that leg is gone for good, no call starts the group:
  its data is on the zeroed legs, reachable only by hand with mdadm, by a
  create with the group's own options from one of them (`cnagent.md` CN12).
  The flag comes from the first report that reads the group's row `OK`
  (`dnv-worker.md` AR15), not from the mark: a group whose array was
  created and broke before any report read it running carries no flag. A
  create over its zeroed members needs every leg of its `leg_list` to
  serve with no superblock (`cnagent.md` CN12). A forced start keeps the
  named leg's superblock and the open repair's bad leg's, but a mark may
  name a new leg of the open repair, which is no leg of the `leg_list`;
  where the bad leg itself serves with no superblock, as a start cut
  short after its zero leaves one, such a start zeroes every other leg of
  the list, and when it ends after its zero and the new leg stops serving,
  the mark goes or the agent restarts, the next converge with no mark
  finds every leg of the list blank and creates over them, and hosts read
  a mix of the legs' data. A mark that set the flag would close that case,
  and would keep a group whose array never ran from its first create for
  good once a mark the primary refused, as one naming a leg with no
  superblock, had been written on it; for a grown group, every leg of
  which has a provisioned side, neither auto-grow's withdrawal of a stuck
  grow (`dnv-worker.md` AR6) nor `WithdrawGrow` takes it back, and the
  slice's concat, which needs its array, keeps the pool down from its next
  failover until the pool is deleted.
* **After a forced start, a leg of the old identity can keep the group down
  at the next assembly.** A forced start from another leg leaves the open
  repair's bad leg with the array's old identity (Repair, Forced start),
  and the primary refuses its add while the array runs (Repair, What the
  primary does). While the repair stands, an assembly ranks that leg last
  and leaves it out; once a cancel has made it a leg of the `leg_list` like
  any other, the next assembly, after a failover, a restart or a level
  step, finds two identities among the legs that decide it, and the group
  stays down, its row `ERROR`, until the operator force-starts the group
  from the leg wanted, which wipes the other leg, or creates a repair whose
  bad leg is the leg of the identity not wanted, which keeps its data at
  the finish. `CreateRepair` takes such a leg though it has no health
  epoch, by the reason the primary's report gives its row, with no flag
  while the array runs and only with `force_undecided` once the group is
  down, since then only the operator can tell which identity is current
  (Repairs, A leg of another identity). That flag guards only a create that
  reads the reason: while the primary's agent is still in its startup pass,
  or its report holds no row for the leg, the report gives none, and a
  create that names a leg of either identity that carries a health epoch,
  from a short fault after the start, say, takes it with no flag, so a
  wrong name goes unchecked, and the leg is retired without `keep`.
* **A forced start and the re-assembly wait on a primary whose layers
  above hold the broken array.** At a level that builds thin pools, a slice's group array that
  does not run is held open by the devices its slice's pool is built over,
  and at a level that builds clones, a clone meta group's array is held
  open by the clone's dm-clone, which serves on or is left as it is over a
  group that is not ready (`cnagent.md` CN18); so the primary cannot stop
  it and the forced start waits on that primary until a failover or a cntlr
  replacement moves the role or the level stops the pools, or the clones
  (`cnagent.md` CN12); the re-assembly leaves such an array as it is, its
  converge's row naming the holders, and the failover or the cntlr replacement that
  its `ERROR` row brings assembles the group on the next primary once the
  legs are back, as the end-to-end suite's group cut shows on the lab
  (`e2e_integtest.md`, The cases, react). A pool with one cntlr waits for the cntlr replacement,
  at the cntlr threshold. A
  level where reactions stop lets the primary stop such an array, and
  keeps failovers off while the group is down.
* **A forced-start mark can stand over an array that runs.** The
  gateway's read of the primary's report is of its latest observation
  (Live-state reporting): a stale `OK` row refuses the call, which the
  operator retries, and a row of another status, stale or not — a read
  that did not answer, a member change the converge could not make, the
  in-sync guard (`cnagent.md` CN12) — lets a mark be written for an array
  that runs, which the primary leaves waiting. The sp worker never clears
  such a mark, since the primary did not act on it (`dnv-worker.md` AR13),
  and neither does it clear a mark whose start an agent restart forgot,
  since the primary keeps the acted mark in memory alone (`cnagent.md`
  CN28): until the operator's cancel the mark holds leg repair off the
  group (`dnv-worker.md` AR8), no converge runs for it while the array
  runs but the one the read's name of the stored mark brings after the
  restart, which leaves it waiting (`cnagent.md` CN8, CN30; Known limits),
  and the mark acts once the array no longer runs, at the next converge,
  which a read's name of the forced start brings (`cnagent.md` CN12,
  CN30), starting the array
  from the named leg, which may be stale by then, unless a member the start
  would zero, or the open repair's bad leg while it serves, is a full member
  of the named leg's identity with a higher change count, which refuses the
  start unless the mark passes `OLDER_LEG`
  (Repairs, `ForceStartGroup`; Repair, Forced start). A failover or a cntlr
  replacement (`dnv-worker.md` AR5, AR7) while such a mark stands hands it
  to a new primary whose node holds no array of the group, which acts on it
  at its first converge, though the old primary's array ran.
* **A forced start from a half-copied leg md marked in sync serves its
  uncopied regions with no error.** When the leg that kept the data comes
  back before the broken array is stopped, md can end its copy onto a
  repair's new leg by recording each region it could not read as bad on that
  leg and marking the leg in sync, and the stop writes a bad-block list onto
  the leg that kept the data too, both with the same change count
  (`cnagent.md`, Known limits). The forced start refuses a named leg with
  a list unless the mark passes `BAD_BLOCKS`, and passing it drops the
  list (Repair, Forced start), which is right for the leg that kept the
  data. While the repair is open a named new leg with a list needs
  `COPY_TARGET` as well; once the repair has finished, the new leg is a
  leg of the `leg_list` like any other, as is a leg md re-added earlier,
  and `BAD_BLOCKS` passed on such a half-copied leg serves the regions md
  never copied as whatever that leg held there. Which leg died last is the operator's to
  read in the leg rows, and the list's length per member in
  `InspectGroup`.
* **A forced start from an older copy restores one group, not the pool.**
  Each group is an array of its own under the pool, and the pool's meta
  group, which holds dm-thin's metadata, is apart from its data groups
  (`cnagent.md` CN13), so a forced start leaves the pool's other groups as
  they are. After a data group starts from a leg that left its array
  earlier, such as a retired leg taken back, each block the pool rewrote
  in that group since the leg left reads the leg's older bytes, and each
  block the pool first mapped there since reads what the leg holds at that
  place, which the pool never wrote there and which may be another pool's
  bytes ([D15]): the copy below the pool no longer carries every block the
  pool has written. A meta group started from an older copy gives the
  other mix inside the pool, older mappings over data groups that kept
  their newer writes: a block first mapped since reads zeros, as an
  unmapped block of a thin device does; a block that a thin device or its
  snapshot rewrote since, while the two shared it, reads its older bytes,
  since dm-thin gave the rewrite a new block and the older mapping names
  the shared one; a block freed and given out again since reads what the
  pool wrote there later, which may be another thin device's; and a thin
  device created since has lost its id, which its row reports (`cnagent.md`
  CN14). Neither mix of bytes reads as an error (Repair, Forced start).
* **A retired leg that a cancel gives back may not be the copy it was.**
  When a repair takes a retired leg back, the primary can add it to md
  before the abort flag reaches the primary: md writes the array's
  superblock on it and may copy onto part of it. When md then holds it
  without a place, failed during the copy or not yet in a place, the
  primary removes it and confirms the abort, and `CancelRepair` lists it
  again as that retired leg with its old time. Its side then holds the
  array's superblock, and maybe the array's newer data where md copied, in
  place of the data the leg held when it left the array; its record says
  so by its `partial` mark when the sp worker saw md hold it, and not
  otherwise (Retired legs; "A taken-back leg md held only briefly can
  come back with no partial mark", below). A forced start that names another member before the
  repair's abort flag reaches the primary zeroes the taken-back leg's
  superblock
  before its assembly (Repair, Forced start); when that pass ends before md
  adds the leg, and the repair is then aborted and cancelled, the leg comes
  back with its data as it was but no superblock, so a later take-back of it
  is added with no refusal and copied whole, and a forced start from it is
  refused, since it reads as no full member.
* **The finish of a worker's repair at the retired-leg bound can give back
  the only whole older copy.** That finish chooses the retired leg to give
  back by its time alone among the legs that are not kept (Repairs), and
  no finish waits for md's resync,
  so a newer retired leg can hold part of the data: once a group holds
  `MaxRetiredLegPerGrp` retired legs, a finish can give back the one that
  is a whole copy and keep the partial ones. The in-sync leg keeps the
  data, so no data is lost; a retired leg's record does not say whether
  the leg was in sync when it left: its `partial` mark records only that
  md held it as a taken-back new leg (Retired legs).
* **A taken-back leg md held only briefly can come back with no partial
  mark.** The worker sets the mark from the report each pass reads
  (`dnv-worker.md` AR11), and the primary's latest report replaces the one
  before it, so a hold md begins and ends between two passes leaves no
  mark: md adds the leg and fails it at once, say, and the abort's own
  removal of the failed member comes before the next pass, whose report
  then confirms the abort with no leg held; nor does a failed `mdadm
  --add` that wrote the member's superblock before the kernel refused it.
  The cancel then gives the leg back with no mark (Retired legs). Its own
  superblock still says what md left on it, a half-copied member or a
  spare, which the agent's read at a later forced start refuses
  (`cnagent.md` CN12), so the start fails with a reason, and no data is
  served from it.
* **A whole new leg starts its array alone only where md recorded the
  other legs as failed.** When both `leg_list` legs of a group are dead,
  an assembly starts the array degraded from a repair's new leg that holds
  the whole data only if md recorded those legs as failed; otherwise the
  group waits for its legs, as a group whose survivor mdadm will not start
  alone does ("Make sure all groups are available"; `cnagent.md` CN12). An
  operator's forced start from that new leg waits as well, for the
  `leg_list` leg that is not the repair's bad leg, since it starts the
  array only while every other member it keeps is available; once that leg
  is back, it can start the array from the new leg where md will not
  (Repair, Forced start).
* **Retired legs keep their extents until a whole group lets them go.** A
  retired side keeps its extents and its place in its DN's
  `side_ptr_list`, and the retire timer deletes one only on a group whose
  array is whole, with no repair and no leg health epoch, and only where
  reactions run, and never one that carries `keep`; so a group that does
  not come back whole keeps its retired legs until the operator deletes
  them or a worker's repair of the group finishes and gives back the
  oldest that is not kept, a group whose retired legs are all kept holds
  its worker's repair in STARTED until the operator clears a flag or
  deletes one, and an operator's repair with
  a fresh new leg is refused on a group that holds `MaxRetiredLegPerGrp` of
  them (Retired legs, Repair; `dnv-worker.md` AR12).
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
* **A host that still holds a lost cntlr's path refuses the path of its
  replacement.** A cntlr replacement keeps the lost cntlr's `cntlid_slot`
  (`dnv-worker.md` AR7; cntlid slots), and the replacement's node can give
  the host's connect the CNTLID the host's controller to the lost cntlr
  holds, as nvmet draws from the slot's start on a kernel that holds no
  controller in it. The host's kernel refuses a controller whose CNTLID
  another controller of the subsystem holds unless that one is being
  deleted ("Duplicate cntlid", seen in the lab), and a controller to a
  node that is gone keeps reconnecting until its loss timeout. So the host
  gets no path to the replacement until it drops the lost path. A host
  that follows the discovery log drops it once the records withdraw the
  lost cntlr (Host view). A node of the Kubernetes driver drops it only
  once it holds a listed cntlr's path that shows the volume's namespace
  (`csi.md` CSI15), and the replacement's path cannot be that one, so a
  node that holds no other such path, as on a pool of one cntlr, whose
  replacement no failover precedes (`dnv-worker.md` AR7), keeps the lost
  path, which its connect lets reconnect for ever (`csi.md` CSI14): the
  volume's IO waits with no error until that path ends, by a reconnect
  refused with DNR or the operator's `nvme disconnect -d` of that
  controller, and the mount does not survive that end (A mount does not
  survive the loss of its last path, below). The way out is the
  operator's: that disconnect on the node, after which a later pass of the
  follower connects the replacement, and then a new mount of the new
  device, which the old mount does not follow: for a filesystem volume the
  end of the volume's pods on the node and the kubelet's unstage before a
  new pod starts there, and for a block volume a new pod (`csi.md` CSI14;
  `operations.md`, A one-cntlr Kubernetes volume after a cntlr
  replacement). A path connected by hand stays (above).
* **A removed host keeps its connection where the cn agent runs without the
  cut.** nvmet checks a subsystem's list only when a host connects. A cn
  agent whose start check finds no cause runs in cut mode, and ends the
  nvmet connection of a host taken off the list while the kernel can
  (Primary cntlr, step 6; `cnagent.md` CN33), which takes nvmet's debug
  directory (`CONFIG_NVME_TARGET_DEBUGFS`, a kernel of 6.11 or newer), nvmet
  loaded, debugfs mounted and no lockdown; most distributions build their
  kernels without that option. One whose check finds a cause, started with
  `--ignore-host-disconnection`, runs without the cut until it is started
  again, even once the cause is gone (`cnagent.md` CN-CM2, CN33). On such a
  controller node a host the CSI driver's detach takes off the list
  (`csi.md` CSI10) keeps its controller and its IO until its node plugin
  drops the path (`csi.md` CSI15) or it disconnects, and, where that node is
  the primary, the detach's wait and the next attach's pass with no cut
  (`csi.md` CSI10). A plugin that cannot run, or cannot read a cdc, drops no
  path on its own, so there a detach Kubernetes forces by a force-deleted
  pod, a deleted Node object or the out-of-service taint, while the host is
  cut off from Kubernetes and from a cdc the plugin follows, can leave the
  old host writing beside the host the volume moves to, and dnv reports no
  error for it.
* **A Kubernetes node's cdc list that leaves out a cdc drops the paths of
  that cdc's volumes** (`csi.md` CSI15). The node plugin follows the cdcs of
  its own configuration alone, so a list that leaves out every cdc of a range
  that serves volumes staged on the node reads, once the listed cdcs answer,
  as a detach of each of those volumes: the plugin drops their paths, and
  their mounts do not survive it (A mount does not survive the loss of its
  last path, below). A listed cdc whose range narrows does the same to the
  volumes that leave its range while a node's list names no cdc that took
  them. The list names a cdc of every range, and a change of it takes a
  restart of both plugins, so a change of the cdcs starts the new cdcs with
  their ranges while the old ones still serve every volume, writes the list
  of every cdc that still serves after the change, the new ones and the old
  ones that stay, restarts the plugins, and only then narrows an old cdc's
  range or stops it (`operations.md`, Change the cdc addresses of the
  Kubernetes driver). The list leaves out each cdc the change stops: a
  listed cdc that cannot be reached holds every path drop on the node, a
  failed-over primary's among them (A removed host keeps its connection
  where the cn agent runs without the cut, above).
* **A kernel wait on a cntlr or a cdc that does not answer stalls every
  stage on a Kubernetes node.** The node plugin runs its connects, its
  discovery connects and log reads, and the last unstage's drop of the
  discovery connections one at a time (`csi.md` CSI14, CSI15). The command
  bound of its connects and reads ends a TCP connect and the wait for a
  connection's first message, and no wait the kernel holds whatever the
  signal: a Connect command to a cntlr or a cdc that takes the TCP connection
  and does not answer, a discovery log read on a persistent discovery
  connection whose cdc keeps the connection and does not answer, and the
  delete of a connection to such a cdc. Each holds every stage and every pass
  of the node for up to the kernel's admin timeout, a log read until the
  error recovery of its connection ends it, once the connection's
  keep-alive fails or, while the cdc still answers the keep-alives, once the
  read's admin timeout passes; the distribution kernel the lab runs starts
  that recovery half a keep-alive period late, where the kernel's own source
  starts it at once, so such a wait comes to about a minute or a little
  more. So a cdc twin whose machine stops without closing its connections
  costs every node one such wait, besides holding the drops while it is
  away, and a cntlr or a cdc process that answers keep-alives and nothing
  else costs it once per pass.
* **A mount does not survive the loss of its last path.** The node
  plugin's connect never gives up reconnecting, so its mount survives an
  outage of every path, the kernel holding its IO and reconnecting onto the
  same device, and the plugin keeps a path the cdc withdrew until a listed
  cntlr's path shows the volume's namespace, or until the cdcs list no
  cntlr for the subsystem, as after a detach or the disable of a pool's
  only cntlr (`csi.md` CSI14, CSI15). A cntlr replacement on a pool of one
  cntlr keeps the mount only while the old path lasts that long (its
  controller node down, or its port listening for no other subsystem; a
  port that serves other subsystems refuses the old path's next reconnect
  with DNR once the old export is gone, and the old path ends), and only
  where the replacement's node gives the host a CNTLID other than the one
  the old path holds, without which the replacement's path never joins (A
  host that still holds a lost cntlr's path refuses the path of its
  replacement, above). A host whose connect sets no controller-loss limit,
  nvme-stas's among them, keeps the kernel's default, past which the
  kernel deletes the controller. And a refusal with DNR ends a path's
  reconnects for good on any host: one from a cntlr's port that listens
  for another subsystem before the volume's is built again, or one from a
  subsystem whose cntlid slot has run out (cntlid slots). Once the last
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
  operator's: disabling the primary starts a failover with no threshold wait
  where an enabled standby with a zero health epoch exists (`dnv-worker.md`
  AR5). Since that rule takes, of those it does not pass over, the one
  whose reports read the fewest legs in error, the smallest `cntlr_id`
  between equals, whatever the hosts see, and a standby's disable starts no failover, the operator first
  disables each such standby that a host using the pool cannot reach, and
  disables the primary only while such a standby that every such host
  reaches is left; the operator enables each disabled cntlr again once
  every such host reaches it, since a disabled cntlr is never a candidate
  and an enabled one is. With no such standby a disable starts no failover
  and takes the primary out of the discovery records (Cntlrs), so a host
  that follows the log drops its last path. So where none that every such
  host reaches is left, the operator disables nothing more and enables
  again each standby it disabled (`csi.md`, The node plugin;
  `operations.md`, A fault only a host sees).
* **An old primary that cannot apply its demotion within the demotion
  hold fails IO from the fence.** An agent whose demotion waits behind a
  slow converge for the cntlr's locks (`cnagent.md` CN1; the head-of-line
  blocking above) applies it only after the sides have fenced its legs,
  and until then answers IO errors on its still-optimized path to every
  host still on that path — a host of A stale discovery view keeps a
  withdrawn path or A path that nothing following the discovery log manages
  is never dropped, above, or one whose discovery-log follower drops the path
  later than the demotion hold ends (Failover). Such a host can also lose
  an acknowledged write (A failover while the old primary serves can lose
  an acknowledged write, above).
* **Many pools built at once age the disk nodes' side reports.** A disk
  node that builds the sides of many new pools at once answers the check
  rounds of the sides it has built with observations that can grow too old
  (`dnv-worker.md` HL7): each new side brings a `SyncupDn` newer than the
  DN's held request, which marks the node, cancels every read and waits for
  the node write lock behind the side converges in flight, so no side's
  read starts while one stands (`dnagent.md` SH30), as the e2e suite's
  many-pools case measures (`e2e_integtest.md`, Known limits). A side
  whose rounds miss sets its health epoch. It starts no reaction while the
  side threshold, which leg repair counts from that epoch (`dnv-worker.md`
  AR8), is longer than such a build's stretch, as the default is by far,
  and it holds back the retire timer of its group meanwhile
  (`dnv-worker.md` AR12). A side threshold set shorter would repair healthy
  legs while pools build. The controller node has no such limit for its cntlrs:
  a `SyncupCn` that only adds cntlrs holds off no read of a cntlr built
  already (`cnagent.md` CN7),
  and that case's build fails no pool over (`e2e_integtest.md`, The cases).
  A Kubernetes cluster makes this shape when it creates many volumes at
  once (`csi.md`, Known limits).
* **A promotion that outruns its sides can leave a group's array inactive.**
  A new primary whose converge runs before a group's sides have opened its
  path assembles the group's array from the legs it reaches. mdadm refuses
  a RAID1 array from one of its two members whose superblock still counts
  both and leaves no array (`cnagent_integtest.md`, Lab facts), so the next
  converge, a later change of the pool's (`dnv-worker.md` RW14) or the one
  the worker re-sends once a read names the array absent (`dnv-worker.md`
  RW4), assembles it from both legs, as it does where its time limit,
  `MdBuildTimeout` (`dnagent.md` SH15), ends an assembly before mdadm has
  added a member; but where that limit ends one after mdadm has added a
  member and before mdadm has started the array, md holds the array
  inactive with the members added. The same converge reads the array
  again and stops it when every member is a leg wrapper of this pool, and
  the next read names the absent array, so the worker's re-send assembles
  it from both legs, or, while the group's forced-start mark stands,
  starts it from the one leg the mark names (`cnagent.md` CN12, The forced
  start); an inactive array the converge could not stop is named only
  where CN12's re-assembly would take it, never with a forced-start mark
  in its group's record or the group's `operator_in_charge` flag set
  (`cnagent.md` CN12, The re-assembly; CN30), and one held open by
  another device is not.
  That limit is longer than the soft timeout, so the stop is rare; it
  still costs a round and a converge. Seen once in the
  e2e suite's many-pools case at 64 pools, on a pool failed over twice in
  a row: on
  its second new primary, while the disk nodes were still opening paths,
  the agent's records show the promotion's assembly of the data group from
  one leg refused, then the converge of the pool's next revision, which
  came before any read named the array absent, ended by its time limit's
  SIGTERM while it assembled the array from both legs, then the group read
  `inactive`, with md holding the array with one member.
* **An old primary cut off from the network serves again for a moment when
  it comes back.** Cut off, its agent hears no syncup, so its namespaces stay
  in their optimized group while the failover moves the pool, and its sides
  fence its legs. Back, it turns them inaccessible once its fence watch
  reads a leg path in the standby group and none optimized (`cnagent.md`
  CN34), which its own leg connections give it as they reconnect, or in
  the converge of the demotion the worker sends it, whichever comes first,
  while a host's controller to it reconnects at its own retry: a host whose
  path comes back before the node's first leg path sends its writes down a
  path that answers optimized, and the fenced sides fail them, until then.
  Measured in the e2e suite's many-pools case (`e2e_integtest.md`, Known
  limits). No acknowledged write is lost: the failed writes are reported
  failed.
* **A cntlr replacement of a serving primary can still fence it first.** A
  replacement deletes the cntlr it replaces, so that cntlr gets no
  demotion; the replacement's fan-out holds the sides and the other cntlrs
  for `DemotionHoldTimeout`, which no report ends (`dnv-worker.md` RW22),
  so that its CN, which learns of the replacement from its own node's
  syncup, usually tears its stack down first. A teardown slower than that
  bound, or a coordinator that changes before the hold ends after a
  replacement an older build committed or one whose new primary a failover
  demotes inside that hold (below), lets
  the sides drop its exports first, and until that teardown it answers IO
  errors on its still-optimized path to every host still on it. The case
  needs a pool with no failover candidate — the sole-primary replacement
  of Automatic reactions; the replacement's path comes with its build. A node of the Kubernetes driver keeps the old primary's path
  until the replacement's path shows the volume's namespace (`csi.md`
  CSI15), so its IO can meet those errors until that teardown, or until
  the node drops the old path, which it does once the replacement's path
  shows the namespace, if that comes first, and never while the old path
  holds the CNTLID the replacement's node gives the host (A host that
  still holds a lost cntlr's path refuses the path of its replacement,
  above); after the teardown the old path reconnects and its IO waits,
  unless the old port refuses the reconnect with DNR (A mount does not
  survive the loss of its last path). A host on the old primary's path can
  also lose an acknowledged write (A failover while the old primary serves
  can lose an acknowledged write, above).
* **A DN's metadata area can refuse a migration the count allowed.** A
  migration's run is contiguous, and a release can commit before the DN
  frees the run, so an area whose free units lie in runs too short, or
  that still holds a run the count gave back, keeps a migration destination
  waiting, its rows provisioning, until a run comes free (Metadata units;
  `dnagent.md` DN13); the source keeps serving and the migration does not
  start.
* **A clone whose clone meta group is lost stops.** A clone's progress is
  only on its clone meta group (Clone metadata durability): when no cntlr
  can assemble the group — every leg of it dead, or only a leg left that
  mdadm will not start alone — the primary builds no dm-clone, and while
  no dm-clone of the clone serves, the destination td's namespaces stay
  parked and inaccessible, their hosts' IO queued; leg repair creates no
  repair unless another leg of the group's `leg_list` has no health epoch
  and the primary's latest report holds it in sync, nor while the group's
  array does not run (`dnv-worker.md` AR8), so the dead legs stay in that
  `leg_list`; where a worker's repair was finished while md still copied
  onto its new leg and the leg md held in sync then died, md will not
  start the group from its legs alone (`dnv-worker.md`, Known limits). The
  clone waits until enough of them are back for a cntlr to assemble the
  group — at least one, and more where mdadm will not start the one alone
  — or until an operator force-starts the group from a leg that holds a
  full copy (Repair, Forced start), and nothing the control plane does on
  its own brings it back sooner. The source is untouched,
  and the operator may delete the clone with `force` instead. A dm-clone
  that an operation failing on its metadata device takes out of read-write
  mode reads `RES_STATUS_ERROR` until the role moves, while a dm-clone
  that serves and whose copy is whole writes no metadata, so it serves on
  over a group whose legs have all failed, until it has to be built again
  (`cnagent.md`, Known limits).
* **A clone's drain can give its clone meta group back before the primary
  removes the dm-clone** (`dnv-worker.md`, Known limits): the drain's last
  transaction waits for no agent, so a DN can tear a side of the group
  down under a live dm-clone. A copy that is whole writes no metadata and
  loses nothing then, and a delete without `force` needs a whole copy
  (Clones), so only a forced delete of a clone still copying can see IO
  errors on its destination until the primary's next converge removes the
  dm-clone.
* **A migrating leg whose serving side dies waits where nothing else of
  its group is in sync, without limit in a `RedundNone` group or after a
  cutover whose copy is not whole, and one whose destination dies
  after the cutover, before its copy is whole, keeps its group one leg
  short where md holds another member in sync** (`cnagent.md` CN10;
  `dnv-worker.md` AR8 and Known limits). In an
  md-raid1 group where md holds another member in sync, the primary cuts
  the leg's other path (`cnagent.md` CN10), so md fails the member and the
  group serves on its other legs. Where it does not cut — a `RedundNone`
  group, which leg repair never touches (`dnv-worker.md` AR9), or one with
  no other member in sync — a write to the leg waits on the live
  inaccessible path, on a kernel that counts such a path (`cnagent.md`
  CN10): in a `RedundNone` group until the serving side returns; in an
  md-raid1 group until then or until leg repair ends the migration
  (`dnv-worker.md` AR8), save after a cutover whose copy is not shown
  whole, which it does not end. That end keeps the serving side, so the
  path to the side that leaves goes, as that side's disk node removes its
  export (`dnagent.md` DN6) and the CN disconnects it (`cnagent.md`,
  `NvmeHost.DisconnectDevice`), and the write fails on the array's last
  member in sync: md marks the array broken (`cnagent.md` CN29), the
  primary's row of the group reads `ERROR`, the worker fails the primary
  over where it has a candidate (`dnv-worker.md` HL2, AR5), a pool with
  none waiting for the cntlr replacement (`dnv-worker.md` AR7), and the
  group waits for that side or a forced start, leg repair's gate on the
  group's row, and then its healthy-leg test, holding the group's repair
  (`dnv-worker.md` AR8). Leg repair acts only
  once the primary has reported the leg's stalled probe (`cnagent.md`
  CN11; `dnv-worker.md` HL2), and a read whose status read of the slice's
  pool waits behind a commit that waits on the leg reports nothing and
  holds the cntlr's lock (`cnagent.md` CN10, CN28; `dnagent.md` SH17): on
  a pool that commits while the write waits, in either kind of group, the
  primary's observation grows too old (`dnv-worker.md` HL7) and the
  worker can fail it over first (`dnv-worker.md` AR5). No run covers a
  migrating leg with no other member in sync. When the destination dies
  after
  the cutover, before its copy is whole, neither side alone is the leg:
  the source misses the writes since the cutover, and the destination the
  blocks not yet copied, which hold old bytes on its disk. The worker
  neither cancels nor finishes, and logs why; the group stays one leg
  short, or, with no other member in sync, its writes to the leg wait,
  until both sides answer and the primary puts the leg back, the
  copy then going on to its end (`cnagent.md` CN12), or until an operator
  ends the migration, whose `force` costs what `CancelMigration` and
  `FinishMigration` say (Migrations): where one side is gone for good, the
  end that keeps that side alone leaves the leg for leg repair to replace
  (`operations.md`, Ending a migration with force).
* **A replacement of the primary an older build committed can fence the
  old primary first when the pool's coordinator changes during its
  demotion hold**
  (`dnv-worker.md` RW22 and Known limits). A replacement deletes the old
  cntlr, and a coordinator that has just started has no child of it; it
  finds the deleted primary by the mark the replacement leaves on the new
  primary's record (`replaced_revision`, `replaced_cntlr_id`), which an
  older build does not write. So when the pool's coordinator restarts, or
  the pool's shard changes owner, after such a replacement of the primary
  and before that fan-out's demotion hold has ended, the new coordinator
  tells the sides at once, and they can fence the old primary while it still
  serves; until its CN tears its stack down, it answers IO errors on its
  still-optimized path to every host still on that path, and such a host
  can also lose an acknowledged write (A failover while the old primary
  serves can lose an acknowledged write, above). A failover has
  this window only when a replacement deletes its old primary inside the
  demotion hold and the pool's coordinator changes before that hold ends,
  as a replacement of a standby leaves no mark; otherwise the old
  primary's record names the demotion. A replacement whose new primary a
  failover demotes inside the replacement's demotion hold has the window
  of IO errors too when the pool's coordinator changes before that hold
  ends, since the failover clears the mark and the new coordinator's hold
  then waits only for the demoted cntlr's report; its fence round still
  orders the legs' fences, so the loss of an acknowledged write does not
  follow.
* **Read-only reaches a CN only with its converge.** A CN that has not yet
  converged to a revision carrying `SP_LEVEL_READONLY` keeps serving
  writes until it syncs; there is no DN-side enforcement point that could
  close the gap ([D11], SpLevel).
* **A pool can run out of space.** Auto-grow is best-effort — a grow can
  find no DN candidates, a slice whose data list is full takes no more
  group (GrowSlice; `dnv-worker.md` AR6 and Known limits), and nothing
  reserves space ahead — so a pool's data space can run out before a grow
  lands. The cn agent writes no feature argument to the thin-pool table but
  "no_discard_passdown" while a leg of the slice has two sides, never
  "error_if_no_space" (`cnagent.md` CN13 gives the table), so an exhausted
  pool behaves as
  dm-thin's default "queue_if_no_space": IO needing a new block queues for
  the kernel's "no_space_timeout" (a dm-thin module parameter) and then
  fails with EIO, while already-provisioned blocks keep serving. A
  `low_water_mark_pct` above a hundred percent switches auto-grow off
  (Common validation). A grow also waits, and no later grow of its kind of the slice
  runs, while its new group is not ready (a disk node that zeroes the new
  side very slowly, or cannot): the worker takes the group back only when
  that disk node carries a health epoch (`dnv-worker.md` AR6), the status
  read lists the wait past `side_unhealthy` (Clusters), and an operator's
  WithdrawGrow takes it back.
* **A host discard frees pool space only where it covers, on every slice, a
  whole aligned block.** dm-thin frees whole blocks only, completes a
  shorter or misaligned discard with success, and advertises one block as a
  thin device's discard granularity; dm-stripe hands each slice its
  contiguous share of a discard unsplit, where it splits a write at every
  stripe boundary (raid0 bitmap math). So a host discard frees a block on a
  slice only where its share there covers an aligned whole block, which,
  with a `stripe_size` below `data_block_size`, takes a host range of nearly
  the slice count times `data_block_size`, and an aligned range of that size
  frees one block on every slice; `fstrim` can report success and free
  nothing. A `stripe_size` equal to `data_block_size`, the default of a
  cluster conf that names no stripe, when its block is no larger than the
  largest stripe, makes one aligned host block one pool block; a pool that
  names no stripe takes its cluster's stored stripe instead, whatever its
  own block, narrowed where its slice count times that stripe is over the
  stripe's product bound (Common validation; Storage pools), so such a pool
  of more than four slices at the defaults has a stripe below its block.
  Measured in the lab (`cnagent_integtest.md`, Cases, discard) at a 1 MiB
  block, every discard freeing exactly the blocks this rule gives on each
  slice: on one slice, an aligned discard of 4 MiB freed four blocks and one
  of 512 KiB none; on two slices with a 64 KiB stripe and with a stripe of
  the block, and on eight slices with a 64 KiB stripe, an aligned discard of
  four times the slice count times the block freed four blocks on every
  slice, one a stripe short of the slice count times the block freed one
  block on every slice but the last, and an aligned discard of one block
  freed one block on one slice where the stripe is the block and none where
  it is smaller. On one slice, where the stripe is the block, a host's
  `fstrim` on an ext4 file system of a volume, after the removal of three
  4 MiB files, freed 13 MiB of the pool's blocks, the files' 12 MiB and
  1 MiB more (`e2e_integtest.md`, The cases, ops).
* **Controller node budgets cap a cluster's group space.** Every cntlr of
  a pool, a standby as much as the primary, charges its controller node
  the full size of the groups of the pool's slices (Terminology and object
  model; Per-operation allocation), and only those: the clone meta group
  is in no cntlr's footprint. The budget is set once, at
  `CreateControllerNode`, from the `GetCnSize` reply (Size → extents;
  Controller nodes), and no call changes it, so the budgets, divided by
  the pools' cntlr counts, cap the group space of a cluster whatever its
  disks hold. A node whose agent states no budget takes the largest,
  `MaxCnCap`, so the cap binds a cluster whose operator set budgets, or one
  whose group space passes its controller nodes' count times `MaxCnCap`
  over the cntlr count. A controller node v0.1.0 created with no budget
  keeps that build's smaller default, as no code rewrites a stored
  `total_ext_cnt`: only emptying, deleting and creating the node again
  gives it another budget. The capacity read names the budget when it is
  the limit a cluster reaches first (Clusters, GetClusterCapacity); an
  auto-grow refused for want of budget shows as the worker's `reaction
  skipped` record (`dnv-worker.md` AR6) and as a grow row of the status
  read (Clusters, GetClusterStatus), the pass going on to the reactions
  after it when its own check finds the shortfall (`dnv-worker.md` AR2),
  while an operator's `GrowSlice` is refused `RESOURCE_EXHAUSTED`
  (GrowSlice).
* **A pool's thin ids run out.** dm-thin takes no thin id above
  `MaxThinDevId`, and a pool hands out each thin id once, the restore of the
  next bullet aside, so a pool creates a bounded number of thin devices over
  its life, and each id step spends up to `ThinIdStepStride` of them
  (Clusters); past that bound the pool refuses new thin devices (Thin
  devices), which need another pool.
* **A restore can hand out a pool's thin ids again.** The id step moves a
  pool's `next_dev_id` by `ThinIdStepStride` (Clusters), so a pool that
  handed out more thin ids than that between a backup and its restore hands
  some of them out again after the restore. A new plain thin device that
  takes such an id while its pool still holds it is refused while the id
  maps blocks, whatever its create message answered, and while the pool's
  records of its ids cannot be read: the primary does not adopt the id, and
  the volume waits for an operator (`cnagent.md` CN14). A new snapshot that
  takes such an id is not refused, since a snapshot's id maps its origin's
  blocks anyway, and serves the old id's blocks, data included. The refusal
  has a false case of its own: a host write to a new volume between its
  build and its created flip, followed by anything that makes a primary
  build the volume again before the flip — a failover, a reboot of the
  primary's node, or a level that drops the pool and is raised again —
  makes that primary meet the volume's own id with data and refuse it;
  `operations.md`, A new volume refused for a thin id that holds data,
  tells the two cases apart. Both stay inside one pool. On a cntlr that
  holds the pool (`cnagent.md` CN14), the cn agent deletes the thin id of
  each thin volume the restored state does not name, but only once the
  sweep that removes the volume gets through (`cnagent.md` CN21); on any
  other cntlr, such as one the restored state makes a standby or does not
  name, that sweep only removes the volume. An id that no thin volume maps
  stays in the pool until a sweep of the pool's ids deletes it
  (`cnagent.md` CN14). The restore check names, before the agents' stores
  are reset, each thin device a restore loses on the pools it sees and
  whether a new volume of its pool can take its thin id again (Controller
  nodes, CheckControllerNodeRestore).
* **A restore can make an old term match again.** A term is a pool
  revision (`primary_revision`, Terminology and object model), and a
  restore takes the pool's revision back to the backup's, so the failovers
  after it write terms that ones before it wrote. The restore's steps
  delete every agent's local files (`operations.md`, Restore etcd from a
  backup), with them every kept term, so a primary of the restored state
  whose record carries a term removes a stack that does not serve before
  it builds, and keeps one whose namespaces still serve (`cnagent.md`
  CN35). Three cases keep a stack of an earlier term, with the stale
  metadata CN35 is about. A primary of the backup that a failover after it
  demoted while its agent was down, until the restore deleted its files,
  still serves its old stack, which it keeps. A primary of the backup whose
  record carries no term, a pool's first primary, keeps any stack it
  finds, serving or not, as one demoted after the backup and whose sweep
  stopped part way leaves. An agent that keeps its files keeps its terms
  too: once the pool's revision climbs back past them, a failover can
  write a term that agent kept for a stack of an earlier term. In each,
  the pool loses the other primary's writes since.
  In the first, the restore check reads the pool
  `RESTORE_VERDICT_MAY_BREAK` on the other primary's node, whose agent
  holds the role the backup does not give it (Controller nodes,
  CheckControllerNodeRestore).
* **One cntlid slot can serve most subsystems of a kernel.** nvmet draws
  every controller id from one id space per kernel, a subsystem's range
  being bounds inside it (cntlid slots), every new side but a migration
  destination takes the first slot of its pool's `cntlid_slot_list`
  (Storage pools, Clones, Repairs; a grow's sides alike, `firstCntlidSlot`),
  the first cntlr created of every pool takes its list's first entry too,
  and a controller node and a disk node partition the space alike. So on a
  kernel that takes many connects in one slot — a controller node whose
  cntlrs all sit in one slot, as the pools' first cntlrs do where their
  lists start with the same slot, as the default list does, each host
  connect to one of their subsystems taking an id, or a machine that runs
  both roles, whose side exports draw from the same slot — that slot's ids
  can run out while the other slots' are free, and nvmet then answers
  Connect with CTRL_BUSY and do-not-retry: a cntlr's connect to a leg fails,
  and the cntlr's reads name the side, which has no controller, so a
  re-sent `SyncupCntlr` tries the connect again every second round at most
  (`cnagent.md` CN10); a host's connect is refused; and a
  path mid-reconnect is deleted, since the kernel reconnects no controller
  refused with do-not-retry. Read in the kernel's nvmet and NVMe host
  sources, not in the lab.
* **A created td is never re-created by message** (`cnagent.md` CN14): a
  pool that has lost a created td's thin id reads `RES_STATUS_ERROR` with
  the lost-id reason (Live-state reporting) on every converge, which
  belongs next to the missing thin-metadata repair
  path above — pool-metadata loss is an operator-intervention event — and
  what a lost id costs in failovers and replacements is `dnv-worker.md`,
  Known limits.
* **A fault of a clone's source does not itself move the role**
  (`cnagent.md`, Known limits; `dnv-worker.md`, Known limits): the clone's
  `clone_id_to_target` row reads `RES_STATUS_MISSING`, which sets no
  health epoch, so through that row neither a fault at the source nor one
  in the primary's own path to it fails the primary over or replaces it
  while the copy waits. A source endpoint the primary holds no controller
  for is named by its reads (`cnagent.md` CN18, The clone names), so the
  worker re-sends its `SyncupCntlr` every second round at most and each
  converge tries the connect again within its pass's budget, holding the
  cntlr's reads off while it runs (`cnagent.md`, Known limits); a source
  whose every endpoint has a controller but which has no namespace is
  named by nothing and costs no converge. A build of the clone's dm-clone
  goes on once one of the source's endpoints has a live controller and
  the source namespace is there: an endpoint that does not answer, as a
  dead source cntlr's, is named by the target row and tried at the end of
  the converge, or, on a build with no controller yet, once before the
  endpoint that answers when it is listed first, outside the pass's wait
  budget (`cnagent.md` CN18 step 1). A build that cannot
  connect the source at any endpoint, or finds no source namespace, while
  the fault lasts — after a role move or a CN reboot, among others —
  takes the clone out of service until the source comes back or the clone
  is deleted with `force`. A clone whose copy the current primary has
  reported whole is latched by the worker's next pass that reads the report
  and passes the pass's gates (`dnv-worker.md` CLD13), and the drain takes
  the dm-clone off the volume. What is left is a copy no such pass read
  whole — the role moved or the CN rebooted before it, or a gate of the
  pass held it — whose new build needs the source again.
* **Worker membership tolerates, but does not repair, a partitioned
  observer** ([D17]; `dnv-worker.md`, Known limits).
* **Undriven windows are part of the membership design** (`dnv-worker.md`,
  Known limits): revision keys are durable, so convergence is delayed, not
  skipped.
* **An operator's open repair keeps the worker from repairing its group**
  (`dnv-worker.md`, Known limits).
* **A new leg the primary never reports keeps its repair CREATED**
  (`dnv-worker.md`, Known limits).
* **A reaction pass reads the pool from etcd every interval**
  (`dnv-worker.md`, Known limits).
* **The leg probe reports failed or stalled, never slow** (`cnagent.md`,
  Known limits).
* **An array created on a kernel of a newer series can be refused by an
  older kernel** (`cnagent.md`, Known limits).
* **A slice's data space is capped when its SP is created**: every data
  grow appends a group of the slice's first data group's size, and a
  slice's data list holds at most `MaxGrpCntPerSlice` groups
  (Per-operation allocation, GrowSlice); what the worker does at that cap
  is `dnv-worker.md`, Known limits.
* **A reload fails closed** (`dnagent.md`, OS wrappers — `dm.go`,
  `nvmet.go`, `nvmehost.go`): a dm reload whose load fails leaves its
  device suspended on its old table, so [D12]'s bound on a suspension
  holds only as far as the reloads succeed; what that costs on each role
  is `dnagent.md`, Known limits, and `cnagent.md`, Known limits.
* **A node deleted with `force` keeps the leftovers.** A forced
  `DeleteDiskNode` or `DeleteControllerNode` asks no agent, and the stop of
  a deleted node's revision worker sends no last syncup (`dnv-worker.md`
  SW3), so the node keeps every device, export, array and connection its
  last sweep had not removed, and its agent rebuilds what its stored request
  names at every start (`dnagent.md` DN2; `cnagent.md` CN2) until the
  node's files of the store are deleted (Disk nodes); the operator stops the
  agent, removes them by hand and deletes the node's files of the store,
  which other nodes' agents may share (`operations.md`, Leftovers on a
  node). A delete without `force` proves the node clean from its agent's latest
  observation (Disk nodes) and has one blind spot: on a controller node, an
  empty subsystem with no host and no port link, younger than
  `CnSubsysOrphanGrace`, is left alone by the node-level sweep and named by
  no verdict (`cnagent.md` CN21), so the proof does not see it; it exports
  nothing, and the first start of the agent once it reads older than that,
  whose converge of the stored request sweeps the node (`cnagent.md` CN2),
  removes it. The deleted node's request stays in the agent's local store
  either way, and is converged at every start until the node's files of the
  store are deleted.
* **A downgrade can lose data** (Upgrade in lockstep): no build replaces a
  newer one, yet nothing checks a build, so an older build started over
  what a newer one wrote runs. It ignores the fields the newer build added,
  and keeps them unchanged in a record it rewrites; a cn agent of v0.1.0
  can create an array over legs a forced start zeroed, which hold data,
  since it ignores `array_made`.
* **A leg repair v0.1.0 left open can wait for the operator** (Upgrade in
  lockstep): it carries no `force`, so the primary refuses a new leg it
  takes back from a retired leg of another array identity, and, once it is
  ABORTED, its bad leg of another identity (`cnagent.md` CN12). v0.1.0 let
  md copy over the bad leg, and over the taken-back leg when its md change
  count was not above the keeper's, refusing it otherwise. The repair waits,
  its verdict naming the refusal, until the operator aborts it, cancels it
  and creates it again with the force, which copies over such a leg at any
  count, one v0.1.0 kept out as holding newer data included; the bad leg of
  an aborted one stays out, as any member of another identity does.
* **A leg v0.1.0 took back into a repair it then cancelled reads as a whole
  copy** (Upgrade in lockstep): that build put no `partial` mark on the
  retired leg the cancel gave back, though md wrote its superblock and
  possibly part of the array on it, so once a repair takes it back again a
  forced start may name it without the override `PARTIAL` (Repairs,
  ForceStartGroup; Repair, Forced start), and only the agent's read of its superblock then
  stands between it and the start (`cnagent.md` CN12), as for a taken-back
  leg md held only briefly (above).
