# Core glossary

The core words of dnv in plain language: the short list to read first. The entries are in reading order, not in alphabetical order. An entry says what a thing is and leaves out how it works in detail, and it uses only ordinary Linux storage words and other words of this list.

## Machines

**cluster** — The container of everything else: every node, storage pool and volume belongs to one cluster. One etcd can hold many clusters.

**node** — A disk node or a controller node.

**disk node, DN** — One disk that a machine gives to the cluster: an NVMe drive, a block device or a file. The machine's `dnv_tgt` of the disk node role serves it, and a dn agent of its own drives it. A machine with several disks runs one dn agent for each disk, and each disk is a disk node of its own. All of them share the machine's one `dnv_tgt` of that role. A disk node keeps a store on its disk and hands its space out to storage pools in extents.

**extent** — The unit in which disk space is handed out, a power of two from 64 MiB to 1 GiB, set per cluster. A disk node's first extent holds the records of its store and no pool data. The budget of a controller node, the pool space it may serve, is counted in extents as well.

**controller node, CN** — A machine that runs the volume logic of the storage pools on top of disk node space: the mirrors, the stores of thin volumes, the striping and the NVMe-oF export to hosts. All of it runs in the machine's `dnv_tgt` of the controller node role. It keeps no data of its own: all volume data, and the records of the stores and the mirrors, are on the disk nodes.

**host** — A machine that uses the volumes, as a Linux NVMe/TCP initiator. It connects to several controller nodes for the same volume. The kernel's native NVMe multipath joins these paths into one device. ANA, the NVMe way of saying which path serves IO, tells it which path to use.

**location** — The failure domain a node is registered with, for example a rack. By default it is the host name of the node's machine, so the disk nodes of one machine share one location. Allocation places the legs of a new group in different locations, so that the loss of one machine takes at most one leg of a group. It also keeps the cntlrs of a pool, and the new leg of a repair or a migration, out of locations that are already in use, when it can.

## Programs and state

**control plane, data plane** — The control plane is etcd and the programs that work on it: the gateway, the worker and the cdc. The data plane is the `dnv_tgt` processes of the disk nodes and the controller nodes, and the NVMe/TCP paths that carry the IO.

**SPDK** — The Storage Performance Development Kit, a set of libraries for storage programs that run in user space. Such a program drives NVMe drives with a driver of its own instead of the kernel's. It polls its cores instead of waiting for interrupts. It takes its memory from hugepages, memory pages of 2 MiB that the kernel reserves at the start.

**`dnv_tgt`** — The program built on SPDK that holds the data plane of a machine. It holds every block device that dnv builds on the machine, the NVMe/TCP target that exports them, and the NVMe/TCP initiator that connects them to other machines. A machine runs one `dnv_tgt` for each role it has: one for all its disk nodes, and one for its controller node. It keeps its cores busy all the time, idle or not. Its agents drive it through a local socket. A restart of an agent leaves `dnv_tgt` serving; a restart of `dnv_tgt` takes the role's whole data plane on that machine down, and the agents build it again.

**etcd** — The key-value store of the control plane. It holds the desired state of every node and storage pool. Only the gateway, the worker and the cdc talk to it.

**desired state** — What etcd says a node or a storage pool should look like. The agents make the nodes match it.

**gateway** — `dnv-gateway`, the API server. Every request of an operator goes through it: it checks the request and, when the request changes something, writes the change to etcd. It builds nothing on the nodes.

**worker** — `dnv-worker`, the program that makes the nodes follow etcd. It watches etcd, sends each agent the desired state, checks health and runs the reactions. It has three roles. The dn role drives the disk nodes. The cn role drives the controller nodes. The sp role drives the sides and the cntlrs of the storage pools. Several workers can run at once and share the work.

**agent** — `dnv-agent`, the program that drives a node's part of its machine's `dnv_tgt`. A disk node has a dn agent, one for each disk. A controller node has a cn agent, one for each machine. It builds and removes the objects in `dnv_tgt` that the node's desired state names, touches no object of another agent, and reports the real state of the node. It keeps the last desired state it accepted in local files, its local store, and builds from them again after a restart. It never talks to etcd.

**cdc** — `dnv-cdc`, the NVMe-oF discovery service. A host asks it where its subsystems are, and it answers with the addresses of the controller nodes that export them. It tells a connected host when that answer changes.

**dnvctl** — The command line tool of the operator. It has one command for each call of the gateway API.

## Inside a storage pool

**storage pool, SP** — The unit that serves volumes. It has cntlrs on controller nodes, and disk space on disk nodes that is organized as slices, groups and legs. Thin devices are created in it.

**tenant** — A user of the block storage system built on dnv, for example a Kubernetes or OpenStack Cinder user. dnv knows no tenants and authenticates nobody. What it promises the layer above is that the data of one storage pool is never readable from another storage pool.

**cntlr** — One instance of a storage pool on one controller node. A pool has one to four cntlrs, each on a different controller node. Exactly one of them is the primary, and the others are standby.

**primary** — The cntlr that serves IO. It connects the pool's legs, runs the mirrors and the stores, and exports the namespaces as ANA optimized. Only the worker changes which cntlr is the primary.

**standby** — A cntlr that serves no IO. It keeps the pool's subsystems and namespaces, exported as ANA inaccessible, so that hosts hold a path to it, and it connects no leg until it becomes the primary.

**slice** — One of the parts a storage pool is split into, fixed when the pool is created. Each slice has one store on the primary, over the slice's groups joined end to end, and every thin device has one volume in each slice of its pool, striped across them.

**group** — A piece of the disk space of a slice, one mirror over its legs on the primary. Each slice has one metadata group, which holds the records of the slice's store, and one or more data groups, which hold its data; growing a slice adds a data group. Every group of a pool has the pool's leg count, from one to three; a group of one leg has no redundancy.

**leg** — One copy of the data of a group. It is stored as a side on one disk node, and the primary reaches it over NVMe/TCP.

**side** — The part of a leg that lives on a disk node: a run of the node's extents in the node's store, exported over NVMe/TCP to the pool's primary alone.

**mirror** — dnv's RAID1 over the legs of one group, which the primary runs. A write completes once every healthy leg holds it. The mirror fails a leg whose IO fails, or does not answer within the leg deadline, two seconds by default. It never fails the group's last healthy leg. It copies onto a leg what the leg missed. It tracks, copies and compares its legs in regions, 8 MiB by default. At the start of each leg the mirror keeps its superblock: which legs hold the newest data, under which term, and whether the mirror stopped in order.

**store** — SPDK's logical volume store, the space manager that holds volumes on a device in clusters, units of a fixed size. A disk node's store holds the node's sides, and its clusters are the cluster's extents. A slice's store, on the primary, holds the slice's volumes as thin volumes, its records in the slice's metadata group and its clusters, 1 MiB by default, in the data groups. The records of a slice's store have a fixed room, sized when the pool is created, which bounds the volumes and snapshots of a slice.

**zero-on-allocate** — What a slice's store does the first time a volume writes into a cluster: it zeroes the whole cluster before the write completes. A volume reads a cluster it has not written as zeros. So no volume ever reads bytes that another volume or another pool left on the disks, and nothing on a disk node is zeroed.

## Volumes

**thin device, td** — A volume of a storage pool: one thin volume in each slice's store, joined on the primary by a stripe when the pool has more than one slice. It takes space only where it has been written. Every volume shows hosts 4096-byte logical blocks.

**snapshot** — A thin device made from another thin device, its origin, holding the origin's data of one instant across all slices.

**subsystem** — An NVMe-oF subsystem that a storage pool shows to hosts; a pool can have several. Every cntlr of the pool exports it under the same NQN, the name of an NVMe-oF subsystem, and it lists the hosts that may connect.

**namespace** — A volume as a host sees it: one namespace of a subsystem, backed by one thin device. On each cntlr it reads and writes through a gate of its own.

**gate** — The layer between a namespace and its volume on each cntlr. It passes IO. It fails writes when the pool is read-only. It holds IO for a bounded time while the stack below it changes. It can also fail IO with a path error, which tells the host's multipath to send the IO again on another path. A standby's gates have nothing below them and fail every IO with a path error.

**park** — The setting aside of a namespace: it serves no IO, and the hosts see its paths ANA inaccessible, until it is resumed.

## How a change reaches a node

**revision** — A counter kept for every disk node, controller node and storage pool. Every change of its desired state that an agent must see raises it by one. The worker sends a syncup when it sees a revision move, and an agent refuses a syncup whose revision is lower than the one it holds.

**syncup** — The call in which the worker sends an agent the desired state of one disk node, side, controller node or cntlr. It always carries the whole desired state, never only the change. A change of the desired state of a storage pool is sent as a syncup to the sides and the cntlrs of the pool.

**converge** — What an agent does with a desired state: it reads what its `dnv_tgt` holds, builds what is missing and removes what is not wanted. A converge that runs again changes only what still differs. An agent never creates an object over one that may exist: it starts a mirror and loads a store before it may create one, so that a converge never wipes data.

**sweep** — The removing part of a converge. The agent lists what its `dnv_tgt` really holds, and removes each of its own objects that the desired state does not name. An object whose name is not one of dnv's names for that agent is never touched.

**leftover** — Something a node still has although the desired state does not want it, because a sweep has not removed it yet. The agent reports it, and the worker sends the syncup again until it is gone.

**check round** — The question the worker asks an agent at a fixed interval, two seconds by default, about one disk node, side, controller node or cntlr. The agent answers with the revision it holds, whether the node is clean, and the real state when it changed. From the answers the worker decides what is healthy and whether to send the syncup again.

**row** — One line of an agent's report about one object of a node: a status, a short text and the time the status last changed. The status is ok, missing, error, provisioning or pending. The worker reads the rows to judge health. Only three things make it set a health epoch: an error row, no answer at all, or a primary that has not served its term within the cntlr threshold since it was last asked to start serving. A pending row means a step still waits, for example a fence or a lease wait.

## Health and reactions

**health epoch** — The time at which the worker first saw a node, a cntlr, a leg or a side unhealthy, written `err_epoch` in the records. It is zero while that node, cntlr, leg or side is healthy. A primary that has not served its term in time gets another value instead: the time it was last asked to start serving. That is its promotion, a new term, its re-enable, or the pool's return to a level that serves. So the role can move one cntlr threshold after that time.

**event thresholds** — How long a cntlr, a side or a leg must stay unhealthy before the worker reacts. A storage pool has one for its primary, four seconds by default, one for any cntlr, one for a side and one for a leg.

**reaction** — Something the worker does to a storage pool on its own, without an operator: failover, auto-grow, cntlr replacement, leg repair or the scrub. A reaction never deletes user data.

**term** — A number that grows each time a pool gets a primary: at its creation, at a failover, at a planned handover, and when the worker makes the same cntlr the primary again. The primary connects its legs under a host NQN that carries the term, and its mirrors and gates hold the term. An agent never serves an older term again.

**fence** — A disk node's record, for each pool, of the one host that may reach the pool's legs on that node: the primary of the newest term the node has received. To take a new fence, the disk node first takes every other host off the pool's legs. It waits until their connections are gone. Then it lets in the new primary's host, and only then does it confirm the fence. It never confirms on a timeout.

**lease** — How long a primary's mirrors keep serving after their last successful IO to a leg, four seconds by default. A primary cut off from its legs, by a fence or by the network, stops serving within one lease, and its gates then fail every IO with a path error. A new primary waits one lease and a margin, three seconds by default, before it serves. It skips this wait in one case: every leg of the pool confirmed its fence, and every mirror of the pool stopped in order before. A planned handover leaves the pool in that state when the old primary's release ends within the worker's fifteen-second wait for it.

**failover** — The move of a pool's primary role to a standby, which the worker starts when the primary is disabled or has been unhealthy for too long. It gives the pool a new term, fences every side of the pool to the new primary, and builds the new primary's stack from the confirmed legs up. A takeover, of a primary that is unhealthy, gives the old primary no say; a planned handover, of a healthy primary that an operator disables, holds then flips.

**planned handover** — The failover of a healthy primary. First the old primary holds the hosts' IO in its gates while it stops its stack in order. Then the new primary is fenced, built and set optimized. Last, the old primary sets its paths inaccessible and fails the held IO with a path error, so the hosts send it again on the new path. A host that keeps its path to the old primary sees no moment with every path inaccessible. A host that follows the discovery log is different. The disable takes the old primary out of the discovery records, so such a host drops that path soon after the disable. Its IO then waits until the new primary serves. The worker waits fifteen seconds at most for the old primary's release; a slower release is cut off by the fence, and the new primary then waits one lease and the margin.

**demotion** — The syncup that tells the old primary it is a standby. In a takeover it tears down the stack it built under the old term at once; in a planned handover it first holds the hosts' IO and stops its stack in order. Either way it ends with only the subsystems and the namespaces, inaccessible, with gates that fail every IO with a path error.

**hold** — The worker's bounded waits during a failover. Before the fence, it waits for the old primary's demotion. Before the new primary's syncup, it waits for the disk nodes to confirm the fence.

**cntlr replacement** — The reaction that deletes a cntlr that has been unhealthy for too long and creates a new one on another controller node.

**leg repair** — The reaction for a leg that has been unhealthy for too long. The worker puts a new leg on another disk node. The primary's mirror then replaces the bad leg with it, and copies the data from the healthy legs. The bad leg's side is freed once the copy is whole.

**auto-grow** — The reaction that adds a data group to a slice when the slice's store is filling up. A write may need a new cluster of a full store. While the pool can still grow, such a write waits in its gate for the grow, up to the pool's gate hold. It fails with Capacity Exceeded when the hold ends first, or when the slice cannot grow any more.

**scrub** — The worker's regular compare of each group's legs, every 30 days by default, one group of a pool at a time. It counts and reports the regions whose legs differ, and changes none.

**disabled** — A flag an operator sets on a node or on a cntlr. A disabled node gets no new allocations, and what it already holds keeps running. A disabled cntlr serves no IO once its role has moved, and it is never made the primary. The cdc does not show it to hosts from the moment it is disabled. Disabling a healthy primary starts a planned handover.

**level** — A setting of a storage pool, with steps from read-write down to fully switched off. Each step switches off more of the pool, so that an operator can take a damaged pool apart in stages.

## Creating, moving and deleting

**provisioned** — The mark the worker sets on a side once its disk node reports the side's space ready. Only a provisioned side is exported, and the primary uses no leg before its side is provisioned. The disk node zeroes nothing on a side. The mirror's create writes zeros over the first megabyte of its data area, where a new store's record goes, and then writes its superblocks. Zero-on-allocate keeps the old bytes of the disk from every host.

**migration** — The move of one leg to another disk node while the group serves. An operator starts it: a new leg is created on the other disk node, and the primary's mirror replaces the old leg with it, copying the data through the primary. The operator finishes it once the copy is whole, and the old side is freed.

**repair** — The replacement of a bad leg by a new leg on another disk node, by the same replace of the mirror. The worker's leg repair is a repair, and an operator can start one by hand.

**forced start** — An operator's start of a group's mirror from legs the operator names. It is for a mirror that will not start by itself, because a leg that may hold the newest data is gone. It can lose the writes that only the missing leg held, and it is the last resort.

**clone** — A copy of an NVMe-oF namespace, of another pool or from outside dnv, into a new thin device. The new thin device serves at once, reading what it has not copied yet from the source, while the primary copies the rest in the background.

**transfer** — The other end of a clone. A storage pool exports one of its volumes, read-only, over a subsystem made for this purpose, so that a clone in another pool can read it.

**cross-SP live migration** — The move of a volume from one storage pool to another, even in another cluster, while hosts keep using it. It is a transfer in the source pool together with a clone in the destination pool, both under the same subsystem NQN and namespace identity.

**drain** — The removal of a storage pool or of a clone in the background. The delete call marks the pool or the clone as deleting, and the worker then removes its parts step by step.

## Tests and logs

**suite** — An integration test script that drives the real programs on the test machine. The end-to-end suite runs the whole system with two hosts. The worker's, the gateway's, dnvctl's, the cdc's, the Kubernetes and the tutorial suites run their parts. The lab drives the agents and their `dnv_tgt` processes from a scripted control plane, one case for each feature. The consistency campaign puts one fault into the data plane, under a load that keeps a journal of its writes. It then checks that no write a host saw complete is lost.

**case** — One scenario of a suite. A suite runs its cases in a fixed order and stops at the first failure.

**stage** — One step of a case.

**trace id** — The id that joins the log lines of one call across the programs the call passes through. Work that the worker does afterwards for that call runs under ids of the worker's own.
