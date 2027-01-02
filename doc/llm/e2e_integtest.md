# e2e_integtest.md — the end-to-end integration suite (`integtest/e2e_test.sh`)

This document owns the intent of the end-to-end suite: its driver,
`integtest/e2e_test.sh`, and the parts the driver sources under
`integtest/e2e/`, the helpers its cases share, its setup with the ending
every case shares, and one file for each case. It owns what the suite
proves, its topology and parameters, the rules E2E1 to E2E13, its cases,
preflight, cleanup, diagnostics and known limits. It leans on the component
documents for the behaviour under test — `architecture.md`, `gateway.md`,
`dnvctl.md`, `dnagent.md`, `cnagent.md`, `dataplane.md`, `dnv-worker.md`
and `cdc.md` — and on `layout.md`, Directory tree, The lane mode, for the
lane mode it runs in.

## Purpose — what the suite proves

Storage pools at the shapes the lane builds, with no fakes, driven end to end
through the shipped operator CLI while two hosts read and write their
namespaces: host0, the lane's kernel NVMe/TCP host, and host1, an SPDK host
process driven by its JSON-RPC calls. Every role of the suite, the control
plane, three controller nodes, the disk-node machines and the two hosts, is
a set of processes on the lane, each on a loopback address of its own
(Topology and parameters). The runs of the lane (`layout.md`, Directory
tree, The runner) build one slice, four slices and the slice ceiling with
mirrors of one leg, the first two with mirrors of the default leg count; a
run without redundancy proves no repair, no forced start, no take-over of a
repair, no cut of a migrating leg's disk node and no kill of a machine under
a moved leg, and logs each step it leaves out. A green run proves these
statements:

* **The pool is built whole at every shape the lane runs.** Every slice's
  store on a concat of its mirrors, member 0 the metadata mirror, every
  mirror at the pool's term on the primary with as many healthy legs as the
  pool names, every leg a side on a disk node of its own and every group's
  legs on distinct machines (E2E4), the standby holding the subsystem, its
  namespaces and gates with no base and nothing below them
  (`architecture.md`, Standby cntlr), every side fenced to the primary's
  host NQN of the term and confirmed, and a create that commits on a real
  etcd the `CreateStoragePool` transaction `EtcdMaxTxnOps` is sized by, at
  two cntlrs rather than the widest shape's cntlr ceiling.
* **A pool's stripe row and a host's IO sizes stay within one bound.** The
  pool names no stripe and stores the cluster's narrowed to its slice count,
  its stripe times its slice count within `MaxNvmeTcpCmdBytes`
  (`architecture.md`, Common validation, the stripe's product), and the two
  IO sizes host0's block layer holds for the pool's namespace, its optimal
  IO size and its largest request, read on the head device and on every path
  device, and for a clone's namespace while the clone copies and after it
  (`architecture.md`, Clones), are within that bound, at every slice count
  the run builds; the namespace's logical blocks are 4096 bytes.
* **The operator surface works against a real control plane.** Every
  `Gateway` RPC but the cluster and node deletions and listings, the listing
  of workers, the capacity read of the layer above, `GetClusterCapacity`,
  the take-back of a grow, `WithdrawGrow`, the re-point of a clone,
  `UpdateCloneTrConf`, and the change of a transfer's hosts,
  `UpdateTransferHosts`, is issued by the shipped `dnvctl` against a real
  gateway, etcd and agents,
  and no echoed id is the whole of an assertion: a mutation is read back from
  its record and, where the data plane is the point, from the typed rows of
  the node's agent, from the RPC listing of the node's `dnv_tgt` and from the
  agent's own logged mutating calls, or, for a few, proved by its effect.
* **Data survives every operation.** A random pattern written through host0
  at setup is re-read after every step a case marks and keeps its digest,
  through slice grows and the level ladder, failovers, the worker's leg
  repairs, an operator's repairs, migrations, a forced start of a group's
  mirror from the leg that holds its data and an operator's take-over of a
  group's repair; host1 writes blocks under seeds, each with a journal, and
  checks them with `dnvtest_verify`, which names every block lost, older than
  its last write or holding bytes no write put there: through a transfer, a
  clone's copy, the moved leg of a migration read alone and the kills of
  disk-node machines.
* **No write a host was told was done is lost under a procedure.** host1's
  verified load, a load whose own checker and journal judge every write it
  saw complete, runs across an operator's repair while the mirror fills the
  new leg and across the kill of the moved leg's machine; host0's write loop
  runs across failovers, the silence of a migrating leg's disk node and the
  cuts of a whole group, through each of which every 4 KiB write to a new
  cluster that host0's writer with no fsync was told done reads back; every
  4 KiB write to a new cluster whose fsync completed before the kill of the
  primary's node reads back, and so does every write whose fsync was still
  in flight at the kill (The cases, react).
* **A clone's copy survives a planned handover of its primary**
  (`architecture.md`, Clone metadata durability). A primary handed over in
  the middle of a slowed copy hands the copy to the new primary, which goes
  on from at least the count read before and ends with a destination equal
  to the whole source; a handover of the source pool then, the clone given
  both of its cntlrs' addresses, leaves the copy going on through the
  source's new primary.
* **The four reactions fire on real faults** (`dnv-worker.md` AR5 to AR8), on
  a pool of at most `REACT_SLICE_CAP` slices: a planned restart of the
  primary's cn agent, its `dnv_tgt` serving throughout, moves nothing, and
  the agent makes, starts, stops, freezes, deletes and unloads nothing of
  the stack it adopts, as it answers that it is starting until its startup
  reconcile ends (`dnagent.md` SH33; `dnv-worker.md` HL8); a killed
  cn agent leaves its `dnv_tgt` serving until the disk nodes' fence and the
  lease end it, then the primary role moves and the cntlr is replaced on the
  third controller node; a disk node whose agent is killed and whose
  listener is cut loses its leg to the worker's repair with a fresh leg, the
  bad leg leaving the group; a group whose legs all lose their disk nodes
  gets no repair until one comes back; strided writes that take a slice's
  store past its mark gain the slice a data group, the concat appended and
  the store grown; a migrating leg's group whose other leg's disk node goes
  silent fails that leg in its mirror while host0's writes go on, and the
  migration finishes and the worker repairs the leg; and the kill of the
  primary's node, its `dnv_tgt` and its agent at once, loses the primary
  role and then its cntlr while host0 keeps its paths, writes on through the
  failover and reads its data through the new primary, and the node, started
  again, reports its data plane restarted and holds nothing of the pool.
* **A group whose mirror will not start comes back from the leg that holds
  its data** (`architecture.md`, Repair), on react's pool, at the levels
  where reactions stop. With the mirrors stopped in order and one leg's disk
  node dead, the primary's start of the group's mirror is refused, its
  newest superblock calling the dead leg healthy; a forced start naming a
  running mirror is refused, one naming the dead leg is refused as its
  superblock cannot be read, and one naming the leg that holds the data is
  taken: the primary takes a new term and starts the mirror from that leg
  with force, the dead leg comes back by a wipe and a copy (held by the
  lineage rule until an operator confirms its wipe, `ConfirmLegWipe`, where
  its superblock carries the start's record), and host0 reads its data
  unchanged. The primary reports the term of its forced start of the group;
  from that report the worker clears the forced start's mark and keeps the
  term as the group's forced term, the floor of its later ordinary starts
  (`dnv-worker.md` AR13). At the read-write level, under the worker, a
  group whose last healthy leg, the one that holds its data, dies in the
  middle of a repair's copy waits through the pool's takeover, the gateway
  refusing a forced start from that leg while its disk node is down and
  from the repair's bad leg, and once that leg is back the group starts
  from it by itself, with no forced start, and host0 reads the data that
  only that leg held.
* **An operator takes a group's repair over from the worker**
  (`architecture.md`, Repairs), on react's pool. With the group's
  `operator_in_charge` flag set, the worker's repair of a dead leg, held
  created, is aborted and cancelled, the worker creates no repair of the
  group while the flag stands (`dnv-worker.md` AR8), and the operator's own
  repair with a fresh leg is started, filled whole and finished; host0 reads
  its data unchanged, and no failover happens.
* **A primary cut off from the control plane fails over as a pause**
  (`architecture.md`, Failover; `dnv-worker.md` RW22). Its cn agent is
  stopped while its `dnv_tgt` serves on, host0 runs nvme-stas against the cdc
  and writes in a loop: the failover lands, the old primary's address leaves
  the discovery records (`architecture.md` [D18]), the disk nodes confirm the
  new term's fence, the old primary's mirrors lose their lease and serve no
  more, not one write fails, and the writes run again once the new primary
  has built its stack; continued, the old primary tears down as a deposed
  primary, writing nothing to a leg, and returns as a standby. Each failover
  takes one fence round, ended by the disk nodes' confirmations (a worker's
  rejoin runs one more of the term it finds).
* **A primary cut from its disk nodes alone, which the standby still
  reaches, fails over as a pause** (`architecture.md`, Failover), on a pool
  of at most `REACT_SLICE_CAP` slices. The primary's leg connections leave
  from its controller node's address, and that address is cut from every
  disk node's listener, both ways, at one instant, while the worker reaches
  every agent, the hosts reach both controller nodes and the standby reaches
  the disk nodes: the worker fails the pool over once, to the standby; while
  the cut stands every leg subsystem admits the new primary's host NQN of
  the new term alone, the old primary's mirrors serve no more, and the new
  primary builds its stack and serves its term, its leg connections leaving
  from its own address with the pool's leg deadline as their Connect bound;
  host0's writes to new clusters, each followed by an fsync, fail none, and
  every write whose fsync completed and every write in flight at the cut
  reads back; with the cut off, the old primary has torn down as a deposed
  primary, writing nothing to a leg, and holds the standby shape.
* **A write in flight through a deposed primary waits, then completes on the
  new primary** (`architecture.md`, Failover). host1 writes through the
  primary alone when the fence falls: the write neither completes nor fails
  while the old primary is deposed, and completes once host1 has a path to the
  new primary.
* **The data plane runs on without the control plane** (`architecture.md`,
  Running without the control plane). With host0's writes running, etcd is
  stopped until the worker has fenced itself and then started again on its
  data: not one write fails, the cdc serves its last records meanwhile, the
  stored state reads the same before and after, and the worker rejoins and
  drives the pool again.
* **The product builds serve a pool.** The smoke case's nodes run the product
  `dnv_tgt`, which carries no test RPC and no fault bdev, and the product
  `dnv-agent`, which carries no test hook; every other case's nodes run the
  test builds, for setup's raw read of the sides: no case uses a test hook
  of an agent or a fault bdev on a node.
* **Every case but upgrade ends with its pool sound and the lane as it was
  found.** Before its teardown every such case's pool reads sound by the
  status read and by its primary's typed rows, every store and every mirror;
  after it, every disk node has all its extents back and its store reads
  every cluster free, its counts agreeing with its record's and the worker
  having logged no disagreement between the two (`dnv-worker.md` RW13), no
  `dnv_tgt` holds an object of the cluster, but a disk node's disk and store,
  no host holds a connection, and allocation stays under a per-file and a
  whole-run cap, which the upgrade case, with no ending of its own, also
  holds (The cases, The ending every case shares).

**The opt-in cases** prove more, each only in a run that names it (The
cases):

* **A controller node that holds many pools fails over as a pause for every
  one of them** (`architecture.md`, Failover), the layout a CSI cluster has
  by default, where every volume is a pool of its own (`csi.md`, The volume
  model). With up to `LANE_POOL_CNT_MAX` one-slice pools over the three
  controller nodes and both hosts writing every pool, every packet to and
  from the address of the node that holds the most primaries is dropped:
  every pool whose primary it held fails over once and no other pool at all,
  not one write sent while the node is cut off fails, and both hosts see
  each moved pool optimized through its new primary; once the node is back,
  and after the cn agent of the node that then holds the most primaries is
  stopped and continued in turn, every pool lists both cntlrs again and
  every write a host saw complete reads back.
* **A backup taken under one set of pools restores with the programs that
  run** (`architecture.md`, etcd backup and restore). The untouched pool
  reads as kept, each restored pool's primary is taken down at the worker's
  first request, its agent's store cleared, and a disabled one hands its
  role to the standby under a new term, the pool grown after the backup
  breaks as the design doc says, its new primary refusing the store on the
  concat its restored groups make, a new pool
  takes an id above the pool made after the backup and a new thin device an
  id above every id the grow after the backup took, the disk nodes free every
  side made after the backup, and host1's writes into a pool made after the
  backup go on through the restore with no failure.
* **Nothing reacts while the operator's operations run, a fault past the
  worker's bounds gets the one reaction its rules give, and nothing leaks,
  over hours at the shipped thresholds** (`dnv-worker.md` AR4, RW8, HL7).
  Two pools that name no threshold, one with mirrors of the default leg count
  and one wide of one-leg mirrors, take a steady write while a cycle of
  grows, snapshots, migrations, disables and enables and namespace creates
  and deletes repeats with no reaction while its operations run, and slow
  faults come in turn, each with the outcome The cases, soak, states before
  the run; every generation of writes reads back, and no program's memory or
  open files, each `dnv_tgt` among them, and not etcd's size grow past the
  stated bound.
* **A reset of the primary's node fails the primary over at its threshold
  though its agent, started again, answers, and a restart of the agent alone
  fails nothing over** (`architecture.md`, A data-plane restart;
  `dnv-worker.md` HL8). A restart of the agent alone, its `dnv_tgt` serving,
  reports no data-plane restart and moves nothing; the kill of the node's
  `dnv_tgt` and agent together, and their start, makes the agent report its
  data plane restarted, and the primary fails over at its threshold, before
  the start hold would end.
* **A group of three legs that loses two gets both back, one after the
  other, from the leg left** (`dnv-worker.md` AR8, The drive step). Two
  disk nodes of a group of three legs die; the worker repairs the leg of
  the smaller id while the other waits on the group's repair, never calling
  the repair off for it, then repairs the other, with no failover and no
  operator's call.

**The data-plane checks.** These are the checks of the data plane's
behaviour that the suite runs on the lane, each named by what it proves; the
case and stage that make each are in The cases.

* A disk node's space comes back: after a pool's delete every disk node's
  store reads all its clusters free and holds no side lvol and no leg
  subsystem, and its record and its counts agree (the ending; smoke).
* Old bytes never reach a host: a fresh volume reads zeros; a side's head,
  where the mirror's superblock area lies, no longer holds the pattern
  planted in the disk under it, and a data side's tail still does, since
  nothing zeroes a side but its metadata region, its superblock area and the
  start of its mirror's data area (the mirror's create, `architecture.md`,
  Group on-leg layout) and the controller node zeroes each new data cluster
  on its allocation; every store is made with no clear and every side lvol
  thick (setup).
* One NQN and one namespace identity from every cntlr make one multipath
  device; the namespace is optimized through the primary and inaccessible
  through the standby (setup).
* The IO sizes a host's block layer holds for a namespace, its optimal IO
  size and its largest request, are within `MaxNvmeTcpCmdBytes` (setup;
  copy).
* Each cntlr's subsystem takes controller ids in its slot's range, and a
  third cntlr's subsystem in its own (ops).
* A pool's growth appends one data group per crossing of the store's mark:
  its mirror made with no first fill, the concat appended and the store
  grown, while host1's load writes on (ops; react).
* A snapshot's has-data bitmap is exact for slice 0's clusters (ops).
* Another volume under a live namespace: the namespace's gate suspended and
  resumed onto the other volume's base, the host reading that volume (ops).
* A park keeps the namespace and makes its IO wait, its listener's state
  inaccessible, the device kept, and the data intact after (ops).
* The read-only level serves reads and fails writes, unmaps and Write Zeroes,
  the media unchanged; a hold at the store-less level under load is a pause:
  host0's writes wait it out and none fails, and host1, the SPDK host, waits
  up to its ANA transition time and then fails IO, with no error completion
  but ANA Inaccessible, losing nothing; every rung of the level ladder down to disabled and back
  holds exactly its level's layers, the rest missing with the level's reason
  (ops).
* A host's discard frees whole clusters only, and frees none of a volume
  with a snapshot below it (ops).
* A deleted volume's, a pool's and a transfer's objects leave every
  `dnv_tgt` (smoke; ops; copy; the ending).
* A transfer parks its origin and exports it under the transfer's own
  identity, read-only, admitting the destination alone (copy).
* A clone is served at once, filled in the background over the clusters its
  source holds data in, a host's write to it kept, then detached and drained
  (copy).
* A leg moves to another disk node by the mirror's replace through the
  primary, under the pool's fill rate: the finish refused until the new leg
  is whole, the old side freed after, and the data read back from the moved
  leg alone; a move cancelled while its new leg fills fails that leg and
  keeps the group's legs (copy).
* The kill of a move's destination machine in the middle of the copy leaves
  the replace to go on once the machine is back, to the copy's end (copy).
* The kill of a machine under writes loses no acknowledged write: the
  machine's legs catch up once it is back, and every acknowledged write
  reads back from the moved leg alone (copy).
* A disk-node machine away past the controller-loss give-up comes back with
  no change of the pool: its legs are attached again and re-added, by a
  re-sent request of the same revision, no repair and no failover (copy).
* A role change between a move's whole copy and its finish leaves the group
  served: the new primary's start leaves out the old leg the mirror removed,
  and the finish runs over the new primary's running mirror (copy).
* A repair with a fresh leg on another disk node under writes loses no write
  and fails nothing over, an early finish and a cancel of a started repair
  refused (copy; react).
* The silence of the serving disk node of a moving leg's group is a failed
  leg, not a failed write (react).
* A forced start from the leg that holds the data, its guards, and the
  lineage hold on the leg it left out (react).
* A group whose last healthy leg dies in the middle of a repair's copy waits
  through the takeover, the gateway refusing a forced start from a leg whose
  disk node is down and from the repair's bad leg, and starts from that leg
  by itself once it is back, its data whole (react).
* A cut of every leg of a group shorter than the leg deadline and the lease
  fails no leg, no write and nothing over; one of three seconds fails no
  write, fails the pool over at most once and, where it fails nothing over,
  leaves no gate held; longer cuts are measured; and through each cut every
  block a writer to new clusters was told done reads back (react).
* A planned restart of an agent keeps its `dnv_tgt`'s instance, and the
  agent makes, starts, stops, freezes, deletes and unloads nothing of the
  stack it adopts; a killed agent's `dnv_tgt` serves until the fence and the
  lease (react; reboot).
* A takeover from a dead primary loses no acknowledged write, a completed
  write to a new cluster included (react; many).
* A primary cut off from the control plane fails over as a pause, its
  deposed teardown writing nothing to a leg (cutoff).
* An old primary still serving at the fence makes a host's write wait, not
  fail (cutoff).
* A primary cut from its disk nodes alone fails over to the standby that
  reaches them, as a pause: its leg connections leave from its node's
  address, the new primary's leave from its own with the pool's leg deadline
  as their Connect bound, and no acknowledged write is lost (cutoff).
* The failover passes over a standby cut from a disk node while another
  candidate reaches every leg, and the status read lists that standby
  (cutoff).
* One controller node holding many primaries fails each over once (many).
* The data plane runs without the control plane (cutoff).
* The clone's copy survives a handover of its primary, and of its source
  pool's (copy).
* A clone into a volume that holds data, or from a source of another size,
  is refused with an error row and copies nothing; a clone deleted with
  force in the middle of its copy is detached from its source by the
  primary before the worker drains its record, its volume keeping the
  clusters copied, reading zeros in the others and opening with no source
  on a new primary; a transfer's delete is refused while a clone copies
  from it (copy).
* A status read per module says whether the pool is sound: the status read
  names no fault and the primary's typed rows read every store and every
  mirror sound (the ending).
* A restart of a node's whole data plane is seen as one, and the restarted
  node holds nothing of the pool until it is rebuilt (react; reboot).

**What it does not prove.** The RPCs it never issues, the deletions of
clusters, disk nodes and controller nodes, the listings of disk nodes,
controller nodes and workers, the capacity read `GetClusterCapacity`
(`architecture.md`, Clusters), the take-back of a grow `WithdrawGrow`, the
re-point of a clone `UpdateCloneTrConf` and the change of a transfer's
hosts `UpdateTransferHosts`, and those a default run never issues, the
listing of clusters, the id step and the restore check
`CheckControllerNodeRestore` (`architecture.md`, Controller nodes), which
only the opt-in upgrade case does: the gateway suite issues each of them
but `WithdrawGrow`, which the gateway package's Go tests issue,
the dnvctl suite each against its fake gateway, and the csi suite reaches the
capacity read through dnv-csi and through `dnvctl`; this run discards the
whole cluster between cases. Error paths, beyond the few refusals the cases
assert on purpose; validation and CLI semantics are the gateway and dnvctl
suites'. Concurrency: one dnvctl call and one case at a time, many pools at
once only in the many-pools case, and never a revision token, since a
present token changes what the gateway checks (`gateway.md` GW6; `dnvctl.md`
CT3). ANA path selection between two usable controllers. Auto-grow, cntlr
replacement, leg repair, a failover after the primary's cn agent is killed,
a failover of a primary cut from its disk nodes alone, the forced start, the
double fault and the take-over of a group's repair, on a pool of more
than `REACT_SLICE_CAP` slices. A forced start with an override after a
group's last healthy leg died during a copy is the lab's
(`dataplane/lab/README.md`, `lab.data_forced_start`), not this suite's. A
demotion hold that the old primary's report ends early (`dnv-worker.md`
RW22): the cases only log which of the two ended the hold, the report or the
timer. The default location and the pool
create's first preference (`architecture.md`, Disk nodes, Per-operation
allocation): every node passes its role as its location. And everything the
lane cannot show (Known limits): several machines and a real network, a
power cut, a machine's reboot, a Linux kernel of another series as the host,
more pools per controller node than the lane runs, the slice ceiling with
mirrors of two or more legs, a long run past a few hours, and `pcie` disks.

## Topology and parameters

The suite runs in the lane mode alone (E2E1; `layout.md`, Directory tree,
The lane mode): every role flag names the lane, and every role is a set of
processes there, on its own loopback address, ports, work folder and process
group. The control-plane role runs etcd, `dnv-gateway`, `dnv-worker` and
`dnv-cdc` as the ssh user, and `dnvctl`, which runs on the lane against the
gateway on the role's address (E2E2). Three controller-node roles run each a
controller-node `dnv_tgt` and one `dnv-agent cn`, each registered at a
location of its own and started with its role's address as its leg source
address, so that its leg and clone-source connections leave from that
address; two carry the pool's cntlrs and the third none, where
the ops case's third cntlr and the cntlr replacements land. Two to four
disk-node machines, two in the lane's runs but the `legs3` case's four
(The cases), run each one disk-node
`dnv_tgt` shared by many `dnv-agent dn`, as a machine with many disks does
(`dataplane.md`, Process model), every one on a sparse image file of its
own, with its own gRPC port and its own NVMe/TCP listener port, so that a
cut of one listener is the cut of one disk node, all registered at their
machine's location (E2E4). host0 is the lane's kernel NVMe/TCP host, the
build host's kernel too, which the suite reaches under host0's own host NQN
and host id, every connection made from host0's address; it runs nvme-cli,
fio and the suite's writers, and nvme-stas inside the cutoff case alone
(E2E10). host1 is an SPDK host process, a test-build `dnv_tgt` with the
host's start-up config, which retries an IO a few times on a path's error
before it fails it, under host1's own host NQN; the suite
drives it through its JSON-RPC calls: `bdev_nvme_attach_controller` of each
cntlr's address in multipath for a connect, `bdev_nvme_start_discovery`
through the cdc for a discovery, the test build's verified loads for a
writer, and `dnvtest_io`, `dnvtest_read_raw` and `dnvtest_verify` for the
blocks it writes and reads. Every dnv daemon of the run logs at
`--log-level debug`, so a failed run's logs hold the reads a fault needs and
the steps that read a converge's calls see its reads too (`log.md` R6, R9).

The smoke case's nodes run the product `dnv_tgt` and the product
`dnv-agent`, which the release ships; every other case's run the test
builds, whose raw read of a side the planted pattern's read of setup needs,
and no case uses a test hook of an agent or a fault bdev on a node; host1
is the test build in every case, for its loads, its verifies and raw reads
and the delay bdevs that pace its loads (`dataplane.md`, The two builds).
The suite computes
the NQNs and the names of the SPDK objects the agents mint, mirroring
`common/name_fmt.go` (`dataplane.md` DP21), and never mints one; it renders
ids from dnvctl's decimal strings, never through shell arithmetic, as a
cluster id can exceed the shell's signed range; each namespace has an
explicit uuid, so a host finds it by its uuid, the one name that survives a
reconnect, and a namespace whose bdev host1 finds by its uuid has the uuid's
16 bytes as its NGUID too, as an SPDK host gives a namespace's bdev the
NGUID as its uuid where there is one; and each host connects as itself,
under a host NQN of the suite's prefix distinct from the other's, by which
the suite's kernel controllers are told from every other controller of the
lane's kernel. Every log of the run stays in the run folder on the lane,
each case's logs kept under a folder of the case when the roles are reset
between cases, and every log is fetched into a folder of `integtest/bin/` at
the run's end, passed or failed; a run asked to keep its logs also copies
every role's logs of each case to a directory of its own on the suite's
machine, which the many-pools case's read of the worker's check rounds uses
(`integtest/round_counts.sh`).

**Parameters.** The slice count, by default the ceiling; the legs of a
group's mirror, one to `MaxLegCntPerGrp`, by default `DefaultLegCntPerGrp`;
the dn agents per disk-node machine, by default the placement bound (E2E3);
one case to run alone, a default case or an opt-in one (The cases); the
many-pools case's pool count, at most `LANE_POOL_CNT_MAX`, and the long
run's length, at least half an hour, which each case alone takes; the
writer of the react case's fsync stage, which that case alone takes; a
cleanup-only run that sweeps the lane and stops; and a directory on the
suite's machine to keep the logs in. Every other number derives from these
before the lane is touched, and a slice count `CreateStoragePool` would
refuse is refused at parse time. The react case builds its pool at the slice
count but at most `REACT_SLICE_CAP`, a constant of the suite: react's
strided writes need its pool to take the cluster's stripe whole, which a pool
does only while its slice count times that stripe is within
`MaxNvmeTcpCmdBytes` (`architecture.md`, Common validation), a product the
driver checks at preflight, and react's waits on reactions are sized for a
pool whose build answers its check rounds within the worker's bounds. The
cutoff case builds at the slice count and runs its cut of the primary from
the disk nodes only up to `REACT_SLICE_CAP` slices, as that stage's writer
needs the same whole stripe, and its election by reach under the same bound.
A
thin device's size is a whole number of the suite's own unit per slice,
which every stripe this suite's pools store divides, so the sizes do not
depend on the stripe the pool takes.

**The placement bound.** A create puts every leg on a disk node of its own
and a scan keeps one disk node per location (`architecture.md`,
Per-operation allocation, Finding DN candidates), so a group's legs come
from distinct machines and a pick fails once fewer machines than a group has
legs hold an unpicked disk node; hence many agents per machine. The bound is
the least count per machine that rules starvation out by counting, sized by
the ops case rather than the create: after the create and its own grows, ops
needs a side-less disk node on as many machines as a group has legs, and
guaranteeing that guarantees the create. A run that holds the react case is
sized by react's migration step too, which needs an enabled side-less disk
node on a machine none of its group's legs uses, when the run has more
machines than a group has legs. The guarantee is sufficient, not necessary:
below the bound the proof is lost, not the run. The many-pools case takes
the count its pools' sides need, a third more than they take on average, and
never below the bound; the long run the larger of the bound and its wide
pool's own.

**Event thresholds.** Only a pool's create sets its thresholds, so each case's
set is chosen just before its pool is built, and a case without one dies
rather than defaulting. smoke, ops and copy build under a quiet set longer
than any wait, a wide margin rather than a proof, as a failover or a repair
of the worker's they did not ask for would invalidate their absolute counts
and the steps they wait on, and copy's repairs need their dead legs left to
the operator, so that the worker's own repair cannot race an operator's
create (`dnv-worker.md` AR8). Copy's failovers are the planned handovers it
makes itself, which wait out no threshold (`dnv-worker.md` AR5). react builds
under the short reacting set, as cntlr replacement and leg repair wait out
thresholds whose defaults lie beyond any wait the suite could afford
(`dnv-worker.md` AR7, AR8); the legs3 case builds under it too, for its
repairs. cutoff builds under the cutoff set, as its
failover must come within seconds of the cut: its primary threshold is the
shortest the gateway accepts on the suite's clusters, derived from the tree's
default check interval rather than typed (E2E12). Its other three are the
quiet set's, as nothing else may react while the primary's agent is stopped:
cntlr replacement must not replace the stopped cntlr before the case
continues it, leg repair has no fault to repair (the legs a primary cut from
its disk nodes cannot reach are whole there, and the new primary reaches
them), and the elected standby is held to the cntlr threshold while it
settles (`dnv-worker.md` AR5, HL2). The
many-pools case builds under the cutoff set too, for the same reasons. The
reboot case builds under a reboot set: a primary threshold longer than the
restart of a killed node's processes takes, and the quiet set's other three,
as nothing else may react. The upgrade case builds under the quiet set, as
nothing in it may react but the takeovers its disables ask for. The long
run builds under the shipped set, which names none, as its subject is the
shipped thresholds. Every other set names
all four, as an omitted or zero threshold resolves to its default when read
(`gateway.md` GW11; `dnv-worker.md` AR4) and the default primary threshold
is short; in every set the leg threshold exceeds the side threshold and the
primary threshold meets the gateway's floor (`architecture.md`, Common
validation). The driver checks every set's primary threshold against that
floor at preflight, so a set below it stops the run before anything is
built, not at its case's create.

**Timing.** Every bound on a failover's or a copy's duration is an
"eventually" bound: IO continuity is judged against the hosts' IO timeout,
where the product promises a pause and no failure, and completion against a
few minutes, longer where a case needs it. Every measured pause, a
failover's, a write's, a copy's, is logged as `pause_s` on the lane's one
clock and never judged; a case that took longer than the design's estimates
but held its assertions passes (`architecture.md`, Failover).

## The rules

E2E1. **Roles come only from argv, and every one names the lane.** Every role
is named on the command line and nothing is hardcoded: the role counts are
enforced, one control plane, three controller nodes, two to four disk-node
machines and two hosts; a role flag that names another destination than the
others is a die; and the destination is never an address a process binds or
a record names, as each role's address is its own loopback address of the
lane mode. A run without the lane mode is a usage error.

E2E2. **The control path is the shipped `dnvctl` only.** Every control-plane
read and write is the shipped `dnvctl`, never a `workerctl` or `gatewayctl`
write or a direct etcd write, one ssh to the lane per invocation, run as the
ssh user against the gateway on the control-plane role's address, its status
and both streams framed apart: a success exits zero with an empty stderr and
one JSON document, a refusal with one stderr line naming its code and trace
id (`dnvctl.md` CT4, CT5). `workerctl` runs on the suite's machine only to
print the tree's constants, and etcd's client is shipped and invoked by no
case but the upgrade case, which takes etcd's
backups with it and restores one with etcd's restore tool, shipped for that
case alone: the backup and the restore are the operator's acts that case
tests (`architecture.md`, etcd backup and restore), not a write the suite
makes in place of `dnvctl`. A node's `dnv_tgt` is read through its RPC
listings and, for a fault, driven through its own RPCs, a leg failed in the
primary's mirror (`dnv_mirror_fail_leg`) and a dead disk node's listeners
removed (`nvmf_subsystem_remove_listener`); no case makes or removes an
object of the pool through them.

E2E3. **The dn agents per disk-node machine default to the placement bound**
(Topology and parameters, The placement bound), in a run that holds the react
case the larger of it and react's migration step's own count. An override
below that default is a warning naming the demand it risks, never an error; a
count above the suite's cap of agents per machine, given or derived, is a die
that names the fix: fewer slices or more machines. A run of the many-pools
case defaults to the count its pools' sides need, never below the bound; a run
of the long run to the larger of the bound and its wide pool's own.

E2E4. **Every dn agent of a machine registers that machine as its
location**, and every controller node a location of its own, so a group's
legs come from distinct machines: asserted after the create and every grow.
A migration's destination or a repair's fresh new leg excludes the group's
locations only at the allocator's first tier (`architecture.md`,
Per-operation allocation): on as many machines as a group has legs, the
lane's runs, it comes from the second tier, on a machine one of the group's
legs already uses, which the cases log and accept. A step that needs the
new leg kept off some disk nodes steers the pick instead, by disabling
them, which leaves their sides serving (`architecture.md`, Disk nodes,
UpdateDiskNodeDisabled), until the leg exists: copy disables those of the
machines of the group's other legs before the migration whose destination
machine it kills, and asserts the destination off them; react disables
those that hold a side before each step whose fresh leg must sit on a disk
node with no other side. A leg's new side is a new leg with a subsystem of
its own, so a destination beside its source collides with nothing.

E2E5. **Sparse image files and allocation caps.** Every disk node's disk is a
sparse image file, its first extent the store's metadata, its others the
extents its sides take, and one random pattern for the whole run is written
into every fresh image file before its agent starts, at the head and the
tail of the extent a fresh disk node's first side takes. The cases' sides
allocate what they write: a metadata side its extent, as the controller
node's store create writes its metadata region, a data side its mirror's
superblock area, the first MiB of its mirror's data area, which the
mirror's create zeroes (`architecture.md`, Group on-leg layout), and
whatever a host writes into it. The allocation caps, one
per image file and one for the whole run at what the pool's own sides cost
plus slack, a part of which grows with the disk node count, and with the
disk node agents a machine holds, for the agents' logs and stores (a disk
node agent's listings of its machine's `dnv_tgt` name every agent's objects
there), count both and the pattern, and are asserted after every case, the
run's cap on the run folder less the logs of the cases before, which it keeps
and their own cases measured, beside the free space of the lane's file
system under the run folder.
The many-pools case's and the long run's caps are their own, since their
disk nodes carry the sides of many pools.

E2E6. **Cleanup runs at the start, between cases and at every exit.** The
lane mode's sweep runs before anything is built and removes what an earlier
run of the suite left: its processes, its kernel controllers, its nftables
table and its run folders (`layout.md`, Directory tree, The lane mode).
`cleanup_all` runs between cases and never dies but reports: it takes the
hosts down first, then every node, each `dnv_tgt` held to a clean stop, then
the control plane, and keeps each role's logs; `cleanup_start_gate` then
stops the run when anything of that cleanup was not done, a `dnv_tgt` that
stopped badly among it, so that a case is never built on what the last one
left and a sanitizer finding is never lost. At every exit, passed or failed,
the run leaves the lane as it found it: a failing run takes its diagnostics
first, while everything runs; then host0's writers stop, nvme-stas and the
autoconnector are put back, host1 lets go of its controllers, the case's
packet faults go with the suite's table, and the lane mode's teardown stops
every process, checks every `dnv_tgt`'s stop, disconnects the suite's kernel
controllers, gives the hugepage pool back, fetches every log and checks the
residue; a residue or a bad stop makes the exit status non-zero, after a
PASS too. A run that SIGTERM, SIGINT or SIGHUP stops before its exit handler
exits non-zero and logs no PASS. The exit handler's removals are best effort:
a signal while it runs, a dead terminal or tee or a full disk can end them
early. After a stopped or failed run, run the suite with `--cleanup-only`, as
the runner does after a failed run: it takes the lane, sweeps and gives the
pool back.

E2E7. **No direct-IO flags to dd.** The lane's dd mishandles direct IO, so
every dd write on host0 is buffered and synced and every dd read that must
reach the media follows a cache drop. host0's IO that may block runs
detached, as its IO may wait on a path and `timeout` cannot bound a task in
uninterruptible sleep: the write loop, the
stamped writer, the writer to new blocks and the many-pools case's writers
and path sampler, each a process of host0's role that reports through files
and stops on its stop file or by itself after a bound. Every other read,
cache drop and device write of host0 runs under a watchdog on the suite's
machine (`ssh_host_watched`), which abandons IO blocking where nothing said
it would, so the run dies with diagnostics, never hangs; the ops case's
write probe alone runs bare, where the namespace's gate fails a write at
once or serves it. host1's IO is a call
of its `dnv_tgt`, which answers or ends by its own timeout.

E2E8. **Every process through its role's launcher, signals by pid file.**
Every process the suite starts on the lane, etcd and every agent included,
is started by its role's launcher, so that it carries the suite's mark and
its role's process group, and is signalled by its pid file and its start
time, never by a pattern: the cases kill, stop and continue an agent, a
node's `dnv_tgt` or a whole node that way, reading the process state back
where a signal's delivery matters, and the cutoff case stops etcd and waits
for it to exit before it starts it again on the same data.

E2E9. **One suite runs at a time on the lane** (`layout.md`, Directory
tree). The suite takes the lane's lock, which every suite of the lane and the
data plane's own suites take, and holds it for the whole run; its ports sit
on its roles' own addresses, apart from every port the lane's own services
and the build host take on every address.

E2E10. **Hosts reach namespaces through the cdc, and every path a host holds
is the suite's own, but for nvme-stas's inside the cutoff case.** nvme-cli's
autoconnector is masked for the whole run, its prior state recorded outside
the run folder and put back at the end, by a cleanup-only run too, and in a
run that holds the cutoff case the lane's own nvme-stas units do not run:
units that run or start at preflight are stopped for the run, which units
recorded outside the run folder, and started again at the end, by a
cleanup-only run too. The one exception is host0 inside the cutoff case, whose
subject is what a host running nvme-stas sees: there nvme-stas runs under
host0's identity on the cdc suite's settings (`cdc.md`, Integration test plan)
against this run's cdc alone, the autoconnector still masked, and host0 lets
go of its own paths before nvme-stas starts and gets them back once it stops,
so every path host0 holds meanwhile is one nvme-stas made from a discovery
record and carries host0's host NQN. Its stafd and stacd are processes of
host0's role on a private bus, each in a mount namespace of its own whose
`/etc/stas` holds host0's identity and settings, as the cdc suite runs its
identities; the lane's own nvme-stas files are left untouched, its units
stopped as above, and the autoconnect rule override nvme-stas writes is
recorded before and put back after.
host0 discovers through the cdc wherever the subsystem has a `CdcEntry`,
expecting one subsystem record per cntlr the listing rule lists
(`architecture.md` [D18]; `cdc.md` DS3), behind the cdc's record of itself
(`cdc.md` DS12); a step that needs every enabled cntlr in the log first waits
until each is listed. host1 attaches each cntlr's address from the pool's
record by hand, as an SPDK host's discovery service would attach a
subsystem again on a listener host1 already holds, which the target's
duplicate-host policy refuses; it runs a discovery service only where a case
reads its own view of the cdc's records. Every connect the suite makes sits
between an export gate and a connect verdict, as the discovery log runs ahead
of the data plane and nvme-cli can exit zero having connected nothing.

E2E11. **Each case starts from an empty etcd and fresh nodes on fresh image
files.** A recreated cluster mints new cluster and disk-node ids
(`architecture.md`, cluster_id derivation), a disk node's store is named by
them, and an agent never makes a store over a disk whose store does not load,
so the last case's stores must go with their image files. Between cases the
suite runs the whole cleanup and its start gate, then the processes, every
node's `dnv_tgt` and agents on fresh image files and fresh local stores, and
the whole of setup, which clears every id the last case read; that rebuild is
also where the next case's thresholds take effect.

E2E12. **The shell literals mirror named constants and say so.** Every number
a Go constant owns is repeated beside a comment naming the constant, except
those read from `workerctl constants` at the driver's preflight:
`EtcdMaxTxnOps` and `EtcdMaxRequestBytes`, which etcd must be started with
and which this suite, committing the transaction the first is sized by, must
not hand-copy; `MaxLegCntPerGrp` and `DefaultLegCntPerGrp`, the range and the
default of the legs a run builds; `DefaultHealthCheckInterval`, the check
interval every cluster of the suite stores, from which the cutoff set's
primary threshold is derived and against which every set's primary threshold
is checked; `DefaultPrimaryUnhealthy`, the primary threshold the long run's
pools resolve to; `DemotionHoldTimeout` and `FenceRoundIntervals`, from which
the cutoff case computes its waits (`dnv-worker.md` RW24);
`DefaultStartHoldSeconds`, the start hold every cluster of the suite stores
(`dnv-worker.md` HL8), which bounds the waits on a restarted agent;
`DefaultStripeUnit`, the stripe every cluster of the suite stores, which the
react case's stripe also mirrors, the preflight holding that copy to the
value read; `MaxNvmeTcpCmdBytes`, which the pool's stripe times its slice
count and the IO sizes host0 reads are held to; `DefaultStoreClusterSize`
and `DefaultMirrorRegionSize`, which setup holds the stored conf to; the
mirror's timers `DefaultLeaseMs`, `DefaultDeadlineMs`, `DefaultMarginMs` and
`DefaultHoldMs`, which say what a measured pause is made of; and
`MaxSliceCntPerSp`, the ceiling. The pool's stripe, which its create does
not name, is read back and held to the narrowing's rule by its properties
rather than by a copy of the arithmetic, and so are its store's cluster size
and its mirrors' region.

E2E13. **A crash fails the case.** As each case ends, before the cleanup
between cases moves the logs aside, the suite reads every log of the run's
roles on the lane: in every program's log a line that starts as Go's report
of a crash starts, `panic: ` or `fatal error: `, while a record that holds
those words inside a field never matches, and in every `dnv_tgt` log a
sanitizer's report or a failed assert; a hit fails the case with the role,
the log and the line. The preflight proves the read on sample logs it plants,
a Go program's and one marked as a `dnv_tgt`'s. A sanitizer finding of a
`dnv_tgt` when it stops, between cases or at the run's end, fails the run
through its stop check (E2E6); a crash of `dnvctl` is in no log but in its
call's exit status and stderr, which E2E2 frames apart.

## The cases

The cases run in order, each on a fresh pool (E2E11): smoke, ops, copy, react
and cutoff. An opt-in case runs only when the run names it as the one case to
run alone, and never in that order, as it holds the lane far longer than a
default run or needs parameters of its own. Each stage has its own trace id,
sent by every dnvctl call of the stage and carried by the gateway's records
and an agent's records of the reads the gateway makes for that call, never by
the converge it sets off, which runs under the worker's ids (`dnv-worker.md`
RW10). Every wait on a condition is a bounded poll, never a fixed sleep: a
stack built from nothing gets the widest budget, an increment a narrower
one, and a reaction its threshold plus a few passes. A read that a negative
rests on, an RPC listing of a `dnv_tgt`, a host's look for a namespace's
device or the look for a process's exit, fails its poll or its assertion
when it did not answer, as a failed read taken for an absence would pass
every negative built on it. The agents' mutating calls are read from their
own records of each `dnv_tgt` call, the method and the parameters of every
call that changes the node, after a mark of the agent's log (`dataplane.md`,
Records).

**Setup** proves each layer before the next rests on it: the gateway serving;
the node check of every node (Preflight);
the cluster storing its conf (`gateway.md` GW11); every node registered,
through the `ABORTED` a not-yet-serving agent causes, with its typed rows
OK, a disk node's disk, listener, local store and store, its store's
cluster equal to the extent size, its data clusters the image file's extents
but the first and every one free, and a controller node's listener and local
store; the create read back field
by field — each leg on its own disk node, each group across machines, the
cntlrs on distinct nodes with one primary, the slots (`architecture.md`,
cntlid slots), and the stripe, the cluster's narrowed to the slice count, its
product with the slice count within `MaxNvmeTcpCmdBytes` (`architecture.md`,
Common validation); every side provisioned (`architecture.md`, Side
provisioning protocol), the pause from the last side to the primary serving
its term logged; the primary's stack complete, every mirror at the pool's
term, and the standby with its subsystem and gates and no leg, mirror,
concat, store or volume, read from the live shape so that a primary role
moving under the wait is followed and reported; a thin device with its
volume; and a namespace over it, under a subsystem admitting both hosts,
that host0 reaches through the cdc, the export gate and the connect verdict
and sees optimized through the primary and inaccessible through the standby,
with 4096-byte logical blocks, host0's block layer holding an optimal IO size
and a largest request within `MaxNvmeTcpCmdBytes` for the namespace's head
device and both path devices. Before any host writes to the pool, host0 reads
the volume whole as zeros (`architecture.md` [D15]), and each side, read raw
through its disk node's `dnv_tgt` with `dnvtest_read_raw`, shows what
creation wrote: no side's head holds the planted pattern any more, as the
mirror's superblock area lies there, and every data side's tail still does,
as nothing zeroes a side's tail; a metadata side's tail is not judged, as the
store's metadata region may reach it. The agents' own calls show every slice
store made with no clear, once across the controller nodes, and every side
lvol thick, and every side's fence row reads the pool's term, the primary's
host NQN of that term and its confirmation. The disk-node half is skipped
and logged on the product build, which has no raw read, and after a build
whose reactions changed its legs, which leaves a side other than the one the
create placed over the pattern. host1 starts and its host NQN is admitted.
The random pattern written through the namespace then gives the digest every
later step compares, and the pool's space read (`architecture.md`, Storage
pools) shows every slice read from the primary's report, at least the
pattern's bytes in use, and the volume's size as the pool's virtual size.

**smoke** has setup as its subject: the pool comes up whole on the product
builds, and deleting it gives every extent back and leaves nothing behind in
any node's `dnv_tgt`, the two statements the other cases assume. Its counts
are absolute, so a moved side count or any repair is a reaction under the
quiet thresholds and a finding about the lane. Before the teardown it judges
the default log level by the level field every record carries, with no run at
that log level: in an idle window of five check intervals, the primary's cn
agent logs no check round message, `dnv_tgt` read, operating-system read or
command above Debug (its store test's write and removal of its probe file,
writes at Info that come at their own interval, are left out: `log.md`, The
store test), and the worker no round message or etcd read above Debug,
while both log round messages at Debug (`log.md` R6, R9; `grpc.md` L6); the
bytes of the window and of its records above Debug, what the default log level
would keep, are logged and not asserted. It runs first, so a lane that cannot
build the shape fails after one build.

**ops** proves the pool-scoped mutators and readers that setup, copy and the
ending do not exercise, with absolute counts and an unchanged digest: the
pool's reads; a data grow (`architecture.md`, GrowSlice), the group on as
many machines as it has legs, provisioned and created, its mirror made with
no first fill and the slice's store grown, the primary's typed rows showing
the mirror whole with no resync, the concat sound and the store's data
clusters grown, under host1's verified load; the cntlid
slots grown, each cntlr's subsystem in its slot's range of controller ids,
read from its `dnv_tgt`'s `nvmf_get_subsystems`, and a third cntlr on the
third controller node in the new slot, its shape a standby's, refused
deletion while enabled, out of the discovery log once disabled and gone once
deleted (`architecture.md`, Cntlrs, cntlid slots); the typed inspects of a
side, a disk node, a controller node and a cntlr, each held to its node's
RPC listing: a side's lvol, export and fence of the term, a disk node's disk,
listener, local store and store with its counts, every layer of the primary,
its mirrors whole at the term and its term served; the level ladder, the
read-only rung by the gate serving reads and failing writes, unmaps and
Write Zeroes with the data unchanged (`architecture.md` [D11]), a hold at the
store-less level that is a pause, under host0's write loop of setup's own
bytes, none of whose writes fails and one of which waits out the hold, and
under host1's load, which fails no IO before the SPDK host's ANA transition
time (10 s; SPDK's initiator then fails the IOs that wait, with ANA
Inaccessible, where a Linux host waits on), none once the pool is back, and
whose journal verifies, and
every rung down to disabled and back, each awaited on the primary's applied
revision (`dnv-worker.md` RW14) and holding exactly its level's layers, the
rest missing with the level's reason (`architecture.md`, SpLevel), the disk
nodes exporting no side at the side-less level; a snapshot and its has-data
bitmap, exact for slice 0's clusters (`architecture.md`, Bitmap reads); a
park, the namespace's gate parked and drained and its listener state
inaccessible with the device kept, then the namespace repointed to a new
volume, which reads zeros, to the snapshot, which reads setup's pattern, and
back, the gate suspended and resumed onto the other volume's base as the
agent's own calls (`dnv_gate_suspend`, `dnv_gate_resume`) and `dnv_gate_get`
show (`architecture.md`, Subsystems, namespaces); a disabled disk node and a
disabled controller node each proven by a refusal; the deletes; and an ext4
file system's fstrim, which frees the files' whole clusters where the stripe
unit is at least the cluster (below it, as at 32 slices, what it frees is
logged), and frees none of a volume with a snapshot below it. The pool's data
in use is read from `sp inspect` after each step, from a reply whose
observation of the primary was made entirely after the step: the second new
observation since the first reply, no converge of the cntlr running
(`dnagent.md` SH28 to SH30), as the primary reports what its agent last read,
about a check round before, and longer while a converge of the cntlr holds
its reads off (`dnv-worker.md` HL7).

**copy** proves the four RPC groups that move bytes — transfer, clone,
migration and repair — each judged by the typed rows of the pool's primary,
the RPC listings of the nodes' `dnv_tgt` processes, the agents' own calls and
data read back: host0 reads setup's digest, and host1 writes blocks under
seeds with a journal and checks them with `dnvtest_verify`. Its pool is
created with a fill rate, which the controller node gives every mirror, so
that every copy lasts seconds per region and a fault lands in its middle; a
clone is slowed by its hydrate pause. A transfer with auto-suspend parks its
origin and exports it under the transfer's own NQN and uuid, read-only by its
gate and admitting host1 alone, which reads the origin's digest through it and
is refused a write. A clone of that transfer into the same pool is served at
once, hydrated over the origin's has-data clusters with the bitmaps appended,
host1's write to it kept, then detached, latched and drained by the worker;
host0's IO sizes for its namespace hold after it (Purpose).
The transfer's delete serves the origin again and leaves the clone readable
with no source. A migration of a leg is the mirror's replace through the
primary (`dnv_mirror_replace_leg`): the new leg fills under the fill rate, the
finish is refused until the leg is whole, then the old side is freed, and
host1's stamps read back from the moved leg alone, the group's other legs
failed on the primary (`dnv_mirror_fail_leg`) and held out by a cut of their
listeners for the read. A second migration, cancelled while its leg fills,
fails that leg, ends aborted and goes, the group keeping its legs. The
destination's machine killed in the middle of a migration's copy, its
`dnv_tgt` and agents at once, and started again once the primary's mirror
holds the new leg out of its copy (its controller given up after
`ctrlr_loss_timeout_sec`): the new leg is taken into the mirror again, the
copy runs to its end, and the stamps read back from the moved leg alone
(lane-limited, below). The moved leg's machine killed under host1's verified
load and started again within seconds: its legs catch up, no write is lost,
and every acknowledged write reads back from the moved leg alone
(lane-limited, below). The same machine killed again under host1's load and
kept away until the primary's `dnv_tgt` lists no controller with a path to
it, past `ctrlr_loss_timeout_sec`, the time logged and judged by nothing:
while it stays away the primary's agent attaches nothing for three check
intervals and the moved leg's row reads missing, its disk node not
answering; once it is back every leg of it is attached again and re-added
(`cnagent.md` CN10), with the pool's revision unchanged, no repair and no
failover, no write lost and every acknowledged write read back from the
moved leg alone (lane-limited, below). A fourth migration of the moved leg
copied whole and not finished; the primary's `dnv_tgt` alone killed and
started again and its cntlr disabled, so that the pool fails over: the new
primary's agent starts the group's mirror from every attached leg, the mirror
refuses the old leg as removed from the array, and the agent starts it again
without that leg (`cnagent.md` CN12), as its own logged calls show; the new
primary's report holds the new leg healthy and no slot of the old one, the
migration stays whole, host1's blocks read back through the new primary, the
finish then runs (asked again while the gateway answers that the primary's
report is behind the pool, `gateway.md`, Migrations), the old side is freed,
and the old cntlr, enabled again, takes the standby's shape; with mirrors of
one leg the new leg alone starts. An operator's repair of a leg whose disk node agent
died with its listeners removed: started, its cancel and an early finish
refused while it copies, finished once whole, no failover and no write lost,
the returning agent removing the freed side. Then a clone's copy, slowed by
its hydrate pause, across a planned handover of its primary in its middle and
then of its source pool's primary, the clone given both of the source's cntlr
addresses, the source sized to whole clusters for each slice of the case's
pool (32 MiB at 32 slices) and the destination of the source's size, as
CreateClone's precondition asks, which the stage asserts: host0's IO sizes
for the clone's namespace hold while it copies, and the copy goes on
from at least the count read before and ends with a destination equal to
the whole source (Purpose). Last, three more clones of that source into
volumes of the case's pool. A clone into a volume host1 wrote is refused
(`cnagent.md` CN14): the primary's source row of the clone reads an error
with `RES_REASON_CLONE_REFUSED` that says the destination holds data, its
typed reading shows it neither parented nor detached with nothing copied,
no role moves, the volume serves host1's blocks and zeros elsewhere, a
delete without force is refused, and the forced delete takes the clone away
and keeps the blocks. A clone into a volume larger than the source is
refused the same way for the sizes (`cnagent.md` CN18), the volume built
with no parent and no member view. A third clone, slowed as above, is
deleted with force a quarter into its copy: the transfer's delete is
refused while the clone copies (`gateway.md`, Transfers); the
primary detaches every slice's lvol from the source without the final
check, under the suspend of the volume's gate, and its timeline event of
that detach comes before the worker's `clone drained` record
(`dnv-worker.md` CLD14); the volume then reads the source's blocks in the
clusters each slice's lvol lists as held and zeros in the others, and
serves a write into a cluster the copy did not reach; the transfer's delete
then passes, and after a planned handover the new primary opens the lvols
with no source and attaches none, host1 reading the same through it. With
mirrors of one leg the steps that need a second leg log that and leave out.

**react** proves the four reactions on real faults, a forced start, the
double fault of a group whose last healthy leg dies in a repair's copy, an
operator's take-over of a repair, the silence of a migrating leg's group's
disk node, the kill of the primary's node, twice, under host writes, and
measured cuts of a whole group, on a pool of at most `REACT_SLICE_CAP` slices
under the reacting set, each reaction asserted from the record the worker
writes. Its pool is created with a fill rate, which the controller node gives
every mirror, so that a fill a fault must meet is still in flight when the
fault lands, as the stage checks first. A snapshot of the pool's facts and the
reaction target come first. A data grow (AR6): strided writes take slice 0's
store past its mark, read from the primary's typed store fields, and run past
the store's end, where they wait in the namespace's gate for the grow
(`cnagent.md` CN66) and none fails; the slice gains exactly one data group,
the agent's own calls showing `dnv_concat_append`, `bdev_lvol_grow_lvstore`
and the gate's `dnv_gate_resume`, and the gate's counters a hold on no-space. A planned restart: the
primary's cn agent stopped in order while its `dnv_tgt` serves, host0 reading
its digest while no agent runs, the agent started again on the same `dnv_tgt`
instance, reporting no data-plane restart and making no make, start, stop,
delete or unload call; no failover, no replacement. AR5: the primary's agent
killed with its `dnv_tgt` alive, host0 having let go of its paths to it first,
as the killed agent's `dnv_tgt` keeps its listener optimized while its gates
answer inaccessible once the lease ends; the primary moves, every leg
subsystem of the pool on every disk node then admits the new primary's host
NQN of the new term alone, every mirror of the pool on the old node's
`dnv_tgt` is frozen or has lost its lease, and the new primary serves its
term; the pause is logged. AR7: the cntlr replaced on the third controller
node, its standby shape typed; the dead agent started again, its `dnv_tgt`
swept empty of the pool. AR8: a disk node's death, its agent killed and its
own listener cut, the worker's repair with a fresh leg finished, the bad leg
out of the group, the primary's add of the new leg with wipe in its own calls,
the group whole, and the returned disk node removing the old leg's subsystem.
AR8 with no live leg: both disk nodes of a group down, the second once the
primary's mirror holds the first's leg out, no repair for passes past the
thresholds, failovers counted and allowed, as a group's last leg takes the
pool's lease with it; the disk node that died last back, and AR8 repairs the
other leg. A forced start (Purpose): the mirrors stopped in order at the
mirror-less level, where reactions stop and hosts wait, one leg's disk node
dies, and back at the store-less level the mirror refuses to start without it,
its newest superblock calling it healthy (a primary that lost the pool's lease
is deposed and holds no leg, and at these levels no reaction gives it a new
term, so the forced start is met on a primary that holds the legs); the forced
start's refusals (the mirror running, the dead leg unread) and its start from
the other leg at a new term, in the agent's own call to `dnv_mirror_start`
with force and in the mirror's report; the mark cleared, the primary's
`grp_id_to_forced_term` naming the mark's revision for the group and the
group's `forced_term` equal to it; the dead leg back, removed and added
with wipe, confirmed for its wipe if the lineage rule holds it; the level back
to read-write, the group whole, the same primary, no failover. An operator's
take-over (Purpose): the free disk nodes' listeners cut so that the worker's
repair waits created, the flag set, the repair aborted and cancelled, the
worker's skipped reactions logged with their reason, the operator's repair
started, whole and finished, the flag cleared, no failover. A migrating leg's
group losing its other leg: a migration of one leg under host0's write loop;
once the new leg fills, the other leg's disk node goes silent, its listener
cut; the mirror fails it while the writes go on, the migration ends whole and
is finished, AR8 repairs the silent leg, and no write fails. The kill of the
primary's node, its `dnv_tgt` and its agent at once (lane-limited, below): AR5
and AR7, host0's reads, the dead path dropped once the cdc withdrew it, and
the node started again with a new `dnv_tgt` instance, its agent reporting its
data plane restarted and its `dnv_tgt` holding nothing of the pool; the second
kill comes with host0's writer to new blocks running, 4 KiB writes each
followed by an fsync, and every write whose fsync completed reads back, and
every write whose fsync was in flight at the kill too. Last, the cuts of a
whole group: every disk node that holds a leg of slice 0's data groups has its
listener cut, under host0's write loop; through each cut host0 also runs its
writer to new blocks with no fsync, every write in a store cluster no write
mapped before, and after the cut none of its writes has failed and every
block it was told done reads back. A cut shorter than the leg deadline and
the lease fails no leg, no write and nothing over, and asserts so. A cut of
three seconds is shorter than the lease, but TCP's retransmission backoff
can carry it past the lease (`dataplane.md`, Known limits): it fails no
write, fails the pool over at most once and makes no repair; where no
failover comes, the scratch namespace's gate on the primary passes IO again
with no IO failed at a hold's deadline (`cnagent.md` CN65); and at one
slice, where every write of the writer lands in the cut slice, the writer
is seen to wait out the cut. Longer cuts are measured, their failovers and
repair moves and pauses logged, with no failed host write and every group
whole again asserted after each. The write cache every path reads
is the target's report, the same through every role.

react's double fault comes after its forced start, at the read-write level,
under the real worker and gateway (`architecture.md`, Repair). One leg's
disk node of slice 0's first data group dies, and host0 writes over a MiB
the group holds, so that the other leg alone holds it; the worker repairs
the dead leg with a fresh one, and while the primary's mirror fills the
fresh leg the leg that keeps the data dies too. The pool is taken over and
its group waits: the primary of the new term attaches the fresh leg alone,
which holds no record of the group, and its start is refused; the role can
move again while no primary serves its term (`dnv-worker.md` HL10), so
every wait from the takeover on reads the primary anew. The
gateway refuses a forced start from the leg that keeps the data, whose
disk node is down, and one from the repair's bad leg, by name, and no mark
is written. Once the leg that kept the data is back, the group starts from
it by itself, with no forced start, and host0 reads the data that only
that leg held; the dead leg's disk node back, the repair ends with the
fresh leg in its place and the group whole. The failovers are logged, not
counted. The stage runs with mirrors of two legs alone and logs a skip
otherwise: a group of one leg has no other leg to die first, and in a group
of three the third leg stays healthy when the leg that keeps the data dies,
so the group never waits.

**cutoff** proves that a primary cut off from the control plane fails over as
a pause, that the data plane runs without the control plane, and that a
primary cut from its disk nodes alone fails over as a pause. The pool
settles with both cntlrs listed; a volume of its own is pre-filled; host0 is
handed to nvme-stas against this run's cdc (E2E10) and runs a detached 4 KiB
write loop with fsync. The primary's cn agent is stopped with SIGSTOP: its
`dnv_tgt` serves on, the writes still landing, until the failover, the old
primary's withdrawal from the discovery records and host0's path drop, the
disk nodes' fence at the new term and the old primary's lease, after which
its mirrors serve nothing; the failover time is logged, not asserted. The new
primary builds the stack and serves its term, and host0's writes run again;
host0's longest write and the time from the stop to the writes' return are
logged as pauses. Continued, the old primary tears down as a deposed primary,
read from its agent's own calls: no orderly stop of a mirror while its term
is not served, every unload abandoning, no listener set optimized; its
`dnv_tgt` holds none of the pool's mirrors, concats or stores, it keeps the
standby shape and the cdc lists it again. etcd is then stopped under the
loop until the worker fences itself, and started again on its data: no write
fails, nothing moves, and the worker rejoins. The loop and nvme-stas stop,
host0 gets its own paths back and the lane's own nvme-stas files read byte
for byte as before. Then the cut is taken again with a write of host1's in flight
through the primary alone, on a subsystem of the case's own that admits
host1 alone: the write neither completes nor fails while the old primary is
deposed, and completes once host1 has a second path, to the new primary,
and the old agent has run again; its blocks verify. Last, on a pool of at
most `REACT_SLICE_CAP` slices, the primary's controller node is cut from the
disk nodes alone (a wider run logs that it leaves the stage out, as its
writer needs each write to map a new cluster, which a stripe unit narrower
than the store's cluster does not give). The primary's leg controllers are
read first, every one leaving from the node's address, which the cut
matches; host0 runs react's writer to new clusters, each write followed by
an fsync, at a rate of the stage's own that keeps every job writing when
the cut lands; the cut is two counting rules of the suite's table, one for
each direction between the node's address and every disk node's listener,
put in at one instant. The worker applies one failover, to the standby;
while the cut stands, every leg subsystem admits the new primary's host NQN
of the new term alone, the old primary's mirrors stop serving, both rules
have dropped packets, and the new primary builds its stack, serves its term
and turns host0's namespaces optimized, its leg controllers leaving from its
own address and its attaches, read from its agent's own calls, carrying that
address and the pool's leg deadline as their Connect bound. The writer ends
with no failed write, every write whose fsync completed and every write in
flight at the cut reads back, a write begun after the cut completed, its
longest wait is a lease at least, and the kernel log holds no failed IO; the
times from the cut to the failover and to the term served, and the longest
write, are logged as pauses. With the cut off, the old primary has torn down
as a deposed primary, read from its agent's own calls since before the cut:
no orderly stop of a mirror, every unload abandoning, at least one, and no
listener set optimized; it holds the standby shape and its health epoch
clears. Then, on the same bound of slices, the election by reach
(`dnv-worker.md` AR5): a third cntlr joins on the idle controller node and
host0 gets a path to it; the standby with the smaller id is cut from every
listener of one disk node machine that holds a leg of the pool, by a
counting rule of the suite's table that must drop a packet. That standby's
check reads list the machine's legs unreached while its health epoch stays
clear, the status read lists it with a row of kind `STATUS_KIND_STANDBY`,
and the worker logs that it passes it over (`standby reaches no leg` with
one leg a group, `standby passed over for unreached legs` with more). The
primary's node is killed: the worker applies one failover, to the third
cntlr, which builds its stack, serves its term and turns host0's namespace
optimized, with no failed IO in the kernel log. With the cut off the list
empties and the row goes; the old primary's node returns as a standby with
no health epoch; the third cntlr hands its role over and, once its
handover has ended (`dnv-worker.md` RW22), is deleted, and host0 drops its
path to it. Every failover and every planned handover of the
case took a fence round with a term of its own, no side left out and no disk
node unanswered, the round that removes the cut node's silent connections
among them; a term may have a second round, the coordinator's first fan-out
after the worker's rejoin (`dnv-worker.md` RW24).

**many**, an opt-in case, proves that a controller node holding many pools
fails over as a pause for every one of them (Purpose), at one slice, under the
cutoff set. Setup's pool and the case's own, up to `LANE_POOL_CNT_MAX`, each
with a volume and a namespace, are built and settled; both hosts reach every
pool through both its cntlrs; a writer on each host writes every pool, host0's
fio with synced writes at a fixed rate for each pool, and host1's verified
loads, each held to one write a second by a delay bdev over its namespace's
bdev on host1. The first cut drops, in the suite's table, every packet to and
from the address of the controller node with the most primaries. The suite
itself then resets host1's connections to that node with `ss -K`: the
established ones once host1's keep-alive timeout has passed, and the
connects still backing off once the drops end, as an SPDK host acts on no
unanswered keep-alive and would wait on a silent path for ever (The
lane-limited stages). The second cut stops that node's cn agent with SIGSTOP and
continues it. Each pool's row reports its failovers, the time each host's path
turned optimized, read by a sampler on the lane, host0's longest write in each
window and each host's failed writes; every pool whose primary the node held
fails over once and no other, no write fails in a cut's window, and every
write a host saw complete reads back, host1's against its loads' journals. The
worker's check rounds of the build are logged, not asserted.

**upgrade**, an opt-in case, proves the etcd backup and its restore with the
programs that run (`architecture.md`, etcd backup and restore), in setup's
cluster under the quiet set. Pools made before the backup, one written by
host0, one grown after; the backup taken once the pools' records keep their
revisions; after it, a pool with host1's verified load writing into one of
its volumes and a data grow of the other. The control plane stops, etcd is
restored into its data directory, the old one moved aside, and started, and
the gateway with it, while host1 writes on; the id step and the restore check
on every controller node read the pools kept, the pool made after the backup
new with its lost thin devices, and the grown pool as one that may break.
host1's load stops with no failed write and its range verifies against its
journal; host0 reads its pool. Every agent stops, its local store set aside
and emptied, and starts again; the worker and the cdc start and a new backup
is taken. The primary of each pool kept, setup's included, holds its stack
with no term file, so at the worker's first request its agent tears the
stack down and the term is deposed (`cnagent.md`, Known limits): every
group's mirror row on it reads the lease of that term lost, and its agent
logs the old stack's teardown for the missing term file. The quiet set's
primary threshold outlasts the case, so the case disables the primaries of
the untouched pool and the grown one, and each role moves to the standby
under a new term (`dnv-worker.md` AR5), the time since the worker's start
logged. A new pool's id lies above the pool made after the backup, a new
thin device's above every id of the grow after it; the grown pool breaks,
its new primary making the concat over the restored record's two groups and
refusing the store on it, which the grow made larger, with
`RES_REASON_STORE_LOAD_FAILED`; the disk nodes free the sides made after the
backup, their side lvols and leg subsystems gone from their `dnv_tgt`, and
their counts agree; the untouched pool holds its data, read through its new
primary. The case ends with the space caps alone; its pools stay to the
run's end, setup's with its primary deposed.

**soak**, an opt-in case, is the long run: hours at the shipped thresholds
(Purpose). Setup's pool and a wide pool of one-leg mirrors, both storing no
threshold, each with a volume and a namespace, take a steady write from both
hosts, host0's fio and host1's verified loads, a generation a cycle, while a
cycle of grows, snapshots, migrations (with mirrors of two legs or more),
disables and enables and namespace creates and deletes repeats, no reaction
allowed while its operations run. A slow fault comes in each cycle, every
one at least once, each with its outcome: the primary's cn agent stopped half
of every second, its answers held below the round timeout, gives no reaction;
stopped three of every three and a fifth seconds gives one failover of each
pool whose primary the node held and no other reaction; a small loss of the
packets to every disk node's listener, by a random drop in the suite's
table, gives no reaction; the agent stopped nine tenths of every second, a
tenth of its CPU, is measured, its failed writes counted, not bounded; a
rate limit on what one disk node's listener sends gives no reaction. A
sampler reads every program's memory and open files, each `dnv_tgt` among
them, and etcd's size, and none grows past the stated bound; every
generation of writes reads back.

**reboot**, an opt-in case, proves that a reset of the primary's node fails
the primary over at its threshold and a restart of its agent alone fails
nothing over (Purpose), under the reboot set. The primary's cn agent stops in
order and starts again, then is killed and starts again, its `dnv_tgt`
serving each time: the agent reports no data-plane restart, the cntlr's
inspect shows none, and no failover and no replacement come past the
threshold. Then the node is reset, its `dnv_tgt` and agent killed at once and
started again (lane-limited, below): the agent reports its data plane
restarted, the cntlr's inspect shows it, and the primary fails over to the
standby at its threshold after the kill and before the agent's start plus the
start hold, the node serving again within the threshold, so that the
restart's report decided the failover and the time down did not; the
failover's pause and host0's are logged; the new primary's stack reads
complete and host0 reads its data. Last, the node's agent restarts alone
again: it saved the new instance and reports no data-plane restart, and
nothing reacts.

**legs3**, an opt-in case, proves that a group of three legs that loses two
gets both back in turn (Purpose), under the reacting set. It runs only with
mirrors of three legs and four disk-node machines, at one slice, and dies at
its start otherwise: slice 0's first data group then has its three legs on
three machines, each leg's side alone on its disk node, and the fourth
machine is free for a new leg. The case names the leg the group keeps and
the two it loses, takes a mark of the worker's log, and kills the two
lost legs' disk nodes on both planes, the smaller leg id's first, its leg
out of the primary's mirror before the second dies, so that it is due
first. The worker's repair of that leg is created, read (one bad leg, the
one asked), started, made whole and finished, its new leg in the bad leg's
place; then the other leg's the same way; a repair of a lost leg that goes
away while the leg stays in the group fails the case at once. Since the
mark, the worker's log holds no try-to-abort of the group's repairs, no
record with the trigger `other_leg_unhealthy`, two creates, two stage moves
to STARTED and two finishes of the group, no cancel and no failover. The
group's mirror on the same primary ends whole with three legs, host0 reads
its data, its paths read as before, optimized through the primary and
inaccessible through the standby, and its kernel log reports no failed IO.
The two disk nodes come back and remove the sides the pool no longer names.
The new legs' placement is the allocator's: the first goes to the fourth
machine, and the second to the machine of the first dead disk node, on
another of its disk nodes, as a disk node with a health epoch takes no new
side (`architecture.md`, Capacity index keys).

**The ending every case shares**, which the upgrade case alone leaves out but
for its space caps, first checks the pool's state while the pool still
stands: one status read (`architecture.md`, Clusters, GetClusterStatus) must
name no report, space, row, group or "more" row of the pool, but one a stage
left on purpose and names in `STATUS_ALLOW`, every page of the read taken;
and the primary's typed rows must read every slice's store OK with its typed
fields, and every mirror running at the pool's term with its lease held, no
resync, as many slots as legs and every slot healthy with no fill. Both are
read once the pool is settled, which the check waits for first: the primary
reporting the pool's revision, no converge of the cntlr or of its controller
node running, and no fill or resync running. A case's last step can leave
the primary converging for seconds at 32 slices, while no check round reads
it (`dnagent.md` SH29, SH30; `dnv-worker.md` HL7), and an observation older
than the status read's bound is a report row (`architecture.md`, Clusters,
GetClusterStatus). The check's own proof runs at every
preflight on saved samples. Then it proves that a pool deletes back to
nothing: only setup's subsystem, namespace and thin device may remain before
it; the hosts let go first, host0's controllers of the suite's host NQN
disconnected and host1's controllers detached and its discovery stopped, as a
subsystem removed under a live controller leaves it retrying; the pool's
delete latches, the drain's end showing only as `NOT_FOUND`
(`dnv-worker.md`, The sp drain); every disk node then has its free extents
equal its total, its agent's disk counts equal its record and its store's
free clusters its data clusters, and every store of the cluster on each
disk-node `dnv_tgt` reads every cluster free (`bdev_lvol_get_lvstores`); the
worker's log of the case holds no disagreement between a disk node's own free
count and its record (`dnv-worker.md` RW13); by the RPC listings, each
disk-node `dnv_tgt` holds its agents' disks and stores alone, no side lvol and
no leg subsystem, each controller-node `dnv_tgt` nothing of the cluster and
host1 no controller or bdev; host0 holds no controller of the suite's host
NQNs; no process of the suite runs but the nodes', host1's and the control
plane's; and the space guard holds — each image file's allocation, the run's
allocation within the case's run cap (E2E5), and the lane's free space at
the suite's floor, which preflight holds an extent a disk node higher.

**The lane-limited stages.** What one lane machine cannot run as a
deployment would, and the form each takes instead:

* The loss of a machine is the kill of the role's whole process group at
  once, its `dnv_tgt` and every agent of it, and its start again: in copy,
  the destination's machine killed in the middle of a migration's copy and
  the moved leg's machine killed under writes, once back within seconds and
  once kept away past the controller-loss give-up; in react, the primary's node
  killed twice, the second time under writes to new clusters with fsync; in
  reboot, the reset of the primary's node. A kill loses nothing the lane's
  kernel already took: the image files keep every write that reached them,
  and the page cache, the kernel, the network and a drive's own cache
  survive it, so a power loss is not shown (Known limits). The new instance
  of the restarted `dnv_tgt` is what the agent reads as a data-plane restart.
* react's writes to new clusters with fsync meet the kill with no delay put
  on what the primary sends to the metadata legs: there is no `tc` on the
  shared loopback, and a delay bdev must stand under a side before its first
  export, which a side of setup's pool cannot arrange.
* The many-pools case runs up to `LANE_POOL_CNT_MAX` pools, since six polling
  reactors share the lane's cores with the build host; its first cut drops
  what reaches the cut node's address and what it sends from it, its leg
  connections among them, so its mirrors lose their lease with no word from
  the disk nodes, as on a machine that loses its network. host1, an SPDK
  host, does not end its own connections to the cut node, so the suite resets
  them with `ss -K`, the established ones after host1's keep-alive timeout
  and the connects still backing off once the drops end; a deployment's SPDK
  host would wait on those paths.
* The long run lasts one to a few hours, and its slow faults take no `tc`:
  the agent's delays and CPU cap are stop and continue cycles of its process,
  and the loss and the rate limit are rules of the suite's table.
* The slice ceiling runs with mirrors of one leg: 32 slices of two-leg
  mirrors put more leg controllers on one primary than the lane's memory and
  cores hold.
* host1's view of the cdc's discovery log in the cutoff case is a discovery
  service of its own while it holds no path of setup's subsystem, and a
  one-shot discover of the lane's kernel under host1's host NQN while it
  does, as the target refuses a second controller of one host on a listener;
  host1's fence writer in the cutoff case writes on a subsystem of the case's
  own, for the same reason.

**What a pass means.** Exit status zero and PASS mean that every assertion of
every case held in a run that stops at its first failure, and that the run
left the lane clean: every `dnv_tgt` stopped cleanly, no process of the suite
left, no kernel controller of its host NQNs, no table and the hugepage pool
given back. Data is checked against a pattern and seeds the system never
sees, removals by the nodes' own RPC listings and `NOT_FOUND`, reactions by
the records they write, the agents' acts by their own records of their calls.
A skipped check — a step that needs a second leg in a run of one-leg mirrors,
react's double fault in a run of mirrors of three legs or more, setup's
disk-node look at the sides on the product build or after a build whose
reactions changed its legs — is a logged line, not a proof, and so is
every reading the cases log or count without asserting it, among them every
pause, the longer group cuts, the many-pools case's longest writes and the
long run's CPU cap's failed writes, the holes a clone leaves unallocated, and
the destination machine of a migration on as many machines as a group has
legs (E2E4).

## Preflight

The suite's machine's checks run first, before the lane is held, as no build
runs while the lane is held: its tools, the binaries, built static for the
lane, the test and the product builds of `dnv-agent` among them, whose build
versions it prints, the tree's constants (E2E12), the thresholds' floor, the
ending's status check proven on its samples, and a pinned etcd release. Then
the lane is taken (`layout.md`, Directory tree, The lane mode): the data
plane's stage deployed, the lane's lock, the sweep of what an earlier run of
the suite left (E2E6), the run folder and the hugepage pool, at least what
every `dnv_tgt` of the run takes. Then the lane's own checks: the tools the
roles use, every role's ports free on its address, the free space of the
lane's file system under the run folder, the kernel's NVMe/TCP host (its
module loaded and the fabrics device present; native multipath is not read),
and, when the cutoff case is in the run, nvme-stas installed, both of its
daemons present with the tools host0's own nvme-stas needs, and neither of the
lane's own nvme-stas units running or starting, a running one stopped for the
run (E2E10; its version is not read), and the crash scan's proof on its
planted samples (E2E13). A preflight failure dies naming the fix; a
cleanup-only run does none of it.

The node check (`dnagent.md` CM5) runs later, as a stage of the first setup,
once every node's `dnv_tgt` and agents started and before the pool create:
`dnv-agent check dn` against each disk-node machine's `dnv_tgt` with its first
agent's image file, and `dnv-agent check cn` against each controller node's
with its role's address as the leg source address its agent runs with,
each with a settings folder that holds what its `dnv_tgt` runs with. A check
that does not exit zero, or a report with a failed row, fails the run with the
report's failures, but for two rows the lane cannot hold by its nature, which
are logged: the hugepages, as the pool is the lane's one, raised for every
`dnv_tgt` of the run together, and the transport caps, which a role's settings
folder cannot judge against the controller nodes' configs. Both rows are
held by the node check's own run of the runner, which checks each role's
`dnv_tgt` with the install kit's files as a machine of both roles holds
them (`dnagent.md`, Integration test plan, The node check on the lane).
Each warning is logged. A controller node's row `leg source address` is
judged on its own: the report holds it once and it is ok, its detail
logged; a missing row, which
means the check ran with no leg source address, a warning, which means the
bind was not read, or a second row fails the run. It runs once a run, not
before each case, since nothing between the cases changes the lane's kernel
or tools.

## Cleanup, and why the order is what it is

The cleanup between cases (E2E6) rests on one principle, a holder goes before
what it holds. The hosts go first, as they hold the controllers: host0 stops
its writers, so that nothing writes into a device while its paths go, stops
its nvme-stas and puts the autoconnect rule override back, and disconnects the
suite's controllers by its host NQN alone, never every controller; host1
detaches its controllers and stops its discovery. A subsystem removed under a
live controller leaves the host retrying. Then every node, controller nodes
first, as their stacks sit on the disk nodes' sides: its agents stopped, then
its `dnv_tgt`, its exit status and its log's sanitizer and assert lines
checked, then its launcher; its logs kept under the case's folder of the run
folder, where the crash scan no longer reads them and the release still
fetches them; its folder emptied, image files and stores with it, as the next
case's disks must carry no store (E2E11). Then the control plane, its logs
kept, its folder emptied, so that the next case's etcd is empty. Then the
suite's table, which holds the case's packet faults. Last a check that no
process of the suite is left. Every step reports what it could not do, and the
start gate stops the run on it.

At the run's end the exit path's own steps come before the lane mode's
teardown, in the same order: host0's writers stopped, its nvme-stas
stopped, the autoconnect rule override and the autoconnector put back,
host1's controllers detached, the table deleted; the prior states of the
autoconnector and of the override live outside the run folder, so that a
cleanup-only run after a killed run still finds and puts them back. A failing run's evidence is its diagnostics, taken first,
and its logs, fetched into the suite's folder of `integtest/bin/`; the lane
itself is torn down and checked clean whether the run passed or failed.

## Diagnostics on failure

A run that fails dumps while every process still runs, before anything is
torn down, in this order: the suite's processes on the lane, host0's kernel
controllers of the suite and the suite's nftables table; then each role's
dump, the control-plane role's, each controller node's, each disk-node
machine's and host0's — a node's `dnv_tgt` RPC listings (on a controller
node its mirrors, gates, concats and stripes too), its processes, its free
space and its logs' tails, and host0's controllers, paths, ANA states,
nvme-stas state and its writers' records; host1's listing, controllers and
log tail; for each disk node a case names, its inspect and its agent's log
tail. Once setup has made the cluster, it reads the control plane through
dnvctl: the status read in JSON (`architecture.md`, Clusters,
GetClusterStatus), which names what is wrong across the cluster, the pool,
the inspect of each of its cntlrs and the pool's inspect. Then come the last
ANA reading the probes took and, last, every crash line the logs of E2E13
hold, so that a crash that failed a case through another check is named.
Every read is bounded and none dies, as a read hangs exactly when something
is wrong. The context names the stage, its trace id and the case; the
failure line ends with the filter that pulls the stage's records.

## Known limits

* **A multi-case run pays a full rebuild per case** (E2E11).
* **One machine plays every role.** Several machines, a real network between
  them, a power cut, a machine's reboot and a host of another kernel series
  are not run; a kill of a role's processes stands in for a machine's loss
  (The cases, The lane-limited stages). A kill keeps what the lane's kernel
  took: a drive that loses what its own volatile cache held is not exercised,
  and the product requires drives without one.
* **The control plane's dials carry no address of their role.** The
  control plane's dials and host1's discovery come from the loopback's own
  address, so a cut between the control plane and one node is a cut of that
  node's gRPC listener. A controller node's leg and clone-source
  connections, and host0's and host1's attached connections, carry their
  role's address.
* **A disk-node machine is shared.** One `dnv_tgt` serves every dn agent of a
  machine, so a machine's kill takes a leg of every group that has a leg
  there, and on as many machines as a group has legs a migration's
  destination or a repair's fresh leg shares a machine with one of the
  group's legs unless the step steers the pick (E2E4).
* **The lane's one kernel and one clock.** host0 is the build host's kernel
  too, so its kernel-log witness would count a failed IO of another device
  of the build host after its marker, which the lane's lock makes unlikely,
  not impossible; the witness leaves out a readahead's failure (REQ_RAHEAD
  in the line's flags), which the block layer issues fail-fast and no reader
  sees, as a path that turns inaccessible under a cut or a failover fails
  the readahead in flight on it; every time the cases read is the lane's one
  clock, so a pause is measured on the clock of the processes it measures.
* **The lane's cores.** The controller nodes', the disk-node machines' and
  host1's reactors each busy-poll a core of the lane's eight, which the build
  host, the agents, the control plane, host0 and the tools share with what
  is left; a run's times are those of that machine, and the ceiling's run,
  with many dn agents and leg subsystems on each disk-node `dnv_tgt`, is its
  heaviest load.
* **Not run on the lane.** The slice ceiling with mirrors of two or more
  legs; more pools per controller node than `LANE_POOL_CNT_MAX`; a long run
  past a few hours; `pcie` disks, as the lane has no NVMe drive and no IOMMU;
  an upgrade of a running cluster from one build of the programs and of
  `dnv_tgt` to another (`architecture.md`, Upgrade in lockstep).
* **The soak case is no run of the runner.** The runner's configuration
  holds the many-pools, three-leg, reboot and upgrade cases as runs of
  their own at one slice (`layout.md`, Directory tree, The runner); the
  soak case (The cases) runs only when a person names it with `--only`,
  since it lasts hours. Not run.
