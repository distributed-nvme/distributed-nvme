# dnv `main`: a digest for the SPDK work

This digest describes dnv's `main` branch at commit `cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38`
(2026-12-02), and was checked against that commit, statement by statement. `main` moves on; this
file does not. How to read a pointer such as "`cnagent.md` CN12" or "`architecture.md`, Naming"
from a clone, and what to do when `main` has changed, is in [README.md](README.md). Section 8
gives the path of every document and file it names.

It is written for someone who works on the SPDK data plane in this folder and has not read
`main`. It says what the kernel data plane does today, what replaces what, and where to look.
It restates nothing at length that `main` or this folder's own documents say better; it points.

Where to start, by question:

| Question | Section |
|---|---|
| What is dnv, which programs are there, who talks to whom? | 1 |
| What are a slice, a group, a leg, a side, a cntlr? | 2, 7 |
| Which kernel pieces does a node use today, and for what? | 3 |
| Where is the seam an SPDK back end would replace, and how is it shaped? | 4 |
| What replaces what in the SPDK data plane, and what is still open? | 5 |
| Where do the blobstore fork, `dnv_mirror` and this folder's other pieces fit? | 6 |
| Which words mean one thing in dnv and another in SPDK? | 7.2 |
| Where on `main` is the rule behind a statement? | 8 |

## 1. What dnv is, its programs, and who talks to whom

### 1.1 In short

dnv (distributed-nvme) is a distributed NVMe-oF block storage system. **Disk nodes (DN)** each
give one raw disk to the cluster, handed out in extents. **Controller nodes (CN)** run the volume
logic on top of that space: RAID1, thin provisioning, striping, snapshots, clones and live
migration. They export volumes to **hosts** over NVMe/TCP; a host joins its paths to one volume
with the kernel's native NVMe multipath, and ANA tells it which path serves IO. All volume data
lives on the disk nodes; a controller node holds none. etcd holds the desired state; stateless
control-plane programs and one agent per node make the nodes match it.

On `main` the whole data plane is stock Linux: device mapper, md RAID1, the kernel NVMe target
(nvmet) and the kernel NVMe host. No dnv process sits in the IO path: the agents configure the
kernel and the kernel serves. The data plane goes on serving what it last applied while etcd is
away, and an upgrade stops every dnv program at once ("lockstep") while the volumes keep serving
(`architecture.md`, Running without the control plane; Upgrade in lockstep). An agent that stays
away long enough is judged unhealthy by the worker, which then reacts as for a failed node.

`main` contains nothing about SPDK. The only occurrence of the string is one test value, an
SPDK-style NQN in the NQN parser's tests (`name_parse_test.go`).

### 1.2 The six programs

| Program | Role | Talks to |
|---|---|---|
| `dnv-gateway` | The API server (gRPC service `Gateway`). Checks each operator request and writes the change to etcd; builds nothing on nodes. | etcd; agents only for reads, each behind one of its calls: sizes at registration; `Get*Info` (and `InspectGrp`) behind its `Inspect*` calls; the `force` false checks of the node deletes, `DeleteClone` and `FinishMigration`; `ForceStartGroup`'s check; the parked check and read of `GetThinDeviceBitmap`; `GetCntlrInfo` behind `CreateRepair` and, with `GetSideInfo` of a migration's destination, behind `GetClusterStatus`; the restore check. The full list: `architecture.md`, System overview |
| `dnv-worker` | Makes the nodes follow etcd. One binary with three roles, any subset per instance: `dn` (drives disk nodes), `cn` (drives controller nodes), `sp` (drives the sides and cntlrs of storage pools). Judges health and runs the reactions: failover, thin-pool auto-grow, cntlr replacement, leg repair. Several workers share the work by shard. | etcd; every agent: unary `Syncup*`, `Push*Bitmap`, `GetLegBm`; the bidirectional `Check*` streams |
| `dnv-agent` | One per node: the dn agent on a disk node, the cn agent on a controller node. Builds and removes the node's devices so that the node matches its desired state, and reports the real state. Keeps the last desired state it accepted in local files. Also runs the node check (`dnv-agent check dn` / `check cn`) and the gather (`dnv-agent collect`). | **Never etcd.** Serves `DiskNodeAgent` or `ControllerNodeAgent` over gRPC; drives the local kernel |
| `dnv-cdc` | The NVMe-oF discovery service: tells a host where its subsystems are and when that changes. | etcd (watch); hosts over NVMe/TCP |
| `dnvctl` | The operator's CLI, one command per `Gateway` call. | the gateway |
| `dnv-csi` | The Kubernetes CSI driver: one storage pool per Kubernetes volume. Its controller plugin calls the gateway; its node plugin asks the cdc, connects, formats and mounts. | the gateway; the cdc; the node's kernel |

Only the gateway, the worker and the cdc talk to etcd (`introduction.md`, The six programs;
`architecture.md`, System overview).

### 1.3 How a change travels

```
operator --dnvctl--> dnv-gateway --writes the change, raises the revision--> etcd
                                                                              |
                                                     watch: a revision moved  |
                                                                              v
dnv-agent (dn or cn) <--syncup: the WHOLE desired state of one object-- dnv-worker
     |                                                                     ^
     | converge: build what is missing,                                     |
     | sweep what is not wanted                                             |
     v                                                                     |
the node's devices (dm, md, nvmet, NVMe connections)                       |
     |                                                                     |
     +--check round, at a fixed interval: revision held, clean or not, ----+
        the real state as rows --> health epochs, reactions (one more etcd change)
```

A reaction is one more change in etcd and travels down the same way (`introduction.md`, How a
change travels).

### 1.4 Networks and machines

Hosts reach only the controller nodes' NVMe/TCP ports and the cdc. Everything else sits on a
back network: the disk nodes' NVMe/TCP ports, the gateway, etcd and the agents' gRPC ports
([D19]). dnv trusts the network and root on every node and host: it authenticates no user, knows
a host only by the NQN it claims, and encrypts nothing. Linux x64 is the only platform
(`introduction.md`, Status and limits). The lab runs Ubuntu 26.04 with 7.0 kernels; the agents
need a 6.1 or newer kernel, and a controller node needs 6.11 or newer, built with
`CONFIG_NVME_TARGET_DEBUGFS`, to end a removed host's connection (`introduction.md`,
Requirements).

### 1.5 How `main` is built and tested

- Go (`go.mod` says go 1.26.5), gRPC with protobuf; the schema is `schema.proto`. One `Makefile`
  for build, generation, tests and release (`layout.md`, Directory tree).
- Unit tests sit next to the code. The agents are tested against `FakeOsClient`, a fake of the
  one path to the operating system (section 4.2); the control-plane tests run against a real
  etcd that `make fetch-etcd` downloads.
- Integration suites are shell scripts, one per suite, that drive the real programs on lab
  VMs over ssh, one suite at a time; the agent suites need passwordless sudo for real dm, md,
  nvmet and NVMe/TCP over loop devices. The worker and gateway suites run against a **fake
  agent** (section 4.5), the dnvctl suite against a fake gateway; these three need no root
  (`layout.md`, Directory tree).
- The hosted CI runs vet, a gofmt check, `bash -n`, the doc lint and `make test`, and checks that
  two release builds give one checksum. It runs no integration suite (`ci.yml`).

### 1.6 What dnv promises, accepts and leaves out

These belong to `scope.md` and shape every replacement:

- **The promise.** The data of one storage pool is never readable from another pool. It rests on
  dm-thin: a host reads a pool only through thin devices, a thin device reads a block it never
  wrote as zeros, and the pool writes a new block whole before a host can read any of it. The
  extents a pool frees go to other pools with their old bytes; the RAID1 metadata of a new leg is
  zeroed before use (`scope.md`, 3. The promise: one pool never reads another pool's bytes;
  [D15]).
- **Accepted loss**, four cases: every leg of a group lost for good; a pool without RAID losing a
  disk or its disk node; a clone losing its whole source or destination before the copy is
  complete; a migration losing a side in the windows the document names. Beside these, dnv
  accepts the loss an operator asks for, as with the forced finish and the forced start. Any
  other data loss is a defect, unless the document's section 3 or 5 marks it accepted and gives
  the reason; section 5 lists the data-loss defects known today (`scope.md`, 4. Data loss dnv
  accepts; 5. Data loss outside the accepted cases).
- **What a completed write means.** A volume reports a volatile write cache, so hosts send
  flushes. A write is durable once a later flush or a FUA write has completed on the primary.
  Without a flush, dm-thin commits a new mapping about once a second (`scope.md`, 4. Data loss
  dnv accepts, "What a completed write means"). This is one of the places where the SPDK path
  differs (section 5.3).
- **Left out** (`scope.md`, 2. What dnv does not do), among others: redundancy other than RAID1
  (for good); RAID1 with three legs (not yet); growing a volume (not yet); more than one primary
  per pool (not yet); transports other than NVMe/TCP (not yet); disks with logical blocks other
  than 512 bytes (not yet); rolling upgrades (not yet).

## 2. The object model

### 2.1 The objects

```
cluster                           one etcd can hold many clusters
+-- disk node (DN)                one raw disk; space in extents (default 1 GiB)
+-- controller node (CN)          runs cntlrs; a budget in extents, no data
+-- storage pool (SP)             the unit that serves volumes
    +-- cntlr x 1..4 (default 2)  one per CN; exactly one is the primary, the others standby
    +-- slice x 1..32             fixed at creation; one dm thin-pool on the primary each
    |   +-- meta groups           back the slice's thin-pool metadata
    |   +-- data groups           back its data; a grow appends groups
    |       group = one leg (no RAID) or an md RAID1 over two legs
    |       +-- leg               one copy of the group's data
    |           +-- side          the leg's part on one DN (two sides while it migrates)
    +-- thin device (td)          a volume: one dm-thin per slice, striped across the slices
    |                             a snapshot is a td with an origin
    +-- subsystem (NQN)           exported by every cntlr under the same NQN
    |   +-- namespace             one td as a host sees it
    +-- clone, transfer, migration, repair, retired leg   (section 3.5)
```

The counts are `main`'s constants at the pinned commit (`constants.go`): up to 32 slices
(default 2) and 1 to 4 cntlrs (default 2) per pool; the allocator gives a group at most 2 legs;
up to 255 groups in each of a slice's two lists; up to 256 cntlrs per CN and 1,024 sides per DN;
the pool's data block (the thin allocation unit) is 64 KiB to 4 MiB, default 1 MiB.

| Object | What it is |
|---|---|
| **cluster** | The container of everything. Its id is a hash of its name and its creation time, so a cluster created again under the same name gets new device names and NQNs (`architecture.md`, Terminology and object model; [D9]). |
| **DN, disk node** | A machine that gives one raw disk. Several dn agents on one machine, one per disk, are several disk nodes. |
| **extent** | The unit in which DN space (and CN budget) is counted. |
| **CN, controller node** | A machine that runs the volume logic. Every cntlr on it, standby or primary, charges it the pool's whole group size. |
| **storage pool (SP)** | The unit of volume service: cntlrs, slices, thin devices, subsystems, clones, transfers, migrations, repairs, retired legs. Under CSI, one pool per Kubernetes volume. |
| **cntlr** | One instance of a pool on one CN. The **primary** serves IO: it connects the legs, assembles the RAID1 arrays, runs the thin pools and exports the namespaces ANA optimized. A **standby** stays connected to the legs and exports the namespaces ANA inaccessible, so that a failover is fast. Only the worker changes which cntlr is primary. |
| **slice** | A vertical shard of a pool: one dm thin-pool on the primary, built from the slice's own meta and data groups. Every thin device is striped across all slices of its pool. |
| **group** | A piece of pool space on DNs, made of legs. A **meta group** backs a slice's thin-pool metadata, a **data group** its data. A group is one leg (`RedundNone`) or an md RAID1 over its legs (`RedundMdRaid1`). Each leg starts with a small **meta region** (in a RAID1 group the md superblock, the write-intent bitmap and the health block; in a one-leg group the health block alone); the rest, the **data region**, is pool space. |
| **leg** | One copy of a group's data, backed by one side, or two while a migration moves it. On every cntlr a leg is one NVMe multipath namespace wrapped by a dm-linear "leg device". |
| **side** | The DN-resident part of a leg: one or more runs of extents, the side device (one dm-linear concatenating them), and one export per cntlr of the pool. It carries the `provisioned` flag. |
| **thin device (td)** | A volume: one dm-thin volume per slice under one thin id, joined on the primary by a dm-striped "raid0". A **snapshot** is a td with an origin, taken in every slice. |
| **subsystem, namespace** | The NVMe-oF objects hosts see. Every cntlr of the pool exports the subsystem under the same NQN with the same namespace identity, so a host's kernel joins the paths into one device. |
| **clone** | A pull-copy of any outside NVMe-oF namespace into a new, empty local td, through dm-clone on the primary. Its copy metadata lives on its own **clone meta group** on DNs. |
| **transfer** | The source end of a clone: a pool exports one of its volumes over a subsystem made for this, so that a clone in another pool (or cluster) can pull it. Transfer + clone = cross-SP live migration. |
| **migration** | The live move of one leg's side to another DN, through dm-clone on the destination DN. |
| **repair, retired leg** | The replacement of a bad leg of a RAID1 group by a new leg that md copies onto; the finish keeps the replaced leg, with its data, as a retired leg. A group has at most one repair. |

### 2.2 How state moves

| Word | Meaning |
|---|---|
| **revision** | A counter per DN, CN and SP that every change of agent-visible desired state raises by one. An agent refuses a syncup whose revision is lower than the one it holds, re-applies an equal one, accepts a higher one (`architecture.md`, Common agent rules, Revision gate). |
| **syncup** | The worker's call that hands an agent the **whole** desired state of one DN, side, CN or cntlr (`SyncupDn`, `SyncupSide`, `SyncupCn`, `SyncupCntlr`). There is no partial mode and no list of removals: what the request does not name goes (`architecture.md`, Common agent rules, Full sync). A change of a pool is sent as syncups to all its sides and cntlrs (`core_glossary.md`, entry syncup; `dnv-worker.md` RW14). |
| **local store** | The agent saves each accepted request as a protobuf file (temp file, fsync, rename, fsync of the directory) before it converges, and rebuilds from these files after a restart. A request whose save fails is refused (`architecture.md`, Common agent rules, Local store; `dnagent.md` SH5). |
| **conf gate** | Agents resolve no defaults of their own; a request with a value the control plane never writes is refused before it is saved (`architecture.md`, Common agent rules, Conf gate). |
| **converge** | One pass of an agent over an object: read what the node has, build what is missing bottom-up, remove what is not wanted. Idempotent and safe to repeat after a crash. Every failure goes into a report row; the pass goes on. |
| **sweep** | The removing half of a converge: list what the node really holds, attribute each object to its pool (mostly by decoding its name, see the next row), remove what the desired state does not name. Removals come only from "actual minus desired", never from remembered failures (`architecture.md`, Teardown by sweep). |
| **deterministic names** | Every dm device, md array, local-store file and NQN with dnv's prefix has a name built from fixed parts: mostly the cluster, the node, a kind code and object ids, every dm kind with the pool's id first (`architecture.md`, Naming). A sweep reads an object's owner from its name; a name that carries dnv's prefix but does not decode is never swept by reading it (`architecture.md`, dm-device kinds). The exception is the host-facing subsystem: its NQN is the user's choice and carries no ids, so the cn agent attributes it in steps. First, an NQN that the stored requests of two cntlrs or more name belongs to no pool: no sweep takes that subsystem, its hosts or its links (`cnagent.md` CN16, A shared NQN). Otherwise the agent attributes it by the held request that names it, else by the ns-devs of its namespaces, and, with no namespace device, at node level by its hosts and port links, then its model or its age; one it finds unowned it removes, and an operator's own export on the same kernel it never touches (`cnagent.md` CN21). |
| **check round, row** | At a fixed interval the worker asks each object over a `Check*` stream; the agent answers with the revision it holds, whether the node is clean, and its state as **rows**: a status (ok, missing, error, provisioning, pending), a text and a time. The worker sets a health epoch when no answer comes; when the answer counts as a missed round (it comes from too old an observation, it says "starting" past the start hold, or a side's or a cntlr's "unknown object" goes on past its bound); on an error row (`dnv-worker.md` HL1 and HL2 say which rows count, for which record and on which rounds); and on one kind of answer with no error row: an enabled primary whose agent refused its `SyncupCntlr` (invalid conf or failed save) answers its rounds, accepted, from a revision older than the refused one (HL9). A missing, provisioning or pending row never sets it, and a rejection code sets it only in the two missed-round cases above (HL1, HL2, HL7, HL8; RW5). `core_glossary.md` (entry row) names only an error row and no answer; see 7.3. |
| **health epoch** (`err_epoch`) | When the worker first saw an object unhealthy; zero while healthy. The reactions measure their thresholds from it. |
| **reaction** | What the worker does alone: failover, auto-grow, cntlr replacement, leg repair. At most one per pool per pass; never deletes user data (`architecture.md`, Automatic reactions). |
| **hold** | The worker's waits inside a failover's fan-out: the demotion hold, the fence round, the sides-first hold, each bounded in time (`dnv-worker.md` RW14, RW22, RW24). |
| **term** | The cntlr record's `primary_revision`: the revision of the failover (or replacement) that made it primary. The cn agent removes what an earlier term left before it builds under a new one (`cnagent.md` CN35). It is no epoch on the data path. |
| **level** | A pool setting, a ladder from read-write down to fully off, for taking a damaged pool apart in stages (`architecture.md`, SpLevel). |

## 3. The data plane today

### 3.1 The kernel pieces, and the code that drives them

| Kernel piece | How the agents drive it | Where (file, bare name) |
|---|---|---|
| device mapper: linear, striped, thin-pool, thin, clone, error, flakey | `dmsetup` command lines | `dm.go` (`Dm`) |
| nvmet, the kernel NVMe-oF target, through configfs | attribute files written directly; `mkdir -p` and `ln -s` run as commands | `nvmet.go` (`Nvmet`), `oswrap.go` |
| nvmet's debugfs: end one host's connection | write `fatal` to the connection's `state` file | `nvmet.go`, `nvmetconn.go` |
| kernel NVMe host and native multipath | `nvme connect` / `nvme disconnect`, sysfs reads; no dm-multipath anywhere | `nvmehost.go` (`NvmeHost`) |
| md RAID1 | `mdadm`, sysfs, and a direct read of a member's superblock area | `md.go` (`Md`), `mdcheck.go`, `mdreading.go` |
| thin-provisioning tools | `thin_dump --metadata-snap` for bitmaps, `thin_check` before a pool marked needs-check is loaded | `thinbm.go`, `thincheck.go` |
| zeroing and discard | `blkdiscard --zeroout`; the `BLKDISCARD` ioctl | `dm.go`, `zeroing.go`; `osclient.go` |
| raw block IO | Go, `O_DIRECT` reads; synced writes | `diskmeta.go` (`DiskMeta`), `healthcheck.go` |
| loop devices (cn) | `losetup` for the cn agent's write-cache loop device (below) | `wcache.go` |

No LVM anywhere: the DN keeps its own disk format ([D13]) and the CN uses no volume group
([D14]); no dnv agent scans block devices.

### 3.2 The stack on a disk node

```
the --disk device (512-byte logical blocks), in dnv's own format [D13]
+--------------+-----------------------+---------------------------+-----------------------+
| header       | volume table          | clone-metadata area       | extent area           |
| (ids, layout,| (two slots; the newest| (dm-clone metadata of the | extent i at a fixed   |
|  checksum)   |  valid one wins)      |  migrations that land     | offset; a side is     |
|              |  = extent placement   |  on this DN, in units)    | runs of extents       |
+--------------+-----------------------+---------------------------+-----------------------+
                                                                          |
per side (one per leg copy this DN holds):                                v
  side device  DnSideName  (dm-linear over the side's extent runs)
    |   zeroed over its first zero_bytes before anything is exported (DN9)
    |
    +-- per cntlr of the pool, the primary's and every standby's:
    |     dm-error   DnErrorName
    |     dm-linear  DnLinearName   table -> the side device  for the primary's CN
    |                               table -> its dm-error    for a standby's CN
    |     nvmet subsystem SideToCnNqn(cluster, sp, leg, cn): one namespace over that
    |       dm-linear; admits that CN's host NQN only;
    |       ANA optimized for the primary's CN, non-optimized for a standby's
    |
    +-- as a migration source, from the cutover on:
    |     dm-linear DnMigrSrcName -> nvmet subsystem MigrSrcNqn, admits the destination DN only
    +-- as a migration destination:
          NVMe connection to the source's MigrSrcNqn (host NQN DnHostNqn)
          a run of units in the clone-metadata area, behind a dm-linear wrapper DnMigrMetaDmName
          dm-clone DnMigrFinalName: destination = the local side device,
                                    source = the connected NVMe device;
          the primary's per-CN dm-linear sits on this dm-clone

one nvmet port per agent; every subsystem of the DN links to it
```

Two rules make this stack work (`architecture.md`, Disk node; [D1]):

- The side subsystem's NQN names the **leg**, not the side, and carries no DN id. While a leg
  migrates, its two sides on two DNs export the same NQN with the same namespace identity, so the
  CN's kernel sees **one** multipath namespace with two paths; the cutover is an ANA change that
  md never sees.
- Failover and migration only **reload** the per-CN dm-linear tables and move ANA groups. The
  exported namespace never changes, so the CN's NVMe connections survive every role change.

The fence is part of the same converge: a DN builds the standbys' stacks first and the primary's
last, and opens the primary's path only once every other dm-linear of the side is proven to be
on its own dm-error (`dnagent.md` DN10). Each per-CN dm-error's table names the disk as its last
target, so that the path reports the disk's write cache before and after a failover (DN10;
`architecture.md`, The write cache a path reads).

### 3.3 The stack on a primary cntlr

```
host --NVMe/TCP--> the CN's nvmet port (one per agent)
                   nvmet subsystem: a subsystem of the pool, one NQN on every cntlr; cntlids per cntlr
                     namespace: nsid = ns_idx, ANA group optimized (inaccessible on a standby)
                       | device_path
ns-dev          CnNsDevName       dm-linear, one per namespace; its table points at
                       |            the td's raid0 (serving), the clone's dm-clone (filling),
                       |            or the td's dm-error (parked, standby); at a read-only
                       |            level the table is dm-flakey, which fails writes
raid0           CnRaid0Name       dm-striped over the td's thin volumes, in slice order
   (beside it:  CnErrorName       dm-error of the td's size, the permanent reload target)
          +------------+-------------- ... one per slice
          |
thin volume     CnThinDevName     dm-thin, one per td per slice ("create_thin" / "create_snap")
          |
thin pool       CnPoolFinalName   dm thin-pool per slice; block = the pool's data block;
          |                       the primary reports its "dmsetup status" line, which the
          |                       worker's auto-grow reads on each pass (no dm event waited on)
     +----+---------------------------+
     | metadata device                | data device
CnPoolMetaName                  CnPoolDataName      dm-linear concats of the slice's
(meta groups, in list order)    (data groups)       group devices
     |                                |
group device    md RAID1 CnMdDevName over the legs' devices, internal write-intent bitmap;
                or, for a one-leg group, a dm-linear CnGrpName over the leg's data region
          |
leg device      CnLegName         dm-linear over the leg's NVMe multipath namespace
          |
kernel NVMe host: `nvme connect` to each provisioned side of the leg (host NQN CnHostNqn);
                  one namespace per leg, one path per side, two paths during a migration
          | NVMe/TCP
the DNs' side exports (SideToCnNqn)
```

Also on a primary: a dm-clone `CnCloneFinalName` per clone (destination: the new td's raid0;
source: the connected outside namespace; metadata: the clone meta group's device), and per transfer a
dm-linear `CnXferFinalName` over the origin td's raid0, exported as subsystem `XferNqn`
(`architecture.md`, Primary cntlr; `cnagent.md` CN10 to CN18).

The agent's own checks run beside the stack: the primary writes and reads back a **health block**
at the end of each leg's meta region through the leg device, which covers the whole path
CN -> side -> side device even where md would hide a failed member (CN11; [D6]); and each td's
dm-error has a second target, the agent's write-cache loop device, so that a namespace parked on
it reports a volatile write cache like the raid0 it stands in for (CN15).

### 3.4 What a standby holds

A standby keeps only what makes a takeover fast: the NVMe connections to every leg and the leg
devices over them (it reports leg health from transport liveness, since its paths end in the
sides' dm-errors); each td's dm-error and each namespace's ns-dev pointing at it; the host-facing
nvmet objects with every namespace in the inaccessible ANA group; the connection to a clone's
source that a demoted primary keeps; and for a transfer its dm-error-backed device and subsystem.
It has **no** md arrays, thin pools, thin volumes or raid0s (`architecture.md`, Standby cntlr).

### 3.5 Feature -> kernel mechanism

| Feature | Kernel mechanism on `main` | Rules |
|---|---|---|
| Thin provisioning | One dm thin-pool per slice; one dm-thin volume per td per slice; dm-striped joins them. dm-thin writes a new block whole, zeros around a partial write: this, not zeroing, keeps old bytes from hosts. | `architecture.md`, Primary cntlr; [D15]; `cnagent.md` CN13, CN14 |
| Snapshots | The pool message `create_snap` in every slice, the origin's thin volume suspended across each message. A snapshot whose slices were taken at two moments is marked torn. | CN14 |
| Redundancy | md RAID1 over two leg devices with an internal write-intent bitmap; md is created only over legs that carry no superblock, and assembled otherwise; a lone stale leg is refused. A one-leg group has no RAID. | CN12; `architecture.md`, "Make sure all groups are available" |
| Leg health probe | The primary writes and reads back the leg's health block (synced buffered write, `O_DIRECT` read) through every connected leg; a standby reports transport liveness. | `cnagent.md` CN11; `architecture.md`, Group on-leg layout: meta region, data region, health block; [D6] |
| Pool growth | A group is appended to a slice in two ways. Auto-grow appends a data (or meta) group when the used data (or metadata) blocks of the slice's thin pool pass the pool's mark (`low_water_mark_pct`), as the worker reads them on each pass from the "dmsetup status" line in the primary's report. An operator's `GrowSlice` appends one whenever it is called and its preconditions hold; no mark gates it. Either way the primary then reloads the slice's concat with the new group, then the thin pool. A volume itself cannot grow. | `dnv-worker.md` AR6; `architecture.md`, GrowSlice; `cnagent.md` CN13 |
| Rebuild | A member that comes back is removed and added again; mdadm turns that into a re-add and md copies only the regions its write-intent bitmap marks. A fresh member is copied whole. | CN12 |
| Repair | A repair adds a new leg on another DN to the running array; md copies onto it; the finish puts it in the bad leg's place and keeps the bad leg as a retired leg. The worker makes its own repairs for legs unhealthy too long, or carrying md bad-block ranges. | `architecture.md`, Repair; Retired legs; AR8 |
| Scrub | md's own check, one group at a time per pool, scheduled by the sp worker and run by the primary. md rewrites an unreadable sector from the other leg; a failed rewrite records a bad-block range, which leg repair answers. | `architecture.md`, The md check; AR16 |
| Leg migration | The destination DN builds a dm-clone over its new side, pulling from the source side's export; at the cutover ANA moves the primary's IO from the old path to the new one inside the leg's single multipath namespace. The worker reads the leg's map from the thin pool (`thin_dump`) and pushes it so that the copy skips unwritten regions. The copy's metadata is on the destination DN's disk, so a reboot resumes it. | `architecture.md`, Migration; `architecture.md`, Bitmap push protocol; `dnagent.md` DN12, DN13 |
| Clone and transfer | Transfer: the source primary exports a td's raid0 over a dm-linear and an `XferNqn` subsystem. Clone: the destination primary connects the source and builds a dm-clone onto a new, empty td; the copy's metadata is on the clone meta group, so a new primary goes on from where the copy was. Both pools export the same NQN and namespace identity, so hosts move without a change. | CN17, CN18; `architecture.md`, Transfer + clone = cross-SP live migration; Clone metadata durability |
| Failover with ANA | Each port has three fixed ANA groups (optimized, non-optimized, inaccessible); a move rewrites a namespace's group. Order: the old primary's demotion (namespaces to inaccessible, ns-devs onto the dm-error, arrays and pools stopped, legs kept), the fence on every side, then the new primary assembles the arrays, builds pools, thin volumes and raid0s and moves its namespaces to optimized. Section 3.6. | `architecture.md`, Failover; [D4]; [D16] |
| Fencing | A DN reloads the old primary's per-CN dm-linear onto its dm-error ("table reload onto an error target"); the new primary's path opens only when all others are proven fenced. No epoch and no NVMe reservation on the data path. On the CN, a primary that reads its own fence (no leg path live and optimized, one live and non-optimized) moves its namespaces to inaccessible (the fence watch), and a term number keeps a re-promoted primary from serving from a stale pool. | DN10; [D12]; [D16]; CN34; CN35 |
| Host disconnect | Every converge ends the nvmet connection of each host taken off a subsystem's list, by writing `fatal` to its state file in nvmet's debugfs. Without a kernel that can, the cn agent runs only with `--ignore-host-disconnection` and ends nothing. | CN33; `introduction.md`, Requirements |
| Zeroing of new sides | The DN zeroes the first `zero_bytes` of a new side with `blkdiscard --zeroout` and records progress on disk: the whole side for a meta group, the meta region and first data block for a data group. Only then does the worker set `provisioned`, and only then are exports built. The rest of a data leg is never zeroed (dm-thin covers it). | DN9; `architecture.md`, Side provisioning protocol; [D15] |
| Read-only and the level ladder | Read-only reloads each ns-dev onto a dm-flakey table that fails writes, on the CN only; each higher level tears down one more layer (clones, thin pools, groups, migrations, side exports). | `architecture.md`, SpLevel; [D11]; CN19; DN11 |
| Flush and durability | A volume reports a volatile write cache; a flush makes dm-thin commit, otherwise it commits about once a second; md passes flushes to the legs. | `scope.md`, 4. Data loss dnv accepts; `architecture.md`, The write cache a path reads |
| Discard | Host discards free blocks in the thin pool and pass down to the legs, except while a leg of the slice has two sides (`no_discard_passdown`). | `architecture.md`, Primary cntlr |

### 3.6 A failover, in order

1. The worker decides it (the primary is disabled, or unhealthy for longer than the pool's
   threshold) and writes the new roles to etcd; the old primary leaves the discovery records, so
   hosts that follow the discovery log drop its path and queue their IO (`dnv-worker.md` AR5;
   [D18]).
2. **Demotion hold**: the old primary gets its syncup first: namespaces to ANA inaccessible,
   ns-devs onto the dm-error, arrays and thin pools stopped, leg connections kept. The worker waits
   for its report, bounded in time (RW22).
3. **Fence round**: the sides get their syncups; in each RAID1 group the sides of the
   **fence-last leg**, the leg md holds in sync in the lowest slot and would copy from, are told
   last, after the others report their fence or a bound passes (RW24).
4. **Sides-first hold**: the worker waits, bounded, until the sides report the new revision
   (RW14).
5. The new primary assembles the arrays (md's rules refuse a stale lone leg), builds pools, thin
   volumes and raid0s, points the ns-devs at them and only then moves its namespaces to
   optimized. Hosts see a pause, not errors, in the common case (`introduction.md`, Failover).

Correctness rests on two things: the DN's fence-first reload, which opens the new primary's path
only once every other dm-linear of the side is proven fenced, so that a leg never has two
writers (DN10); and md's assembly rules, which arbitrate between the legs. The fence round's
order is part of that arbitration: with the fence-last leg fenced last, every write md
acknowledged is on the leg the new primary's start copies from (RW24). Only the demotion hold
and the sides-first hold are no correctness dependency: at their bound the next requests go
anyway. [D16] states the cases where an acknowledged write can still be lost
(`architecture.md`, Known limits, "A failover while the old primary serves can lose an
acknowledged write").

### 3.7 What the design on `main` leans on

Behaviours of the kernel pieces that the design on `main` relies on, collected from the sections
above. Each is a fact about `main`; where this folder says how the SPDK data plane answers each
is given after the list:

- **A live export over a changing device**: dm table reloads under a namespace that never
  changes (park, read-only, clone, failover), and connections that survive role changes.
- **No process in the IO path**: agent restarts, etcd outages and lockstep upgrades do not stop IO.
- **Deterministic names** that the sweep can decode, an owner read from the node for the
  host-facing subsystems whose NQN the user chose, and an operator's own exports left alone.
- **Three fixed ANA groups** per port and one multipath namespace per leg, with two paths during
  a migration.
- **md's semantics**: write-intent bitmap, resync after a crash, re-add of a returning member,
  assembly that refuses a stale lone leg, the periodic check, bad-block ranges, the forced start
  of `architecture.md`, Repair.
- **dm-thin's semantics**: zeros for unwritten blocks, whole-block writes, the commit on a flush,
  snapshots that are writable and outlive their origin, a metadata snapshot to read the map.
- **Zeroing before export**, behind the `provisioned` gate.

How this folder gives each of these again on SPDK, or which accepted difference takes its place,
is [docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md): one row per feature of `main`'s
kernel data plane (R1 to R36), and the deliberate differences (1) to (18) in its section 4.

## 4. The seam an SPDK back end replaces

### 4.1 The layers

```
dnv-worker, dnv-gateway                        (gRPC clients of the agents)
        |
        |  the agent gRPC contract: services DiskNodeAgent, ControllerNodeAgent (schema.proto)
        v
DnAgentServer / CnAgentServer                  packages dnagent, cnagent: the roles' policy,
        |                                      written in dm, md and nvmet terms
        |  concrete wrappers, held as struct fields (no interfaces):
        |  agent.Dm, agent.Nvmet, agent.NvmeHost, cnagent.Md, dnagent.DiskMeta,
        |  plus agent.Cmd (commands) and agent.Store (local store)
        v
common.OsClient                                17 methods: commands, files, block IO, ...
        |  LimitedOsClient in production, FakeOsClient in unit tests
        v
the Linux kernel: device mapper, md, nvmet, NVMe host

beside the OsClient: the leg health probe's raw block IO, through its own LegProbeIO
```

Every agent mechanism goes down this one chain. An SPDK back end could meet `main` at any of
these layers; which one is not decided (section 4.6).

### 4.2 `OsClient`, the bottom of the seam

`OsClient` (`osclient.go`) is the one path from every dnv binary to the operating system
(`osclient.md`, Scope and placement). Its 17 methods: `RunCommand`, `ReadFile`, `ReadDir`,
`ReadMtime`, `ReadDevNo`, `WriteFile`, `WriteFileDirect`, `ReadBlock`, `ReadBlockDirect`,
`WriteBlock`, `DiscardRanges`, `OpenExclusive`, `NvmeNsWriteCache`, `DialTcp`, `StartDetached`,
`ReadProto`, `WriteProto`.

- It is an **exec and syscall seam, not a storage abstraction**: callers pass command lines
  (`dmsetup ...`, `mdadm ...`, `nvme connect ...`) and configfs paths. Replacing it does not swap
  the storage stack; it fakes the operating system under it.
- `LimitedOsClient` is the production implementation: it caps operations in flight and logs each
  one (`osclient.md`, `LimitedOsClient` — normative behavior).
- `FakeOsClient` (`osclient_fake.go`) is the test double through which the agents' unit tests run
  (`osclient.md`, Test double — `common/osclient_fake.go`).
- One carve-out: the cn agent's leg health prober calls raw block helpers directly, since its IO
  may block without limit and must not hold a slot of the client (`osclient.md`, Exported raw
  helpers and the probe-IO carve-out).

### 4.3 The wrappers in the middle

`Dm` (`dm.go`), `Nvmet` (`nvmet.go`) and `NvmeHost` (`nvmehost.go`) live in package `agent` and
are shared by both roles; `Md` (`md.go`) is the cn's, `DiskMeta` (`diskmeta.go`) the dn's. Each
is a concrete struct over an `OsClient`. The servers hold them as pointer fields: the cn agent's
`CnAgentServer` holds `dm`, `nvmet`, `host`, `md`, `cmd` and `store`; the dn agent's
`DnAgentServer` holds `meta`, `dm`, `nvmet`, `host` and `store` (each role's `server.go`). There is
no interface between the policy and the kernel tools to plug another implementation into; the
wrappers' rules are `dnagent.md`, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`, and
`cnagent.md` CN12 for md.

### 4.4 The agent gRPC contract

`schema.proto` defines the two services every agent serves:

- `DiskNodeAgent`: `GetDnSize`, `SyncupDn`, `SyncupSide`, `PushMigrBitmap`, `GetDnInfo`,
  `GetSideInfo`, `CheckDn`, `CheckSide`.
- `ControllerNodeAgent`: `GetCnSize`, `SyncupCn`, `SyncupCntlr`, `PushCloneBitmap`, `GetCnInfo`,
  `GetCntlrInfo`, `GetThinDeviceBm`, `GetLegBm`, `InspectGrp`, `CheckCn`, `CheckCntlr`,
  `GetCnStore`.

The `Check*` calls are the only streams; the rest are unary (`architecture.md`, Common agent
rules, RPC shapes; `service DiskNodeAgent`; `service ControllerNodeAgent`).

The contract is the cleanest boundary on `main`, but **its payloads are shaped by dm and md**:

- A cntlr's request carries `BdevConf` = `DmPoolConf` (the thin pool's data block and low-water
  mark), `DmRaid0Conf` (the stripe size), `RedundConf` (`RedundNone` or `RedundMdRaid1` with the
  md bitmap chunk); clones carry a `DmCloneConf`. ("Bdev" here means a Linux block-device stack,
  not an SPDK bdev.)
- The reports name dm and md objects: a side reports `cn_id_to_dm_error`, `cn_id_to_dm_linear`,
  `cn_id_to_nvmeof` and a migration's `dm_clone_info`; a cntlr reports `slice_id_to_dm_pool`,
  `grp_id_to_md_raid`, `td_id_to_raid0`, `ns_id_to_dm_linear`, `clone_id_to_dm_clone` and more,
  and per group md's view (`GrpInfo`: members in sync by slot, bad-block counts, the md check).
- The worker acts on those rows: auto-grow reads the pool row (`dnv-worker.md` AR6), the fence
  round reads which leg md holds in the lowest slot (RW24), leg repair reads md's bad-block ranges
  (AR8). `GetThinDeviceBm` and `GetLegBm` answer from a dm-thin metadata snapshot (`cnagent.md`
  CN25 to CN27).

### 4.5 The fake agent

`agentfake` is a library that implements both services as a fake: it applies the
agents' revision gate and ordering rule, derives every report row from the last request it
accepted, and has levers a test sets to make it misbehave. The program `fakeagent` serves one
fake over TCP from a behavior file; the worker and gateway suites run it in place of real
agents, and Go tests serve whole fleets of fakes in process. Comparison tests in the two agent
packages hold the fake's codes, revisions and rows to the real agents' (`dnv-worker.md`,
Integration test plan, "The fake agent, `fakeagent`"; the package comment in `agent.go` of
`agentfake`). It shows that the control plane can be run and tested against the contract with no
kernel underneath.

### 4.6 What this means for the SPDK work

- In this folder an agent drives its node's SPDK process over JSON-RPC, not by command lines
  ([mirror/design/REQUIREMENTS.md](../../mirror/design/REQUIREMENTS.md), section 1); the lab
  plays the agents in Python ([lab/README.md](../../lab/README.md); decision row 12 of
  [docs/DECISIONS.md](../DECISIONS.md)). The `OsClient` does not abstract that.
- Keeping the gRPC contract means giving its dm/md-shaped confs and rows an SPDK meaning, and
  the worker's reactions read those rows.
- At the pinned commit the agents' code (`agent/` on `main`), tied to dm, md and nvmet, is about
  48,000 lines of Go outside its tests. The kernel data plane need not be kept: the
  design is free to change dnv's on-disk formats, its layering and its control-plane model
  (decision row 7). This folder touches none of `main`'s code: the lab models `main`'s objects
  under `main`'s names, so that a later port of the Go agents is mechanical (row 12). Which layer
  of the chain in section 4.1 the SPDK back end takes over is not decided.

## 5. Kernel to SPDK

### 5.1 The mapping

In one paragraph: a controller node today does thin provisioning with dm-thin (one dm thin-pool
per slice, a dm-thin volume per volume and slice, dm-striped across the slices), redundancy with
md RAID1 over legs it reaches through the kernel NVMe host, and the export with nvmet. In this
folder's SPDK data plane thin lvols in SPDK lvol stores (patched: the blobstore fork) take
dm-thin's place, one lvol store per slice on the CN, above the mirror, on a concat of mirrors; a
custom mirror bdev (`dnv_mirror`) over `bdev_nvme` legs takes the place of md RAID1 and the kernel
host; `dnv_stripe` takes dm-striped's; and SPDK's NVMe-oF target takes nvmet's. The table gives
each piece with the decision that chose it and where it is described.

The authority on the SPDK side is this folder, and this table only indexes it: the decisions in
force, each with its reason, are the rows of [docs/DECISIONS.md](../DECISIONS.md) (cited "row N");
each feature of `main`'s kernel data plane has its row in
[docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md) (R1 to R36), and the deliberate
differences from `main` are its section 4, (1) to (18); what is open is
[open_questions.md](../../open_questions.md).

| On `main` today | In this folder's SPDK data plane | Decision | Read (FEATURE_MAP rows, unless named) |
|---|---|---|---|
| dm thin-pool and dm-thin (thin provisioning, snapshots) | thin lvols in SPDK lvol stores, one store per slice on the CN, above the mirror; the store's metadata region is the concat's member 0 (`md_size`); the blobstore fork ([blobstore/](../../blobstore/README.md)). A `main`-style snapshot is, per slice, a hidden lvol snapshot plus a thin clone, taken under a gate suspend | rows 6, 11, 13, 26 | R12, R13, R22 |
| md RAID1 | `dnv_mirror`, an out-of-tree bdev module with md raid1's rules, written from design notes (not ported from Linux), 1 to 3 legs ([mirror/](../../mirror/README.md)) | rows 4, 96 | R6 to R10; [mirror/design/DESIGN.md](../../mirror/design/DESIGN.md) |
| dm-striped across slices | `dnv_stripe`, a module of dnv's own, not SPDK's raid0, made only for a volume of several slices; one slice per volume is the default ([stripe/](../../stripe/README.md)) | rows 3, 16, 98 | R14 |
| dm-linear concat of a slice's groups | `dnv_concat` under the lvol store: member 0 the metadata mirror, the others data mirrors; a slice grows by appending a data mirror ([concat/](../../concat/README.md)) | row 13 | R11, R19; what the mirror needs of it: [mirror/design/CONTRACTS.md](../../mirror/design/CONTRACTS.md), section 2 |
| the DN side device (dm-linear over extents) | a thick lvol per side in one lvol store on the DN's disk, which the DN reaches with SPDK's userspace NVMe driver on the whole drive; on a drive that offers only 512-byte blocks, `dnv_blk4k` between the drive and the store ([blk4k/](../../blk4k/README.md)) | rows 17, 50, 99 | R1 |
| nvmet (all exports) | SPDK's NVMe-oF target, stock, with one ANA group per namespace (difference (15)); a target change that reports the ANA state "change" is conditional: for hosts that fail IO at once while every path is ANA inaccessible (mainline Linux at 7.4-rc5, row 100), if removing those hosts from the cntlr being demoted is not wanted (row 6; [open_questions.md](../../open_questions.md) D1) | rows 6, 87, 100 | R16 |
| kernel NVMe host on the CN (legs) | SPDK's `bdev_nvme`, stock, one controller per leg; the mirror's leg deadline (2 s) resets a leg IO that hangs and fails the leg | rows 6, 140 | R4, R5; the mirror's `DESIGN.md` 5.7 |
| fence: dm-error reload on the DN | a stored term plus host removal on the DN, no namespace masking and no gate on a DN; in the mirror, the term in the legs' superblocks and the lease (difference (8)) | rows 17, 97, 139, 140 | R3, R28 |
| ns-dev reloads (park, read-only, another device under a namespace) | `dnv_gate` at the top of each exported namespace, a pass-through with suspend and resume; every hold has a deadline and an action ([gate/](../../gate/README.md)) | rows 5, 14, 27 | R15, R31, R32 |
| dm-clone for clone and transfer | the blobstore's esnap clone, with the fork's hydrate of a range of clusters and detach from the external parent; a transfer is a second subsystem through a fail-writes gate | row 24 | R23 to R25 |
| dm-clone for leg migration | the mirror's replace, an add and then a remove, the copy through the CN; no two-path legs (difference (5)) | rows 25, 86 | R26 |
| md check, bad-block handling, repair and retired legs, forced start | the mirror's scrub and forced start; a repair by the mirror's replace, or an add then a remove; no retired legs and no bad-block ranges (difference (6)) | row 25 | R8 to R10; the mirror's `DESIGN.md` 7.4 (forced start) and 12 (scrub) |
| nvmet debugfs host cut | the target's host removal (`nvmf_subsystem_remove_host`), which answers once no controller of the host is left: it waits for the host's IO | | R17 |
| one kernel serves, agents only configure | one `dnv_tgt` per node holds every pool of the node: its restart or crash stops all IO on that node and fails over every pool on it (difference (12)); a data-plane process is upgraded by a rolling handover | row 103 | R28; [open_questions.md](../../open_questions.md) D7 |

### 5.2 The decisions, and what is open

The rows of [docs/DECISIONS.md](../DECISIONS.md) that set the architecture and the fork, in one
line each: (1) one active cntlr per pool, several active cntlrs for one volume set aside (row
102); (2) DN drives have no volatile write cache, so the stack has no flush path; (3) under CSI a
volume may be striped over more than one slice, by `dnv_stripe`, with one slice per volume the
default (row 98); (4) a custom mirror bdev out of tree, with md raid1's rules, not SPDK's raid1;
(5) a second custom module, `dnv_gate`, a pass-through with suspend and resume, every hold with a
deadline and an action; (6) a fork of SPDK where core code must change: SPDK's blobstore and lvol
code, nothing in `bdev_nvme`; (7) the kernel data plane need not be kept; (8) an acknowledged
write is durable; (9) a process restart is not an acceptable way to drop one stuck store: the
fork adds a close that tolerates a failing base and an unload that writes nothing (abandon); (10)
a full store fails writes with Capacity Exceeded and the agent grows it early, with a growth
reserve as a creation option; (11) the fork's base is SPDK v26.09, with upstream reviews 29522,
29523, 29524, 29525, 29555 and 29556 carried (rows 11 and 137).

The layout follows from rows 13 (thin provisioning above the mirror, one lvol store per slice on a
concat of mirrors), 17 (the DN side), 96 (the mirror's rules, membership on the legs'
superblocks) and 97 (the term per pool). Row 25 accepts the deliberate differences from `main`,
which FEATURE_MAP section 4 lists as (1) to (18).

What is open is [open_questions.md](../../open_questions.md), one entry each. Its section D holds
the product design questions that the prototype answers only for itself: which hosts dnv supports,
and whether dnv manages them (D1); the product's timers (D2) and sizes (D3); the number of
connections, controllers and fence calls at scale (D4); socket zero copy on a real network (D5); an
SPDK initiator on a path that goes silent (D6); SPDK processes and agents on a machine with several
disks (D7); several active cntlrs for one volume (D8). Section A holds the choices that wait for
the owner, B the known limits and defects, C the work not done. Read the entry for each one's
exact state.

### 5.3 Differences that change the design, not only the code

Each is a decision row of [docs/DECISIONS.md](../DECISIONS.md) or a deliberate difference of
FEATURE_MAP section 4:

- **Flush.** No flush passes an SPDK lvol, and the target tells hosts there is no write cache.
  On `main` a host's flush makes dm-thin commit (section 3.5). Rows 2 (no drive cache) and 8
  (acknowledged means durable) decide this; it is difference (1).
- **Zeros.** Stock SPDK does not zero a new lvol cluster, so the tenant promise of section 1.6
  needs zero-on-allocate. The blobstore fork carries it as one switch per process (fork changes 11
  to 13), on in a CN and off in a DN; otherwise only the store's metadata region and the mirror's
  superblock area are zeroed (difference (10); FEATURE_MAP R2 and R13).
- **Takeover.** With the lvol stores on the CN (row 13), every takeover from a dead primary loads
  every slice's store dirty. Every lvol store load recovers with upstream's batched scan, 16
  metadata reads at a time (fork changes 61 and 62; row 137); the measured load times, each with
  its machine and settings, are in [docs/MEASURED_VALUES.md](../MEASURED_VALUES.md), section 2.4.
  The other layout, thin lvols on the DNs under the mirror, loads nothing on the CN, but a DN crash
  scans the metadata of its whole disk (row 13).
- **One process.** On `main` the kernel serves while agents restart; with SPDK one process per
  node serves, and its restart stops that node's IO and fails over every pool on it (difference
  (12); row 103; [open_questions.md](../../open_questions.md) D7).
- **Multipath.** The CN's legs are kernel multipath namespaces today; in SPDK they are
  `bdev_nvme` bdevs, one controller per leg (FEATURE_MAP R4), whose detection of a silent target
  and reconnect behaviour differ from the kernel host's. A leg's controller reconnects every
  second, and once it has been lost for 30 s its leg bdev is removed and the mirror fails the leg
  ([mirror/design/CONTRACTS.md](../../mirror/design/CONTRACTS.md), section 4). `bdev_nvme` acts
  on no missed keep-alive, so the mirror's leg deadline resets a leg IO that hangs and fails the leg
  ([mirror/design/DESIGN.md](../../mirror/design/DESIGN.md), section 5.7); any other SPDK
  initiator on a path that goes silent is [open_questions.md](../../open_questions.md) D6.

## 6. Where this folder's pieces fit

Nothing of `main`'s control plane is ported, and the agents on `main` know nothing about SPDK.
This folder builds and tests the SPDK side of the layout of decision row 13, thin provisioning
above the mirror, with `main`'s agents played by the lab in Python (row 12):

```
host --NVMe/TCP--> SPDK NVMe-oF target                         stock SPDK
                     dnv_gate (suspend and resume)             gate/
                     dnv_stripe across the volume's slices     stripe/ (several slices only)
per slice:           thin lvol of the volume
                     lvol store (blobstore)                    THE BLOBSTORE FORK (blobstore/)
                     dnv_concat of the slice's mirrors         concat/
                     dnv_mirror, 1 to 3 legs                   DNV_MIRROR (mirror/)
                     legs: bdev_nvme bdevs, NVMe/TCP           stock SPDK
on each DN:          SPDK NVMe-oF target, one subsystem        stock SPDK target
                     per leg, exporting a thick lvol
                     per side from the DN's lvol store         the fork's lvol stack
                     dnv_blk4k over a 512-byte-block drive     blk4k/ (such drives only)

one program, dnv_tgt (app/dnv_tgt/), links SPDK, the fork's lvol stack and the five bdev
modules; CNs and DNs alike run it
```

- **The blobstore fork** (`blobstore/`, described in [blobstore/README.md](../../blobstore/README.md)):
  copies of SPDK v26.09's `lib/blob`, `lib/lvol` and `module/bdev/lvol` with 66 changes, one row
  each in the table "The fork's changes against SPDK v26.09" of that README, built out of tree
  against an unmodified SPDK; `scripts/fork-diff.sh` prints its whole difference from upstream. It
  is the thin layer that takes dm-thin's role, and it keeps SPDK's on-disk format. Its fixes act
  with no option set; its additions act only when asked for, except upstream's batched dirty scan
  (fork changes 61 and 62), which recovers every lvol store load with no switch (decision row
  137). What it changes: no acknowledgement before a new cluster's mapping is durable, the
  snapshot race on metadata page 0, persist errors reported to every waiter, a deleted blob's root
  metadata page zeroed before its other metadata pages, zero on allocation, Capacity Exceeded for
  a full store, a growth reserve, abandon and a tolerant close, the load and unload RPCs, the
  metadata region's size at creation, the store's clusters in use, an lvol's clusters that hold
  data, and a hydrate and a detach for esnap clones; each change's tests are in its row. What it
  leaves as it is: the same README, "Known limits and the fork's choices".
- **`dnv_mirror`** (`mirror/`, described in [mirror/README.md](../../mirror/README.md)): an
  out-of-tree RAID1-like bdev module for SPDK 26.09 that takes md RAID1's role: 1 to 3 legs on
  different DNs, a write acknowledged when every healthy leg has it, a two-slot superblock per leg,
  resync after an unclean stop, membership changes driven by the agent. It uses the bdev
  interface, not SPDK's raid module. Design, reading order and the design in ten lines:
  [mirror/design/README.md](../../mirror/design/README.md); where it sits:
  [mirror/design/REQUIREMENTS.md](../../mirror/design/REQUIREMENTS.md), section 2. Its NVMe-oF
  scenario 8 (`full_stack_standin`) puts an lvol store directly on one mirror; in the default
  `dnv_tgt` that store is the fork's, so the scenario tests the mirror and the fork's lvol store
  together.
- **Four more bdev modules**, each with its README and its design under `design/`:
  `dnv_concat` ([concat/](../../concat/README.md)), a slice's mirrors as one device under its lvol
  store; `dnv_gate` ([gate/](../../gate/README.md)), suspend and resume at the top of each exported
  namespace; `dnv_stripe` ([stripe/](../../stripe/README.md)), a volume striped over its slices,
  with member views for clones; `dnv_blk4k` ([blk4k/](../../blk4k/README.md)), 4096-byte blocks
  over a drive of 512-byte blocks.
- **The lab** ([lab/README.md](../../lab/README.md)): dnv's agents played in Python over JSON-RPC
  on the whole stack of the diagram, with `main`'s objects under `main`'s names, and the
  consistency campaign. **The performance kit** ([perf/README.md](../../perf/README.md)): the
  stacks measured side by side, the dnv stack among raw drives, stock SPDK and `main`'s kernel
  stack built by hand to the same shape (row 22).
- **Not built**: any agent of `main` that drives SPDK; how the agents on `main` would drive these
  pieces (section 4) is not decided. Of the features of `main`'s kernel data plane, one has no
  counterpart: the growth of a slice store's metadata region (FEATURE_MAP R20;
  [open_questions.md](../../open_questions.md) C9); every other one is built or an accepted
  difference.

How `main`'s features map onto these pieces, feature by feature, is
[docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md). In short: thin provisioning,
snapshots and pool growth -> the fork (the lvol store, its growth reserve) on `dnv_concat`, where
a slice grows by appending a data mirror; RAID1, rebuild after an absence, adding and replacing a
leg, scrub and the forced start -> `dnv_mirror` ([DESIGN.md](../../mirror/design/DESIGN.md),
sections 7 to 12); a stuck leg -> the mirror's per-leg deadline (section 5.7) rather than a health
block; fencing an old primary -> the mirror's term in the leg superblocks and its lease (sections
3.2 and 11), beside a stored term plus host removal on the DN (row 17); leg migration -> the
mirror's replace, an add and then a remove, "the mirror's own way to move a leg to another DN"
(section 9.6), while a leg that is a multipath bdev over the old and the new DN, which the
mirror's requirements allow, with its DN side out of the mirror's scope
([REQUIREMENTS.md](../../mirror/design/REQUIREMENTS.md), sections 2 and 7), is out of the
prototype's scope (row 86, under difference (5)); the ns-dev's reloads -> `dnv_gate`; dm-striped ->
`dnv_stripe`; clone and transfer -> the fork's esnap clone with its hydrate and detach, and a
transfer subsystem through a fail-writes gate (row 24; FEATURE_MAP R23 to R25).

## 7. Words

### 7.1 A short glossary

The objects are defined in section 2.1 and the words of how state moves in section 2.2. The
other words of dnv's core glossary (`core_glossary.md`; the full vocabulary is `glossary.md`), and
a few of this folder:

| Word | Meaning |
|---|---|
| host | A machine that uses volumes, as an NVMe/TCP initiator with native multipath. |
| location | A node's failure domain, such as a rack; when none is given, the host name of the node's machine (see 7.3). Allocation uses it to keep a group's legs, and a pool's cntlrs, apart. |
| ns-dev | The namespace's own dm-linear on a CN, the device nvmet exports. |
| leg device, leg wrapper | The cn-local dm-linear over a leg's multipath namespace; what md consumes. |
| leftover | Something a node still has that its desired state does not want, until a sweep removes it. |
| demotion | The syncup that tells the old primary it is a standby. |
| fence | A DN's cut of an old primary's path to a side, by reloading it onto an error target. |
| cntlr replacement | The reaction that deletes a cntlr unhealthy too long and creates one on another CN. |
| leg repair; bad leg; new leg; retired leg | The reaction for a leg unhealthy too long: a repair replaces the bad leg by a new leg, and the replaced leg is kept as a retired leg. See 7.3. |
| auto-grow | The reaction that adds a group to a slice whose thin pool fills up. |
| provisioned, zeroing | A new side's zeroing, and the flag that lets the nodes use the side. |
| cutover | The moment in a migration when the new side starts to serve. |
| clone meta group | The group of a pool that holds one clone's dm-clone metadata. |
| drain | The removal of a pool or a clone in the background, step by step. |
| suite; case; stage | An integration test script; one scenario of it; one step of a case. |
| trace id | The id that joins the log lines of one call across programs. |
| fork; stock | (this folder) The copies of SPDK's lvol stack with dnv's 66 changes (the change table of `blobstore/README.md`); unmodified SPDK v26.09. |
| option A, option B | (this folder's mirror design) Thin lvols above the mirror on the CN, the layout built (decision row 13); thin lvols under it on the DNs, out of scope (`mirror/design/REQUIREMENTS.md`, sections 2 and 7). |
| gate; suspend module | (this folder) `dnv_gate`, the pass-through module with suspend and resume at the top of each exported namespace (decision rows 5 and 14). |

### 7.2 False friends: the same word in dnv and in SPDK

| Word | In dnv (`main`) | In SPDK, or in this folder |
|---|---|---|
| cluster | The container of nodes, pools and volumes; one etcd holds many. | The blobstore's allocation unit (an lvol store's default is 4 MiB, this folder's stores use 1 MiB, decision row 19; dnv's thin unit is the pool's data block, default 1 MiB). |
| extent | A DN's allocation unit, default 1 GiB. | Blobstore "extent pages": metadata pages that map a blob's clusters. |
| block | The thin pool's data block, the unit of thin allocation (`block_size`). | A bdev's logical block, 512 bytes or 4 KiB; blobstore metadata comes in 4 KiB pages. |
| storage pool; thin pool | The unit that serves volumes; the dm thin-pool of one slice. | An lvol store (lvstore) is the nearest thing to one slice's **thin pool** (one store per slice, decision row 13), not to a storage pool. |
| cntlr | One pool instance on a CN. | A "controller" is an NVMe controller (with a cntlid), or a `bdev_nvme` controller attached to a target. dnv uses NVMe controllers too: every cntlr exports with its own cntlid range. |
| snapshot | dm-thin: writable, outlives its origin. | An lvol snapshot is read-only; the volume continues as a clone of it, and a snapshot with more than one clone cannot be deleted (SPDK's `doc/lvol.md`, Snapshots and clone). This folder takes a `main`-style snapshot as a hidden lvol snapshot plus a thin clone per slice (decision row 26). |
| clone | A pull-copy of an outside NVMe-oF namespace into a new local volume (dm-clone). | An lvol clone: a writable thin lvol over a snapshot. An "esnap clone" reads unwritten clusters from another bdev. |
| subsystem | An NVMe-oF subsystem. | Also SPDK's framework subsystems (bdev, nvmf, ...; RPC `framework_get_subsystems`). |
| group | A slice's meta or data group. | NVMe ANA groups (dnv uses those too) and SPDK's poll groups. |
| bdev | In `schema.proto`, `BdevConf` and `BdevFeature` describe a Linux block-device stack (dm, md). | An SPDK block device. |
| gate | An agent's admission checks: the revision gate, the conf gate, the provisioning gate of a side. | (this folder) `dnv_gate`, the suspend module. |
| term | The cntlr record's `primary_revision`, used by the cn agent alone. | (this folder) The term per pool (decision row 97): written to the legs' superblocks by the mirror and stored on each DN, to fence an old primary (row 17; `mirror/design/DESIGN.md`, sections 3.2 and 11). Related, not the same. |
| raid0; concat | dm-striped over a td's slices; dm-linear concats under a thin pool. | SPDK's raid module levels raid0 and concat; this folder uses its own `dnv_stripe` and `dnv_concat` instead (decision rows 13 and 16). |
| mirror | dm's mirror target (not used by dnv); dnv uses md RAID1. | `dnv_mirror`, this folder's module. |
| migration | Moving one leg's side to another DN; or cross-SP live migration (transfer + clone). | In this folder a leg moves by the mirror's replace, the copy through the CN (difference (5)); a volume's live migration is the swap of a base under a live namespace (decision row 74). |
| stage | One step of a suite case; also the CSI node plugin's stage call. | This folder's test scripts call a directory shaped like an SPDK tree, copied to the test VM, the "stage". |
| level | A pool's SpLevel. | Log levels. |

### 7.3 Where `main`'s documents disagree

Reported here, not resolved (`main` is not changed by this folder).

1. **Spare legs.** `core_glossary.md` defines a **spare leg** ("connected and health-checked but
   is not a member of the RAID1 array") and describes **leg repair** as putting "a ready spare leg
   of the group in its place"; its entry for **location** also mentions "a new spare leg". The
   rest of `main` has no spare legs: field 6 of the `Group` message, `spare_leg_list`, is reserved
   in `schema.proto` ("retired with its number, never reused"); `architecture.md` (Terminology and
   object model; Repair; Automatic reactions) and `glossary.md` (repair, new leg, bad leg, leg
   repair) describe a **repair** record with a new leg that md copies onto, a finish that keeps
   the bad leg as a retired leg, and a worker that creates a fresh new leg for an unhealthy one;
   the Go code has repair functions (`reaction.go`) and no spare-leg type. **Current: the repair
   with a new leg**; the glossary's spare-leg text predates the field's retirement. This digest
   describes the repair.
2. **Where a clone's copy metadata lives.** `core_glossary.md`, entry **metadata area**, says the
   metadata of a clone's dm-clone is "a file on a controller node". `architecture.md` says a CN
   holds no clone's metadata; the clone keeps it on its clone meta group on DNs (Terminology and
   object model; Metadata units; [D14]), and `glossary.md` agrees. The CN's reports of that file
   are retired: `CnInfo` in `schema.proto` keeps only the reserved names `tmpfs_info`,
   `tmp_file_info`, `loop_dev_info`. **Current: the clone meta group.**

Three smaller ones, from the same glossary:

3. **A node's default location.** `core_glossary.md`, entry **location**: "By default every node
   is its own location." `architecture.md` (Disk node: an omitted location is the host name of
   the node's machine), `introduction.md` (Requirements, "Host names": "the nodes of one machine
   are one location") and `scope.md` (4. Data loss dnv accepts, case 1) give the machine's host
   name instead. The two differ for several nodes on one machine. **Current: the host name.**
4. **The suites.** `core_glossary.md`, entry **suite**, lists seven suites; `README.md` of the
   design documents (The integration suites) lists nine, with the csi and tutorial suites.
5. **What sets a health epoch.** `core_glossary.md`, entry **row**: "only an error row, or no
   answer at all, makes it set a health epoch". `dnv-worker.md` (Health bookkeeping —
   `worker/health.go`) sets it on more: an answer it counts as a missed round (from too old an
   observation, HL7; "starting" past the start hold, HL8; a side's or a cntlr's "unknown
   object" past its bound, HL2 and RW5), and the accepted answers, from an older revision and
   with no error row, of an enabled primary that refused its `SyncupCntlr` (HL9). This digest follows `dnv-worker.md`
   (2.2, check round).

## 8. Pointer table

### 8.1 Documents and files on `main`

Each path once. Read them as [README.md](README.md) says.

| Bare name | Path | What it owns |
|---|---|---|
| `README.md` (doc/llm) | `main:doc/llm/README.md` | The index of the design documents and the documentation rules (citations, rule ids) |
| `core_glossary.md` | `main:doc/human/core_glossary.md` | The core words, in plain language; read first |
| `introduction.md` | `main:doc/human/introduction.md` | What dnv is for, the programs, diagrams, requirements, status |
| `scope.md` | `main:doc/human/scope.md` | The promise, the accepted loss, what dnv does not do, every known limit with its state |
| `glossary.md` | `main:doc/llm/glossary.md` | The full vocabulary |
| `architecture.md` | `main:doc/llm/architecture.md` | The design as a whole: object model, device stacks, naming, etcd model, agent contract, procedures, decisions [D1]-[D19], known limits |
| `cnagent.md` | `main:doc/llm/cnagent.md` | The cn agent: rules CN1-CN35, CN-CM1, CN-CM2 |
| `dnagent.md` | `main:doc/llm/dnagent.md` | `dnv-agent` itself (shared rules SH1-SH34, CM*) and the dn role (DN1-DN19) |
| `dnv-worker.md` | `main:doc/llm/dnv-worker.md` | The worker (RW*, HL*, AR*, ...), the `model` and `etcdutil` packages, the worker suite and the fake agent |
| `osclient.md` | `main:doc/llm/osclient.md` | The `OsClient`, the one path to the operating system |
| `layout.md` | `main:doc/llm/layout.md` | The directory tree, dependency rules, protobuf generation |
| `schema.proto` | `main:pb/schema.proto` | Every message and service, the agent contract included |
| `osclient.go` | `main:common/osclient.go` | `OsClient`, `LimitedOsClient` |
| `osclient_fake.go` | `main:common/osclient_fake.go` | `FakeOsClient` |
| `constants.go` | `main:common/constants.go` | The limits and defaults quoted in section 2.1 |
| `name_parse_test.go` | `main:common/name_parse_test.go` | The one SPDK-style NQN on `main` (a test value) |
| `dm.go` | `main:agent/dm.go` | `Dm`, the device-mapper wrapper; `blkdiscard --zeroout` |
| `nvmet.go` | `main:agent/nvmet.go` | `Nvmet`, the nvmet configfs and debugfs wrapper |
| `nvmehost.go` | `main:agent/nvmehost.go` | `NvmeHost`, the NVMe host wrapper |
| `oswrap.go` | `main:agent/oswrap.go` | The wrappers' shared base (`mkdir -p`, `ln -s` as commands) |
| `server.go` (cn) | `main:agent/cnagent/server.go` | `CnAgentServer` and the wrappers it holds |
| `server.go` (dn) | `main:agent/dnagent/server.go` | `DnAgentServer` and the wrappers it holds |
| `md.go` | `main:agent/cnagent/md.go` | `Md`, the md wrapper |
| `mdcheck.go`, `mdreading.go` | `main:agent/cnagent/mdcheck.go`, `main:agent/cnagent/mdreading.go` | md's check; the read of md members |
| `thinbm.go`, `thincheck.go` | `main:agent/cnagent/thinbm.go`, `main:agent/cnagent/thincheck.go` | `thin_dump` bitmaps; `thin_check` |
| `healthcheck.go` | `main:agent/cnagent/healthcheck.go` | The leg health probe |
| `nvmetconn.go` | `main:agent/cnagent/nvmetconn.go` | The cut of a removed host |
| `wcache.go` | `main:agent/cnagent/wcache.go` | The cn's write-cache loop device |
| `diskmeta.go` | `main:agent/dnagent/diskmeta.go` | `DiskMeta`, the dnv disk format |
| `zeroing.go` | `main:agent/dnagent/zeroing.go` | The background zeroing of new sides |
| `reaction.go` | `main:worker/reaction.go` | The worker's reactions, repairs included |
| `agentfake` | `main:integtest/agentfake/` | The fake agent library (package comment in `agent.go`) |
| `fakeagent` | `main:integtest/fakeagent/` | The fake agent program the worker and gateway suites run |
| `ci.yml` | `main:.github/workflows/ci.yml` | The hosted CI |
| `go.mod` | `main:go.mod` | The Go module and version |

### 8.2 Topics

| Topic | Document | Heading text or rule id |
|---|---|---|
| Documentation rules; how to cite | `README.md` (doc/llm) | Rules for docs and code comments |
| The integration suites | `README.md` (doc/llm) | The integration suites |
| Programs | `introduction.md`; `architecture.md` | The six programs; System overview |
| How a change travels | `introduction.md` | How a change travels |
| Requirements (kernel, tools, node settings) | `introduction.md` | Requirements |
| Platform, security and status | `introduction.md` | Status and limits |
| The promise | `scope.md` | 3. The promise: one pool never reads another pool's bytes |
| Accepted loss; what a completed write means; known data-loss defects | `scope.md` | 4. Data loss dnv accepts; 5. Data loss outside the accepted cases |
| Non-goals | `scope.md` | 2. What dnv does not do |
| Object model | `architecture.md` | Terminology and object model; Cardinality limits |
| Disk node stack | `architecture.md` | Data-plane device stacks; Disk node |
| CN base, primary, standby | `architecture.md` | Controller node, common; Primary cntlr; Standby cntlr |
| Host view; write cache | `architecture.md` | Host view; The write cache a path reads |
| Leg layout and health block | `architecture.md` | Group on-leg layout: meta region, data region, health block |
| Device names, NQNs, store files | `architecture.md` | Naming; dm-device kinds; dm device names; md names; NQNs; Agent local-store paths |
| Agent rules | `architecture.md` | Common agent rules |
| Agent services | `architecture.md` | `service DiskNodeAgent`; `service ControllerNodeAgent` |
| Side zeroing | `architecture.md`; `dnagent.md` | Side provisioning protocol; DN9 |
| Reports | `architecture.md` | Live-state reporting; Check streams |
| What sets and clears a health epoch | `dnv-worker.md` | Health bookkeeping — `worker/health.go`; HL1 (nodes), HL2 (cntlrs, legs, sides), HL7, HL8 (start hold), HL9 (a primary that refuses its syncups) |
| Sweep; attribution of a host-facing subsystem | `architecture.md`; `cnagent.md` | Teardown by sweep; CN21 |
| Bitmaps for migration and clone | `architecture.md` | Bitmap push protocol; Bitmap reads; raid0 bitmap math |
| Reactions | `architecture.md`; `dnv-worker.md` | Automatic reactions; AR5 (failover), AR6 (auto-grow), AR7 (cntlr replacement), AR8 (leg repair), AR16 (md check schedule) |
| Failover | `architecture.md`; `dnv-worker.md` | Failover; "Make sure all groups are available"; [D16]; Known limits, "A failover while the old primary serves can lose an acknowledged write"; RW14, RW22 (demotion hold), RW24 (fence round) |
| Migration | `architecture.md`; `dnagent.md` | Migration (under Procedures); Migrations (the RPCs); DN12, DN13 |
| Repair | `architecture.md` | Repair (under Procedures); Repairs (the RPCs); Retired legs |
| md check | `architecture.md` | The md check |
| Clone and transfer | `architecture.md`; `cnagent.md` | Transfer + clone = cross-SP live migration; Clones; Transfers; Clone metadata durability; CN17, CN18 |
| Levels | `architecture.md` | SpLevel; [D11] |
| No control plane; upgrades | `architecture.md` | Running without the control plane; Upgrade in lockstep |
| Design decisions | `architecture.md` | Recorded design decisions: [D1] leg identity and the leg wrapper; [D4] three fixed ANA groups; [D6] health block; [D12] fencing by table reload; [D13] DN disk format, no LVM; [D14] no LVM on the CN, clone metadata on DNs; [D15] the tenant promise and zeroing; [D16] failover fencing without an epoch; [D18] discovery records; [D19] networks |
| Known limits | `architecture.md`; `cnagent.md`; `dnagent.md` | Known limits (each) |
| cn: legs, probes, md, pools, thin, td devices, namespaces | `cnagent.md` | CN10, CN11, CN12, CN13, CN14, CN15, CN16 |
| cn: levels, host cut, fence watch, term | `cnagent.md` | CN19, CN33, CN34, CN35 |
| cn: bitmap reads, group inspect | `cnagent.md` | CN25 to CN27; CN31 |
| cn: names the cn adds | `cnagent.md` | Names and constants in `common` |
| dn: disk format, side, exports and fence, levels | `dnagent.md` | DN5, DN9, DN10, DN11 |
| Shared agent mechanism | `dnagent.md` | SH1 to SH34; SH19 (ANA groups), SH20 (NVMe host) |
| The kernel tool wrappers | `dnagent.md` | OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go` |
| `OsClient` | `osclient.md`; `osclient.go` | Scope and placement; Interface; Exported raw helpers and the probe-IO carve-out; Test double — `common/osclient_fake.go`; `OsClient` |
| The agent contract | `schema.proto` | `service DiskNodeAgent`; `service ControllerNodeAgent`; `BdevConf`; `DnInfo`, `SideInfo`, `CnInfo`, `CntlrInfo` |
| The fake agent | `dnv-worker.md`; `agentfake` | Integration test plan ("The fake agent, `fakeagent`"); package comment |
| Directory tree, packages | `layout.md` | Directory tree |
| The SPDK side | this folder | [docs/DECISIONS.md](../DECISIONS.md); [docs/fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md) and [docs/fullstack/PARITY.md](../fullstack/PARITY.md); [open_questions.md](../../open_questions.md) |
