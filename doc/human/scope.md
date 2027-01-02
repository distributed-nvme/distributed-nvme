# dnv: scope, promise and known limits

## How to read this document

This document says what dnv promises, what loss it accepts, what it does
not do, and every limit known of it, with its state. It has two readers.
The first is a person who runs dnv or builds a service on it. The second
is the LLM that implements dnv. The LLM follows this document as it
follows the design documents. Section 11 says how.

The words are those of [the core glossary](core_glossary.md). Any other
project word is explained where it first appears. The sentences are short
on purpose.

Every known limit has a state:

- **accepted**: dnv keeps the limit by design. The entry says why.
- **known issue**: a defect, or a requirement that dnv does not check,
  which dnv knows of and keeps. The entry says what it costs and how to
  keep clear of it.
- **not built**: dnv does not have the feature or the fix. The entry says
  what a user sees instead.
- **not run**: no test run shows the case. The entry says what it rests
  on: dnv's code, or the code of SPDK, the Storage Performance Development
  Kit, on which dnv's data plane is built.
- **procedure written**: an operator handles it by hand. The entry links
  the steps.

An entry can have more than one state, for example "known issue, not
run". An entry leaves this document once its fix is built and tested. An
entry marked "Silent" is a case in which no error shows to the host.

**The tests an entry names.** An entry that a test shows names the suite
and the case. A suite is a test script that drives the real programs, and
a case is one scenario of it. The suites this document names:

- the end-to-end suite: the whole system, with the control plane, the
  agents, the `dnv_tgt` processes and two hosts; its cases `smoke`, `ops`,
  `copy`, `react` and `cutoff` run on every run, and `many`, `legs3`,
  `upgrade`, `reboot` and `soak` only when named; the automated pass names
  all but `soak`;
- the lab: the data plane's own suite, which drives the agents and their
  `dnv_tgt` processes from a scripted control plane, one case for each
  feature, such as `takeover`, `leg_repair` or `clone`;
- the consistency campaign: a suite that puts one fault into the data
  plane under a load that keeps a journal of its writes, and then checks
  that no write the host saw complete is lost and that no block reads
  older data than it held; its scenarios are cases such as `primary_kill`,
  `all_kill` and `dn_kill`;
- the Kubernetes suite, which runs the CSI driver under a Kubernetes of one
  machine.

Unit tests also run the rules of the agents, the worker and the gateway,
on fakes of the programs around them. A suite of scripts, the conformance
suite, holds the agents' stand-in for `dnv_tgt` to the answers of the real
program, call by call, a restart of the program among them; what the
stand-in plays with nothing to compare it to, such as a leg's connection
to its disk node while it reconnects or a damaged record, is listed with
the suite.

**What no test runs.** Every suite runs on one test machine, where each
node is a set of processes. So no test shows several machines on a real
network, a power cut, or a reboot of a machine: a kill of every process of
a node stands in for it, and a kill keeps what the machine's kernel took,
so the loss of what a drive's volatile cache held is not shown either. No
test runs a host on a newer kernel series than the test machine's. No test
drives an NVMe drive through SPDK's own NVMe driver, the `pcie` disk kind
of a disk node: the test machine has no NVMe drive and no IOMMU, so that
kind runs in unit tests only, the probe of such a drive and the read of its
volatile write cache among them. No test runs the systemd units of the
install kit: the suites start each `dnv_tgt` themselves, and the tutorial
suite runs the node preparation script by hand, so the units' restarts and
their order, the order of `dnv_tgt` against the network among it, are not
shown. No test runs eight to sixty-four pools on one
controller node, thirty-two slices with mirrors of two legs or more, a run
of many hours, or Kubernetes on several machines. State: not run.

Sizes, measured times and the table of enforced sizes stay in
[the introduction](introduction.md#status-and-limits). This document
links to them.

## 1. What dnv is

dnv is a distributed block storage system. It takes the raw disks of disk
nodes and joins them into storage pools. Controller nodes run the volume
logic: thin provisioning, striping over slices, a mirror of one to three
legs for each group, snapshots, clones and the move of a leg to another
disk node while it serves. Hosts reach their volumes over NVMe/TCP. A host
joins its paths to a volume with the kernel's native NVMe multipath. ANA,
the NVMe way of saying which path serves IO, points the host at the
primary.

The data plane of a machine is `dnv_tgt`, a program built on SPDK that
runs storage in user space, on cores and hugepage memory of its own. A
machine runs one `dnv_tgt` for each of its roles: one for all its disk
nodes, and one for its controller node. On a disk node, `dnv_tgt` keeps a
store on the disk, SPDK's logical volume store, holds each side in it and
exports each side over NVMe/TCP to the pool's primary. On a controller
node, the primary's `dnv_tgt` connects the legs and mirrors them, keeps a
store of thin volumes on the mirrors of each slice, stripes each volume
over the slices and exports it to the hosts. The mirror, and the other
pieces between the legs and the hosts, are dnv's own modules of
`dnv_tgt`.

etcd holds the desired state. The gateway takes calls and writes the
desired state. The worker watches it, drives the agents and reacts to
faults. The agents on the nodes build each node's data plane in its
`dnv_tgt`, through a socket of the node. The cdc, dnv's discovery
service, tells hosts which paths exist. dnvctl is the command line. The
CSI driver, `dnv-csi`, connects Kubernetes through CSI, the Container
Storage Interface, the API through which Kubernetes creates and mounts
volumes. It makes one storage pool for each Kubernetes volume and connects
the volume on the node where a pod, the Kubernetes unit of one or more
containers, uses it.

dnv is meant to be the data plane of a multi-tenant block storage service,
for example behind Kubernetes or OpenStack Cinder. dnv knows no tenants.
The service above it authenticates its users. That service decides which
pools, subsystems and hosts serve each user.

## 2. What dnv does not do

| Absence | For good, or not built |
|---|---|
| Authentication of users. Encryption on the wire or at rest. | for good: the service above dnv and the network own them |
| A login of hosts with keys, NVMe's in-band authentication, and host reservations, NVMe's way for several hosts to share a namespace under locks (a host that sends them is answered: section 5.4) | not built |
| Backup of volume data | for good |
| QoS, an IO rate limit per volume or per pool | for good |
| Redundancy other than a mirror of one to three legs | for good |
| Platforms other than Linux on x86-64 processors with AVX2 | for good |
| Metrics, health endpoints of dnv's own programs, and alerts | not built |
| Growing a volume | not built; Cinder and Kubernetes ask for it |
| Reverting a volume to a snapshot | not built; Cinder asks for it. A way by hand shows the snapshot's data to the hosts under the volume's namespace: park the namespace, which sets it aside so that it serves no IO, point it at the snapshot with `dnvctl ns set-dev`, and resume it ([the operations doc](operations.md#park-a-namespace)); the end-to-end case `ops` runs these steps. It is not a revert in place: from then on the hosts read and write the snapshot, and the volume stays beside it, unchanged, until a namespace points at it again or it is deleted |
| Changing a pool's thresholds, its failover timers or the cluster's check intervals after creation | not built |
| Changing a controller node's budget, the pool space it may serve, after creation | not built |
| Changing a node's location after creation | not built; empty the node, delete it and create it again ([the operations doc](operations.md#remove-a-node)), and use a disk node's disk again as [the operations doc](operations.md#reuse-a-disk-from-an-old-node) says |
| Upgrading the Go programs one node at a time | not built; every Go program of an etcd installation is upgraded at once, while each `dnv_tgt` keeps serving. `dnv_tgt` itself is upgraded one machine at a time ([the operations doc](operations.md#upgrade-dnv)). Not run: no test upgrades a running cluster from one build to another (section 7) |
| An upgrade to a release that changes the version of the calls an agent sends its `dnv_tgt`, its API version, while the data plane serves | not built; an agent accepts exactly the API version it was built for, so each new agent refuses its machine's running `dnv_tgt` and builds nothing until that `dnv_tgt` is replaced too. Until then no failover, repair or planned handover runs through that machine's agents, so the usual order, the Go programs first and then `dnv_tgt` one machine at a time, does not work. Such a release says so in its notes and gives its own steps ([the operations doc](operations.md#upgrade-dnv)). Unit tests run the agent's refusal; the rest is read from dnv's code, not run |
| Upgrading a cluster of release 0.1 in place | not built; 0.1 has another data plane, so its disks are made again and its data is copied to a new cluster ([the introduction](introduction.md#get-dnv)) |
| Transports other than NVMe/TCP | not built |
| Disks of logical blocks other than 4096 bytes, or 512 bytes through dnv's adapter, which shows such a disk as one of 4096-byte blocks | not built; the dn agent refuses any other disk ([the introduction](introduction.md#requirements)) (section 5.1 says what the adapter does not give) |
| Volumes of 512-byte logical blocks | not built; every volume shows hosts 4096-byte blocks |
| More than one primary per pool | not built |
| cdc: host registration and mDNS discovery | not built |
| A login to an etcd that asks for a password or a client certificate | not built |
| CSI driver: volume list, snapshots, expansion, access from several nodes, and pools that several volumes share | not built |
| Growing a slice's metadata region, the part of the slice's store that holds the records of its volumes and snapshots | not built; the region is sized when the pool is created, for the most data groups a slice may get, so a slice holds a bounded number of volumes and snapshots: at the defaults, 25 to 50 snapshots of a volume as large as its pool can grow, in the worst case. The worker warns once 80 % of the region is in use; past it a volume or a snapshot is not made, and a host's write that needs a new page of records fails with Capacity Exceeded, even with clusters free ([the operations doc](operations.md#a-pools-space)) |
| A record on disk of the regions that a mirror's writes in flight touch | not built; a start of a mirror after a crash, as at every takeover after a crash, compares every region that holds data across the legs, and makes each region equal before its first read. The pool reads slower until that ends, which takes hours on a large pool |
| Repairing a bad block of a leg in place, and repairing what a scrub finds | not built; a read or write error on a leg takes the whole leg out of its group while another leg of the group is healthy, and the group runs a copy short until the primary takes the leg back and copies onto it the regions it missed, the failed one among them; a leg whose errors go on is replaced by a repair, which copies the whole leg onto a new one. The group's last healthy leg is never taken out: an error on it does not reach the host as a failed read (section 8). The scrub, a compare of a group's legs that the worker asks for every 30 days by default, counts and reports the regions whose legs differ, space the store never wrote included, and changes none |
| Keeping the old leg after a repair or a migration replaced it | not built; a finished repair or migration frees the old leg's side at once, so no older copy of a group is left to start from when its last healthy leg dies later ([the forced-start guide](operations.md#the-forced-start-guide)) |
| A tool that checks and repairs a store's records while the store is not loaded | not built; a store that does not load stays down until an operator acts (section 6.1) |
| A `dnv_tgt` that sleeps while it has nothing to do | not built; every `dnv_tgt` keeps its cores busy, idle or not |
| Zero-on-allocate, the zeroing of each new block of a volume (section 3), set for one store alone | not built; it is a setting of a whole `dnv_tgt`, on for a controller node and off for a disk node, so a machine of both roles runs two `dnv_tgt` |

"For good" means dnv will not have it. "Not built" means dnv may get it
later. Nothing is planned for it.

## 3. The promise: one pool never reads another pool's bytes

dnv promises the service above it one thing. The data of one storage pool
is never readable from another storage pool. The service itself may copy
data across pools, with a transfer and a clone. That is not a break of the
promise.

**What keeps the promise.** A host reads a volume through a namespace.
Each slice of a pool keeps its volumes in a store on the primary, SPDK's
logical volume store, which lays the slice's space out in store clusters,
blocks of 1 MiB by default, and gives a volume a store cluster the first
time the volume writes in it. A volume is thin: a store cluster the volume
has not written reads as zeros, whatever the disks hold there. The
controller node's `dnv_tgt` writes zeros over each new store cluster,
whole, before the write that takes it completes. This is zero-on-allocate.
So the old bytes of a freed extent never reach a host through a volume.

Nothing on a disk node is zeroed. A freed extent goes to a side of another
pool with the bytes it holds. Three places alone are written before use:
the mirror's create writes its own record at the start of each leg; the
mirror's create also writes zeros over the first megabyte of each leg's
data area, where a new slice's store record goes, so that a new slice
never takes what an old pool left there for a store of its own; and a
store's create writes zeros over the store's own metadata region. A leg
that a repair or a migration adds gets its data through the primary,
copied from the group's healthy legs, so every copy holds each store
cluster that the store has written.

The end-to-end suite shows this at its setup: the disk nodes' image
files hold a planted pattern, a host reads the new volume whole as zeros,
and, on the test build of `dnv_tgt`, a raw read of each data side on its
disk node still finds the pattern at the side's end, where nothing is
written before use. The lab's case `clone` checks that
the parts of a clone that its source never wrote read zeros and take no
space. The lab's case `crafted_store_image` builds a new pool over disk
space where a deleted pool's volume had written a forged store record at
every 4 KiB: the new slice's store is created fresh, and no controller
node's `dnv_tgt` stops.

**What the promise does not cover.**

- **The network and root are trusted.** dnv checks no user. A host is
  known by its NQN alone, and a host can claim any NQN. Root on a host
  can claim the NQN of another host and read and write that host's
  volumes. The promise does not cover that, so keeping tenants apart also
  needs hosts on which no tenant has root. All traffic is plain text. Root
  on a node can read the old bytes of a recycled extent from a raw disk or
  from a leg. A disk node exports each leg to one host NQN, the pool's
  primary's, which anyone who learns it can claim, so anyone who reaches a
  disk node's NVMe/TCP port can read and write legs. Anyone who reaches an
  agent's port can send it a desired state, one that removes the node's
  sides or cntlrs, or that hands a pool's legs to a host of the caller's
  choice. dnv's programs log in to etcd with no password and no
  certificate, so etcd must accept such clients and stay on the trusted
  network. Deploy dnv on an isolated network you trust, where hosts reach
  only the controller nodes' NVMe/TCP ports and the cdc. State: accepted.
  Procedure written: [the operations doc](operations.md#the-networks), the
  document of procedures an operator follows by hand, says who connects to
  whom and gives a firewall example, `deploy/nftables/dnv-filter.nft`, with
  a unit, `deploy/systemd/dnv-filter.service`, that, once enabled, loads it
  at boot before any dnv program starts. Not run: the suites run every
  role on one test machine, over its loopback, and none loads the example.
- **In Kubernetes every pod reaches dnv's ports.** Every pod reaches the
  gateway, the agents, etcd, the cdc and the NVMe/TCP ports through its
  machine's network. Only the operator's firewall rule blocks it, or a
  network policy, a Kubernetes record that limits the connections of the
  pods of one Kubernetes namespace, which the cluster's network software
  enforces. The trust dnv puts in the network is then trust in every pod.
  The CSI driver ships an example policy,
  [`deploy/networkpolicy.yaml`](../../deploy/networkpolicy.yaml), that keeps
  the pods of a Kubernetes namespace off every address of the dnv machines;
  a Kubernetes namespace without it, or a pod on its machine's own network,
  still reaches them. State: procedure written, [the CSI
  tutorial](tutorial_csi.md#keep-other-pods-off-dnv). Not run: in the
  Kubernetes suite every dnv program listens on the test machine's
  loopback, which no pod's network reaches, so a policy has nothing to
  close.

**Steps of an operator that can break the promise.**

- **A forced start from older legs restores one group, not the pool.** A
  forced start is an operator's start of a group's mirror from legs the
  operator names, when the mirror will not start by itself because a leg
  that its newest record calls healthy is gone. Each group is a mirror of
  its own under its slice's store, so the pool's other groups stay as they
  are. In a data group, a store cluster rewritten since the named legs left
  the mirror reads their older bytes, and a store cluster first given out
  since reads what those legs hold there: bytes the store never wrote there,
  possibly another pool's. In a slice's metadata group, the group that holds
  the store's own records, the records go back to that time, over data
  groups that kept their newer writes: a store cluster given out since reads
  zeros, one freed and given out again since reads what another volume wrote
  there later, and a volume made since is lost, which the primary reports as
  an error. None of these reads shows an error. A forced start can also name
  a repair's or a migration's new leg whose copy never ended, with the
  override `copy-target`; hosts then read, over the regions the copy never
  reached, whatever that leg's disk holds there, possibly another pool's
  bytes, with no error. State: accepted, since the operator asks for it and
  passes each refusal of the start by name (section 5.2). Procedure written:
  [the forced-start guide](operations.md#the-forced-start-guide) says which
  leg to choose, how `dnvctl group inspect` shows each leg's record and what
  the start would leave out, and what an older copy costs. The lab's cases
  `md_forced_start` and `data_forced_start` and the end-to-end case `react`
  run a forced start from the leg that holds the data.
- **A transfer shows its volume to every host it lists.** A transfer
  exports a volume of its pool, read-only, to the hosts its create names,
  meant to be the controller nodes of the pool that clones it. For a clone
  in the same cluster the worker lets those controller nodes in by itself;
  for a clone in another cluster the operator lists them by host NQN
  (`dnvctl xfer create --hosts`). A host listed by mistake reads the
  volume. State: accepted, as the service above dnv chooses what it
  copies. Procedure written: [the operations
  doc](operations.md#move-a-volume-to-another-pool) says which host NQNs
  to list. The lab's case `transfer` checks that a transfer admits the
  hosts it names alone.
- **A controller node that holds a cntlr of each of two pools that share a
  subsystem's NQN builds the subsystem for one of them.** The move of a
  volume to another pool asks for the same subsystem NQN in both pools,
  and a controller node's `dnv_tgt` holds one subsystem for each NQN. So
  one of the two cntlrs builds the subsystem and keeps it as it built it:
  the one whose subsystem the node already holds, else the first by pool
  and cntlr. The other builds nothing under that NQN, and its row reads an
  error that names the sharing, so the worker replaces it once it has
  been unhealthy for `cntlr_unhealthy`, the pool's threshold after which
  an unhealthy cntlr is replaced, 600 seconds by default. Until it moves,
  the hosts of its pool have no path through that node. The gateway
  refuses a second subsystem of one NQN in a cluster unless asked for it,
  a third one in any case, and the second while a controller node holds a
  cntlr of both pools, and the choice of a controller node for a new cntlr
  keeps such cntlrs apart. So the case comes from two subsystem creates of
  one name in two pools at the same moment, which the gateway does not
  see. State: accepted. Procedure written: [the operations
  doc](operations.md#move-a-volume-to-another-pool) moves one of the
  cntlrs first. The lab's case `host_acl` runs two pools that name one NQN
  in one controller node.

**A known defect that can break the promise.** A disk node's store holds
the sides of every pool that has a leg on its disk. At each orderly stop
of its `dnv_tgt` the store saves the lists of what it uses, and its next
load takes them as read, with no checksum. A damaged list can give a side
made later an extent, or a page of the store's records, that a side of
another pool holds: the two pools then write over each other's data there
and can read each other's bytes, with no error. Its entry is section
5.1's "A store's load trusts the lists it saved": a known issue, read from
dnv's code and not run.

## 4. Data loss dnv accepts

dnv accepts data loss in three cases, and where an operator asks for it,
as with the forced start of section 3 and the wipe of a held leg of
section 5.2. Any other data loss is a defect, unless section 3 or 5 marks
it accepted and gives the reason. Section 5 lists the data-loss defects
known.

1. **Every leg of a group is lost for good.** A pool's groups have one,
   two or three legs, the pool's leg count. No disk node holds two legs of
   one group, and a new group never has two legs in one location. A node's
   location is the host name of its machine unless the operator names
   another, so the legs of a new group sit on different machines when
   every machine has a host name of its own. That does not hold for the
   disk nodes of one machine created before and after a rename of the
   machine, or for an agent in a container with a host name of its own,
   which reports the container's name: two disk nodes of one machine can
   then hold two legs of a new group
   ([the operations doc](operations.md#choose-a-nodes-location)). The
   other way round, machines that report one host name, as machines made
   from one disk image often do, count as one location: dnv then keeps a
   group's legs off all of them but one while another location has room,
   and refuses a pool that needs more locations than it counts. Losing
   fewer disk nodes than a group has legs never loses a group. Losing
   every leg of one group loses that slice's store, and every volume is
   striped over all slices, so the whole pool's data is lost. A repair
   finished between two losses restores the redundancy. So a pool of two
   legs survives the loss of any one disk node, and a pool of three legs
   the loss of any two, but not every loss of as many disk nodes as a
   group has legs. A group of three legs that loses two gets them back one
   after the other, each copied from the leg left; the end-to-end suite's
   `legs3` case loses two legs of a group of three and requires both
   repaired in turn. The sets of disk nodes whose loss does it are at most
   the pool's group count, one for each group. For two random failures
   among N disk nodes, in a pool of two legs, the chance is at most that
   count divided by N(N-1)/2. A machine counts as all its disk nodes at
   once: one `dnv_tgt` serves every disk node of a machine, so a stop of
   that `dnv_tgt` takes every leg of the machine out until the controller
   nodes take the legs back.
2. **A pool of one leg loses a disk or its disk node.** Each group has one
   leg there, and the pool's data is gone. No repair exists for such a
   leg, since no other copy holds its data. A migration can move a side
   that still reads but is sick: the primary copies the leg onto a new leg
   on another disk node. An operator must start that migration. Until its
   copy is whole, the old side is still the group's only whole copy, and
   its loss loses the group.
3. **A clone loses its whole source before the copy is whole, or its whole
   destination pool.** A clone serves its volume at once and copies the
   source in the background. With the source gone, the copy stops. A host's
   read of a part not copied waits, and then fails with a path error; the
   parts copied keep serving while the clone's store stays loaded. A
   failover, a restart of the controller node's `dnv_tgt`, or a step of the
   pool's level down to `NO_STORE` and back, while the source cannot be
   reached, loads the store again without the source, and the whole clone
   volume, the parts copied included, then serves no IO until the source is
   back. A source lost for good leaves the parts not copied lost, and a
   clone opened without it serves nothing. With the destination pool gone,
   every write since the hosts moved over to it is lost, since the source
   took no write once its namespace is parked for the move.

Three more things belong with case 1:

- **With too few machines, a repair or a migration can put two legs of a
  group on one machine.** The new leg of a repair and the new side of a
  migration keep out of the locations the group holds only while another
  location has a disk node with room. When none has, they go to a disk
  node in a location the group already holds, and that machine's loss, or
  a stop of its `dnv_tgt`, then takes both legs. A new cntlr can share a
  machine with another cntlr of its pool the same way. State: accepted;
  have more machines with free space than a group has legs. The
  end-to-end suite runs as many disk-node machines as a group has legs, so
  the repairs and migrations of its cases `copy` and `react` place their
  new legs this way.
- **A machine that holds both the primary and a leg of a group stops the
  pool when it stops.** The create of a pool keeps the legs out of the
  first primary's location only when it can, and a failover makes a
  standby the primary wherever the legs are. When one machine holds the
  primary and a leg and stops, the primary records no failure of that leg,
  so the group's newest record still calls the leg healthy, and the mirror
  will not start without it. The new primary then waits, and the pool with
  it, until the machine comes back or an operator forces a start from the
  other legs ([the forced-start guide](operations.md#the-forced-start-guide)).
  State: accepted. Read from dnv's code; not run.
- **A group whose every leg goes away at once loses no write the host saw
  complete.** On a switch reload, or a stop of every disk node of a group,
  every leg of the group goes at once. The mirror never fails its last
  healthy leg. A write that fails on every leg goes up to the namespace's
  gate, the part of each namespace on the primary that can hold or fail its
  IO: the gate holds it for the pool's gate hold, 10 seconds by default, and
  then fails it with a path error, so that the host's multipath tries it
  again on another path or holds it. The primary's own check lets the held
  IO go on within about a second once the stack below answers again. The
  mirror makes the region of that
  write equal across the legs before it is read again. The primary's mirrors
  serve only for the pool's lease, 4 seconds by default, past the last
  answer of their legs, so a cut longer than the lease stops them and the
  pool fails over, and the new primary starts the group once its legs are
  back. The mirror also fails a leg that leaves a write unanswered for the
  pool's leg deadline, 2 seconds by default, when another leg is left. The
  end-to-end case `react` cuts every disk node of a group's legs: a cut
  shorter than the leg deadline and the lease fails nothing, and the longer
  cuts fail no host write and end with every group whole. Through every
  cut a writer on the host also writes to parts of the volume never
  written before, and every write it was told complete reads back. A cut
  shorter than the lease can still fail the pool over: TCP waits longer
  before each new try to send what the cut dropped, so the legs stay
  silent past the cut's end. The case's cut of 3 seconds, under the
  default lease of 4, is checked: it fails the pool over once at most, no
  host write fails, and where nothing fails over, the gate passes IO again
  and has failed none at the end of its hold. The consistency campaign
  checks that no such write is lost
  when the primary loses every disk node past the lease (scenario
  `dn_cut`) and when every node dies at once (scenario `all_kill`). State:
  accepted.

**An error is not a loss.** A write that fails with an error is not a data
loss in the sense of this document. The application knows. Two cases:

- **A pool runs out of space.** Auto-grow, the worker's reaction that adds a
  data group to a slice once the slice's store passes the pool's mark of
  use, half full by default, does its best and no more. A grow fails when it
  finds no disk node with room, when one of the pool's controller nodes has
  no budget left for the new group, or when the slice already holds the most
  data groups it may, 4 by default. A grow also waits, and no later grow of
  the slice runs, while its new group is not ready, as when its disk node
  does not report the new side ready. The worker takes such a group back by
  itself only when its disk node reads unhealthy. The status read,
  `dnvctl cluster get-status`, lists such a grow once it has waited longer
  than the pool's side threshold, and the operator takes the group back with
  `dnvctl sp withdraw-grow`. Nothing reserves space ahead. A write that
  needs a new cluster of a full store waits in the namespace's gate, with
  every IO of that namespace, for the pool's gate hold at most, while the
  pool can still grow: the grow lands and the IO goes on. When the hold ends
  first the write fails with the NVMe status Capacity Exceeded, and a Linux
  host sends it again up to five times before the application reads "No
  space left on device". Where the store cannot grow any more, its slice at
  its most data groups, auto-grow off, or its data groups already holding
  what the volumes can use, the write fails at once, or, in a pool of
  several slices of which others can still grow, the first such write after
  about a second. The store clusters already written keep serving. A store
  with no free metadata page answers in the same way, since no grow adds
  metadata pages: a write that needs a new page of the store's records, as a
  volume's first write into a range that no such page maps yet, 512 MiB at
  the default store cluster, fails with Capacity Exceeded even with clusters
  free. Snapshots, and the writes that make a volume differ from them, use
  those pages up (section 2). No reaction cures that: auto-grow adds data
  clusters, never metadata pages; delete snapshots or volumes of the slice,
  or move the volumes to a new pool. A pool of the CSI driver starts small
  and grows by one data group at a time, so a fast writer meets these
  waits. Under the CSI driver the cluster
  can be over-committed. `dnvctl cluster get-capacity` says what the cluster
  can still give pools and which limit it reaches first ([the operations
  doc](operations.md#the-clusters-capacity)), and `dnvctl sp inspect` how
  full each store of a pool is and how far its volumes overcommit it ([the
  operations doc](operations.md#a-pools-space)). The lab's cases `no_space`,
  `stripe_no_space` and `auto_grow`, the end-to-end case `react` and the
  Kubernetes suite's case `fill` run it. State: accepted. An alert for it is
  not built.
- **Writes wait while a leg stops answering.** The mirror waits for a leg's
  answer up to the pool's leg deadline. Then it resets its connection to the
  leg, records on the group's other legs that the leg is out, and completes
  the write on them. A write in flight when a disk node died waits about
  that long, and no write fails. A leg with no IO is probed once the newest
  IO it answered was sent a quarter of the lease ago, so its death is seen
  within the lease too. Back, the leg is taken into the mirror again and
  gets the regions it missed; gone for good, leg repair replaces it. A
  one-leg group has no other leg: its writes go up to the gate, which
  holds them for the gate hold and then fails them with a path error, its
  primary's mirrors stop at the end of the lease, and the hosts' IO waits
  until the disk node comes back. The lab's cases `leg_deadline` and
  `data_leg_fail_readd`, the campaign's scenario `dn_kill` and the
  end-to-end case `copy`, which kills the machine of a moved leg under a
  host's writes, lose no write. The measured times are in [the
  introduction](introduction.md#status-and-limits). State: accepted.

**What a completed write means.** A volume tells the host that it has no
volatile write cache. So the host sends no flush, and an fsync returns
once the writes it covers are done. A write is done once every healthy leg
of its group holds it, or once the mirror has recorded on the other legs
that a leg misses it; a write that takes a new store cluster is done only
once the store's record of that cluster is on the legs too. So a write the
host saw complete survives a crash of the primary, a failover, and the
loss of any legs of its group but the last. The end-to-end case `react`
kills the primary's node under a host that writes new blocks, each write
followed by an fsync, and every write whose fsync completed before the
kill, or ran at the kill, reads back; the consistency campaign checks the
same after every scenario. This rests on the disk nodes' drives: each must
keep no volatile write cache, so that a write it completes is on stable
media, and must write a 4 KiB block whole or not at all. The node check
reads what each drive reports of its write cache; nothing checks the 4 KiB
write (section 5.1).

## 5. Data loss outside the accepted cases

These cases are known. Each is a known issue unless its entry gives
another state and its reason. A case marked "silent" shows no error to the
host. Cases that keep a pool down without losing data are in section 6.1.

### 5.1 Hosts, flushes and snapshots

A volume reports no volatile write cache, so a host sends it no flush, and
nothing in dnv holds a write back: a write the host saw complete is on
every healthy leg of its group (section 4). A failover loses no such
write. Each disk node takes every host but the new primary off the pool's
legs and confirms this to the worker only once the old primary's
connections there are gone. The new primary takes only the legs whose
confirmation the worker passes on to it, and serves only once a whole
lease and a margin, 3 seconds by default, have passed on its own clock
since, or at once after a planned handover whose old primary stopped its
mirrors in order. And the old primary's mirrors stop serving once their
lease has passed with no answer from their legs, whatever the old
primary's node does. The lab's cases `takeover`, `deposed_primary` and
`planned_handover`, the campaign's scenarios `primary_kill` and
`primary_stop`, and the end-to-end cases `react` and `cutoff` run
failovers under host writes and lose no write.

- **A drive that keeps a volatile write cache, or that can tear a 4 KiB
  write, can lose writes the host saw complete.** Silent. A write is
  done once the disk nodes' drives complete it, and nothing above them
  sends a flush, so the system rests on drives that complete a write only
  once it is on stable media. A drive with a volatile write cache loses
  what that cache held at a power cut, on every leg at once when the legs'
  machines lose power together. The mirror's record at the start of each
  leg and the store's records are written in 4 KiB blocks, and a drive
  that can leave a 4 KiB block half written at a power cut can damage
  them. A disk of 512-byte blocks under dnv's adapter is the one disk
  whose own block size does not give this: such a drive promises to write
  one 512-byte block whole, the adapter sends a 4 KiB write down as eight
  of them, and whether all eight land or none at a power cut rests on the
  drive, on a cloud disk on its provider's protection against torn writes.
  dnv claims no result for a power cut or a crash on such a disk. The node
  check, `dnv-agent check dn`, fails a drive that reports a
  volatile write cache, unless it is run with `--ignore-write-cache`, which
  passes it with a warning; the disk node's agent logs a warning and takes
  the drive. The check reads what the kernel or the drive's controller
  reports, so a drive that reports wrongly, a write cache switched to
  "write through" by hand, and the device under a disk given as a file are
  not seen; a drive of the `pcie` kind that the node preparation has bound
  and no disk node uses yet cannot be read, and is read by hand ([the
  operations doc](operations.md#prepare-a-node)). Nothing checks that a
  drive writes 4 KiB whole. An image file, the kind the tests and the
  tutorials use, is for tests. A drive with no native Write Zeroes command, the NVMe command
  that zeroes blocks without sending zeros, loses nothing, but each first
  write to a store cluster then sends a whole store cluster of zeros to
  each leg: such first writes ran up to ten times slower in a measurement
  on cloud drives without it. State: known issue. Use drives with no
  volatile write cache, or with power-loss protection, that write 4 KiB
  whole ([the introduction](introduction.md#requirements)). The node
  check's run on the test machine fails a loop device that reports a
  write-back cache and passes it with the flag; no test cuts power, and a
  kill keeps what the kernel took.
- **A write that fails can be read back and then read as before.**
  A write that fails on every leg can still have landed on one of them,
  as when the deadline's reset ends it after the disk node wrote it. A
  read sent while that write is in flight can return the new data from
  that leg; the mirror then makes the region equal from another leg, which
  can hold the old data, and a later read returns the old data. The write
  never completed, so no write the host saw complete is lost, but one
  read saw data a later read does not. State: accepted: a failed write
  leaves its blocks undefined until the next write that succeeds, as on a
  plain disk. The consistency campaign counts such a block as undefined.
- **A failed write of a store's records during a snapshot, a clone or a
  snapshot's delete can leave the store wrong.** Silent. dnv builds SPDK's
  store from a copy of its own, with changes, and six ways in which SPDK's
  store mishandles a failed write of its records stay in that copy. Such a
  failure needs a write error from every leg of the slice's metadata group
  at once, during a snapshot, a clone or the delete of a snapshot. Its
  results: a volume and its snapshot can share a store cluster, so that a
  write to one changes the other, and the delete of one frees a cluster the
  other still reads; a delete that reports success can lose a mapping, so
  that the volume's data there is gone; a store can stop loading after a
  crash, its load failing whole; the store's count of free clusters can stay
  too low after a load that follows a crash, which gives early Capacity
  Exceeded errors and a wrong space read until a load after a clean stop
  counts it again; and a load can use memory it has already freed. After a
  failed snapshot, clone or delete, the cn agent marks the store suspect and
  runs no other snapshot, clone or delete on it until it loads the store
  again or the agent restarts. The mark is kept in the agent's memory alone,
  and `dnv_tgt` keeps the store loaded across an agent restart, so a
  restarted agent trusts the store again and runs its next snapshot, clone
  or delete on records a failed write may have damaged. The mark keeps a
  failure from spreading only while the agent runs, and never keeps the
  first one from doing harm. The campaign's scenario `md_error` fails one
  write of the store's records at an allocation, a snapshot, a clone and a
  snapshot's delete and loses nothing, but does not reach these paths.
  State: known issue; not run.
- **A crash inside a snapshot's delete can leave store clusters that the
  snapshot and its volume share.** Silent. A snapshot is a frozen volume in
  the store with the snapshot volume and the origin built over it; when
  only one volume is left over it, the store folds it into that volume.
  A crash of the primary's `dnv_tgt` between the two writes of that fold
  leaves the snapshot in place with all its store clusters, while the
  volume holds some of them as its own: a write through the volume to such
  a cluster changes the snapshot's data, and a later delete of the volume
  frees store clusters the snapshot still reads, which another volume of
  the pool can then take and write. It stays inside one pool. SPDK has the
  same code. The campaign's scenario `merge_kill` kills the process inside
  such a fold and does not reach this moment; a unit test of the store
  reaches it. State: known issue.
- **A store's load trusts the lists it saved, and a discard does not wait
  for a write it races.** Silent. A store closed in order saves three lists
  of what is in use, and its next load takes them as read, with no
  checksum: a damaged list can give one store cluster to two volumes of a
  pool. A disk node's store, which holds the sides of every pool that has a
  leg on that disk, loads the same way after each orderly stop, so there a
  damaged list can give a side made later an extent that a side of another
  pool holds, and the two pools then write over each other's data there
  and can read each other's bytes (section 3), or a page of the store's
  records that another side's records use. A host that discards blocks it
  is still writing can have the late write land in a store cluster that
  another volume of the same pool got meanwhile; a host that discards only
  what it no longer writes, as file systems do, does not meet it. The
  discard stays inside one pool. State: known issue. Read from dnv's code;
  not run.

### 5.2 The forced start

A forced start is the way back when a group's mirror will not start by
itself. The words of this section:

- A leg's record is the mirror's record at the start of each leg: the
  pool's term at the record's write, a generation that grows with each
  change of the mirror, and the state of every leg of the group, healthy
  or out. The term is the number of the pool's current primary: it grows
  at every move of the primary role, and the mirror and the disk nodes
  refuse anything of a lower term. A start takes the newest record among
  the legs it is given, and every leg that record calls healthy must be
  among them.
- A forced start writes its own mark into every later record of the
  group. `dnvctl group inspect` shows each leg's record, and a dry run,
  which asks the mirror itself how it would start and writes nothing: the
  legs a start from the named legs would keep and leave out, the legs the
  mirror refuses by name, and the refusals it meets. The gateway refuses a
  forced start while another cntlr of the
  pool that answers still runs a mirror of the group, and while the dry
  run lists a refusal that the mark does not pass by name, with an
  override: `older-leg` for a leg left out whose record is newer than
  every named leg's, or whose record cannot be read while a record the
  primary does read shows it healthy at a time a named leg was out, and
  `copy-target` for a new leg whose copy never ended (section 3). Each
  override passes no other refusal.
- The primary acts on a mark once, under the new term the mark's write
  gives the pool, and records the try before it. A try the mirror refused
  before it wrote anything is dropped, and the next pass of that term tries
  again; a try that may have written is never made twice. A later forced
  start of a group of the same pool moves every other mark that stands to
  its own new term, and is refused while such a mark would be refused
  itself, as while the mark's group runs.
- The group keeps the term of its last forced start that acted. A later
  start of the group that is no forced start waits while every leg it is
  given holds a record older than that term, so the pool never starts from
  the legs a forced start left out.

The entries:

- **A forced start that leaves out a leg with newer data loses that leg's
  newer writes.** With `older-leg` the start goes on without the leg that
  holds them, and the writes only that leg held are gone, with no error.
  State: accepted: the override is the operator's choice. Procedure
  written: [the forced-start guide](operations.md#the-forced-start-guide)
  says how to find the leg with the newest data first.
- **After a forced start, a group starts only from a leg that carries
  it.** A forced start begins a new line of the group's data, and the term
  the group keeps of it (above) makes the primary refuse an ordinary start
  of the group when no leg it is given carries a record of that term or a
  newer one. Without that rule the legs the forced start left out, coming
  back alone while the legs it started from are away, would start the
  older line, serve it, and later be copied over the forced start's legs
  with no word. The group's row then reads pending and names the forced
  start's term, and the group waits, though older legs are attached,
  until a leg of the forced start is back, or until a person forces a
  start again from the legs that are there, which is a new forced start
  with its own loss (the entry above). State: accepted: the operator chose
  the forced start's line. Unit tests of the mirror and of the agent run
  the refusal, and so does the mirror's harness of fault scenarios on the
  test machine.
- **A forced start can leave out a leg it cannot read, with newer data,
  with no override.** Silent. The dry run refuses a left-out leg whose
  record cannot be read only when something the primary reads shows that
  leg healthy while a named leg was out: a named leg's record, the
  group's mirror on the node, the cntlr's last report of the mirror, or
  what the primary's agent saw of the legs since it started. A named leg
  whose own record still calls every leg healthy, because it went out
  before any record of its own said so, shows nothing. So when the leg
  with the newest data sits on a disk node that cannot be reached, a
  forced start from a stale leg passes with no `older-leg`, and the writes
  only the unread leg held are lost, with no error. This is likelier after
  a failover or a restart of the primary's agent, since the new primary
  holds no report of the mirror and the agent's memory of what it saw is
  gone. State: known issue. Procedure written: [the forced-start
  guide](operations.md#which-legs-to-start-from) has the disk node of
  every leg left out brought back, and its record read, before a forced
  start. Read from dnv's code; not run.
- **The wipe of a held leg loses that leg's own forced start.** When the
  mirror refuses to take a leg back as stale, the primary reads the leg's
  record first. A record that carries the mark of a forced start that no
  person has confirmed holds the leg out of the mirror, and the group runs
  a copy short until a person confirms the leg's wipe, `dnvctl group
  confirm-wipe`, or moves its data. The leg may hold the only copy of
  writes made under that forced start. The confirmation wipes it, and the
  mirror copies it whole from the group's other legs. State: accepted: the
  operator asks for it. Procedure written: [the forced-start
  guide](operations.md#the-forced-start-guide). The end-to-end case
  `react` confirms the wipe of the leg its forced start left out, and the
  lab's cases `md_forced_start` and `data_forced_start` run the hold.
- **The hold of a leg with another forced start holds too many legs and
  too few.** Too many: the mirror copies a forced start's mark into every
  later record it writes, those of the legs it adds with a wipe included,
  so after any forced start of a group every later stale leg of that group
  waits for a person. Too few: a leg that another forced start wrote, and
  that comes back after the pool took a newer term in its absence,
  carries a record older than the mirror's own, so the mirror takes it
  back by a full compare, which writes over that other forced start's
  writes, and no one is asked; and a leg that the mirror refuses for
  another reason, such as a record it cannot use, is wiped with no read of
  its record. The first of these needs a second forced start of the group,
  or a group that kept no term of its first one (the next entry): a start
  that is no forced start never starts from the legs a forced start left
  out. Silent, for the legs it lets through. State: known issue. The legs
  it holds run in the lab's forced-start cases; the legs it lets through
  are not run.
- **A group whose forced start's primary is lost before it reports the
  start keeps no term of it.** The group's term of its last forced start
  is written from the primary's report of the start. When the controller
  node that ran the forced start loses the primary role before one report
  of it is read, no later primary reports it: the group keeps no such
  term, its mark stays until the next forced start of the pool moves it or
  a person withdraws it, and a later start from the legs that forced start
  left out is not held back, which loses the forced start's writes when
  the kept legs come back. Silent. State: known issue; not run.
- **A forced start cannot bring back a primary that stood down while the
  pool's level stops the worker's reactions.** When the last healthy leg
  of a group fails under its running mirror, the primary loses the pool's
  lease and stands down: it takes its legs down and builds nothing more
  under its term. From `NO_STORE` down the worker gives the pool no new
  term, and the forced start reads the named leg's record on the primary,
  which no longer holds the leg, so dnv refuses every forced start. The
  group stays down until a person raises the pool's level above
  `NO_STORE`, to a level where the worker's reactions run; there the
  worker gives the pool a new term and the mirror starts from the returned
  leg by itself. State: known
  issue. The end-to-end case `react` runs a forced start on a
  primary that holds its legs; the case above is not run.
- **A wipe can wipe a leg that could come back to its own mirror.** The
  mirror's replace or add of a leg with a wipe overwrites a device whose
  record says it is an out leg of the same mirror. That place in the
  mirror then stays out for good. No data is lost, since the leg is out.
  The agents never do this: they take an out leg back with no wipe, and
  replace a leg only onto a new side. State: known issue; not run.

### 5.3 Transfers, clones and migrations

A migration moves a leg by the mirror's replace on the primary: the new
leg fills from the group's healthy legs, the old leg takes every write
meanwhile, and the gateway refuses the finish until the new leg is whole:
while the group's mirror runs, the primary's report must still show the
new leg healthy and the old leg out of the mirror at the finish, and a
forced start may not name the old leg once the migration is whole.
A cancel before that drops the new leg, and the group keeps its legs. So a
migration loses nothing by itself, but a forced cancel (below) can; for a
pool of one leg, case 2 of section 4 says what its old side's loss costs.
A repair replaces a bad leg the same way. The end-to-end case `copy` runs
a migration, a cancelled migration, a kill of the new leg's machine in the
middle of the copy and a repair, and loses no write; the campaign's
scenario `replace_kill` kills the primary during a copy.

- **A forced cancel of a migration can drop the only whole copy of a
  group.** `dnvctl migr cancel --force` ends a migration that copies while
  the group's mirror does not run on the primary, with no word from the
  mirror that the new leg left it: when the copy had ended, the new leg
  held every write since, and the group then starts only by a forced start
  from an older leg. The gateway refuses it while the primary reports the
  group's mirror running, and its reply states the risk. State: accepted,
  by design. Procedure written: [move a leg to another disk
  node](operations.md#move-a-leg-to-another-disk-node). The gateway suite's
  smoke case refuses it while the primary's stand-in agent reports the
  mirror running and takes it once that agent reports none; the gateway's
  and the cn agent's unit tests check its readings, its refusals and the
  slot the freed leg leaves.

- **A host's discard during a clone's copy is not remembered.** Silent.
  While a clone copies its source, a host's discard of a store cluster the
  copy has not reached frees nothing and is not remembered: once the copy
  reaches it, the store cluster reads the source's bytes, not zeros. A
  write after the discard stays. State: accepted. The lab's case `clone`
  checks both.
- **A source that takes writes while a clone copies it gives the clone a
  mix.** A transfer created with `--auto-suspend` parks the source's
  namespace, so its hosts write no more. Without it, or with the
  namespace resumed before the clone ends, the source's hosts keep
  writing: a store cluster the copy already took keeps the older bytes in
  the clone, and a store cluster the list of the source's written clusters
  marked never written, and written after the read of the list, reads zeros
  in the clone. The gateway answers a read of that list only while every
  namespace of the volume is parked. State: accepted: the operator parks
  the source. Procedure written: [the operations
  doc](operations.md#move-a-volume-to-another-pool). The lab's case
  `transfer` checks that a read of the list is refused until the namespace
  is parked.
- **A clone into a volume that holds data is refused.** The primary
  starts no copy into a volume that holds data in any slice or has a
  snapshot: the clone's row shows the refusal, the volume keeps what it
  holds, and the clone is deleted with force. A namespace of the volume
  made parked stays parked while the clone is refused, `--auto-resume` or
  not; the forced delete lets it serve the volume as it is. Until the
  clone is deleted a planned handover of the pool pauses its hosts as an
  unplanned one does. State: accepted: create the destination volume
  just before the clone, as [the operations
  doc](operations.md#move-a-volume-to-another-pool) does. The end-to-end
  case `copy` has a clone into a written volume refused, and unit tests
  run the refusal on a fake `dnv_tgt`.
- **A clone whose source has another size than its volume is refused.**
  Nothing checks it before the clone is taken: the gateway cannot read a
  source of another cluster. The primary starts no copy, the clone's row
  shows the two sizes, and the volume is built empty. A namespace of the
  volume made parked stays parked while the clone is refused,
  `--auto-resume` or not; the forced delete lets it serve that empty
  volume. Until the clone is deleted with force, a planned handover of the
  pool pauses its hosts as an unplanned one does. State: known issue: the
  check is
  late. The end-to-end case `copy` has a clone into a larger volume
  refused, and unit tests run the refusal on a fake `dnv_tgt`, a
  source smaller and one larger than the volume.
- **A clone deleted with force whose source is gone before the detach can
  leave its volume unusable.** The primary detaches the volume from its
  source before the clone's record goes. If the source vanishes first (a
  source in another cluster, whose transfer this cluster cannot hold) and
  a store of the pool loads again, the slice's lvol opens without its
  source and SPDK refuses to detach it: the volume serves nothing, as case
  3 of section 4 says of a clone opened without its source, and the clone
  stays in deletion until the operator deletes the volume. State: known
  issue. Unit tests run the wait on a fake `dnv_tgt`; the lab's case
  `clone_force_delete` shows a volume left without its source serving
  nothing until its delete.
- **One clone of a source per controller node at a time.** A second clone
  of the same source whose primary is on the same controller node waits,
  with a row that says so, until the first one's connection to the source
  is gone, then copies. That connection goes once the first has detached,
  or, when the first was refused, once the first is deleted, unless a
  one-slice clone of another pool still reads through it, as below. Until
  then its volume serves its hosts nothing. This holds for two clones of
  one pool and for clones of two pools whose primaries share the node.
  Clones whose primaries are on other controller nodes copy at once. A
  clone in mid-copy meets the same wait when its pool's primary moves onto
  such a node, or when that node's `dnv_tgt` restarts and the other clone
  is attached first. Over several slices its volume then stops serving
  until the other clone's connection is gone, which may take as long as
  that clone's whole copy, or longer while a one-slice clone reads through
  it; a delete of it with force waits as long, and so does the delete of
  its transfer. Over one slice its volume goes on serving and copying, read
  through the other clone's connection to the source, while its row still
  says it waits; a source that goes silent is then not reset for it. That
  connection stays after the other clone has detached, so a third clone of
  the source on the node waits as long as this one reads through it. It
  lasts only while the source lets that connection in. A transfer of this
  cluster lets in the cntlrs of each pool that holds a clone of it, so
  when the other clone belongs to another pool, the connection ends once
  that pool holds no clone of the transfer any more, as when its clone has
  copied and gone, or once that pool's cntlr on the node is deleted or
  replaced; a source elsewhere ends it when its operator takes that host
  off. Once the other clone has copied, or its pool's primary has left the
  node, nothing moves that connection to new cntlrs of the source pool
  either, so it also ends when the source pool's cntlrs change and the one
  that serves the source is one it has no path to. Then the copy stops, the
  volume's reads of what it has not copied fail, a read can hold up the IO
  of every volume of that slice (as the entry on an unreachable cntlr of a
  clone's source in section 8 says, with no cntlr left), and nothing moves
  the clone on. A delete of it with force ends it, leaving zeros where it
  had not copied, only while no read is held up so: once one is, the
  delete's detach waits for that read at every try and never gets through.
  A restart of that node's `dnv_tgt`, or a move of its pool's primary to
  another node, ends it either way. State: known issue. Unit tests run the
  wait, a one-slice clone read through another clone's connection, and the
  end of that connection, on a fake `dnv_tgt`.
- **Some inputs of a clone are taken as typed.** Silent. The list of the
  source's written store clusters is optional: without it the clone
  copies every store cluster. With it, the clone maps each piece of the
  list through three numbers of the source pool, its slice count, its
  stripe unit and its store cluster size, which the operator types at the
  clone's create (`--src-slices`, `--src-stripe` and `--src-cluster`), and
  through the slice and the place in the list that the operator types for
  each piece. The gateway checks each number against its limits only, with
  one exception: for a source that is a transfer of the same cluster whose
  pool still exists, it reads the source pool and refuses three numbers
  other than the pool's. With `--src-start-cluster`, the first store
  cluster the list read printed, the gateway works out where in the list
  the piece goes, but the slice and that store cluster are still typed,
  and nothing ties them to the read the piece came from. Nothing checks
  the three numbers for a source of another cluster or outside dnv, the
  slice and the first store cluster of each piece, and a piece placed by
  `--bm-idx`, the number of its part of the list, and `--offset`. One
  wrong number that still passes the limits maps the list onto the wrong
  store clusters: a store cluster the source wrote is skipped, and the
  clone reads zeros there, with no error. State: accepted: a source of
  another cluster can sit in another etcd, which the gateway cannot read,
  and the gateway cannot tell which read a piece came from. Procedure
  written: [the operations
  doc](operations.md#move-a-volume-to-another-pool) gives the numbers
  from `dnvctl sp get` and the place from `dnvctl td get-bm`.
- **A clone's list piece sent twice without its position is stored
  twice.** dnvctl always sends a piece's position, so this needs a program
  that calls the gateway itself and leaves the position out, and sends a
  piece again after its answer is lost. A clone's list is cut into parts at
  fixed places, and each part takes pieces; every later store cluster of
  that part then moves, and the clone reads zeros where the source wrote,
  with no error. State: accepted. The position is optional in the call.

### 5.4 Hosts and the Kubernetes driver

- **A host taken off a subsystem's list keeps a connection that outlives
  the controller node's wait.** Silent. `dnvctl ss set-hosts` takes a host
  off a subsystem's list, and so does a detach, the step of the
  Kubernetes driver that takes a Kubernetes node off a volume's list. The
  cn agent of each controller node of the pool takes the host off the
  subsystem in its `dnv_tgt`, which ends the host's connections, and waits
  for them to go, for two minutes at most. A connection that outlives that
  wait is watched no more: the subsystem's row reads ok while the host's
  path can still be open, and only the agent's log record "cn host's
  controllers remain" shows it. The host cannot connect again. Until that
  connection ends, by the host's own disconnect or by a restart of the
  node's `dnv_tgt` once its primaries are handed over, the host can still
  reach the volume, and two hosts can write it. State: known issue. The
  lab's case `host_cut` takes a host off a list and its IO ends; the
  connection that outlives the wait is not run.
- **A host taken off a list fails its IO only by its own timeouts.** The
  controller nodes end the host's connections and refuse each of its
  reconnects without telling it to stop trying, so a Linux host keeps the
  IO it issues queued and tries again until its controller-loss timeout
  ends the path, ten minutes at the kernel's default, unless the host sets
  a fast-IO-fail timeout, which fails its IO sooner. State: accepted: the
  host's settings decide. The lab's case `host_cut` connects its kernel
  host with a fast-IO-fail timeout of five seconds, and its first write
  after the cut fails within seven.
- **Two Kubernetes machines with the same host NQN defeat the detach.**
  Silent. The Kubernetes driver takes the content of a machine's
  `/etc/nvme/hostnqn` as the machine's name, and puts that name alone on a
  volume's list of hosts. The package of nvme-cli writes the file at
  install, so machines made from one image share it. A detach then takes
  the name off, and the attach to the second machine puts the same name
  back: the first machine connects again and is let in. A lost machine
  that still reaches the controller nodes then writes the file system
  beside the machine the volume moved to, with no error. State: accepted:
  the driver cannot see the other machines. Each Kubernetes machine needs
  a host NQN and a host id of its own, as [the
  introduction](introduction.md#requirements) and [the CSI
  tutorial](tutorial_csi.md) say. `kubectl get csinodes -o yaml` prints
  each machine's node id, which is its host NQN: two machines with one id
  share a host NQN. Read from dnv's code; not run.
- **A late detach of the Kubernetes driver can end a new attach of the
  same machine.** The Kubernetes driver's part that attaches volumes runs
  in two copies, and one leads at a time. When the lead moves, both copies
  can act for a few seconds, and a detach that the old leader began can run
  after Kubernetes attached the volume to the same machine again. The
  detach takes that machine off the volume's list. The cdcs then stop
  listing the volume to that machine, its node plugin, the Kubernetes
  driver's part on that machine, drops every path of it at its next pass,
  and the primary ends the machine's connections. The mount dies under a
  running pod: its IO fails, and the writes it had not flushed are lost.
  State: known issue: no way to fix it is known, since a detach names only
  the volume and the machine. Read from dnv's code; not run.
- **A Kubernetes machine whose host id changes while it keeps its host NQN
  makes no new path.** The kernel keeps one host id for each host NQN
  while any connection carries the pair. A node plugin that starts with a
  new `/etc/nvme/hostid` and the old `/etc/nvme/hostnqn` drops nothing,
  since it reads the cdcs through the connections it already holds; but
  each new connection the machine asks for is refused while its old
  connections hold the old pair. So the machine makes no path to a cntlr
  it did not reach before, such as the new cntlr of a cntlr replacement:
  once the primary moves to such a cntlr and the old primary's path is
  fenced, the pods' IO fails and the writes they had not flushed are lost;
  nor can a new volume be attached on that machine. State: known issue:
  the plugin could refuse to start, as it does under a new host NQN.
  Write back the host id the connections carry ([the operations
  doc](operations.md#a-kubernetes-node-plugin-that-does-not-start)). Read
  from dnv's code and the kernel's; not run.
- **A host outside the requirements is taken silently.** The requirements
  on a host are written in [the introduction](introduction.md#requirements)
  and nothing checks them: native NVMe multipath on, an IO timeout of the
  kernel's default or longer, a host NQN and a host id of its own, and a
  program that follows the discovery log, such as nvme-stas or the
  Kubernetes driver's node plugin. A host with multipath off loses its
  device with the path of a failover; a host whose IO timeout is shorter
  than what dnv holds an IO for, up to the pool's lease and gate hold
  together, fails that IO; and a host that follows no discovery log keeps
  a failed-over primary's path. The Kubernetes node plugin checks its own
  machine's multipath and identity and refuses to start without them; a
  host of any other kind is not checked. State: known issue.
- **A host whose kernel fails IO while no path serves can fail IO at a
  takeover.** During a takeover whose old primary still answers, from the
  end of its lease until the new primary serves, every path of a
  namespace reads inaccessible; so it does while a pool is held at a level
  that keeps no store, and on a host whose only path leads to a deposed
  primary. The host kernels of the tests hold the IO meanwhile. The
  development kernels of Linux 7.4 fail such IO at once, and SPDK's own
  initiator fails it after 10 seconds. A planned handover leaves every
  path inaccessible for a host that follows the discovery log, from its
  drop of the old primary's path until the new primary serves, so such a
  host fails IO there too; a host that keeps the old primary's path is not
  affected (section 8). State: not run: no test runs a host of a newer
  kernel series than the test machine's.
- **A host reservation lives in one controller node's process and is gone
  after a failover.** Silent. A controller node tells hosts that it
  supports NVMe reservations and runs them itself, for each subsystem, in
  its own `dnv_tgt`. The standbys know nothing of a reservation taken
  through the primary, and after a failover, a planned handover or a
  restart of that `dnv_tgt` the namespace has no registrant, so a host that
  a reservation kept out can write again. Do not use reservations on a dnv
  volume. State: known issue. Read from SPDK's code; not run.

### 5.5 Records and tools

- **An etcd restore loses what changed after the backup, and breaks some
  pools.** A restore brings back the desired state of the backup's time
  over nodes that hold what the cluster built since. A disk node frees
  every side the restored state does not name, and a primary removes every
  volume its restored list does not name, so what the cluster created
  after the backup is lost with its data. A pool that grew, or whose legs
  moved, after the backup goes back to its old layout and breaks. A pool
  whose term moved after the backup goes back to the old primary under
  the old term, while the legs' records carry the newer term: the mirror
  refuses a start under a term below the newest on its legs, so the pool's
  groups stay down until a move of the primary role gives the pool a term
  past the newer one. A namespace parked or deleted after the backup
  serves again: when its volume moved to a pool of another etcd, hosts
  reach two copies of one volume. The restore check, `dnvctl cn
  check-restore`, reads, pool by pool, what the restore loses and which
  pools may break, while the agents still hold what they held. State:
  procedure written: [restore etcd from a
  backup](operations.md#restore-etcd-from-a-backup) stops the hosts' IO on
  each pool that may break before any worker starts, and gives the step
  that keeps new objects off the ids of objects made after the backup. The
  end-to-end case `upgrade` runs a backup and a restore with one etcd
  member; a restore of an etcd of several members is not run. A pool whose
  term moved after the backup is a known issue: no step of the restore
  moves its term forward; and when the primary is the same cntlr as at the
  backup, after a forced start, a new term in place or a failover there
  and back, the restore check does not list the pool among those that may
  break, since what an agent tells the check of each pool it holds carries
  no term. That case is read from dnv's code, not run.
- **A disk node that lost its local store takes a fence of an older
  term.** A disk node's agent keeps what the worker told it in files of
  its own, its local store, the term of each pool's fence among it. A
  node that lost them, and whose `dnv_tgt` restarted, holds no term for
  the pool, so it takes the fence of its next request as confirmed once
  the pool's legs on the node have no connection and no other host. Until
  it keeps that fence it has no term to refuse a lower one with: a fence
  of an older term, from a worker that still drives the pool with an
  older view, is taken as well, and its host is let in until a fence of a
  higher term comes. An old primary of that term serves nothing once its
  mirrors' lease has ended, and its agent never serves an old term again.
  When the node's `dnv_tgt` kept running and the pool's primary is still
  connected, the node takes the fence of its next request as a new one:
  it takes that primary off the pool's legs on the node, waits for its
  connections to end, and admits it again. The primary loses those legs
  for a few seconds and its mirrors catch them up. A group goes on serving
  on its legs on other disk nodes; a group with no other healthy leg
  waits for its legs. No write a host saw complete is lost. The step of
  the etcd restore that deletes each agent's local files does this on
  every disk node, for every pool whose term did not move since the
  backup, at once, so all the legs of a group can drop together, and the
  group then waits for them. State: known issue. The dn agent's unit
  tests run the new fence of a primary still connected. The end-to-end
  suite's `upgrade` case, an opt-in case, runs the restore step that
  empties every agent's local files under a running `dnv_tgt` and reads
  a pool's data back after it. No suite checks the drop of the legs or
  IO across it.
- **An agent that starts on older local files acts on them until the
  worker's first round.** Silent. At its start an agent builds again from
  its local files, before the worker can send it anything. Nothing checks
  that the files are as new as the node. They are older when a system disk
  is put back from a backup or a snapshot while the data disks stay, when
  old files are copied into the folder, or when a mount missing at one
  start is back at the next. A disk node's agent then exports its
  sides as the files have them, to the host of the fence the files hold,
  so an older fence lets an older primary in and takes the current
  primary's legs on that node out. A controller node's agent converges its
  cntlrs to the files' requests and takes down what they do not name; a
  volume made since is removed, with its data, when the worker's first
  round has not named it again within the 30 seconds an agent waits before
  it removes something it does not know. The worker's first round, which
  comes as soon as the worker sees the files' revisions differ from the
  ones it wants, ends this, though that round waits while the control
  plane is down. Local files that are missing lose no data: the worker
  then sends every object again. On a controller node they cost service: a
  primary whose files were lost while it served is taken down at its next
  request (section 6.1). State: known issue. Never put an agent's local
  files back from an older copy: delete them instead, as [the operations
  doc](operations.md#prepare-a-node) says. Read from dnv's code; not run.
- **An older request can pass a node's revision check when the agent's file
  of that object does not load.** Silent. An agent refuses a request whose
  revision is lower than the one it holds. At its start it loads its local
  files, and reads a file up to three times, one second apart, while its
  read fails. When the bytes of an object's file were read and do not
  decode, or every read of the file fails, the agent holds no revision for
  that object, and any request of it passes. Two workers can drive one pool
  for a short time at a change of its owner, the worker that drives it, so
  an old owner can still send an older request. On a primary the converge of
  that request removes what the request does not name: a volume made since
  is removed, and its data is gone. On a disk node, an older request of the
  node can free a side whose own file does not load either, with its leg,
  and in a group of one leg its data with it; it never lowers a pool's
  fence. State: accepted. Each case needs a damaged file or a store disk
  that fails its reads, an agent restart and a change of the pool's owner at
  once. An agent writes a file through a temporary file, a sync and a
  rename, so a damaged file means a fault of the store disk. A full fix
  would keep the revisions a second time in a file of their own, which adds
  a second save to every syncup. Read from dnv's code; not run.
- **An older build started after a newer one can lose data.** Silent. No
  program checks which build its peers run, and a build reads only what
  older builds wrote. An older build ignores what a newer one added, and
  keeps it unchanged in a record it writes again, so a rule that such a
  field carries is lost. State: accepted: a downgrade is not supported. An
  agent does check its node's `dnv_tgt` and refuses one of a version its
  build does not know. Not run.
- **A change without a revision token overwrites another operator's
  change.** A revision token is the revision the caller last read, which
  dnvctl sends with `--rev`; the gateway refuses the change if the
  revision has moved since. This loses a change of the desired state, and
  a delete by name can delete a volume that another caller made again
  under that name since the read, with its data. A caller may send the
  token and is then protected. A token taken before an etcd restore can
  match a revision the restored etcd reaches again, so every client reads
  again after a restore. State: accepted, by design. Procedure written:
  the start of [the operations doc](operations.md) says which read gives
  each token and what its refusal means.

### 5.6 Defects of SPDK that dnv keeps

dnv builds `dnv_tgt` on SPDK and on its own copy of SPDK's store code. The
defects below stay in that code. The three of SPDK's store that can lose
data are in section 5.1. The others lose no data in dnv's own steps: most
need a step dnv never takes, and each costs what its entry says where it
is reached. State, for each: known issue; not run, but for the leg taken
back too early, which the lab's case `leg_deadline` can meet.

- **A store's create that fails late keeps its device open for good.**
  When the create of a store fails after its first writes, on a disk or a
  group that fails IO, the half-made store keeps the device under it open,
  so that the device cannot be removed until `dnv_tgt` restarts.
- **A store made with records in blocks larger than 4 KiB overflows a
  buffer.** A load sizes two buffers before it reads the store's block
  size, so a store made with larger blocks writes past them on each new
  store cluster. dnv makes every store with 4 KiB blocks, so it is not
  reached.
- **Store operations that dnv does not use have defects of their own.** A
  full copy of a volume off its snapshot or off a source outside the
  store, a store's rename, a thick volume grown while its records are
  written, and a snapshot of a volume made smaller each have known
  defects: memory written past its end, a store
  cluster skipped by a copy, a device whose removal never completes, uses
  of freed memory, a write held back for a whole copy, and data of a thick
  volume lost. dnv's volumes are thin and never change size, its sides
  never change size, it renames no store and runs none of those copies, a
  snapshot of a volume that still copies from a clone's source waits until
  the copy ends, and the primary takes a clone's volume off its source
  only while every gate that reads the volume holds its IO. dnv does
  change a volume's parent once, when a clone is made into a volume that
  already exists. SPDK's defects there need a host's discard or zeroing of
  blocks (Write Zeroes) across a store cluster's edge during that step,
  which dnv keeps out while its gates hold the volume's IO for the step,
  10 seconds at most, or a failed write of the store's records right after
  it; either can end the controller node's `dnv_tgt`, which its pools meet
  as a crash (section 6).
- **A memory failure or a wrong option at a store's load leaks its device,
  or ends `dnv_tgt`.** A load that fails for want of memory, or for an
  option dnv never gives, keeps the device under the store open, and an
  open of a volume that fails for want of memory can end the process.
- **A stop of `dnv_tgt` with a volume's delete in flight can use freed
  memory.** At the end of a stop, a volume's delete still in flight, or a
  volume's create that fails at its last step, can use memory the store's
  unload freed, and the process can crash at its end. The other stores
  then load after a crash at the next start, which takes longer.
- **The primary can take a leg back a moment too early.** SPDK's NVMe
  driver can report a connection as enabled for a moment during a
  reconnect. A check of the leg in that moment takes the leg back, the
  copy onto it fails at its first write, the leg goes out again, and a
  later check takes it back once the connection holds. It costs a failed
  copy and its error lines, no data.
- **A controller node's `dnv_tgt` out of memory can leave a gate in a step
  for good.** A gate's suspend, resume or release passes from thread to
  thread of `dnv_tgt`, and SPDK allocates a small record for that pass. When
  that allocation fails, SPDK logs it and never ends the pass, so in the
  build a node runs the step never ends: the gate refuses every later step,
  the namespace's IO on that controller node fails with a path error, at
  once or 20 seconds after it reached the gate, and a delete of the
  namespace or a stop of that `dnv_tgt` waits until the process is killed.
  It needs a process whose memory is used up, which then fails in other
  places as well.
- **A clone's source that is no dnv transfer can pause its controller
  node for up to 30 seconds.** When the target of a clone's source adds or
  removes a namespace of the source's subsystem, SPDK's NVMe driver on the
  destination's primary waits for that target's answer to the notice of
  the change, on the thread that serves the connection. A target that
  stops answering right after, as one that hangs, holds that thread for up
  to 30 seconds: on a controller node of one core the node does nothing
  for that time, and the pools whose primary runs there can lose their
  lease and move their primary, which pauses their hosts as an unplanned
  handover does. A dnv transfer never changes its namespace that way, and
  a controller node never waits so on its own `dnv_tgt`.
- **SPDK's error device writes its damaged copy at the start of the
  device.** The error device, a test tool that the tests put under a leg,
  writes its damaged copy of a write at byte 0 of the device below rather
  than in the write. The tests account for it; the product build of
  `dnv_tgt` holds no error device.

## 6. The system comes back alone

The table says what dnv does by itself for each fault, and what an
operator does by hand. The third column gives the wait where a setting
controls it. The settings are the pool's thresholds; the pool's failover
timers, its lease, its leg deadline, its margin and its gate hold
(sections 4 and 5.1); the cluster's check interval and its start hold,
which is how long the worker waits for an agent that is still rebuilding
after a restart, in seconds; and three flags of the worker:
`--vote-interval`, `--vote-grace-time` and `--vote-leave-grace-time`.
Measured times are in [the introduction](introduction.md#status-and-limits).

Two words of this section. A **takeover** is the failover of a primary
that is unhealthy, that the worker cannot reach, or that an operator
disabled while it was not healthy: the old primary has no say, the disk
nodes fence it off the legs, and the new primary serves only once a whole
lease and the margin have passed on its own clock since the fence was
confirmed. A **planned handover** is the failover of a healthy primary
that an operator disables: the old primary holds its hosts' IO in its
gates while it stops its mirrors in order and the new primary is built,
and then turns its path inaccessible, so that the hosts' IO goes to the
new primary's path, which serves already. A host that keeps its path to
the old primary sees no moment with every path inaccessible; a host that
follows the discovery log drops that path at the disable and waits
(section 8).

| Fault | What dnv does by itself | The wait, where a setting controls it | By hand |
|---|---|---|---|
| A disk fails, one leg of a group of two or three legs | The primary's mirror fails the leg at its first IO error, or once an IO to it waits past the pool's leg deadline, records on the group's other legs that the leg is out, and goes on with them; no write fails. Leg repair adds a new leg on another disk node, and the primary replaces the bad leg with it: the mirror copies the group's data onto the new leg through the primary, and the repair's finish frees the bad leg's side. | `leg_unhealthy`, 1200 at the default, from the primary's report of the leg; `side_unhealthy`, 600, when the disk node reports the side unhealthy too. The pool's fill rate, the most a mirror of the pool copies in a second, caps the copy; at the default it is not capped. | Nothing. In a pool of one-leg groups the data is gone (accepted case 2 of section 4). |
| A disk node is down and comes back | Each primary's mirror fails the node's legs once an IO to them waits past the leg deadline, 2 seconds at the default; a leg with no IO is probed once the newest IO it answered was sent a quarter of the lease ago, so its death is seen within the lease too. IO goes on over the group's other legs. Back in time, the disk node's agent builds its exports again from its local files, admitting on each leg only the primary that the pool's fence names, and the primary adds each leg back to its mirror, which copies onto it the regions it missed, or compares the regions that hold data when it kept no record of them. This holds for an absence longer than 30 seconds too, after which the primary has given up its connection to the leg: the primary's agent then tries the disk node's listener at each check read and, once it answers, asks the worker for the pass that connects the leg again, with no change of the pool. The end-to-end suite's `copy` case keeps a disk-node machine away past those 30 seconds and requires its legs back with no change of the pool. Down for long, leg repair replaces each leg with a new leg on another disk node. A group of one leg has no other leg: its writes go up to the namespace's gate, which holds them for the gate hold and then fails them with a path error, the primary's mirrors stop at the end of the lease, and the pool's IO waits until the disk node comes back (section 4). One `dnv_tgt` serves every disk node of a machine, so a machine that stops, or the stop of its disk-node `dnv_tgt`, takes every leg of all its disk nodes out at once. | `side_unhealthy`, 600 at the default, before the repairs start: the node's agent does not answer, so its sides read unhealthy. | Nothing. A node that never returns: [replace it](operations.md#replace-a-dead-disk-node). |
| A controller node is down and comes back | Each primary on it is taken over by a standby of its pool. Hosts see a pause (section 8). A pool whose only cntlr was there waits: when the node comes back, the worker makes the same cntlr primary again under a new term; when the node stays away for `cntlr_unhealthy`, the worker replaces the cntlr on another controller node. Back, the node's `dnv_tgt` is a new process that holds nothing, its agent reports that its data plane restarted, and its cntlrs come back as standbys: a cntlr never serves again a term it served before. A cntlr unhealthy for long is replaced on another controller node. | `primary_unhealthy`, 4 at the default, with two check rounds in a row that find the primary unhealthy; a round runs every `cntlr_interval`, 2 at the default. A missed round counts only once its own wait of one interval has run out, so the takeover starts about 6 to 10 seconds after the node dies. Then the old primary's demotion is waited for, 3 seconds at most, the disk nodes confirm the fence, and the new primary waits one lease and the margin, 4 and 3 seconds at the default: the hosts' IO pauses for the sum, about 16 to 20 seconds at the defaults (section 8). `cntlr_unhealthy`, 600, before a replacement. | Nothing. A node that never returns: [replace it](operations.md#replace-a-dead-controller-node). |
| A machine's `dnv_tgt` ends and starts again, by a crash, a kill or the machine's reboot | systemd starts a `dnv_tgt` that ended with an error again after 5 seconds, five times in 300 seconds at most; the suites start each `dnv_tgt` themselves, so no test runs this restart or its limit. Each agent of the machine sees the new process, a new instance, the random id each start of `dnv_tgt` takes, and the worker gives it no start hold. On a controller node every stack is gone: each primary there keeps the standby shape, never serves its old term again, and its rows read error with the reason that its data plane restarted, so its pool is taken over; a pool with no other cntlr to take the role has the same cntlr made primary again under a new term, and it builds afresh. The standbys build their part again. On a disk node machine, every leg of the machine is out: the primaries serve on the groups' other legs; each disk node's agent loads its store again and builds its exports from its local files, admitting on each leg only the primary that the pool's fence names; and the primaries add the legs back. A group of one leg there waits until the legs are back. | As for a controller node down: `primary_unhealthy` with two check rounds in a row. A crash of the controller node's `dnv_tgt` alone leaves its agent answering each round at once, with error rows, so the takeover starts about 4 to 8 seconds after the process ends, and the hosts' IO pauses about 14 to 18 seconds at the defaults (section 8). | Nothing; a unit left failed after five starts: [a dnv_tgt restart](operations.md#a-dnv_tgt-restart). |
| The network between a controller node and a disk node is cut | Where the controller node holds a primary, as for a disk node down, seen from that controller node: the mirror fails the legs behind the cut after the leg deadline and takes them back once the cut ends; a long cut has them repaired on other disk nodes. A cut from a node that holds only standbys moves nothing, since a standby holds no leg; its agent's connections to the legs' listeners fail, and the status read lists the standby. The failover passes over a standby that reaches no leg of a group, or fewer legs than another candidate, while another stands; where every standby is cut, one of them takes the role, and a group whose newest record calls a leg behind the cut healthy then waits for it, and the pool with it (section 6.1), until the role moves again at the cntlr threshold after its promotion. | `leg_unhealthy`, 1200 at the default, for the repair. | Nothing. A pool that waits: disable its new primary while another enabled standby is left, or repair the network ([read a failover](operations.md#read-a-failover)). |
| The network between hosts and a controller node is cut | Nothing. dnv reads the agents, never a host. The primary stays the primary and stays in the cdc's answer. The host's IO goes to a standby's path only once that standby serves, so it queues while the host keeps another path, and otherwise fails at the kernel's limit for a lost connection, or waits with no error on a Kubernetes node, whose connections never give up. | None. | Disabling the primary starts a planned handover to an enabled standby with no health epoch, whatever the hosts see: of those the worker does not pass over, the one that reaches the most legs, the smallest id between equals; the worker passes over a standby its node does not know, one whose agent refuses the worker's syncups, one whose node reports a stack of the cntlr left behind, and, while another candidate is left, one that reaches no leg of some group and one on a controller node with a health epoch. So first disable each such standby that the hosts cannot reach; the disable of a standby starts no failover. Then disable the primary only while such a standby that the hosts reach is left. If none is left, as in a pool of one cntlr, do not disable the primary: enable again each cntlr you disabled, and repair the network. A disable with no such standby starts no failover and takes the primary out of the cdc's answer, so a host that follows the discovery log drops its last path, and writes not yet flushed are lost (section 8). After the failover, enable each disabled cntlr again once the hosts reach it. State: procedure written, [the steps](operations.md#a-fault-only-a-host-sees). The worker suite runs the disable on fake agents, and the end-to-end suite's `cutoff` case a takeover whose old primary the hosts still reach; the fault itself is not run. A signal from the hosts into the worker is not built. |
| The network between the control plane and the agents is cut | The data plane keeps serving. The primaries of a cut-off controller node are taken over. The old primary never gets its demotion, and the fence comes after the 3-second wait for it. Its mirrors then lose their lease within one lease, as the disk nodes have fenced it off every leg, and its gates fail every IO with a path error, so the hosts retry on the new primary's path; its own check, once a second, then tears its stack down, with no call from the worker. A host whose only path leads to it waits until it has a path to the new primary (section 8). A cut-off disk node keeps serving its legs to the primary that has them, but it confirms no fence of a new primary, so a failover of a pool with a leg there leaves that leg out, and a group whose newest record calls the leg healthy waits (section 6.1). With every agent cut off, the primaries keep serving, but within a few check rounds the worker sets a health epoch on every node, cntlr and side it drives. Then no node is offered for new space, so every pool create, grow and cntlr create is refused, and so is a repair that needs a new leg; every standby leaves the cdc's answer, so a host that follows the cdc drops its paths to the standbys; and no failover or cntlr replacement follows: a worker whose check rounds no agent has answered for five `cntlr_interval`s takes no reaction, and with no answer at all no cntlr or controller node is healthy. A worker cut off from the agents while another worker of each of its roles runs gives its pools up 30 to 45 seconds after its last answer, and the other workers drive them. It joins again after a wait of 30 seconds at the default vote interval, doubled each time it gives its pools up for this in a row, up to four minutes. While the cut lasts it takes its share of the pools back at each return, takes no reaction and sets no health epoch, and gives them up again, so those pools go undriven for about a minute each time (section 6.1). With every worker cut off, one at least keeps the pools with its reactions held, unless two give theirs up in the same second, and the pools move between the workers at each return; once the network is back, a worker that gave its pools up drives again only after the rest of its wait and a grace window, up to about five minutes. When the network comes back, the reactions wait about 20 seconds more, while each node's connection comes back. A worker that still reaches one agent is not cut off by this measure. State: accepted: while it reaches no agent, a worker takes no reaction it cannot judge, and its returns are bounded. The end-to-end suite's `cutoff` case stops the primary's cn agent and sees the takeover as a pause; the worker's scenario tests on fake agents cut one worker of two from the agents and see the other take its pools, and unit tests run the hold, the wait and the 20 seconds. A cut of every agent from the workers is not run. | As for a controller node down. The hold comes after five `cntlr_interval`s with no answer, 10 seconds at the default; an event threshold set shorter can be reached first. The 30 seconds are a constant. | Nothing. A worker that stays cut off from the agents can be stopped while another worker runs, which ends its returns. |
| etcd is down and comes back | The data plane keeps serving. No call and no reaction runs, so a pool that fills gets no grow, and a write that needs a new store cluster once its slice's store has none free waits for the gate hold on each try, then fails. A worker that cannot write to etcd stops driving its pools about 30 seconds into the outage, and drives again about one grace time after etcd is back. | The worker's flags: `--vote-interval`, 10 at the default, for the 30 seconds, which are three intervals; `--vote-grace-time`, 60, for the wait after. | Nothing. State: procedure written, [while the control plane is down](operations.md#while-the-control-plane-is-down). The end-to-end suite's `cutoff` case stops etcd under a host's writes: no write fails, nothing moves, and the worker drives again. |
| etcd's store reaches its quota | The data plane keeps serving. etcd refuses every write but a delete and still serves reads, so no call that writes the state and no reaction runs: each worker stops driving its pools within three vote intervals and does so again each time it starts. Once etcd takes writes again, every worker drives again about one grace time later. | The worker's flags: `--vote-interval`, 10 at the default, three intervals before it stops; `--vote-grace-time`, 60, for the wait after. The cause: etcd's `--quota-backend-bytes`, 2 GiB when not given; the history shrinks only with a compaction, which `--auto-compaction-retention` runs. | Compact, defragment and disarm the alarm: [the steps](operations.md#etcd-refuses-writes-its-store-is-full). |
| One etcd member of several hangs, or its machine is gone with no TCP reset | The data plane keeps serving. Each worker writes a small record to etcd at a fixed interval to show that it is alive; a write to that member gives up after 3 seconds and goes again at once, usually to another member, so at the default timers no worker stops driving its pools; [the introduction](introduction.md#status-and-limits) gives the freezes measured. Other calls a worker sends that member wait out its etcd call timeout, 10 seconds, and are tried again on the next pass, until the client closes the connection, about 15 seconds after the freeze. | The worker's flags `--vote-interval` and `--vote-grace-time`, 10 and 60 at the defaults. | Nothing. State: accepted for a short vote interval, as 2 seconds, where writes that meet the member in a row can still stop a worker until about one grace time later, no reaction running meanwhile. The worker suite's three-member mode stops a member and measures it. |
| A worker, the gateway or the cdc is down and comes back | Another worker, when one runs, takes the pools after a bounded window. The gateway has no state. Without the cdc, hosts keep their paths and get no path changes: the cdc suite's `outage` case stops every cdc for 900 seconds under a host's writes through nvme-stas, past the time at which the kernel gives up the host's connections to the cdcs, and the host keeps its path with no failed write; a longer outage is not run. A Kubernetes node keeps its paths while a cdc of its list cannot be reached. | The worker's flags `--vote-interval`, 10 at the default, and `--vote-leave-grace-time`, 25: a dead worker counts as gone after twice the interval, and the change then holds for the leave grace time, about 45 seconds in all. A worker that keeps running and has just given pools away waits for them to stop before it starts any pool that a later change gives it in that time: up to 60 seconds for a request in flight, and 60 more when the hand-over of a list of a clone's written blocks follows it, so up to about two minutes; read from dnv's code. | Bring the program back. Bring a cdc back at once. On a host where a longer outage of every cdc made nvme-stas drop every path of a volume, unmount its file system and mount it again on the new device, which replays its journal; when the mount fails or the kernel log reports an error, unmount it if it is mounted, check it with its own check tool, and mount it again once the check finds nothing more to repair. A failover during a cdc outage leaves hosts on a withdrawn path (section 6.1). State: procedure written, [while the control plane is down](operations.md#while-the-control-plane-is-down). |
| An agent restarts | The agent rebuilds its desired state from its local store, the files in which it keeps the desired state it last accepted. The node's `dnv_tgt` keeps every object the agent built, so the IO goes on untouched. As soon as the program runs again, the agent answers each check round with "starting", an answer that says it is still rebuilding, and while it does, for the start hold at most, the worker starts no failover, cntlr replacement or leg repair because of that node. A controller node agent that stays stopped for longer than one check interval can have its primaries taken over, as for a controller node that is down, while its `dnv_tgt` serves on until the fence and the lease end it. | For a stopped agent, `primary_unhealthy` with two check rounds in a row: its rounds fail at once, so a stop a little longer than one `cntlr_interval`, 2 at the default, can already have a primary taken over, about 4 to 8 seconds after the agent stops, at the defaults. For an agent that answers "starting", the start hold: the longest time the worker waits for an agent that is still rebuilding, 120 at the default, counted from its first start even when it stops and starts again while it rebuilds or just after, before a check round has judged it, a cluster setting fixed when the cluster is created (`--start-hold-seconds` of `dnvctl cluster create`). | For a planned restart, the steps in [the operations doc](operations.md#a-planned-restart-of-an-agent). The end-to-end suite's `react` and `reboot` cases restart the primary's cn agent while its `dnv_tgt` serves, and nothing fails over. A rebuild longer than the start hold, and a start after the agent lost its local files, are in section 6.1. |
| A host reboots | Nothing on dnv's side. nvme-stas or the Kubernetes node plugin, the part of dnv's Kubernetes driver that runs on each Kubernetes node, connects the paths again. | None. | See the host actions in section 7. |
| Every disk node of a group is down at once, as in a switch reload | The mirror never fails its last healthy leg. A write that fails on every leg goes up to the namespace's gate, which holds it for the gate hold and then fails it with a path error, so that the host's multipath tries it again or holds it. Once the lease has passed with no answer from the legs, the primary's mirrors stop serving, and its own check deposes it: it keeps the standby shape and reports its lease lost, an error row, so the worker takes the pool over, or, when no other cntlr can take the role, makes the same cntlr primary again under a new term. The new primary starts the group once its legs are back and their disk nodes have confirmed its fence. As at every start after a crash, the mirror then compares every region that holds data across the legs before its first read there, so the pool reads slower until that ends (section 8). | The gate hold, 10 at the default, and the lease, 4; `primary_unhealthy` for the takeover. | Nothing: no write the host was told was done is lost (section 4). When a leg never comes back: a forced start from the others ([the forced-start guide](operations.md#the-forced-start-guide)). |

### 6.1 Cases where dnv does not come back alone

Each entry is a case in which a pool, a group or a host waits, for a
person or for a bound, after a fault that section 6 does not end by
itself. None loses a write the host was told was done, unless the entry
says so.

**Groups and legs**

- **A group whose newest record calls a leg healthy waits for that leg.**
  A mirror never starts from a stale leg alone, and a start that lacks a
  leg that may hold newer data waits for it (section 5.2). The new
  primary of a failover takes only the legs whose disk nodes confirmed
  its fence, and the worker waits for those confirmations five check
  intervals at most, 10 seconds at the default. So at a failover a group
  waits, and its pool with it, its row pending, while such a leg is out
  of reach: its disk node's agent is stopped, is cut off from the control
  plane, or cannot save to the disk that holds its local files, so that it
  confirms no new fence; the new primary cannot reach the leg's disk node;
  or the leg's machine also held the old primary and stopped with it,
  which section 4 accepts. A leg its record already calls out is no bar:
  the group starts without it, and the leg comes back by a copy once its
  disk node confirms. Nor is a leg the mirror removed, a leg it copies
  again after a wipe, or a leg whose record cannot be read: the primary
  starts the group again without the leg the mirror refused, and adds the
  leg back by a copy once the mirror takes it. The pool comes back by itself once the leg's disk
  node confirms, as the worker sends the new primary its request again
  then, or once the primary reaches the leg; an operator's forced start
  from the other legs leaves the leg out, with the writes only it holds,
  and its dry run may not flag that leg while its record cannot be read
  (section 5.2). Nothing says ahead that a
  failover will wait: a stopped agent shows only as a health epoch on its
  node and its sides, and a full disk of local files as a health epoch on
  the node. State: accepted: moving every leg of a disk node whose data
  path is fine would cost a whole copy of each, and a start without the
  leg could lose its writes. Procedure written: [the forced-start
  guide](operations.md#the-forced-start-guide). The end-to-end suite's
  `react` case and the lab's `md_forced_start` and `data_forced_start`
  run the forced start. The lab's `leg_repair_restart` case, after a
  repair's remove, and the end-to-end suite's `copy` case, after a
  migration's copy, run a failover whose start the mirror refuses for the
  leg it removed and that starts again without that leg. The wait on a
  leg whose disk node does not confirm is read from dnv's code, not run.
- **A leg whose connection the primary gave up comes back only through
  the worker.** The primary's `dnv_tgt` tries a lost connection to a leg
  again for 30 seconds and then gives the connection up, so that a
  reconnect that hangs ends. From then on the leg has no connection on the
  primary. The primary's agent names such a leg in its answers to the
  worker's check rounds once a TCP connection to the leg's disk node
  succeeds again; the worker then sends the primary its request again,
  and the primary connects the leg and takes it back into its mirror,
  which copies the regions it missed. So the leg is back about one check
  round after its disk node, 2 seconds at the default, not at the moment
  of the return; while the disk node stays away nothing is sent; and while
  no worker drives the pool, as in an outage of the control plane, the leg
  stays out and its group a copy short until a worker runs again. A leg
  back within the 30 seconds needs none of this: its connection comes
  back by itself. State: accepted. The lab's `md_leg_fail_readd` case
  keeps a leg's export away, and the end-to-end suite's `copy` case a disk
  node's machine, for longer than 30 seconds, and both see the legs back.
- **A group whose leg that kept the data dies during a copy waits for
  that leg.** A repair or a migration fills its new leg, the copy target,
  from the group's healthy legs. When the last healthy leg dies in the
  middle of that fill, the mirror has no healthy leg left and stops, the
  pool's lease goes, and the hosts' IO waits: the mirror never starts
  from a copy target, nor without the dead leg. Once that leg's disk node
  is back and has confirmed the fence of a new term, the primary starts
  the group from it, and the fill starts again. A leg that never comes
  back leaves only the partial copy and older copies, and a forced start
  from either loses data. State: procedure written, [a group whose leg
  that kept the data died during a
  copy](operations.md#a-group-whose-leg-that-kept-the-data-died-during-a-copy).
  The end-to-end suite's `react` case kills the leg that holds the data
  in the middle of a repair's copy and sees the group come back by itself
  once that leg's disk node is back; the lab's `data_forced_start` case
  forces a start after the same fault.
- **A leg whose disk node answers but whose export refuses the primary is
  asked for at every check round.** The primary's agent asks for the pass
  that connects a leg again once the disk node's listener answers a
  connection, which proves that the listener answers, not that the leg's
  export admits the primary. While the listener answers and the export
  refuses the primary, as while the disk node has not yet built that
  export or confirmed the pool's fence, the pass fails and is asked for
  again at every check round, and the group runs a copy short until the
  export admits the primary, or until leg repair replaces the leg at its
  threshold. State: accepted: the cost is one pass a check round for the
  pool, and it ends by itself once the export stands. The lab's case
  `md_leg_fail_readd`, on the real agents and `dnv_tgt`, takes a leg's
  export off the listener while its disk node's port stays open for the
  node's other exports, and checks that the primary's agent asks for the
  pass once that port answers. Unit tests of the cn agent run the failed
  pass that is asked for again at every check round; no lane case runs
  that repeat.
- **A group whose mirror does not run, or that has no healthy leg, is
  never repaired by the worker.** Leg repair needs a running mirror and
  another healthy leg to copy from. Such a group keeps its legs until
  enough of them come back for the primary to start its mirror, or until
  an operator forces a start, and while a forced-start mark stands the
  worker repairs no leg of the group. State: accepted: a copy needs a
  source. The end-to-end suite's `react` case takes both disk nodes of a
  group down, sees no repair past the thresholds, and sees the repair
  once one is back.
- **A leg the lineage rule holds keeps its group a leg short until a
  person acts.** The lineage rule is the hold of section 5.2: a leg whose
  record carries the mark of a forced start that no person has confirmed
  stays out of the mirror, and the worker never repairs it, so the group
  runs a copy short until a person confirms the leg's wipe
  (`dnvctl group confirm-wipe`) or moves its data. State: accepted.
  Procedure written: [a leg the lineage rule
  holds](operations.md#a-leg-the-lineage-rule-holds). The lab's
  `md_forced_start` and `data_forced_start` cases run the hold, and the
  end-to-end suite's `react` case the confirmation.
- **A leg whose record cannot be read is held with no time limit.** When
  the mirror refuses to take a leg back as stale and the primary cannot
  read the leg's record, or finds none it can use, the primary holds the
  leg out of the mirror as the lineage rule does, and wipes nothing. Such
  a hold names no forced start, so no `dnvctl group confirm-wipe` matches
  it, and the worker never repairs a held leg: the group runs a copy short
  until a later pass of the primary reads the record, or an operator moves
  the group off the leg with a repair or a migration ([repair a leg by
  hand](operations.md#repair-a-leg-by-hand)). The status read lists the
  leg held, says its record could not be read, and gives the read's error.
  State: known issue. Unit tests of the cn agent run the hold; the wait is
  read from dnv's code, not run.
- **A forced start that does not act waits for the operator.** The primary
  acts on a forced-start mark once, at the term the mark gave the pool, and
  records its attempt before it starts, so that a start refused after a
  write, a crash or a restart never brings a second attempt at that term; a
  start the mirror refused before it wrote anything is tried again at the
  next pass of that term. The worker clears only a mark the primary reports
  it acted on, and holds leg repair off the group while the mark stands. A
  mark whose start the mirror refused after a write stays until the
  operator writes a new mark or withdraws it with
  `dnvctl group force-start --grp <group id> --cancel`. A mark whose term
  the pool has passed since, as after a failover, stays behind the term
  and does not act until the next forced start of a group of the pool
  moves it to its own term, or the operator withdraws it. State: accepted:
  a second attempt on its own could start from legs the operator did not
  choose. Procedure written: [a forced start that does not
  act](operations.md#a-forced-start-that-does-not-act). The lab's
  `forced_start_once` case makes the mirror refuse a forced start before
  any write, as a leg it names cannot be read, and checks that every pass
  of the term tries it again and that the group's row says so; it then
  makes the call fail after its write on real legs and checks one try per
  group and term, across syncups and a restart of the agent, and one more
  try for a new mark at its own term; unit tests of the cn agent run the
  single attempt across a crash.
- **An open repair, or the operator-in-charge flag, holds the worker's
  repair.** A group's legs change one at a time, and the worker drives no
  operator's repair, so a group with an operator's repair gets no repair
  of the worker's until the operator finishes or cancels it, whatever its
  legs do. The operator-in-charge flag, an operator's mark on a group that
  keeps the worker's repairs off it, holds the worker's repair the same
  way until the operator clears it. State: accepted, by design. Procedure
  written: [taking the group's repairs
  over](operations.md#taking-the-groups-repairs-over). The end-to-end
  suite's `react` case sets the flag, sees the worker's repair skipped,
  runs the operator's repair and clears the flag.
- **A bad leg that its group's migration moves waits for that
  migration.** The worker ends a group's migration before it repairs a
  leg of the group, but leaves running a migration that moves the bad leg
  itself, whose new leg takes the bad leg's place once its copy is whole.
  While that copy does not end, its new leg's disk node being slow or
  failing, the group runs a copy short, until the copy ends or an operator
  cancels the migration; the next pass then repairs the leg. A whole
  migration that the primary's report does not show whole, as after a
  forced start from its old leg, is not finished either, and holds the
  group the same way until an operator acts. State: accepted. Unit tests
  of the worker run the wait of a whole migration's finish on the
  primary's report; the copy that does not end is read from dnv's code,
  not run.
- **A group whose other legs are lost during a started repair cannot be
  started from the repair's bad leg.** A forced start may not name the bad
  leg of a repair that has started, since its record cannot tell whether
  the new leg's copy has ended and the bad leg left the mirror, and the
  repair's finish frees that leg; a repair ends only under a running
  mirror. So such a group waits for another leg to come back, or for the
  repair's new leg, as a copy target, to be named. State: accepted. Unit
  tests of the gateway and the worker's records run the refusal; not run
  on the lane.
- **A copy whose new leg never gets the list of the regions that hold data
  waits until an operator cancels it.** The new leg of a migration or of a
  repair copies nothing until the primary hands its mirror the list of the
  regions that hold data. The primary's cn agent reads it from the slice's
  store within a second of the mirror's request, and answers with every
  region when it cannot read the store. While the agent's own reads of the
  mirror or of the store keep failing, the list never comes: the new leg
  stays filling and takes every write, the old leg keeps serving, and the
  copy has no time limit, so the migration stays copying, or the repair
  started, until those reads succeed or an operator cancels the migration,
  or aborts and cancels the repair, which takes the new leg out while the
  old leg still holds every write. The primary's log names each new error
  of those reads. State: known issue. Procedure written: [a migration that
  does not become whole](operations.md#a-migration-that-does-not-become-whole).
  Read from dnv's code; not run.
- **A leg the primary adds back whose copy never ends is never repaired by
  the worker.** The worker repairs no leg while the primary is adding it
  back to its mirror, its place reading filling, since such a leg is about
  to be healthy again and a repair would copy the whole group onto another
  disk node for nothing. A leg whose copy of what it missed, or whose
  compare of the regions that hold data, never ends, as when the list of
  those regions never comes, stays filling: the worker logs `reaction
  skipped` with the reason `leg_filling` at every pass and creates no
  repair, and the group runs a copy short until the copy ends, the copy
  fails and the leg is repaired as any other, or an operator repairs the
  leg by hand ([repair a leg by
  hand](operations.md#repair-a-leg-by-hand)). State: known issue. Unit
  tests of the worker run the hold on a leg that fills; a copy that never
  ends is not run.
- **A group whose last healthy leg has a block it cannot read gets no
  second copy back.** A fill copies whole regions and stops at the first
  one it cannot read; the mirror keeps no list of bad blocks and skips
  none. The primary tries again after 1 minute, then with doubled waits up
  to 1 hour, and the status read names the leg being filled, the leg that
  could not be read and the region. The group runs a copy short until the
  region reads again or its data is moved off the unreadable leg. State:
  accepted: skipping a region would need a record on disk. Procedure
  written: [repair a leg by hand](operations.md#repair-a-leg-by-hand).
  Unit tests of the mirror, the agent and the gateway run the stop, the
  waits and the row; not run on the lane.
- **A repair or a migration whose new leg the primary will not wipe waits
  until an operator cancels it.** The primary adds a new leg with a wipe,
  and reads the leg's record first: while that record cannot be read, or
  is the mirror's own and calls the leg healthy, as on a leg an earlier
  primary copied whole, it keeps the leg out, its row pending with the
  reason. No time limit ends that wait while the new leg's disk node
  stays healthy: the migration stays copying, or the repair open, until a
  later pass reads a record that lets the leg in, the worker ends it for
  another reason, such as a second bad leg in a group with no healthy leg
  left to copy from, or an operator
  cancels the migration or aborts and cancels the repair. State: known
  issue. Unit tests of the cn agent run the read of the record; the wait
  is read from dnv's code, not run.
- **A repair whose new leg the primary never reports stays open while the
  primary role cannot move.** It blocks every other repair of the group.
  This happens only while the primary does not apply the request that
  carries the repair. A primary whose agent refuses that request, because
  it cannot save it to its local files or finds a setting in it invalid,
  is unhealthy, so the worker takes it over at the primary threshold, and
  the new primary reports the new leg. The repair stays open where the
  role cannot move that way: with no enabled standby with no health
  epoch, until the worker replaces the primary at the cntlr threshold,
  600 seconds at the default; and with only standbys whose agents refuse
  their requests too, which the worker takes as a refusal they all share,
  until the refusals end. An abort reaches the primary only in a later
  request that carries the repair too, so a give-up on a timer would not
  end the wait, and it would abort repairs that a slow primary still
  carries out. State: accepted. Read from dnv's code; not run.
- **A disk node that stays healthy but cannot serve a new leg can still
  get the group's next repair.** When the worker gives up a repair because
  its new leg failed, it cancels the repair and creates the next one in
  the same step, never on that disk node. When the next repair cannot be
  made at that moment, as when no other disk node has room, the worker
  cancels alone, and a later repair may go to the same node again, about
  once per leg or side threshold, until an operator disables the node or
  it recovers. Two failing disk nodes can take turns. State: accepted:
  the worker keeps no memory of failed work, and an operator can disable
  the node ([disable a node](operations.md#disable-a-node)). Read from
  dnv's code; not run.

**Stores and volumes**

- **A store that does not load stays down.** A slice's store whose
  records on the legs are not valid, on a slice whose record says its
  store was created, reads error with the reason that its load failed on
  every primary that tries it, and no agent creates a store over it, since
  a damaged store reads, at its load, the same as no store at all. The
  pool's volumes on that slice stay down; every failover and cntlr
  replacement meets the store again, which the "same error" rule below
  bounds. A load that is busy, short of memory or meets a device error
  proves no damaged store: it reads error with no reason, the primary's
  report names the row, so the worker sends the pool's desired state again
  at its next check round and the load is tried again, and the worker
  counts it against that primary alone, so it can move the role. No load
  that fails is ever followed by a create over a created slice. A disk
  node whose store does not load serves no side: its legs are out of their
  groups, and leg repair replaces them. No tool checks or repairs a store
  while it is not loaded (section 2). State: not built; procedure written,
  [a store that does not
  load](operations.md#a-store-that-does-not-load). The lab's
  `metadata_damage` case damages a slice store's super block on every leg
  of its metadata group: the new primary's load fails with that reason,
  nothing is created over it, and the store loads again once the bytes are
  restored; its `non_destructive_create` case does the same to a disk
  node's store. A store damaged other than at its super block is not
  run.
- **A volume whose space in a slice's store is gone stays in error.** A
  volume the record calls created whose lvol, its thin volume in a
  slice's store, the store does not hold reads error with the reason that
  the volume is lost, on every converge. No agent makes it again, since
  the record says it was made and its data may be elsewhere. The pool
  fails over once for it, and the "same error" rule below keeps the role
  from moving back and forth, until the operator deletes the volume. A
  new volume whose lvol already exists with data, as
  after an etcd restore that skipped its id step, is not taken either
  ([a new volume refused for an lvol that holds
  data](operations.md#a-new-volume-refused-for-an-lvol-that-holds-data)).
  State: accepted: creating over something that may exist could lose
  it. The lab's `volume_lost` case deletes a created volume's lvol by
  hand: the primary, and the new primary after a takeover, report the
  volume lost and make nothing, and the volume's delete clears it; its
  `non_destructive_create` case has a new primary refuse a volume whose
  lvol holds data until the record says it was created. Unit tests of the
  cn agent and of the worker run both.
- **A node whose local-store disk refuses writes stalls every change of
  its desired state.** An agent saves each request before it acts on it.
  While the disk that holds its local files is full or read-only, the
  agent refuses every request for its failed save: a failover's fence or
  new term, a repair's or a migration's leg and a removal, such as a pool
  delete's, stall with it, while what the node already built keeps
  serving. The worker sends each refused request again every round. A
  primary whose agent refuses a newer request reads unhealthy, so its
  pool fails over, and a disk node that confirms no fence keeps its legs
  out of a failover (the first entry of this section). A node whose disk
  fills while nothing is saved reads healthy until the agent's test of the
  disk, a small write every minute, is refused. State: accepted: an
  agent never acts on a request it has not saved. Keep the logs on
  another file system ([the logs](operations.md#the-logs)). The lab's
  `store_full` case puts a disk node agent's local store on a full disk:
  a new pool's request is refused with nothing made, its served pool goes
  on, and the request is taken once the disk has room; its `reply_codes`
  case checks the refusal's code. A controller node's full local-store
  disk is not run; unit tests of the agents run it.
- **A fence record that cannot be read stops the pool's fence on that disk
  node.** A disk node's agent keeps each pool's fence in a file of its
  local store. When that file does not decode, the agent admits no host
  to the pool's legs on the node and removes none, so a new primary gets
  none of those legs, and a group whose newest record calls such a leg
  healthy waits for it. Every failover of the pool waits its whole fence
  round for the node, whose sides answer and never confirm, and a planned
  handover then waits the lease as well (section 8, "A disk node that
  confirms its fence slowly lengthens a failover"). The row of each side
  of the pool on that node names the file. No automatic repair is safe:
  the file holds the term below which the node refuses a fence, and no
  request proves that term.
  State: known issue; procedure written: [a fence record that cannot be
  read](operations.md#a-fence-record-that-cannot-be-read). The dn agent's
  unit tests; not run on the test machine.

**Failovers and primaries**

- **A failover can go to a standby that cannot serve.** Each standby's
  agent tries a TCP connection to the listener of every leg of its pool at
  each check, and the worker passes over a standby that reaches no leg of
  some group, or fewer legs than another candidate, while another stands;
  of the rest it takes the one that reaches the most legs, the smallest id
  between equals, and one that reaches no leg of a group only when no
  other is left. It also passes over one on a controller node with a
  health epoch while another candidate stands. What stays: the connection
  proves that the listener answers TCP, not that the disk node admits the
  standby, so a standby the disk node refuses is taken as any other, and
  its groups with a leg there then wait (the first entry of this section);
  for the first two checks after a worker starts or takes the pool over,
  the worker knows nothing of what the standbys reach; a short fault of
  the nodes of every standby can send the role to one whose node cannot
  serve. Such a primary loses the role when the cntlr threshold,
  `cntlr_unhealthy`, 600 seconds at the default, has passed since its
  promotion without it serving its term (the next entry); disabling it
  moves the role sooner, where another standby is left. State: accepted.
  Unit tests of the agents and the worker; the end-to-end suite's `cutoff`
  case cuts the standby with the smallest id from a disk node and kills
  the primary's node.
- **A primary that never reports its stack built and its term served
  waits for the longer threshold.** Until a new primary reports its stack
  built and its term served, the worker fails it over or replaces it only
  after the longer of the primary and the cntlr thresholds, 600 seconds at
  the defaults: a new primary that is itself dead, a start that waits for
  a leg its disk node did not confirm, a store that does not load, or a
  wait for the lease that does not end keeps the pool on it that long. A
  primary that has not served its term for the cntlr threshold since its
  promotion is judged unhealthy then, though no row of its report shows an
  error, so the role moves to another standby then, or the cntlr is
  replaced when no standby can take the role. A pool whose cntlr threshold
  is set below the time a start needs can so lose a primary that is only
  slow. The promotion's time is the clock of the machine that promoted it,
  read against the clock of the worker that judges it, so a promotion
  written by a machine whose clock runs ahead holds the primary that much
  longer; time sync on every machine keeps the difference small. A
  failover waits one cntlr threshold more when the "same error"
  rule below holds it, and a fault every cntlr shares moves the role at
  most three times in a pool of two cntlrs. Disabling the primary ends it
  sooner, where another standby is left. State: accepted, by design: a new
  primary needs time to build. Unit tests of the worker; not run.
- **A primary whose term file is lost is taken down at the agent's start or
  at its next request.**
  A controller node's agent keeps, for each cntlr, a small file with the
  term its stack was built under, among its local files, and reads it when
  it starts. When the agent starts again without that file while its
  `dnv_tgt` serves on, as when the agent's local files were lost or
  cleared while the agent was stopped, or when that one file was removed
  or read the second time other than the first (below), it cannot tell
  that the stack is its own term's. At the agent's start, when its local
  files still hold the cntlr's request, or else at the next request the
  worker sends it, it takes the stack as left over from another term and
  takes it down, and the pool's lease on that node is lost for that term;
  until then, the primary serves on. Each pool so taken down comes back as
  after a crash: by a takeover, or by a new term for the same cntlr, with
  the pause of section 8 and a compare of the legs. When the agent's local
  files were lost or cleared, that is every pool whose primary is on the
  node; when one term file was removed or read the second time other than
  the first, it is that cntlr's pool alone. The step of the etcd restore
  that deletes each agent's local files does this on every
  controller node, to every pool whose primary is there, once the workers
  start ([restore etcd from a
  backup](operations.md#restore-etcd-from-a-backup), step 6). State: known
  issue. Outside that step, keep the agents' local files; section 5.5 says
  what else rests on them. The end-to-end suite's `upgrade` case, an
  opt-in case, runs the
  restore step that empties every agent's local files under a running
  `dnv_tgt`, sees each pool's primary taken down at the workers' first
  request, and moves the role of two pools to their standbys by disabling
  the primaries. No suite lets a pool so taken down come back by its own
  threshold, or measures the pause of the hosts' IO across the takedown.
  The rest is read from dnv's code.
- **The "same error" rule can keep a pool on a primary that cannot
  serve.** After a failover the worker remembers the error rows of the old
  primary. When the new primary gets a health epoch within one cntlr
  threshold and all its error rows are among the remembered ones, the
  worker does not give the role back to the old primary: the rule keeps
  the role from moving back and forth over one fault the two share, such
  as a store that does not load or a volume that is lost. It compares the
  rows, not their causes. For a failover it ends once it has held for the
  cntlr threshold, 600 seconds at the default: the role goes back once,
  and that move holds with no end, so a fault both share moves the role
  twice in all in a pool of two cntlrs. A restart of the worker, or a move
  of the pool to another worker, ends it too, and can cost one move more.
  So a new primary with a fault of its own is kept for one cntlr threshold
  more, though the old primary could serve again. A cntlr replacement of
  the primary follows the same rule with no end: a new primary whose error
  rows are all among those of the cntlr it replaced is not replaced again,
  and in a pool of one cntlr a disable alone gives no way out, as a
  disabled cntlr is never replaced. State: accepted: with a bound, a fault
  that every node shares would make a new cntlr every cntlr threshold with
  no end. To end it sooner, disable the primary that is kept: the rule
  does not hold a disabled primary, so the failover follows at once where
  an enabled standby with no health epoch is left. To move the primary of
  a pool of one cntlr, give the pool a new cntlr, wait until it is built,
  and disable the primary ([replace a cntlr by
  hand](operations.md#replace-a-cntlr-by-hand)). Unit tests of the
  worker; not run.
- **A part a converge keeps failing to build holds the primary's failover
  for the cntlr threshold.** When the primary's `dnv_tgt` keeps refusing a
  call of the primary's own build, the converge's answer and every check
  round both name the part, and the worker sends the request again on
  every round. Every check round then answers from the last converge's
  report, which the worker does not count toward a failover. So the
  worker fails such a primary over only once its rounds are missed, or
  once it has read the primary unhealthy for the cntlr threshold, 600
  seconds at the default, instead of after the primary threshold; its
  hosts wait that long, and a restart of the worker, or another worker
  taking the pool over, starts that wait again. Disabling the primary ends
  it sooner. State: accepted for the wait of the cntlr threshold. Read
  from dnv's code; not run.
- **A step only a check round names costs a converge every second check
  round while the converge keeps failing it.** Some work is named only by
  a check round, not by the converge's own answer, such as a leg to take
  back into its mirror, a forced start, or a snapshot to take. While the
  converge keeps failing such a step, the worker sends the request every
  second check round at most, and each costs one converge that fails
  again; each try of a snapshot holds the IO of the volume's namespaces
  for a moment. Between two converges a check round reads the cntlr anew,
  so the primary's check rounds still count toward a failover. State:
  accepted; each case lasts only as long as its fault. Read from dnv's
  code; not run.
- **A planned handover whose old primary answers but never reports its
  release does not end.** The worker moves a planned handover on from the
  old primary's reports. An old primary that keeps answering but never
  reports that it has released its stack, or that its gates have let
  their queued IO go, keeps its handover open: its cntlr cannot be
  deleted meanwhile. The role moves all the same: the wait for the
  release runs to its bound of 15 seconds, the disk nodes fence the old
  primary, and the new primary serves. The handover ends once the release
  is reported, or once the old primary's agent stops answering, which the
  worker reads only where its reactions run: at a level from `NO_STORE`
  down, or while the worker reaches no agent, it waits until the level is
  raised back or the agents answer again. State: accepted. Read from
  dnv's code; not run.
- **A disabled primary whose standbys refuse their requests can stop the
  pool's IO.** A standby refuses its requests when it cannot save them to
  its local files or finds a setting in them invalid. Once the worker has
  seen a standby refuse, it does not make that standby primary until the
  standby takes a request again, since it would refuse the one that makes
  it primary too. When an operator disables a primary and every healthy,
  enabled standby of its pool has so refused, no other cntlr takes the
  role, and the worker does not replace a disabled cntlr. The disabled
  primary keeps its role, but the cdc stops listing it, so a host that
  follows the discovery log drops its path, and the pool's IO stops for
  that host until a standby takes its requests again, or until the
  operator enables the primary again, enables a healthy standby whose
  agent takes its requests, or adds a cntlr. A standby that has refused
  nothing yet can still be made primary by the disable and then refuse
  the request that makes it primary: the pool's IO then stays stopped
  until the worker moves the role again after the longer of the primary
  and the cntlr thresholds, 600 seconds at the defaults. State: accepted;
  a cntlr the operator disabled is left to the operator. Read from dnv's
  code; not run.
- **A controller node's agent that takes longer than the start hold to
  rebuild fails over its primaries.** After a restart the agent answers
  each check round with "starting" until it has rebuilt every cntlr of
  the node, one after another. The worker waits for such an agent for the
  start hold, 120 seconds by default, counted from the agent's first
  start, also when it stops and starts again while it rebuilds. When the
  worker that drives a pool restarts, or another worker takes the pool
  over, in that time, the new one counts from the agent's latest start. A
  rebuild that takes longer fails over every primary on the node that has
  a standby to take the role. Create a cluster whose controller nodes hold
  many pools with a longer start hold. An agent whose `dnv_tgt` restarted
  gets no start hold, so its primaries fail over at the usual time. State:
  accepted: the wait must end, so that an agent whose rebuild never ends
  is treated as a node that is down. Not run.
- **A `dnv_tgt` restart after an agent lost its local files waits for the
  start hold.** An agent keeps the instance of its node's `dnv_tgt` in its
  local files, and tells a restart of `dnv_tgt` from a restart of the
  agent alone by it. An agent whose files are lost has no instance to
  compare, so a restart of its `dnv_tgt`, or of its machine, looks like
  a restart of the agent alone: each primary on the node keeps its role
  for up to the start hold while its hosts' IO waits. State: accepted:
  from the agent's first complete converge on, the instance is there.
  Unit tests of the agent and of the worker; the end-to-end suite's
  `reboot` case runs a reset of the primary's node with the instance in
  place.
- **A cntlr or a side that its node never came to know waits for the
  start hold.** A node whose local-store disk has just filled reads
  healthy until its agent's test of the disk is refused, and a new cntlr
  can be placed on it within that minute. The node cannot save its new
  list of cntlrs, so every check round of the new cntlr gets the answer
  that the object is unknown. The worker gives no health verdict for that
  answer during the start hold, as a new object's node may not have taken
  the request that lists it yet; after that, each such round counts as a
  missed round, so the cntlr gets a health epoch, and a cntlr replacement
  can follow. A failover never chooses a standby whose latest answer was
  that the object is unknown. A new side that a grow places on such a
  disk node gets a health epoch the same way, and the worker takes the
  grow back once that side has been unhealthy for the side threshold and
  the disk node carries a health epoch. State: accepted for the wait of
  the start hold. The worker suite's tests on fake agents; not run on real
  agents.
- **A controller node agent trusts its local files as it reads them.** One
  file of a cntlr that cannot be read keeps the whole agent starting, and
  every pool of the node reads as down after the start hold. A file that
  reads the second time other than the first starts the agent with no
  record for that cntlr. And an agent that restarts before it saved a
  newer request acts on the one it holds: a forced start that an operator
  has just withdrawn can still run. State: known issue. Read from dnv's
  code; not run.

**Clones**

- **A fault of a clone's source does not itself move the role.** A clone
  reads the clusters it has not copied yet from its source, through a
  connection of the primary's controller node. While the source cannot be
  reached, the copy waits, and a host's read of a cluster not copied yet is
  held by the gate and fails with a path error once the gate hold ends; the
  clusters copied keep serving while the slice's store stays loaded. A store
  loaded while the source cannot be reached, at a failover, a restart of the
  controller node's `dnv_tgt` or a step of the pool's level down to
  `NO_STORE` and back, opens the clone's volume without its source: the
  whole volume, the clusters copied included, then serves no IO and copies
  nothing until the source is back and the primary stacks that slice again,
  which holds the pool's IO for a moment (section 8). Read from dnv's code:
  the lab's `clone_takeover` and `clone_source` cases do not combine a load
  with a source that cannot be reached. The clone's row then reads that the
  source fails, which sets no health epoch, so neither a fault at the source
  nor one in the primary's own path to it fails the primary over or replaces
  it. A clone whose copy the worker read whole is taken off its source for
  good; a clone whose whole copy no pass of the worker read before the role
  moved, or before the controller node's `dnv_tgt` restarted, needs its
  source again on the new build, and waits for it. State: accepted. The
  lab's `clone_source` case cuts and silences the source while the clone
  copies, and its `clone_takeover` case kills the destination's primary in
  the middle of the copy; the end-to-end suite's `copy` case runs a clone
  across a planned handover of each pool.
- **The reset of a silent clone source needs `ss`.** When a copy call
  runs and the clone's source completes no read for 10 seconds, the cn
  agent resets its node's connections to the source, with the `ss` command
  of iproute2, run as root, on a kernel that ends sockets on request. A
  slow source, which still completes reads, is not reset; a single read
  that takes longer than 10 seconds never completes, since each reset
  fails it. Where `ss` or the kernel's support is missing, the reset fails
  and is logged, and a silent path to the source comes back only by the
  connection's own reconnect. State: accepted: install iproute2 on every
  controller node. The lab's `clone_source` case runs the reset and a
  slow source that is not reset; unit tests run both on a fake
  `dnv_tgt`.
- **A clone's source that goes silent while no copy call runs is not
  reset.** The primary's copy calls are its only probe of the source: no
  call runs while the pool's level is `NO_CLONE` or below, while the copy
  is held, before the list of the source's written clusters is known, or
  once nothing is left to copy. A source path that goes silent then, with
  its connection still open, is never reset: a host's read of a cluster
  not copied yet waits on that path with no bound below the gate, until
  the host's own IO timeout. A clone deleted with force is the exception:
  when its detach finds a copy call still running or a gate that does not
  pause in time, the primary resets its connections to the source, and the
  next try detaches. And a stop of the node's `dnv_tgt` while a
  copy call hangs on a silent source waits for that call to end. State:
  known issue. Read from dnv's code; not run.
- **A slow store load can cut a one-slice clone off the connection it
  reads its source through.** A one-slice clone whose source another
  clone of the same controller node already reads goes on copying through
  that clone's connection (section 5.3). The cn agent keeps a store's load
  and the end of such a connection apart, but only while it waits for the
  load: a load that takes longer than the agent waits, 60 seconds and more
  for a large store, goes on in the node's `dnv_tgt`. If the other clone's
  connection ends at the moment that load opens the one-slice clone's
  volume, the connection is left half ended under that volume, and at its
  first drop the clone loses its source: the copy stops, a host's read of
  what was not copied yet fails, and nothing moves the clone on until the
  node's `dnv_tgt` restarts or the pool's primary moves to another node.
  State: known issue. Read from dnv's code and SPDK's; not run.
- **A clone made while its source pool's cntlr is replaced can keep the
  replaced cntlr as its source path.** The worker's replacement raises the
  revision of the pools that clone from the source pool's transfers, found
  by a read just before its write; a clone created in between is not among
  them, and its pool keeps the old cntlr's address, and lacks the new
  one's, until its next change. When the replaced cntlr was the source's
  primary the copy waits that long. State: known issue; any change of the
  clone's pool, such as `dnvctl clone set-tr`, sends the paths again. Read
  from dnv's code; not run.
- **A clone source that cannot be reached delays its pool's primary.** The
  primary connects to a clone's source over one path after the other
  before it starts the pool's own mirrors, so a source that cannot be
  reached costs every converge of the clone's pool the controller node's
  bound on opening a connection for each of its paths, 3 seconds each, at
  a takeover too. State: known issue. Read from dnv's code; not run.

**The control plane**

- **A worker that reaches etcd but not the agents comes back to its pools
  while the cut lasts.** Section 6 describes it: while another worker of
  each of its roles runs, it gives its pools up 30 to 45 seconds after its
  last answer, joins again after a wait that doubles up to four minutes,
  and gives them up again, so those pools go undriven for about a minute
  at each return. A worker whose nodes are all down for real is taken as
  cut off as well. State: accepted: stop a worker that stays cut off,
  while another worker runs, to end its returns. The worker's scenario
  tests run the cut on fake agents; not run on real agents.
- **Worker membership windows.** Workers meet only in etcd. At every owner
  change two workers can drive the same pool, or none, for a few seconds.
  A worker learns of changes through streams from etcd. One whose stream
  loses another worker's heartbeats takes that worker for dead and drives
  its pools beside it for up to about a minute. A stream that loses
  changes while etcd's progress messages still arrive is never noticed,
  and what it follows stays as it was on that worker until a restart.
  State: accepted, by design: the agents' requests are whole and carry
  revisions, so driving twice does no harm, and a change is delayed, never
  lost.
- **A pool with a lost record waits for an operator.** A pool's record
  lists the names of its volumes and its other objects. When the record of
  one of them is gone from etcd, the worker sends the pool nothing and
  takes no reaction for it, a failover included. Removing that name from
  the pool's list instead makes the primary delete the volume's data for
  good. The status read names the lost record's key ([read what is
  wrong](operations.md#read-what-is-wrong)). Only a hand edit of etcd or a
  program's bug makes it. A clone's record that cannot be read, in any
  pool of the cluster, does more: every pool that has a transfer builds no
  request while it lasts, a failover's included, since the worker cannot
  tell which transfer that clone copies from; the worker replaces no dead
  cntlr in any pool of the cluster, with a transfer or not; and a cntlr's
  create or delete in a pool with a transfer, and a transfer's delete, are
  refused. State: procedure written for a volume's record, [restore one
  record from a backup](operations.md#restore-one-record-from-a-backup).
  For a record of another kind, a known issue: no safe way to put it back
  is known, since a backup's copy of such a record can be older than the
  pool's legs, health and hosts; ask for help, and never remove the name.
  Not run.
- **A node deleted with force keeps leftovers.** A node delete asks the
  node's agent. It is refused while the agent does not answer, reports a
  leftover or has not yet applied the node's latest desired state, and, on
  a disk node, while a side is on it. `dnvctl dn delete --force` and
  `dnvctl cn delete --force` delete the node without asking. Such a node's
  `dnv_tgt` keeps what the agent's last sweep had not removed, and its
  agent builds what its stored request names again each time it starts,
  until the agent's local files of that node are deleted. A disk node's
  store keeps its name, which carries the old node's id, so a new node on
  the same disk is refused until that store is removed by hand. A dead
  disk node cannot be deleted while a side is on it, with force too. State:
  procedure written for the removal of a node ([remove a
  node](operations.md#remove-a-node)), for what a forced delete leaves
  ([leftovers on a node](operations.md#leftovers-on-a-node)) and for the
  reuse of a disk ([reuse a disk from an old
  node](operations.md#reuse-a-disk-from-an-old-node)). No suite removes a
  forced delete's leftovers by hand or reuses a disk.
- **An object in a `dnv_tgt` that carries a name of dnv but does not read
  as one is never removed.** An agent removes only what it can tell is
  its own: an object whose name reads as one of dnv's names of its
  cluster and node, exactly. An object whose name has dnv's form but
  breaks it, such as one a newer build made, or one an operator made by
  hand, stays until an operator removes it. And a host-facing subsystem
  that names no request of the node's but carries dnv's model name and a
  serial of dnv's form is removed after 30 seconds, as a leftover of dnv's
  own. State: accepted: leave each `dnv_tgt` to dnv. Read from dnv's
  code; not run.
- **A corrupt cdc entry withdraws its subsystem from hosts.** A cdc entry
  is the record in etcd that the cdc serves for one subsystem. Only a hand
  edit or a bug corrupts it. State: accepted.
- **Two slips of the worker and of the agent's sweep.** A pool's only
  cntlr that reported a restarted `dnv_tgt` and then stopped answering is
  still made primary again under a new term, which reaches no one; its
  replacement on another controller node then waits the cntlr threshold
  again, up to 600 seconds later at the default. And a controller node's
  agent that holds the records of two controller nodes, as when a node was
  created again under a new id on the same machine, removes the other
  record's subsystems at the next request of the whole node it gets.
  State: known issue. Read from dnv's code; not run.

**Hosts**

- **A fault only a host sees never fails over.** The worker reads the
  agents, never a host, so a primary that the hosts cannot reach while
  its agent answers stays the primary. Section 6 gives the steps: disable
  the standbys the hosts cannot reach, then the primary, but the primary
  only while an enabled standby with no health epoch that the hosts reach
  is left, and enable each disabled cntlr again after the failover. A
  disabled cntlr is never made the primary and never replaced. When
  another cntlr takes the role but a minute later has still not reported
  its stack built, as when its agent refuses the request that makes it
  primary, the hosts' IO waits on its path: do not enable the old primary
  while the hosts cannot reach it, since the worker can then give it the
  role back, and the cdc stops listing the new primary, so a host that
  follows the discovery log drops its last path. Disable the new primary
  only while another enabled standby with no health epoch that the hosts
  reach is left; otherwise repair the network first, then enable the old
  primary and, once it shows no health epoch and the hosts show its path
  live, disable the new primary. State: procedure written, [a fault only a
  host sees](operations.md#a-fault-only-a-host-sees); the worker suite runs
  the disable on fake agents, and the fault itself is not run. A signal
  from the hosts into the worker is not built.
- **An nvme-stas host loses every path when its discovery daemon is
  away.** nvme-stas has two daemons: stafd talks to the cdc, and stacd
  connects the paths. stacd reads a missing stafd as an empty discovery
  log. With the tutorial's setting, which lets stacd disconnect what it
  connected itself, it drops every path it made at its next start or at
  its next pass over its connections. A reload, a removed controller, a
  device audit or one of its timers starts such a pass. This is read in
  the source of nvme-stas 2.3.1. To restart stafd, stop stacd first,
  which keeps its connections when it stops; restart stafd; once stafd
  holds its connection to each cdc again and their discovery logs name
  every subsystem the host uses, or, with a cdc away, once the cdcs it
  reaches still list every path the host must keep, start stacd. State:
  procedure written, [restart nvme-stas](operations.md#restart-nvme-stas);
  the order is not run.
- **A host keeps a withdrawn path.** A path connected by hand, or to a
  controller named in stacd's own configuration, is never dropped. A cdc
  cut off from etcd keeps listing a failed-over primary, and so does a cdc
  whose watch of etcd stopped getting changes while it still gets etcd's
  progress messages, until its next full read of etcd, at most 300 seconds
  later; such a cdc also lists the new primary only then. Such a host's
  IO to the old primary fails with a path error once the old primary's
  lease has ended, and the host holds it until it has a path to the new
  primary. While a host still holds the path of a cntlr that was lost, it
  also gets no path to the cntlr that replaces it, which takes the same
  range of controller ids: the host must drop the old path first, as
  nvme-stas does once the cdc stops naming it. A Kubernetes node drops it
  only once another path of the volume shows the volume, so on a pool of
  one cntlr it keeps the old path, and the volume waits (the next entry).
  State: procedure written, [a host that keeps a withdrawn
  path](operations.md#a-host-that-keeps-a-withdrawn-path); the end-to-end
  suite's `cutoff` case writes on a path to the old primary alone and sees
  the write complete once the host has a path to the new primary; the
  procedure's own steps are not run.
- **A Kubernetes mount waits for ever when no cntlr of its volume comes
  back.** The node plugin's connect keeps reconnecting through an outage
  of every path, however long, and the IO waits. So the mount survives a
  long outage. It survives a cntlr replacement on a pool of one cntlr only
  while the old path lasts until the new path has joined, and the new
  path cannot join while the old path holds the controller id that the
  new cntlr gives the node (the entry above). The plugin then keeps the
  old path, which keeps reconnecting, and the mount waits until that path
  ends, by a reconnect refused with "do not retry" or by the operator's
  `nvme disconnect`; the mount does not survive that end (the next entry).
  A pod blocked in that IO cannot be stopped until the operator runs
  `nvme disconnect -n` with the volume's subsystem NQN on the node.
  Nothing reports a dead mount. State: procedure written, [a Kubernetes
  mount that lost its last
  path](operations.md#a-kubernetes-mount-that-lost-its-last-path), not
  run; accepted, and no fix is planned.
- **A Kubernetes mount does not follow a new device.** A reconnect refused
  with "do not retry" ends for good. Once the subsystem's last connection
  is gone, the mount keeps the dead device, and a later connect makes a
  new device that the mount does not follow. The node plugin mounts a
  filesystem volume once on each node, and a pod that starts on that node
  while this mount stands gets it as it is, the dead device with it. So
  the volume's pods must stop, and the plugin must unmount the volume on
  that node, which it does once no pod of the volume is left there,
  before a new pod mounts the new device. A raw block volume, which a pod
  gets as a bare device, needs only a new pod. State: procedure written,
  [a Kubernetes mount that lost its last
  path](operations.md#a-kubernetes-mount-that-lost-its-last-path), not
  run; accepted, and no fix is planned.
- **A host whose cdcs leave out some pools drops those pools' volumes.**
  Each cdc serves the pools of the ranges its `--range` flag names, a
  range being a fixed part of the pools, and nothing checks that every
  range has a cdc. When every cdc a host follows answers and none serves
  some pools, because no cdc is started with their range or the host's
  list leaves out every cdc that serves them, the host drops the paths of
  those pools' volumes as after a detach. On a host that uses nvme-stas,
  the volumes' IO then fails and writes not yet flushed are lost. On a
  Kubernetes node, which follows the cdc addresses of its own
  configuration and no other, their mounts fail, and their pods must be
  stopped and started again, as for a mount that does not follow a new
  device. A cdc restarted to serve fewer ranges does the same to the pools
  it gives up, until the hosts follow a cdc that took them. A change of a
  host's list takes effect only when nvme-stas or the plugin starts again.
  So the order of a change is: start the new cdcs first, while the old
  ones still serve every pool; then change every host's list, restarting
  nvme-stas or the Kubernetes plugins; only then make an old cdc serve
  fewer pools or stop it. State: accepted; the ranges and the lists are
  configuration. Procedure written: [give hosts the cdc
  addresses](operations.md#give-hosts-the-cdc-addresses) for every host
  and [for the Kubernetes
  driver](operations.md#change-the-cdc-addresses-of-the-kubernetes-driver).
- **A cntlr replacement on a one-cntlr pool can cost the volume its
  path.** This happens when the old path's reconnect is refused with "do
  not retry" before the new path joins. It also happens when the new cntlr
  gives the node the controller id that the old path, still reconnecting,
  holds: the new path cannot join, and the mount waits until the old path
  ends. State: accepted; use two cntlrs per volume, as [the CSI
  tutorial](tutorial_csi.md) says where its one-machine class asks for
  one. For a Kubernetes volume whose new path cannot join: procedure
  written, [a one-cntlr Kubernetes volume after a cntlr
  replacement](operations.md#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement),
  not run.

## 7. Maintenance actions

Every maintenance action should have a tool and a document. The tables say
what exists. "Tool" is a dnvctl command, a gateway call, what the worker
does by itself, a file of the install kit in the release's `deploy/`
folder, or a `dnv-agent` command an operator runs by hand on a node. "Doc"
names the document with the steps. The two tutorials are [dnv on one
machine](tutorial_all_in_one.md) and [dnv under Kubernetes on one
machine](tutorial_csi.md). "Operations doc" names [the operations
doc](operations.md), the procedures an operator follows by hand; the list
at its top names each of its sections by subject: where to start, the
forced-start guide, nodes, the networks, pools, volumes, the control
plane, Kubernetes and hosts. A row's state uses the words of the list at
the top of this document, or "done": the action has its tool and its doc.
Each row names the suite case that runs the action, or says that none
does. Section 6.1 and the tables give some short steps; the section
"Steps to know" below says what three of the longer procedures rest on.

### Nodes

| Action | Tool | Doc | State |
|---|---|---|---|
| Add a disk node or a controller node | `dnvctl dn create`, `dnvctl cn create` | the tutorials | done; the end-to-end suite's setup and the tutorial suite create every node |
| Choose a node's location: the machine's host name by default, or a location the operator names | `--location` of `dnvctl dn create` and `dnvctl cn create` | the operations doc, [Choose a node's location](operations.md#choose-a-nodes-location) | procedure written; the end-to-end suite names a location for every node and checks that each group's legs sit on different disk node machines; the default location is run by the gateway's unit tests alone |
| Prepare a node: the hugepages, the cores and the memory of each role's `dnv_tgt`, the drives of the `pcie` kind bound to the vfio-pci driver, the start-up config of each role, the units of `dnv_tgt`, of the node preparation and of the agents with their start order, the network, the firewall and time sync | the kit in the release's `deploy/` folder: the units of `deploy/systemd/`, among them `dnv-tgt@.service` and `dnv-node-prep.service`; the start-up configs, settings and node preparation script of `deploy/dnv/`; the firewall example `deploy/nftables/dnv-filter.nft`; `dnv-agent check dn` and `dnv-agent check cn`, the node check, which reports what a node lacks and how to fix it | the operations doc, [Prepare a node](operations.md#prepare-a-node) and [Check a node before it joins](operations.md#check-a-node-before-it-joins) | procedure written; the end-to-end suite runs the node check on every node of its run and fails on any failed line but those of the hugepages and the transport caps, which its run cannot pass, as its nodes share one hugepage pool and each node's settings folder holds the start-up config of its own role alone; the node check's own run on the test machine, part of the automated pass, checks each role's `dnv_tgt` as the kit starts it and fails on either line; the tutorial suite runs the node preparation script and the node check of both roles; the conformance suite, which checks each call dnv makes against a real `dnv_tgt`, starts each role's `dnv_tgt` of both builds as its unit does, and reads back each setting of the start-up configs. No suite installs the kit's units or boots a machine with them, and none runs a `pcie` drive, the IOMMU or the vfio-pci binding, which unit tests alone check |
| Stop, start or upgrade a machine's `dnv_tgt`, one machine at a time | `systemctl stop`, `start` or `restart` of `dnv-tgt@dn` or `dnv-tgt@cn`; on a controller node, a planned handover of each primary first, by `dnvctl cntlr set-enabled` | the operations doc, [Stop, start or upgrade a machine's dnv_tgt](operations.md#stop-start-or-upgrade-a-machines-dnv_tgt) | procedure written; the disk-node and controller-node smokes, short tests of each agent role on the test machine, kill a `dnv_tgt` and start it again, and the controller-node smoke runs the planned handover of step 1; the end-to-end suite's `copy` case kills a disk node machine's `dnv_tgt` and agents in the middle of a migration's copy. No suite stops a `dnv_tgt` in order under a pool or installs a new one |
| Recover from a `dnv_tgt` that ended | systemd starts it again; the worker takes over the primaries of a controller node, and the primaries take a disk node machine's legs back | the operations doc, [A dnv_tgt restart](operations.md#a-dnv_tgt-restart) | procedure written; the lab's `takeover` case and the consistency campaign's `primary_kill`, `dn_kill` and `all_kill` scenarios kill `dnv_tgt` under writes and lose no write; the end-to-end suite's `react` case kills the primary's whole node twice, and its `reboot` case resets it. A machine's reboot, a power cut and systemd's start of `dnv_tgt` again are not run |
| Gather a node's state for a bug report | `dnv-agent collect` | the operations doc, [Gather a node's state for a bug report](operations.md#gather-a-nodes-state-for-a-bug-report) | done; unit tests on a stand-in `dnv_tgt` of each role; not run on the test machine |
| Disable a node | `dnvctl dn set-disabled`, `dnvctl cn set-disabled` | the operations doc, [Disable a node](operations.md#disable-a-node), which says when to disable and what a disable does not do: a standby on a disabled controller node can still become the primary | procedure written; the end-to-end suite's `ops` case checks the refusals of a new leg and a new cntlr on disabled nodes |
| Remove a node | `dnvctl dn delete`, `dnvctl cn delete`. Refused while a side or a cntlr is on it, and until the node's agent shows the node clean; `--force` deletes without asking the agent. | the operations doc, [Remove a node](operations.md#remove-a-node) and [Leftovers on a node](operations.md#leftovers-on-a-node) | procedure written; the tutorial suite deletes every node without `--force`, and the gateway suite runs the refusals and `--force` over fake agents; no suite removes a forced delete's leftovers by hand |
| Recover a disk node's fence record that does not decode | none: stop the node's agent, move the pool's fence record out of its store folder, start the agent; `dnvctl sp inspect-side` shows the export row that names the file and, after the steps, the fence | the operations doc, [A fence record that cannot be read](operations.md#a-fence-record-that-cannot-be-read) | not built, for a repair by dnv, which no request can make safe; procedure written, for the steps by hand; the dn agent's unit tests check that the export row names the file and the step, that no host is let in or taken off, that the file is kept, and that the fence begins anew once the file is gone; no suite runs the steps by hand |
| Replace a dead disk node | leg repair replaces its legs by new legs on other disk nodes; `dnvctl dn delete --force` once no side is on it | the operations doc, [Replace a dead disk node](operations.md#replace-a-dead-disk-node) | procedure written; the end-to-end suite's `react` case runs the worker's repair of a dead disk node's leg at short thresholds; no suite deletes a dead disk node |
| Replace a dead controller node | the worker takes over its primaries and replaces its cntlrs after `cntlr_unhealthy`; `dnvctl cntlr create` and `dnvctl cntlr delete` by hand; `dnvctl cn delete --force` once no cntlr is on it | the operations doc, [Replace a dead controller node](operations.md#replace-a-dead-controller-node) | procedure written; the end-to-end suite's `react` case runs the takeover and the cntlr replacement at short thresholds; no suite replaces a dead node's cntlrs by hand or deletes the node |
| A disk leaves dnv for good | none: remove its node, stop its agent, erase the whole disk with a step that writes zeros or erases for certain, and read it back | the operations doc, [A disk leaves dnv](operations.md#a-disk-leaves-dnv) | procedure written; not run |
| Reuse a disk from an old node | none: stop the agent; remove what dnv still built over the disk; remove the old node's store from the disk; delete the agent's local files of that disk node; start the agent; create the node | the operations doc, [Reuse a disk from an old node](operations.md#reuse-a-disk-from-an-old-node) | procedure written; not run as a whole: the disk node agent's unit tests check that it never makes a store over another one, and the disk-node smoke that it makes one on a disk it has not reported |
| See a node's live state and the cluster's capacity | `dnvctl dn inspect`, `dnvctl cn inspect`, `dnvctl cluster get-capacity`, which also says what pools of one shape can still get and which limit the cluster reaches first | the operations doc, [Read a node's state](operations.md#read-a-nodes-state) and [The cluster's capacity](operations.md#the-clusters-capacity) | procedure written; the end-to-end suite's `ops` case holds each inspect to what the node's `dnv_tgt` lists, and the gateway suite checks the capacity read over fake nodes |
| Compare a disk node's own free count with its record | `dnvctl dn inspect` shows the agent's count, `dnvctl dn get` the record's | the operations doc, [Read a node's state](operations.md#read-a-nodes-state) | procedure written: the counts are compared, never made equal; the end-to-end suite checks that they agree at the end of every case but the `upgrade` case, and no suite makes them disagree |
| Restart a node's agent | none; the node's `dnv_tgt` keeps serving, the agent answers "starting" while it rebuilds, and the worker waits for it up to the start hold | the operations doc, [A planned restart of an agent](operations.md#a-planned-restart-of-an-agent) | procedure written; the end-to-end suite's `react` case restarts the primary's cn agent this way, with its host connected, and nothing fails over; the disk-node and controller-node smokes kill an agent under IO, which goes on |

### Pools

| Action | Tool | Doc | State |
|---|---|---|---|
| Create and delete a pool | `dnvctl sp create`, `dnvctl sp delete` | the tutorials | done; every end-to-end case creates and deletes its pool, and checks that every disk node's space comes back and that no `dnv_tgt` keeps anything of it; the gateway suite's smoke case deletes a pool that holds a migration still copying, and the worker suite's drain case drains one, each checking that the migration goes and its new leg's disk node gets its space back |
| Grow a slice | the worker grows it by itself; `dnvctl sp grow-slice`, and `dnvctl sp withdraw-grow` for a grow whose group does not get ready | the operations doc, [A pool's space](operations.md#a-pools-space) | procedure written; the end-to-end suite's `ops` case runs a grow by hand and its `react` case the worker's; the lab's `auto_grow` and `growth` cases grow slices under loads; a withdrawn grow runs in the worker suite over fake agents |
| See how full a pool is, how far its volumes overcommit it, and how many metadata pages its stores still have | `dnvctl sp inspect` | the operations doc, [A pool's space](operations.md#a-pools-space) | procedure written; the lab's `no_space` and `auto_grow` cases fill a store and warn of its metadata pages |
| Change a pool's level | `dnvctl sp set-level` | the operations doc, [Change a pool's level](operations.md#change-a-pools-level) | procedure written; the end-to-end suite's `ops` case steps the whole ladder down and back, and the lab's `teardown_ladder` and `read_only` cases step it on the agents |
| Move a leg to another disk node | `dnvctl migr create`, `migr finish`, `migr cancel`, `migr cancel --force` | the operations doc, [Move a leg to another disk node](operations.md#move-a-leg-to-another-disk-node); the introduction explains the flow | procedure written; the end-to-end suite's `copy` case runs a migration to its finish, a cancel, kills of the new leg's machine and of the moved leg's machine, and a failover between a whole copy and its finish; the gateway suite's smoke case runs the forced cancel against a stand-in primary, refused while it reports the group's mirror running and taken once it reports none, and the dnvctl suite checks that `--force` reaches the request; no suite runs a forced cancel on real agents; a copy longer than a few minutes is not run |
| Repair a leg by hand | `dnvctl repair create`, `repair finish`, `repair cancel`, `repair abort`; the worker repairs by itself | the operations doc, [Repair a leg by hand](operations.md#repair-a-leg-by-hand) | procedure written; the end-to-end suite's `copy` case runs an operator's repair, and its `react` case the worker's |
| Set a pool's copy speed | `--fill-rate-mib-s` of `dnvctl sp create` | the operations doc, [A copy's speed](operations.md#a-copys-speed) | procedure written; the end-to-end suite's `copy` and `react` cases create their pools with a fill rate and check that every mirror takes it; no suite measures a copy's effect on the hosts' IO |
| Force-start a group | `dnvctl group inspect` shows each leg's record, and with `--leg` what a start from those legs would do or why it would refuse; `dnvctl group force-start`, `dnvctl group confirm-wipe`, `dnvctl group set-operator-in-charge` | [the forced-start guide](operations.md#the-forced-start-guide) | procedure written; the end-to-end suite's `react` case runs a forced start and a confirmed wipe on real agents, and the lab's `md_forced_start` and `data_forced_start` cases run a forced start of a metadata group and of a data group |
| Scrub a group, the compare of its legs | the worker asks for a scrub of each group in turn, every 30 days by default (`--scrub-days` of `dnvctl cluster create`); the status read shows what it found | the operations doc, [The scrub](operations.md#the-scrub) | procedure written; the lab's `scrub` case finds a changed copy of a data block and of a store's metadata block, and changes neither; the worker suite runs the schedule over fake agents; no end-to-end case runs a scrub. A repair of what a scrub finds is not built |
| Replace a cntlr by hand | `dnvctl cntlr create`, `dnvctl cntlr set-enabled`, `dnvctl cntlr delete` | the operations doc, [Replace a cntlr by hand](operations.md#replace-a-cntlr-by-hand) | procedure written; the end-to-end suite's `ops` case makes, disables and deletes a cntlr, and its `copy` case runs a planned handover; no suite runs the whole replacement as one sequence |
| Read a failover: where it stands, why it waits, and what the hosts saw | `dnvctl sp get`, `dnvctl cntlr inspect`, `dnvctl sp inspect-side` and `dnvctl cluster get-status`, with the worker's log | the operations doc, [Read a failover](operations.md#read-a-failover); the introduction explains the flow | procedure written; the lab's `standby`, `takeover`, `planned_handover` and `deposed_primary` cases, the controller-node smoke, and the end-to-end suite's `react`, `cutoff` and `copy` cases run takeovers and planned handovers and log their pauses; none of them follows the steps of the reading |
| Find a slow leg, and move it | `dnvctl cntlr inspect` for the primary's counters of each leg and namespace, `dnvctl dn inspect` for the disk's; `dnvctl migr create` to move the leg | the operations doc, [A slow leg](operations.md#a-slow-leg) | procedure written; the cn agent's unit tests check the counters in the inspect, and the lab's `leg_deadline` case fails a leg slower than its deadline and takes it back; no suite reads the counters of a slow leg, so the steps are not run |
| Recover a store that does not load, a slice's or a disk node's | none: dnv repairs no store's records and has no offline checker of a store; the status read shows the row, `dnvctl sp set-level` with the pool's own level has the primary try a slice's load again, and a restart of the disk node's agent a disk node's | the operations doc, [A store that does not load](operations.md#a-store-that-does-not-load) | not built, for a repair or a checker of a store; procedure written, for the steps by hand; the agents' and the worker's unit tests check the row and that it moves no role; the lab's `metadata_damage` case makes a slice store fail to load on a real `dnv_tgt`, and its `non_destructive_create` case a disk node's store; no case damages a store other than at its super block, and no suite runs the steps by hand |
| Change a pool's cntlid slots, the ranges of NVMe controller ids its exports use | `dnvctl sp set-cntlid-slots` | the operations doc, [Change a pool's cntlid slots](operations.md#change-a-pools-cntlid-slots) | procedure written; the end-to-end suite's `ops` case grows the slots and checks each cntlr's range |
| Change a pool's thresholds, timers or fill rate | none | — | not built |

### Volumes

| Action | Tool | Doc | State |
|---|---|---|---|
| Create, snapshot and delete a volume | `dnvctl td create`, with `--ori` for a snapshot; `dnvctl td delete` | the tutorials, for the create and the delete; the operations doc, [Snapshots](operations.md#snapshots) | done; the end-to-end suite's `ops` case makes a snapshot and waits until it is recorded as created; the lab's `snapshot`, `snapshot_torn` and `snapshot_delete_order` cases check snapshots against their origin's writes, across a kill of the primary and in both orders of delete |
| Export a volume to hosts; change its hosts | `dnvctl ss create`, `dnvctl ns create`, `dnvctl ss set-hosts`; a host taken off the list loses its connection on every controller node of the pool (section 5.4) | the tutorials, for the export; the operations doc, [Change a volume's hosts](operations.md#change-a-volumes-hosts) | done; the lab's `host_acl` and `host_cut` cases check the lists and the cut of a host, and the Kubernetes suite waits at each detach for the primary to end the old host's connections |
| Park a namespace | `dnvctl ns set-suspended`, `dnvctl ns set-dev` | the operations doc, [Park a namespace](operations.md#park-a-namespace) | procedure written; the end-to-end suite's `ops` case parks a namespace, resumes it, and points it at another volume, at a snapshot and back; the lab's `park` case parks one across a planned handover |
| Move a volume to another pool | `dnvctl xfer create` on the source; `dnvctl clone create`, `clone append-bm` on the destination | the introduction explains the flow; the operations doc, [Move a volume to another pool](operations.md#move-a-volume-to-another-pool), gives the whole flow | procedure written. The end-to-end suite's `copy` case runs a transfer and a clone within one pool and a clone across a planned handover of each pool; the lab's `live_migration` case moves a served volume to another pool under the same identity, driving the agents alone; the whole move through the gateway into another pool is not run |
| Clone from a source outside this cluster | `dnvctl clone create`, `clone set-tr` | the introduction explains the flow; the operations doc, [Clone from another cluster](operations.md#clone-from-another-cluster) | procedure written; not run from another cluster or from a target that is not dnv |
| Read a volume's written blocks | `dnvctl td get-bm` | the operations doc, [Read a volume's written blocks](operations.md#read-a-volumes-written-blocks) | procedure written; the end-to-end suite's `ops` and `copy` cases read the list of a snapshot and of a parked volume; reads in windows through `dnvctl` are not run |
| Grow a volume | none | — | not built |
| Show a snapshot's data under a volume's namespace, the way by hand for a revert to a snapshot | `dnvctl ns set-suspended`, `dnvctl ns set-dev` | the operations doc, [Park a namespace](operations.md#park-a-namespace) | procedure written; not a revert in place: the hosts then use the snapshot, and the volume stays beside it until a namespace points at it again or it is deleted; a revert in place is not built. The end-to-end suite's `ops` case points a namespace at a snapshot, whose data the host then reads and writes, and back to the volume, which the write did not reach |

### Control plane

| Action | Tool | Doc | State |
|---|---|---|---|
| Set up the control plane: etcd with the request limits dnv needs, the gateways, the workers and the cdcs | the kit in the release's `deploy/` folder: the units of `deploy/systemd/`, with an example unit for etcd, and the examples of settings in `deploy/dnv/` | the operations doc, [Set up the control plane](operations.md#set-up-the-control-plane) | procedure written; the tutorial suite starts etcd, the gateway, the worker and the cdc from a release archive by hand. The control plane started from the kit's units, an etcd of several members, a control plane on machines of its own and a start at boot are not run. When every program of a cluster starts, as after a power loss of the whole cluster, the workers must start after every agent: a worker that starts first, once its `--vote-grace-time` has run out, sees a node whose agent does not answer yet as failed. On a cluster of several machines, leave the workers' units off at boot, and start the workers once every agent has logged `agent started` ([Prepare a node](operations.md#prepare-a-node)); no program checks the order |
| Back up and restore etcd | etcd's own tools; `dnvctl cluster advance-ids` after a restore; `dnvctl cn check-restore`, which says pool by pool what the restore loses, before the agents' local files are reset | the operations doc, [Back up etcd](operations.md#back-up-etcd), [Restore etcd from a backup](operations.md#restore-etcd-from-a-backup), and [a new volume refused for an lvol that holds data](operations.md#a-new-volume-refused-for-an-lvol-that-holds-data) | procedure written; the end-to-end suite's `upgrade` case, an opt-in case, takes a backup and runs the restore's steps from it on real agents with one etcd member, under a host's writes. A backup schedule, a backup from one of several etcd members, a restore of several members or after a lost quorum are not run. The check does not see a pool none of whose controller nodes answers, and lists no disk node's sides. A pool whose term moved after the backup is a known issue (section 5.5), and so is the takedown of every primary once the workers start (section 6.1) |
| Recover an etcd that refuses writes because its store is full | etcd's own tools: `etcdctl compact --physical`, `etcdctl defrag --cluster`, `etcdctl alarm disarm` | the operations doc, [etcd refuses writes: its store is full](operations.md#etcd-refuses-writes-its-store-is-full) | procedure written; the worker suite's three-member mode runs the compaction, the defragmentation and the disarm over a small store; the raise of the quota is not run |
| Upgrade | the Go programs, every one at once; `dnv_tgt`, one machine at a time, while it serves through the Go programs' upgrade; `--version` on each program, and the version each running program logs when it starts | the operations doc, [Upgrade dnv](operations.md#upgrade-dnv) and [Stop, start or upgrade a machine's dnv_tgt](operations.md#stop-start-or-upgrade-a-machines-dnv_tgt) | procedure written; no suite installs one build over another. The end-to-end suite runs the parts: its `react` case restarts the primary's cn agent in order while its `dnv_tgt` serves, and nothing fails over; its `upgrade` case stops the control plane under a host's writes and restarts every agent. The units' `systemctl` steps are not run. Upgrading the Go programs one node at a time is not built. A downgrade is not supported |
| Run while the control plane is down | nothing to do, since the data plane serves; on a host where nvme-stas dropped every path of a volume, unmount its file system and mount it again on the new device, and check it with its own check tool only when the mount or the kernel log reports an error | the operations doc, [While the control plane is down](operations.md#while-the-control-plane-is-down) | procedure written; the end-to-end suite's `cutoff` case stops etcd under a host's writes, at shorter vote times than the shipped ones, and no write fails; the cdc suite's `outage` case stops every cdc for 900 seconds under a host's writes, and the host keeps its path; a longer outage, and the mount again on a host whose paths nvme-stas dropped, are not run |
| Handle the logs | `--log-level` on every program; SIGUSR1 and SIGUSR2 to a running program; JSON on stderr, no rotation | the operations doc, [The logs](operations.md#the-logs) | procedure written, with [the steps to read them](operations.md#read-the-logs); the end-to-end suite's `smoke` case checks by each record's level what an idle primary's cn agent and the worker log at the default level |
| See what is wrong across the cluster | `dnvctl cluster get-status` | the operations doc, [Read what is wrong](operations.md#read-what-is-wrong) | done; every end-to-end case reads it at its end, and the gateway suite checks its rows over fake agents |
| Give hosts the cdc addresses; front the gateways | none | the tutorials, for one host; the operations doc, [Give hosts the cdc addresses](operations.md#give-hosts-the-cdc-addresses) | procedure written; the cdc suite runs hosts that list several cdcs, and the gateway suite three gateways on one etcd. The move or the removal of a cdc, with the change of each host's list, and a front over several gateways are not run |
| Change the check intervals or a node's budget | none | — | not built |

### Hosts

| Action | Tool | Doc | State |
|---|---|---|---|
| Connect a host with nvme-stas | nvme-stas | the all-in-one tutorial | done; the tutorial suite runs it |
| Connect a Kubernetes cluster | the CSI driver | the CSI tutorial | done; the tutorial suite runs it, and the Kubernetes suite runs the driver |
| Restart nvme-stas | none | the operations doc, [Restart nvme-stas](operations.md#restart-nvme-stas); [dnv on one machine](tutorial_all_in_one.md) | procedure written: stop stacd first, restart stafd, and start stacd once stafd holds its connection to each cdc again and their discovery logs name every subsystem the host uses, or, with a cdc away, once the cdcs it reaches still list every path the host must keep; not run |
| Recover a host that keeps a withdrawn path | none; `nvme connect` to the listed cntlrs, then `nvme disconnect -d` of the withdrawn path, or, for a cntlr that was replaced, the drop of the old path first and then the connect (a drop of the host's only path fails the IO that waits on it and loses writes not yet flushed); a stale cdc's link to etcd repaired; a controller taken out of `/etc/stas/stacd.conf` and stacd restarted | the operations doc, [A host that keeps a withdrawn path](operations.md#a-host-that-keeps-a-withdrawn-path) | procedure written; the end-to-end suite's `cutoff` case has nvme-stas drop the old primary's path at a takeover, with no write failed; the procedure's own steps are not run |
| Recover a Kubernetes mount after the loss of its last path | none; `nvme disconnect -n` for a pod whose IO waits; for a filesystem volume, its pods stopped until the node holds nothing of the volume, then started again; for a raw block volume, a delete of the pod | the operations doc, [A Kubernetes mount that lost its last path](operations.md#a-kubernetes-mount-that-lost-its-last-path) | procedure written; the Kubernetes suite's `unstage` case runs the wait of a mount whose node is cut off; no suite makes a dead mount. Accepted, and no fix is planned |
| Free a Kubernetes volume a node still holds | none; find a device built over the volume with `lsblk` and its `holders`, and a copy of its mount in another mount namespace with `/proc/*/mountinfo` and `nsenter`, and end each once nothing uses it | the operations doc, [A Kubernetes volume held on a node](operations.md#a-kubernetes-volume-held-on-a-node) | procedure written; the Kubernetes suite's `unstage` case makes a copy of a mount held by another process; a device built over a raw block volume is not run |
| Change the cdc addresses of the Kubernetes driver | the config map, the Kubernetes record that holds the cdc addresses both plugins start with, and a restart of both plugins | the operations doc, [Change the cdc addresses of the Kubernetes driver](operations.md#change-the-cdc-addresses-of-the-kubernetes-driver) | procedure written; the Kubernetes suite's `failover` case changes the list of the controller plugin, the part of the driver that calls the gateway, alone; no suite restarts the node plugins with a new list |
| Start a Kubernetes node plugin that refuses to start | none; the plugin's log names the fact and its fix | the operations doc, [A Kubernetes node plugin that does not start](operations.md#a-kubernetes-node-plugin-that-does-not-start) | procedure written; unit tests of the node plugin check each refusal; not run in a suite |
| Keep a Kubernetes cluster's pods off dnv | the example network policy, [`deploy/networkpolicy.yaml`](../../deploy/networkpolicy.yaml) | [the CSI tutorial](tutorial_csi.md#keep-other-pods-off-dnv) | procedure written; not run: in the Kubernetes suite every dnv program listens on the test machine's loopback, which no pod's network reaches, so a policy has nothing to close |
| Handle the loss of a Kubernetes machine | the controller plugin's second copy; the out-of-service mark of Kubernetes, which an operator puts on a machine that is gone so that Kubernetes moves its volumes | the operations doc, [A Kubernetes machine is lost](operations.md#a-kubernetes-machine-is-lost) | procedure written; the Kubernetes suite's `detach` case checks that a detach waits until the primary has ended the node's connection; the loss of a second Kubernetes machine is not run |
| Recover a one-cntlr Kubernetes volume after a cntlr replacement | `nvme disconnect -d` of the old path, then, for a filesystem volume, its pods stopped until the node holds nothing of the volume and started again, or, for a raw block volume, a delete of the pod | the operations doc, [A one-cntlr Kubernetes volume after a cntlr replacement](operations.md#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement) | procedure written; not run |
| Recover a Kubernetes volume the node plugin will not format | none; the plugin formats only a volume that the driver made for a filesystem, which its record's attributes say, and whose first MiB reads as zeros; for a record with no such attribute, an operator writes the record again with it once sure the volume holds nothing; for data at the start, an operator reaches the volume through a pod that gets it as a raw block device, and zeroes the start by hand for a volume that never held data | the operations doc, [A Kubernetes volume the node plugin will not format](operations.md#a-kubernetes-volume-the-node-plugin-will-not-format) | procedure written; the Kubernetes suite sees the refusal of a volume written raw; the steps are not run |
| Recover from a fault only a host sees | disable each enabled standby with no health epoch that the hosts cannot reach, then the primary, but the primary only while an enabled standby with no health epoch that the hosts reach is left; if none is left, enable again each standby you disabled and repair the network; after the failover, enable each disabled cntlr again once the hosts reach it | the operations doc, [A fault only a host sees](operations.md#a-fault-only-a-host-sees) | procedure written; the worker suite's `reaction` case runs the disable on fake agents, which hands the role over; the fault itself is not run. A signal from the hosts into the worker is not built |

### Steps to know

These are three longer procedures and what each rests on. [The
operations doc](operations.md) gives their full steps.

**Back up and restore etcd.** The steps are in the operations doc:
[back up etcd](operations.md#back-up-etcd), [restore etcd from a
backup](operations.md#restore-etcd-from-a-backup) and [restore one record
from a backup](operations.md#restore-one-record-from-a-backup). A restore
brings the desired state back to the backup's time, so what was created
after it is lost with its data, and a pool whose layout changed since can
break (section 5.5). The suites and the tutorials run etcd as one member.
The worker suite also has a three-member mode, which stops one member,
compacts the store and fills it to its quota, but it backs up and restores
nothing, so a backup and restore of an etcd of several members is not run.

**Upgrade.** The Go programs are upgraded in lockstep. Every dnv program of
one etcd installation stops: its gateways, workers and cdcs, the agents of
every cluster it holds, and every CSI driver that talks to its gateways.
Every binary is replaced, `dnvctl` included, and only then does any
program start again. The workers stop first and start last. Each machine's
`dnv_tgt` serves throughout, so the hosts' IO goes on. There is no rolling
upgrade of the Go programs, since no message carries a build version, and
two builds that differ in a message would misread each other with no error.
`dnv_tgt` is upgraded one machine at a time, with its own steps: a
controller node after a planned handover of each primary on it, a disk
node machine by a stop in order and a start, one machine at a time, so
that no group loses two legs at once. An agent checks its `dnv_tgt` when it
connects and refuses one of a version of its calls that its build does not
know, so a release that changes that version cannot take these steps
(section 2). No build may replace a newer one: section 5.5 says why. No
test upgrades a running cluster from one build of the programs and of
`dnv_tgt` to another: the end-to-end suite runs only parts of these steps
(the Upgrade row above), so the upgrade is not run. [The
operations doc](operations.md#upgrade-dnv) gives the steps.

**Logs.** The programs log to stderr as JSON, one record per line, with no
rotation. Each program takes `--log-level`, the log level: the least serious
kind of record it writes, debug, info or warn. A running gateway, worker,
cdc, agent or CSI driver writes debug records from a SIGUSR1 on and goes
back to the log level it started with on a SIGUSR2. `dnv_tgt` logs to the
journal of its unit. Keep the logs on a file system apart from the agents'
local stores and etcd's data, and rotate them yourself: a disk the logs
fill is one the stores and etcd cannot write, and an agent whose store
cannot be written refuses every request, a failover's among them
(section 6.1). [The operations doc](operations.md#the-logs) gives the
steps.

### Notes on the maintenance tools

- **The data plane's behaviour under a failover rests on SPDK and on dnv's
  own modules, run on one test machine.** Failover safety and the forced
  start rest on the mirror, the gate and the store of `dnv_tgt`, which the
  data plane's own suites run on the test machine: the lab, the
  consistency campaign, the mirror's harness of fault scenarios and the
  suites of each module. dnv pins one SPDK release, v26.09, which is not
  one of the releases SPDK keeps fixing for a long time, and builds its
  store from a copy of SPDK's store code with changes of its own. A fix
  that SPDK makes, a security fix among them, reaches dnv only when dnv
  moves that copy and its modules to a newer SPDK, which is a project of
  its own; none of the defects dnv found in SPDK is reported to SPDK yet.
  An agent checks the version of the calls its `dnv_tgt` serves. A
  `dnv_tgt` built by another
  recipe than the release's is not run. State: accepted.
- **The node check reads one node.** It checks the hugepages, the core
  mask, the memory lock limit, the `dnv_tgt` program and its version, the
  running process and its role's settings, the transport caps, for
  the `pcie` kind the IOMMU and the vfio-pci binding, and the disk's block
  size and its volatile write cache, on the node it runs on. A controller node's check holds its core mask to the cap of IO
  queues that the disk node settings on the same machine name; nothing
  holds the caps of the disk node machines to the core masks of the
  controller nodes across machines (section 10). State: accepted.
- **Two start-up settings of `dnv_tgt` are not checked.** The agents hold
  each `dnv_tgt` to their role's start-up settings, and the node check runs
  the same check, but neither reads two of them: socket zero copy, off for
  both roles, and a controller node's bound on a TCP connect. A `dnv_tgt`
  started with a config that differs only there is accepted. With zero
  copy on, a read sent alone from a controller node to a disk node can
  stall for tens of milliseconds, and the load of a store not closed
  cleanly can take about ninety seconds rather than one or two. Without the
  bound, an attach to a disk node that takes no new connection waits about
  two minutes, longer than the worker waits for the controller node's
  answer, on every pass. State: known issue: keep the start-up configs as
  the release ships them. Unit tests hold the shipped configs to both
  settings.
- **A forced clone delete returns before the teardown is done.** Success
  means the teardown started. The operator polls the clone and the pool.
  State: accepted, by the dnvctl design. Procedure written: [the operations
  doc](operations.md#move-a-volume-to-another-pool) deletes the
  destination's namespaces first and polls the clone until it is gone.
- **An operator's repair takes only a leg the worker has judged
  unhealthy.** `dnvctl repair create` is refused for a leg with no health
  epoch, which the worker writes when the primary's report shows the leg
  failed; until then the leg is moved by a migration, which fills the new
  leg from the group's healthy legs as a repair does. State: accepted, by
  design. The gateway suite's smoke case and the gateway's unit tests check
  the refusal of a leg with no health epoch.

## 8. Waits a host can see

- **A takeover after a crash pauses the hosts' IO for more than 10
  seconds.** When a primary's machine or its controller-node `dnv_tgt`
  ends, the hosts' IO to its pools waits for the sum of four steps: the
  worker's detection, `primary_unhealthy` and two check rounds in a row
  that find the primary unhealthy, seen at the worker's next pass, which
  comes every `cntlr_interval`; the wait for the old primary's demotion,
  3 seconds at most; the fence round, in which every disk node of the pool
  takes the old primary off the legs and confirms it; and the new
  primary's wait of one lease and the margin, 4 and 3 seconds at the
  defaults, counted on its own clock from the last confirmation, during
  which it builds its stack. A crash never skips that wait, since no
  mirror of the old primary stopped in order. The detection and the hold
  differ with the crash. When the controller node's machine is down, the
  worker's checks get no answer, a missed round counts only once its own
  wait of one interval has run out, and the dead primary never reports its
  demotion: the detection takes about 6 to 10 seconds and the hold its 3,
  so the pause is about 16 to 20 seconds at the defaults. When the
  controller node's `dnv_tgt` alone ends, its agent still answers each
  round at once, with error rows: the detection takes about 4 to 8
  seconds and the hold 3 at most, so the pause is about 14 to 18 seconds,
  less when the old primary reports its demotion before the hold ends. The
  fence round and the parts of the build that outlast the wait add to
  both. These are estimates from the timers; [the
  introduction](introduction.md#status-and-limits) gives the same sums and
  the times measured. The pool's lease, leg deadline, margin and gate hold are set
  at its create and never change. The suites measure and log every pause,
  and none fails on its length. State: known issue. The lab's `takeover`
  case, the consistency campaign's `primary_kill` scenario and the
  end-to-end suite's `react` and `cutoff` cases run takeovers under host
  writes and lose no write.
- **A restart of a controller node's `dnv_tgt` costs each of its pools a
  new term, and a pool's first start waits a lease and the margin.** A
  `dnv_tgt` that starts again holds nothing, and a cntlr never serves
  again a term it served before. So after any restart of a controller
  node's `dnv_tgt`, by a crash, a kill, an upgrade or a reboot, each pool
  whose primary was on the node comes back only once the worker has given
  the pool a new term: by a takeover where a standby stands, or by making
  the same cntlr primary again where no other cntlr can take the role.
  The worker gives such a node no start hold, and the agent builds nothing
  under the old term, so the pool's hosts wait for the worker's detection,
  the fence round and the new primary's wait of one lease and the margin,
  4 and 3 seconds at the defaults, every time; no setting skips it, and
  while no worker runs the pool stays down. The same wait of one lease and
  the margin comes at a pool's first start after its create, since no
  mirror was stopped in order before it: every new pool, each new
  Kubernetes volume among them, waits those 7 seconds at the defaults
  before it serves. State: accepted: an agent that served a term again
  from what it finds on its node could serve beside a newer primary. The
  lab's `data_plane_restart` case kills the primary's `dnv_tgt` with and
  without a standby; [the introduction](introduction.md#status-and-limits)
  gives a first start's time.
- **A `dnv_tgt` that stalls for about a lease can cost its idle pools
  their lease.** A mirror counts its lease from when the newest IO each
  leg answered was sent, and probes a leg with no IO once that is a
  quarter of the lease ago. The mirror's own thread sends the probes and
  counts their answers. When that thread does not run for about three
  quarters of the lease, 3 seconds at the default, as when the machine's
  cores are taken away or one long step holds the thread, the newest IO
  each leg answered was sent a lease ago when it runs again, though every
  leg can be reached. Each such leg is failed while another healthy leg
  is left, and the primary takes it back with a copy of what it missed.
  The last healthy leg is never failed: when the newest IO it answered was
  sent that long ago too, as in a mirror with no IO, whose legs are all
  probed at the same time, the mirror loses the pool's lease for its term,
  the primary stands down, and the pool is taken over or gets a new term,
  with the pause of this section. A pool under steady IO renews its lease
  with each IO its legs answer and is exposed less. The same loss follows
  when a mirror's write of its own record hangs for a lease and the leg
  deadline, or when writes wait behind such a write for a whole lease.
  State: accepted: a primary that cannot tell a stall from lost legs must
  not go on serving. Give a controller node's `dnv_tgt` cores of its own.
  Read from dnv's code; not run.
- **A planned handover pauses the hosts that follow the discovery log.**
  The old primary keeps its path optimized and holds its hosts' IO in its
  gates, 20 seconds at most, while it stops its mirrors in order and the
  new primary is built; then it turns its path inaccessible and lets the
  held IO go to the new path. A host that keeps that path sees no moment
  with every path inaccessible. But the disable that starts the handover
  takes the old primary out of the discovery records at once, and a host
  that follows the discovery log, as the requirements ask, drops its path
  to it soon after: nvme-stas after its collection of a second and a
  half, the Kubernetes node plugin at its next pass. From then until the
  new primary serves, the host's only paths lead to standbys and read
  inaccessible: the host kernels of the tests hold its IO meanwhile, and a
  host whose kernel fails IO while no path serves, as the development
  kernels of Linux 7.4 do, fails it (section 5.4). That pause lasts the
  worker's next pass over the pool, the old primary's release, the fence
  round and the new primary's build. A primary that an operator disables
  before it has served its term, as one whose start still waits for a leg,
  is taken over instead, after five check intervals of waiting, 10 seconds
  at the default: its hosts' IO then fails with a path error and is tried
  again on the new path, where a handover would have held it. State: known
  issue: the gateway could keep a disabled primary in the discovery
  records until its role has moved. Read from dnv's code. The lab's
  `planned_handover` case checks the hold and the turn, and the
  controller-node smoke found no moment with every path inaccessible; the
  hosts of both are connected by hand and follow no discovery log. The
  end-to-end suite's `copy` case, whose host runs nvme-stas, runs planned
  handovers in the middle of a clone's copy and logs their pauses; no
  case runs a host that fails IO while no path serves.
- **A planned handover whose old primary releases slowly waits the lease and
  compares the legs.** The worker waits for the old primary's report that it
  has released its stack for 15 seconds at most, then fences it and promotes
  the new primary all the same. The new primary skips the wait of one lease
  and the margin only when every mirror of the pool was stopped in order and
  every leg confirmed the fence. A release that takes longer, as it can
  with very many slices, stores and mirrors, since it unloads every store and
  stops every mirror, is cut off by the fence partway: its mirrors were not
  stopped in order, so the new primary waits the lease and the margin, 7
  seconds at the defaults, its stores, not unloaded in order, read their
  whole metadata as they load, and its mirrors compare every region that
  holds data before their first read there, which slows the pool for hours
  on a large one. A disk node that does not confirm the fence within the
  round costs the lease and the margin too. The hosts' IO waits for all of
  it, up to the 20 seconds the old primary's gates hold it, after which
  they fail it with a path error and the hosts send it again on the new
  path. An old primary that dies in the middle of its release costs the
  whole 15 seconds before the fence. The old cntlr's `release_phase` stays
  at its hold step until the old primary reports. State: accepted: the wait
  ends 5 seconds before the gates' own bound, which leaves that time for
  the fence round and the promotion. Read from dnv's code; the worker's unit
  tests run a release that outlasts the wait, shortened, against fake
  agents, and no lane case does.
- **After a start that follows a crash, a pool reads slower until its
  mirrors have compared their legs.** A mirror keeps no record on disk of
  the regions its writes in flight touch (section 2), so a start after a
  crash, every takeover after a crash among them, compares every region
  that holds data across the legs, and makes each equal before its first
  read there. The pool serves meanwhile, slower, which takes hours on a
  large pool. A stop of a controller node's `dnv_tgt` by its unit, at a
  reboot of the machine too, is such a crash for every pool whose primary
  is on the node, unless each of those primaries was handed over first:
  the stop does not stop the mirrors in order. No command hands over
  every primary of a node; an operator disables each cntlr and waits
  ([stop, start or upgrade a machine's
  dnv_tgt](operations.md#stop-start-or-upgrade-a-machines-dnv_tgt)).
  State: not built. The lab's `takeover` case and the
  campaign's scenarios run such starts and compare the legs after them; no
  suite measures the compare of a large pool. No suite stops a controller
  node's `dnv_tgt` by its unit under a pool, and the lab and the end-to-end
  suite, which stop it with SIGTERM at the end of a case, check nothing of
  its pools after that stop. The conformance suite holds that a stop of
  the process is no stop in order of a running mirror; the units
  themselves are not run.
- **A host whose only path leads to a deposed primary waits.** Once the
  old primary's lease has ended, its gates fail every IO with a path error,
  so a host whose only path leads there waits until it holds a path to the
  new primary: a host on a pool of one cntlr, a host that follows no
  discovery log, or one whose cdc keeps a stale view (section 6.1). In a
  pool with no other cntlr, the worker makes the same cntlr primary again
  under a new term once the primary threshold has run out, and the host's
  IO goes on once it serves. Its IO neither completes nor fails
  meanwhile on a Linux host, whose native multipath holds an IO while
  every path reads inaccessible; a host that gives up on such a
  namespace after the ANA transition time, 10 seconds, as SPDK's own
  initiator does, fails it instead. State: accepted. The lab's
  `single_path` case holds a write on one path through a takeover, and
  the end-to-end suite's `cutoff` case a write of a second host on a path
  to the old primary alone: neither completes nor fails until the host
  has a path to the new primary.
- **A host still on the old primary's path meets path errors, never old
  data.** The disk nodes' fence takes the old primary off every leg before
  the new primary attaches it, and the old primary's gates check its lease
  on each IO and again at its completion, so nothing completes with
  success through the old primary once its lease has ended, and the new
  primary serves only after that. A host that keeps the old path, as when
  its connection to a controller node comes back after a network cut
  before the node has torn its stack down, gets path errors, and its
  multipath tries the IO again on the new primary's path. State:
  accepted. The campaign's `primary_stop` scenario stops the primary,
  takes it over and lets it run again: it writes nothing to a leg and
  serves nothing; the end-to-end suite's `cutoff` case does the same with
  a host's writes running, and no write fails.
- **A disk node that confirms its fence slowly lengthens a failover.**
  The worker waits for every disk node of the pool that answers its check
  rounds to confirm the new fence, up to five check intervals, 10 seconds
  at the default. A disk node takes the old primary off its legs only
  once that primary's connections there are gone. A disk node that
  confirms later is not waited for; its legs join the new primary once it
  does, and a group whose newest record calls such a leg healthy waits for
  it (section 6.1). A disk node too loaded to answer its check rounds
  costs every failover of its pools that wait while it stays so. While a
  disk node waits for an old connection to go, each further request for
  a side of that pool waits up to 30 seconds inside the agent, and a
  request for the whole disk node that arrives meanwhile waits behind it
  and holds the agent's other requests and reads. After a restart, the
  agent pays that wait once for each side of such a pool before it
  answers. State: accepted: the fence is never weakened, and a leg whose
  fence is not confirmed is never attached. The end-to-end suite's
  `cutoff` case checks that each of its failovers took one fence round
  with no disk node left out; a slow fence is read from dnv's code, not
  run.
- **At the levels from `NO_STORE` to `NO_SIDE`, hosts wait.** A pool's
  level takes its layers apart in steps. From the level `NO_STORE` down
  to `NO_SIDE`, the primary keeps the subsystem and its namespaces, whose
  gates, with no volume under them, fail every IO with a path error, so a
  host's IO waits until the level is raised again, as at a deposed
  primary. At the level
  `DISABLE` every cntlr of the pool removes the subsystems and their
  namespaces: the hosts lose their paths, and once a host's controller
  loss timeout passes, its IO fails and its device goes
  ([Change a pool's level](operations.md#change-a-pools-level)). At
  `READONLY` and `NO_CLONE` the gates fail writes and serve reads. State: accepted. The end-to-end suite's `ops`
  case holds a host's load at `NO_STORE`, a pause and never a failure,
  and the lab's `single_path` case holds a write in flight at that level
  until the level is back.
- **A snapshot holds its origin's IO for the time of its take.** A
  snapshot of a volume suspends the gates of the volume's namespaces on
  every slice at once, takes the snapshot in each slice's store, and
  resumes them, so that the snapshot is one point in time over all the
  slices. The hosts' IO to the origin waits meanwhile; the gates resume
  by themselves after 10 seconds at most.
  State: accepted. The lab's `snapshot` and `snapshot_diverge` cases check
  each snapshot against its origin's writes cut at that pause.
- **The delete of a snapshot can hold its volume's IO for the time of a
  merge.** When a snapshot that one volume still depends on is deleted,
  the store folds the snapshot's records into that volume, one write of
  records after another, and holds the volume's IO until it is done. No
  gate holds that IO and no deadline ends the wait; for a volume of
  several TiB a slice it is thousands of writes through the mirror. State:
  known issue. Delete large snapshots at a quiet time. Read from dnv's
  code; not measured.
- **A gate holds at most 1024 IOs; more fail at once.** Each namespace's
  gate on the primary holds the IO that reaches it while it waits: during a
  failover's gate hold, a planned handover's hold of 20 seconds at most, a
  snapshot's take, the drain of a park, a slice stacked again in place, a
  hold on an error below the gate, and a wait for space while the pool
  grows. It holds 1024 IOs at most, and an IO beyond them fails at once
  instead of waiting in the gate: with the hold's path status, which the
  host's multipath sends again and a host that fails IO while no path
  serves fails (section 5.4), or, during a wait for space, with Capacity
  Exceeded, which a Linux host sends again up to five times. One host with
  8 queues of depth 128 reaches that count alone; two hosts, or deeper
  queues, meet path errors where this page promises a pause. Held IO also
  keeps its data buffers, from pools that every volume of the controller
  node shares, 1024 large buffers at SPDK's default, so a held busy volume
  can stall the others' IO on that node. A volume that waits for space
  holds its buffers for the gate hold at most, on each try; two namespaces
  of one volume hold twice as much. The pools grow with an `iobuf`
  subsystem in the controller node's start-up config ([the operations
  doc](operations.md#stop-start-or-upgrade-a-machines-dnv_tgt), step 5); the
  gate's count does not change. While a gate fails IO with a path error
  and its path still reads as serving, as an old primary's does from the
  end of its lease until the new primary serves, a host sends each IO
  again at once, in a loop, which costs processor time on the host and on
  that controller node, and no error. A host that resets or disconnects
  during a hold makes the controller node reset the gate after 10 seconds:
  the held IO of every host of that namespace is then given back to be
  sent again, which counts against each host's limit of tries. State:
  accepted. Read from dnv's code; not run, not measured.
- **A clone whose source comes back after a load without it holds its
  pool's IO while its slice is stacked again.** A clone's volume whose
  store loaded while its source could not be reached serves no IO
  (section 6.1). Once the source is back, the primary stacks that slice
  again in place: every gate of the pool that passes or holds IO is
  suspended, 20 seconds at most, while the slice's store is unloaded and
  loaded again with the source, so every volume of the pool pauses, not
  the clone's alone. State: accepted. Read from dnv's code; not run: the
  lab's `clone_takeover` and `clone_source` cases do not combine a load
  with a source that cannot be reached.
- **One unreachable cntlr of a clone's source can stall the destination
  pool's IO.** While a clone copies, a cntlr of its source pool that is
  down makes new IO channels to the source fail; a thread that opens one
  then queues the IO of every volume of that slice until the cntlr is back
  or replaced. A delete with force of that clone waits as long, since its
  detach waits for the reads held up so. dnv does not switch the dead path
  off: SPDK's call for it, when it meets the reconnect that path keeps
  trying, can break the controller node's `dnv_tgt`. State: known issue.
  Read from dnv's code and SPDK's; not run.
- **A detach of the Kubernetes driver, and the attach that follows it,
  wait until the primary has ended the old host's connection.** A detach
  takes a Kubernetes node off a volume's list of hosts, and then waits
  until the cn agent of the volume's primary reports the row of the
  volume's subsystem ok at that change's revision or a later one. The cn
  agent takes the host off once every gate of the subsystem is idle, which
  ends the host's connections, and waits for them to go, two minutes at
  most: one converge of the primary, a second or two in the common case.
  An attach that puts a node on the empty list waits for that report at
  the revision it read before it writes the node, and reads again when the
  pool's revision moves on, so that it keeps the new node out until the
  old host's connection has ended. A host that connects just as it leaves
  the list can show its connection only after that converge has looked:
  the converge that the attach's write brings ends that connection right
  after. Kubernetes gives each call 15 seconds, then tries it again, with a
  pause between tries that grows from one second up to five minutes; the
  driver bounds a call to two minutes, or to its caller's limit when that
  is shorter. A primary whose cn agent does not answer holds both until it
  answers or another controller node becomes the primary, so the volume's
  new pod waits. A connection that outlives the cn agent's two minutes is
  watched no more, and the detach then ends with that connection still
  open (section 5.4). State: accepted: the attach's wait keeps a second
  machine out until the primary has ended the old machine's connection,
  and an attach that did not wait would let both machines write at once.
  The Kubernetes suite's `detach` case checks both waits, with the worker
  stopped so that no cn agent converges.
- **A Kubernetes volume stays on a node while something on the node holds
  its device.** The node plugin is the Kubernetes driver's part on each
  machine, and the kubelet is Kubernetes' own program there, which asks the
  node plugin to let go of a volume once no pod on that machine uses it.
  The node plugin lets go, and drops the volume's paths, only once nothing
  holds the volume's device: while something holds it, the kernel refuses
  to open it for exclusive use. A container can keep a copy of the node's
  mount of the volume in a set of mounts of its own, and the machine's own
  tools can build a device over a raw block volume, such as an LVM volume
  or an md array made of what a pod wrote there; the node plugin can end
  neither. Each request of the kubelet to let go then fails, naming the
  device as still held, and the volume stays attached to that machine, so
  no pod with it starts on another machine, until the holder goes. The
  same wait holds a volume whose unmount still writes what its pods had
  not flushed while no cntlr serves; it keeps those writes, and ends once
  a cntlr serves again. State: procedure written, [a Kubernetes volume held
  on a node](operations.md#a-kubernetes-volume-held-on-a-node). The
  Kubernetes suite's `unstage` case makes both the wait for a cntlr and a
  copy of the mount held by another process; a device built over a raw
  block volume is not run.
- **A volume whose IO waits on a Kubernetes machine holds one of the node
  plugin's 32 command slots.** When no cntlr of a volume serves a machine,
  the node plugin's command that reads or unmounts the volume there waits
  until one serves again, and no signal ends it. The node plugin runs one
  such command for each volume at a time, so the kubelet's later tries do
  not add more, and its connects have slots of their own. But when 32
  volumes wait at once on one machine, no other volume can be made ready
  there until one of them ends. State: accepted: each such wait ends once
  a cntlr serves the volume again, and so many volumes without a cntlr on
  one machine is itself an outage. Not run.
- **A cntlr or a cdc that does not answer holds up a Kubernetes node.** The
  node plugin makes its connects and its reads of the cdcs' answers one at
  a time and bounds each by a few seconds, but no signal ends some waits in
  the kernel: the first command of a new connection, a read of a cdc's
  answer on a connection that stays open, and the close of a connection to
  a cdc that does not answer. A cntlr or a cdc that keeps its connection
  open and does not answer holds up every new volume and every path change
  on that node for about a minute, or a little more. A cdc whose machine
  stops costs each Kubernetes node one such wait, until the kernel finds
  the connection dead: 45 to 60 seconds on the Ubuntu kernels dnv is
  tested on, which wait half a keep-alive period before they end a dead
  connection, and 30 to 45 seconds on a kernel without that delay. A cdc
  that still answers the kernel's keep-alive messages and not the read
  costs the kernel's admin timeout, 60 seconds at its default, plus that
  delay of 15 seconds, on each try. A cntlr that does not answer the first
  command of a connection costs up to the admin timeout. State: accepted.
  Read from the kernel's code; not run.
- **Many pools built at once age the disk nodes' side reports.** While
  controller nodes build many new primaries at once, the disk nodes build
  many new sides, and their reports of the sides they have built can grow
  older than a check round allows, so those rounds count as missed. At the
  default side threshold this starts no leg repair; a side threshold set
  under a few tens of seconds could repair a healthy leg during such a
  build. A Kubernetes cluster that creates many volumes at once makes this
  shape. State: accepted at the default thresholds. The end-to-end suite's
  `many` case, an opt-in case, builds up to eight pools at once and logs
  the check rounds of the build; a short side threshold is not run.
- **A store's load holds its node's other work.** A store's load runs to
  its end inside its converge, 60 seconds plus one millisecond per
  metadata page at most, and the loads of a controller node's stores run
  one after another on one thread of its `dnv_tgt` (section 10). A request
  of the whole node that comes meanwhile waits for it, and holds every
  other converge of the node behind it, and no read of the node's state
  starts while it waits, so the reports of every object of the node age:
  the worker can count the node's check rounds as missed, and on a
  controller node the node's primaries can fail over. A load after a crash
  reads the store's whole metadata, which takes longest. State: accepted.
  The lab's cases load stores after crashes; a load slow enough to age a
  node's reports is read from dnv's code, not run.
- **Clocks can make a reaction come early or late.** Two clocks count. A
  worker's clock: a health epoch is the clock of the worker that set it,
  and every threshold compares it with the clock of the worker that reads
  it. A worker that finds an epoch later than its own clock, as after a
  step back of its clock, or when another worker with a faster clock set
  the epoch and then stopped, writes its own time over it, so the
  threshold counts from there and waits its own length at most. A worker
  whose clock runs ahead of the one that set the epoch reads it older than
  it is, and its failover, cntlr replacement or leg repair can come early
  by the difference. A node's clock: the worker reads how old an agent's
  report is by the node's clock, so after the node's clock steps back,
  reports read younger by up to the step, and a node whose reads hang is
  taken for unreachable up to the step later. When the agent also
  restarts, the worker forgets the newest report time it saw from that
  node, so the new reports count from the round after the restart. No
  clock decides the safety of a failover: the new primary's wait counts
  on its own clock alone, and the disk nodes' fence and the mirror's lease
  compare no time across machines. One clock does count inside an old
  primary: its lease runs on its processor's cycle counter. A machine that
  its hypervisor pauses and resumes, for a snapshot or a move of the
  virtual machine, can come back with that counter where it stopped. An
  old primary paused for longer than a takeover then still counts up to
  one lease as left, and can complete, for a host that still reaches it, a
  read of space its volume never wrote, while the new primary has written
  there. It reads and writes no leg, since the disk nodes have fenced it.
  State, for this: known issue, for controller nodes on virtual machines
  that are paused; not run. State: accepted for a clock that runs
  ahead and for the reports that read younger after a node's clock steps
  back. Keep every machine's clock in time, as [the operations
  doc](operations.md#prepare-a-node) says. Unit tests of the worker; not
  run.
- **One slow request holds an object's check rounds.** The worker runs the
  requests and the check rounds of one node, side or cntlr on one loop, so
  that it sends that object one request at a time. A request to an agent
  that is alive but slow can wait 60 seconds, and no check round of that
  object runs meanwhile, so the failover of a primary whose converge hangs
  comes more than a minute late, and a change that comes again within
  each such wait can keep the object's health from being judged with no
  end. A controller node's agent goes on with a request the worker gave
  up, as a store's load or the release of a primary role can outlast
  those 60 seconds, and the next request of that cntlr, a demotion or a
  promotion, waits until it ends. State: accepted: the one loop, and the
  agent's one request at a time for each cntlr, are what keep two
  requests of one object apart. Read from dnv's code; not run.
- **Reactions read a state the primary reported a while ago.** The
  primary's last answer is at most one interval old, and the state it
  reports can be up to three intervals older still: at most four
  intervals, 8 seconds at the default, and more just after a pause in the
  rounds. A failover, a cntlr replacement, a grow or a repair can follow a
  row that has changed since, or be refused by one. State: accepted, by
  design. Not run.
- **A controller node's build that stopped waits while no worker drives
  the pool, and while the node's local-store disk refuses writes.** The
  agent converges only when a request comes, once at its own start, and
  in the background waits it hands a long poll to. What a converge could
  not build waits for the request the worker sends again once a check
  round names it: a new primary's stack after a failover, a leg to take
  back into its mirror, a forced start, a clone's build. While no worker
  drives the pool, as before a new worker takes it over, that wait lasts
  until the new worker's first check rounds. While the controller node
  cannot save to the disk of its local files, the agent refuses every
  request, so the wait lasts as long as the fault, unless the agent
  restarts. State: accepted; a disk that refuses writes already stops
  every change of the node (section 6.1). Not run.
- **Other waits, some of which only the operator ends.** A grow whose new
  group cannot get ready waits while a repair, a migration, a forced-start
  mark or the operator-in-charge flag acts on that group. The worker ends
  its own repairs, and clears a forced-start mark once the primary
  reports the start done. Three of these holds can last until the
  operator acts:
  - an operator's repair, which the worker never drives, until the
    operator finishes or cancels it;
  - the operator-in-charge flag, which only the operator clears, with
    `dnvctl group set-operator-in-charge --grp <group id>
    --operator-in-charge=false` ([taking the group's repairs
    over](operations.md#taking-the-groups-repairs-over));
  - a migration, until the operator finishes or cancels it; the worker
    ends one only when another leg of its group goes bad.

  A fourth hold, a forced-start mark whose start waits or is refused, can
  last until the operator acts too: it holds the grow until what holds the
  start ends, or until the operator withdraws the mark with
  `dnvctl group force-start --grp <group id> --cancel` ([a forced start
  that does not act](operations.md#a-forced-start-that-does-not-act)).
  Outside a failover and a cntlr replacement of the primary, the worker's
  hold delays the cntlrs' requests by up to one check interval. In those
  two, the cntlrs but the old primary also wait for its demotion, three
  seconds at most, and for the disk nodes to confirm the fence, five check
  intervals at most (the failover entries above). A repair waits while its
  group's mirror does not run, until it runs again; that can take the
  operator's forced start ([the forced-start
  guide](operations.md#the-forced-start-guide)). A snapshot of a clone
  that still copies its source waits until the copy ends. The read-only
  level reaches a controller node only with its converge, so a host's
  writes go on until then. The cdc answers nothing before its first etcd
  scan, which waits as long as etcd does not answer, with the record
  `cdc waiting for first scan` once a minute; it delays hosts under a flood
  of new connections, and serves old addresses through an etcd outage.
  State: accepted. Each wait above that the operator ends stops at the step
  named there; the others end once what they wait for is done or answers
  again. The cdc's first scan and its old addresses last as long as etcd
  does not answer, and an etcd that does not come back takes the
  operator's restore ([restore etcd from a
  backup](operations.md#restore-etcd-from-a-backup)); its delay under a
  flood of new connections ends with the flood.
- **A write that needs space pauses its namespace while the pool grows.**
  Every IO of the namespace waits with it, reads too, for the pool's gate
  hold at most on each try; the wait ends when the grow lands. A grow that
  fails or takes longer than six gate holds ends as "No space left on
  device". Once a store that cannot grow has made such writes fail at once,
  they keep failing at once until the pool next changes, as by the delete
  of a snapshot or a volume, even when a host's discard alone frees room
  meanwhile. State: accepted. The lab's `no_space`, the end-to-end `react`
  and the Kubernetes `fill` run it.
- **A block that cannot be read on a group's last healthy leg slows its
  namespace and never reads as a media error.** The mirror does not fail
  its last healthy leg, so the error goes up to the namespace's gate, which
  holds the namespace's IO. The primary lets the held IO go on once within
  about a second, and the worker once in each of its check rounds; the read
  that fails again holds the gate again, and 20 seconds after it reached the
  gate it fails with a path error, which the host's multipath sends again.
  The other IO of the namespace goes on between the holds. No error names
  the block, and a repair or a migration that copies from that leg stops
  at it (section 6.1). Keep a second healthy leg in every group whose data
  matters: with one, the mirror fails the bad leg and reads the other.
  State: known issue. The lab's `gate_hold_resumed` case runs it for
  writes: in a group of one leg it fails writes on that leg and sees the
  gate hold, the primary let the held write go on once, the write that
  fails again hold the gate again, and the end of that hold fail it with a
  path error. A read that fails on a group's last healthy leg is
  read from dnv's code and not run: the lab's `dn_disk_error` case and the
  campaign's `leg_error` scenario fail a leg's IO only while other legs
  are healthy.
- **Disabling the last enabled cntlr stops the pool's IO with no
  warning.** A disabled primary with no enabled standby to hand its role
  to keeps its role, but the cdc stops listing it, so a host that follows
  the discovery log drops its last path, and the writes it had not flushed
  are lost. State: accepted, by the dnvctl design.

## 9. What cannot be seen

- **No metrics, no alerts.** The logs are the only alert: the records at the
  warn and error log levels are the ones an operator must look at. The Go
  programs log to stderr as JSON with no rotation, and each `dnv_tgt` to
  its unit's journal. The status read, `dnvctl cluster get-status`, shows
  what is wrong when a person asks: error rows, a subsystem's row that
  reads pending, health epochs, a group whose mirror is not whole or whose
  scrub found legs that differ, a store with no free cluster or with few
  metadata pages left, an auto-grow that cannot run, a repair, a migration
  or a clone that waits, a lost record and a worker that seems gone ([the
  operations doc](operations.md#read-what-is-wrong)). A subsystem no cdc
  serves and a frozen worker watch still show in a log line or not at all.
  A slow leg shows only when a person asks: the mirror fails a leg that
  does not answer within the pool's leg deadline, and nothing measures a
  leg's speed below it, so a leg that answers slowly slows its group's
  writes and reads healthy; a leg with no IO, to which the mirror sends a
  small probe of its own now and then, can be failed at the end of a lease
  all the same when every probe takes about half the lease or more, at the
  defaults close to its whole deadline of 2 seconds, and when it is its
  group's last healthy leg the pool's lease is lost instead (section 8);
  `dnvctl cntlr inspect` prints the IO counters of each leg and of each
  namespace, and `dnvctl dn inspect` those of a disk node's disk, read
  when asked; nothing keeps them or alerts on them
  ([a slow leg](operations.md#a-slow-leg)). A disk's own health is for the
  usual tools of the node, such as smartd and node_exporter. The worker's
  log records the reactions it applied and the ones it skipped. No dnv
  program serves metrics, profiles or health over a port, `dnv_tgt`
  included, though the CSI driver's manifests add a helper container that
  answers Kubernetes' health checks: on port 9808 at the address of each
  controller plugin copy's own pod, and on port 9809 on each Kubernetes
  node's loopback alone. State: not built; log handling is in [the
  operations doc](operations.md#the-logs).
- **A disk node's probe reads one block.** At most every ten seconds, as
  the node's state is read, a disk node's agent reads the first block of
  its disk, and a read that fails or does not end marks the node
  unhealthy, so that it gets no new leg; the node reads healthy again once
  a read succeeds. The probe does not see a disk whose blocks were
  overwritten from outside, which still reads and shows only when its
  store is next loaded; an image file removed or replaced while `dnv_tgt`
  holds it open; bad blocks elsewhere; a disk that fails writes alone; or a
  disk that answers within two seconds, however slowly. State: accepted:
  the probe says that the disk answers, not what it holds. The disk-node
  smoke shows a disk whose reads fail and then read again; the rest is
  read from dnv's code.
- **The status read sees what etcd and the primaries hold.** The status
  read asks each pool's primary alone, and no standby and no side. A
  standby's or a side's own trouble shows only once the worker sets its
  health epoch; the inspects show the rest. A failover of an unhealthy
  primary with no enabled standby to take the role, a leg repair the
  worker cannot create and a cntlr replacement that finds no controller
  node show only as a health line whose age grows; the worker's log names
  why. A disabled primary shows as a pool line, which says when no cntlr
  of the pool is enabled or the pool's level runs no reaction. It does not
  say when every enabled standby has a health epoch or an agent that
  refuses the worker's requests, which also lets no failover follow; the
  worker's log then shows `reaction skipped` with the reason `no
  candidate` or `candidate_refuses`. A primary that cannot be read, that
  is still starting or whose report is old reads unknown, never healthy. A
  worker that seems gone is a hint: the record a running worker writes in
  etcd every few seconds is older, by the gateway's clock, than twice the
  default time between two writes, and the gateway does not know a
  worker's own time between writes. No record keeps the time of a repair,
  a migration, a clone, a lost record or a refused grow, so their lines
  show no age, save the age of a row of the primary's report that a line
  shows. A pool shows a fixed number of lines at most, then one line that
  counts the rest. State: accepted. Every end-to-end case reads the status
  at its end and wants no line but those it left on purpose; the gateway
  suite checks the rows over fake agents.
- **A cntlr whose saved request its agent refuses reads healthy.** A cn
  agent refuses a request whose settings the worker would never write. A
  request in its local store that fails that check, which only a file
  written by hand or by a build of other rules holds, makes the agent
  build nothing for that cntlr and remove nothing of it, and report it
  with no row at all, so the worker reads its check rounds as clean. Only
  the agent's log shows it, by its records of an invalid stored conf,
  until a change of the pool sends the cntlr a newer request, which
  replaces the file. State: known issue. Never edit an agent's local
  files, and never start an older build on a newer one's files. Read from
  dnv's code; not run.
- **A scrub's finds are shown as counts.** The primary reports, for the
  group whose scrub runs, the regions where its legs differ, and for its
  other groups their counts alone, so that the largest report still fits
  in one message. The worker logs a count once each time it changes, and
  the status read shows it; nothing says which copy of a region is the
  right one, and nothing repairs it (section 2). A count includes regions
  whose legs differ only in space the store never wrote, so it is not by
  itself a sign of damage ([the scrub](operations.md#the-scrub)). State:
  accepted. The
  lab's `scrub` case finds a changed copy of a data block and of a
  store's metadata block.
- **A row's text shows only the start and the end of a long error.** An
  agent cuts every text it puts in a row of its report, or beside one, to
  a fixed length, so that the largest report still fits in one message.
  A longer text, such as an error of `dnv_tgt` with its whole message,
  keeps its start, which says what failed, and its end, which says why,
  with "..." between. The agent's log keeps one record of each call it
  makes to `dnv_tgt`, with the call's parameters and, when it failed, its
  error. State: accepted, by design.
- **Log records that say less than they seem.** A call that gives up after
  its rounds (section 10) fails with the error code ABORTED, and the
  message does not say which node changed. A record of an etcd write
  inside a transaction does not say whether the write was made. A line of
  `dnv_tgt` carries no trace id: SPDK writes lines of its own, so an error
  it logs for a call meets the agent's record of that call only by its
  time and the names of the objects the two share, and a busy node's
  journal can hold several calls on the same names within a second. State:
  accepted. Procedure written: [read the logs](operations.md#read-the-logs).
- **A store's load after a crash can take its slow path with no word in
  the log.** A load after a crash reads the store's records in batches;
  when it cannot set up its batches, as when memory runs short, it reads
  them one by one, which takes far longer on a large store, and in some of
  those cases no line says which way it went. Only the time of the load
  shows it. State: known issue. Read from dnv's code; not run.
- **Some readings mislead.** The row of a side that waits behind a
  refused fence always shows the current time as its age. The node check's
  IOMMU line reads ok for a drive that shares its IOMMU group with a
  device the kernel drives, which `dnv_tgt` then cannot open. And the old
  leg of a migration whose copy is whole reads unhealthy until the
  migration is finished. State: known issue. Read from dnv's code; not
  run.

## 10. Sizes and performance

The enforced sizes and the measured figures are in
[the introduction](introduction.md#status-and-limits). The limits of
design:

- **One primary per pool bounds a volume's throughput.** Every volume of a
  pool is served by its one primary, and slices split the work inside that
  node, never across nodes. To scale out, spread the pools across
  controller nodes. State: accepted; more than one active cntlr for a
  volume is not built.
- **The measured figures come from one test machine.** Every suite runs
  every node as processes on one test machine, whose cores the
  `dnv_tgt` processes of every node, the agents, the control plane and the
  hosts share. So the failover pauses and the other times that [the
  introduction](introduction.md#status-and-limits) gives are those of that
  machine, and no figure of throughput or latency on real machines, drives
  and networks is published. State: not run.
- **One subsystem per leg, a store's metadata on one thread, and a scale
  no run measures.** Every leg is an NVMe-oF subsystem of its own on its
  disk node, so the subsystems of a disk node machine, the queue pairs and
  the memory they take, and the connections to one `dnv_tgt` bound what one
  machine serves (the entries below). A slice store's metadata, its loads
  and its creates of volumes and snapshots, runs on one thread of the
  controller node's `dnv_tgt`, so the loads of many stores at a failover
  follow one another, and the pools of a controller node that holds many
  primaries come back one after another. State: not built: subsystems
  shared by the legs of one pool on one disk node, and a store's metadata
  over several threads. Not run: eight to sixty-four pools on one
  controller node, and thirty-two slices with mirrors of two legs or more;
  the end-to-end suite's `many` case, an opt-in case, runs up to eight
  pools, and its slice ceiling runs with mirrors of one leg, since more
  leg connections on one primary than that do not fit the test machine's
  memory and cores.
- **A disk node machine holds 4095 legs at the shipped limit.** One
  `dnv_tgt` serves every disk node of a machine, and its limit of
  subsystems, 4096 in its start-up config, is the machine's; the discovery
  subsystem takes one, so four disks at the 1,024 legs one disk may hold
  are one leg short. The export of a leg beyond the limit is refused. The
  agents accept a larger limit and refuse a smaller one: set
  `max_subsystems` in `/etc/dnv/dnv-tgt-dn.json` to the legs the machine
  is to hold and one more, size the role's memory by
  `deploy/dnv/dnv-tgt-dn.env`, and restart `dnv-tgt@dn`. State: accepted;
  a raised limit is run by the agents' unit tests alone.
- **A controller node's `dnv_tgt` holds 1023 subsystems at most.** Every
  cntlr of a pool, primary or standby, holds on its controller node one
  subsystem for each of the pool's subsystems, 4 at most, and one for each
  of its transfers, 4 at most. A controller node's `dnv_tgt` keeps SPDK's
  default limit of 1024 subsystems, one of them its discovery subsystem,
  while a controller node may hold 256 cntlrs: up to 2048 subsystems.
  Nothing in the gateway or the worker counts them. A create past the
  limit is refused and its row reads error, so the cntlr reads unhealthy:
  a primary is failed over, and a standby is replaced. The CSI driver's
  pools hold one subsystem each and stay below the limit. State: known
  issue; not run. Procedure written: [one pool for each
  volume](operations.md#one-pool-for-each-volume) gives the count.
- **A disk node's memory bounds its legs.** Each NVMe/TCP queue pair a
  disk node's `dnv_tgt` accepts, an admin one too, takes about 0.8 MiB of
  its hugepage memory, and a leg served to a controller node of C cores
  takes C + 4 of them. At its default memory, 2048 MiB, a disk node
  machine's `dnv_tgt` serves about 400 legs to controller nodes of one
  core, fewer than one disk may hold; `deploy/dnv/dnv-tgt-dn.env` gives the
  formula. These are estimates from SPDK's sizes of its structures, not
  measurements. State: accepted; set the memory of each machine from the
  formula. Not run.
- **The IO queues a disk node accepts bound a controller node's cores.** A
  controller node's connection to a leg opens one IO queue for each thread
  of its `dnv_tgt` that does IO on it: one for each core of its mask and
  three more. A disk node accepts 32 IO queues for each connection, so a
  controller node's mask holds 29 cores at most. A clone's connection to
  its source, a transfer subsystem on another controller node, opens one
  for each core and one more, and a controller node accepts 8, so the mask
  holds 7 cores at most, the default being one. A queue the target
  refuses fails that thread's IO through the connection, and as dnv's
  connections to legs and sources make no retries of their own, the mirror
  then loses the leg, or the clone's read fails. Each controller node's node check holds
  its mask to the caps that the role's settings files of its machine name;
  nothing holds the disk node machines' caps to the controller nodes'
  masks across machines. State: accepted. The node check's unit tests;
  the bound itself is read from SPDK's code, not run.
- **With a leg source address, a controller node's connections to legs and
  clone sources are bounded by its local ports.** A controller node's agent
  given `leg-src-addr` binds each of the node's connections to a leg or a
  clone source to that address before it connects, and the kernel gives each
  one a local port of its own: one for each leg controller's admin queue and
  one for each of its IO queues. So the node holds at most as many of these
  connections as the kernel's local port range has ports, 28,232 at the
  kernel's default, where without the setting the bound holds for each
  listener apart; raise `net.ipv4.ip_local_port_range` on a node with many
  legs ([the operations doc](operations.md#the-networks)). The same address
  serves the clones, so a clone source on another pool's controller node
  must route back to it. State: accepted; the setting is optional and off by
  default. Not run: nothing runs that many connections.
- **A host gets 8 IO queues on each path.** A controller node accepts 8
  IO queues for each host connection, whatever the host's CPU count. State:
  accepted; no host with many CPUs is measured.
- **A `dnv_tgt` serves a fixed number of calls at once.** SPDK's server of
  calls serves a fixed number of connections in each process, and a call
  an agent gave up at its timeout holds its connection until `dnv_tgt`
  ends it. The agents of one machine's role share their `dnv_tgt`, and
  nothing adds up the connections they hold: agents, pools and given-up
  calls beyond that number leave a caller with no connection, and its
  calls end with no answer. An agent keeps one connection open between
  its calls, and more only while its calls run at once. A call given up
  while every connection is taken still runs once one frees: a disk node
  agent's change of the primary a leg lets in, made for a fence, can then
  land after a later check of the leg, and let in the primary of an
  older fence or shut the current primary out of the leg until the next
  check round reads the leg's export and the agent mends it. State:
  accepted; for a fence's late call, known issue. The number is read
  from SPDK's code, the late call from dnv's code; not run. The
  end-to-end suite's run of thirty-two slices puts thirty-four disk node
  agents on each disk node machine's `dnv_tgt`.
- **An agent lists its whole `dnv_tgt` for each side and each cntlr it
  handles.** Each check round of each side makes the agent list every block
  device and every subsystem of the machine's disk node `dnv_tgt`, which
  all disk nodes of the machine share. The work of one round grows with
  the sides of the agent times the legs of the machine, and `dnv_tgt`
  writes the answers on the core that also serves the legs' IO at the
  shipped settings. On a machine of many legs the reads outlast their
  round, the reports age (section 8, "Many pools built at once age the
  disk nodes' side reports"), and leg IO waits behind the listings. A
  controller node's agent reads every object of its `dnv_tgt` at the start
  of each pass over a cntlr, and asks once more for each snapshot it keeps.
  Unit tests bring a disk node to 1,025 sides and a controller node to 257
  cntlrs on a stand-in for `dnv_tgt` and hold that they converge; no run
  measures the time on a real `dnv_tgt`. State: known issue: no suite runs
  a disk node machine of more than a few tens of legs, and the cost is
  read from dnv's code, not measured. A second core in the disk node
  role's mask spreads the legs' IO over both cores, so that only part of
  it waits behind the listings.
- **A subsystem create reads every pool's record.** To find the pools
  that hold the new subsystem's name, each create reads the records of
  every pool of the cluster. Under the CSI driver every volume is a pool
  (the entry "A CSI volume costs a pool" below), so a volume create costs
  more as the cluster grows. A cntlr's create and the worker's cntlr
  replacement read every pool's record the same way while the pool holds
  a subsystem, to keep a cntlr off a controller node of another pool of
  the same name. State: known issue.
- **A pool whose transfers some hundreds of pools clone from cannot change
  its cntlrs.** A cntlr's create, its delete and the worker's replacement
  of it raise the revision of every pool that clones from one of the
  pool's transfers, in one etcd transaction, and each such pool adds four
  checks to that transaction. Past about 410 such pools for a pool at its
  own limits, about 500 for a small one, the transaction is larger than
  etcd takes, and etcd refuses it on every try: a dead cntlr of that pool
  is not replaced, and no cntlr of it is created or deleted, until enough
  of those clones end. State: known issue; keep the pools that clone from
  one pool at one time below 400. Read from dnv's code; not run.
- **Every change of a pool sends the whole desired state to its sides and
  cntlrs.** A volume create sends the whole desired state to every side
  and cntlr twice: once for the create, and once when the worker marks the
  volume created. State: accepted.
- **A controller node's file of what it made for a pool only grows.** A cn
  agent notes, in a file of its local store, each volume it makes in each
  slice's store and each snapshot it takes, and takes no note out while
  the pool lives on the node, those of deleted volumes included. So the
  file grows by a few dozen bytes at most for each, and every save writes
  it whole. It goes once nothing of the pool is left on the node. State:
  known issue: a pool that makes and deletes volumes for a long time saves
  a larger file at each volume or snapshot it makes. Read from dnv's code;
  not run.
- **Larger counts make larger messages.** Every dnv connection caps the
  size of one message, and the largest report and request of a pool at its
  limits fit under it. The answer of a read of a volume's written blocks
  has no cap, so a caller reads a large volume in windows. State: accepted,
  by design.
- **The controller nodes' budgets cap a cluster's space.** A budget is the
  pool space a controller node may serve to hosts. Every cntlr of a pool,
  primary or standby, charges its controller node the full size of the
  pool's groups. So the sum of the budgets divided by the cntlr count of
  the pools is the most group space the cluster holds, whatever its disks
  hold. The budget is read once, at the node's create, from the
  `--capacity` its cn agent was started with; unset, it is the largest
  budget, 64 TiB, so the cap binds a cluster whose operator set budgets, or
  one whose pool space passes 64 TiB times its controller nodes, divided
  by the cntlr count of a pool. No call changes it, so set `--capacity` on
  every cn agent before its node's create. `dnvctl cluster get-capacity`
  names the budget when it is the limit the cluster reaches first, and an
  auto-grow refused for want of budget shows in the worker's log and in
  the status read. State: accepted. Procedure written: [the cluster's
  capacity](operations.md#the-clusters-capacity).
- **A pool's stripe unit times its slice count is at most 4 MiB.** A
  volume of several slices is striped over them, a stripe unit on each in
  turn. The stripe unit is a power of two from 4 KiB to 1 MiB, and the
  unit times the slice count, one row of the stripe, is at most 4 MiB:
  dnv's stripe module refuses a wider row, and the volume tells the host
  that size as its best IO size, up to which the host lets one request
  grow. So a pool that names no unit takes its cluster's, 1 MiB at the
  defaults, halved until the row fits: 512 KiB at five to eight slices,
  256 KiB at nine to sixteen and 128 KiB above; a pool create that names a
  unit whose row is wider is refused with the reason and the largest unit
  that fits. A unit below the store cluster makes a discard free space
  only over a longer range (the discard entry below). State: accepted. The
  end-to-end suite's setup checks the stored unit and the host's largest
  request against the bound.
- **A cluster's extent size, and a disk's store, are fixed.** An extent
  size is a power of two from 64 MiB to 1 GiB, 1 GiB by default, set at the
  cluster's create and never changed. A disk node's store takes its first
  extent for its own records, so a disk gives the cluster its size in
  whole extents less one. A pool's store cluster size, its mirror's region
  and its slices' metadata are set at the pool's create and never change
  either. State: accepted, by design.
- **A CSI volume costs a pool.** Under the CSI driver every volume is a
  pool with its own cntlrs and sides, so the ceilings of the introduction's
  table bound the volume count. A controller node holds at most 256
  cntlrs, so with the default two cntlrs per volume a cluster holds at
  most 128 volumes per controller node it has. A volume of two legs takes
  four sides at its create, one for each leg of its metadata group and of
  its first data group, two more for every group auto-grow adds, and one
  more for each repair's or migration's new leg until it finishes. A
  volume takes whole extents, at least one for each of those legs, however
  small the volume. State: accepted, by design. Procedure written, [one
  pool for each volume](operations.md#one-pool-for-each-volume): what a
  volume costs, and how to read what still fits.
- **A pool needs, at its create, a disk node for every leg of its
  groups.** The create puts every leg of the pool on a disk node of its
  own, and each slice has a metadata group and a data group, each with the
  pool's leg count, so a pool of two legs needs four disk nodes for each
  slice, and the legs of each group need as many locations. A cluster with
  fewer disk nodes, or with its disk nodes in too few locations, is
  refused with the error code RESOURCE_EXHAUSTED. The disk nodes of one
  machine created with no location are one location, so on one machine
  pass a location for each disk node ([choose a node's
  location](operations.md#choose-a-nodes-location)). A group added later
  may share disk nodes with the pool's other groups. State: accepted, by
  design.
- **Nothing limits recovery load across pools.** A dead disk node starts a
  full copy of a leg, through its pool's primary, in every group it held,
  and a dead controller node fails over every primary it held, all at
  about the same time. A pool's fill rate caps the copies of that pool's
  mirrors, set at its create and not capped at the default, and nothing
  caps the sum over the pools that copy at once onto one disk node or
  through one controller node. State: not built. Procedure written, [a
  copy's speed](operations.md#a-copys-speed).
- **A host discard frees space only over whole store clusters on every
  slice.** A volume frees whole store clusters only, and the stripe hands
  each slice its share of a discard, so a host discard frees a store
  cluster on a slice only where its share there covers that whole cluster;
  with a stripe unit below the store cluster, that takes a host range of
  nearly the slice count times the cluster, and `fstrim` can report
  success and free nothing. A discard on a volume that has a snapshot
  frees no store cluster, since the snapshot keeps every cluster it
  shares, and the discarded range may go on reading its old bytes until
  the volume or its snapshot is deleted; a discard of a store cluster a
  clone has not copied yet is not remembered (section 5.3). State:
  accepted. Procedure written, [stripes and
  discards](operations.md#stripes-and-discards). The end-to-end suite's
  `ops` case runs `fstrim` on ext4 and sees the files' whole store
  clusters freed where the stripe unit equals the store cluster, and none
  under a snapshot; at thirty-two slices, where the unit is below it, it
  logs what `fstrim` frees. The lab's `discard` case checks the store's
  discard on one slice and on four.
- **Space that dnv frees comes back to the pool, and to a disk only where
  the disk takes a discard.** A host's discard of whole store clusters
  gives them back to the slice's store at once, and the store passes the
  discard on to the group's legs. A disk node passes it to its disk only
  for a disk that takes one: an NVMe drive that dnv drives itself and that
  has the command, or an image file, where the file system frees the
  blocks. A disk given as a block device through the kernel takes none, so
  its blocks stay written. A side that leaves a pool is freed in the disk
  node's store, and nothing is discarded on the disk. So on a thin disk,
  such as a cloud disk, space that dnv has freed can stay in use. What a
  leg reads after a discard is not defined, so the legs of a group can
  differ there, which a scrub counts (section 9). State: accepted. Not
  run: the lab's `discard` case records the discards that reach the disk
  nodes and asserts none of them.
- **A slice's space and its volume count are capped at its create.** A
  slice takes at most its pool's most data groups, 4 by default and 255 at
  most, set at the pool's create, and its metadata region is sized for
  that many (section 2). State: accepted, by design.
- **A slice's store counts at most 4294967295 clusters.** A slice's store
  is made to grow to its metadata region and its pool's most data groups,
  and it counts its clusters in 32 bits. A pool create whose slices' stores
  would grow past 4294967295 clusters is refused with the error code
  INVALID_ARGUMENT and the reason, before anything is made, and the CSI
  driver refuses a volume of more clusters than that as out of range. A
  larger store cluster raises the bound: just under 4 PiB at 1 MiB
  clusters. State:
  accepted, by design. The Go unit tests of the pool create and of the CSI
  driver hold it; no suite runs a pool that large.
- **A volume costs its primary 8 bytes of memory for each store cluster of
  its size.** The slice store keeps that array for each lvol, written or
  not, outside the hugepage memory, and builds it again at every load; a
  snapshot volume adds two lvols. The gateway refuses a volume larger than
  its pool can ever grow to, which bounds the array by the pool's own
  ceiling; a pool made with many data groups a slice may hold still admits
  a very large volume. State: accepted; size a controller node's memory
  for the volumes of its pools ([prepare a
  node](operations.md#prepare-a-node)). The gateway's and the CSI driver's
  Go unit tests hold the refusal; the gateway suite's `faults` case refuses
  a volume one unit above its pool's ceiling.
- **Steady control-plane cost.** The reaction pass reads the whole pool
  from etcd every interval. At the debug log level every check round logs
  two records per object; at the default log level, info, a round that
  passes logs none. The CSI driver's capacity read, once a minute per
  storage class, is logged at info by the driver's controller plugin and by
  the gateway, and its reply names every node of the cluster, about 100
  bytes each: at 1,000 nodes, about 140 MB a day per storage class in each
  of the two logs. State: accepted.
- **Every program caps how many commands and calls it runs at once.**
  State: accepted, by design.
- **A call that takes space gives up after a fixed number of rounds while
  other calls take space on the same nodes.** Most calls that take disk or
  controller space give up after 32 rounds with the error code ABORTED.
  The caller retries. State: accepted.
- **Three limits of size that no run meets.** A group above about 9 TiB
  at the default region of 8 MiB, the mirror's unit of copy and compare,
  sends the list of its regions that hold data in pieces, and two such
  sends for one mirror can cut each other off, which leaves a compare
  after a crash over every region. A group with one healthy leg and a fill
  rate set walks every region at that rate after a crash, with no IO, and
  until the walk passes a region a first read there waits for a short step
  of the mirror's own on that region. A disk above about a hundred TiB at
  the smallest extent size gives one extent fewer than dnv counts. State:
  known issue. Read from dnv's code; not run.

## 11. How this document is kept

- The LLM reads in this order: the core glossary, this document, then the
  design documents. This document owns the policy: the promise, the
  accepted loss, the states of the limits. A design document states the
  mechanism of a limit.
- A change that fixes a limit, finds a new one, or moves one to another
  state edits this document, and the design document that states the
  limit's mechanism, in the same change. A review checks it; no lint does.
- This document names no release. The introduction says what a release
  holds and gives its figures.
