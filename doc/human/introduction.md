# dnv: an introduction

## What dnv is for

dnv is a distributed block storage system. It takes the raw disks of disk
nodes and joins them into storage pools. It runs the volume logic on
controller nodes: thin provisioning, striping over slices, a mirror of one
to three legs for each group, snapshots, clones, and the move of a leg or
of a whole volume while it serves. It exports the volumes to hosts over
NVMe/TCP, with native NVMe multipath and ANA. ANA is the NVMe way of
saying which path serves IO. etcd holds all desired state. The
control-plane programs and the agents on the nodes converge the data plane
to it.

The data plane of every disk node and controller node machine is
`dnv_tgt`, a program built on SPDK, the Storage Performance Development
Kit. It runs the storage stack and its NVMe/TCP target and initiator in
user space, on cores and hugepage memory of its own. A host runs nothing of
dnv's data plane. It uses the Linux kernel's own NVMe/TCP host and its
native multipath. Beside them it runs a program that follows the discovery
log, such as nvme-stas or the Kubernetes driver's node plugin. The
discovery log is the list of paths that dnv's discovery service gives the
host.

dnv can be the data plane of a multi-tenant block storage system, for
example behind Kubernetes or OpenStack Cinder. A tenant is a user of that
system. dnv knows no tenants and authenticates nobody. The layer above
authenticates its users, and decides which storage pools, subsystems and
hosts serve each of them. dnv promises that layer this: a host never reads
the data of one storage pool through the volumes of another storage pool,
unless that layer exports the data there itself, for example with a
transfer. Steps that a caller gets wrong, steps that an operator forces
and a known defect of a disk node's store can break the promise.
[dnv's scope and known
limits](scope.md#3-the-promise-one-pool-never-reads-another-pools-bytes)
lists them. The promise is about what a host reads through its volumes,
not about the network or the nodes. It needs a trusted network under dnv
and a trusted root user on every node. Root on a host can pose as another
host and read that host's volumes, and the promise does not cover that. So
keeping tenants apart also needs hosts where a tenant has no root.
[Status and limits](#status-and-limits) says who can read what.

The words are those of [the core glossary](core_glossary.md), the list to read
first; any other project word is explained where it first appears.

## The programs

dnv is seven programs: `dnv_tgt`, which holds the data plane of a machine,
and six Go programs, which drive it and serve the API.

`dnv_tgt` is SPDK's NVMe-oF target and block layer, with a copy of SPDK's
logical volume store that carries dnv's changes. It also holds five
modules of dnv's own. The mirror is dnv's RAID1 of a group's legs. The gate
is the layer under each namespace that holds, passes or fails its IO. The
concat joins a slice's mirrors end to end. The stripe spreads a volume over
the slices. The 4 KiB adapter shows a disk of 512-byte blocks as one of
4096-byte blocks. A machine runs one `dnv_tgt` for each of its roles, under
the systemd unit `dnv-tgt@.service`: one for all its disk nodes, and one
for its controller node. The unit starts it with its role's start-up
config. That config sets what holds for the whole process, such as
zero-on-allocate, the zeroing of each new cluster of a volume.
Zero-on-allocate is on for a controller node and off for a disk node. The
agents of the role drive `dnv_tgt` through a local socket that only root
reaches. Each agent checks its version, its build and its settings before
it trusts it. The release ships the product build of `dnv_tgt`. That build
carries none of the test calls and test modules of the build the suites
run, and the release's agents take no other build.

Three Go programs make the control plane, with etcd beside them.
`dnv-gateway` is the API server: it checks every request of an operator,
writes any change to etcd, and builds nothing on the nodes. `dnv-worker`
makes the nodes follow etcd, in its dn, cn and sp roles. It judges health
and runs the reactions: failover, auto-grow, cntlr replacement, leg repair
and the scrub. Several workers share the work. `dnv-cdc` is the NVMe-oF
discovery service. It tells a host where its subsystems are, and when that
answer changes. etcd holds the desired state of every node and storage
pool, and only those three talk to it.

`dnv-agent` runs beside each `dnv_tgt`: a dn agent for each disk of a disk
node machine, and one cn agent on a controller node machine. It builds and
removes the objects of its node in its role's `dnv_tgt`, so that the node
matches its desired state. It reports the real state. It keeps the last
desired state it accepted in local files. It never talks to etcd or to
another agent. The same program also checks a node before it joins
(`dnv-agent check dn` or `check cn`, the node check). It also gathers a
node's state for a bug report (`dnv-agent collect`, the gather). Neither
starts an agent ([operations](operations.md#check-a-node-before-it-joins)).
`dnvctl` is the command line tool of the operator, one command for each
call of the gateway API.

`dnv-csi` connects dnv to Kubernetes through the Container Storage Interface
(CSI), the plugin API Kubernetes uses to create, attach and mount volumes.
Every Kubernetes volume is a storage pool of its own with one thin device, one
subsystem and one namespace. The driver's controller plugin talks to the
gateway. The driver has one node plugin on each Kubernetes node. The node
plugin asks the cdc where the subsystem is, then connects, formats and
mounts. It follows the discovery log itself, and connects and drops paths
as the cdc's answer changes. So that node needs no nvme-stas, the Linux
program that does this for a host.

## The physical view

Hosts talk NVMe/TCP to the controller nodes, and the controller nodes talk
NVMe/TCP to the disk nodes, where all volume data lives. On every machine
of the data plane, `dnv_tgt` serves that IO and the agents only tell it
what to build. The control plane servers read and write etcd, and reach
every agent over gRPC. gRPC is the remote-call protocol of the programs,
and it carries no IO. The operator's `dnvctl` talks gRPC to the gateway.
Hosts ask the cdc on those servers where their subsystems are.

```mermaid
flowchart LR
    OP["operator<br/>(dnvctl)"]
    H["hosts<br/>(kernel NVMe/TCP host,<br/>native multipath)"]
    subgraph dp["data plane"]
        subgraph cnm["controller node machines"]
            cnA["dnv_tgt (controller node role)<br/>+ cn agent"]
            cnB["..."]
        end
        subgraph dnm["disk node machines"]
            dnA["dnv_tgt (disk node role)<br/>+ one dn agent per disk"]
            dnB["..."]
        end
    end
    subgraph cp["control plane"]
        cpA["control plane server 0<br/>dnv-gateway, dnv-worker, dnv-cdc"]
        cpB["control plane server 1 ..."]
        ETCD[("etcd")]
        cpA <--> ETCD
        cpB <--> ETCD
    end
    OP -->|"gRPC"| cpA
    H ==>|"NVMe/TCP: the volumes"| cnm
    cnm ==>|"NVMe/TCP: the legs"| dnm
    H -.->|"NVMe/TCP: discovery"| cpA
    H -.->|"NVMe/TCP: discovery"| cpB
    cpA -->|"gRPC to the agents"| cnm
    cpA -->|"gRPC to the agents"| dnm
    cpB -->|"gRPC to the agents"| cnm
    cpB -->|"gRPC to the agents"| dnm
```

*The physical view: hosts, the data plane and the control plane; IO over
NVMe/TCP, control over gRPC.*

A machine can carry both roles. It then runs two `dnv_tgt`, one for each
role, each on cores of its own. The reason is that the zeroing of new
clusters is a setting of the whole process, and the two roles want it
opposite. An agent restart never touches IO: `dnv_tgt` keeps serving what
the agent built, and the agent reads it back when it starts. A restart of
`dnv_tgt` takes the role's whole data plane on that machine down ([A
restart of dnv_tgt](#a-restart-of-dnv_tgt)).

## How a change travels

The gateway checks the request, writes the change to etcd and raises the
revision of the node or pool it touches. The worker sees the revision move and
sends the agent a syncup, which carries the whole desired state. The agent
converges: it reads what its `dnv_tgt` holds, builds what is missing and
sweeps what is not wanted, by calls over the local socket. The check round
runs the other way, at a fixed interval. The worker asks, and the agent
answers with the revision it holds and whether the node is clean. When the
real state changed, the answer carries it too, as rows. From the rows the
worker judges health. A reaction is one more change in etcd, which travels
the same way down.

```mermaid
flowchart TB
    OP["operator"] -->|"a command"| CTL["dnvctl"]
    CTL -->|"one gRPC call"| GW["dnv-gateway"]
    GW -->|"checks the request,<br/>writes the change,<br/>raises the revision"| ETCD[("etcd")]
    ETCD -->|"watch: the revision moved"| W["dnv-worker"]
    W -->|"syncup:<br/>the whole desired state"| AG["dnv-agent<br/>(dn or cn)"]
    AG -->|"converge: build what is missing,<br/>sweep what is not wanted,<br/>by calls over a local socket"| TGT["dnv_tgt of the node's role:<br/>stores, sides, mirrors, volumes,<br/>NVMe/TCP subsystems and connections"]
    W -.->|"check round,<br/>at a fixed interval"| AG
    AG -.->|"the answer: the revision held,<br/>clean or not, the real state as rows"| W
    W -.->|"health epochs,<br/>reactions"| ETCD
```

*How a change travels down to `dnv_tgt`, and the check round's answer back
up.*

Each object an agent makes carries a name built from the ids of the
cluster, the node and the pool. So an agent finds its objects again after
any restart, its own or `dnv_tgt`'s. It touches no object of another
agent, not even one of a sibling dn agent in the same `dnv_tgt`. An agent
never makes an object over one that may exist. It loads a store before it
may create one, and starts a mirror before it may create one. It leaves
any object of its name but of another shape alone, and shows it as an
error row. So a converge that runs after a crash, or after a report lost
on its way to etcd, never wipes data.

## A storage pool

On the controller nodes a pool has cntlrs. Exactly one is the primary,
which connects the legs and serves IO. The others are standby: they export
the pool's subsystems and namespaces as ANA inaccessible, and connect no
leg. On the disk nodes a pool has space, organized as slices, groups, legs
and sides. A slice is one store of thin volumes on the primary, over the
slice's groups joined end to end. Its metadata group holds the store's
records, and its data groups hold the data. A group is one mirror over its
legs, one to three, the same count in every group of the pool. A leg is
one copy, stored as a side on one disk node. A thin device is one thin
volume in every slice's store. When the pool has more than one slice, a
stripe joins those volumes on the primary. A host sees a thin device as a
namespace of a subsystem. Every cntlr exports that subsystem under the
same NQN, the name of an NVMe-oF subsystem. The namespace is ANA optimized
on the primary and inaccessible on the standbys.

```mermaid
flowchart TB
    CL["cluster"] --> SP["storage pool"]
    SP --> PR["primary cntlr<br/>(on controller node 1)"]
    SP --> SB["standby cntlr<br/>(on controller node 2)"]
    SP --> SLA["slice 0<br/>(one store of thin volumes<br/>on the primary)"]
    SP --> SLB["slice 1 ...<br/>(one store each)"]
    SLA --> MG["metadata group<br/>(a mirror over its legs:<br/>the store's records)"]
    SLA --> DG["data group<br/>(a mirror over its legs:<br/>the store's data)"]
    MG --> legA["leg"] --> sideA["side on disk node 1"]
    MG --> legB["leg"] --> sideB["side on disk node 2"]
    DG --> legC["leg"] --> sideC["side on disk node 3"]
    DG --> legD["leg"] --> sideD["side on disk node 4"]
    SLA -.-> TD["thin device:<br/>one thin volume per slice,<br/>striped on the primary"]
    SLB -.-> TD
    TD --> NS["namespace of a subsystem:<br/>exported by every cntlr,<br/>ANA optimized on the primary"]
```

*A storage pool: cntlrs, slices, groups, legs, sides, and a thin device over
the slices.*

The space of a pool is the data size of its groups, one copy. Each leg
takes the extents of its side from its disk node. Each cntlr, the primary
and every standby, takes the size of all the pool's groups from its
controller node's budget. That budget is the most pool space the node's
cntlrs may serve. It is set with `--capacity` on the node's cn agent, and
is the largest, 64 TiB, when unset. So the space a cluster can give pools
is bounded by the free space of its disks divided by the legs of a group.
It is also bounded by its controller nodes' budgets divided by the cntlrs
of a pool. `dnvctl cluster get-capacity` reads both for a pool of a given
shape, and names the limit the cluster reaches first
([operations](operations.md#the-clusters-capacity)).

A volume takes space in its slices' stores only where it has been written,
one store cluster, 1 MiB by default, at a time. The worker adds a data group
to a slice once its store is half full by default. It adds groups up to the
pool's most data groups a slice may hold, four by default. A write may need
a new cluster when the store is full. While the pool can still grow, that
write waits in its namespace's gate, together with every other IO of that
namespace. It waits for the pool's gate hold at most. Once the grow lands,
the write goes on. If the hold ends first, or the slice cannot grow any
more, the write fails with Capacity Exceeded
([operations](operations.md#a-pools-space)). A slice's store keeps its
records in its metadata group, whose size is fixed when the pool is
created. So a slice holds a bounded number of volumes and snapshots. The
worker warns once 80 % of that room is in use.

## Inside `dnv_tgt`

On a disk node, the dn agent opens its disk in the machine's `dnv_tgt`.
The disk is an NVMe drive that `dnv_tgt` drives itself, or a file or block
device that it reads through Linux's asynchronous IO. When its settings
ask for it, the agent puts the 4 KiB adapter over a disk of 512-byte
blocks. It keeps one store on the disk. The store's clusters are the
cluster's extents, and its records lie in the disk's first extent. Each
side is a volume of the store of a fixed number of extents. Each side is
exported in an NVMe/TCP subsystem of its own, one for each leg. That
subsystem lets in only the host its pool's fence names: the pool's
primary.

On the primary, the cn agent connects each leg over NVMe/TCP, and runs one
mirror for each group over its legs. It joins a slice's mirrors end to
end, the metadata group's first, and loads the slice's store on them. Each
thin device is a thin volume in each slice's store, under a stripe when the
pool has several slices. Each namespace reads and writes through a gate
over its volume. Each subsystem exports its namespaces to the hosts on the
controller node's NVMe/TCP port, each namespace in an ANA group of its own.
A standby holds only the subsystems and the namespaces, each on a gate with
nothing below it.

```mermaid
flowchart BT
    subgraph dnx["disk node (in its machine's dnv_tgt, disk node role)"]
        DK["the disk: an NVMe drive,<br/>a block device or a file"]
        AD["4 KiB adapter<br/>(512-byte disks only)"]
        ST["the disk node's store<br/>(clusters = extents)"]
        SD["side: extents of the store"]
        LS["leg subsystem<br/>(lets in the fenced primary alone)"]
        DK --> AD --> ST --> SD --> LS
    end
    subgraph pc["primary cntlr (in its machine's dnv_tgt, controller node role)"]
        LC["leg connections<br/>(NVMe/TCP, one per leg)"]
        MR["mirror per group"]
        CC["concat per slice<br/>(metadata group first)"]
        SS["slice store<br/>(zero-on-allocate)"]
        VL["thin volume per slice"]
        SR["stripe<br/>(over several slices)"]
        GT["gate per namespace"]
        HS["host-facing subsystem<br/>(an ANA group per namespace)"]
        LC --> MR --> CC --> SS --> VL --> SR --> GT --> HS
    end
    subgraph sc["standby cntlr"]
        SG["gate per namespace<br/>(nothing below it)"]
        SH["host-facing subsystem"]
        SG --> SH
    end
    LS ==>|"NVMe/TCP: one leg"| LC
    HS ==>|"ANA optimized"| H["host"]
    SH -.->|"ANA inaccessible"| H
```

*The stacks of a disk node, a primary and a standby, from the disk up to the
host.*

Every write a host sends goes through its namespace's gate, the stripe, the
slice's store and the group's mirror to every healthy leg. It completes
only once every healthy leg's disk node has completed it. Volumes report no
volatile write cache, so hosts send no flush, and a write a host saw
complete is on every healthy leg. That rests on drives that complete a
write only once it is on stable media ([Requirements](#requirements)).

Nothing on a disk node is zeroed, and a disk node's freed extents keep their
old bytes. No host reads them. The mirror's create writes its superblocks
over the start of each leg. It also writes zeros over the first megabyte
of each leg's data area, where a new slice's store record goes. The
store's create zeroes its records' room. The store's zero-on-allocate
zeroes each new cluster of a volume whole, before the write that takes it
completes. And a volume reads a cluster it has not written as zeros.

The mirror judges every leg itself. It fails a leg whose IO fails or does
not answer within the leg deadline, two seconds by default, and serves on
the others. When a leg comes back, the mirror takes it back by copying only
the regions that the leg missed. Regions are the mirror's units, 8 MiB by
default. The mirror copies onto a new leg only the regions that hold data.
While another leg of the group is healthy, any read or write error fails
the whole leg. The group's last healthy leg is never failed. An error on
it holds the host's IO instead ([scope](scope.md#8-waits-a-host-can-see)).
The primary reports each mirror's legs, and the worker reads them as the
legs' health.

## Failover

A failover moves a pool's primary role to a standby and gives the pool a
new term, a number that only grows. The worker starts a **takeover** when
the primary has been unhealthy for the pool's primary threshold, over two
check rounds in a row. The threshold is four seconds by default. The
worker also starts one when the primary is disabled while unhealthy. Three
things keep the old primary from writing once the new one serves, whether
the old one is dead, cut off or still running:

- **The fence.** Each disk node keeps, for each pool, the term and the host
  NQN of the one primary that may reach the pool's legs on that node. The
  primary's host NQN carries its term. In a takeover the worker hands every
  side of the pool the new fence at once, in one fence round. Each disk
  node records it and takes every other host off the pool's leg
  subsystems. It waits until their connections are gone, lets in the new
  primary's host, and only then confirms. It never confirms on a timeout,
  and it refuses any older term from then on.
- **The lease.** A primary's mirrors serve only while their legs answer:
  each successful IO to a leg renews a lease of four seconds by default.
  Once the lease ends, the mirrors freeze, and every gate of the pool fails
  its IO with a path error. A path error tells the host's multipath to send
  the IO on another path. So an old primary that the fence cut off stops
  serving within one lease, whatever its machine does. Its own watch then
  tears its stack down.
- **The wait.** The new primary connects only the legs whose fence the
  disk nodes confirmed. It starts each group's mirror from the legs'
  superblocks, which say which legs hold the newest data. It loads the
  stores and builds the volumes. Before it serves, it waits one lease and a
  margin, three seconds by default. It counts that wait on its own clock
  from the confirmations it received, so that every old lease has surely
  ended. Then it moves its namespaces to ANA optimized.

```mermaid
sequenceDiagram
    participant W as dnv-worker (sp role)
    participant O as old primary (cn agent, dnv_tgt)
    participant S as disk nodes (dn agents, dnv_tgt)
    participant N as new primary (cn agent, dnv_tgt)
    participant H as host
    Note over W,O: the primary unhealthy too long:<br/>the worker writes the failover and a new term to etcd
    Note over N,H: the cdc takes the old primary out of<br/>the host's discovery answer
    W->>O: syncup: you are a standby (if it answers)
    Note over O: tears down its stack, its gates<br/>fail every IO with a path error
    Note over W,O: hold: the worker waits for the demotion,<br/>three seconds at most
    W->>S: syncup to every side at once: the new fence
    Note over S: each node takes every other host off the legs,<br/>waits until their connections are gone,<br/>lets in the new primary
    S-->>W: fence confirmed
    W->>N: syncup: you are the primary, with the confirmations
    Note over N: connects the confirmed legs, starts the mirrors,<br/>loads the stores, builds the volumes
    Note over O,S: an old primary still running: its legs stop answering,<br/>its lease ends, its gates fail IO with a path error
    Note over N: waits one lease and the margin<br/>on its own clock
    N->>H: namespaces ANA optimized
    Note over N,H: the host's queued IO flows: a pause, not errors
```

*A takeover: demotion, fence, the new primary's build and wait, what the host
sees.*

The common case is a dead controller node. There the host sees a pause,
not errors: its IO queues in its multipath until the new primary's paths
turn optimized. A host whose only path is to the old primary waits until it
has a path to the new one. The pause adds up the worker's detection, the
hold, the fence, the build and the wait of one lease and the margin.
[Status and limits](#status-and-limits) gives the times measured. The
first start of a pool's first primary, at the pool's creation, waits the
same lease and margin before it serves.

A disk node that does not confirm the fence keeps its legs out of the new
primary. The worker waits for it ten seconds at most by default. The new
primary connects that leg once its disk node confirms later. When the
newest superblock of a group calls such a leg healthy, the group's mirror
does not start without it. The pool then waits for that disk node, or for
an operator's forced start. A forced start can lose the writes that only
the missing leg held ([operations](operations.md#the-forced-start-guide)).

## Planned handover

When an operator disables a healthy primary, to move its role or to replace
it, the role moves by a **planned handover**. The old primary holds the
hosts' IO on its own path while the new primary is built, then flips the
paths:

1. The worker waits until the primary reports that it serves its term.
2. **Hold.** The old primary keeps its paths optimized while its gates hold
   the hosts' IO in a queue, twenty seconds at most. Meanwhile it stops its
   stack in order. It unloads the stores cleanly, and stops the mirrors in
   order, which marks their superblocks clean. It lets go of the legs. Then
   it reports its stack released.
3. The worker waits for that report fifteen seconds at most. Then it runs
   the fence round as for a takeover, and the new primary builds its
   stack. The fifteen seconds end before the gates' twenty, and the rest
   is for the fence round and the promotion. A slow fence round lets the
   gates fail the held IO with a path error, and the hosts send it again on
   the new path.
   When the old primary reported its release in time and every disk node
   confirmed the fence, the new primary's mirrors start clean and every
   leg is confirmed. So it skips the wait of one lease and the margin, and
   serves at once. A release slower than fifteen seconds is cut off by the
   fence partway. The mirrors were not stopped in order, so the new primary
   waits the lease and the margin. Its mirrors also compare every region
   that holds data before their first read there. A disk node that does
   not confirm the fence in the round costs the lease and the margin too.
4. **Flip.** The old primary sets its paths inaccessible and fails the held
   IO with a path error. So the hosts send it again on the new primary's
   path, which is optimized already.

A host that keeps its path to the old primary sees no moment at which every
path of a volume is inaccessible. A host that follows the discovery log
does not keep it, and every host must follow it
([Requirements](#requirements)). The disable takes the old primary out of
the discovery records at once. The host drops that path a moment later:
nvme-stas after its collection of a second and a half, the Kubernetes node
plugin at its next pass. From then until the new primary serves, the
host's only paths lead to standbys and read inaccessible. So its IO waits
in its multipath, as in a takeover. A host whose kernel fails IO while no
path serves fails it ([the scope page](scope.md#8-waits-a-host-can-see)).

```mermaid
sequenceDiagram
    participant W as dnv-worker (sp role)
    participant O as old primary
    participant S as disk nodes
    participant N as new primary
    participant H as host
    Note over W,O: the operator disables the healthy primary, which leaves<br/>the discovery records; the worker waits until it serves its term
    W->>O: syncup: standby, release in hold
    Note over O,H: paths stay optimized, the gates queue the host's IO
    Note over O: stores unloaded cleanly, mirrors stopped in order,<br/>legs let go
    O-->>W: released
    W->>S: the new fence, to every side at once
    S-->>W: fence confirmed
    W->>N: syncup: you are the primary
    Note over N: released within 15 s, every leg confirmed:<br/>clean starts, no lease wait
    N->>H: namespaces ANA optimized
    W->>O: syncup: standby, release in flip
    O->>H: paths inaccessible, queued IO failed with a path error
    H->>N: the host sends the IO again on the new path
```

*A planned handover: hold, the new primary's build, flip.*

The handover's step is kept in etcd, so a worker that takes the pool over in
the middle of it goes on from the same step. If a primary has not reported
its term served within ten seconds by default, it is taken over instead,
with no hold and no flip. A mirror is stopped in order only under a served
term, so no orderly stop is lost
([operations](operations.md#read-a-failover)).

## A restart of `dnv_tgt`

`dnv_tgt` keeps its objects in memory, and only what is on the disks
outlives it: the stores and the mirrors' superblocks. Each start of it is a
new instance, and its agents see that at once. A reboot of a machine is such
a restart.

- **On a controller node** every stack of the node is gone. Each pool whose
  primary is on the node fails over by the usual takeover, once the primary
  threshold has passed. A pool with no other cntlr gets the same cntlr as
  its primary again, under a new term. An agent never serves an older term
  again. A standby builds its subsystems again at its next converge.
- **On a disk node machine** every leg of every disk node of the machine is
  out at once. So the primaries' mirrors fail those legs and serve on the
  others. Each dn agent loads its store again and exports its sides. The
  exports let in only the primary that the agent's stored fence names. The
  primaries take the legs back, and copy what they missed. A group with two
  legs on one machine loses both. Allocation keeps a group's legs on
  distinct machines where it can, since the disk nodes of one machine share
  its host name as their location.

So `dnv_tgt` is upgraded one machine at a time. A controller node's is
upgraded after its primaries are handed over to other nodes. A disk node
machine's is upgraded by a clean stop and a start, one machine at a time,
so that no mirror loses two legs. The agents and the control plane upgrade
together while every `dnv_tgt` serves on
([operations](operations.md#upgrade-dnv); [Stop, start or upgrade a
machine's dnv_tgt](operations.md#stop-start-or-upgrade-a-machines-dnv_tgt);
[A dnv_tgt restart](operations.md#a-dnv_tgt-restart)).

## Migration

A migration moves one leg of a group to another disk node while the group
serves. The operator starts it: a new leg is created on the other disk
node, and the primary's mirror replaces the old leg with it. The new leg
takes every write from the start of the replace. The mirror copies onto it
every region that holds data, from the group's healthy legs, through the
primary's controller node. Every copy stays in place meanwhile, so the group
keeps its redundancy. Once the new leg is a healthy member, the old leg
leaves the mirror. Then the operator finishes the migration, which frees
the old side. A cancel before that drops the new leg and keeps the old one.
A repair is the same replace for a bad leg. The worker's leg repair runs
one by itself when a leg has been unhealthy for too long
([operations](operations.md#move-a-leg-to-another-disk-node)).

```mermaid
flowchart LR
    subgraph cn["primary cntlr"]
        MR["the group's mirror"]
    end
    subgraph g["the group's other legs"]
        HL["healthy leg"]
    end
    subgraph dnOld["disk node 1"]
        OS["old side"]
    end
    subgraph dnNew["disk node 2"]
        NS["new side"]
    end
    HL ==>|"source of the copy"| MR
    OS -.->|"old leg: leaves the mirror<br/>once the new leg is healthy"| MR
    MR ==>|"every write, and the copy<br/>of the regions that hold data"| NS
    subgraph steps["in order"]
        direction LR
        stepA["operator starts<br/>the migration"] --> stepB["new side provisioned,<br/>the mirror's replace starts"] --> stepC["copy whole,<br/>the old leg leaves"] --> stepD["operator finishes:<br/>old side freed"]
    end
```

*A migration: the mirror's replace through the primary, then the finish.*

## Transfer and clone

A transfer and a clone move a volume from one pool to another, even to a
pool of another cluster, while the hosts use it. The host on the right has
one multipath device over the exports of both pools. That is because the
destination pool exports the same subsystem NQN and the same namespace
identity as the source. The origin is the volume being moved. A transfer
in the source pool exports the origin's volume, read-only, over a
subsystem made for this purpose. Every cntlr of the source pool exports
it, to the destination pool's cntlrs alone. A transfer created with the
option a live migration uses also parks the origin's namespace. To park
the namespace is to set it aside: it serves no IO, and its paths read ANA
inaccessible on every cntlr. A clone in the destination pool makes a new,
empty thin device. In each slice, its volume reads the source over the
transfer, as its parent. The thin device serves at once, and a cluster not
copied yet is read from the source. The destination's namespace then turns
optimized, and the hosts move over with no change on their side. The
destination's primary copies in the background every cluster the source
may hold data in. It copies in small batches with a pause between them.
When the copy is whole, it checks every cluster and cuts each volume off
its parent. The worker then ends the clone by itself. The operator deletes
the transfer, which keeps the origin parked. An abort is lossless only
while nothing has written through the destination
([operations](operations.md#move-a-volume-to-another-pool)).

```mermaid
flowchart LR
    subgraph src["source pool (primary cntlr)"]
        OV["origin volume"]
        ON["origin namespace<br/>(parked: ANA inaccessible)"]
        TX["transfer subsystem:<br/>the origin, read-only,<br/>to the destination's cntlrs alone"]
        OV --> TX
        OV -.-> ON
    end
    subgraph dst["destination pool (primary cntlr)"]
        SC["connection to the transfer"]
        DV["new thin device:<br/>reads the source as its parent<br/>until the copy is whole"]
        HY["background copy of every<br/>cluster the source may hold data in"]
        DNS["same subsystem NQN,<br/>same namespace identity<br/>(ANA optimized)"]
        SC -->|"parent"| DV
        SC --> HY --> DV
        DV --> DNS
    end
    TX ==>|"NVMe/TCP"| SC
    H["host:<br/>one multipath device<br/>over both pools' exports"]
    ON -.->|"inaccessible"| H
    DNS ==>|"optimized"| H
    HY -.->|"copy whole"| FIN["the volume cut off its parent,<br/>the clone ends;<br/>delete the transfer (the origin stays parked)"]
```

*A transfer and a clone: the source exports, the destination serves at once
and copies, the host moves over.*

## Requirements

**Machines.** Every machine that runs `dnv_tgt` has an x86-64 processor
with AVX2 and the rest of the x86-64-v3 level. `dnv_tgt` is built for that
level: `grep -m1 -o avx2 /proc/cpuinfo` prints `avx2` on such a machine.
The six Go programs are static programs for Linux on x86-64. dnv is tested
on Ubuntu 26.04 on one test machine, a WSL2 virtual machine (Linux under
Windows) with a kernel of the 6.18 series. The tutorials install their
packages on Ubuntu 24.04 or later, or Debian 13. `dnv_tgt` takes from the
machine the libraries libaio, OpenSSL 3 with zlib and zstd, keyutils,
libnuma and libuuid, beside the C library. `ldd` on the program names any
that is missing. It runs as root, and so do the agents, which reach it
through a socket only root reaches.

**Hugepages.** Each `dnv_tgt` takes its memory from 2 MiB hugepages, which
the kernel reserves for it and gives to nothing else. The unit
`dnv-node-prep.service` reserves them at every boot, before either
`dnv_tgt` starts, from the settings in `/etc/dnv/node.env`. By default the
disk node role takes 2048 MiB and the controller node role 4096 MiB. The
pool holds 3072 pages by default, enough for both. The tutorial takes
1024 MiB for each. The disk node role's memory bounds the legs it serves.
It needs about 200 MiB, and more for each leg it serves to a controller
node of C cores: C + 4 connection queues of about 0.8 MiB each. So the
default serves about 400 legs to controller nodes of one core, fewer than
one disk may hold. These are estimates from SPDK's structure sizes, not
measurements. A controller node's `dnv_tgt` also takes ordinary memory,
outside the hugepages, for the pools it is the primary of. It takes
8 bytes for each store cluster of a volume's size: 8 MiB for each TiB of
volume at the default 1 MiB cluster. It takes 16 bytes for each store
cluster of a snapshot volume's size, which adds two lvols: its own and the
hidden snapshot of its take.

**Cores.** Each `dnv_tgt` polls the cores of its core mask all the time,
idle or not. So give it cores no other busy program uses. Each role takes
one core by default. The two roles' masks on one machine never overlap. A
controller node's mask holds at most seven cores. Each leg connection
opens a queue for each core of the controller node and three more, within
a disk node's cap of 32 queues. A clone's connection to its source opens
one for each core and one more, within a controller node's cap of 8.

**Disks.** Each disk node takes one disk, of one of two kinds. The first is
an NVMe drive named by its PCI address. The node preparation binds it to
the vfio-pci driver, with the IOMMU on, and `dnv_tgt` then drives it
itself. The second is a file or a block device, which `dnv_tgt` reads
through Linux's asynchronous IO. No test drives an NVMe drive through
SPDK's own driver: that kind runs in unit tests only. The disk's logical
blocks are 4096 bytes, or 512 bytes with the dn agent's `blk4k` setting.
That setting puts the 4 KiB adapter between the disk and the store. On
such a disk, a whole 4 KiB write rests on the drive
([scope](scope.md#51-hosts-flushes-and-snapshots)). The agent refuses any
other disk and writes nothing to it. The disk node's store takes the whole
disk. Whatever the disk held is lost at the disk node's first converge,
unless it carries a logical volume store already. The agent never formats
over such a store: it takes its own disk node's store back and refuses any
other. An image file is for tests.

**The drives' write cache.** A volume tells its hosts that it keeps no
volatile write cache. So a write it completes must already be on the
disks' stable media. The drives must keep no volatile write cache, or keep
it safe across a power loss and report none, as drives with power-loss
protection do. A drive that holds a completed write in a volatile cache
loses it at a power cut. When the legs' machines lose power together, the
write is lost on every leg at once. The node check reads what each drive
reports, and fails one that reports a volatile write cache. It reads a
block device by what the kernel reports in its `queue/write_cache`. It
reads an NVMe drive that `dnv_tgt` drives itself by its controller's
volatile write cache bit. It does not read a file at all. Read an NVMe
drive's bit before the node preparation binds it
([operations](operations.md#prepare-a-node)). Once the drive is bound, the
check cannot read the bit until its disk node is created.

**What dnv does not check, known issues.** The rest of what a write rests
on is the disk nodes' drives too, and no program of dnv checks it:

- the drives write each 4 KiB block whole at a power cut: the mirror's
  superblocks and the stores' records are written in 4 KiB blocks, and a
  torn one can damage them;
- the drives carry out Write Zeroes themselves: the zeroing of each new
  cluster of a volume uses it. Without it, each first write to a cluster
  sends a whole cluster of zeros to each leg. In a measurement on cloud
  drives without it, that was up to ten times slower;
- a disk given as a file carries no check of the device under its file
  system, its write cache included. Nor does a drive that reports no
  write cache while it keeps one.

A drive outside these requirements is taken with no warning, and so is a
host outside the requirements on hosts below ([the scope
page](scope.md#51-hosts-flushes-and-snapshots)).

**The node check.** Run `dnv-agent check dn` for each disk node and
`dnv-agent check cn` on a controller node, as root and with each agent's
settings, before the node joins
([operations](operations.md#check-a-node-before-it-joins)). It reads the
hugepage pool against the roles' memory, the core masks and the `dnv_tgt`
program. It reads the version and settings of the running process, and
the queue caps against the controller node's cores. For an NVMe drive it
reads the IOMMU and the drive's binding to vfio-pci. It also reads the
disk's block size and its write cache. It fails a node whose `dnv_tgt` or
agent cannot work. It also fails a node whose drive reports a volatile
write cache, unless `--ignore-write-cache` passes that drive with a
warning. It warns for a setting the next boot would not keep. It reads the
drives' write cache, and none of the known issues above. The end-to-end
suite runs it on each controller node, and on each disk node machine for
its first disk node.

**Host names and locations.** Every machine has a host name of its own.
That name is the location of each node created on the machine with no
location. So the nodes of one machine are one location, and the legs of a
group land on distinct machines while the cluster has room on enough of
them. A machine whose host name is not a valid location, as the kernel's
`(none)`, needs a location at each node create
([operations](operations.md#choose-a-nodes-location)).

**etcd.** A release of 3.5.13 or later, run with the request caps and
automatic compaction the tutorial's etcd command shows; the tutorial and the
suites use v3.6.14.

**Hosts.** A host is a Linux NVMe/TCP initiator with native NVMe multipath
on. It loads the module nvme-tcp at every boot. The release's
`deploy/modules-load.d/dnv-host.conf` does that, once copied into
`/etc/modules-load.d`. Its IO timeout is the kernel's default, 30 seconds,
or longer. dnv can hold an IO for a lease and the gate's hold, 14 seconds
at the defaults, before it fails it with a path error. A host has a host
NQN and a host id of its own, in `/etc/nvme/hostnqn` and
`/etc/nvme/hostid`. They are the name and the id a host gives when it
connects. Machines made from one image share the files that nvme-cli's
package wrote at install. A host runs a program that follows the discovery
log. That program drops a failed-over primary's path, and gives the host
the path of a new cntlr. It is nvme-stas in a 2.x version, with its
daemons stafd and stacd (3.x is untested with dnv), or the Kubernetes
driver's node plugin. A path that no such program manages is never
dropped. nvme-cli's own connect unit is switched off on every host
([operations](operations.md#give-hosts-the-cdc-addresses)). That unit
connects the paths a cdc announces with reconnects that give up after
600 seconds, and it is a second program that connects the host's paths.
Nothing checks a host but the Kubernetes node plugin, which checks its own
machine. A host outside these requirements is a known issue. The hosts of
the tests run the test machine's kernel; no test runs a host of a newer
kernel series.

**Kubernetes.** The CSI driver needs Kubernetes 1.34 or newer, k3s in its
tutorial, and podman or docker to build the driver's image. Every
Kubernetes node that mounts dnv volumes is a host as above. It runs a
kernel of the 6.1 series or newer, the series whose xfs features the driver
formats with. The node plugin refuses to start without native multipath,
without the NVMe over Fabrics module, which nvme-tcp loads, or without its
identity files. It then names the fix
([operations](operations.md#a-kubernetes-node-plugin-that-does-not-start)).
The driver takes the host NQN as the node's name. Two nodes with one host
NQN defeat its detach, which then fails to keep a lost node off a volume
([the scope page](scope.md#54-hosts-and-the-kubernetes-driver)).
`kubectl get csinodes -o yaml` prints each node's id, its host NQN. The
driver's pods are the Kubernetes units of one or more containers that run
its plugins. They live in a Kubernetes namespace of their own, `dnv-csi`.
A Kubernetes namespace is a named group of Kubernetes objects. That
namespace asks Kubernetes' pod security admission to allow privileged pods
there, since the node plugin's pods are privileged. The pods take
Kubernetes' critical priority classes, which make Kubernetes find room for
them first and stop them last. A Kubernetes cluster may allow those
classes only in `kube-system`, Kubernetes' own Kubernetes namespace. Such
a cluster refuses the driver's pods until the operator takes the classes
out of the driver's files. When other pods share the Kubernetes cluster,
and its network software enforces network policies, give every Kubernetes
namespace of theirs a copy of the driver's example network policy. A
network policy is a Kubernetes record that limits where the pods of one
Kubernetes namespace may connect
([the CSI tutorial](tutorial_csi.md#keep-other-pods-off-dnv)).

## Status and limits

These documents describe the build of the repository. 0.1, the one
published release, has no `dnv_tgt` and cannot run the tutorials ([Get
dnv](#get-dnv)). Every part of the build is exercised by the suites on one
test machine and by the two tutorials. The NVMe-drive disk kind is the
exception: it runs in unit tests only. No production deployment is known.
Linux on x86-64 processors with AVX2 is the only platform.

dnv trusts the network, and the root user of every node and of every host.
So a tenant must not be root on a host. dnv authenticates no user, and no
host beyond its host NQN, a name that any machine can claim. gRPC and
NVMe/TCP carry plain text, and nothing is encrypted, on the wire or on the
disks. The table below says who can read what. [The scope
page](scope.md#3-the-promise-one-pool-never-reads-another-pools-bytes) says
what the promise covers and what can break it.

A host needs to reach only the NVMe/TCP ports of the controller nodes and
the cdc. They sit on the host network, the one the hosts are on. The rest
belongs on a back network, one that hosts cannot reach: the disk nodes'
NVMe/TCP ports, the gateway, etcd, and the agents' ports. At the agents'
ports the agents take the calls of the gateway and the worker. Under
Kubernetes, the machines that may run the driver's controller plugin reach
the gateway too. [The operations doc](operations.md#the-networks) has the
table of who connects to whom, and a firewall example. Deploy dnv on an
isolated network you trust.

| Who | What they can read |
|---|---|
| A tenant inside a volume, whose programs read and write only through the volume's namespace | Only what was written to that volume, and what the layer above put in it with a snapshot or a clone. A snapshot starts with what its origin held, and a clone with what its source holds. Every other block reads as zeros, whatever the disk holds there. This is the promise, and the scope page lists what can break it. |
| Root on a host, or any machine or Kubernetes pod that reaches an NVMe/TCP port | Every volume whose subsystem lets in a host NQN that it claims. A host gets in by its NQN alone, with no key. So it can read and write those volumes, and the cdc tells it where they are. At a disk node's port, it can read and write the whole leg, old bytes included, when it claims the host NQN the pool's fence names. That is the NQN the pool's primary connects with under its current term. At a controller node's port, it can read the origin of a transfer when it claims the host NQN that a cntlr of the destination pool reads it with. These NQNs that dnv makes hold the cluster's id and the ids of the pool and the cntlr. The cluster's id is a hash of the cluster's name and of the moment the cluster was created. So the NQNs cannot be worked out from a name alone. But they can be built from the ids, which the gateway shows and etcd holds. They also cross the network in plain text, so whoever reads them can claim them. A machine on the traffic's path also reads the IO itself. |
| A machine that reaches the gateway, an agent's port or etcd | Every volume, since none of them asks for a login. Through the gateway it can put a host NQN of its own on any subsystem's list, and then read as the row above says. Through a disk node's agent port it can fence the node's legs to a host of its choosing, and read them as the row above says, or remove the node's sides. Through a controller node's agent port it can make the node build, export or remove what it asks. Through etcd it can write any desired state, which the worker then carries out. Through the gateway or etcd it can also delete every volume and every pool, and through the agents' ports the objects of their nodes. |
| Root on a node | Everything on the node: the raw disk with every side on it, the old bytes of freed extents, the agents' local files, and the node's `dnv_tgt` through its socket. So on a controller node it reads the volumes of every pool whose primary runs there. Nothing on a disk node is zeroed when an extent is freed. Root on a node also reaches the NVMe/TCP ports, and the back network, where the gateway, etcd and the other agents' ports are. So it can do what the second and the third rows say. |
| Someone holding a disk node's pulled disk | Every block written to the legs on it, the old bytes of its freed extents, and the records of its store, which name each side. Nothing on it is encrypted. |

Only the first row is dnv's promise. The other rows are held back only by
how dnv is deployed. That needs a host network that only the hosts and
dnv's own machines reach, and hosts where a tenant has no root. It needs a
back network that hosts cannot reach, and under Kubernetes a network policy
that keeps the other pods off dnv's machines ([the CSI
tutorial](tutorial_csi.md#keep-other-pods-off-dnv)). And it needs people
you trust as root on the nodes and with the disks. The other rows follow
from the code, which asks for no login and encrypts nothing. No test reads
a pulled disk.

[dnv's scope and known limits](scope.md) says what dnv promises, the data
loss it accepts and what it does not do. It also gives every other known
limit of dnv, with its state and what you can do about it. And it says
what no test runs: several machines on a real network, a power cut, a
machine's reboot, NVMe drives, many pools on one controller node, many
slices with mirrors of two legs or more, and Kubernetes on several
machines. The sizes and the measured times below are not in it. Read it
before you deploy dnv.

**Measured times.** No throughput or latency figure of dnv as a whole is
published. The times below come from the test machine, a WSL2 virtual
machine whose eight cores and memory every process shares. They come from
the test builds of `dnv_tgt`, which carry sanitizers that slow it, and of
the agents. So they show how the steps add up, not what real hardware
does. The timers stood at their defaults: a lease of 4 s, a leg deadline
of 2 s, a margin of 3 s and a gate hold of 10 s.

The smoke test of the cn agent (`integtest/cn_smoke.sh`) ran a pool of one
slice with groups of two legs on three disk nodes. The pool had a primary
and a standby on two controller nodes. The kernel's NVMe/TCP host wrote and
read the volume all the while:

- A planned handover: the host's longest IO took 2.4 s. The host's paths
  were sampled every 100 ms, and no sample saw every path inaccessible. The
  host was connected by hand and followed no discovery log, so it kept its
  path to the old primary.
- A takeover after a kill of the primary's `dnv_tgt`: 8.4 s from the kill to
  the new primary's path optimized. That includes its wait of one lease and
  the margin, 7 s. The test itself noticed the kill within 0.7 s, so the
  figure leaves out the worker's detection.
- A pool's first start after its create: 8.1 s from the request to the
  primary serving, its wait of one lease and the margin included.
- A restart of the cn agent: the host's IO went on, its longest IO 0.01 s.

The smoke test of the dn agent (`integtest/dn_smoke.sh`) runs two disk nodes
in one `dnv_tgt`. The kernel's NVMe/TCP host is connected to a leg of each,
in the place of a primary. The test also runs a third disk node with no
leg. It makes that node's disk fail its reads, so that its disk row reads
in error and then OK again. The figures are of the first two:

- A restart of a dn agent: the IO to its leg went on, its longest pass of an
  8 MiB write, a flush and a read 0.05 s.
- A kill and restart of the machine's `dnv_tgt`: the host's connections to
  the two legs came back 3.3 and 4.4 s after the kill. They came back with
  the data the host wrote before it. In a pool, the primary's mirrors serve
  on their other legs meanwhile.

Under the worker a takeover after a crash adds the worker's detection and
the demotion's hold. The worker checks each primary every 2 s. It starts
the takeover once the primary has been unhealthy for its threshold of 4 s
over two check rounds in a row. It starts it at its next pass, which also
comes every 2 s. Then it waits for the old primary's demotion, 3 s at
most, before the fence round. The new primary waits its lease and margin,
7 s. An estimate from these timers, at the defaults, for the two kinds of
crash:

- A controller node whose machine is down: the worker's checks get no
  answer. Each counts as missed only once it has waited one check
  interval. So the takeover starts about 6 to 10 s after the machine goes
  down. The dead primary never reports its demotion, so the hold lasts its
  3 s. The hosts' IO pauses about 16 to 20 s.
- The controller node's `dnv_tgt` alone ends: its agent still answers each
  check at once, with error rows. So the takeover starts about 4 to 8 s
  after the process ends. With the hold's 3 s at most, the hosts' IO
  pauses about 14 to 18 s. It pauses less when the old primary reports its
  demotion before the hold ends.

The fence round and the parts of the new primary's build that outlast its
wait add to both. [The scope page](scope.md#8-waits-a-host-can-see) gives
the same parts. The end-to-end suite's cases log the pause of every failover
they run, and none fails on its length. Any takeover after a crash starts
the mirrors unclean. So each mirror compares every region that holds data
across its legs before its first read there. The pool reads slower until
that ends, which takes hours on a large pool.

**Sizes.** The limits dnv enforces. The Go unit tests hold each limit
against fakes of the programs around the one they test, its value
accepted and the next refused. The agents' unit tests bring a disk node to
one side more than a disk node holds, and a controller node to one cntlr
more than it holds. They also build a pool of the most slices with the
default count of data groups, every group a mirror of three legs. They run
on a stand-in for `dnv_tgt`. The agents themselves refuse no count; the
gateway does. The suites on the test machine stay far below most limits,
and no run measures dnv at scale.

| Limit | Value | Default |
|---|---|---|
| Disk nodes per cluster | 1024 | — |
| Controller nodes per cluster | 1024 | — |
| Storage pools per cluster | 4096 | — |
| Slices per pool | 1 to 32 | 1 |
| Cntlrs per pool | 1 to 4 | 2 |
| Legs per group | 1 to 3 | 2 |
| Data groups per slice, the pool's ceiling; one metadata group per slice | 1 to 255 | 4 |
| Cntlrs per controller node | 256 | — |
| Sides per disk node | 1024 | — |
| Leg subsystems per disk node machine, shared by all its disks | 4095 at the shipped subsystem limit | — |
| Thin devices per pool | 1024 | — |
| A volume's size | at most the pool's slices x the data groups a slice may hold x one data group's data size | — |
| Subsystems per pool; namespaces per subsystem; hosts per subsystem | 4; 4; 8 | — |
| Clones; transfers; migrations per pool | 64; 4; 4 | — |
| Pieces of a clone's list of the source's written clusters, per source slice | 16 | — |
| Extent size, a power of two | 64 MiB to 1 GiB | 1 GiB |
| Store cluster, a power of two below the mirror's region | 1 MiB to 32 MiB | 1 MiB |
| Mirror region, the unit of its copies and compares, a power of two above the cluster | up to 64 MiB | 8 MiB |
| Stripe unit, a power of two, times the slice count at most 4 MiB | 4 KiB to 1 MiB | 1 MiB, halved until it fits |
| Metadata room of a slice's store, in pages per hundred clusters of the slice's largest size | 1 to 100 | 10 |
| Clusters a slice's store can grow to, its metadata region and its pool's ceiling of data groups together | 4294967295 | — |
| Failover timers: lease, leg deadline, margin, gate hold, fixed at the pool's create | lease 1 to 20 s; leg deadline at least 0.5 s and, with 0.1 s more, below 11/16 of the lease; margin at least the leg deadline and a sixteenth of the lease plus 0.5 s, at most 60 s; gate hold 2 to 19 s, the lease and the hold together below 30 s | 4 s, 2 s, 3 s, 10 s |
| Controller node budget | one extent to 64 TiB, set once per node: a larger `--capacity` is cut to 64 TiB, one below 1024 bytes counts as unset, and any other one smaller than an extent is refused | 64 TiB |
| Cores of a controller node's `dnv_tgt` | 7 | 1 |

To measure dnv fairly, write the whole volume first. A thin volume returns
zeros for a cluster it has not written, without reading any disk. And its
first write to a cluster zeroes the cluster whole. Then run 4 KiB random IO
over a range of queue depths. Compare the result with the raw disk and with
a plain NVMe/TCP export of the same disk. That tells the cost of dnv's
layers apart from the disk's and the network's.

## Get dnv

0.1, the tag v0.1.0, is the only published release of dnv. It has another
data plane, with no `dnv_tgt`, and these documents do not describe it. It
cannot run the tutorials. A cluster of 0.1 does not upgrade in place to a
build of the repository: its disks are made again, and its data is copied to
a new cluster. So build the repository, below, or use a release after 0.1.

A release is the archive `dnv-<version>-linux-amd64.tar.gz` and the file
`SHA256SUMS` on the GitHub release of its tag. Download both into one
directory, then check and unpack:

```
sha256sum -c SHA256SUMS
tar xzf dnv-<version>-linux-amd64.tar.gz
```

No test runs these two steps on a published release.

The archive unpacks to one folder, `dnv-<version>-linux-amd64`. It holds
`dnv_tgt`, the six Go programs, the `LICENSE` file and the
`THIRD_PARTY_NOTICES` file. That file holds the licenses and copyright
notices of SPDK, DPDK and ISA-L, which are built into `dnv_tgt`. The folder
also holds the `deploy/` directory: the systemd units of the programs, the
examples of their settings, `dnv_tgt`'s start-up configs and the node
preparation script, the firewall example, the host's module list, and the
CSI driver's image recipe and manifests.

To build from the repository, clone it where it will stay. The six Go
programs need Go 1.26.5 or newer and land in `bin/`:

```
git clone https://github.com/distributed-nvme/distributed-nvme.git
cd distributed-nvme
make build
```

`dnv_tgt` builds on an x86-64 machine with AVX2 that runs Ubuntu 24.04 or
26.04, with network access to github.com and a few GB of free disk. The
first command installs the build's packages through sudo. The second
clones SPDK v26.09 into `dataplane/` and builds it, which takes a while.
The third links the product build of `dnv_tgt`, the one a release ships,
to `dataplane/build-rel/product/bin/dnv_tgt`. A built SPDK tree cannot be
moved, and the build runs no SPDK program. In a clone at a tagged commit,
`make release` then puts that `dnv_tgt`, the six Go programs, `LICENSE`,
`THIRD_PARTY_NOTICES` and `deploy/` into the release archive under
`_out/`. The hosted CI's release job runs these steps in a fresh clone, and
builds the archive twice to check that both builds give one checksum.

```
dataplane/scripts/install-deps.sh --yes
dataplane/scripts/bootstrap.sh --release-only
make dataplane-release
```

`dataplane/` is the data plane's own folder, with its own build, tests and
documents: `dnv_tgt`, dnv's copy of SPDK's logical volume store, the five
modules, and the suites that run them.

Each Go program prints its version with `--version`, such as `dnv-agent
--version`, and logs it when it starts. `go version -m <binary>` prints it
too. Go stamps the version from the nearest folder, at or above the
build's, whose `.git` is a directory. So a build in a git worktree carries
the commit of the clone whose folder holds the worktree, when one does.
`dnv_tgt` answers its version, the version of its calls, SPDK's version
and its build to its agents. The agents refuse a version of the calls they
are not built for. `dnv-agent` also refuses a `dnv_tgt` that is not the
product build, such as the test build the suites run. The node check
prints the version and the build of the running `dnv_tgt`.

etcd is not in the archive. Fetch etcd v3.6.14 for linux-amd64 from
https://github.com/etcd-io/etcd/releases/tag/v3.6.14, the file
`etcd-v3.6.14-linux-amd64.tar.gz`, and put its `etcd` binary beside the dnv
binaries, where the tutorial expects it.

Then read [dnv on one machine](tutorial_all_in_one.md), a whole dnv system on
one Linux machine with a host connected to a volume. Also read [dnv under
Kubernetes on one machine](tutorial_csi.md). It adds a one-node Kubernetes,
and gives a pod a dnv volume through the CSI driver. A pod is the
Kubernetes unit of one or more containers. dnv is released under the MIT
license: [LICENSE](../../LICENSE).
