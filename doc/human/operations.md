# Operations

This document holds the procedures an operator follows by hand. The words
are those of the [core glossary](core_glossary.md). [The scope
page](scope.md) says what dnv promises, which data loss it accepts and
which limits each procedure works around. The first procedure is how to
read what is wrong across a cluster. It is the place to start. Then comes
the forced-start guide: how to bring back a group whose mirror does not
start. [Read a failover](#read-a-failover) says how to follow the move of
a pool's primary role from one cntlr to another.

A procedure has these parts, each where it applies. It gives the symptom,
or when to use the procedure, and how to confirm it. It says what dnv does
alone and how long it waits. Then come the safe steps and the steps that
can lose data. Last, it says when to stop and ask for help. Each procedure
ends with the test that checked it, or says that no test ran it.

The tests are these. The **lab** is the suite of the data plane's own
folder `dataplane/`. It runs the agents and `dnv_tgt` on one test machine
under a scripted worker. Its **consistency campaign** faults the same
stack under load, and checks that no write a host saw complete is lost.
The **end-to-end suite** (`integtest/e2e_test.sh`) runs every program of
dnv on the test machine, nodes as processes. It drives dnv through
`dnvctl` as an operator does. The **smokes** are those of the two agent
roles (`integtest/dn_smoke.sh`, `integtest/cn_smoke.sh`). The other suites
of `integtest/` are each named where they count. There are unit tests
too. One test machine stands in for every machine. So what needs several
machines, a real network, a power cut or a reboot is not run.

A few words come back in every section:

- `dnv_tgt` is the program that serves a node's data plane: the storage
  stack and the NVMe/TCP target and initiator. It is built on SPDK, which
  runs in user space and polls its cores. A machine runs one `dnv_tgt` for
  each role it has: the disk node role and the controller node role. The
  agents of a role drive its `dnv_tgt` through a local socket. An agent
  restart leaves `dnv_tgt` serving. A `dnv_tgt` restart takes the role's
  whole data plane on that machine down.
- A group's **mirror** is dnv's RAID1 of the group's legs, which the
  pool's primary runs. A write completes once every healthy leg holds it.
  At the start of each leg the mirror keeps its **superblock**: which legs
  are healthy, and the term and a generation count that say how new that
  record is.
- A slice's **store** is the space manager on the primary. It holds the
  slice's volumes as thin volumes: it gives a volume a cluster of space
  the first time the volume writes there, and zeroes that cluster first.
  Its metadata lives in the slice's metadata group, and its data in the
  slice's data groups.
- The pool's **term** is a number that grows each time the pool gets a
  primary: at a failover, at a handover, and when the same cntlr is made
  primary again. A disk node's **fence** admits to the pool's legs only
  the primary of the newest term it was given. The **lease** is how long a
  primary's mirrors keep serving with no answer from a leg. A primary cut
  off from its legs stops serving within one lease. A new primary waits
  one lease and a margin before it serves, unless the old one handed over
  in order.

The commands are `dnvctl` commands. Each one needs `--gateway-address`,
`--cluster` and `--sp`, which are left out below. A command that changes
a pool can also take `--rev`, a **revision token**. The token is the
pool's revision as you last read it, which `dnvctl sp get` prints as
`sp_rev.revision`. `dnvctl dn delete` and `dnvctl dn set-disabled` take
the disk node's revision instead: `dn_rev.revision` of `dnvctl dn get
--addr <addr>`. `dnvctl cn delete` and `dnvctl cn set-disabled` take the
controller node's: `cn_rev.revision` of `dnvctl cn get --addr <addr>`.

With `--rev`, the gateway refuses the change when the revision moved since
you read it. It answers the error code ABORTED and the message `stale
revision`, and it changes nothing. Then read the state again, check that
the change is still right, and send it again with the new revision.
Without `--rev`, the gateway checks nothing. Your change can then undo a
change that another operator, or the worker, made after your read. That
can also lose data. A delete by name can delete a volume that another
operator deleted and made again under that name after your read, with its
blocks. And `dnvctl ns set-dev` can give the hosts a volume they never
wrote. Most writes move the revision, the worker's own steps among them,
so read it again before each write. `dnvctl` refuses `--rev` on a command
that takes none, such as a read.

Type an id as `dnvctl` prints it, in decimal. An id copied from an object
name or an NQN is in hex: type `0x` in front of it. `dnvctl` refuses a
number with zeros in front and no `0x`, such as `017` or
`0000000000000011`, and an id typed with an empty value. A command that
ends with exit status 3 was done by the gateway, and any change it asked
for was made, but its output was lost. Read the state again before you run
the command again.

`dnvctl cluster get-status` lists what is wrong across the cluster
([Read what is wrong](#read-what-is-wrong)). `dnvctl sp get` also lists
the pool's cntlrs under `cntlr_list`. The one whose `primary` is true is
the pool's primary, and its `primary_revision` is the pool's term. That
list shows no ids. Its entries come in the order of the ids in
`sp_conf.cntlr_id_list`, so a cntlr's id stands at the same place in that
list. `dnvctl cntlr inspect --id <cntlr id>` shows a cntlr's rows, and
`<primary cntlr id>` below is the primary's id.

The sections, by subject:

- Where to start:
  - [Read what is wrong](#read-what-is-wrong)
  - [Read a failover](#read-a-failover)
- The forced-start guide, which brings back a group whose mirror does not
  start:
  - [The forced-start guide](#the-forced-start-guide)
    - [Words of this guide](#words-of-this-guide)
    - [Reading a group](#reading-a-group)
    - [A group whose legs all failed](#a-group-whose-legs-all-failed)
    - [Before every forced start](#before-every-forced-start)
    - [Which legs to start from](#which-legs-to-start-from)
    - [A group whose leg that kept the data died during a
      copy](#a-group-whose-leg-that-kept-the-data-died-during-a-copy)
    - [A forced start that does not act](#a-forced-start-that-does-not-act)
    - [A group that waits for a leg of its last forced
      start](#a-group-that-waits-for-a-leg-of-its-last-forced-start)
    - [A leg the lineage rule holds](#a-leg-the-lineage-rule-holds)
    - [Taking the group's repairs over](#taking-the-groups-repairs-over)
- Nodes:
  - [Prepare a node](#prepare-a-node)
  - [Check a node before it joins](#check-a-node-before-it-joins)
  - [Choose a node's location](#choose-a-nodes-location)
  - [The cluster's capacity](#the-clusters-capacity)
  - [Read a node's state](#read-a-nodes-state)
  - [Stop, start or upgrade a machine's
    dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt)
  - [A dnv_tgt restart](#a-dnv_tgt-restart)
  - [A planned restart of an agent](#a-planned-restart-of-an-agent)
  - [Disable a node](#disable-a-node)
  - [Leftovers on a node](#leftovers-on-a-node)
  - [A fence record that cannot be
    read](#a-fence-record-that-cannot-be-read)
  - [Remove a node](#remove-a-node)
  - [Reuse a disk from an old node](#reuse-a-disk-from-an-old-node)
  - [A disk leaves dnv](#a-disk-leaves-dnv)
  - [Replace a dead disk node](#replace-a-dead-disk-node)
  - [Replace a dead controller node](#replace-a-dead-controller-node)
  - [Gather a node's state for a bug
    report](#gather-a-nodes-state-for-a-bug-report)
- The networks:
  - [The networks](#the-networks)
- Pools:
  - [A pool's space](#a-pools-space)
  - [A store that does not load](#a-store-that-does-not-load)
    - [A slice's store](#a-slices-store)
    - [A disk node's store](#a-disk-nodes-store)
  - [Change a pool's level](#change-a-pools-level)
  - [A slow leg](#a-slow-leg)
  - [Move a leg to another disk node](#move-a-leg-to-another-disk-node)
    - [A migration that does not become
      whole](#a-migration-that-does-not-become-whole)
  - [Repair a leg by hand](#repair-a-leg-by-hand)
  - [A copy's speed](#a-copys-speed)
  - [The scrub](#the-scrub)
  - [Replace a cntlr by hand](#replace-a-cntlr-by-hand)
  - [Change a pool's cntlid slots](#change-a-pools-cntlid-slots)
  - [Stripes and discards](#stripes-and-discards)
  - [One pool for each volume](#one-pool-for-each-volume)
- Volumes:
  - [Change a volume's hosts](#change-a-volumes-hosts)
  - [Snapshots](#snapshots)
  - [Park a namespace](#park-a-namespace)
  - [Move a volume to another pool](#move-a-volume-to-another-pool)
    - [Read a volume's written blocks](#read-a-volumes-written-blocks)
  - [Clone from another cluster](#clone-from-another-cluster)
  - [A new volume refused for an lvol that holds
    data](#a-new-volume-refused-for-an-lvol-that-holds-data)
- The control plane:
  - [Set up the control plane](#set-up-the-control-plane)
  - [Back up etcd](#back-up-etcd)
  - [Restore etcd from a backup](#restore-etcd-from-a-backup)
    - [Restore one record from a backup](#restore-one-record-from-a-backup)
  - [etcd refuses writes: its store is
    full](#etcd-refuses-writes-its-store-is-full)
  - [Upgrade dnv](#upgrade-dnv)
  - [While the control plane is down](#while-the-control-plane-is-down)
  - [Give hosts the cdc addresses](#give-hosts-the-cdc-addresses)
  - [The logs](#the-logs)
    - [Read the logs](#read-the-logs)
- Kubernetes:
  - [A Kubernetes volume the node plugin will not
    format](#a-kubernetes-volume-the-node-plugin-will-not-format)
    - [The read failed](#the-read-failed)
    - [Data at the start](#data-at-the-start)
    - [Not made by the driver](#not-made-by-the-driver)
  - [A Kubernetes node plugin that does not
    start](#a-kubernetes-node-plugin-that-does-not-start)
  - [Change the cdc addresses of the Kubernetes
    driver](#change-the-cdc-addresses-of-the-kubernetes-driver)
  - [A Kubernetes machine is lost](#a-kubernetes-machine-is-lost)
  - [A one-cntlr Kubernetes volume after a cntlr
    replacement](#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement)
  - [A Kubernetes mount that lost its last
    path](#a-kubernetes-mount-that-lost-its-last-path)
  - [A Kubernetes volume held on a
    node](#a-kubernetes-volume-held-on-a-node)
- Hosts:
  - [Restart nvme-stas](#restart-nvme-stas)
  - [A host that keeps a withdrawn
    path](#a-host-that-keeps-a-withdrawn-path)
  - [A fault only a host sees](#a-fault-only-a-host-sees)

## Read what is wrong

Words: the **status read** is `dnvctl cluster get-status`. It is one read
of the gateway that lists what is wrong in a cluster, a page of storage
pools at a time. It reads etcd and the latest report of each pool's
primary, and it changes nothing. A **page token** is the text the read
prints after `--page-token` when pools are left to read. The next run with
it reads the next page. A **repair** is the record of one replacement of a
bad leg of a group with a new leg on another disk node. The worker makes
one for each leg repair, and an operator can make one with `dnvctl repair
create`. A **forced-start mark** is the operator's mark on a group. It
tells the primary to start the group's mirror from the legs it names
([the forced-start guide](#the-forced-start-guide)).

When to use: first, whenever something seems wrong. A volume is slow or
stops, a host loses a path, a write fails, or a command is refused for a
reason you do not see. Then follow the line that names the problem to the
procedure for it.

How to read it:

1. Run `dnvctl cluster get-status`. Each line is one thing that is wrong.
   It shows the pool, the object, the STATUS column, the age and a text.
   The pool is "-" for a line about the workers or the nodes, which only
   the first page has. The object is named with its id:
   `cntlr 3 (primary, cn ...)`,
   `leg 17 (group 5, slice 2; side 18 on dn ...)`,
   `repair r1 (group 5, slice 2)`. The age is how long it has been so,
   and "-" where nothing records the time.
2. When the last line is `next page: --page-token <token>`, run the read
   again with `--page-token <token>`, until that line does not come. A
   page that meets a node that does not answer can end early; its token
   still leads on.
3. `nothing is wrong in the N pools read` on every page means the read
   found nothing wrong. A healthy cluster at rest lists nothing. A change
   in flight lists itself while it runs. A pool just made, or a cntlr just
   made its pool's primary, is listed until its agent reports on it
   (`report/unknown`). A primary just disabled is listed until the role
   moves. So are an open repair, and a migration that waits for its
   finish. A pool or a clone being deleted is listed until its removal in
   the background ends. A new standby lists nothing.
4. `--json` prints the same page as one JSON document, with each object's
   ids as fields, for a script.

The first word of the STATUS column says what kind of line it is. The
status and the reason of the row it shows follow where the line has them,
as in `row/error/store_load_failed`:

- `lost-record`: one of three things. A record the pool or a node needs is
  gone from etcd. Or the record that maps the pool's id to its name names
  another pool. Or a node's record does not read. On a pool's line the
  object is the record's key. A line about a node's own records has "-" as
  its pool. Its object is `dn <address>` or `cn <address>`, and its text
  names the node's revision key when that key is gone.
- `report/unknown`: the read could not get the pool's state. The cause is
  one of these. The pool's records do not read. The pool has no primary.
  The primary's agent does not answer, holds nothing of the cntlr or is
  starting. The primary's report is too old: either no worker asks the
  primary for a read, or the agent's read does not end. In that second
  case a `health` line of the cntlr shows too. Or the primary's report is
  behind the pool's latest change while its health epoch is set. Then
  either the change is still on its way to the primary, or its node
  refuses it, as when it cannot save what the worker sends. The read
  cannot tell which, and the worker's log names it.
- `pool`: the pool as a whole. The pool is being deleted. Or its level is
  below read-write; from `NO_STORE` down, the line adds that the worker
  runs no reaction for the pool. Or its primary is disabled; the line says
  when no failover follows. Or the pool has a stored setting the worker
  refuses, which stops the worker's work on the pool.
- `space`: one of two things. A slice's store has no free cluster left. A
  write that needs a new cluster then waits for a grow, for the pool's
  gate hold at most, and only while the slice can still grow. When the
  hold ends first, or the slice cannot grow any more, the write fails with
  the NVMe status Capacity Exceeded. Writes to clusters the volumes
  already hold go on once the wait ends. Or the store's metadata pages in
  use have reached 80 percent of its total. Then the volumes and snapshots
  the slice can still hold run short, since a store's metadata does not
  grow ([A pool's space](#a-pools-space)).
- `grow`: auto-grow cannot add a data group to a slice that is filling up.
  The text says why: the slice holds its pool's most data groups; or a
  controller node's budget, the space it may still serve, is short; or no
  disk node has room. A grow that waits is this kind too, whatever the
  slice's use. Its new group has waited longer than the pool's side
  threshold for its disk node to make its side. The text names the group
  and `dnvctl sp withdraw-grow`.
- `row`, as in `row/error`: a row of the primary's report reads error. The
  text is the row's text. The reason tells the common cases apart:
  - `row/error/store_load_failed`: a slice's store that does not load
    ([A store that does not load](#a-store-that-does-not-load));
  - `row/error/volume_lost`: a volume whose space in a slice's store is
    gone;
  - `row/error/volume_not_adopted`: a new volume the primary does not take
    ([A new volume refused for an lvol that holds
    data](#a-new-volume-refused-for-an-lvol-that-holds-data));
  - `row/error/data_plane_restarted`: a primary whose node's `dnv_tgt`
    restarted ([A dnv_tgt restart](#a-dnv_tgt-restart)).

  A subsystem's row, or a transfer's subsystem row, that reads pending
  shows as `row/pending`. It has one of two causes on that controller
  node. Either a host taken off the list still has controllers there,
  which the agent watches for two minutes at most. Or the removal of a
  host waits until no namespace of the subsystem holds IO there. The hosts
  still on the list are served as usual meanwhile ([Change a volume's
  hosts](#change-a-volumes-hosts)). A row that waits for something on its
  controller node is taken up again by itself. Once what it waits for
  clears, the node's agent sees it at its next check read. The agent then
  asks the worker for the pass that goes on, with no change of the pool.
  While a host's removal waits for the IO, no pass is asked for. With the
  reason `shared_nqn`, the line says that a cntlr of another pool on this
  controller node names the same subsystem. Two pools hold a subsystem of
  one name, and both have a cntlr on that node. No cntlr of the node
  changes the subsystem until one of them moves ([Move a volume to another
  pool](#move-a-volume-to-another-pool)).
- `health`: the worker has set a health epoch on a node, a cntlr, a leg
  or a side; the age is how long ago. For a new primary that has not
  served its term within the cntlr threshold, the epoch is the time it was
  made primary. So the age counts from its promotion and reads at least
  that threshold. A leg with anything wrong has one line, whose text holds
  all of it: its row in the primary's report, its health epoch, its
  side's, and its place in the mirror. Its kind is `row` when the leg's
  row reads error. Else it is `health` when a health epoch is set on the
  leg or on its side. It is `group` when only its place in the mirror is
  wrong.
- `standby`: an enabled standby whose agent reaches the listener of no leg
  of a group, or reaches fewer legs than another standby. The failover
  passes it over while another standby is left. The text names the group
  or the counts. Check the network between that controller node and the
  disk nodes that hold the group's legs. `dnvctl cntlr inspect` lists the
  legs it does not reach, and `dnvctl group inspect` shows where they are.
  The line goes once the agent reaches them again.
- `group`: one of these:
  - the group's mirror runs but is not whole; the text names the legs it
    holds healthy;
  - a leg the mirror holds out or failing, with the reason the mirror
    failed it, such as `LEG_FAIL_REASON_DEADLINE` for a leg that did not
    answer within the pool's leg deadline;
  - a leg the lineage rule holds, `group/pending/lineage_held` ([A leg the
    lineage rule holds](#a-leg-the-lineage-rule-holds));
  - a start that waits for a leg of the group's last forced start,
    `group/pending/below_forced_term` ([A group that waits for a leg of
    its last forced
    start](#a-group-that-waits-for-a-leg-of-its-last-forced-start));
  - a fill of a leg that stopped at a region the group's last healthy leg
    could not read ([Repair a leg by hand](#repair-a-leg-by-hand), and
    case 5 of [A migration that does not become
    whole](#a-migration-that-does-not-become-whole));
  - a scrub of the group that found regions where its legs differ;
  - the operator in charge of the group's repairs;
  - a forced-start mark that stands.
- `repair`, `migration`, `clone`: one that waits. The text says for what.
  For a repair it also says who acts next: the primary, the worker at its
  next pass, or the operator with `dnvctl repair cancel` or `dnvctl repair
  finish`. The operator acts for the operator's own repairs. The operator
  also acts for the worker's repairs in a pool at a level that stops the
  worker's reactions, or with a setting the worker refuses. A
  `lost-record` line for the pool's revision key is the case where no one
  can act. That key is the etcd record that holds the pool's revision. The
  worker and the gateway both read that record before they act on the
  pool. So no step another line of the pool names can run until the record
  is back: neither the worker's nor yours, such as `dnvctl repair cancel`,
  `dnvctl repair finish` or `dnvctl migr finish`. The record's own line
  says so.
- `worker`: one of two things. No worker of a role (dn, cn or sp) has its
  record in etcd; a running worker writes that record again every few
  seconds. Or one worker has not written its record for twice the default
  time between two writes, by the gateway's clock. This second case is
  only a hint: the gateway does not know a worker's own time between
  writes.
- `more`: the pool has more lines than the read shows for one pool; read
  them with `dnvctl sp get`, `dnvctl cntlr inspect` and
  `dnvctl group inspect`.

What dnv does alone: the read changes nothing, and dnv does not act on
it. The worker acts on the same facts by itself, each in its own time. A
health epoch on the primary leads to a failover. The failover comes once
the pool's `primary_unhealthy` threshold, 4 seconds at the default, has
passed and two check rounds in a row have read the primary unhealthy
([Read a failover](#read-a-failover)). A health epoch on a standby leads
to a cntlr replacement once the pool's `cntlr_unhealthy`, 600 seconds, has
passed. A health epoch on a leg of a group of two or three legs leads to
leg repair. The repair comes once the pool's `leg_unhealthy`, 1200
seconds, has passed, or once its side has also been unhealthy for the
pool's `side_unhealthy`, 600 seconds. A leg the mirror failed comes back
by itself once its disk node answers again: the primary adds it back, and
the mirror copies onto it the regions it missed. A store that fills up
gets a new data group from auto-grow when a disk node and the controller
nodes have room. A grow refused for room waits until a node has room. A
grow refused at the most data groups of a slice stays refused. A store
whose records are not valid (`row/error/store_load_failed`) and a lost or
refused volume bring no failover, since every primary of the pool would
meet the same store on the same legs. A store row in error with no reason
is the primary's own and can move the role. A load that is busy, or that
did not end in its time, gives such a row ([A store that does not
load](#a-store-that-does-not-load)). A lost record, a `worker` line and a
`report/unknown` line get no reaction.

Safe steps: the read itself, any number of times. For a node named in
`report/unknown` or `health` lines, run `dnvctl cn inspect --addr` or
`dnvctl dn inspect --addr` on it, and look at the node, its agent and its
`dnv_tgt` ([Read a node's state](#read-a-nodes-state)). For a `row` line,
`dnvctl cntlr inspect --id <primary cntlr id>` shows the whole report. For
a `group` or a `repair` line, start at [Reading a
group](#reading-a-group).

Steps that can lose data: none in the read. Never remove a name from a
pool's lists to clear a `lost-record` line: the primary then deletes that
volume's data for good.

When to stop: a `lost-record` line, or a `report/unknown` line that does
not go away while the node answers its inspect: ask for help before any
write to that pool.

What the read does not show:

- A standby's or a side's own trouble before the worker sets its health
  epoch. Of the agents' reports, the read lists the rows of each pool's
  primary alone. Of an enabled standby it reads only which legs the
  standby's agent reaches.
- Why the worker does not react. Three cases show only as a `health` line
  whose age grows:
  - a failover of an unhealthy primary with no enabled standby to take the
    role;
  - a leg repair the worker cannot create for want of a disk node with
    room or of another healthy leg;
  - a cntlr replacement that finds no controller node.

  The worker's log names the reason in a record `reaction skipped`.
- A leg that is slow but answers within the pool's leg deadline ([A slow
  leg](#a-slow-leg)).
- A subsystem no cdc serves.
- A worker that runs but whose watch has stopped.

[The scope page](scope.md) lists these limits.

Tested: the gateway's unit tests plant each kind of line and check it,
the order of a pool's lines and their cap, a node that hangs, the pages
and a page cut short by a client's deadline. The gateway suite's faults
case plants faults and reads the pages. The faults are a leg whose health
epoch is set and whose row reads error, a store that does not load, a
store with no free cluster, a primary that hangs and a lost revision
record. The dnvctl suite checks the table's shape. Every case of the
end-to-end suite ends with a status read. The read must list nothing of
the case's pool but what the case left on purpose. The suite prints the
table when a case fails.

## The forced-start guide

A group keeps the same data on each of its legs, one to three of them. The
pool's primary runs the group's mirror over them. The mirror starts by
itself whenever every leg its newest superblock calls healthy is back. It
never starts from an older leg alone: a leg that was out while the others
took writes lacks those writes. Sometimes a leg that the newest superblock
calls healthy will never come back: its disk is gone, or its disk node
never answers again. Then the group cannot start, and the pool's volumes
wait.

A forced start is the operator's way back. The operator writes a mark on
the group, the forced-start mark, that names the legs to start from. The
write gives the pool a new term on the same primary. The primary then
starts the mirror from those legs alone, once. Every other leg is left
out: its slot in the mirror is marked out. Once such a leg serves again,
the primary adds it back. The mirror then compares it whole with the
started legs and makes it equal to them. A forced start can lose data:
every write that only the legs left out hold.

### Words of this guide

- A group's **list** names its legs.
- A **repair** replaces a bad leg of a group with a new leg on another
  disk node; a **migration** moves a working leg to another disk node the
  same way. Both are the mirror's replace. The new leg joins the mirror
  and is filled, and the copy runs through the primary. Once the new leg
  is healthy, the old leg leaves. A repair or a migration is **open**
  until it is finished or cancelled; a group has at most one at a time.
  The new leg of an open repair or migration is a **copy target**: it
  holds only what its fill has reached.
- A leg's **superblock** is the mirror's record at the start of the leg.
  It holds the identity of the group's mirror, and the leg's own identity
  in it. It holds the term under which it was written. It holds a
  generation, a count the mirror raises each time it writes a new
  superblock. It holds a table of the mirror's slots, each leg named
  **healthy**, **out** or **removed**. It holds a mark when the mirror was
  stopped in order. After a forced start it also holds the **forced-start
  record**: the term and generation of that start, and which healthy legs
  it left out.
- The **newest superblock** among some legs is the one with the largest
  term, and among those the largest generation. The mirror's **start rule**:
  a start reads the superblocks of the legs it is given, takes the newest,
  and starts only if every leg that superblock calls healthy is among the
  legs given.
- A **left-out leg** is a leg a forced start does not keep healthy: a leg
  of the group not given to it, or a given leg the newest superblock of the
  given legs calls out.
- An **override** of a mark lets the start go on past one kind of
  refusal. There are two kinds, each named by a word:
  - `older-leg`: a leg the start leaves out holds a newer superblock than
    every leg it is given. Or that leg cannot be read, while something the
    primary reads shows it healthy at a time a given leg was out. That
    sign is a given leg's superblock, the group's mirror on the node, the
    cntlr's last report of it, or what its agent saw since it started. So
    the start may lose writes that were complete on the left-out leg. A
    leg that cannot be read with no such sign gets no refusal (rule 6 of
    [Which legs to start from](#which-legs-to-start-from)).
  - `copy-target`: a leg the start is given is a copy target.

  A start passes a refusal only when the mark names its word, so an
  override given for one kind passes no other.
- The **lineage rule** applies after a forced start. A leg's superblock
  may carry a forced-start record that the running mirror does not descend
  from. The primary holds such a leg out of the mirror until a person
  confirms that the leg may be wiped ([A leg the lineage rule
  holds](#a-leg-the-lineage-rule-holds)).
- The **operator-in-charge flag** of a group is the operator's mark that
  keeps the worker's repairs off the group.

### Reading a group

`dnvctl group inspect --grp <group id>` asks the group's primary to read
the superblock of every leg of the group's list and of the copy target of
its open repair or migration. It changes nothing. For each leg it shows:

- `member.available`: the primary holds the leg attached, so its
  superblock could be read; a leg whose disk node is down, or has not
  confirmed the pool's fence, reads false;
- `member.read_error`: why no superblock was read, empty when one was;
  `member.has_superblock`. A leg keeps its superblock in two places.
  `member.read_error` can name one place that could not be read while
  `member.superblock` shows the other. The one not read may hold a newer
  record than the one shown;
- `member.role`: `LEG_ROLE_MEMBER` for a leg of the list,
  `LEG_ROLE_JOINING` for a copy target, with `replaces_leg_id` the leg it
  takes the place of, and `LEG_ROLE_LEAVING` for a copy target whose abort
  is asked for;
- `member.superblock`: `array_uuid`, the mirror's identity; `leg_uuid`;
  `term` and `generation`; `orderly_stop`; `forced`, with `forced_term`
  and `forced_generation`, the forced-start record; and `member_list`, the
  slot table, each slot with its leg's identity and its state;
- `addr_port`, the leg's disk node; `leg_err_epoch` and `side_err_epoch`,
  the health epochs of the leg and of its side; and `row`, the primary's
  row for the leg.

It also shows `mirror`, the group's mirror on the primary when one is
there. It gives the mirror's `state`, `term`, `generation`, `clean_start`,
`forced`, its lease and its resync. `clean_start` is true when the legs
were last stopped in order. It gives each slot with its leg and its state
and, for a leg the mirror failed, the reason. `applied_revision` below
`sp_revision` says that a newer request is still on its way to the
primary.

The dry run is a forced start that only says what it would do:
`dnvctl group inspect --grp <group id> --leg <leg id>`. Add
`--extra-legs <leg id>,<leg id>` for the further legs the start is given
beside `--leg`. Under `dry_run` it shows:

- `refusal`: why the start would not run at all, empty when it would. A
  refusal no override passes stands here, such as:
  - a mirror of the group that runs on the primary;
  - the mirror's own refusal of the start: a leg it cannot read, two legs
    whose superblocks have the same term and generation but differ, or a
    term below the legs';
  - a leg the mark may not name;
  - a pool level at which no mirror is built;
  - another cntlr of the pool that still reports a mirror of the group;
  - a mark of another group that the start would move to its term and
    that is refused itself.
- `refusal_list`: each refusal an override passes that the start meets.
  Each entry has its kind, its text, and `overridden`, whether the request
  passes it. The kinds are `FORCED_START_OVERRIDE_OLDER_LEG`, the word
  `older-leg`, and `FORCED_START_OVERRIDE_COPY_TARGET`, the word
  `copy-target`.
- `kept_leg_id_list`: the given legs the start would keep healthy, the
  legs it starts from.
- `refused_leg_list`: each given leg the mirror refuses by name, with the
  mirror's words. Such a leg is one the group's mirror removed, or a leg
  of another mirror. The start leaves it out and goes on without it.
- `left_out_leg_id_list`: the legs of the group the start is not given.
  A given leg that the newest superblock of the given legs calls out stays
  out too, and so does a leg of `refused_leg_list`.
- `carried_grp_id_list`: the other groups of the pool whose forced-start
  marks stand, which the start would move to its own new term ([A forced
  start that does not act](#a-forced-start-that-does-not-act)).

Add `--override` with a comma list of words, such as `--override
older-leg`, to see what a start that passes those refusals would do. The
dry run asks the mirror itself how it would start, from the legs as they
are at the read, and writes nothing. It cannot see what only the start
meets: a leg that something else on the node takes in between, or a write
of the start's own record that fails. It judges the start at the revision
the primary's request holds, plus one. The term the mark's write gives is
at least that. While `applied_revision` is below `sp_revision`, the dry
run may refuse a start that would run.

Tested: the gateway suite reads a group through stand-in agents. The
dnvctl suite checks what the command sends, the dry run's flags included.
The cn agent's unit tests check the primary's read of each leg and each
refusal of the dry run. No suite runs the read or the dry run on real
legs: the end-to-end suite's react case meets the forced start's
refusals through the start itself.

### A group whose legs all failed

Symptom: every leg of a group failed at once or one after the other, as
when their disk nodes died, were cut off, or restarted their `dnv_tgt`.
The group's mirror stops, since its last healthy leg is gone. The pool's
primary loses its lease, so it stops serving, and hosts' IO waits. The
status read shows the legs, the primary's health epoch, and its rows with
the reason `lease_lost`.

Confirm: `dnvctl group inspect --grp <group id>`: no running mirror, and
the legs' superblocks.

What dnv does alone: the mirror never fails its last healthy leg, so the
newest superblock still calls the leg that failed last healthy. At the
levels where the worker reacts, the primary that lost its lease is failed
over after the pool's `primary_unhealthy`. The role goes to a standby or,
with none, to the same cntlr under a new term. The failover can come again
while no primary can start the group. The primary starts the group by
itself once two things hold: the legs the newest superblock calls healthy
serve again, and their disk nodes have confirmed the new term's fence.
That is, once the leg that failed last is back. Then the primary adds the
other legs back. The mirror copies onto each what it missed, or compares
it whole. A leg that does not come back is repaired at its threshold. No
repair is made while the group has no healthy leg.

Safe steps:

1. Read the group. The leg with the newest superblock, and the legs its
   slot table calls healthy, are the ones the group waits for.
2. Bring back the disk nodes of those legs: their machine, their `dnv_tgt`
   and their agents. Do not force a start while one of them can still come
   back.
3. Wait until the status read lists nothing of the group and the mirror
   is whole.

Steps that can lose data: none of these. A forced start from another leg
would lose the writes the leg that failed last holds.

When to stop: a leg the newest superblock calls healthy will never come
back. Then the group needs a forced start: [Which legs to start
from](#which-legs-to-start-from).

Tested: the end-to-end suite's react case takes down both disk nodes of a
group. It checks that no repair is made past the thresholds while
failovers come. It then brings back the disk node that died last, and sees
the group start and the other leg repaired. The case's group cuts take
every disk node of a group's legs off the network for measured times, and
see every group whole again with no failed host write. The lab's
`takeover` and the cn smoke's `takeover` stage check the new primary's
wait for its legs.

### Before every forced start

1. Do this step only while the pool's primary holds the group's legs:
   `dnvctl group inspect` then reads their records. A primary that lost
   the pool's lease has stood down and holds no leg. One such case is a
   group whose last healthy leg died under its running mirror. From
   `NO_STORE` down the worker gives such a primary no new term, and every
   forced start is refused ([scope](scope.md#52-the-forced-start)). So
   leave such a pool at a level where the worker's reactions run until a
   primary of a new term holds the legs. Then step the pool's level to
   `NO_STORE`: `dnvctl sp set-level --level NO_STORE`. At this level the
   primary keeps the subsystems, the namespaces, the legs and the mirrors.
   It takes the slices' stores and the volumes away. Hosts' IO waits on a
   path status until the level steps back. The worker runs no reaction for
   the pool, so no failover, cntlr replacement or repair moves the group
   while you work. Do not step further down: from `NO_MIRROR` down no
   mirror is built, and the gateway refuses the mark.
2. Read the legs' rows and health epochs while the legs are still down.
   `dnvctl sp get` shows the health epochs on the group's legs.
   `dnvctl cluster get-status` shows the legs the mirror failed and why.
   The worker clears a leg's health epoch once the primary reads the leg
   well again, so you cannot read it later.
3. Read the group ([Reading a group](#reading-a-group)).

Tested: the end-to-end suite's react case stops the mirrors in order at
`NO_MIRROR` and lets one leg's disk node die. It then steps to `NO_STORE`,
where the mirror refuses to start without that leg, and forces the start
from the other leg. A step down after a group's last healthy leg died
under its running mirror is not tested.

### Which legs to start from

Symptom: a group's mirror does not run, and its row reads pending: the
primary waits for a leg the newest superblock calls healthy, which will
never come back.

Confirm: `dnvctl group inspect --grp <group id>`.

What dnv does alone: it waits for that leg, for as long as it takes. dnv
never chooses which legs' data to give up.

Choose the legs with these rules:

1. Give the start every leg that serves and that the newest superblock of
   the group calls healthy: they hold the newest data. The start keeps
   healthy only the given legs that the newest superblock among them calls
   healthy, and leaves every other leg out.
2. A leg the newest superblock calls out lacks the writes made since it
   left. Given to the start, it stays out. Given alone, its own superblock
   is the newest of the legs given, so the start takes it. The dry run
   then lists `older-leg` for each leg left out that holds newer data.
   Start from it only when no leg with newer data will ever serve again:
   that is a start from an older copy.
3. Never a copy target while another copy exists. Its regions the fill
   never reached hold whatever its disk held before, possibly another
   pool's bytes, and the mirror reads them with no error. The dry run lists
   it as `copy-target`.
4. Give only legs of one mirror, those whose `array_uuid` is the group's
   as the others show it. Two legs with the same term and generation but
   different superblocks are a fork, which the mirror refuses: give one of
   them, and stop if you cannot tell which.
5. Every leg you give must be attached: its disk node up and its fence
   confirmed. The dry run and the gateway refuse a leg whose superblock
   the primary cannot read. A given leg the group's mirror removed, or a
   leg of another mirror, is left out and shown in `refused_leg_list`. The
   start goes on with the others. A given leg that cannot be read refuses
   the start. A leg with one of its two superblocks unread starts only by
   a forced start that names it alone. That unread superblock may hold a
   newer record than the one `group inspect` shows.
6. A leg you leave out whose superblock cannot be read may hold newer
   writes than every leg you give. The dry run lists it as `older-leg`
   only when something the primary reads shows it healthy while a given
   leg was out. A given leg may have gone out before any superblock of its
   own said so. Such a leg still calls every leg healthy, and after a
   failover or an agent restart the primary keeps no other sign. So bring
   the left-out leg's disk node back, and read its superblock before a
   start that leaves it out. If it will never come back, take it to hold
   the newest writes, as rule 2 says of a leg with a newer superblock.
7. Never the leg a whole migration moved, nor the bad leg of a started
   repair: the gateway refuses both. The migration's finish, and the
   repair's, frees that leg. And a started repair's record cannot tell
   whether its copy has ended and the bad leg left the mirror.

Safe steps:

1. Do the steps "Before every forced start".
2. Run the dry run from the legs you chose, with no `--override`, and read
   `refusal`, every entry of `refusal_list`, and `left_out_leg_id_list`. For
   each listed refusal you choose to go on past (rules 2 and 3), add its
   word to `--override`, run the dry run again with that list, and read
   what it would leave out. Name no word whose refusal the list does not
   hold.
3. Write the mark:
   `dnvctl group force-start --grp <group id> --leg <leg id>`, with
   `--extra-legs` and `--override` as in the last dry run of step 2. The
   gateway runs the dry run itself first. It refuses the mark, with the
   error code FAILED_PRECONDITION, in these cases:
   - the dry run refuses the start;
   - the dry run lists a refusal the mark does not pass;
   - another cntlr of the pool that answers still reports a mirror of the
     group, a part of its old stack, or an older request;
   - a mark of another group of the pool that the write would move is
     refused itself;
   - the pool has no primary, or its primary is disabled.

   A failover, or another write to the pool, between the gateway's read
   and its write refuses the mark with ABORTED. Read the group again, and
   try again after a few seconds. The gateway waits up to 10 seconds for
   the primary's dry run, and then up to 10 seconds more for the pool's
   other cntlrs. So when a controller node of the pool does not answer,
   give both `dnvctl group inspect --leg` and `dnvctl group force-start` a
   `--timeout 30`.
4. The write makes the pool's primary its primary again under a new term.
   `dnvctl sp get` shows the same primary with a new `primary_revision`,
   `settling` true, and the group's `forced_start` with that term as its
   `revision`. The reply lists in `carried_grp_id_list` the other groups
   whose standing marks the write moved to the same term: the primary acts
   on them too. The primary records its attempt, then starts the mirror by
   force from the legs the mark gives. Wait until the status read stops
   listing the mark. The worker clears the mark once the primary reports
   that it force-started the group at that term. The worker also records
   that term on the group as its `forced_term`. `dnvctl group inspect`
   then shows the mirror `forced` true. With more than one leg kept
   healthy, the mirror's resync compares the regions that hold data across
   them, as after every start that does not follow an orderly stop.
5. The primary adds the left-out legs back as they serve. Each is compared
   whole with the started legs and made equal to them. A leg the lineage
   rule holds is listed as `group/pending/lineage_held`: follow [A leg the
   lineage rule holds](#a-leg-the-lineage-rule-holds).
6. Step the level back:
   `dnvctl sp set-level --level READWRITE`, or the level the pool had.
7. Wait until each store row under `cntlr_info.slice_id_to_store` in
   `dnvctl cntlr inspect --id <primary cntlr id>` reads ok. Then write to a
   volume from a host, and have the volumes' users check their data.

Steps that can lose data:

- Every forced start loses what only the left-out legs hold: each is made
  equal to the started legs once it serves again.
- `--override older-leg` starts the group from legs older than a leg it
  leaves out, which held newer writes that hosts saw complete. Use it only
  when that leg will never serve again, or its newer data is known to be
  bad.
- `--override copy-target` starts the group from a partial copy: the
  regions the fill never reached read whatever the disk held there, with no
  error.
- A start from an older copy restores this group alone. The pool's other
  groups keep their newer state. So the pool's volumes can mix old and new
  data, and none of it reads as an error. For a data group, a cluster the
  store rewrote since reads its older bytes. A cluster the store first
  gave out since reads whatever the old legs hold at that place, possibly
  another pool's bytes. For a slice's metadata group, the store comes back
  with its records of that time, over data groups that kept their newer
  writes. Then a cluster given out since reads zeros. A cluster freed and
  given out again since reads what another volume wrote there later. A
  volume or a snapshot made since is lost, and its row reads
  `volume_lost`. Check the volumes from the hosts.

When to stop: in one of three cases. The dry run refuses every choice. Or
the only legs left are of another mirror, are a fork you cannot tell
apart, or hold an older copy you cannot judge. Or a store row reads
`store_load_failed` after step 7 ([A store that does not
load](#a-store-that-does-not-load)). Ask for help.

Tested: the lab's `md_forced_start` and `data_forced_start` cases run it
for a slice's metadata group and for a data group. The start is refused
from a copy target and from a leg behind the newest. Then a forced start
runs from the right legs at a new term. The copy target is filled and the
old leg removed, and the legs are compared byte by byte. The end-to-end
suite's react case meets the forced start's refusals. Then it sees the
start from the leg that held the data at a new term, in the agent's own
call and in the mirror's report. It sees the mark cleared, the level back,
the group whole and the host's data unchanged, with no failover. The
gateway suite checks the mark's refusals, its write and its cancel,
through stand-in agents. The write raises the pool's revision once and
gives the new term.

### A group whose leg that kept the data died during a copy

Symptom: a repair or a migration was filling its copy target, and the leg
that held the data died in the middle of the fill. The mirror has no
healthy leg left and stops. The pool's lease goes and hosts' IO waits.

Confirm: `dnvctl group inspect --grp <group id>` shows the copy target,
`LEG_ROLE_JOINING`, and the leg that died, which the newest superblock
still calls healthy.

What dnv does alone: the mirror never starts from a copy target, nor
without the leg that died: the group waits for that leg. Once its disk
node is back and has confirmed the fence of a new term, the primary starts
the group from it, and the fill of the copy target starts again. At the
levels where the worker reacts, that new term comes from the failover of
the primary that lost its lease.

Safe steps, in this order:

1. Leave the pool's level where the worker's reactions run. The primary
   that lost the lease stands down, and only a reaction gives the pool a
   new term.
2. Bring the disk node of the leg that died back. The group then starts
   from that leg by itself, and the fill of the copy target starts again:
   in most cases nothing more is needed.
3. Only when the group does not start: wait until `dnvctl group inspect`
   reads the legs' records on the primary of the new term. Then step the
   level to `NO_STORE` ([Before every forced
   start](#before-every-forced-start)) and read the group. The leg must be
   available, and its superblock the newest.
4. Start from it: the dry run, then
   `dnvctl group force-start --grp <group id> --leg <leg id>`, as in
   [Which legs to start from](#which-legs-to-start-from), steps 2 to 4. The
   copy target is left out, and the repair or migration fills it again.
5. Continue with steps 5 to 7 of "Which legs to start from". A repair
   whose bad leg's disk node is back ends as the worker or you finish it.

Steps that can lose data: none, while the leg that kept the data comes
back. If it will never come back, two kinds of copies are left. One is the
copy target, which holds only what its fill reached. The other is older
legs the newest superblock calls out, each an older copy. Any start from
them loses data, as "Which legs to start from" says. The bad leg of a
started repair is no choice among them: the gateway refuses a mark that
names it (rule 7 of "Which legs to start from"). And a repair ends only
under a running mirror. So a group whose other legs are all lost during a
started repair starts only from the copy target, with `copy-target`, or
waits.

When to stop: the leg that kept the data will never come back. Ask for
help before you choose between a partial copy and an older one.

Tested: the end-to-end suite's react case runs this double fault. One
leg's disk node dies, and the worker's repair fills a copy target slowly.
The leg that holds the data dies in the middle of the copy. The pool is
taken over and the group waits. A forced start is refused while that leg
cannot be read. Once its disk node is back, the group starts from it by
itself, with the host's data whole. The lab's `data_forced_start` case
forces a start after the same double fault and leaves the copy target
out.

### A forced start that does not act

Symptom: a mark stands on the group, and its mirror does not run forced.
The status read lists a `group` line. The line says that a forced start
from the named legs stands at a term. When the pool's term has moved past
that term, the line also says that the mark does not act. `dnvctl sp get`
shows the mark as the group's `forced_start`.

Confirm: `dnvctl group inspect --grp <group id>` and the primary's agent
log. The log's record of each call to its `dnv_tgt` shows the start with
force and, when the start failed, its error.

What dnv does alone: the primary acts on a mark only at the term the mark
gave the pool, and only once. It records its attempt before it starts. So
a start refused after a write, a crash or a restart never brings a second
attempt at that term. A start the mirror refused before it wrote anything
is tried again at the next pass of that term. The worker clears only a
mark the primary reports it acted on.

Causes and steps:

- A leg the mark gives is not attached: its disk node is down, or has not
  confirmed the fence. The primary waits for it, with no attempt made.
  Bring the leg back.
- The attempt was refused before anything was written. The agent's log
  shows the start's error, its message beginning with `nothing written:`,
  and the group's row names the refusal. The primary tries again at the
  next pass of that term. That helps once what refused it has changed, as
  when a leg comes back. Run the dry run again with the mark's legs and
  words to read why.
- The attempt was refused after a write: the agent's log shows the start's
  error with no such beginning. The mark acts no more at that term. Run
  the dry run again with the mark's legs and words, and read what changed.
  Then write a new mark, which gives a new term and a new attempt, or
  cancel the mark.
- The pool's primary moved since the mark was written. The mark's term is
  then behind the pool's, and the mark does not act at this term; the
  status read says so. The next forced start of any group of this pool
  moves the mark to its own term, where the primary acts on it. Cancel the
  mark if it is not wanted, read the group, and write a new one if the
  group still needs it. A forced start of another group of the pool is
  refused while such a mark would be refused itself, as while its group's
  mirror runs. Cancel the mark first, or wait until the worker has cleared
  it.
- The pool's level is `NO_MIRROR` or below, where no mirror is built.
  Step the level to `NO_STORE`.

To withdraw a mark: `dnvctl group force-start --grp <group id> --cancel`,
at any level. A cancel starts nothing and gives no new term.

Steps that can lose data: a cancel loses nothing. A new mark loses what
"Which legs to start from" says.

When to stop: the mark stays after a cancel, or the attempt is refused
again for a reason the dry run does not show.

Tested: the cn agent's unit tests check one attempt per group and term
once a call may have written, and a refusal that wrote nothing tried
again. They check that the attempt is recorded before the start, a crash
and a restart around it, and the wait for a given leg that is not
attached. The lab's `forced_start_once` case makes the mirror refuse a
forced start before any write, as a leg the mark names cannot be read. It
checks that the start is tried again at every pass of that term, and that
the group's row says so. It then makes the call fail after its write on
real legs. It checks that the start is tried once per group and term,
across syncups and a restart of the agent, and once more for a new mark at
its own term. The gateway's unit tests check the move of other groups'
marks and its refusals. The gateway suite checks the cancel, and that a
cancel of a group with no mark writes nothing. A mark behind a moved
primary is not tested on the lane.

### A group that waits for a leg of its last forced start

Symptom: a group's mirror does not run, and the status read lists it as
`group/pending/below_forced_term`. The line says that the attached legs
are older than the group's last forced start, and gives that start's term.

Confirm: `dnvctl sp get` shows the group's `forced_term`, and `dnvctl group
inspect --grp <group id>` the legs' superblocks: every attached leg's term
is below it.

What dnv does alone: it waits. The group keeps the term of its last forced
start that acted. The primary starts the group only from a leg whose
superblock is of that term or newer. Only the legs that forced start kept
carry such a superblock. A start from the legs it left out would serve the
data the operator gave up then, and overwrite the kept legs when they come
back.

Safe steps: bring back a leg the last forced start kept. The primary then
starts the group from it, and adds the others back.

Steps that can lose data: a new forced start from the legs that are there
([Which legs to start from](#which-legs-to-start-from)). It gives up what
the last forced start saved: every write made since it, which only the
legs it kept hold.

When to stop: no leg the last forced start kept will ever come back, and
you cannot tell what the legs that are there hold. Ask for help.

Tested: the cn agent's unit tests start a group below its forced term,
see the start wait with the reason, and start it once a kept leg is
attached. The worker's unit tests record the term from the primary's
report. The gateway's unit tests check the status line. The end-to-end
suite's react case, step 07, checks two things after the mark's clear:
`dnvctl sp get` shows the group's `forced_term` at the mark's revision,
and the primary's report gives the group that term.

### A leg the lineage rule holds

Words: a forced start writes its forced-start record into every later
superblock of the group's mirror. When the primary adds a leg back and the
mirror refuses it as written by another line of starts, the primary reads
the leg's superblock first. The leg may carry a forced-start record that
no confirmation of the group names. Such a leg may hold the only copy of
writes made under that start. So the primary **holds** it: it neither adds
it back nor wipes it.

Symptom: after a forced start, the status read lists a leg as
`group/pending/lineage_held`, and the group's mirror runs without it, not
whole. Its text names the forced-start record the leg carries, by its term
and generation.

Confirm: `dnvctl cntlr inspect --id <primary cntlr id>` shows the leg in
`cntlr_info.held_leg_list`, with `forced_term` and `forced_generation`;
`dnvctl group inspect --grp <group id>` shows its superblock. The worker
logs `legs held by lineage` once each time the set changes.

What dnv does alone: nothing. The worker never repairs a held leg, and the
group runs a leg short until a person decides.

Safe steps:

1. Compare the held leg's superblock with the running mirror's. If its
   forced-start record is the record of the start you ran, or of one whose
   writes the running mirror holds, the leg holds nothing you need.
2. Confirm its wipe, with the numbers the primary reports:
   `dnvctl group confirm-wipe --grp <group id> --leg <leg id>
   --forced-term <forced_term> --forced-generation <forced_generation>`.
   The gateway refuses a confirmation that does not match the primary's
   report. The primary then removes the leg and adds it back with a wipe,
   and the mirror copies it whole. The worker drops the confirmation once
   the leg fills or is healthy.

Steps that can lose data: the confirmation. What the leg holds is
overwritten by a full copy, so writes that only it held under its own
forced start are lost.

When to stop: the leg's record is of a start you did not run, or you cannot
tell whether the running mirror holds its writes. Ask for help.

Known issue: the rule holds more legs than it needs. After any forced
start, every later refused re-add of a leg of the group waits for a
person. The rule also holds too few legs. A leg of another forced start
may come back after the pool took a newer term in its absence. Such a leg
is taken back by a full compare, with no one asked ([the scope
page](scope.md)).

Tested: the end-to-end suite's react case confirms the wipe of the leg its
forced start left out, and the group ends whole. The gateway suite checks
the confirmation's refusal for a leg the primary does not hold, and its
write. The cn agent's unit tests check the hold and the wipe that follows a
confirmation.

### Taking the group's repairs over

Symptom: you want to run the repairs of a group by hand.

Confirm: `dnvctl sp get` shows the group's flag
(`operator_in_charge`) and its repair.

What dnv does alone: with the operator-in-charge flag set, the worker
creates no repair of the group and asks for no scrub of it. It also takes
back no grow of it whose new group never gets ready. `dnvctl sp
withdraw-grow` of it is refused too until you clear the flag. Failover,
auto-grow and the other reactions go on, and so does the pool's IO. The
worker still drives a repair of its own that exists. A flag left set by
mistake leaves the group with no scrub and no repair for good; the status
read lists it as a `group` line.

Safe steps:

1. Set the flag: `dnvctl group set-operator-in-charge --grp <group id>`.
2. If the worker's repair has not finished, abort it with
   `dnvctl repair abort --name <name>`. Wait until `dnvctl repair get
   --name <name>` shows `REP_STAGE_ABORTED`. Then drop it with
   `dnvctl repair cancel --name <name>`. The primary takes the copy target
   out of the mirror while it fills. A copy target the replace has already
   made healthy stays, and the repair then ends whole: finish it with
   `dnvctl repair finish --name <name>`. At levels where reactions run,
   the worker may cancel its aborted repair itself. Your cancel then
   answers that the repair is gone. An abort is refused while a
   forced-start mark names the copy target.
3. Create your own repair: `dnvctl repair create --name <name> --grp
   <group id> --bad-legs <leg id>`, and follow it as [Repair a leg by
   hand](#repair-a-leg-by-hand) says.
4. Clear the flag with `--operator-in-charge=false` when you are done.

Steps that can lose data: none of these. A finish frees the bad leg's side
only once the primary reports the copy target healthy and the bad leg out
of the mirror.

When to stop: the worker's repair does not reach `REP_STAGE_ABORTED`, and
`dnvctl cntlr inspect --id <primary cntlr id>` shows a refusal you do not
understand under `cntlr_info.rep_id_to_repair_info`.

Tested: the end-to-end suite's react case cuts the free disk nodes off, so
that the worker's repair waits. It sets the flag, then aborts and cancels
the repair. It sees the worker's skipped reactions logged with their
reason. It starts, fills and finishes the operator's repair, clears the
flag, and sees no failover. The gateway suite sets, reads and clears the
flag. That the worker asks for no scrub and takes back no grow under the
flag is checked by its unit tests only.

## A new volume refused for an lvol that holds data

Words: a volume's **lvol** is its thin volume in one slice's store. A
volume has one in each slice, named after the volume's id, `td_id` in
`dnvctl td list`. A volume is **recorded as created** once the primary has
reported its lvol in every slice; `dnvctl td list` shows `created`. Until
then the primary takes an lvol of the volume's name that is already there
in two cases only. In the first, the lvol is what the primary's own create
leaves: an empty thin volume of the volume's size in that slice. In the
second, its controller node made the lvol itself, which its agent notes in
its local files before it reports it.

Symptom: a new volume, `created` false, does not come up. The status read
lists `row/error/volume_not_adopted`. In
`dnvctl cntlr inspect --id <primary cntlr id>`, look at the volume's row
in a slice, under `cntlr_info.td_id_to_volume`, `slice_id_to_lvol`. It
reads error with the reason `RES_REASON_VOLUME_NOT_ADOPTED`. Its text says
why the primary does not take the lvol, such as that it holds clusters,
and that nothing was deleted.

Confirm: two cases give this row, and the steps differ:

1. **After an etcd restore.** The cluster's etcd was restored from a
   backup, and the restore skipped its id step (`dnvctl cluster
   advance-ids`). The new volume then took the id of a volume made after
   the backup. A store still holds that lost volume's lvol, with its data
   ([Restore etcd from a backup](#restore-etcd-from-a-backup)).
2. **In the volume's first moments.** No restore happened. A host wrote to
   the volume through a namespace before it was recorded as created. Then
   another controller node became the pool's primary, or the primary's
   agent lost its local files. The lvol holds the volume's own data, which
   the new primary cannot tell from another volume's. The worker's log
   shows the failover, and `dnvctl sp get` another primary than the one
   that made the volume.

What dnv does alone: the primary builds nothing over the lvol and deletes
nothing of it. Every primary of the pool would read the row the same way,
since the stores live on the pool's legs. So the worker makes no failover
for it. The volume stays not created: a snapshot of it is refused, and its
namespace serves nothing.

Safe steps for case 2: give the primary role back to the controller node
that made the volume. Do this if its cntlr is still a standby of the pool
and its agent kept its local files, which note the lvol as its own.

1. In the worker's log, the record `reaction applied` of the failover
   names the old primary as `old_cntlr_id`. Check with `dnvctl sp get` that this
   cntlr is enabled (`disabled` false) with no health epoch (`err_epoch`
   0).
2. Disable every other standby of the pool, so that the role can go only
   to that cntlr: `dnvctl cntlr set-enabled --id <cntlr id>
   --enabled=false` for each. A standby serves no IO.
3. Disable the current primary the same way. The worker hands the role
   over. The cntlr that made the volume takes the role, and the lvol with
   it: the row reads ok, and `dnvctl td list` shows `created` true soon
   after. [Read a failover](#read-a-failover) says how to follow the
   handover.
4. Enable every cntlr you disabled again: `dnvctl cntlr set-enabled --id
   <cntlr id>`.

Safe steps for case 1: none within dnv keeps the lost volume's data: the
lvol is not served to any host.

Steps that can lose data: deleting the refused volume with
`dnvctl td delete`: the primary then removes the lvol, and with it the
data it holds. That is the way out in case 1, where the data belongs to a
volume the restore lost; create the volume again afterwards, under a new
id. In case 2 it loses the data the host wrote.

When to stop: case 2 when the controller node that made the volume is gone
or its agent's local files were lost: ask for help before you delete
anything.

Tested: the cn agent's unit tests check both outcomes. An lvol of a new
volume's name that holds clusters, or is not of the volume's size, is
refused, and nothing is deleted. An empty one, or one the node's own
record notes, is taken. The lab's `non_destructive_create` case runs it on
a real `dnv_tgt`, after a takeover whose reports never reached the record.
The new primary takes the empty volume. It refuses the one that holds
data, with `RES_REASON_VOLUME_NOT_ADOPTED` and nothing deleted, until the
record says it was created. The end-to-end suite's upgrade case, an opt-in
case, restores etcd with the id step and sees new volumes take new ids.
The move of the role back in case 2 is not tested.

## A planned restart of an agent

Words: when an agent starts, it runs its **startup pass**. The pass checks
the agent's `dnv_tgt`, the one of its role. It then reads the requests the
agent saved in its local files, and reads back what its `dnv_tgt` holds of
them, which it takes as it is. The **start hold** is how long the worker
waits for an agent's startup pass to end. A cluster stores it when it is
created (`dnvctl cluster create --start-hold-seconds`), and `dnvctl
cluster get` shows a stored one as `cluster_conf.start_hold_conf.seconds`.
A cluster that stores none waits 120 seconds, and one that stores 0 does
not wait. The **check interval** is the time between two check rounds of
the worker to one cntlr. `dnvctl cluster get` shows it as
`cluster_conf.health_check_conf.cntlr_interval`. It is 2 seconds at the
default.

When: you restart the agent of one node with the same program, for
example to change a setting of the agent, or after its unit restarted it
on its own. A restart of `dnv_tgt` is another thing: it takes the node's
data plane down ([A dnv_tgt restart](#a-dnv_tgt-restart)). An upgrade is
another too: every Go program stops at once, the workers first ([Upgrade
dnv](#upgrade-dnv)).

What dnv does alone:

- While the agent is stopped, its `dnv_tgt` goes on serving everything it
  built: hosts keep reading and writing through the node, and the
  primaries keep their legs.
- An agent stopped with SIGTERM stops serving the worker's calls, ends its
  background work, and exits.
- The worker's check rounds to the stopped agent fail. The first failed
  round sets the health epoch of the node and of each cntlr and side on it.
- The new agent first starts to listen for the worker's calls. Then it
  runs its startup pass. Before the pass reads the saved requests, it
  checks its `dnv_tgt`: the version of the RPCs it serves, its build, the
  settings of its role, and its instance. The instance is a random id each
  start of `dnv_tgt` makes. The same instance as before says that
  `dnv_tgt` did not restart. Until the pass ends, the agent answers every
  check round that it is starting, and it refuses every syncup, which the
  worker sends again later. A pass over a `dnv_tgt` that kept serving
  changes nothing in it.
- While the agent answers that it is starting, the worker makes no
  failover and no cntlr replacement for a cntlr on the node. A side on the
  node does not count toward a leg repair either. This lasts for the start
  hold at most. The health epochs stay set. The start hold counts from the
  agent's first start, also when the agent stops and starts again before a
  check round has judged its node again.
- The check rounds after the startup pass clear those health epochs, if
  nothing else is wrong: the first or the second round after it.
- The start hold does not cover the time the agent is stopped. The worker
  learns that the agent is starting only from a check round. Two failed
  check rounds in a row can fail a primary on the node over, once its
  health epoch is as old as the pool's `primary_unhealthy`, 4 seconds at
  the default. At the defaults the two failed rounds come 2 seconds apart.
  The health epoch counts in whole seconds, so it can be 4 seconds old
  before the next round comes. So a stop a little longer than one check
  interval can already fail a primary over.
- No start hold covers an agent whose `dnv_tgt` restarted while it was
  stopped: its node's data plane is down, and the worker fails the
  primaries on it over at the pools' usual thresholds.
- If a startup pass takes longer than the start hold, the worker counts the
  agent's check rounds as missed from then, and the reactions follow at
  their thresholds.

Safe steps:

1. Find how long the agent may stay stopped. On a controller node that
   holds a primary, count the time from the stop to the moment the new
   agent starts to listen for the worker's calls. It must stay well under
   one check interval: about one and a half seconds at the defaults. The
   worker's connection to the agent waits a little before it tries again
   after a refused connect, so a whole interval leaves no margin. On a
   node that holds no primary, two thresholds of the pools bound the stop:
   `cntlr_unhealthy` for a cntlr and `side_unhealthy` for a side, 600
   seconds each at the default. `dnvctl sp get` shows them in
   `sp_conf.event_threshold`. A pool that `dnvctl sp create` made with no
   `--thr-*` flag shows `event_threshold` as null, and a threshold that
   the create did not set shows 0. Both mean the default.
2. Have the command that starts the agent ready before you stop it, so that
   the stop lasts only as long as the restart itself. Run the node check
   with the agent's settings while the old agent still runs:
   `dnv-agent check cn --config /etc/dnv/dnv-agent-cn.yaml`, or
   `dnv-agent check dn --config /etc/dnv/dnv-agent-dn-<name>.yaml` ([Check
   a node before it joins](#check-a-node-before-it-joins)). A `FAIL` on its
   `dnv_tgt process` line means that the new agent will refuse its
   `dnv_tgt` and stay starting: fix the cause first.
3. If the agent of a controller node that holds a primary may stay stopped
   longer than step 1 allows, hand each primary off the node first. Skip
   this step for a pool whose level is `NO_STORE` or below: there the
   worker makes no failover and no cntlr replacement. For each cntlr on the
   node that `dnvctl sp get` shows as primary, first check that the pool
   has another cntlr with `disabled` false and `err_epoch` 0: an enabled
   standby with no health epoch. If it has, run
   `dnvctl cntlr set-enabled --id <cntlr id> --enabled=false`. Then wait
   until `dnvctl sp get` shows another cntlr as primary with `settling`
   false, and the old cntlr's `release_phase` back at
   `RELEASE_PHASE_NONE`. The planned handover has then moved the role. A
   host that follows the discovery log drops its path to the disabled
   primary at once, and its IO waits until the new primary serves. A host
   that keeps that path sees only the old primary's short hold ([Read a
   failover](#read-a-failover)). If the pool has no such standby, do not
   disable the primary: no failover follows, and its hosts lose the path.
4. Stop the agent with SIGTERM: `sudo systemctl stop dnv-agent-cn`, or
   `sudo systemctl stop dnv-agent-dn@<name>` for a disk node's, and wait
   until it has exited. Send it once: a second SIGTERM or SIGINT ends the
   agent at once, without its clean stop. Never stop its role's `dnv-tgt@`
   unit with it.
5. Start the agent again at once with the same settings and local store:
   `sudo systemctl start dnv-agent-cn`, or the disk node's unit.
6. In the agent's log, find the record `agent serving`. After it comes the
   record `agent data plane seen`, whose `restarted` must read false, and
   then `agent started`. The `startup_ms` of `agent started` is how long
   the startup pass took. It must be well under the start hold.
7. Check that nothing moved: `dnvctl sp get` shows the same primary for
   each pool, unless step 3 moved it.
8. If step 3 moved a primary, enable the cntlr it disabled again:
   `dnvctl cntlr set-enabled --id <cntlr id>`. It comes back as a standby.

Steps that can lose data: none. A failover that a stop too long brings
costs the hosts a pause, and the fence and the lease keep the old primary
from completing any write after the new one serves.

Stop and ask for help in these cases:

- the agent's log shows `agent reconcile failed`;
- the agent exits on its own;
- `agent data plane seen` reads `restarted` true though `dnv_tgt` was not
  stopped;
- no other cntlr becomes primary and serves within a minute of step 3's
  disable;
- `dnvctl sp get` shows a failover or a new cntlr that step 3 did not ask
  for.

Tested: the end-to-end suite's react case stops the primary's controller
node agent in order while its `dnv_tgt` serves. It reads the host's data
while no agent runs, and starts the agent again on the same `dnv_tgt`
instance. It checks that the agent reports no data-plane restart and makes
no call that builds or removes anything, and that no failover and no cntlr
replacement follows. Its reboot case, an opt-in case, stops and then kills
that agent and starts it again, with no failover past the threshold. The
dn and cn smokes kill an agent with SIGKILL and start it again while IO
runs: the IO goes on, and the new agent sends its `dnv_tgt` no call that
changes anything. The planned handover of step 3 is the lab's
`planned_handover` case and the cn smoke's `handover` stage. A unit test
of the agent checks that a second signal ends it with exit status 1; no
suite sends one.

## A slow leg

Words: a leg's **counters** are the numbers the primary's `dnv_tgt` keeps
for the leg's device since it appeared. They say how many reads and writes
it has done and how many bytes they moved. They also give the sum, the
longest and the shortest of their times. The times are counted in ticks,
of which `tick_rate` make one second. The pool's **leg deadline** is how
long one IO to a leg may take before the mirror fails the leg. It is 2
seconds at the default, and it is fixed when the pool is created
(`sp_conf.bdev_conf.lease_conf.deadline_ms` in `dnvctl sp get`).

Symptom: writes to a pool's volumes are slow while every row reads ok. A
write completes once every healthy leg of its group holds it, so one slow
leg slows the whole group.

Confirm:

1. Run `dnvctl cntlr inspect --id <primary cntlr id>` twice, about ten
   seconds apart. Each run reads the counters at that moment. Under
   `io_stat.leg_id_to_io_stat`, each leg has `num_write_ops`,
   `write_latency_ticks`, `max_write_latency_ticks`, the same for reads,
   `tick_rate`, and `io_error`, the failed IOs by their status. Under
   `io_stat.ns_id_to_io_stat`, each namespace has the same, as its hosts
   see it.
2. Between the two runs, divide the growth of a leg's `write_latency_ticks`
   by the growth of its `num_write_ops`, then by its `tick_rate`. The
   result is the average time of one write to that leg, in seconds. A slow
   leg's is well above that of the other legs of its group.
3. Find the leg: `dnvctl sp get` lists the slices, their groups and their
   legs, with each leg's side and the disk node that holds it.
4. On that disk node, `dnvctl dn inspect --addr <disk node address>`
   prints the disk's counters as `disk_io_stat`, read at that moment, the
   same way. Two runs show whether the disk itself is slow. The disk's own
   health, such as its SMART data, is for the node's usual tools.

A standby holds no leg, so its inspect shows no leg counters.

What dnv does alone: nothing while the leg has steady IO and every IO to it
completes within the leg deadline. A slow leg reads healthy, and no rule
reads the counters. An IO that takes longer fails the leg. The status read
then shows its place in the mirror failed with `LEG_FAIL_REASON_DEADLINE`.
The mirror goes on with the group's other legs. The primary adds the leg
back once it answers, and the mirror copies onto it the regions it missed.

A leg with little or no IO is the exception. The mirror sends such a leg a
small read of its own, a probe. It sends one once the newest IO the leg
answered was sent a quarter of the lease ago and no probe is out. An
answer counts from when its IO was sent. Now take a leg whose every probe
takes about half the lease or more, which at the defaults is close to the
whole 2-second deadline. The mirror's lease check runs every sixteenth of
the lease. It can find the send of the leg's last answered probe a lease
old before the next probe answers. The leg is then failed the same way,
with `LEG_FAIL_REASON_LEASE`. When it is its group's last healthy leg, the
pool's lease is lost instead: the primary stands down, and the pool is
taken over or gets a new term ([the scope
page](scope.md#9-what-cannot-be-seen)). A leg that keeps failing is
repaired once it has been unhealthy for the pool's `leg_unhealthy`, 1200
seconds at the default.

Safe steps: move the slow leg's side to another disk node with a
migration. Create it with `dnvctl migr create --name <name> --src-side
<side id> --dn-black <slow disk node address>`. Watch the copy with
`dnvctl migr get --name <name>`, which shows the new leg's fill. Once the
copy is whole, run `dnvctl migr finish --name <name>`. [Move a leg to
another disk node](#move-a-leg-to-another-disk-node) says how. The copy
runs through the primary, at the pool's fill rate where the pool has one.
When the disk node's disk is the cause, move every side it holds the same
way, and then fix or replace the disk.

Steps that can lose data: none. The migration keeps the old leg in the
mirror until the new one is whole.

When to stop: in one of two cases. The counters do not read, and the entry
shows a `read_error` instead. Or every leg into one disk node is slow and
the disk's counters look normal, which points at the network between the
nodes rather than the disk. Ask for help before a migration in that
second case: the new side may be just as slow.

Tested: the cn agent's unit tests check that the inspect carries each leg's
and each namespace's counters, a failed read in place of a leg's, and that
no check round carries them. The lab's `leg_deadline` case runs slow,
stuck, cut, idle and silent legs against the leg deadline: a leg slower
than its deadline is failed and taken back. The mirror module's suite runs
an idle mirror whose one leg answers every probe more than half a lease
late and sees the mirror lose its lease. The end-to-end suite's react
case cuts a group's disk nodes off for less than the leg deadline and sees
no leg failed. No suite reads the counters of a slow leg.

## Prepare a node

Words: the **kit** is what the release's `deploy/` folder holds for a
machine. It holds the systemd units of `deploy/systemd/`, the settings
examples and start-up configs of `deploy/dnv/`, the node preparation
script `deploy/dnv/dnv-node-prep.sh`, and the firewall example
`deploy/nftables/dnv-filter.nft`. **Hugepages** are pages of 2 MiB. The
kernel reserves them for the programs that ask for them, and gives them to
nothing else. `dnv_tgt` takes all its memory from them. A **core mask** is
the hexadecimal mask of the cores a `dnv_tgt` runs on. One of its threads
polls each of these cores all the time, so the core is busy even when the
node is idle. **vfio-pci** is the kernel driver that hands a PCI device to
a program. `dnv_tgt` itself drives an NVMe drive bound to it, as a disk of
kind `pcie`, and the kernel does not see that drive. An agent's **store
folder** is the folder of its local files: the desired state it last
accepted, which it builds from again each time it starts.

When: on every machine that will hold a disk node or a controller node,
before its first dnv agent starts. Run the node check of step 11 again
after a kernel update, a change of the machine's hardware or settings, and
a new release.

What dnv does alone: nothing until you start it. The kit enables no unit.
Once you enable them, the node preparation runs at every boot before
either role's `dnv_tgt`. It reserves the hugepages and binds the listed
drives to vfio-pci, and it refuses a drive in use. Each `dnv_tgt` starts
with its role's settings. An agent checks its `dnv_tgt` before it trusts
it. The agent stays starting and builds nothing when its `dnv_tgt` does
not answer. It does the same when its `dnv_tgt` answers with another
role's settings, another version of its RPCs, or a build other than the
product build, the one a release ships. The node check reads all of it
back.

A disk node's drives must keep no volatile write cache, or keep it safe
across a power loss and report none. The reason: every volume tells its
hosts that it has none, and a host never flushes it. The node check of
step 11 reads what each drive reports, and fails one that reports a
volatile write cache. The disk node agent itself takes such a drive and
logs a warning.

No program checks the next requirements, and each is a known issue. The
drives must write each 4 KiB block whole. They should support Write Zeroes
in the drive itself, since the controller node zeroes each new cluster of
a volume with it. And the device under a disk of kind `aio` given as a
file is not checked. A drive outside these requirements is taken with no
warning. With 4 KiB writes that a power cut can tear, a write a host saw
complete can be lost at a power cut. With no Write Zeroes of its own, each
new cluster may cost a full write of zeros ([the scope page](scope.md)).

Safe steps, as root on the machine:

1. Give the machine a host name of its own before any of its nodes is
   created. A node's location is its machine's host name by default. The
   disk nodes of one machine must share a location: one `dnv_tgt` serves
   all of them, and its stop takes all their legs out at once ([Choose a
   node's location](#choose-a-nodes-location)). Keep the machine's clock
   in time with a time sync service, such as chrony or systemd-timesyncd.
   Do so on every machine of the cluster, the control plane's too. The
   worker compares the times that the machines' clocks stamp, and a clock
   that runs ahead or steps back can make a failover come early or late.
2. Check the processor and install the libraries `dnv_tgt` runs with.
   `dnv_tgt` is built for x86-64 processors with AVX2 and the rest of the
   x86-64-v3 level, and does not run on another. `grep -m1 -o avx2
   /proc/cpuinfo` prints `avx2` on a processor that has it. On Ubuntu
   24.04 or later, or Debian 13, run
   `apt-get install libaio1t64 libssl3t64 zlib1g libzstd1 libkeyutils1
   libnuma1 libuuid1`. On another distribution, install the same
   libraries: libaio, OpenSSL 3, zlib, zstd, keyutils, libnuma and
   libuuid. `ldd /usr/local/bin/dnv_tgt` names any that is missing once
   step 3 has put the program there.
3. Copy the programs from the release folder: `dnv_tgt` and `dnv-agent`
   to `/usr/local/bin/`, and `deploy/dnv/dnv-node-prep.sh` to
   `/usr/local/bin/dnv-node-prep.sh`, mode 0755. `dnv_tgt` serves
   NVMe/TCP itself, so a node loads nothing for dnv but vfio-pci, which
   the node preparation loads where a drive needs it. The module list of
   `deploy/modules-load.d/` is a host's ([Give hosts the cdc
   addresses](#give-hosts-the-cdc-addresses)).
4. Choose each disk node's disk. A disk node agent takes one disk:
   - of kind `aio`, a file or a block device, which its role's `dnv_tgt`
     opens. Name a block device by a link that does not move at a reboot,
     under `/dev/disk/by-id/`, and check it twice: step 13 formats it.
     `cat /sys/block/<disk>/queue/write_cache` must print `write through`.
     Here `<disk>` is the device's own name, or for a partition the name
     of its whole disk, which holds the queue. The node check of step 11
     reads it too.
   - of kind `pcie`, an NVMe drive that `dnv_tgt` drives itself, named by
     its PCI address, such as `0000:01:00.0`. It needs the IOMMU on, which
     the machine's firmware and kernel command line set. The drive must be
     in use by nothing: the node preparation refuses a drive with a
     mounted file system, swap, a holder such as LVM or md, or the
     signature of a ZFS, btrfs, LVM or RAID member. Read its volatile write
     cache now, while the kernel still drives it: in `nvme id-ctrl
     /dev/nvme<N>` the field `vwc` must have its lowest bit clear. Once the
     node preparation has bound the drive to vfio-pci, nothing reads the
     cache until its disk node is created. Until then the node check warns
     that it could not read it.
   The disk's blocks must be 4096 bytes, or 512 bytes with the agent's
   `blk4k` setting, which puts an adapter between the disk and the store;
   the agent refuses any other.
5. Write the machine's settings into `/etc/dnv/`, from the examples of
   `deploy/dnv/`, each of which says in its comments what to put in it:
   - `node.env`, with two settings. `DNV_HUGEPAGES` is the count of 2 MiB
     hugepages: at least the memory of the roles this machine runs added
     up, in MiB, divided by 2. `DNV_PCIE_DRIVES` is the PCI addresses of
     the `pcie` drives, empty when the disks are of kind `aio`.
   - for each role the machine runs, `dnv-tgt-dn.json` or
     `dnv-tgt-cn.json`, copied as shipped: its settings are part of what
     the agents check, and an agent refuses a `dnv_tgt` that does not carry
     them. The one setting you may change is a disk node's subsystem limit,
     `max_subsystems`. It may be raised, never lowered. The shipped 4096
     holds 4095 legs on the machine, since the discovery subsystem takes
     one. For more legs, set it to the legs the machine is to hold and one
     more, and give the role the memory those legs take (below).
   - for each role, `dnv-tgt-dn.env` or `dnv-tgt-cn.env`. It holds the
     core mask `DNV_TGT_CPUMASK`, the memory `DNV_TGT_MEM_MB`, and
     `DNV_TGT_PCI`. `DNV_TGT_PCI` is `--no-pci`, or one `-A <PCI address>`
     for each drive of `DNV_PCIE_DRIVES`. The two roles' masks must not
     overlap. A controller node's mask holds at most 7 cores, which the
     queue limits of both roles' start-up configs allow. A disk node's
     memory bounds how many legs it serves. It takes about 200 MiB, and
     for each leg served to a controller node of C cores, C + 4
     connections of about 0.8 MiB each. The default 2048 MiB serves about
     400 legs to controller nodes of one core, fewer than one disk may
     hold. These are estimates, not measurements. A controller node's
     `dnv_tgt` also takes ordinary memory, outside `DNV_TGT_MEM_MB` and
     the hugepages, for the pools it is the primary of. It takes 8 bytes
     for each store cluster of a volume's size, and 16 for a snapshot
     volume's, which adds two lvols. That is 8 MiB for each TiB of volume
     at the default 1 MiB cluster. Leave the machine that much memory
     beside the hugepages, for every pool whose primary may move to it.
   - for each disk node agent, `dnv-agent-dn-<name>.yaml`, from
     `deploy/dnv/dnv-agent-dn-0.yaml`. It holds the agent's disk and the
     disk's kind, its gRPC address, and its NVMe/TCP address and port.
     These differ for each agent of the machine. For the controller node
     agent, the file is `dnv-agent-cn.yaml`. It holds the agent's gRPC
     address, its NVMe/TCP address and port on the network hosts reach,
     and its `capacity`, the space of the pools it may serve. Optionally
     it holds its `leg-src-addr`, the address of this machine its
     connections to the legs leave from ([The networks](#the-networks)).
6. Install the units of `deploy/systemd/` into `/etc/systemd/system/`:
   `dnv-node-prep.service`, `dnv-tgt@.service`, `dnv-agent-dn@.service`
   and `dnv-agent-cn.service`. `dnv-agent-dn@.service` is for the disk
   node agents, one instance for each disk, such as `dnv-agent-dn@0`.
   `dnv-agent-cn.service` is for the controller node agent, at most one on
   a machine. Run `systemctl daemon-reload`.
7. Open the network the machine's roles need, and no more: [The
   networks](#the-networks) lists who connects to whom, and gives the
   firewall example `deploy/nftables/dnv-filter.nft`, to load with your own
   addresses and ports.
8. Prepare the machine: `systemctl enable --now dnv-node-prep`. It prints
   what it did in its journal (`journalctl -u dnv-node-prep`), such as
   `hugepages: 0 -> 3072 x 2 MiB`. Then check two things.
   `cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages` must print
   the count. `readlink /sys/bus/pci/devices/<PCI address>/driver` must
   end in `vfio-pci` for each `pcie` drive. When the kernel finds too few
   free 2 MiB pages, the script drops the page cache and compacts memory
   before it fails. A machine with too little free memory may need the
   pages reserved at boot instead.
9. Start each role's `dnv_tgt`, and enable it so that it starts at boot:
   `systemctl enable --now dnv-tgt@dn`, `systemctl enable --now
   dnv-tgt@cn`. `systemctl status dnv-tgt@<role>` shows it running. One
   that keeps failing at its start is left failed after five starts, and
   `systemctl --failed` lists it.
10. The store folders: each agent's unit names its own and makes it. It is
    `/var/lib/dnv-dn-<name>` for each disk node agent and `/var/lib/dnv`
    for the controller node agent. Keep nothing in a store folder but the
    agent's own files. Never put an agent's local files back from an older
    copy, as from a backup or a snapshot of the system disk. An agent that
    starts on older files builds what they say until the worker's first
    round. Delete the files instead, and the worker sends the agent its
    desired state again. On a controller node whose `dnv_tgt` still runs,
    that delete costs its primaries their service. The agent, started
    without its files, keeps no term for the stacks there. So it takes
    down the stack of each primary on the node at the worker's first
    request. Each such pool comes back as after a crash, by a takeover or
    by a new term for the same cntlr. It has the pause and the compare of
    the legs that a crash brings ([the scope
    page](scope.md#61-cases-where-dnv-does-not-come-back-alone)).
11. Run the node check with each agent's settings, and fix every `FAIL`:
    `dnv-agent check dn --config /etc/dnv/dnv-agent-dn-<name>.yaml` for each
    disk node agent, `dnv-agent check cn --config /etc/dnv/dnv-agent-cn.yaml`
    ([Check a node before it joins](#check-a-node-before-it-joins)).
12. Start the agents, and enable them so that they start at boot too:
    `systemctl enable --now dnv-agent-dn@<name>` and
    `systemctl enable --now dnv-agent-cn`. Each agent logs the record
    `agent started` once its startup pass has ended.
13. Create the nodes once their agents run:
    `dnvctl dn create --addr <ip:port> --tr-addr <ip> --tr-svc-id <port>`,
    and `dnvctl cn create` with the same flags. `--addr` is the agent's
    gRPC address. `--tr-addr` and `--tr-svc-id` are where other machines
    reach the agent's NVMe/TCP listener: its own `tr-addr` and
    `tr-svc-id`, unless an address translation lies between. Leave out
    `--location` for the disk nodes of one machine, which then share its
    host name. A create asks the agent for the size of its disk or for its
    budget, and for its host name, so it fails while the agent does not
    answer. With `--disabled`, nothing is placed on the new node until you
    enable it ([Disable a node](#disable-a-node)). At the disk node's first
    converge its agent makes dnv's store on the disk. Within a few check
    rounds `dnvctl dn inspect --addr <addr>` shows `dn_info.lvstore_info`
    reading ok, with `disk_counts`. A disk that already carries the store
    of an old disk node is never formatted over. The new node's store row
    then reads error, and the node gets no side until the old store is
    removed ([Reuse a disk from an old
    node](#reuse-a-disk-from-an-old-node)).

The start order. On a machine that joins a running cluster, the order is
the order of the steps: the node preparation, `dnv_tgt`, the agents, then
the nodes' creates. Sometimes every program of a cluster starts, as after
a power loss of the whole cluster or an upgrade. Then the workers start
last, once every agent has logged `agent started`. At a stop, the workers
stop first. To a running worker a stopped agent is a failed node, and the
worker would fail over primaries, replace cntlrs and repair legs that only
wait for their agent. The gateways and the cdc start and stop in any
order. It is the order of an upgrade ([Upgrade dnv](#upgrade-dnv)). No
program checks the order. On one machine, the units keep it. An agent's
unit starts after its role's `dnv_tgt` and before the worker's unit. At a
shutdown the worker stops first, then the agent, then `dnv_tgt`. A worker
that starts drives nothing for its join grace, its `--vote-grace-time`, 60
seconds at the default. It also holds its verdict on an agent that answers
that it is starting, for up to the start hold. Nothing orders the units of
two machines. To keep the order after a power loss of the whole cluster,
leave the workers' units off at boot. Then start the workers by hand once
every agent has logged `agent started`.

A reboot of a node's machine is a restart of its data plane: its
`dnv_tgt` starts with nothing built, and the agents say so. On a
controller node, each primary fails over at the usual time where its pool
has a standby. Where its pool has none, it is made primary again under a
new term. On a disk node, the agents build the exports of their sides
again, and the primaries add their legs back ([A dnv_tgt
restart](#a-dnv_tgt-restart)). An agent left off at boot stays stopped
until you start it, and the worker then reacts as to a failed node.

Steps that can lose data: step 13 for a disk node. Its agent makes dnv's
store on the disk its settings name, unless the disk carries a store of
dnv's already. Whatever the disk held is then lost: a file system, an LVM
volume, another program's data. The agent checks neither what the disk
holds nor whether it is mounted. A `pcie` drive named by a wrong address
in `DNV_PCIE_DRIVES` and in the agent's settings is taken from the kernel
and formatted the same way, when it carries no signature the node
preparation knows. No other step writes to a disk. A firewall rule that
refuses a connection dnv needs makes a node look dead to the worker. The
worker then fails its primaries over and repairs its legs, each a full
copy of the leg. So load new rules by the steps of [The
networks](#the-networks), one machine at a time.

When to stop:

- the node check exits 2 as root, or shows a `FAIL` you cannot fix;
- the node preparation fails;
- a `dnv_tgt` does not stay up;
- an agent stays starting, its log naming why it refuses its `dnv_tgt`;
- a node create fails while its agent runs;
- a disk node's `lvstore_info` row still reads error a minute after its
  create.

Ask for help.

Tested: the end-to-end suite runs the node check on every disk node and
controller node machine of its run before it creates its pool. It fails on
any `FAIL` but the hugepage and transport caps lines, which its run cannot
pass. The reason: its nodes share one hugepage pool, and each node's
settings folder holds the start-up config of its own role alone. The node
check's own run on the test machine checks each role's `dnv_tgt` as the
kit starts it, and fails on either line ([Check a node before it
joins](#check-a-node-before-it-joins)). The tutorial suite runs the node
preparation script with the tutorial's settings and the node check of both
roles. The conformance suite starts each role's `dnv_tgt` of both builds
as its unit starts it, and reads back that each setting of the start-up
configs is in force. The Go tests of the kit hold its units, settings
examples, start-up configs and node preparation script to the code, the
script run over a tree of plain files. No suite installs the kit's units
or boots a machine with them. None runs a `pcie` drive, the IOMMU or the
vfio-pci binding: the test machine has no NVMe drive and no IOMMU. So the
`pcie` disk kind is tested by unit tests alone. The firewall's proof is in
[The networks](#the-networks).

## A dnv_tgt restart

Symptom: a `dnv_tgt` ended and started again on its own: it crashed, the
kernel killed it for want of memory, it was killed by hand, or its machine
rebooted. A planned stop is [Stop, start or upgrade a machine's
dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt). On a controller node,
hosts' IO to the pools whose primary was there pauses. The status read
lists the node's primaries with `row/error/data_plane_restarted` and their
health epochs until their pools have failed over. On a disk node machine,
the primaries fail every leg of the machine, and the status read lists
them.

Confirm: `systemctl status dnv-tgt@<role>` and `journalctl -u
dnv-tgt@<role>` show the end and the new start. Each agent's log holds a
record of the new process. A controller node agent writes `agent data
plane seen` with `restarted` true. A disk node agent that kept running
writes `agent data plane restarted`. A disk node agent that started with
the new process, as after a reboot, writes `agent data plane seen` with
`restarted` true. `dnvctl cn inspect --addr <addr>` or `dnvctl dn inspect
--addr <addr>` shows a new instance under `data_plane`.

What dnv does alone:

- systemd starts a `dnv_tgt` that ended with an error again after 5
  seconds; after five starts in 300 seconds it leaves the unit failed.
- The worker gives no start hold to an agent whose `dnv_tgt` restarted.
- On a controller node, every stack is gone. A primary there never serves
  its old term again: its rows read error with the reason
  `RES_REASON_DATA_PLANE_RESTARTED`, and it keeps the standby shape. Its
  pool fails over after the pool's `primary_unhealthy`. With no other
  candidate, its cntlr is made primary again under a new term and builds
  afresh. A takeover after a crash always waits the lease and the margin.
  Its mirrors compare every region that holds data across their legs
  before their first read there. So the pool reads slower until that ends:
  hours on a large pool. The standbys on the node build their part again.
- On a disk node machine, each disk node agent loads its store and builds
  its exports from its local files. It admits only each pool's confirmed
  primary. The primaries add the legs back. Each leg catches up on the
  regions it missed, or is compared whole when its mirror kept no record
  of them. The worker drives nothing for it. A store that was not unloaded
  in order reads its whole metadata at its load, which slows the start.

Safe steps:

1. Read why it ended: `journalctl -u dnv-tgt@<role>` for its last words,
   and `dmesg` for a kill by the kernel's out-of-memory killer. Gather the
   node's state before anything else changes ([Gather a node's state for a
   bug report](#gather-a-nodes-state-for-a-bug-report)).
2. If the unit is left failed, fix the cause. The node check names it when
   it is a setting, the hugepages or a drive. Then run `systemctl
   reset-failed dnv-tgt@<role>` and `systemctl start dnv-tgt@<role>`.
3. Wait until the status read lists no line of the node. On a controller
   node, that means every pool failed over and its new primary serving. On
   a disk node machine, it means every leg back in its mirror.
4. On a controller node, the node's cntlrs come back as standbys. Move a
   role back with a planned handover if you want ([Read a
   failover](#read-a-failover)).

Steps that can lose data: none by the restart itself, for a write a host
saw complete, while the drives keep no volatile write cache (the
requirements in [Prepare a node](#prepare-a-node)).

When to stop:

- the process ends again and again;
- an agent refuses the new process and stays starting. A controller node
  agent then logs `cn agent data plane refused`. A disk node agent logs
  `agent data plane refused`, or `agent data plane waited for` with the
  reason when the agent itself started with the new process, as after a
  reboot;
- a disk node's `lvstore_info` reads error after the restart;
- a primary's store does not load ([A store that does not
  load](#a-store-that-does-not-load));
- a leg does not come back.

Ask for help.

Tested: the lab's `takeover` case and the consistency campaign's
`primary_kill`, `dn_kill` and `all_kill` scenarios kill `dnv_tgt` under
writes. They check that no acknowledged write is lost and that every
group's legs compare equal. `all_kill` kills every node at once and makes
the same cntlr primary again. The dn and cn smokes kill each role's
`dnv_tgt` and start it again. The end-to-end suite's react case kills the
primary's whole node twice, the second time under writes each followed by
a flush. Every write whose flush completed reads back. Its reboot case, an
opt-in case, resets the primary's node and sees the failover come at its
threshold. A machine's reboot and a power cut are not run: the test
machine stands in for them by killing the processes.

## Check a node before it joins

Words: `dnv_tgt` is the program that serves a node's data plane: the
disks, the copies and the NVMe/TCP ports. A machine runs one `dnv_tgt` for
each role it has: one for its disk nodes and one for its controller node.
Each is started by its own unit, `dnv-tgt@dn` or `dnv-tgt@cn`. Each agent
of a role talks to the role's `dnv_tgt` through its socket. The **node
check** is `dnv-agent check dn` or `dnv-agent check cn`, a run of the
agent program. It reads the machine and the running `dnv_tgt` of that
role. It reports, one line each, what that `dnv_tgt` and its agents need
and what dnv's safety rests on. It starts nothing and changes nothing on
the node: it reads files and asks the running `dnv_tgt` questions only. On
a controller node given a leg source address, it also binds a socket to
that address for a moment, which leaves nothing behind.

When:

- before you add a disk node (`dnvctl dn create`) or a controller node
  (`dnvctl cn create`);
- after any change of the machine's preparation, its hugepages, the core
  masks, the settings under `/etc/dnv` or the drives bound to vfio-pci
  ([Prepare a node](#prepare-a-node));
- after an upgrade of `dnv_tgt` or of the kernel;
- when an agent stays starting, or the unit of a `dnv_tgt` does not start.

Safe steps:

1. Install the agent program on the node. Then start the role's `dnv_tgt`:
   `systemctl start dnv-tgt@dn` or `systemctl start dnv-tgt@cn`. The check
   judges the process that runs, and with none its `dnv_tgt process` line
   fails. Then run the check, as root, with the flags the agent will run
   with; the same `--config` file serves both. On a disk node, run
   `dnv-agent check dn --disk <disk>`, with `--disk-kind pcie` and
   `--blk4k` when the agent takes them. On a controller node, run
   `dnv-agent check cn`. The check reads the settings files under
   `/etc/dnv` (`--etc-dir`), the program `/usr/local/bin/dnv_tgt`
   (`--tgt-binary`) and the role's socket (`--tgt-socket`). The socket is
   `/run/dnv-tgt-dn/tgt.sock` or `/run/dnv-tgt-cn/tgt.sock`. These are the
   places where the kit's units put them. Add `--output json` for a
   script.
2. Read the report. Each line is `ok`, `WARN` or `FAIL`, then the name of
   what it read and what it found. A `WARN` or a `FAIL` has a `fix:` line
   under it. The last line counts the failures and the warnings. The exit
   status is 0 with no failure, 1 with one, and 2 when the check could not
   run, as when not root.
3. The lines, in the order the check reads them:
   - `dnv_tgt settings`: the role's settings file,
     `/etc/dnv/dnv-tgt-dn.env` or `/etc/dnv/dnv-tgt-cn.env`. It holds the
     core mask and the hugepage memory. On a disk node with NVMe drives
     that `dnv_tgt` drives itself, it also holds the PCI addresses of
     those drives. A missing file, or one without the lines the unit
     reads, fails. While the process runs, its command line may carry a
     core mask, a memory or PCI addresses other than the file's. That
     warns: its next start takes the file's.
   - `hugepages`: the machine's pool of 2 MiB hugepages, the memory
     `dnv_tgt` runs on. The check holds it against the memory of every
     role whose settings file the machine holds. A pool below their sum
     fails, and an empty pool fails. While the role's `dnv_tgt` does not
     run, a pool whose free pages its start would not find fails too, as
     when an SPDK process left behind still holds them. A default hugepage
     size other than 2 MiB warns. So does a pool other than the count that
     `/etc/dnv/node.env` gives, or no such file, since the next boot would
     not reserve the pool again.
   - `core mask`: the cores the role's `dnv_tgt` runs on, its core mask.
     Every core of it must be online. On a machine that runs both roles,
     no core may be in both masks, since each `dnv_tgt` keeps its cores
     busy all the time.
   - `memlock limit`: the running process's bound of locked memory. A
     process that runs as root, as the kit's unit starts it, passes. A
     bound below the process's memory fails only on a disk node whose
     settings let it take NVMe drives, since vfio-pci pins the memory
     those drives reach.
   - `dnv_tgt binary`: the program the unit starts. A path that is no
     file, or a file no one may run, fails. While the process runs, the
     line names the version it answers. A process that runs a file
     replaced since its start warns: that is an upgrade it has not taken
     yet.
   - `dnv_tgt process`: the process on the role's socket, judged as its
     agents judge it. No answer fails. So does a version of its calls that
     this agent program is not built for. So does a `dnv_tgt` that is not
     the product build, the one a release ships. So do settings other than
     the role's, as a process of the other role has. The line names the
     build of a process it accepts.
   - `transport caps`: how many connections for IO one controller may
     open to the role's NVMe/TCP ports. The number comes from the role's
     start-up config, `/etc/dnv/dnv-tgt-dn.json` or
     `/etc/dnv/dnv-tgt-cn.json`. On a controller node the line also holds
     its core mask to the caps. For each leg the node opens one connection
     for each core of its mask and three more, which the disk nodes' cap
     must hold. For each clone source it opens one for each core and one
     more, which the cap of the controller node that serves the source
     must hold. A connection a disk node refuses fails the leg. A disk
     node's check cannot read the controller nodes' masks, so each
     controller node's own check does it.
   - On a controller node whose agent is given `leg-src-addr`
     (`--leg-src-addr`), `leg source address`: whether the machine holds
     that address. The check asks the kernel to bind a socket to it, which
     sends nothing and leaves nothing behind. A value that is no IP
     address fails, and so does an address no interface of the machine
     carries; any other refusal warns. On a machine set to allow binds to
     addresses it does not hold, every address passes. Without the setting
     the line is absent.
   - On a disk node whose disk is an NVMe drive that `dnv_tgt` drives
     itself (`--disk-kind pcie`), two lines. `IOMMU`: the IOMMU on, and
     the drive in an IOMMU group. `vfio-pci binding`: the drive bound to
     vfio-pci and named in the role's settings file. A drive that
     `/etc/dnv/node.env` does not name warns, since the next boot would
     not bind it again.
   - On a disk node, `disk block size`: the disk's logical block size must
     be 4096 bytes, or 512 bytes with `--blk4k`, the agent's adapter for a
     disk of 512-byte blocks. An image file passes, since the agent sets
     its block size.
   - On a disk node, `disk write cache`: whether the disk reports a
     volatile write cache, which a power cut empties while dnv sends no
     flush. A block device passes when the kernel reports `write through`
     in its `queue/write_cache` and fails on `write back`. An NVMe drive
     that `dnv_tgt` drives itself is read through `dnv_tgt` once a
     controller of it is attached there, as once its disk node is created.
     Else it is read through the kernel while the kernel still drives it.
     With neither, the line warns that it was not read. That is the case
     of a drive bound to vfio-pci before its disk node is created. Then
     read the drive's `vwc` field by hand before the node preparation
     binds it ([Prepare a node](#prepare-a-node), step 4), and run the
     check again once the disk node is created. An image file warns, since
     neither its file system nor the device under it is read.
     `--ignore-write-cache` turns the failure into a warning, for a drive
     whose cache you know survives a power loss. The warning stays in the
     report. The disk node agent takes such a drive all the same, and logs
     the warning `dn disk reports a volatile write cache`.
4. Fix every `FAIL` before the node joins: the role's `dnv_tgt` or its
   agents cannot work there, or a failover or a copy can lose data there.
   [Prepare a node](#prepare-a-node) sets most of what the lines read.
   A `WARN` is one of five kinds, and each needs its fix all the same:
   - A setting the next boot would not repeat, as a hugepage pool or a
     vfio-pci binding made by hand: put it in `/etc/dnv/node.env`, which
     the node preparation unit applies at every boot.
   - A `dnv_tgt` that runs with other settings, or another program file,
     than its unit's next start gives it. The restart that takes them
     takes the machine's data plane down. A controller node's stop fails
     over every pool whose primary is there. A disk node machine's stop
     takes out every leg of its disk nodes at once. Restart one machine at
     a time, as [Upgrade dnv](#upgrade-dnv) restarts `dnv_tgt`.
   - A fact the check could not read: the line's text starts `not read`.
     Read the fact by hand, or do first what the `fix:` line says, and run
     the check again.
   - A disk the check cannot judge, as an image file, or a failure you
     passed with a flag, as a write cache passed by `--ignore-write-cache`.
     Keep image files for tests, and pass a write cache only for a drive
     that keeps it safe across a power loss.
   - A default hugepage size other than 2 MiB, on the `hugepages` line: do
     what its `fix:` line says.

What the check does not read, a known issue: the rest of what a disk does
with a write. A volume tells its hosts that it keeps no volatile write
cache, so a write it acknowledges must be on the disks already. That rests
on three things. The drives keep no volatile write cache; the check reads
this as the drive or the kernel reports it. The drives write a 4 KiB block
whole. And they carry out Write Zeroes themselves. Nothing in dnv checks
the last two, for an NVMe drive or for the device under an image file. A
drive outside these two requirements is accepted with no warning. So is a
drive that reports no write cache while it keeps one ([the scope
page](scope.md)). Nothing checks the hosts either: the requirements on a
host that [the introduction](introduction.md) lists are not read by any
dnv program.

What dnv does alone: the check runs only when you run it. An agent checks
its `dnv_tgt` each time it connects, before it builds anything. It refuses
three kinds of process. The first is one whose version of the calls the
agent is not built for. The second is one that is not the product build of
`dnv_tgt`: the test build, which carries calls that make faults on
purpose, or one that does not say its build. The third is one that does
not carry its role's settings. The agent then stays starting and builds
nothing. Its replies name the reason, which the check's `dnv_tgt process`
line names too. A `dnv_tgt` whose memory, cores or drive the machine does
not give fails its own start. Its unit starts it again, and after a few
failures in a row leaves it failed, which `systemctl status dnv-tgt@dn` or
`dnv-tgt@cn` shows. The node preparation unit runs once at each boot,
before either `dnv_tgt`. When it fails, the processes still start, and the
check names what is missing. An agent logs the version of its program and
the kernel release once when it starts, as the record `agent node
versions`.

Steps that can lose data: none. The check writes nothing, and a fix of
[Prepare a node](#prepare-a-node) on a machine that does not serve yet
touches no data. The restart of a serving `dnv_tgt` loses no acknowledged
write, but it stops IO for a while, as the second kind of warning says.

When to stop: the check exits 2 as root; or a `FAIL` stays after its fix;
or the `dnv_tgt process` line fails on a process that serves pools. Do not
restart that `dnv_tgt` to clear a line: read [Upgrade dnv](#upgrade-dnv)
first, and ask for help.

Tested: unit tests check each line at each level on modelled nodes with a
stand-in `dnv_tgt` of each role, and the exit statuses. The end-to-end
suite is the suite that runs the whole system on one test machine. It runs
the check on every disk node machine and controller node once their
`dnv_tgt` and agents run, before it creates its pool. It fails the run on
a failed line, save the `hugepages` and `transport caps` lines, which it
logs. The reason: one test machine shares one hugepage pool among every
node of the run. No suite runs the check on a node with an NVMe drive that
`dnv_tgt` drives itself, as the test machine has none. So the `IOMMU` and
`vfio-pci binding` lines are checked by unit tests alone, and so is the
reading of an NVMe drive's write cache. The node check's own run on the
test machine (`integtest/nodecheck_lane.sh`) runs both checks against each
role's `dnv_tgt` as the kit starts it. Every line passes but the `disk
write cache` line of its image file, which warns. On a loop device the
line follows what the device's queue reports: a `write back` fails the
check, and passes it with `--ignore-write-cache`.

## Choose a node's location

A node's location is the failure domain dnv keeps the legs of a group
apart by. When you create a node with no `--location`, the gateway asks
the node's agent for the host name of its machine. That is the name in
`/proc/sys/kernel/hostname`. The gateway stores it as the node's location.
So the disk nodes of one machine share one location. And when every
machine has a host name of its own, a new group never has two legs on one
machine. A new pool also keeps its legs out of the location of its first
primary while another location has room, so that one machine does not hold
the primary and a leg of a group. A node keeps its location for its whole
life: no command changes it.

The disk nodes of one machine share more than a location: they share the
machine's one `dnv_tgt` of the disk node role, the program that serves
their disks. A stop of that `dnv_tgt`, as at its upgrade, takes out every
leg of every disk node of the machine at once. A group keeps serving
through it only when no two of its legs are on that machine, which the
default location gives.

When: before you create the nodes of a cluster, and when a node create or
a pool create is refused for want of a location.

Symptoms:

- `dnvctl dn create` or `dnvctl cn create` with no `--location` fails with
  FAILED_PRECONDITION, and the text says the agent "reports no host name"
  or "reports a host name that is no valid location". A location is at most
  64 bytes of letters, digits and `-_/.:`. The kernel's `(none)`, the name
  of a machine never named, is not one. An agent of an older build than
  the gateway reports no host name at all.
- `dnvctl sp create` of a pool of two or three legs a group fails with
  RESOURCE_EXHAUSTED. The text says "disk nodes with ... free extents in
  distinct locations, need 2" (or 3). Either the disk nodes with room are
  in fewer locations than a group has legs, for example all on one
  machine. Or they are too few for every leg of the pool to have a disk
  node of its own ([The cluster's capacity](#the-clusters-capacity)).

How to confirm: `dnvctl dn get --addr <addr>` and `dnvctl cn get --addr
<addr>` show each node's `location`. `cat /proc/sys/kernel/hostname` on
the machine shows the name its agents report; compare it across the
machines, since two machines with one name are one location. For the
second symptom, count the disk nodes that have free extents and their
locations, as `dnvctl cluster get-capacity` lists them.

What dnv does alone: it reads the host name at each create that names no
location, and nothing more. A location stored once never follows a later
rename of the machine. A failover, a grow and a cntlr replacement do not
look at the primary's location. A repair and a migration keep the new leg
out of the locations of the group's other legs while another location has
room. Otherwise they put it in one of them. So when too few locations have
room, a repair or a migration can put two legs of a group on one machine
([the scope page](scope.md)).

Safe steps:

1. Give every machine a host name of its own before you create its nodes,
   with `hostnamectl set-hostname <name>`. Or pass `--location` with one
   name per machine on each of its nodes. Machines made from one disk
   image often share one name: rename them before their first node
   create. Two machines with one name are one location to dnv. A new group
   still never has two legs in it. But a repair or a migration then finds
   no other location sooner, and can put the new leg on the machine that
   holds the group's other leg. And a new pool can put a leg on its
   primary's machine. Set the name once. A machine renamed between two
   creates puts its nodes in two locations. A group can then get two legs
   on that machine, which one stop of its `dnv_tgt` takes out together.
2. To keep the legs of a group in different racks, not only on different
   machines, pass `--location <rack>` on every node of every machine in
   the rack. Pass it on a machine's disk nodes and on its controller node
   alike. A rack name on the controller node alone hides the machine. A
   new pool then keeps its legs out of the rack of its primary, not out of
   its primary's machine.
3. Pass `--location` when the host name does not name the machine: an
   agent in a container with a host name of its own reports the
   container's name.
4. On one machine, as in [dnv on one machine](tutorial_all_in_one.md), a
   pool of two or three legs a group needs its disk nodes in different
   locations. Pass `--location dn0`, `--location dn1` and so on, one for
   each disk node. The copies of each group are then on different disks of
   one machine, not on different machines. One stop of the machine's
   `dnv_tgt` takes them all out.

Steps that lose data: none. A node delete is refused while the node holds
a side or a cntlr, and no step here deletes anything else.

When to stop: a node already holds sides or cntlrs and has the wrong
location. Such nodes are those of two machines that share one host name,
or those of one machine created before and after a rename of it. No
command changes a location; the node must be emptied, deleted and created
again. [Remove a node](#remove-a-node) gives the first two steps, and
[Reuse a disk from an old node](#reuse-a-disk-from-an-old-node) the use of
a disk node's disk again. Ask for help.

Tested: the gateway's Go tests check the host name as the default, and the
refusals of a name that is no location. They check a pool of two legs a
group refused on one host name. They check a new pool's legs kept out of
its first primary's location, with the placement that ignores that
location tried once more when it is refused. The gateway suite checks the
legs kept out of the primary's location over its fake nodes. The
end-to-end suite's setup creates every node with a location named, and
checks that each group of its pool has its legs on different disk node
machines. It tests neither the location default nor a new pool keeping its
legs out of its primary's location.

## The networks

Words: the **host network** is the network on which the hosts reach dnv.
The **back network** is every other network dnv uses. It can be split in
two. The **leg network** is the one on which the controller nodes reach
the legs on the disk nodes. The **control network** is the one on which
`dnvctl`, the gateway, the worker, the cdc, etcd and the agents talk. An
agent's **control port** is the port of its `--grpc-address`, where the
gateway and the worker call it. An agent's **NVMe/TCP port** is the port
of its `--tr-addr` and `--tr-svc-id`. The machine's `dnv_tgt` of the
agent's role serves it. A dn agent's port is for the legs of its disk. A
cn agent's port is for the hosts and for the clones of other pools.
`dnv_tgt` takes its own commands on a local socket and listens on no other
port. nftables is the Linux firewall, and `nft` is its command. The CSI
driver is dnv's Kubernetes driver. Its **node plugin**, its **controller
plugin** with its two **copies**, and a **pod** are as in [A Kubernetes
machine is lost](#a-kubernetes-machine-is-lost).

When: before the first node of a cluster joins, and when you add a
machine, a host or a program, or change an address or a port.

The rule: hosts reach only the controller nodes' NVMe/TCP ports and the
cdc. Every other port of dnv sits on the back network, which no host can
reach or route to. dnv checks no caller of the gateway, the agents and
etcd, and no host beyond its NQN, so the network alone keeps hosts away
from them. A machine that reaches the gateway can change or delete any
pool. One that reaches an agent's control port can make the agent remove
what its node holds, or, on a disk node, admit to a pool's legs a host of
its choosing. A disk node's NVMe/TCP port admits to a pool's legs one host
NQN: the one of the pool's primary at its current term. That NQN is made
from the pool's ids and that term. So a machine that reaches the port and
claims that NQN can read and write the pool's raw legs there, the old
bytes of other pools included.

Who connects to whom:

| Who connects | To | The port, set by these flags of the listener | Where the caller reads the address | Network |
|---|---|---|---|---|
| A host, and the CSI node plugin on a Kubernetes node | the cdc | the cdc's `--tr-addr` and `--tr-svc-id`, 8009 by default | the host's own settings, such as those of nvme-stas, the host's discovery service; the driver's `--cdc-addresses` | host |
| A host, and the CSI node plugin | a controller node's NVMe/TCP port | the cn agent's `--tr-addr` and `--tr-svc-id` | the cdc's answer, which holds the address given to `dnvctl cn create --tr-addr --tr-svc-id` | host |
| The primary of a pool that clones a volume | the source: another pool's controller node, over the transfer it exports there, or any NVMe/TCP target | that controller node's NVMe/TCP port, or the target's | the clone's source addresses, given to `dnvctl clone create --src-tr-addr --src-tr-svc-id` and changed by `dnvctl clone set-tr` | host, or wherever the target is |
| The primary of a pool | a disk node's NVMe/TCP port, for each leg of the pool | the dn agent's `--tr-addr` and `--tr-svc-id` | the address given to `dnvctl dn create --tr-addr --tr-svc-id` | leg |
| `dnvctl`, and the CSI controller plugin | the gateway | the gateway's `--grpc-address` | their `--gateway-address`; for the CSI driver, the key `gatewayAddress` of `deploy/config.yaml` | control |
| The gateway and the worker | each agent's control port | the agent's `--grpc-address` | the node's address, given to `dnvctl dn create --addr` or `dnvctl cn create --addr` | control |
| The gateway, the worker and the cdc | etcd | etcd's client address | their `--etcd-endpoints` | control |
| Each etcd server | the other etcd servers | etcd's peer address | etcd's own settings | control |

What the table means:

- The addresses that nodes and hosts connect to are stored in the node
  records once, at `dnvctl dn create` and `dnvctl cn create`. No command
  changes them. A node's `--addr` is also its name. To move a node to
  another address, empty it, delete it and create it again ([Remove a
  node](#remove-a-node)). `--tr-addr` and `--tr-svc-id` of those two
  commands default to 127.0.0.1 and 4420, which fit one machine alone:
  give both on every create. A clone's source is the one address a
  command changes.
- A record's address may differ from the agent's own flags, as when a
  program that forwards the traffic sits between. dnv does not check that
  the two agree.
- No dnv program but the cdc has a default port. The worker and `dnvctl`
  listen on nothing.
- Only a pool's primary connects to its legs; a standby holds no
  connection to them until a failover makes it the primary. So every
  controller node that may hold a pool's cntlr must reach every disk node
  of the pool.
- A controller node exports to its hosts and to the clones of other pools
  from one NVMe/TCP port. So a transfer between two pools crosses the host
  network. The controller nodes of the cloning pool, any of which may hold
  its primary, must reach the NVMe/TCP ports of the source pool's
  controller nodes.
- A machine that runs the cdc is on the host network, where the hosts
  call the cdc. It is on the control network too, where the cdc calls
  etcd, even when it runs nothing else. A machine that runs the gateway or
  etcd is on the control network, and on the host network too when it also
  runs the cdc.
- No dnv program chooses the source address of a connection it makes, with
  one exception: a controller node's agent given `leg-src-addr` (a key of
  `dnv-agent-cn.yaml`, or `--leg-src-addr`). The node's connections to the
  legs' disk nodes, and to the controller nodes it copies a volume from,
  then leave from that address. The setting names no interface. The
  machine's routing table still picks the interface and, for every other
  connection, the network. On a machine on two networks, route each
  network through its own interface, or a leg's or a call's traffic can
  leave over the host network.
- `leg-src-addr` serves the legs and the clones alike. A controller node
  that copies a volume from another pool reaches that pool's controller
  nodes over the host network. It does so from the address `leg-src-addr`
  names, when it names one. Those nodes must then route back to that
  address, and a reverse-path filter on the way must let it through. Else
  leave the setting out on that node.
- With `leg-src-addr` set, each connection of the node to a leg or a clone
  source takes a local port of its own: one for each leg controller's
  admin queue and one for each of its IO queues. A node with many legs can
  run out of the kernel's local ports (28,232 by default): raise
  `net.ipv4.ip_local_port_range` there.
- A changed `leg-src-addr` applies to the connections the agent makes
  after its restart; a connection already made keeps its address, and no
  agent drops one to change it. `bdev_nvme_get_controllers` in a gather of
  the node shows each connection's source address as `host.addr`.

The risks a firewall does not take away:

- Anyone on the host network can pose as a host. A host is known by its
  NQN alone, and dnv checks no key. A machine that claims the NQN of a
  host, once it learns it, reaches that host's volumes on the controller
  nodes. It also gets that host's answer from the cdc: the names of its
  subsystems and the addresses of their controller nodes. The same holds
  for a transfer, which a controller node exports on the same port. A
  machine that claims an NQN the transfer lists reads the volume it
  exports ([the scope page](scope.md)). The promise does not cover that,
  so keeping tenants apart also needs hosts on which no tenant has root.
- All traffic is plain text. Whoever can read a network reads what
  crosses it: the volumes' data on the host and leg networks, and every
  desired state on the control network.
- A failure of the host network at the primary's controller node alone
  starts no failover: the worker reads the agents over the control
  network, never a host. See [A fault only a host
  sees](#a-fault-only-a-host-sees).
- A machine that runs both roles runs both `dnv_tgt`s on its addresses:
  the disk node role's on each dn agent's NVMe/TCP port, and the controller
  node role's on the cn agent's. Give each agent a port of its own. Put
  every dn agent's NVMe/TCP port in the set `refused` of step 3, and never
  the cn agent's, as [dnv on one machine](tutorial_all_in_one.md) does.
  The hosts then reach that machine's controller node and none of its
  legs.
- A program may be bound to every address of its machine, as with an
  address of `0.0.0.0` or none before the port. It then answers on each of
  them, IPv6 and a Kubernetes node's pod network addresses among them. A
  pod on another Kubernetes node reaches those with its own pod address,
  which a rule on the hosts' addresses does not catch. Bind each program
  to one address, on the network the table names.

How to confirm: step 7 below. From a host, a refused port times out, and
the table's counter shows the drops.

What dnv does alone: it sets no firewall rule and checks no address. A
node create is refused when the gateway cannot reach the agent. While a
table drops the gateway's packets, `dnvctl dn create` and `dnvctl cn
create` fail after about 10 seconds with error code DEADLINE_EXCEEDED.
The reason: `dnvctl` waits as long as its `--timeout`, 10 seconds at the
default, and that wait ends before the gateway's own. When the agent's
machine refuses the connection, or with a `--timeout` above 10, the
creates fail with error code ABORTED and "get dn size from" or "get cn
size from" in the text. The gateway's call of an agent waits up to 10
seconds.

On the leg network, the group's **mirror** is the layer on the primary
that writes every leg of a group and reads from a healthy one. It fails a
leg once an IO to it goes unanswered for the pool's leg deadline, 2
seconds at the default. It then serves on from the group's other legs. The
primary's connection to that leg tries again every second, and after 30
seconds it is given up. The cn agent's check read then tries the disk
node's listener. Once the listener answers, the agent asks the worker for
the pass that connects the leg again. The mirror then takes the leg back
and copies onto it what it missed.

Safe steps, as root. Take them on every machine that runs a dnv agent,
the gateway, the cdc or etcd. Take them also on every other machine with
one interface on the host network and one on the back network, such as a
Kubernetes node that runs a copy of the controller plugin. Take steps 5 to
8 on one machine at a time, and end step 8 on one machine before step 5 on
the next. A mistake in the sets, such as a range that holds the addresses
of dnv machines, then cuts one machine and not every node at once:

1. Give each listener one address on its network, from the table: the
   gateway's `--grpc-address`, each agent's `--grpc-address`, `--tr-addr`
   and `--tr-svc-id`, the cdc's `--tr-addr` and `--tr-svc-id`, and
   etcd's client and peer addresses.
2. Copy `deploy/nftables/dnv-filter.nft`, the example firewall table, and
   put the hosts' addresses in its sets `hosts4` and `hosts6`. List them
   one by one, or a range that only hosts use. A range may also hold an
   address from which another dnv machine or an etcd server connects, as
   the one subnet of a network that hosts and dnv share does. Such a range
   drops that machine's calls too. The rule by address refuses only the
   machines the sets name, so a machine left out of them passes it. Add
   each new host to them. On Kubernetes, a pod's connection to another
   machine may keep its pod address. Where it does, add the pod network's
   range too, but not on the machine that runs the gateway. The CSI
   controller plugin calls the gateway from its pod, so on that machine
   the range would drop its calls. There the network policy alone keeps
   the tenants' pods off (see the part on Kubernetes below). Where a
   program listens on IPv6, add each host's IPv6 addresses, its link-local
   one, which starts with fe80, among them. A host whose `ip -6 address`
   shows an address marked `temporary` may connect from an address that
   changes from time to time. No list of single addresses holds such an
   address. Put the host's whole prefix in the set instead, such as
   2001:db8:100::/64, when only hosts use that prefix.
3. Put in the set `refused` this machine's ports that hosts must not
   reach:
   - on a disk node machine, each dn agent's control port and NVMe/TCP
     port;
   - on a controller node, the cn agent's control port;
   - on a control-plane server, the gateway's port and etcd's client and
     peer ports.

   Never put a controller node's NVMe/TCP port or the cdc's port there.
   Some machines have none of these ports, such as one that runs only the
   cdc, or a Kubernetes node that runs a copy of the controller plugin but
   no agent, gateway or etcd. Such a machine keeps the set `refused` with
   no `elements` part. It is on two networks, so it still needs step 4.
4. Some machines are on two networks, such as a controller node, a machine
   that runs the cdc, or a control-plane server with one interface on the
   host network. On such a machine, also take the `#` away from the lines
   at the end of the file, and put in the names of the two interfaces.
   Linux takes a packet sent to any of its addresses on any of its
   interfaces. So these lines refuse the same ports to every packet that
   comes in on the host network's interface. They also forward nothing
   from the host network to the back network. Every machine on two
   networks needs the chain `forward` of those lines, even one with no
   port in `refused`. Without it, a machine on which `sysctl -n
   net.ipv4.ip_forward` prints 1, as on a Kubernetes node, carries to the
   back network the packets of a host that routes through it. A machine
   that must reach those ports, such as one that calls the gateway, then
   reaches them over the back network.
5. Read each pool's thresholds. They are the waits after which the worker
   reacts to a fault behind a cut. After `cntlr_unhealthy`, 600 seconds at
   the default, it replaces a cntlr. After `side_unhealthy` and
   `leg_unhealthy`, 600 and 1200 seconds, it repairs a leg with a full
   copy onto another disk node. `dnvctl --sp '<pool name>' sp get` shows
   them in `sp_conf.event_threshold`, where null or 0 means the default.
   When one of them is 60 seconds or less, stop here and ask for help, as
   When to stop says. On a disk node machine, then find the pools that a
   mistake there would make wait, as Steps that can lose data says. Stop
   their IO unless such a wait is acceptable, and start it again only
   after step 8 on that machine. Then start a timer that takes the table
   away again. With the timer, a mistake that cuts you off, or cuts one
   node from another, ends by itself before the worker replaces a cntlr or
   repairs a leg behind the cut:
   `systemd-run --collect --unit=dnv-filter-undo --on-active=5min --timer-property=AccuracySec=1s /usr/sbin/nft delete table inet dnv_filter`.
   A systemd timer runs up to its `AccuracySec` after its time, one
   minute by default. `AccuracySec=1s` makes it run within a second of its
   time. Keep the timer's time at least 30 seconds shorter than each
   pool's `cntlr_unhealthy`, `side_unhealthy` and `leg_unhealthy`. A
   health epoch stands until a check round finds the path working again.
   After the table goes, the worker connects to an agent again on its own
   backoff, up to about 12 seconds later. A primary's connection to a leg
   comes back within a second. After a cut longer than 30 seconds, that
   connection was given up. Then the cn agent's check read, once the disk
   node's listener answers it, asks the worker for the pass that connects
   the leg again. The mirror then copies onto the leg what it missed, and
   the worker reads the leg healthy at its next check round once that copy
   ends. The timer adds up to a second, and the worker counts whole
   seconds. `dnvctl cluster get` shows the cluster's `cntlr_interval` and
   `side_interval` under `cluster_conf.health_check_conf`. When one of
   them is above 2 seconds, keep the timer shorter by the larger of the
   two too. No run has measured these times. When the smallest threshold
   is under two minutes, make the tries of step 7 before the timer ends.
   Also make the read of step 7 at half the timer's time after the load,
   not a minute after it. With `--collect`, systemd forgets the timer and
   the service it starts once they have run, even when the delete failed.
   So this step can be run again later.
6. From the machine that runs `dnvctl`, run `dnvctl cluster get-status`
   and keep what it prints ([Read what is wrong](#read-what-is-wrong)).
   Then load the file, but only while the timer still waits:
   `systemctl is-active dnv-filter-undo.timer && nft -f dnv-filter.nft`.
   It prints `active` and loads the table. If it prints `inactive`, the
   timer has run already and nothing is loaded: start again at step 5.
   A second load replaces the table, and no other table changes. Never
   run `nft flush ruleset`: it also removes the tables of other programs,
   such as Kubernetes and docker.
7. From a host, try a refused port where something listens:
   `timeout 3 bash -c '</dev/tcp/<address>/<port>'; echo $?`. It prints
   124, since the table drops the packets. The same try from a machine of
   the back network prints 0. Make that try of each refused port of this
   machine from every machine that the table above names as its caller:
   - etcd's client port, from each machine that runs the gateway, the
     worker or a cdc;
   - etcd's peer port, from every other etcd server;
   - an agent's control port, from each machine that runs the gateway or
     the worker;
   - a dn agent's NVMe/TCP port, from every controller node that may hold
     a cntlr of a pool with a leg there;
   - the gateway's port, from the machine that runs `dnvctl` and from each
     machine that may run a copy of the controller plugin.

   Each must print 0, or 1 at once where nothing listens on the port yet,
   as on a dn agent's NVMe/TCP port before a pool has a leg there. Only
   124 shows that the table drops that caller. From a host, the same try
   of the cdc's port prints 0. So does that of a controller node's
   NVMe/TCP port once a subsystem of a pool with a cntlr there exists. An
   NVMe/TCP port listens only while a leg, a subsystem or a transfer uses
   it.
   `nft list table inet dnv_filter` shows the counter of the drops. A
   minute after the load, run `dnvctl cluster get-status` again: it must
   list nothing that it did not list before the load. The read shows a
   cut only on a path that dnv uses at that time, and it never shows a cdc
   that cannot reach etcd. So it does not take the place of the callers'
   tries. On a machine on two networks, `nft list chain inet dnv_filter
   forward` must show the drop line with the host network's interface
   after `iifname` and the back network's after `oifname`, as `ip
   address` names them. On a machine whose set `refused` is empty, that
   is the only check of its table, as it has no refused port to try.
8. Stop the timer once the cluster works: `systemctl stop
   dnv-filter-undo.timer`. If that prints `Unit dnv-filter-undo.timer not
   loaded`, the timer has run and taken the table away: start again at
   step 5. Then `nft list table inet dnv_filter` must print the table,
   or start again at step 5. The table does not survive a reboot. To
   load it at boot, first put the file you tested where the boot loads
   it from: `mkdir -p /etc/dnv && cp dnv-filter.nft
   /etc/dnv/dnv-filter.nft`. Then copy the kit's
   `deploy/systemd/dnv-filter.service` to
   `/etc/systemd/system/dnv-filter.service`, and run `systemctl
   daemon-reload` and `systemctl enable --now dnv-filter`. The unit loads
   `/etc/dnv/dnv-filter.nft`, the file step 6 loaded under the timer, at
   once and at every boot. At a boot it loads the file before the system's
   network services set the interfaces up, and so before any dnv program
   starts. An initramfs that sets the network up, as dracut's does on
   Ubuntu 26.04, gives the machine its address a moment earlier, while no
   dnv program runs. The dnv programs do not wait for the unit. A missing
   file only skips the unit, and a file that does not load fails it.
   Either way the node is open to the hosts. So after the next reboot,
   check that `systemctl status dnv-filter` reads active and that `nft
   list table inet dnv_filter` prints the table. After a change of the
   file, test the new file under a timer as in steps 5 to 7, and stop the
   timer as this step says. Then copy the file into `/etc/dnv` and run
   `systemctl reload dnv-filter`, which loads it the same way. `systemctl
   stop dnv-filter` deletes the dnv table alone, and `systemctl disable
   --now dnv-filter` removes it for good. Leave the nftables package's own
   unit off on every machine with this table. On Ubuntu its start and its
   reload load a file that empties the whole rule set first, dnv's table
   among them, and its stop empties it too.

On Kubernetes, the hosts are the Kubernetes nodes that run the tenants'
pods. The CSI node plugin runs on each of them, on the machine's own
network, and reaches the cdc and the controller nodes as any host does. On
k3s with its default network software, flannel, a pod's connection to
another machine leaves its node with the node's own address. So a firewall
on a dnv machine cannot tell a tenant's pod from the driver. Keep the
tenants' pods off dnv with the example network policy, a Kubernetes record
that limits where the pods of one Kubernetes namespace may connect ([Keep
other pods off dnv](tutorial_csi.md#keep-other-pods-off-dnv)).

The CSI controller plugin calls the gateway from the Kubernetes node its
pod runs on. So the gateway's port must be open to every node that may run
one of its two copies. Run those copies only on machines where no tenant
has root. Give each of those machines an address on the control network,
and let it reach the gateway there, as the machine that runs `dnvctl`
does. The reason: on a control-plane server on two networks, the lines of
step 4 drop a call to the gateway that comes in on the host network's
interface. A call from a copy on another machine then comes from that
machine's address on the control network. So keep that address out of the
sets `hosts4` and `hosts6`, even on a machine that is also a host. Each
machine that may run a copy is then on two networks, so take the safe
steps on it too, for the chain `forward` of step 4. Where a pod's
connection to another machine keeps its pod address, the call comes from
the copy's pod address instead. That is why step 2 keeps the pod network's
range out of the sets on the gateway's machine.

To keep the copies on those machines, give two or more of them a label, a
key and a value that Kubernetes keeps on a node: `kubectl label node
<node> <key>=<value>`. Then add a `nodeSelector` with that key and value
to `deploy/controller.yaml`, under `spec.template.spec`. A `nodeSelector`
is the field of a pod's settings that names the labels a node must carry
to run the pod.

Steps that can lose data: none loses a write acknowledged to a host. A
rule that refuses a path the table needs makes the fault of a cut network.
The table drops packets, so such a mistake shows as a wait, not as an
error. What it costs is failovers, waits and copies:

- A controller node cut from the control plane has its primaries failed
  over after the pool's `primary_unhealthy`, 4 seconds at the default,
  and two check rounds. The disk nodes then admit the new primary alone.
  The old primary's mirrors stop serving within the pool's lease, 4
  seconds at the default. The hosts retry on the new primary: a pause of
  some seconds. After `cntlr_unhealthy` the worker also replaces each
  cntlr on that controller node.
- A controller node cut from a disk node. A table on the disk node whose
  set `hosts4` or `hosts6` holds the controller node's address makes such
  a cut, and so does one with the two interface names of step 4 swapped.
  The primary's mirrors fail the legs on that disk node within the leg
  deadline. A group with another healthy leg serves on, and takes the leg
  back with a copy of what it missed once the cut ends. After
  `leg_unhealthy` the worker repairs the leg with a full copy onto another
  disk node. A group with no other healthy leg loses its last leg. That is
  every group of a pool of one leg a group, and a group whose other legs
  are out or still being copied onto. Then the pool's lease ends within
  one lease, the primary stops serving the pool, and the hosts' IO to
  every volume of the pool waits. The worker fails the pool over, and the
  new primary serves once it reaches the leg. A cut made at the disk node
  reaches every controller node, so the pool waits until the table goes.
- A disk node machine cut from the control plane has its sides' health
  epochs set. A leg the primary also reads failed is repaired after
  `side_unhealthy`. A failover meanwhile cannot have that disk node admit
  the new primary. So the new primary leaves those legs out, and a group
  whose newest copy is on them waits for them.

So start the timer of step 5 first, keep it at least 30 seconds shorter
than those thresholds, as step 5 says, and check at step 7 before it ends.
Before step 5 on a disk node machine, find the pools that a cut there
would make wait. `dnvctl dn get --addr <addr>` lists the sides of each of
its disk nodes. `dnvctl --sp '<pool name>' sp get` shows the pool's legs:
under `slice_list`, in each group of `meta_grp_list` and `data_grp_list`,
each leg's sides with their disk node's `addr_port`. It shows how many
legs a group has in `sp_conf.bdev_conf.redund_conf.redund_mirror.leg_cnt`.
A pool of one leg a group with a side there waits. So does a pool with a
group whose other legs are not healthy. To see that, run `dnvctl cntlr
inspect --id <primary cntlr id>`. Under
`cntlr_info.grp_id_to_mirror_info`, it shows each group's mirror with its
`slot_list`. A leg is healthy when its slot, found by its `leg_id`, reads
`MIRROR_SLOT_STATE_HEALTHY`. Stop the users of those pools' volumes on
every host, or load the table there only when such a wait is acceptable.
Start that IO again only after step 8 on that machine.

When to stop: after a load, one of these happens:

- a host's IO stalls;
- a caller's try of step 7 prints 124;
- `dnvctl cluster get-status` fails, as it does after about 10 seconds
  with error code DEADLINE_EXCEEDED when the table drops its packets, or
  it lists something new ([Read what is wrong](#read-what-is-wrong));
- a node create fails as above.

Then delete the table at once, `nft delete table inet dnv_filter`, and
stop its timer, `systemctl stop dnv-filter-undo.timer`. Check the sets
against the list of who connects to whom above. On a machine on two
networks, also check the two interface names of step 4 against `ip
address`. Then start again at step 5. Also start again at step 5 when the
timer ran before step 8, as steps 6 and 8 show. The table is then gone or
never loaded, and a try of step 7 made after that shows nothing. Do not go
on past the read of step 5 while a pool's `cntlr_unhealthy`,
`side_unhealthy` or `leg_unhealthy` is 60 seconds or less. A timer 30
seconds shorter then leaves too little time for step 7, or none. Ask for
help. A value of 0 there means the default, as step 5 says.

Tested: no suite loads this table or runs these steps. The suites run
every node of a cluster as processes on one test machine, each on a
loopback address of its own, and cut paths with tables of their own. A Go
test holds the kit's unit to loading `/etc/dnv/dnv-filter.nft` before the
network comes up, and to deleting the dnv table alone. The end-to-end
suite's react case cuts every leg of a group from the primary for seconds
at a time under a host's writes. Its cutoff case stops a primary's agent,
which the worker then reads as a controller node cut off the control
plane. The two cases check what such cuts do, the failovers and the waits
above, with no write failed and none lost. The cutoff case also cuts a
primary's controller node from the disk nodes alone, while the standby
still reaches them, on a pool of up to four slices. The standby takes the
role during the cut, no write fails and none is lost.

The timer's behaviour comes from checks by hand outside any suite. They
ran on systemd 255, the version of Ubuntu 24.04, with a user's own units
(`systemd-run --user`). After a failed delete, a new timer of the same
name starts. A timer of one second runs after 50 seconds at the default
accuracy, and one of three seconds with `AccuracySec=1s` runs after four
seconds. Once a timer has run, `systemctl is-active` prints `inactive` and
`systemctl stop` prints `Unit ... not loaded`.

Not tested:

- the lines for a machine on two networks and a route through a controller
  node;
- a set `refused` with no `elements` part;
- a refusal over IPv6;
- a pod network whose connections to other machines keep their pod
  address;
- the load at boot;
- the node selector of the controller plugin.

## The cluster's capacity

`dnvctl cluster get-capacity` says what pools of one shape can still be
made in a cluster, and which limit the cluster reaches first. The shape is
the number of legs of a group, `--leg-cnt`, from 1, no redundancy, to 3;
the number of cntlrs of a pool, `--cntlr-cnt`; and its number of slices,
`--slice-cnt`. A flag left out takes what a pool create takes: two legs a
group, as `dnvctl sp create` makes with no `--legs`, two cntlrs and one
slice. A `--leg-cnt` of 0 takes the legs of the cluster's own settings,
and a count of 0 the default. `--max-data-groups` names the most data
groups a slice of those pools may grow to. That number sizes their
metadata group. Left out, or 0, it takes the cluster's own, as a pool
create with no `--max-data-groups` does too. If your pools name their own
`--max-data-groups`, give the same number here. The answer is under
`space`, and its `max_data_groups` is the number it was computed for. The
CSI driver gives Kubernetes the same answer for a storage class. A storage
class is the Kubernetes record that names the cluster, the legs of a group
and the cntlrs of each volume's pool. The driver asks with the class's
legs and cntlrs, one slice and 16 data groups. That is the most data
groups it gives a volume's pool.

A slice of a pool takes two groups at its create. The first is a
**metadata group**. It holds the records of the slice's store, the layout
that keeps the slice's part of every volume. It is sized for the most data
groups the slice may grow to ([A pool's space](#a-pools-space)). The second
is a first **data group** of `--init-ext-cnt` extents, which holds the
volumes' data. Every leg of a pool is on a disk node of its own. So a pool
needs as many disk nodes as it has legs: the legs of a group times twice
its slices.

A controller node has a budget: the most pool space its cntlrs may serve.
The budget is given in bytes to `--capacity` of its cn agent. It is read
once, when the node is created. Every cntlr of a pool, the primary and each
standby alike, takes the size of all the pool's groups from the budget of
its controller node. So the budgets of the controller nodes, divided by the
number of cntlrs of a pool, bound the pool space the cluster can hold,
whatever its disks hold. A cn agent started with no `--capacity`, or with
0, gives its node the largest budget, 64 TiB.

A disk node gives the cluster its disk less one extent. The disk's first
extent holds the records of the disk node's own store. That store is the
layout `dnv_tgt` keeps on the disk of the sides it carves out of it.

When: before you make pools or Kubernetes volumes in a cluster; when a pool
create is refused for want of room; when a Kubernetes claim waits for
capacity; when the worker skips an auto-grow. A claim is the request for a
volume of a size from a storage class.

Symptoms:

- `dnvctl sp create` fails with RESOURCE_EXHAUSTED, and the text says
  "no controller node with ... free extents" or "disk nodes with ... free
  extents in distinct locations".
- A Kubernetes claim of a storage class with `volumeBindingMode:
  WaitForFirstConsumer` waits. `kubectl get csistoragecapacities -A` shows
  its class a `maximumVolumeSize` below the claim's size. The scheduler
  compares the claim with that field, which the CSI driver always sets. The
  scheduler is the Kubernetes program that chooses the machine where the
  claim's user runs. A class with `Immediate` binding, as
  `deploy/storageclass.yaml` has, never waits on capacity: a create that
  does not fit is refused instead.
- The worker's log has a `reaction skipped` line for an auto-grow with the
  reason `cn free_ext_cnt too low`: a controller node of the pool has no
  budget left for the new group. `dnvctl cluster get-status` lists a row
  "grow refused" for the slice too ([A pool's space](#a-pools-space)).

How to confirm: run `dnvctl cluster get-capacity --leg-cnt 2 --cntlr-cnt 2
--slice-cnt 1`, with the shape of the pool you want. In `space`:

- `limit` is the limit the cluster reaches first, checked in this order:
  - `CAPACITY_LIMIT_POOL_CEILING`: the cluster holds the most pools it can,
    4096, the pools being deleted included (`pool_cnt`).
  - `CAPACITY_LIMIT_CN_COUNT`: fewer controller nodes can take a new cntlr
    than the pool has cntlrs.
  - `CAPACITY_LIMIT_DN_COUNT`: fewer disk nodes can take a new leg than
    the pool has legs.
  - `CAPACITY_LIMIT_DN_LOCATIONS`: there are disk nodes enough, but in too
    few locations, since a location holds at most one leg of each group
    ([Choose a node's location](#choose-a-nodes-location)).
  - `CAPACITY_LIMIT_DN_SPACE`: the free space of the disks is the limit.
  - `CAPACITY_LIMIT_CN_BUDGET`: the budgets of the controller nodes are the
    limit.
- `placeable_bytes` is the group space, one copy of the data, that pools
  of this shape can still get, the metadata groups included. It is 0 when
  one of the first four limits is reached. A location gives each group at
  most one leg, so a disk node with far more free space than the others
  adds only what the others can pair with it.
- `largest_init_ext_cnt` is the largest first data group, in extents, that
  a new pool of this shape is sure to get. That holds when every disk node
  has a location of its own. An `--init-ext-cnt` of `dnvctl sp create`
  above it can be refused. Where a location holds several disk nodes, a
  create below it can still be refused, and a second try can place it.
- `dn_raw_bytes` is the whole space of the disk nodes, `dn_charged_bytes`
  the space their legs take, and `dn_free_bytes` the free space of the disk
  nodes that can take a new leg. `cn_raw_bytes`, `cn_charged_bytes` and
  `cn_free_bytes` are the same for the budgets of the controller nodes.
  The free space of some nodes is in the whole space only, not in the free
  space. These are a disabled node, a node with a health epoch, and a disk
  node whose store is not reported yet. So is a node that holds the most
  sides or cntlrs it can, 1024 sides on a disk node. Their free space is
  the whole space less the space taken less the free space.

Beside `space`, the reply's `addr_port_to_dn` and `addr_port_to_cn` list
each node's record: its location, whether it is disabled, its health
epoch, its extents and how many sides or cntlrs it holds.

The answer is an estimate, read from the records of the nodes. A side that
a disk node has not made yet counts as used. So do a repair's or a
migration's new leg and a side the worker has not taken away yet. Every
leg of a pool needs a disk node of its own. So when a few disk nodes hold
most of the free space, pools of small groups use up the disk nodes before
the space. Then fewer bytes fit than `placeable_bytes`. A pool may name its
own `--md-ratio`, or a `--max-data-groups` other than the one the answer
was asked for. Such a pool gets a metadata group of another size than the
answer counts. Sometimes no pool of the shape fits at all: fewer
controller nodes than the pool has cntlrs, or too few disk nodes, have
room for even the smallest pool. Then `placeable_bytes` and
`largest_init_ext_cnt` are 0, and `limit` names the side that has no room.

What dnv does alone: nothing adds space and nothing changes a budget.
Auto-grow adds a data group to a slice while there is room for it: a disk
node in each of enough locations, and every controller node of the pool,
must have room. When they have none, the worker skips the grow, logs it,
and goes on with its other reactions. A write may need a new cluster of a
slice whose data space is used up. While the pool can still grow, the
slice holds that write for the pool's gate hold at most. It fails the
write with the NVMe status Capacity Exceeded when the hold ends first, or
when the slice cannot grow any more ([A pool's space](#a-pools-space)).

Safe steps:

1. For `CAPACITY_LIMIT_DN_SPACE` and `CAPACITY_LIMIT_DN_COUNT`, add disk
   nodes.
2. For `CAPACITY_LIMIT_DN_LOCATIONS`, add disk nodes in locations the
   cluster has few of, on other machines ([Choose a node's
   location](#choose-a-nodes-location)).
3. For `CAPACITY_LIMIT_CN_COUNT` and `CAPACITY_LIMIT_CN_BUDGET`, add
   controller nodes, their cn agents started with the `--capacity` you want
   or with none for the largest budget. No command changes the budget of a
   controller node that exists. A node gets another budget only once it is
   emptied and deleted, as [Remove a node](#remove-a-node) says. Then it is
   created again, with its cn agent started anew, with no local files and
   the `--capacity` you want.
4. Make the pool with fewer cntlrs, fewer legs or fewer slices, if the
   shape that fits is one you can use: run the command again with that
   shape first. A pool of one leg a group keeps one copy of its data.

Steps that lose data: deleting a pool or a volume to make room deletes its
data. A deleted pool still counts toward the pool ceiling, and its space
stays taken, until the worker's drain of it ends.

When to stop: the answer shows free space for the shape, `limit` is
`CAPACITY_LIMIT_DN_SPACE` or `CAPACITY_LIMIT_CN_BUDGET`, and every create
of a pool of that shape is still refused. Ask for help.

Tested: the Go tests of the answer on hand-made node records, and of the
gateway's read, its refusals and its check of the cluster's stored
settings. The gateway suite checks the answer over its fake nodes before
and after its pool is made. The csi suite checks that the capacity
Kubernetes shows for its storage class is the gateway's answer. The
end-to-end suite's setup checks that each disk node's whole space is its
image file less one extent, every extent of it free before the pool.

## A pool's space

Words: a slice's **store** is the layout on the pool's primary that holds
the slice's part of every volume of the pool. It is laid over the slice's
groups. It gives a volume a **cluster**, its unit of space, when a host
first writes there. A cluster is 1 MiB at the default (`dnvctl sp create
--store-cluster-size`). The store zeroes the cluster first, so a volume
never reads what an earlier one left. Its **metadata pages**, 4 KiB each,
hold its records of which clusters each volume and snapshot uses. They lie
in the slice's metadata group, in a region sized at the pool's create. The
size is for the most data groups the slice may grow to
(`--max-data-groups`, 4 at the default), at the pool's metadata ratio
(`--md-ratio`, 10 pages for each 100 clusters at the default). That region
never grows: a grow adds data groups alone.

A volume is never larger than its pool can grow to. That ceiling is the
pool's slices times the most data groups a slice may hold times the data
size of a slice's first data group. `dnvctl td create` refuses a larger
size, INVALID_ARGUMENT with "can ever hold", and the message names the
three numbers. The reason is memory: the primary's `dnv_tgt` keeps 8 bytes
for each cluster of a volume's size, written or not ([Prepare a
node](#prepare-a-node)). For a larger volume, make a pool with a larger
`--max-data-groups`, which raises the ceiling. A pool's most data groups
are fixed at its create. A snapshot takes its origin's size and is not
refused for it.

`dnvctl sp inspect` shows how full the stores of a pool are, as the pool's
primary last read them. It shows this beside the space the pool's records
give it, and how far its volumes overcommit it.

When: a host's writes to a volume of the pool fail with "No space left on
device"; before you make more volumes or snapshots in a pool; when the
worker skips an auto-grow of the pool; when `dnvctl cluster get-status`
lists a row of a slice's store.

Symptoms:

- A host's writes to a volume pause, for up to the pool's gate hold on
  each try. Every IO of that volume pauses with them, reads too. Then the
  writes fail with the NVMe status Capacity Exceeded. Linux reports it as
  ENOSPC, "No space left on device", once a Linux host has sent a write
  again five times. No path fails. The store has no free cluster and its
  grow has not landed in time. The store may be unable to grow any more:
  its slice is at its most data groups, auto-grow is off, or its data
  groups already hold what the volumes can use. Or it may have no free
  metadata page. Then the writes that need space fail at once. In a pool of
  several slices of which others can still grow, the first such write
  fails after about a second.
- `dnvctl cluster get-status` lists `slice <slice id> store` with `space`
  and one of these texts. The first is "no free cluster of ...: a write
  that needs a new cluster waits for a grow for the pool's gate hold, then
  fails with Capacity Exceeded". The second is "... of ... metadata pages
  used: the store's metadata region does not grow, so its volumes and
  snapshots cannot outgrow it". Or it lists the slice's store with `grow`
  and a text that starts "grow refused" or "grow waits".
- The worker's log has a `reaction skipped` line for an auto-grow of the
  pool.
- A create of a volume or a snapshot of the pool fails while the pool has
  free clusters: its stores' metadata pages are used up.

How to confirm: run `dnvctl sp inspect`. Beside `space`, the reply's
`applied_revision` is the revision the primary's agent held when it made
its reading. `obs_age` is the age of that reading, `null` while the agent
holds no reading. In `space`:

- `slice_list` has one entry for each slice. `data_grp_cnt` is its data
  groups, and `data_bytes` the data space they give its store. When `read`
  is true, the entry holds the store's figures as the primary last read
  them. `store_data_bytes` and `used_data_bytes` are the store's data
  clusters and its clusters in use, in bytes. `store_meta_bytes` and
  `used_meta_bytes` are the same for its metadata pages. When `read` is
  false, the primary's report gives no reading of that store. Either the
  store is not built yet, or it does not load ([A store that does not
  load](#a-store-that-does-not-load)), or the primary's agent has no
  reading of the cntlr yet. In the last case every slice is unread, the
  reply's `applied_revision` is 0 and its `obs_age` is `null`. Then the
  agent is starting, as right after its restart, or it does not hold the
  cntlr yet, as right after the pool's create. Right after a failover the
  new primary has not built the stores yet: its slices are unread while
  `obs_age` is not `null`. Run the command again a little later.
- `td_cnt` and `virtual_bytes` are the pool's thin devices, snapshots
  included, and their sizes added up. `overcommit_pct` is `virtual_bytes`
  over `data_bytes`, in percent: above 100, the volumes can be given more
  data than the pool holds.
- `footprint_ext_cnt` is the extents of all the pool's groups, which each of
  its cntlrs takes from the budget of its controller node ([The cluster's
  capacity](#the-clusters-capacity)).

`dnvctl cntlr inspect --id <primary cntlr id>` shows the same reading
under `cntlr_info.slice_id_to_store_info`, in clusters and pages:
`free_clusters` of `total_data_clusters`, and `used_md_pages` of
`total_md_pages`. Each slice's row under `cntlr_info.slice_id_to_store`
reads `RES_STATUS_OK`. Its reason is `RES_REASON_NO_SPACE` while the store
has no free cluster, and `RES_REASON_MD_PAGES_LOW` once 80 percent of its
metadata pages are in use. Neither is an error, so neither sets a health
epoch or moves the primary.

What dnv does alone:

- Auto-grow: once the clusters in use of a slice's store reach the pool's
  `low_water_mark_pct`, the worker adds one data group to the slice. The
  mark is 50 percent at the default. `dnvctl sp get` shows it under
  `sp_conf.bdev_conf.store_conf`; above 100 turns auto-grow off. The new
  group has the size of the slice's first data group. The worker starts at
  most one grow of the pool at each of its passes, and no grow of a slice
  while the slice's last grow has not landed. The disk nodes make the new
  sides. The primary builds the group's mirror over them and grows the
  store into it, under the hosts' IO. The worker grows no slice that holds
  the most data groups its store can take. It grows none whose data space
  already holds every volume of the pool whole, with one more copy for
  each snapshot. When no disk node in enough locations, or no budget of a
  controller node of the pool, has room, it skips the grow, logs it, and
  tries again at its next pass.
- A write may need a new cluster of a store with no free cluster. While
  the pool can still grow, that write waits in the namespace's gate,
  together with every IO of the namespace. It waits up to the pool's gate
  hold on each try. A grow that lands in time lets the IO go on, with
  nothing else to do. When the hold ends first, the write fails with
  Capacity Exceeded. Where the store cannot grow any more, the write fails
  at once. In a pool of several slices of which others can still grow, the
  first such write fails after about a second. The clusters its volumes
  hold keep serving.
- When the metadata pages run out, the store refuses a new volume or
  snapshot. It also fails with Capacity Exceeded each write that needs a
  new page of records, while clusters may still be free. Nothing grows the
  metadata region. The status read warns from 80 percent in use. At the
  defaults a slice holds a few tens of snapshots of a volume the size of
  the pool ([the scope page](scope.md)).
- A host's discard, as `fstrim` sends, frees a cluster of the store only
  where it covers the whole cluster. It frees none in a volume that has
  been snapshotted, since its snapshot keeps every cluster it shares.

Safe steps:

1. Give the cluster room for auto-grow: [The cluster's
   capacity](#the-clusters-capacity) says which limit it reaches and what to
   add.
2. Grow a slice by hand: `dnvctl sp grow-slice --slice <slice id> --ext 1`,
   with the slice id of `slice_list`, adds a data group. Any `--ext` above
   0 asks for a data group. The new group always takes the size of the
   slice's first data group, whatever number you give. `--dn-black` and
   `--dn-white` steer its disk nodes. The gateway refuses a grow with
   FAILED_PRECONDITION while the pool's level is `NO_STORE` or below
   ([Change a pool's level](#change-a-pools-level)). It refuses the same
   way a grow of a slice that holds the pool's `max_data_groups` data groups
   already. It refuses it too while a group grown on that slice earlier
   still waits for its disk nodes to make its sides: a group grown over it
   would wait behind it for ever. It refuses a grow with RESOURCE_EXHAUSTED
   when no disk nodes in enough locations, or no budget of a controller
   node of the pool, has room.
3. A grow that waits: a group grown on the slice may wait for a disk node
   to make its new side. Once it has waited longer than the pool's
   `side_unhealthy`, the status read lists a row "grow waits: data group
   ... has a leg with no side ready". A disk node makes a side at once, so
   a wait means it cannot: its agent or its `dnv_tgt` does not answer, or
   its store does not load. No other grow of the slice runs meanwhile. When
   that disk node carries a health epoch, the worker takes the group back
   by itself. Otherwise take it back:
   `dnvctl --sp <pool> sp withdraw-grow --slice <slice id> --grp <group id>`,
   the group the row names. The gateway refuses this at the level
   `NO_STORE` or below. It refuses it for the slice's first data group,
   which is never taken back, and for any group but the newest. It refuses
   it for a group whose mirror the primary has made, or whose every side is
   made, since the store may hold data there. It also refuses it for a
   group with a repair, a migration, a forced-start mark or the
   operator-in-charge flag: end that first, or clear the flag. The next
   grow then runs again.
4. Writes that pause, then fail with Capacity Exceeded, while the store has
   no free cluster: grow the slice, by step 1 or 2. A host's writes work
   again as soon as the store has grown. A write that waits in the gate
   then goes on by itself; the host need do nothing but write again.
   Discards of the space the hosts' file systems free, as `fstrim` on a
   mounted file system, free clusters too, in volumes with no snapshot.
5. Metadata pages running low: no grow helps. Delete the snapshots and
   volumes you do not need, since each holds metadata pages. Or move
   volumes to a new pool made with a larger `--md-ratio` or
   `--max-data-groups` ([Move a volume to another
   pool](#move-a-volume-to-another-pool)).

Steps that lose data: deleting a thin device or a snapshot to free clusters
or metadata pages deletes its data. A write that failed with Capacity
Exceeded is not on the volume: an application that does not write it again
has lost it.

When to stop: a slice stays unread, run after run, while the pool is built
and the agent has a reading of the cntlr (`obs_age` is not `null`). Or the
store's row reads `RES_STATUS_ERROR` ([A store that does not
load](#a-store-that-does-not-load)). Or writes still fail with Capacity
Exceeded after a grow that landed, the store showing free clusters and
free metadata pages. Ask for help.

Tested: the lab suite of `dataplane/` runs the agents and `dnv_tgt` on one
test machine, with a scripted worker in place of the gateway and the
worker. Its `no_space` case fills a store. A write to a new cluster waits
for the pool's gate hold and then gets Capacity Exceeded. The same write
waits for a grow and then works. A store at its slice's ceiling answers
within about a second. With every slice at its ceiling, a write gets
Capacity Exceeded at once and ENOSPC on a Linux host, while an overwrite
still works. Its `auto_grow` case grows each slice by one data group per
mark crossed under running loads. It refuses the grow past the pool's most
data groups, and warns of metadata pages only past the mark. Its `growth`
case grows a slice under loads. The end-to-end suite's react case, stage
02, fills a slice's store past its mark and past its end. It checks that
the writes past the end wait in the gate and none fails, and that the
worker adds exactly one data group. Its ops case, stage 02, grows a slice
with `dnvctl sp grow-slice` under a host's load. Its setup reads `dnvctl
sp inspect` after a host writes its pattern. The Kubernetes suite's `fill`
case writes a fresh volume whole in one pass while its pool grows, with no
error. The gateway suite checks `dnvctl sp inspect` and the status read's
rows of a full store over a fake agent. The suite of the store's own code
in `dataplane/` checks that a store whose metadata pages run out fails the
write with Capacity Exceeded. It also checks that the store loses no write
it acknowledged. Step 3: the gateway's Go tests cover the refusals of a
grow, `dnvctl sp withdraw-grow` and the row of a grow that waits, on
planted records. The dnvctl suite sends the command to a fake gateway. No
suite takes back a group that waits on a real disk node.

## A store that does not load

Words: dnv keeps two kinds of store. A slice's **store** is the layout on
the pool's primary that holds the slice's part of every volume ([A pool's
space](#a-pools-space)). Its records lie in the slice's metadata group, on
the pool's legs. A disk node's **store** is the layout the disk node keeps
on its disk, in which each side is a fixed run of the disk's extents. A
store **loads** when `dnv_tgt` reads its records from the disk. A slice's
store loads each time a primary builds the pool, as at a failover, a start
of the controller node's `dnv_tgt` or a level stepped back. A disk node's
store loads each time the disk node machine's `dnv_tgt` starts. dnv never
makes a new store over one that does not load, since that store may hold
the data. Nothing in dnv repairs a store's records, and there is no
offline checker of a store. A store's first block may name a layout that
cannot be used, such as a cluster size of zero, or parts that overlap or
lie past the end of the store. Such a store reads as no valid store, as
damaged records do.

### A slice's store

Symptom: the hosts' IO to every volume of the pool waits, and no error
reaches them. A volume is spread over every slice of its pool, and the
primary serves a volume only once each of its slices is built. `dnvctl
cluster get-status` lists the object `slice <slice id> store` with
`row/error/store_load_failed`, and a `health` line for the primary.

Confirm: in `dnvctl cntlr inspect --id <primary cntlr id>`, the slice's
row under `cntlr_info.slice_id_to_store` reads `RES_STATUS_ERROR` with the
reason `RES_REASON_STORE_LOAD_FAILED`. Its details say what the load
found. Either the store's records on the legs are not valid: `dnv_tgt`
found no valid store, a layout of another kind, or a store record with no
valid name, and the details hold its answer. Or the slice's layout holds a
store of another name: the details name it, `holds store <name>: not
served`. `dnvctl sp get` shows the slice's `store_created` true. Two other
states are not this case. The first is a row `RES_STATUS_ERROR` with no
reason. A load that did not end in its time gives such a row, for example.
That time is 60 seconds and one millisecond for each metadata page of the
store. So does a load `dnv_tgt` refused for another cause, such as a load
still running, a lack of memory or a device error. The second is a row
`RES_STATUS_PENDING`, a store that waits for its groups. That happens, for
example, when a group's mirror does not start for want of its legs, which
the [forced-start guide](#the-forced-start-guide) reads.

What dnv does alone: the primary tries the load again each time it gets a
new desired state of the pool, and each time its agent starts. It never
makes a store over the one that does not load. The worker sets the
primary's health epoch but moves no role for this row. Every controller
node would load the same store from the same legs, so neither a failover
nor a cntlr replacement can help. The worker logs `reaction skipped` with
the reason `shared_state` at each pass. A row with no reason is different,
as for a load that did not end in its time, or one refused for another
cause. To the worker it is the primary's own fault. The primary's
report names the row, so the worker sends the pool's desired state again
at its next check round, and the load is tried again. Once the primary's
health epoch is as old as the pool's `cntlr_unhealthy`, 600 seconds at the
default, the worker fails the pool over. The new primary then loads the
store again. A primary whose store does not load never reports its pool
built, and the worker sends it the desired state at every round. So the
shorter `primary_unhealthy` does not apply.

Safe steps:

1. Read the row's details, and check the slice's groups in the same
   reply. Under `cntlr_info.grp_id_to_mirror_info`, the mirror of each
   group of the slice reads `MIRROR_STATE_RUNNING`. Check the metadata
   group's mirror first: it holds the store's records (`meta_grp_list` of
   the slice in `dnvctl sp get`).
2. Have the primary try the load once more: send the pool's level again,
   `dnvctl sp set-level --level <the level>`, with the level `dnvctl sp
   get` shows as `sp_conf.sp_level`. It changes nothing but the pool's
   revision, and the primary builds the pool anew at that revision. Wait
   until `dnvctl cntlr inspect --id <primary cntlr id>` shows
   `applied_revision` at least the `sp_rev.revision` of `dnvctl sp get`.
3. When the slice's row reads `RES_STATUS_OK`, the store loaded: the
   hosts' IO goes on by itself, and the worker clears the primary's health
   epoch at its next check round.

Steps that can lose data: none of the steps above writes anything.
Deleting the pool, its volumes or its legs loses data. So does a forced
start of the slice's metadata group from an older leg, which can make the
store load with older records. It loses the volumes, snapshots and
clusters made since that copy ([the forced-start
guide](#the-forced-start-guide)).

When to stop: the row reads `RES_REASON_STORE_LOAD_FAILED` again after
step 2, or a group of the slice does not run. Keep the pool and its legs as
they are, and ask for help.

### A disk node's store

Symptom: a disk node's sides are not exported, so the primaries fail its
legs. `dnvctl cluster get-status` lists the disk node with a `health`
line, its sides with health epochs, and the primaries' rows of its legs.

Confirm: `dnvctl dn inspect --addr <addr>` shows the store's row,
`dn_info.lvstore_info`, `RES_STATUS_ERROR`, with `dnv_tgt`'s answer in its
details, while `dn_info.disk_info` reads `RES_STATUS_OK`. A disk row in
error is another case: the agent then looks for no store at all, unless
the row's details start `probe: `. That row says only that the agent's
last read of the disk's first block failed, and the agent still judges
and loads the store ([Read a node's state](#read-a-nodes-state)).

What dnv does alone: the agent tries the load again at each new desired
state of the node and at each of its starts. Once the disk node has
reported its store, which the cluster records, the agent never makes a
store on that disk again, whatever the load answers. The worker repairs
each of the disk node's legs onto another disk node, in every group that
keeps another healthy leg. It does so once the leg's side has been
unhealthy for the pool's `side_unhealthy`, 600 seconds at the default. The
primary copies onto the new leg the parts of the group that hold data,
read from the group's healthy legs. A group with no other leg, as in a
pool of one leg a group, waits for the disk node.

Safe steps:

1. Read the machine's kernel log, `dmesg`, for errors of the disk's
   device, or of the file system under an image file.
2. Restart the disk node's agent, which touches no IO, `systemctl
   restart dnv-agent-dn@<instance>`: its start loads the store again.
3. A disk that fails: let the repairs move the legs, and replace the disk
   node, as [Replace a dead disk node](#replace-a-dead-disk-node) says.

Steps that can lose data: a new store made on the disk loses every side
the disk holds. [Reuse a disk from an old
node](#reuse-a-disk-from-an-old-node) makes such a store. The lost sides
include the only copy of each group of a pool of one leg a group, and of
each group whose other legs died.

When to stop: a pool of one leg a group has a side on the disk node, or a
group's other legs are not healthy. Or the disk shows no fault and the
store still does not load. Ask for help.

Tested: the cn agent's unit tests run against a stand-in `dnv_tgt`. They
check that a created slice whose load says its store is not valid reads
`RES_REASON_STORE_LOAD_FAILED`. They check that one refused for another
cause, a load still running among them, reads an error with no reason
that is tried again. They check that neither is ever made again. The dn
agent's unit tests check that a disk node's store is never made again once
its disk node has reported it. The worker's unit tests check that a row
with the reason moves no role, and that one with no reason is the
primary's own. The gateway suite checks the status read's row over a fake
agent. The lab's `metadata_damage` case damages a slice store's super
block on every leg of its metadata group on a real `dnv_tgt`. The new
primary's load fails with `RES_REASON_STORE_LOAD_FAILED`, and nothing is
created over it. The store loads and serves again once the bytes are
restored. Its `non_destructive_create` case does the same to a disk node's
store. No suite runs these steps, or damages a store other than at its
super block.

## Change a pool's level

Words: a pool's **level** steps from `READWRITE` down to `DISABLE`. Each
step keeps what the steps before it switch off:

- `READONLY`: the primary fails every write to the pool's volumes with an
  IO error, discards and Write Zeroes among them, and reads work. A
  controller node that has not yet applied the level keeps serving writes
  until it does.
- `NO_CLONE`: the clones of the pool copy nothing more; a clone's volume
  still reads from its source what it has not copied.
- `NO_STORE`: the primary takes the slices' stores and the volumes away.
  The namespaces stay exported, and the hosts' reads and writes wait, with
  no error, on a path the primary marks inaccessible, until the level steps
  back. The groups' mirrors still run. At this level and every level below
  it the worker runs no reaction for the pool: no failover, cntlr
  replacement, leg repair or auto-grow, and no scrub. The scrub is the
  compare of a group's legs that the worker asks for every 30 days at the
  default.
- `NO_MIRROR`: the primary stops the groups' mirrors. Its connections to
  the legs stay.
- `NO_MIGRATION`: the same as `NO_MIRROR`.
- `NO_SIDE`: the disk nodes export no side, and the primary drops its
  connections to the legs.
- `DISABLE`: only the sides' disk space stays, with each disk node's
  record of the pool's fence, the host it admits to the pool's legs. Every
  cntlr of the pool, the primary and each standby, removes the pool's
  subsystems and namespaces. So the hosts' connections to them end and
  their reconnects are refused. At the levels from `NO_STORE` down to
  `NO_SIDE`, the hosts' IO waits on a path. This level leaves the hosts no
  path.

When: before a forced start
([Before every forced start](#before-every-forced-start)), to stop a
pool's hosts from writing while you read it, or to take a damaged pool apart
in stages.

How to confirm the level: `dnvctl sp get` shows it as `sp_conf.sp_level`.
`dnvctl cluster get-status` lists a `pool` line for any level below
`READWRITE`. Its text is "level SP_LEVEL_<name>: writes to its volumes
fail", and from `NO_STORE` down it adds ", and the worker runs no reaction
for the pool". The line does not say that from `NO_STORE` down to
`NO_SIDE` the hosts' writes and reads wait rather than fail. Nor does it
say that at `DISABLE` the hosts lose their paths. The primary has applied
the level when `dnvctl cntlr inspect --id <primary cntlr id>` shows
`applied_revision` at least the pool's `sp_rev.revision`. Each row the
level takes away then reads `RES_STATUS_MISSING` with the reason
`RES_REASON_SP_LEVEL`. From `NO_SIDE` down, `dnvctl sp inspect-side --id
<side id>` shows each side's export missing on its disk node.

What dnv does alone: the worker sends the new level to every cntlr and side
of the pool. Nothing else changes, and no timer moves the level back. The
gateway refuses some calls at some levels. From `NO_STORE` down, it
refuses `dnvctl sp grow-slice` and `dnvctl sp withdraw-grow`. From
`NO_MIRROR` down, it refuses `dnvctl repair create`, `dnvctl migr create`
and `dnvctl group force-start` (but its `--cancel`): no mirror runs there
for them to act in. `dnvctl group inspect` reads the group at every level.
From `NO_MIRROR` down its dry run, with `--leg`, answers that a start is
refused at that level. `dnvctl repair finish`, `repair cancel` and `repair
abort`, and `dnvctl migr finish` and `migr cancel`, run at every level.
But from `NO_MIRROR` down no mirror runs. So the abort flag of a `migr
cancel` never acts, and the cancel of a migration that copies does not
end: `migr cancel --force` ends it ([A migration that does not become
whole](#a-migration-that-does-not-become-whole), case 6).

Safe steps: `dnvctl sp set-level --level <level>`, with a short name such as
`NO_STORE`, or the full name such as `SP_LEVEL_NO_STORE`; case does not
matter. Step back the same way. Then wait for `applied_revision`, as above.
Sending the level the pool has already changes nothing but the pool's
revision, which makes every node of the pool converge again.

Steps that can lose data: `READONLY` and `NO_CLONE` fail the hosts'
writes, so an application on a host can lose the writes it has in flight.
From `NO_STORE` down to `NO_SIDE` the hosts' IO waits. An application with
a timeout of its own can give up and lose the writes it has in flight, and
a host's file system can stall. At `DISABLE` the hosts lose their paths.
Each host's kernel holds the IO and tries to reconnect until its
controller loss timeout, 600 seconds at the kernel's default. A host
connected with a fast-fail timeout stops holding sooner. Then the kernel
fails the IO and removes the device. A file system mounted on it loses the
writes it had not flushed and does not survive. Before you step a pool to
`DISABLE`, unmount its volumes on every host, or stop at `NO_SIDE`.
`dnvctl sp set-level` with no `--level` sets `READWRITE`: it brings the
pool back up.

When to stop: the primary's `applied_revision` does not reach the pool's
revision, or rows stay in error after the level is back: read the pool
again from [Read what is wrong](#read-what-is-wrong).

Tested: the end-to-end suite's ops case, stage 05, steps the whole ladder
down to `DISABLE` and back. It waits for each step on the primary's
`applied_revision`. Each step holds exactly its level's parts, and the
rest is missing with the level's reason. The disk nodes export no side at
`NO_SIDE`. Its read-only step serves reads and fails writes, discards and
Write Zeroes, with the data unchanged. Its step to `NO_STORE` under a
host's load is a pause, never a failure. The lab suite of `dataplane/`
runs the agents and `dnv_tgt` on one test machine with a scripted worker.
It steps the read-only level in its `read_only` case, and the whole ladder
down and back in its `teardown_ladder` case. There the step to `NO_STORE`
under a host's IO is a pause. Its forced-start cases step the pool to
`NO_MIRROR` and back. The end-to-end suite's react case raises a pool to
`NO_STORE` for its forced start and steps it back.

## Move a leg to another disk node

Words: a migration moves one leg of a group to another disk node while the
group serves ([the introduction](introduction.md) shows its flow). The
gateway makes a **new leg** with its side on another disk node. The pool's
primary then puts the new leg in the moved leg's place in the group's
**mirror**, by the mirror's **replace**. The mirror is the layer on the
primary that writes every leg of the group. In a replace, the new leg
receives every write at once. The primary copies onto it, through its own
controller node, the parts of the group that hold data, read from the
group's healthy legs. Once the new leg holds everything, the mirror counts
it healthy and lets the moved leg go. Until then every copy stays, and the
moved leg serves as before. The copy works in **regions** of the mirror,
8 MiB at the default (`dnvctl sp create --region-size`). The **old side**
is the moved leg's side.

When to use: a side must leave its disk node while its leg works. This is
the case for a slow leg ([A slow leg](#a-slow-leg)), for a disk node to
empty before its removal ([Remove a node](#remove-a-node)), or for a disk
to replace. A leg that failed is replaced by a repair instead ([Repair a
leg by hand](#repair-a-leg-by-hand)). In a pool of one leg a group, a
migration is the only way to move a leg. Such a group has no other leg for
a repair to copy from: the moved leg is the copy's source.

How to confirm it can run: `dnvctl sp get` lists each slice's groups under
`slice_list`, in `meta_grp_list` and `data_grp_list`. It lists each group's
`leg_list`, and each leg's `side_list` with the `side_id` and the disk
node's `addr_port`. `dnvctl dn get --addr <addr>` lists the sides on one
disk node under `dn_conf.side_ptr_list`. The gateway refuses:

- a pool that has four migrations already (RESOURCE_EXHAUSTED), or a name
  in use (ALREADY_EXISTS);
- a pool whose level is `NO_MIRROR` or below, where no mirror runs to
  replace a leg in ([Change a pool's level](#change-a-pools-level))
  (FAILED_PRECONDITION);
- a side that is in no leg of the pool's groups, such as the side of a
  repair's or a migration's new leg (NOT_FOUND);
- a group that has a repair or a migration already: a group's legs change
  one at a time, and the message names the open one (FAILED_PRECONDITION);
- no disk node with room: one that holds no leg of the group, with the
  group's extents free (RESOURCE_EXHAUSTED).

What dnv does alone:

- The gateway puts the new leg on a disk node that holds no leg of the
  group. When another location has room, it also keeps the new leg out of
  the locations of the group's legs ([Choose a node's
  location](#choose-a-nodes-location)).
- The new disk node makes the side at once, a run of its disk's extents,
  and the worker marks it made. The disk node admits to it the pool's
  primary alone, as it does for every side of the pool. The primary
  connects to the new leg once the disk node confirms that.
- The primary starts the replace. The copy runs at the pool's fill rate,
  `fill_rate_mib_s` under `sp_conf.bdev_conf` of `dnvctl sp get`, 0 for no
  cap, and its reads and writes cross the primary's controller node.
- The replace has no time limit: the copy goes on until the new leg holds
  everything, however long that takes. At a fill rate, a copy lasts at
  least the leg's data over the rate ([A copy's speed](#a-copys-speed)),
  and the hosts' IO can slow it further. A copy ends before that only when
  the new leg fails, or when you cancel the migration. The new leg fails,
  for example, when its disk node dies or an IO to it passes the pool's leg
  deadline. Then the mirror drops the new leg, and the moved leg stays. The
  primary starts the replace again from its beginning once the new leg
  answers.
- Once the mirror holds the new leg healthy and the moved leg in none of
  its places, the worker marks the migration `MIGR_STATE_WHOLE`. `dnvctl
  cluster get-status` then lists it with "whole: it waits for migr
  finish". A copy that runs has no line in the status read. A new leg that
  the mirror fails has one that says "its copy fails".
- A failover during the copy hands the migration to the new primary, whose
  mirror takes the replace up again. A move of the primary role after the
  migration became whole does not stop the group either. The new primary
  starts the group without the moved leg, which the mirror has removed.
  The migration still waits for its finish.
- Once the copy is whole and until the finish, the moved leg is out of
  the mirror. It reads unhealthy, though its disk node is well. The worker
  sets its health epoch, and the status read's line of the leg says that it
  left the mirror when the migration became whole. You may not finish the
  migration within the pool's leg threshold, `leg_unhealthy`, 1200 seconds
  at the default. Then the worker finishes it itself, ahead of a repair of
  that leg.
- The worker never ends a migration of a healthy group. When another leg of
  the group needs a repair, it ends the migration first, losing nothing.
  It finishes a migration that is whole. It cancels one that still copies,
  unless the migration moves that very leg: that migration's new leg then
  takes the leg's place as a repair's would.

Safe steps:

1. Start it:
   `dnvctl migr create --name <name> --src-side <side id>`. Add
   `--dn-black <addr>,<addr>` to keep the new side off those disk nodes,
   such as the slow one, or `--dn-white` to name the only ones it may use.
   The reply gives `migr_id` and `new_leg_id`.
2. Watch the copy: `dnvctl migr get --name <name>` shows the record as
   `migr`. Its `state` is `MIGR_STATE_COPYING` while the copy runs. It
   shows the new side as `dst_side_id` and the new leg as `new_leg`. The
   reply shows the group's mirror as the primary last read it, as
   `mirror`. In its `slot_list`, the entry whose `leg_id` is the new leg
   reads `MIRROR_SLOT_STATE_FILLING`. Its `fill` shows the regions copied,
   `done`, of `total`. No entry may hold the new leg yet, or a migration
   may stay `MIGR_STATE_COPYING` with no new leg in the mirror. Then it
   waits for the new side or its fence: `dnvctl sp inspect-side --id <new
   side id>` shows the new side's rows on its disk node, its `ready` mark
   and the pool's fence there.
3. When `migr get` shows `state` `MIGR_STATE_WHOLE`, finish it:
   `dnvctl migr finish --name <name>`. The gateway refuses it while the
   migration is not whole (FAILED_PRECONDITION); there is no forced
   finish. When the pool has a primary, the gateway asks it first. It
   refuses the finish (FAILED_PRECONDITION) while the primary does not
   answer, answers with an error code (its last pass failed somewhere), or
   has not observed the pool yet. The primary may list a mirror of the
   group. Then the gateway also refuses the finish while that mirror runs
   without holding the new leg healthy and the moved leg out, as after a
   forced start from the moved leg. It answers "ask again" while the
   primary's report is from before the pool's last change, or while the
   mirror is starting or stopping. Then repeat the call: the primary
   reports the pool's revision within a few seconds. It answers ABORTED
   when another migration took the name, or the pool changed, between its
   read and its write: run it again. The leg then keeps the new side, and
   the old disk node removes the old side and frees its extents. Another
   leg of the group may fail and need a repair. Then the worker may finish
   the migration ahead of you. Meanwhile the gateway may refuse your finish
   because the primary answers with an error code: `migr get` then answers
   NOT_FOUND soon after. Do not finish a whole migration of a group whose
   mirror does not run. The gateway then decides on the record alone, and
   the old side it frees may hold the last copy of the group.
4. Check: `dnvctl sp get` shows the leg with one side, the new one, and
   `dnvctl migr get --name <name>` answers NOT_FOUND.

To end it without the move while it copies, run `dnvctl migr cancel --name
<name>`. It sets the migration's abort flag, and the primary takes the new
leg out of the mirror. A new leg the copy has already made healthy stays,
and the migration ends whole instead, for `migr finish`. Once `migr get`
shows `state` `MIGR_STATE_ABORTED`, the worker deletes the record and frees
the new side at its next pass. Or run `dnvctl migr cancel --name <name>`
again to do it. The gateway refuses a cancel of a whole migration: finish
it instead. Nothing is lost either way: the moved leg holds every write
until the new leg is whole.

The group's mirror may not run on the primary: its healthy leg is away for
good, the pool has no working primary, or the pool's level is `NO_MIRROR`
or below. Then the abort flag never acts, and the migration stays
`MIGR_STATE_COPYING`. `dnvctl migr cancel --name <name> --force` then ends
it at once and frees the new side, with no word from the mirror. The
gateway reads the primary's report first. It refuses (FAILED_PRECONDITION,
nothing written) while the primary reports the group's mirror starting,
running or stopping; the message then says to cancel without force. It
refuses while the primary's report is from before the pool's last change;
the message then says to ask again. It refuses for a whole migration. It
refuses while the group's forced-start mark names the new leg. `dnvctl
group force-start --grp <grp_id> --cancel` withdraws that mark, and a
forced start from another leg replaces it. A pool with no primary lets the
forced cancel through. So does a primary that does not answer, answers an
error code or is starting. Read `loss` in the reply. It says that the new
leg may have held the only whole copy of the group, and which reading let
the cancel through. Afterwards the group may need a forced start, when its
mirror's last record calls the freed leg healthy ([the forced-start
guide](#the-forced-start-guide)). Check before you force: [A migration
that does not become whole](#a-migration-that-does-not-become-whole), case
6.

### A migration that does not become whole

When: `dnvctl migr get` shows `MIGR_STATE_COPYING` long after you expected
the copy to end; the fill's `done` drops back to a low count over and
over; or a disk node of the leg is gone.

What dnv does alone: the moved leg keeps serving, and the copy has no time
limit. A new leg that fails, as when its disk node dies, is dropped from
the mirror, and the replace starts again from its beginning once the leg
answers. A moved leg may fail while the new leg still fills. Then the copy
is left to the group's other healthy legs. A group with none, as in a pool
of one leg a group, then holds no copy with everything on it that serves.

Steps, by case:

1. The fill's `done` grows, slowly: the leg holds much data, the pool's
   fill rate is low, or the hosts' IO slows the copy. Nothing to do: the
   copy goes on to its end, and the migration then reads
   `MIGR_STATE_WHOLE`; until then the moved leg serves as before. At a
   fill rate, a copy lasts at least the leg's data over the rate, and no
   command changes the rate of an existing pool.
2. The new side's disk node is gone. Or the fill's `done` drops back to a
   low count over and over: the new leg fails again and again, and the
   primary starts its copy again each time it answers. Or the new side
   does not get made. Then cancel the migration, which needs the primary
   alone. Start a new one that keeps that disk node off with `--dn-black`.
3. The moved leg's disk node is gone in a group with another healthy leg:
   nothing to do. The mirror fails the moved leg, the copy goes on from the
   group's other healthy legs, and once the new leg is whole the migration
   reads `MIGR_STATE_WHOLE`: finish it. The worker's leg repair lets such a
   migration run, since its new leg takes the failed leg's place.
4. The moved leg's disk node is gone in a group with no other healthy leg,
   as in a pool of one leg a group. The new leg holds part of the group
   only, and the moved leg holds the rest. Stop and ask for help; do not
   cancel or finish anything, and bring that disk node back if you can.
5. The status read lists a `group` line that says the fill of the new leg
   stopped at a region, because the group's last healthy leg could not be
   read there. The mirror copies whole regions and skips none, so the copy
   ends at that region every time. The primary tries it again after a
   growing wait, from 1 minute up to 1 hour. Nothing in dnv ends it: the
   group gets no second copy while that region cannot be read. Move the
   data off the unreadable leg by its hosts, or restore it, then cancel
   the migration; ask for help first if the leg holds the group's only
   copy.
6. A cancel does not end: `migr get` stays `MIGR_STATE_COPYING`, with
   `try_to_abort` true. Its `mirror` is absent or not running, since the
   group's mirror does not run on the primary. Its healthy leg is away for
   good, the pool has no working primary, or the pool's level is
   `NO_MIRROR` or below. So the flag never acts. Check first:
   `dnvctl migr get --name <name>` and `dnvctl group inspect --grp
   <grp_id>` show the group's mirror as the primary reads it, and the
   leg's slots. Do not force while the last reading of the new leg's slot
   was `MIRROR_SLOT_STATE_HEALTHY`: that new leg may hold the only whole
   copy of the group. Wait for an agent that is starting until it
   answers, since one that is starting lets the forced cancel through.
   Then `dnvctl migr cancel --name <name> --force` ends the migration and
   frees the new side ([Move a leg to another disk
   node](#move-a-leg-to-another-disk-node) says what the gateway refuses).
   If the mirror's last record calls the freed leg healthy, the group then
   starts only by a forced start that leaves that leg out ([the
   forced-start guide](#the-forced-start-guide)).

Steps that can lose data: the forced cancel of case 6. The copy may have
ended before the mirror stopped. Then the freed new leg held every write
since. The group then starts only by a forced start from an older leg,
which loses those writes; the reply's `loss` states the risk. None of the
other commands above loses data. A finish takes only a whole migration. A
cancel takes the new leg out only while the moved leg still holds every
write. A forced start of the group from the new leg of a copy not whole
loses what the copy had not reached ([The forced-start
guide](#the-forced-start-guide)).

When to stop: case 4 or 5. Or the new leg's state stays
`MIRROR_SLOT_STATE_FILLING` with a `done` that does not grow. Or a cancel
does not end while the group's mirror runs on the primary: its migration
never reaches `MIGR_STATE_ABORTED` or `MIGR_STATE_WHOLE`. Ask for help.

Tested: the end-to-end suite's copy case, stage 04, runs a migration under
the pool's fill rate. The finish is refused until the new leg is whole,
and then the old side is freed. The stage reads a host's writes back from
the new leg alone. Then a second migration, cancelled while its leg fills,
ends aborted and goes, and the group keeps its legs. Stage 04b kills the
new side's disk node machine in the middle of the copy and starts it
again: the replace goes on to its end. Stage 04c kills the machine of the
leg that stage 04b moved, under a host's writes, and starts it again: no
acknowledged write is lost. Stage 04e moves the primary role while a
migration is whole and not finished. The new primary's start leaves the
moved leg out and runs on the others, and the finish then runs. The
gateway's unit tests check the finish's refusals from the primary's
report. The react case, stage 10, has a group lose its other leg during a
migration. The mirror fails the silent leg, and the replace completes. The
migration is finished, by the operator or by the worker first, and the
worker repairs the leg, with no write failing. The lab suite of
`dataplane/` runs the agents and `dnv_tgt` on one test machine with a
scripted worker. It replaces legs of a metadata group and of a data group
in its `md_leg_replace` and `data_leg_replace` cases. The cn agent's unit
tests run a replace's copy through a day of a stand-in `dnv_tgt`'s time.
The agent never drops the new leg or starts its copy again, and the copy
ends with the new leg healthy and the moved leg gone. The conformance
suite has a real `dnv_tgt` take a replace with no time limit. The gateway
suite's smoke case refuses a forced cancel, with nothing written, while the
primary's stand-in agent reports the group's mirror running. It takes the
forced cancel once that agent reports no mirror of the group, and the new
side is freed. The gateway's unit tests check each reading and refusal of
the forced cancel. The cn agent's unit tests check the removal of the slot
a freed leg leaves. No suite runs a copy of hours, or the cases of [A
migration that does not become whole](#a-migration-that-does-not-become-whole)
on real agents.

## Repair a leg by hand

Words: a **repair** replaces a bad leg of a group with a new leg on another
disk node. It uses the same replace a migration uses ([Move a leg to
another disk node](#move-a-leg-to-another-disk-node)). The pool's primary
adds the new leg to the group's mirror. It copies onto it, through its own
controller node, the parts of the group that hold data, read from the
group's healthy legs. It lets the bad leg go once the new leg holds
everything. Its stages are `REP_STAGE_CREATED`, `REP_STAGE_STARTED` once
the new leg holds a place in the mirror, and `REP_STAGE_ABORTED` once an
abort has taken it out. At the finish the bad leg's side is freed: nothing
of it is kept.

When to use: a leg of a group of two or three legs is unhealthy, and you do
not wait for leg repair. Leg repair waits for the pool's `leg_unhealthy`,
1200 seconds at the default, or for its side's `side_unhealthy`, 600
seconds. Or you hold the group's repairs yourself, with the group's
operator-in-charge flag ([Taking the group's repairs
over](#taking-the-groups-repairs-over)). Or you want to choose where the
new leg goes. A leg that works, even a slow one, is refused, with the
advice to use a migration ([Move a leg to another disk
node](#move-a-leg-to-another-disk-node)). A pool of one leg a group has no
other leg to copy from, so it has no repair. A leg the primary holds out
after a forced start, for a person to confirm its wipe, has steps of its
own ([The forced-start guide](#the-forced-start-guide)). The worker never
repairs it.

How to confirm: `dnvctl sp get` shows the leg's `err_epoch` not 0.
`dnvctl cluster get-status` lists a line for the leg whose text holds
`health epoch set on the leg`. It is a `row` line, as in `row/error`,
while the primary's row for the leg reads an error, as for a leg it cannot
reach. It is a `health` or `group` line otherwise. In `dnvctl cntlr
inspect --id <primary cntlr id>`, under `cntlr_info.grp_id_to_mirror_info`,
the group's mirror shows the leg's place in its `slot_list`. It reads
`MIRROR_SLOT_STATE_OUT` for a leg the mirror failed, with its `failure`
naming why, such as an IO error or an IO past the pool's leg deadline.

A leg whose side lost its lvol is a reason to repair, since it never comes
back by itself. `dnvctl --sp '<pool name>' sp inspect-side --id <side id>`
shows the side's row, `side_info.side_info`, reading error with the text
`lvol missing: the side is provisioned and its lvol is not in the disk
node's store; it is never made again`. The side's lvol is gone from the
disk node's store. This happens when the lvol does not open at the store's
load and the store leaves it out, or after a delete by hand. The disk node
never makes it again, since an empty lvol would pass for the leg's lost
data. Its export is not made again either, so the leg stays unhealthy
until a repair replaces it.

What dnv does alone: a leg the mirror failed for a while, as when its disk
node restarts, comes back by itself. Once it answers, the primary adds it
back and copies onto it what it missed, and its health epoch clears. Leg
repair replaces a leg that stays unhealthy once its threshold passes,
while another leg of the group is healthy. It uses a repair of the
worker's own, whose name starts with `__internal__`. The worker creates no
repair while the group has one, an operator-in-charge flag or a
forced-start mark, nor at the level `NO_STORE` or below. It creates none
of a leg the primary holds out after a forced start. It creates none of a
leg the primary is adding back, whose place in the mirror reads
`MIRROR_SLOT_STATE_FILLING`. The worker then logs `reaction skipped` with
the reason `leg_filling` until the copy ends, and a leg whose copy fails
is repaired as any other. It ends a migration of the group first, as [Move
a leg to another disk node](#move-a-leg-to-another-disk-node) says. In a
group of three legs that loses two, it repairs them one after the other
from the leg left. It moves every repair from `REP_STAGE_CREATED` to
`REP_STAGE_STARTED`, and to `REP_STAGE_ABORTED` after an abort, at every
level. It finishes, aborts and cancels only its own repairs, at levels
where reactions run. The mirror may drop the new leg of a worker's repair
during the copy, as when the new leg's disk node dies. The worker then
aborts that repair and makes it again on another disk node.

Safe steps:

1. Create it:
   `dnvctl repair create --name <name> --grp <group id> --bad-legs <leg id>`,
   with one leg. `--dn-black` and `--dn-white` steer the new leg's disk
   node. The gateway keeps it off every disk node of the group, and out of
   their locations when another location has room. The reply gives
   `rep_id` and `new_leg_id`. The gateway refuses a name that starts with
   `__internal__`, a level of `NO_MIRROR` or below, and a pool of one leg a
   group. It refuses a name in use, a group with an open repair or a
   migration, and a leg that is not in the group's list. It refuses a leg
   with no health epoch, which a migration moves instead. It refuses when no
   disk node has room (RESOURCE_EXHAUSTED).
2. Wait until `dnvctl repair get --name <name>` shows `repair.rep_stage` as
   `REP_STAGE_STARTED`. First the new disk node makes the new side, and the
   worker marks it made. Then the disk node admits the pool's primary to
   it, and the primary adds the new leg to the mirror. `dnvctl group
   inspect --grp <group id>` then shows the group's mirror. In it the new
   leg's place reads `MIRROR_SLOT_STATE_FILLING`, and its `fill` shows the
   regions copied, `done`, of `total`. The status read lists the repair
   with "started: the new leg fills from the mirror's healthy legs".
3. The status read may list the repair with "started, the replace whole:
   it waits for the operator's repair finish". Then the new leg is healthy
   and the bad leg out of the mirror. Finish it: `dnvctl repair finish
   --name <name>`. The gateway asks the primary first. It refuses the
   finish while the primary does not report the replace whole, or does not
   answer. It refuses it too while the primary reports from before the
   pool's last change ("the primary's report is of revision ..., below the
   pool's ...: the replace is not proven whole at this revision; try
   again"). Then repeat the call: the primary reports the pool's revision
   within a few seconds. It also refuses a finish whose repair was
   cancelled and made again under its name while the call ran ("repair id
   changed"). The new leg then takes the bad leg's place in the group's
   list. The bad leg's disk node removes its side and frees its extents.
4. To drop a repair before it is whole, abort it with `dnvctl repair abort
   --name <name>`: the primary takes the new leg out of the mirror while it
   still fills. A new leg the copy has already made healthy stays, and the
   repair then ends whole, for `repair finish`. Once `dnvctl repair get`
   shows `REP_STAGE_ABORTED`, run `dnvctl repair cancel --name <name>`,
   which frees the new leg's side.

The bad leg keeps its place in the mirror until the new leg holds
everything. So a bad leg that still serves is replaced as a migration
moves a leg. An example is a leg whose disk node the worker cannot reach
while the primary can. The copy has no time limit, and the bad leg serves
until the new leg is whole. A new leg that fails before then is dropped,
and the primary starts its copy again once it answers.

Steps that can lose data: none of the steps above: the finish waits for a
whole copy, and an abort drops only a new leg that is not yet whole. The
bad leg is gone for good once the repair finishes: no step keeps its copy.
A group whose other legs fail while the new leg still fills has no whole
copy that serves; read [The forced-start guide](#the-forced-start-guide)
before you abort or cancel anything there.

A copy that cannot read the group's last healthy leg at some region stops
there: the mirror copies whole regions and skips none. The status read
then lists a `group` line that names the leg being filled, the leg that
could not be read and the region. The line stays for as long as the
filled leg waits for that copy and the group still fills it. It goes when
the repair that brought the leg is aborted. The primary tries the copy
again after a growing wait, from 1 minute up to 1 hour. The group gets no
second copy while that region cannot be read. Only moving the data off the
unreadable leg by its hosts, or a restore, ends it.

When to stop: the repair stays at `REP_STAGE_CREATED` and shows a
`refusal` you do not understand. The refusal is in the status read's line
of the repair, or in the primary's report, `dnvctl cntlr inspect --id
<primary cntlr id>`, under `cntlr_info.rep_id_to_repair_info` and the
repair's `rep_id`. Or the group's last healthy leg dies while the new leg
fills. Or the status read says the fill stopped at a region that cannot be
read. Ask for help.

Tested: in the end-to-end suite's copy case, stage 05, a disk node of a
group dies. An operator's repair is created and started. Its cancel and an
early finish are refused while it copies, and it is finished once whole,
with no failover and no write lost. The disk node, back, removes the freed
side. Its react case, stage 05, has the worker repair a dead disk node's
leg with a fresh leg. Stage 06 has both disk nodes of a group die, and no
repair until one comes back. Stage 09 takes a group's repairs over from
the worker. The lab suite of `dataplane/` runs the agents and `dnv_tgt` on
one test machine with a scripted worker. It runs the primary's part in its
`leg_repair` case, and a failed leg's return in its `md_leg_fail_readd`,
`data_leg_fail_readd` and `leg_deadline` cases.

## Read a failover

Words: a failover moves a pool's primary role to another cntlr. A
**takeover** is the failover of a primary that is unhealthy, unreachable,
or disabled while unhealthy: the old primary has no say. A **planned
handover** is the failover of a healthy primary that an operator disables
([Replace a cntlr by hand](#replace-a-cntlr-by-hand)). It **holds** the
hosts' IO on the old primary while the new one is built, then **flips** the
paths. So a host that keeps its path to the old primary sees no moment
with every path inaccessible. A pool's **term** is a number that grows at
each failover. It is the revision of the change that made the primary;
`dnvctl sp get` shows it as the primary's `primary_revision`. A primary
serves under its term and never again under an older one. The **fence** of
a pool on a disk node is the term and the host NQN of the primary of that
term. That host is the one host the disk node admits to the pool's legs.
The primary's host NQN carries the term, so a cntlr under an older term is
kept out like any other host. The **lease** is how long a primary's mirrors
serve after their newest leg IO that went out, 4 seconds at the default. A
primary cut off from its legs stops serving within it. Its gates then fail
the hosts' IO with a path error, so the hosts retry on another path. The
gates are the layer above the volumes that passes or holds the hosts' IO.

A pool has four timers: the lease, the leg deadline, the margin a new
primary waits beyond the lease, and the gate hold. They are fixed at the
pool's create (`dnvctl sp create --lease-ms`, `--deadline-ms`,
`--margin-ms` and `--hold-ms`, in milliseconds; a pool that names none
takes the cluster's), and no command changes them. The create refuses
timers outside these ranges. The lease is from 1 to 20 seconds. The leg
deadline is at least half a second, and with a tenth of a second more it
stays below eleven sixteenths of the lease. The margin is at least the leg
deadline and a sixteenth of the lease plus half a second, and at most 60
seconds. The gate hold is from 2 to 19 seconds, and the lease and the gate
hold together stay below 30 seconds. `dnvctl sp get` shows them under
`sp_conf.bdev_conf.lease_conf`.

When: after a failover, to see where it stands or why it waits; before and
during a planned handover; when the hosts' IO pauses.

What dnv does alone, in a takeover:

1. Detection: the worker sets the primary's health epoch when its check
   rounds fail or its report holds an error row. After the pool's
   `primary_unhealthy`, 4 seconds at the default, and two counted unhealthy
   rounds, it elects a standby. The standby must be enabled and have no
   health epoch. Its agent must answer, and its node must hold nothing left
   of an earlier stack. Of those, the worker takes the one whose agent
   reaches the listeners of the most legs, the smallest id between equals.
   It passes over one that reaches no leg of some group while another is
   left (the status read lists such a standby as `standby`). It writes the
   standby as the primary under a new term. The old primary leaves the
   cdc's answers at once. The worker logs `reaction applied` for it. A new
   primary may not serve its term for the pool's `cntlr_unhealthy` after its
   promotion. Then it gets a health epoch, so the role moves on, or the
   cntlr is replaced where no standby can take it.
2. The demotion hold: the worker waits up to 3 seconds for the old primary
   to report itself a standby; a dead one never does, and the worker logs
   `sp demotion unsynced`.
3. The fence round: every side of the pool gets the new fence at once.
   Each disk node takes every other host off the pool's leg exports. It
   waits until no connection of another host remains. Then it admits the
   new primary's host NQN alone, and reports the fence confirmed. A disk
   node never confirms on a timeout. The round waits for every disk node
   that answers, up to five check intervals, 10 seconds at the default. The
   worker logs `sp fence round ended` with the sides that had not confirmed
   and the wait.
4. The promotion: the new primary connects only the legs whose disk nodes
   confirmed the fence. It starts each group's mirror from the legs whose
   copies are newest, the metadata group's first. Then it builds the
   stores, the volumes and the gates. It then waits, on its own clock, one
   lease plus the pool's margin, 3 seconds at the default, from when the
   last confirmation reached it. The wait makes sure that the old primary's
   mirrors have stopped serving. A row of the cntlr names the wait
   meanwhile. Last, it marks its paths optimized and reports its term
   served. The hosts' IO, held in their own multipath, goes on.
5. The old primary, if it still runs: once the disk nodes fence it, its
   mirrors lose their lease, and its gates fail the hosts' IO with a path
   error. Its agent checks its mirrors every second. It tears its stack
   down without writing to any leg, and keeps the shape of a standby.

A takeover pauses the hosts' IO for the detection, the demotion hold, the
fence round, the build and the lease wait. The pause is always longer than
one lease plus the margin, 7 seconds at the defaults. By estimate from the
default timers, it is about 16 to 20 seconds in all when the controller
node's machine is down. That is because the worker's checks then wait out
their interval before they count as missed, and the hold runs its 3
seconds. It is about 14 to 18 seconds when only its `dnv_tgt` ends, since
its agent still answers each check at once with error rows ([the scope
page](scope.md#8-waits-a-host-can-see)). A mirror that a crash stopped
compares every region that holds data across its legs after the start. It
compares a region before it reads there. So the pool reads slower until
that resync ends, which on a large pool takes hours.

What dnv does alone, in a planned handover:

1. The worker waits until the primary reports its term served, and logs
   `reaction skipped` with the reason `term_not_served` meanwhile. A primary
   that does not serve its term within five check intervals is taken over
   instead.
2. Hold: the old primary keeps its paths optimized, holds the hosts' new IO
   in its gates, up to 20 seconds, and releases its stack in order, its
   mirrors stopped cleanly. It reports the release done. The worker waits
   for that report as the demotion hold, 15 seconds at most: longer than a
   takeover's 3 seconds, since the release stops every mirror in order.
   The rest of the gates' 20 seconds is for the fence round and the
   promotion. A slow fence round lets the gates fail the held IO with a
   path error, which the hosts send again on the new path.
3. The fence round and the promotion, as in a takeover. The old primary
   may report its release within the 15 seconds, and every disk node may
   confirm the fence. Then the new primary's mirrors start clean, so it
   skips the lease wait and serves at once. A release that takes longer,
   as with very many slices or stores, is cut off by the fence round
   partway. Its mirrors were not stopped in order. So the new primary waits
   the lease and the margin, as in a takeover, and its mirrors compare
   every region that holds data before their first read there. A disk node
   that does not confirm the fence costs the lease wait too.
4. Flip: the old primary marks its paths inaccessible and fails the IO it
   held with a path error at once, so the hosts send it to the new primary,
   which serves already.

The disable takes the old primary out of the cdc's answers at once. A host
may follow the discovery log, through nvme-stas or the Kubernetes node
plugin. Such a host drops its path to the old primary within seconds,
before the handover ends. Its IO then waits in its multipath, every path
left to it inaccessible, until the new primary serves, as in a takeover. A
host whose kernel fails IO while no path serves fails it ([the scope
page](scope.md#8-waits-a-host-can-see)). Only a host that keeps its path to
the old primary has its IO held there and sent on at the flip.

The worker keeps the handover's step on the old cntlr's record, as
`release_phase`: `RELEASE_PHASE_HOLD_SENT`, `RELEASE_PHASE_RELEASED`,
`RELEASE_PHASE_FLIP_DUE`, and `RELEASE_PHASE_NONE` once the flip has ended.
It logs `sp release phase moved` at each step. An old primary's node may
stop answering in the middle. The worker then ends its phase once the new
primary serves and the old cntlr's check rounds have gone unanswered for
`cntlr_unhealthy`. It logs `sp handover ended unanswered`.

How to confirm:

- `dnvctl sp get` lists the cntlrs under `cntlr_list`. The primary has
  `primary` true and its term as `primary_revision`. `settling` stays true
  until the new primary reports its stack built and its term served. Each
  cntlr's `release_phase` shows a handover under way.
- `dnvctl cntlr inspect --id <cntlr id>` shows, under `cntlr_info`,
  `term_served`: the term the cntlr serves, 0 while it serves none. On an
  old primary in a hold, `released` is the term its release ended at.
  Under `grp_id_to_mirror_info` it shows each mirror's `term`, and its
  `lease` with `held`. `clean_start` is true for a mirror that the last
  node that ran it stopped cleanly. After an unclean start, `resync` shows
  the regions compared, `done` of `total`. A row of a group reads
  `RES_STATUS_PENDING` while its mirror waits for a leg. The new primary's
  rows name the lease wait while it lasts. An old primary that lost its
  lease reads `RES_REASON_LEASE_LOST`.
- `dnvctl sp inspect-side --id <side id>` shows the pool's fence on the
  side's disk node, under `side_info.fence`: `term`, `host_nqn` and
  `confirmed`.
- `dnvctl cluster get-status` lists the primary while its health epoch
  stands, and a group whose mirror waits.

Safe steps: none is needed for a failover that ends: the new primary
serves its term and `settling` turns false. For one that waits:

1. A group waits for a leg whose disk node did not confirm the fence, its
   row pending: bring that disk node back, and the primary adds the leg as
   soon as its disk node confirms. A disk node that is gone for good holds
   a leg that the group's newest copies may need: read [The forced-start
   guide](#the-forced-start-guide).
2. No standby is elected, and the worker logs `reaction skipped` with the
   reason `no candidate`: every standby is disabled, has a health epoch, or
   still holds a stack. Enable a standby that works, or bring one back. A
   pool with no other cntlr gets its primary again under a new term once
   that cntlr answers, or a new cntlr after `cntlr_unhealthy`.
3. A planned handover's old primary has not reported its release: the old
   cntlr's `release_phase` stays `RELEASE_PHASE_HOLD_SENT`. The role moves
   all the same once the 15 seconds of the demotion hold have passed. Only
   the phase waits for the report, and the new primary then waits the lease
   and the margin. The old cntlr cannot be deleted while its phase stands.
   Its agent must answer. Until it does, the IO its gates hold fails at the
   hold's 20 seconds with a path error, and the hosts send it again on the
   new primary's path.

Steps that can lose data: none of the steps above. A forced start of a
group that waits for a leg leaves that leg's writes out ([The forced-start
guide](#the-forced-start-guide)).

When to stop: a pool has no primary that serves for minutes while its legs'
disk nodes answer. Or a disk node refuses the fence, the export row of a
side of the pool reading an error. Or two cntlrs of the pool report the
same term served. Ask for help.

Tested: the lab suite of `dataplane/` runs the agents and `dnv_tgt` on one
test machine with a scripted worker. It checks the standby's shape in its
`standby` case. It checks the hold and the flip with no moment of every
path inaccessible in its `planned_handover` case, on a host that follows
no discovery log. It checks a takeover of a killed primary in its
`takeover` case, and an old primary that keeps running in its
`deposed_primary` case. The smoke of the controller node role runs a
planned handover and a takeover after a kill of the primary's `dnv_tgt`,
and measures their pauses. The end-to-end suite's react case kills the
primary's agent, then the primary's whole node, twice, under a host's
writes. The disk nodes admit the new primary's host NQN of the new term
alone, and the old node's mirrors are frozen or without their lease. Every
write whose fsync ended reads back. Its cutoff case stops a primary's
agent, which the worker reads as a primary cut off the control plane. The
old primary's mirrors stop serving, and the hosts' writes go on after the
failover. Each failover takes one fence round with no side left out. Its
copy case, stage 07, runs planned handovers in the middle of a clone's
copy. Each run logs the pauses; none fails on their length.

## Replace a cntlr by hand

When to use: a cntlr must move to another controller node while its own
still answers, as to empty a controller node ([Remove a
node](#remove-a-node)). Or its controller node is dead, and you do not
wait for the cntlr replacement. The cntlr replacement comes after the
pool's `cntlr_unhealthy`, 600 seconds at the default.

How to confirm: `dnvctl sp get` shows the cntlr under `cntlr_list` with
its controller node's `addr_port`, and an `err_epoch` that is not 0 while
the worker's checks of it fail. `dnvctl cn inspect --addr <addr>` answers
only while that controller node's agent does.

What dnv does alone: the worker replaces a cntlr whose health epoch is as
old as `cntlr_unhealthy`. The new cntlr takes its slot, on another
controller node. The worker does this at the levels where reactions run:
`READWRITE`, `READONLY` and `NO_CLONE` ([Change a pool's
level](#change-a-pools-level)). It never replaces a disabled cntlr. A
disabled primary loses its role at the worker's next pass, with no
threshold, at those same levels. The role goes to an enabled standby with
no health epoch whose agent answers. It moves by a planned handover when
the primary is healthy and serves its term, and by a takeover otherwise
([Read a failover](#read-a-failover)). Disabling the last enabled cntlr of
a pool leaves it no cntlr to fail over to, and nothing warns.

Safe steps, the new cntlr first and the delete last:

1. Read the pool: `dnvctl sp get` lists its cntlrs under `cntlr_list`, in
   the order of the ids in `sp_conf.cntlr_id_list`. These are the ids
   `--id` takes. Each cntlr shows `addr_port`, `cntlid_slot`, `primary`,
   `disabled`, `err_epoch`, `settling` and `release_phase`. `settling` is
   true while a new primary has not reported its stack built and its term
   served. `release_phase` shows a planned handover under way.
   `sp_conf.cntlid_slot_list` lists the pool's cntlid slots, the ranges of
   NVMe controller ids its exports to the hosts use.
2. If the old cntlr is the primary and the pool's level is `NO_STORE` or
   below, first step the level back to `NO_CLONE`, `READONLY` or
   `READWRITE` with `dnvctl sp set-level --level <level>`
   ([Change a pool's level](#change-a-pools-level)). From `NO_STORE` down no
   reaction runs, so no failover follows step 4. Pick `READONLY` when the
   pool must go back to its old level in step 5: hosts then write nothing
   to the pool in between. Do not step the level back while other work
   holds it there, such as a forced start or a damaged pool taken apart in
   stages. End that work first, or ask for help ([Before every forced
   start](#before-every-forced-start)). The wait of step 3 also shows that
   the new cntlr has the level.
   Then create the new cntlr: `dnvctl cntlr create --slot <slot>`, with a
   slot of the list that no cntlr of the pool uses, the old one included.
   Add `--cn-black <addr>,<addr>` to keep it off those controller nodes.
   The gateway already keeps it off every controller node that holds a
   cntlr of the pool, and out of their locations when it can. The reply's
   `cntlr_id` is its id. The create is refused:
   - when the pool has four cntlrs, the most it can have
     (RESOURCE_EXHAUSTED): then do steps 4 and 5 for the old cntlr first,
     and steps 2 and 3 after, the pool keeping one cntlr fewer meanwhile;
   - for a slot not in the list, or one another cntlr uses
     (INVALID_ARGUMENT): give a slot of the list that no cntlr uses; when
     every slot of the list is in use, add a free slot first
     ([Change a pool's cntlid slots](#change-a-pools-cntlid-slots));
   - when no controller node that is enabled, healthy and free of the pool
     has room in its budget (RESOURCE_EXHAUSTED): add a controller node
     first. Or, if the pool has another enabled cntlr, do steps 4 and 5
     alone: the pool then has one cntlr fewer until you give it a new one,
     and a pool left with one cntlr has no standby to take over from its
     primary.
3. Wait until it is built. The new cntlr is a standby: it exports the
   pool's subsystems and namespaces with its paths inaccessible, and holds
   no connection to the legs until a failover makes it the primary. `dnvctl
   sp get` shows it with `err_epoch` 0. `dnvctl cntlr inspect --id <new
   cntlr id>` shows `applied_revision` at least the pool's
   `sp_rev.revision`. It shows its subsystems, namespaces and gates under
   `cntlr_info.ss_id_to_subsystem`, `ns_id_to_namespace` and
   `ns_id_to_gate`. None of its rows reads `RES_STATUS_ERROR` or
   `RES_STATUS_PENDING`, and it has no leg row.
4. Disable the old cntlr:
   `dnvctl cntlr set-enabled --id <old cntlr id> --enabled=false`. If it is
   the primary, the worker moves the role to an enabled standby. Of those
   that qualify, it takes the one that reaches the most legs, the smallest
   id between equals. That need not be the new cntlr.
   Wait until `dnvctl sp get` shows another cntlr as primary with
   `settling` false and the old cntlr's `release_phase` as
   `RELEASE_PHASE_NONE` ([Read a failover](#read-a-failover)). A dead cntlr
   is disabled the same way.
5. Delete it: `dnvctl cntlr delete --id <old cntlr id>`. The gateway refuses
   the primary, an enabled cntlr, and a cntlr whose `release_phase` is not
   `RELEASE_PHASE_NONE` (FAILED_PRECONDITION). If step 2 stepped the pool's
   level back and the pool must stay at its old level, set that level again:
   `dnvctl sp set-level --level <the old level>`. Between the two
   set-level calls the primary builds the stores and volumes again. Hosts
   use the volumes as the raised level allows. The worker runs its
   reactions, leg repair and auto-grow among them. The step down makes the
   hosts' IO wait again ([Change a pool's level](#change-a-pools-level)).

The worker can replace the old cntlr while you do this, before step 4
disables it, whether its controller node is dead or still answers. It does
so at the levels where reactions run, once the old cntlr's health epoch is
as old as `cntlr_unhealthy`. Steps 4 and 5 then find it gone: the gateway
answers NOT_FOUND, "cntlr <id> not found". If you made the new cntlr of
step 2 first, the pool has one cntlr more than before. To get back to
the count it had, disable one of the two new cntlrs that is not the
primary, and delete it the same way. If you have not made steps 2 and 3 yet,
skip them: the worker's new cntlr took the old one's place. Either way, if
step 2 stepped the pool's level back and the pool must stay at its old
level, set that level again, as step 5 says.

Steps that can lose data: none loses a write acknowledged to a host. The
disk nodes admit one primary's host to the legs at a time. In a planned
handover the hosts' IO waits, on the old primary or in the hosts'
multipath, while the role moves. The step down to the old level in step 5
makes the hosts' IO wait or fail as that level does, so an application on
a host can lose the writes it has in flight. Two mistakes stop the pool's
IO. One is disabling its last enabled cntlr. The other is deleting the old
cntlr while the new primary still shows `settling` true, since the deleted
old cntlr cannot take the role back. A disabled cntlr whose controller
node is dead is never replaced by the worker, so do not leave one standing
in place of the new cntlr of step 2.

When to stop: the new cntlr is still not built, as step 3 reads it, a few
minutes after step 2. A row stays in error or pending, `applied_revision`
stays below the pool's `sp_rev.revision`, or `dnvctl sp get` shows the new
cntlr's own `err_epoch` not 0. Do not go on to step 4, and ask for help.
Or one of these happens: no other cntlr becomes primary within a few check
rounds after step 4; the new primary still shows `settling` true a minute
after it became primary; or the old cntlr's `release_phase` stays at one
step. Then enable the old cntlr again, `dnvctl cntlr set-enabled --id <old
cntlr id>`, and ask for help.

Tested: the end-to-end suite's ops case, stage 03, gives the pool a third
cntlr in a new slot, and checks its standby shape on its controller node's
`dnv_tgt`. It sees its delete refused while it is enabled, and its
subsystem leave the discovery answer once it is disabled, and deletes it.
Its copy case, stage 07, runs a planned handover of a pool's primary in the
middle of a clone's copy. Its react case, stage 04, runs the worker's
replacement of a dead cntlr. The lab suite of `dataplane/` runs the agents
and `dnv_tgt` on one test machine with a scripted worker. It checks the
hold and the flip in its `planned_handover` case. No test runs the whole
replacement as one sequence.

## Change a pool's cntlid slots

Words: a pool's **cntlid slots** are the ranges of NVMe controller ids its
exports to the hosts use, numbered from 0 to 7. A host joins the paths of
one subsystem only when their controllers have different ids, so each cntlr
of a pool takes a slot of its own. `dnvctl sp get` shows the pool's list as
`sp_conf.cntlid_slot_list`, 0 to 7 for a pool made with no `--slots`, and
the slot of each cntlr as `cntlid_slot`. A side takes no slot: a disk node
admits one host to a leg at a time, so its leg exports share one range.

When: a new cntlr needs a free slot
([Replace a cntlr by hand](#replace-a-cntlr-by-hand)). Or two pools joined
by a transfer and a clone need cntlrs in slots the other pool does not use,
since their subsystems share NQNs on the hosts.

What dnv does alone: nothing moves. Every cntlr keeps its slot. A new
cntlr takes the slot `dnvctl cntlr create --slot` names, which must be in
the list. The worker's replacement of a cntlr gives the new one the old
one's slot.

Safe steps: `dnvctl sp set-cntlid-slots --slots <the whole new list>`, the
slots separated by commas, such as `0,1,2`. The new list replaces the old
one, in the order given. The gateway refuses with INVALID_ARGUMENT an empty
list, a value of 8 or more, a value given twice, and a list that drops a
slot that a cntlr uses. The message names that slot, as in
"cntlid_slot_list drops slot 1, which cntlr 7 uses".

Steps that can lose data: none.

When to stop: the gateway refuses a list for a slot that a cntlr uses, and
you cannot move that cntlr to another slot first: keep the slot in the
list.

Tested: the end-to-end suite's ops case, stage 03, gives the pool a longer
list, and sees lists that drop its cntlrs' slots refused. It makes a cntlr
in the new slot. It reads each cntlr's subsystem on its controller node's
`dnv_tgt` with the controller ids of its slot's range.

## Stripes and discards

Words: a slice's **store** is the thin-provisioning layer the primary runs
on each slice. It hands a volume space only where the volume writes, in
**store clusters**. A store cluster is a fixed unit of the pool,
`--store-cluster-size` of `dnvctl sp create`, 1 MiB at the default. A
volume of a pool of several
slices is striped: its bytes go to the slices in turn, one **stripe unit**
at a time, `--stripe-size` of `dnvctl sp create`. A **discard** is a
host's message that it no longer needs a range of a volume, as `fstrim`
sends for a file system's free space, and `blkdiscard` for a whole device.
Whether the space a discard frees in a pool also comes back to the disk
nodes' disks depends on the kind of disk ([the scope
page](scope.md#10-sizes-and-performance)).

When: before you create a pool whose hosts count on discards to give space
back to the pool; when `fstrim` reports bytes trimmed and the pool's space
in use does not drop.

What dnv does alone: a pool's stripe unit and store cluster are set when
it is created and never change. A pool that names no stripe unit takes
1 MiB, halved until the unit times the slice count is at most 4 MiB: 1 MiB
up to four slices, 512 KiB at eight, 128 KiB at thirty-two. A store frees
whole store clusters only, and each slice gets its own share of a
discard. So a discard frees a store cluster on a slice only where its share
there covers that whole cluster, aligned to it:

- One slice: an aligned discard of one store cluster frees it.
- Several slices, the stripe unit equal to the store cluster, as at the
  defaults up to four slices: an aligned discard of one stripe unit frees
  one store cluster.
- A stripe unit below the store cluster, as at the defaults from eight
  slices on: a store cluster of a slice holds several stripe units that lie
  apart in the volume. A discard frees it only when it covers nearly the
  slice count times the store cluster. `fstrim` can report success and
  free nothing.
- A volume that has a snapshot, and the snapshot too, frees no store
  cluster on a discard while the snapshot lasts. A hidden read-only copy
  below both keeps every cluster they share ([Snapshots](#snapshots)).
  Once the snapshot is deleted, discards free space again.
- A discard of a cluster that a clone has not copied yet is not
  remembered: once the copy reaches it, the cluster reads the source's
  bytes again ([Move a volume to another pool](#move-a-volume-to-another-pool)).

How to confirm: `dnvctl sp get` shows the pool's
`sp_conf.bdev_conf.stripe_conf.unit` and
`sp_conf.bdev_conf.store_conf.cluster_size`, and the slice count as the
number of entries of `sp_conf.slice_id_list`. `dnvctl sp inspect` shows,
for each slice under `space.slice_list`, the store's bytes in use,
`used_data_bytes`. Read it before and after an `fstrim`, a few seconds
apart, as the primary's report lags the trim. The reply's
`obs_stamp.obs_time` is when the primary's agent read the stores, about
once every `cntlr_interval` of the cluster's health checks. So wait until
it has changed twice since the trim ended.

Safe steps: for a pool whose hosts count on discards, use at most four
slices with the default stripe unit and store cluster. Or name both as
equal on `dnvctl sp create`, `--stripe-size` and `--store-cluster-size` in
bytes. The gateway refuses with INVALID_ARGUMENT a stripe unit that is not
a power of two from 4 KiB to 1 MiB. It refuses a store cluster that is not
a power of two from 1 MiB to 32 MiB. It refuses a stripe unit times slice
count above 4 MiB, and that refusal names the largest unit that fits. The
store cluster is never below 1 MiB and the stripe unit never above it. So
the two are equal only at 1 MiB, with at most four slices. Above four
slices, only discards of nearly the slice count times the store cluster
free space. A volume's size must be a whole multiple of the slice count
times the larger of the two, which the gateway checks on `dnvctl td
create`. A pool whose volumes are snapshotted gives no space back on a
discard: delete the snapshots you no longer need, and the clusters only
they held come back.

Steps that can lose data: a discard deletes the data of the range it names,
as on any disk. `blkdiscard` on a volume deletes every block of it. So does
a file system's maker such as `mkfs.ext4`, which discards the whole device
unless told not to.

When to stop: the pool's space in use stays the same a minute after an
`fstrim` of a volume that has no snapshot, in a pool whose stripe unit
equals its store cluster: ask for help.

Tested: the end-to-end suite's ops case, stage 10, makes an ext4 file
system on a volume, writes and removes files and runs `fstrim`. It reads
the pool's bytes in use after each step, as above. They drop by the files'
whole store clusters, and a volume with a snapshot below it frees none. At
thirty-two slices the stripe unit is below the store cluster. There the
case logs what `fstrim` frees, which depends on where the file system put
the files, and checks that it frees none under a snapshot. Its setup checks
that a pool that names no stripe unit stores the narrowed one, whose
product with the slice count is within the bound. The lab's `discard` case
checks the store's discard on one slice and on four.

## A copy's speed

Words: the primary runs each group as a **mirror**, a RAID1 of the group's
legs. The mirror makes these copies, each through the primary's controller
node. Each copy goes from the group's healthy legs to the leg that needs
the data. It goes one **region** at a time, a fixed piece of the leg, 8 MiB
at the default (`--region-size` of `dnvctl sp create`):

- a **fill**: the new leg of a repair or a migration copies every region
  that holds data ([Move a leg to another disk node](#move-a-leg-to-another-disk-node));
- a **catch-up**: a leg that comes back after a short absence, as after a
  restart of its disk node, copies the regions it missed;
- a **resync**: after a start that was not clean, as after the primary's
  crash, the mirror compares the legs over every region that holds data.
  A host's read of a region not compared yet waits for that region;
- the **scrub**, which compares the legs and changes nothing
  ([The scrub](#the-scrub)).

A clone's copy is not the mirror's: the primary of the clone's pool copies
the source's data into the volume itself ([Move a volume to another
pool](#move-a-volume-to-another-pool)).

When: before you create a pool whose hosts' IO must not slow down much
while a copy runs; when a copy slows the hosts' IO too much; when many
copies run at once, as after a dead disk node starts a repair in every
group it held a leg of.

What dnv does alone: a pool's **fill rate**, `--fill-rate-mib-s` of
`dnvctl sp create`, in MiB per second, caps each of its mirrors' fills,
catch-ups, resyncs and scrubs. Zero, the default, is no cap. The primary
gives the rate to every mirror of the pool at each change. The rate is set
when the pool is created and no command changes it. A host's read that
waits on a region the resync has not compared yet jumps the queue and is
held to no cap. Nothing caps the sum. A dead disk node starts a fill in
every group whose leg it held, each at its own pool's rate. All of them
run through their pools' primaries and onto the disk nodes the new legs
land on. A clone's copy runs at its own pace: `--hydrate-batch` store
clusters, 4 at the default, then a pause of `--hydrate-pause-ms`, 50 ms at
the default. Both are set on `dnvctl clone create` and fixed for the
clone's life.

How to read a copy: `dnvctl sp get` shows the pool's rate as
`sp_conf.bdev_conf.fill_rate_mib_s`. In
`dnvctl cntlr inspect --id <primary cntlr id>`,
`cntlr_info.grp_id_to_mirror_info`, keyed by group id, shows each mirror.
Under `slot_list` it shows each leg's `state`. While a leg fills or catches
up, its `fill` shows `mode`, the regions copied, `done`, and of how many,
`total`. The resync shows under `resync`, with `active`, `done` and
`total`. `dnvctl migr get` shows the same for the group of a migration,
under `mirror`. A clone's copy shows under
`cntlr_info.clone_id_to_clone_info`, keyed by the clone's id, as
`hydrated` store clusters of `total`.

Safe steps:

1. For a pool whose copies must leave room for the hosts' IO, give
   `dnvctl sp create` a `--fill-rate-mib-s`. A copy takes its leg's data
   size over the rate: a 1 TiB leg at 100 MiB/s copies in about three hours.
   No copy of the mirror has a time limit, so a low rate makes a copy
   long, never one that cannot end.
2. For a pool that exists, the rate stays as created. To spread the load
   of many repairs at once, there is nothing to set: they run, each at its
   pool's rate.
3. For a clone, pick its batch and pause when you create it.

Steps that can lose data: none writes data. But a low rate keeps a group
longer on fewer copies. A second fault in that time can lose the group's
data, and with it every volume of the pool.

When to stop: a fill whose `done` does not grow for minutes while its leg's
`state` reads filling: ask for help.

Tested: the end-to-end suite's copy and react cases create their pools with
a fill rate. They check that the primary gives every mirror that rate, so
that each copy lasts seconds per region. The copy case's stage 04 runs a
migration's fill under it to the end. Its stage 02 and stage 07 slow a
clone by its pause. No test measures a copy's effect on the hosts' IO, or
many copies at once.

## The scrub

Words: the **scrub** of a group is its mirror's read of every healthy leg
over the regions that hold data, region by region, which compares the legs'
copies. A **mismatch** is a region whose legs differ. The mirror, a region
and the fill rate are as in [A copy's speed](#a-copys-speed).

When: the status read lists a `group` line whose text says that the
group's scrub found mismatching regions between its legs; the worker's log
holds a `scrub mismatches` record.

What dnv does alone: the worker asks the primary for the scrub of each
group of more than one leg once every `--scrub-days` of
`dnvctl cluster create`. That is 30 days at the default, from 1 to 365.
0 turns the scrub off, and the value is fixed for the cluster's life. A
new group's first scrub comes between half an interval and one and a half
after the group is made, so that a pool's groups spread out. The worker
asks for one scrub at a time in each pool. It asks only for a group whose
mirror runs with every leg healthy, and which has no repair, no
migration, no forced-start mark and no operator in charge. It asks only at
the levels `READWRITE`, `READONLY` and `NO_CLONE`, where its reactions run
([Change a pool's level](#change-a-pools-level)). The scrub runs at the
pool's fill rate, through the primary. While it compares a region, the
hosts' writes to that region wait and their reads go on. It changes
nothing: it counts the mismatching regions and records the first of them.
The worker logs the count once per change, and the status read shows it
while the group's mirror reports it. A read error during the scrub fails
that leg, as any read error does, and the worker's leg repair then
replaces the leg. A scrub that does not end within two days is given up,
and the group waits for its next time. The mirror goes on with a scrub the
worker gave up. A scrub also goes on through a leg's failure and beside a
repair's copy, each at the fill rate. It compares the healthy legs alone.
Some regions count as done with no compare: a region whose copies may
differ for a reason the mirror knows. An example is a region before the
mirror's compare of the legs after a crash reaches it. Another is a
region after a write that failed on every leg. So a scrub that ended with
no mismatch says nothing of a leg that was out during it, nor of a region
it counted with no compare.

How to confirm: in `dnvctl cntlr inspect --id <primary cntlr id>`,
`cntlr_info.grp_id_to_mirror_info`, keyed by group id, shows each mirror's
`scrub`. It shows `active` while one runs, the regions compared, `done`,
of `total`, and the count `mismatches`. For the group whose scrub the
worker asks for, it shows the first mismatching regions in
`mismatch_region_list`. `dnvctl sp get` shows each group's schedule under
its `scrub`, each time in Unix seconds. `next_epoch` is the time of its
next scrub and `request_epoch` the time the worker asked. `done_epoch` is
the end of its last scrub, and `bound_epoch` the end of its last one given
up.

Safe steps: none repairs a mismatch. A mismatch means that two copies of
a region differ somewhere in it. A region counts as holding data as soon as
one of its store clusters is in use, and the scrub compares the whole
region. But dnv makes the legs equal only in the store clusters that were
written. The rest of such a region holds what each leg held before. That
differs on disks that were used before, after a discard, and after a leg
was replaced. The pool never reads a block it has not written, so legs
that differ only there read the same wherever a volume or a store has data.
A count above zero therefore does not by itself say that data differs, and
nothing dnv shows tells the two cases apart. Keep the count and the first
regions. A copy of a region that does differ in written data can read
differently from one read to the next, with no error. That is because the
mirror sends each read to whichever healthy leg is least busy.

Steps that can lose data: a repair or a migration of a leg of the group
copies each region from one healthy leg of the group. That leg may hold
the wrong copy, and the new leg then holds it too. Do not start one to
settle a mismatch without help.

When to stop: a mismatch count together with a fault you know of in one
leg's disk, such as a disk that returned wrong data, or a host that reads
different data from one read to the next. Ask for help then. A count alone
is no reason to stop, and no reason to repair or migrate a leg.

Tested: the lab's `scrub` case scrubs a clean group, a group with one leg's
copy of a data block changed, and one with a copy of a store metadata
block changed. Each change is found as one mismatching region, with
nothing changed. The case also runs a scrub under load that meets a read
error, which fails the leg. The worker suite's stage 7 of its scrub
schedule asks for a due group's scrub over fake agents. It ends the scrub
when the fake reports it done, and logs its mismatches. No end-to-end case
runs a scrub.

## One pool for each volume

When: before you give each volume a pool of its own, rather than many
volumes in one pool. The CSI driver, dnv's driver for Kubernetes, does so
for every Kubernetes volume. A pool per volume keeps each volume's data
apart, as dnv promises between pools.

What it costs, for the CSI driver's shape of one slice, two legs and two
cntlrs, from dnv's ceilings:

- Two cntlrs, on two controller nodes. A controller node holds at most
  256 cntlrs, so a cluster holds at most 128 such volumes for each
  controller node it has. A cluster holds at most 4096 pools, a deleted
  one counted until its drain ends.
- Subsystems on the controller nodes: each cntlr holds on its controller
  node one subsystem for each of its pool's subsystems, and one for each of
  the pool's transfers. A controller node's `dnv_tgt` holds 1023 at most.
  The CSI driver's pools hold one subsystem each, so 256 cntlrs take 256.
  Nothing counts them for you. Pools of several subsystems or transfers can
  reach the limit before the cntlr ceiling, and a cntlr whose subsystem is
  refused reads unhealthy ([the scope page](scope.md)).
- Four sides at the create, one on each leg of the slice's metadata group
  and of its first data group. Each data group auto-grow adds takes two
  more, and each repair's or migration's new leg one more. The CSI
  driver makes the first data group an eighth of the volume, rounded up to
  whole extents. Auto-grow adds groups of that size until they cover the
  volume, so a full volume holds about 18 to 20 sides. A disk node holds at
  most 1024 sides. One machine's disk nodes together hold 4095 at the
  shipped subsystem limit, the most leg exports its `dnv_tgt` takes.
- Whole extents: those of the metadata group, and on every leg at least
  one for the first data group, however small the volume.
- Only the primary connects to the legs: 4 to about 20 NVMe-oF connections
  from the primary's controller node to the disk nodes for each volume.
  Each has a few queue pairs, which take memory of the disk node machine's
  `dnv_tgt`.
- The worker checks each cntlr and each side every check round, 2 seconds
  at the default: 6 to about 22 such objects for each volume.

How to confirm: `dnvctl cluster get-capacity --leg-cnt 2 --cntlr-cnt 2 --slice-cnt 1`
says how many more such pools fit and which limit the cluster reaches
first ([The cluster's capacity](#the-clusters-capacity)).

What dnv does alone: the worker drives each pool on its own, and a
controller node's agent builds many pools at once. At a failover, the
pools' metadata loads follow one another on one thread of the new
primary's `dnv_tgt`. So a controller node that holds many primaries takes
longer to fail over all of them ([the scope page](scope.md)).

Safe steps: a storage class is the Kubernetes record that names the cntlrs
of each volume's pool. A class with one cntlr, `cntlrs: "1"`, doubles the
volumes the controller nodes can hold. The cost is what
[A one-cntlr Kubernetes volume after a cntlr replacement](#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement)
says: such a volume has no standby to fail over to. One leg, `legs: "1"`,
halves its sides and gives up its redundancy. Many volumes in one pool
share its cost, and their data is not kept apart from each other.

Steps that can lose data: none.

When to stop: `dnvctl cluster get-capacity` says that a ceiling is close
and you need more volumes: add controller nodes or disk nodes first.

Tested: the end-to-end suite's many case runs only when it is named. It
builds up to eight one-slice pools on three controller nodes, and writes
to every one of them from two hosts. It cuts the controller node that
holds the most primaries: each of its pools fails over once, and no write
fails. The csi suite's volume case checks the capacity Kubernetes shows.
No test builds tens of pools on one controller node, or a disk node at its
side ceiling. The counts for each volume above are read from the design,
not measured.

## Change a volume's hosts

Words: a subsystem's **list** is the hosts that may connect to it, by host
NQN, the name an NVMe host gives when it connects. A host **taken off** the
list is one that the list held before a change and does not hold after it.
A host's **controller** on a controller node is the NVMe-oF target's record
of that host's link to one subsystem there. A host holds one on each
controller node it reaches the volume through, the primary's and each
standby's. Every cntlr of a pool builds the subsystem on its controller
node, and its `dnv_tgt` admits exactly the hosts of the list: an empty
list admits none.

When: a host must stop using a volume, or another host must start.

How to confirm the change: `dnvctl ss list` shows each subsystem by its NQN,
with its `ss_id` and its list, `allowed_hosts`. After the change, read the
pool's revision with `dnvctl sp get`, `sp_rev.revision`, and its cntlrs.
Then run `dnvctl cntlr inspect --id <cntlr id>` for each cntlr, primary and
standby. Once its `applied_revision` is that revision or a later one, the
subsystem's row, under `cntlr_info.ss_id_to_subsystem` at the subsystem's
`ss_id`, reads:

- `RES_STATUS_OK` once the list on that controller node is the new one and
  no controller of a host taken off is left there;
- `RES_STATUS_PENDING` with `removal of hosts <nqn> waits: gates <names>
  hold IO` while a namespace of the subsystem holds IO on that node, as
  during a failover's hold or a park's drain. The agent takes a host off
  only once every namespace of the subsystem is idle. The target ends a
  removed host's controllers only once their IO has ended, and IO that a
  gate holds ends only with its hold;
- `RES_STATUS_PENDING` with `hosts <nqn> are off the list; their
  controllers remain` while the host is off the list and its controllers
  have not ended yet;
- `RES_STATUS_ERROR` with `remove host <nqn>:` and the cause when the
  node's `dnv_tgt` refused the removal.

What dnv does alone: the gateway writes the new list and raises the pool's
revision, the cdc shows the subsystem only to the hosts of the new list,
and the worker sends each cntlr its syncup. Each controller node's agent
adds the new hosts at once. It takes a host off the list once the
subsystem's namespaces are idle. The removal ends the host's controllers
there, and the agent watches them go, for two minutes at most. Meanwhile
the hosts left on the list are served as before. The host taken off sees
its controllers fail, and its connects are refused from then on. Its
kernel fails the IO it holds once it gives the controllers up. That is
after its controller loss timeout, or sooner on a host connected with a
fast-fail timeout. A controller of the host may still be there when the
watch ends. It is watched no more: the agent logs `cn host's controllers
remain`, with the subsystem and the host, and the row reads
`RES_STATUS_OK`. That controller keeps its path, and the host its access
to the volume through it. This lasts until the host disconnects or the
controller node's `dnv_tgt` restarts ([the scope page](scope.md)). A
pending row starts no failover. An error row on a primary fails it over at
the pool's threshold, as for any error row, where the pool has an enabled
standby with no health epoch. An error row on any cntlr brings its
replacement after the pool's `cntlr_unhealthy`, 600 seconds at the
default.

Safe steps:

1. On each host you take off, stop the volume's users and unmount it.
2. Run `dnvctl ss set-hosts --nqn <subsystem nqn> --hosts <nqn>,<nqn>`.
   `--hosts` is the whole new list: name every host that stays. An empty
   `--hosts=` takes every host off, and the subsystem then admits no host
   and the cdc shows it to none. A list holds at most 8 hosts; a longer one
   is refused with INVALID_ARGUMENT.
3. Confirm the change on every cntlr, as above.
4. On a host you took off, `nvme disconnect -n <subsystem nqn>` drops what
   is left of its paths. A host that uses nvme-stas drops them itself once
   the cdc no longer lists the subsystem to it.
5. Before you give the volume to another host, check that no node logged
   `cn host's controllers remain` for the host you took off. Where one did,
   run step 4 on that host first.

Steps that can lose data: a host taken off while it writes has its writes
fail. A write that failed may or may not have reached the volume, so its
data is unknown. A host left off the new list by mistake loses its
controllers the same way: give the list again with that host, and it can
connect again. A host whose controller outlived the agent's watch can still
write the volume. Another host you gave the volume to may write it at the
same time, and then the two file systems overwrite each other.

When to stop:

- The row reads `RES_STATUS_PENDING` with `gates <names> hold IO` for more
  than a minute. Then a namespace's IO is held on that node, as by a gate
  that waits for a failover, or by a park whose drain does not end. Read
  the cntlr's other rows, and [Read what is wrong](#read-what-is-wrong);
  the removal follows once that IO ends.
- The row reads `RES_STATUS_ERROR`: ask for help.
- A node logged `cn host's controllers remain` and the host cannot
  disconnect, as when it is unreachable: the host keeps its path to that
  controller node. Ask for help.

Tested: the lab's `host_acl` case shows that an empty list admits no host,
and that a list admits exactly its hosts, on the primary and on the
standby. It shows that two pools that name one NQN on one controller node
do not mix. Its `host_cut` case takes one of two writing hosts off a
volume's list on both controller nodes: the host's IO fails, and the other
host's goes on. It takes a host off while a namespace's gate holds IO,
which waits for it, and it empties the list. The csi suite waits, at every
detach of a Kubernetes volume, for the primary to end the old host's
controllers. No end-to-end case takes a connected host off a list with
`dnvctl ss set-hosts`.

## Snapshots

Words: a snapshot's **origin** is the volume it is made from. A volume is
**recorded as created** once its primary has built it in every slice;
`dnvctl td list` shows `created`. A **take** is the primary's making of
the snapshot in every slice's store, the thin-provisioning layer of each
slice. Below the origin and the snapshot it puts a hidden read-only copy
of the origin. Both then share that copy until either writes.

When to use: to keep a volume's blocks as they are at one moment, for
example before a risky change on a host, or to copy them off while the
volume goes on serving.

What dnv does alone: the primary takes the snapshot in every slice within
one pause of the origin's IO, up to ten seconds. Writes in flight end
first, and the hosts' new IO to the origin waits for that moment. A take
that does not complete in every slice within the pause is called off and
undone. The next try comes about 30 seconds later, with a pause of its
own; nothing ends the tries. A crash of the primary can cut a take short,
with some slices taken and others not. The next primary then deletes that
take and takes the snapshot again. So a snapshot holds one moment of its
origin in every slice, never two. The worker records the snapshot as
created once the primary reports it in every slice. Only then does the
primary export it through a namespace. The primary waits, and makes no
take and no pause, while the origin is a clone's destination whose copy
is not whole. It waits too while a slice's store is not up, or has too few
free metadata pages for a take. It also waits at the level `NO_STORE` and
further down ([Change a pool's level](#change-a-pools-level)).

Safe steps:

1. Make the origin's data whole on the host first: stop the application's
   writes and run `sync`, or freeze a mounted file system with
   `fsfreeze -f <mount point>`. A snapshot holds what the volume held, as
   after a power cut: data that is still in a host's memory is not in it.
2. Create it: `dnvctl td create --name <snapshot> --ori <origin> --size 0`.
   A size of 0 gives the snapshot the origin's size. Any size other than
   the origin's is refused with INVALID_ARGUMENT. The gateway refuses the
   snapshot with the error code FAILED_PRECONDITION while the origin is not
   recorded as created. A snapshot counts as a volume: a pool holds at most
   1024 volumes, and the next create is refused with RESOURCE_EXHAUSTED. A
   snapshot of a snapshot is allowed.
3. Wait until `dnvctl td list` shows `name_to_td.<snapshot>.created` true.
   The primary takes the snapshot after the create has answered, so keep
   the application's writes stopped, or the file system frozen, until
   then. When it is not created within about a minute, go on to step 4 all
   the same, since the host's writes wait while the file system is frozen.
   The primary goes on trying. A snapshot it takes after step 4 holds the
   volume as at that later moment, as after a power cut, not as at the
   freeze: never take it for the copy from before your change. Then see
   When to stop.
4. Let the writes go on, or thaw the file system:
   `fsfreeze -u <mount point>`.

A snapshot is a volume of its own. A namespace exports it as any volume,
or shows it to the origin's hosts in the origin's place (see [Park a
namespace](#park-a-namespace)). It must not do both at once: the gateway
lets two namespaces export one volume, and two hosts would then write it.
The origin can be deleted once each of its snapshots is recorded as
created, and the snapshots stay. The gateway refuses the origin's delete
with FAILED_PRECONDITION while one is not, and names it.

What a snapshot costs: while it lasts, a discard frees no space of the
origin or of the snapshot ([Stripes and discards](#stripes-and-discards)).
Each write to a block the two still share takes a new store cluster. Each
snapshot also takes metadata pages of every slice's store, and a store's
metadata region does not grow. At the defaults a slice holds a few tens of
snapshots of a volume the size of the pool ([A pool's
space](#a-pools-space) shows how to read the pages in use). The status read
lists a slice store whose metadata pages run low.

Steps that can lose data: deleting a snapshot deletes its blocks. A
snapshot that is not created yet may be deleted, which ends its tries.
After an etcd restore, create no volume and no snapshot before the
restore's id step ([Restore etcd from a backup](#restore-etcd-from-a-backup)).
A new one could take the id, and the remains, of a volume made after the
backup.

When to stop: the snapshot stays `created` false for minutes. Then read
`dnvctl cntlr inspect --id <primary cntlr id>`. The snapshot's rows are
under `cntlr_info.td_id_to_volume`, at the snapshot's `td_id`, one for
each slice under `slice_id_to_lvol`. They read `RES_STATUS_PENDING`, and
their details say what holds the take. Its origin may be a clone that
still copies, or a store may not be up. It may be a store's metadata pages
(free, of total, and what a take needs), a failed try and when the next
comes, or the origin's gates. A store short of metadata pages stays so:
delete other snapshots or volumes of the pool, or delete this snapshot.
For any other cause that lasts, ask for help. A snapshot that you no
longer want can be deleted while it is not created: `dnvctl td delete
--name <snapshot>`.

Tested: the end-to-end suite's ops case, stage 06, makes a snapshot with
`--size 0` and waits until it is recorded as created. It checks its size,
its origin and which of its store clusters hold data. Its stage 10 checks
that a discard frees nothing under a snapshot. The lab's `snapshot` case
holds each snapshot against what its origin's hosts wrote up to the pause,
at one slice and at four. Its `snapshot_torn` case kills the primary at
each step of a take, and checks the snapshot the next primary makes. Its
`snapshot_delete_order` case deletes snapshots and origins in both orders.
The host's `sync` or `fsfreeze` of step 1 and a store short of metadata
pages for a take are not tested.

## Park a namespace

Words: to **park** a namespace is to set it suspended. Every cntlr then
reports it ANA inaccessible to the hosts. The primary's **gate** of the
namespace fails every IO. The gate is the device under the namespace that
passes, holds or fails its IO. The primary waits until no IO it took
before is still in flight, up to ten seconds: the namespace is then
**drained**. The hosts keep the namespace and its paths, and no host can
read or write the volume through it. A **parked** namespace serves again
once it is resumed.

When to use: before you read a volume's written blocks with
`dnvctl td get-bm`, which refuses a volume that a namespace still serves.
Also around a change of the volume a namespace exports, with
`dnvctl ns set-dev`, such as showing a snapshot to the hosts in the
volume's place.

What dnv does alone: the worker sends the change to each cntlr, and the
namespace stays parked until you resume it, with these exceptions. A
transfer made with `--auto-suspend` parks the namespace it exports while
the transfer lasts, and `dnvctl xfer delete` without `--force` leaves it
parked. While a clone made with `--auto-resume` copies into the volume,
the volume's namespaces serve whatever their flag says. When a clone's
copy is whole, the worker sets every namespace of that volume back to
serving, and `dnvctl clone delete` does the same ([Move a volume to
another pool](#move-a-volume-to-another-pool)). A parked namespace stays
parked across a failover and at every level: the pool's read-only level
does not unpark it.

While a namespace is parked, a Linux host's IO to it waits and does not
fail, since every path reports it inaccessible. A `sync` on that host
waits with it. Some hosts give up on a namespace whose every path stays
inaccessible past a timeout of their own, as an SPDK host does after about
ten seconds. Such a host fails that IO instead.

Safe steps:

1. On each host that uses the volume, stop its users and unmount it.
2. Park it: `dnvctl ns set-suspended --nqn <nqn> --idx <namespace index>`.
3. Confirm in `dnvctl cntlr inspect --id <primary cntlr id>`, under the
   `ns_id` that `dnvctl ss list` shows for the namespace.
   `cntlr_info.ns_id_to_gate_info.<ns_id>.parked_drained` reads true. The
   gate's row, `cntlr_info.ns_id_to_gate.<ns_id>`, reads `RES_STATUS_OK`
   with the reason `RES_REASON_PARKED`.
4. Make the change. To show another volume to the hosts in this one's
   place, run `dnvctl ns set-dev --nqn <nqn> --idx <namespace index> --td
   <volume>`. The other volume must be of the same size: the gateway
   refuses another size with the error code FAILED_PRECONDITION, since the
   hosts keep the size they read. It also refuses while the namespace is a
   transfer's origin, and a volume that a transfer's origin lies on. It
   does not check that the other volume is recorded as created: wait for
   that in `dnvctl td list` first. Nor does it check that no other
   namespace exports the other volume. `dnvctl ss list` shows each
   namespace's `td_id` in `ns_list`, and `dnvctl td list` each volume's.
   So pick a volume whose `td_id` no namespace shows. With a snapshot as
   the other volume, the hosts read and write the snapshot from then on.
   The old volume keeps its blocks as they were, unchanged, until a
   namespace points at it again or it is deleted. The namespace keeps its
   identity, so the hosts see the same device.
5. Resume it: `dnvctl ns set-suspended --nqn <nqn> --idx <namespace index>
   --suspended=false`. Write `=false`: `--suspended false`, with a space,
   is refused.
6. On the hosts, mount the volume again.

Steps that can lose data: a change of the volume under a namespace that a
host still has mounted. The host keeps the old volume's blocks in its
memory, mixes them with the new volume's, and can write them to the new
volume later. A change onto a volume that another namespace exports loses
data too, as with a snapshot exported to another host to copy it off. Two
hosts then mount and write one volume, and each host's file system
overwrites what the other's wrote. A park leaves the data as it is. But a
write a host still sends during the park waits, and lands on the volume
the namespace points at when it serves again: the new one after step 4.

When to stop: `parked_drained` does not read true a minute after the park.
Or the gate's row reads `RES_STATUS_ERROR` or `RES_STATUS_PENDING` with
details that say the drain does not end. Then resume the namespace and ask
for help before you change the volume.

Tested: the end-to-end suite's ops case, stage 07, parks a namespace. It
sees it parked and drained on the primary, and inaccessible on the host
with the host's device kept. It resumes it and checks the data. It then
points the namespace at a new volume of the same size, which the host
reads as zeros. Then it points it at a snapshot of the first volume, whose
data the host reads and whose first MiB it overwrites. Last it points it
back to the first volume, which must still hold its data whole, so the
write went to the snapshot alone. The lab's `park` case parks a namespace
for longer than the host's IO timeout under a host's load, which only
pauses. It keeps the namespace parked across a planned handover, and parks
it at the read-only level. The gateway suite checks that the written-block
read refuses a volume whose namespace is not parked. The stage points the
namespace while it serves, after the resume: the change of step 4 on a
parked namespace is not tested.

## Move a volume to another pool

Words: the **source pool** holds the volume now and the **destination
pool** is to hold it. The **origin** is the volume to move, and the
**origin namespace** the namespace that exports it. This origin is not a
snapshot's origin, as in [Snapshots](#snapshots): it need have no snapshot.
The move is a **transfer** in the source pool and a **clone** in the
destination pool. The transfer exports the origin read-only, under a
subsystem of its own, to the destination's controller nodes alone. For
the clone, the destination pool's primary copies the origin into a new
volume. The clone serves at once. A store cluster that the copy has not
reached yet is read from the source, and the copy fills the rest in the
background. A store cluster is the unit in which a slice's store gives
space. Below, `--sp <source>` and `--sp <destination>` pick the pool of
each command.

When to use: a volume must leave its pool while its hosts keep using it,
for example to empty a pool before you delete it, or to give the volume a
pool of another shape.

Before you start, check four things:

1. The two pools' cntlrs: no controller node may hold a cntlr of both
   pools, and the gateway checks this at step 3 too. Their cntlid slots
   must differ, so that a host can join both pools' paths into one device.
   The cntlid slots are the ranges of NVMe controller ids a pool's exports
   use. `dnvctl sp get` of each pool shows each cntlr's `addr_port` and
   `cntlid_slot`. Create the destination pool with `--slots` naming slots
   none of the source's cntlrs uses, and with `--cn-black` naming the
   source's controller nodes, by their `addr_port`. A cntlr that breaks
   this moves to another controller node as step 3 of [Remove a
   node](#remove-a-node) says. A cntlr of the destination may run on a
   machine that is one of the volume's hosts. The transfer exports the
   volume under an identity of its own, which such a machine takes beside
   the origin's.
2. The limits: a subsystem's list of hosts holds at most 8 host NQNs, a
   pool at most four subsystems, four transfers and 64 clones. The transfer
   is refused with FAILED_PRECONDITION while another namespace of the
   source pool also exports the origin's volume. It is refused too while
   the volume is the destination of a clone whose record still stands, as
   for a volume moved into the source pool a short while before. That
   refusal names the clone: wait until its `dnvctl --sp <source> clone get`
   answers NOT_FOUND.
3. The size: the new volume must have exactly the origin's size, `size` in
   `dnvctl --sp <source> td list`. The destination pool must be able to
   make it: the size must be a whole multiple of its slice count times the
   larger of its stripe unit and its store cluster. `dnvctl sp get` shows
   those as `sp_conf.bdev_conf.stripe_conf.unit` and
   `sp_conf.bdev_conf.store_conf.cluster_size`. Otherwise step 2 is refused
   with INVALID_ARGUMENT. The destination must also be able to hold the
   volume whole. The most it can hold is its slices times the data groups a
   slice may hold (`--max-data-groups`, fixed at its create) times one data
   group's data size (set by its `--init-ext-cnt`). A larger volume is
   refused with INVALID_ARGUMENT, and the message says what the pool "can
   ever hold" ([A pool's space](#a-pools-space)). A destination always
   passes when it has the source's slice count, stripe unit, store cluster
   and extent size, and a `--max-data-groups` and an `--init-ext-cnt` no
   smaller than the source's. The destination's primary refuses a clone
   into a volume of another size and copies nothing.
4. The destination pool's level is `READWRITE`: at `NO_CLONE` and further
   down its primary copies nothing ([Change a pool's
   level](#change-a-pools-level)).

Safe steps:

1. Read the origin: `dnvctl --sp <source> ss list` shows the subsystem's
   NQN, its list of hosts, `allowed_hosts`, and in `ns_list` the origin
   namespace's `ns_idx`, `ns_id`, `td_id`, `dev_uuid` and `dev_nguid`.
   `dnvctl --sp <source> td list` shows the volume with that `td_id`, its
   name and its `size`.
2. In the destination pool, create a new volume of the same size:
   `dnvctl --sp <destination> td create --name <new volume> --size <size>`.
   Wait until `dnvctl --sp <destination> td list` shows it recorded as
   created. It must be a new volume that no host ever wrote: the copy skips
   the store clusters the source holds no data in, and those keep what the
   new volume holds. The destination's primary refuses a clone into a
   volume that holds data in any slice or has a snapshot. The clone's line
   in `dnvctl cluster get-status` then shows the refusal. The volume keeps
   what it holds, and the clone is deleted with `--force`.
3. In the destination pool, create the subsystem with no hosts, if that
   pool does not hold it yet: `dnvctl --sp <destination> ss create --nqn
   <nqn> --share-nqn`. Without `--share-nqn` the gateway refuses an NQN
   that another pool of the cluster holds, with FAILED_PRECONDITION naming
   that pool. With it, the gateway refuses while a controller node holds a
   cntlr of both pools, and names the node: a node's `dnv_tgt` holds one
   subsystem for each NQN. With or without it, the gateway refuses a name
   that two other pools hold: at most two pools share one subsystem name.
   The gateway checks the other pools as they stand when the create
   starts. So do not create a subsystem of this name in a third pool at
   the same time.
4. Create the namespace there, parked, at the origin's index and with its
   identity: `dnvctl --sp <destination> ns create --nqn <nqn> --idx
   <ns_idx> --td <new volume> --uuid <dev_uuid> --nguid <dev_nguid>
   --suspended`.
5. Only then give the destination's subsystem the origin's list of hosts:
   `dnvctl --sp <destination> ss set-hosts --nqn <nqn> --hosts
   <allowed_hosts>`, the NQNs separated by commas.
6. In the source pool, create the transfer:
   `dnvctl --sp <source> xfer create --name <transfer> --ori-nqn <nqn>
   --ori-idx <ns_idx> --auto-suspend`. Its reply holds the transfer's id,
   `xfer_id`. Give no `--hosts`: dnv lets the destination pool's
   controller nodes in by itself, a new cntlr of that pool too.
   `--auto-suspend` parks the origin namespace ([Park a
   namespace](#park-a-namespace)), and the hosts' IO waits from now until
   the clone serves. Without the flag, which is off by default, the hosts
   go on writing the origin during the copy. Check the transfer with
   `dnvctl --sp <source> xfer get --name <transfer>`: `auto_suspend` true.
7. Wait until the source's primary reports the origin parked: in
   `dnvctl --sp <source> cntlr inspect --id <source primary cntlr id>`,
   `cntlr_info.ns_id_to_gate_info.<ns_id>.parked_drained` reads true.
8. Work out the transfer's NQN,
   `nqn.2024-01.io.dnv:4:<cluster id>:<source pool id>:<transfer id>`, each
   id in hex with 16 digits. Run
   `printf 'nqn.2024-01.io.dnv:4:%016x:%016x:%016x\n' <cluster_id> <sp_id>
   <xfer_id>`, with the `cluster_id` of `dnvctl cluster get` and the
   source pool's `sp_conf.sp_id` of `dnvctl --sp <source> sp get`. Read
   there too the source's slice count, the number of entries of
   `sp_conf.slice_id_list`, its stripe unit and its store cluster. The
   source primary's `cntlr inspect` of step 7 shows the same NQN, as
   `res_name` under `cntlr_info.xfer_id_to_subsystem.<xfer_id>`.
9. In the destination pool, create the clone:
   `dnvctl --sp <destination> clone create --name <clone> --dst-td <new
   volume> --src-nqn <transfer NQN> --src-idx 1 --src-slices <the
   source's slice count> --src-stripe <its stripe unit> --src-cluster <its
   store cluster> --auto-resume`. A transfer exports one namespace, number
   1, whatever the origin's number. The gateway refuses with
   INVALID_ARGUMENT a layout number other than the source pool's, and the
   message names both. The destination's primary reaches the transfer
   through the source pool's cntlrs as they stand, after a failover too.
   So the four address flags of the source, `--src-tr-type`,
   `--src-tr-addr`, `--src-tr-svc-id` and `--src-adr-fam`, are not used
   for a transfer of this cluster, and their defaults pass. Type
   `--auto-resume`, which is off by default. Without it the destination's
   namespace stays parked until the copy is whole, and the hosts have no
   path that serves for that time. With it the namespace serves once the
   destination's primary has started the copy, shortly after the clone is
   made. A clone the primary refuses leaves it parked: see When to stop.
   Run `dnvctl --sp <destination> clone get --name <clone>` once now, and
   see that it shows the clone and its `clone_id`.
10. To shorten the copy, give the clone the lists of the store clusters
    the origin holds no data in ([Read a volume's written
    blocks](#read-a-volumes-written-blocks), below). Without them the clone
    copies every store cluster.
11. Hosts that use nvme-stas find the destination's paths through the cdc.
    A host that connects by hand connects to the destination's controller
    nodes, at the addresses `dnvctl --sp <destination> sp get` shows in each
    cntlr's `nvme_tr_conf`. A host joins the paths of both pools into one
    device, as they show one subsystem NQN and one namespace identity. The
    destination's primary serves it, ANA optimized, while every path into
    the source reads inaccessible.
12. Wait until the copy is whole: `dnvctl --sp <destination> clone get
    --name <clone>` fails with NOT_FOUND once the clone has left by itself.
    Meanwhile, in `dnvctl --sp <destination> cntlr inspect --id <primary
    cntlr id>`, `cntlr_info.clone_id_to_clone_info.<clone_id>` shows the
    store clusters copied, `hydrated`, of those to copy, `total`, and
    `detached` once the volume needs its source no more.
13. Then end the transfer, without `--force`: `dnvctl --sp <source> xfer
    delete --name <transfer>`. The origin namespace stays parked. The
    gateway refuses the delete, naming the clone, while a clone of this
    cluster that copies from the transfer still stands, until its `clone
    get` answers NOT_FOUND.
14. Delete the origin in the source pool: first `dnvctl --sp <source> ns
    delete --nqn <nqn> --idx <ns_idx>`, then `dnvctl --sp <source> td
    delete --name <origin>`. Delete the subsystem with `dnvctl --sp
    <source> ss delete --nqn <nqn>` once it holds no namespace. The cdc
    then stops showing the source's paths, and hosts that use nvme-stas
    drop them. `dnvctl sp delete` of the source pool refuses a pool that
    still holds a volume, a subsystem, a clone or a transfer. A migration
    needs no step, since the pool's delete removes it and frees its new
    leg's side.

What dnv does alone: every cntlr of the source pool parks the origin
namespace. It exports the origin under the transfer's own NQN and
identity, failing writes. The source's primary serves that export to the
destination's controller nodes. The destination's primary connects to the
transfer through every cntlr of the source. It makes the new volume a
clone of it in every slice, and serves it at once. A host's write lands in
the new volume, and a read of a store cluster not copied yet goes to the
source. In the background the primary copies every store cluster the
source holds data in and the new volume does not hold yet. It copies a few
at a time, with a pause between ([A copy's speed](#a-copys-speed)). A
failover of either pool loses no copied data. The destination's new
primary goes on from what the new volume holds, and the source's new
primary serves the transfer. When the copy is whole, the primary checks
it, detaches the volume from its source and reports the clone detached.
The worker then sets the destination's namespace to serving in its stored
state and removes the clone, and `dnvctl clone get` answers NOT_FOUND.
Nothing ends the transfer: step 13 is yours.

When the destination's primary cannot read the source, the copy waits. So
do the hosts' reads of store clusters not copied yet, and their writes to
part of such a cluster. After the gate's hold, 10 seconds at the default,
they fail with a path error. The store clusters copied already serve as
usual. The primary tries again, and resets its own connections to a source
that stays silent past ten seconds. The worker does not take it for a
fault of the primary: no failover comes, and nothing ends the wait but the
source's return.

Steps that can lose data:

- Creating the destination's namespace without `--suspended`: the hosts
  on its subsystem's list read the new, empty volume beside the origin
  under the same name and identity.
- Creating the transfer without `--auto-suspend`: the origin namespace
  keeps serving. With `--auto-resume` the destination's namespace serves
  as soon as the copy starts, under the same NQN and namespace identity.
  So the hosts have two serving copies of one volume and write to either.
  The copy misses each write to the origin in a store cluster it has
  already copied.
- Creating the clone before step 7 shows the origin parked: for that
  moment both pools can serve writes of the volume.
- A host's discard during the copy of a store cluster not copied yet is
  not remembered: once the copy reaches it, the range reads the source's
  bytes again, not zeros. A file system does not read the ranges it
  discards. Anything else on the host that counts on reading zeros there
  must use Write Zeroes instead, or wait for the copy to end.
- Aborting the move. With `--auto-resume` the destination serves the hosts
  from the copy's start on, shortly after the clone's creation. Every
  write it took is only on the new volume: an abort loses all of them.
  First stop the volume's users on each host and unmount it, while the
  destination still serves. The hosts' file systems hold in their memory
  what they wrote through it. They would later write that onto the origin
  and mix the two copies, as [Park a namespace](#park-a-namespace) warns.
  Then delete the destination's namespace with `dnvctl --sp <destination>
  ns delete`. Then delete the clone with `dnvctl --sp <destination> clone
  delete --force`, and poll `dnvctl --sp <destination> clone get --name
  <clone>` until it answers NOT_FOUND. Only then end the transfer with
  `dnvctl --sp <source> xfer delete --force`, which the gateway refuses
  until then. That delete serves the origin again, ANA optimized; mount
  the volume again after that. The order matters: a clone's delete sets
  every namespace of its volume back to serving. So a namespace still
  there would serve the partial copy to the hosts beside the origin.
  `dnvctl clone delete --force` skips the proof that the copy is whole, and
  returns once the clone is marked as deleting. The destination's primary
  then detaches the new volume from the source, so that it keeps the store
  clusters copied and reads zeros in the others. Only then does the worker
  remove the clone. That wait may not end, as when no primary of the
  destination pool answers. Then delete the new volume with `dnvctl --sp
  <destination> td delete`. The gateway takes that delete for the volume
  of a clone being deleted, and it ends the wait. So the origin does not
  stay parked behind a pool that does not answer.
- A clone refused after the transfer was made leaves the origin namespace
  parked, with no path that serves IO, until `dnvctl --sp <source> xfer
  delete --force`. Make checks 1 and 3 first.
- A new volume that holds data or whose size is not the origin's: the
  destination's primary refuses the clone (step 2, check 3), and the
  destination's namespace stays parked. A `clone delete --force` then sets
  it serving that volume as it is to the hosts, under the origin's
  identity, unless you delete the namespace first (When to stop).

When to stop:

- `clone create` is refused at step 9 with INVALID_ARGUMENT because a
  layout number differs from the source pool's: nothing was made, so run
  step 9 again with the numbers the message names.
- `dnvctl cluster get-status` shows a line whose object is `clone <clone>`.
  Its text begins `not started: destination holds data`, or `not started:
  source size differs`, with what the primary found. It means that the
  destination's primary refused the clone and copies nothing. The
  destination's namespace stays parked, `--auto-resume` or not, and the
  hosts' IO waits, as the origin stays parked too. The clone's forced
  delete sets every namespace of its volume serving. That would serve the
  new volume as it is, empty or with what it held, to the hosts under the
  origin's identity. So first delete the destination's namespace, with
  `dnvctl --sp <destination> ns delete`. Then delete the clone with `dnvctl
  --sp <destination> clone delete --name <clone> --force`. Wait until
  `clone get` answers NOT_FOUND, and delete the new volume. Then create a
  new volume of the origin's size and its namespace again, as steps 2 and 4
  say. Go on from step 9: the subsystem, its list of hosts and the transfer
  stand, and the origin stays parked.
- `clone create` is refused for any other reason: no clone was made. Delete
  the destination's namespace with `dnvctl --sp <destination> ns delete`.
  Then end the transfer with `dnvctl --sp <source> xfer delete --force`.
  That loses nothing while no clone served. Fix the cause before you start
  again.
- For a minute or more, a line whose object is `clone <clone>` says that
  the clone is being deleted and waits for the primary to detach its volume
  from the source. The text goes on with what the primary found of the
  source. Check the source as the next item says. When the source is gone
  for good, delete the new volume, its namespace first. That ends the wait
  and loses what the volume holds.
- `dnvctl cluster get-status` shows, for a minute or more, a line whose
  object is `clone <clone>`. Its text says that the clone waits for its
  source, or that its copy serves but its source has a fault. The text goes
  on with what the primary found of the source. Check that the source pool
  has a primary that serves. Check that `dnvctl --sp <source> xfer get
  --name <transfer>` shows the transfer. Check that the rows of the
  transfer read `RES_STATUS_OK` in the source primary's `cntlr inspect`,
  under `cntlr_info.xfer_id_to_subsystem`, `xfer_id_to_namespace` and
  `xfer_id_to_gate`, keyed by the `xfer_id`. In the destination primary's
  `cntlr inspect`, every row that waits on the source carries the reason
  `RES_REASON_SOURCE_FAULT`. One is the clone's source row. While the
  clone's volume cannot be built without its source, the volume's rows
  carry it too. These are its row in each slice, the row of its stripe
  while the stripe is not made, and the rows of the gates over the volume,
  a transfer's among them. A stripe already made reads as it stands. The
  rows of a snapshot of the volume not taken yet carry it as well, whether
  the volume is built or not. The take of such a snapshot waits for the
  clone's copy to end. Such a row is no fault of the primary. The worker
  does not count it as a build in progress. So a primary made while the
  source is away is judged by `primary_unhealthy` once the rest of its pool
  serves. When the line stays, ask for help, and delete nothing in the
  source pool. While the hosts' IO waits on the source, an abort as above
  needs an unmount. That unmount can wait or fail on the store clusters the
  clone cannot read: ask for help first.
- `hydrated` stops growing and no line says why: delete nothing in the
  source pool, and ask for help.
- A cntlr of one pool shares a controller node with a cntlr of the other,
  as one placed there before the destination's subsystem. Then only the
  cntlr that built the subsystem on that node goes on building it. The
  other's subsystem row reads an error with `RES_REASON_SHARED_NQN`. Move
  one of them off, the new cntlr first, as step 3 of [Remove a
  node](#remove-a-node) says. When neither can move, ask for help.

Tested: the end-to-end suite's copy case, stage 01, makes a transfer with
`--auto-suspend`. The origin is parked on the primary and inaccessible to
the host. The transfer is exported under its own NQN and identity, refusing
writes, to the host it names alone. That host reads the origin through it.
Its stage 02 reads the parked origin's lists of every slice, makes a clone
of the transfer into a fresh volume and gives it the lists. The clone
serves at once, keeps a host's write made during the copy and copies the
store clusters that hold data. The worker removes it once the primary
reports it detached. Its stage 03 ends the transfer with `--force`, which
serves the origin again. Its stage 07 clones a transfer of a second pool
into a namespace created parked, with `--auto-resume`. It hands the
destination's primary over in the middle of the copy, then the source
pool's. The copy goes on from where it was and ends with the whole source.
Its stage 08 has the primary refuse a clone into a volume a host wrote and
one into a volume larger than the source. Then, a quarter into a copy, it
has the transfer's delete refused while the clone copies. It deletes the
clone with `--force`, and deletes the transfer once `clone get` answers
NOT_FOUND. The volume keeps the store clusters copied, reads zeros in the
others and takes writes. It reads the same after a handover of its pool's
primary. The lab's `clone_force_delete` case deletes a clone with force
under a load, before a kill of the primary and after one. Its last part
drops a clone's record with no detach and removes its source: after the
kill, the new primary keeps that volume unusable until its delete. The
lab's `live_migration` case moves a served volume to another pool under the
same NQN and identity. The host holds one device with a path into each
pool, and the destination stays parked until the source is. The host's load
is verified through the destination. Its `clone_takeover` case kills the
destination's primary a quarter into the copy, and the new primary ends the
copy from what the volume holds. Its `clone_source` case cuts the source's
listener under reads of store clusters not copied yet, which wait and then
complete. It makes the source silent until the primary resets its
connections, and it hands the source pool over during the copy. The whole
move through `dnvctl` with `--share-nqn` and the origin's identity, the end
of the transfer without `--force`, the deletes of step 14 and the abort's
namespace delete and unmount are not tested.

### Read a volume's written blocks

Words: a volume's **written-block list** says whether the volume holds data
in each store cluster of each slice's share of the volume. A **part** of a
clone's list is up to 1 MiB of it, 8,388,608 store clusters of one slice,
numbered from 0. A clone takes at most 16 parts of each slice's list: the
clone copies whole the store clusters past the 16th part.

When to use: to give a clone the store clusters it may skip, in step 10
above.

Safe steps:

1. The volume must not take writes. The gateway refuses the read with
   FAILED_PRECONDITION while a namespace on the volume is not parked in the
   stored state. That refusal says that a host can still write it. The
   gateway refuses it too while the primary has not yet reported the
   namespace parked and drained. That refusal says that the volume's
   namespaces are not proven parked, or that a namespace is not parked and
   drained on the primary. The gateway also refuses to read a volume a
   clone still copies into. A transfer made with `--auto-suspend` counts as
   a park. The primary's agent refuses the read too while a namespace on
   the primary's node still passes IO to the volume, and the gateway then
   answers ABORTED. A namespace just deleted or pointed at another volume
   does so until the primary has applied that change. A volume no namespace
   exports, such as a snapshot, is read at once.
2. For each slice of the source pool, from 0 to its slice count less one:
   `dnvctl --sp <source> td get-bm --name <origin> --slice-idx <slice>`. It
   prints `{"bitmap_hex": "<hex>", "byte_cnt": <bytes>, "slice_idx":
   <slice>, "start_cluster": "<cluster>"}`: the list, and the slice and the
   first store cluster it covers. Bit k of the list is 1 when store cluster
   start_cluster + k of that slice's share holds no data: it was never
   written, or a discard freed it. The bits of each byte count from its low
   bit.
3. Give each slice's list to the clone, unchanged, at the place the read
   printed: `dnvctl --sp <destination> clone append-bm --name <clone>
   --src-slice-idx <slice_idx> --src-start-cluster <start_cluster> --bm-hex
   <hex>`. The gateway works out the part and its place in it. Give every
   slice's: the clone skips a store cluster of its own only where every
   source store cluster it covers says no data. A part applies whenever it
   comes before the copy is whole. A clone that has left already refuses it
   and needs it no more. It refuses with FAILED_PRECONDITION while it is
   being removed, or with NOT_FOUND after.
4. A slice's list of 64 KiB or more, 524,288 store clusters or more, does
   not fit one command line. In hex it takes two characters a byte, and one
   argument holds less than 128 KiB on Linux. Read it in windows, `--start
   <cluster> --cnt <clusters>` on `td get-bm`, and give each window with
   the `--src-start-cluster` the read printed for it. A window starts at a
   multiple of 8 store clusters. Its count is a multiple of 8, but for the
   slice's last window. The gateway refuses other windows with
   INVALID_ARGUMENT, and also a window that crosses the end of a part.
   Windows of 262,144 store clusters fit: 32 of them fill one part.

What dnv does alone: nothing for the read; the worker sends each part to
the destination's primary, which keeps it and skips those store clusters.

Steps that can lose data: a list read while a host could still write the
volume, which the gateway refuses. Nothing checks two other mistakes: a
list given to a clone of another volume, and a slice or a first store
cluster typed wrong in step 3 or 4. In each case the clone skips store
clusters the source wrote, and reads zeros there once it has left.

When to stop: a refusal that a namespace is on the volume and not
suspended: park it first ([Park a namespace](#park-a-namespace)). A refusal
that the volume's namespaces are not proven parked comes while the
primary's report still lags the park, or while the primary's controller
node does not answer. A refusal that a namespace is not parked and drained
on the primary comes while the park has not drained yet. One with ABORTED
comes while the primary has not yet applied a namespace's park, delete or
move. Read again a few seconds later, and ask for help when it lasts a
minute.

Tested: the end-to-end suite's ops case, stage 06, reads a snapshot's list
at once. It checks the list against what setup wrote, store cluster by
store cluster. Its read of the origin's list is refused while the origin's
namespace serves. Its copy case, stage 02, reads the list of every slice of
a parked origin and gives each to a clone. The gateway suite places parts
by part and offset and by start cluster over fake agents, and refuses a
window off a multiple of 8. Windows through `dnvctl` against a real clone
are not tested.

## Clone from another cluster

Words: a **source outside this cluster** is one of two things. It is a
volume that a transfer exports in another dnv cluster, under the same etcd
or another. Or it is a namespace of an NVMe-oF target that is not dnv. A
cntlr's **clone-source host NQN** is the host NQN by which the primary of a
clone's pool connects to the source:
`nqn.2024-01.io.dnv:7:<cluster id>:<pool id>:<cntlr id>`, each id in hex
with 16 digits. Any cntlr of the destination pool can be its primary, so
you need this NQN for each cntlr of that pool. Work them out with `printf
'nqn.2024-01.io.dnv:7:%016x:%016x:%016x\n' <cluster_id> <sp_id>
<cntlr id>`. Take this cluster's `cluster_id` from `dnvctl cluster get`.
Take the destination pool's `sp_conf.sp_id`, and each id of its
`sp_conf.cntlr_id_list`, from `dnvctl --sp <destination> sp get`. No
command prints them.

When to use: to copy a volume into this cluster from one of these.

What dnv does alone: the same as for [Move a volume to another
pool](#move-a-volume-to-another-pool). The clone serves at once and copies
in the background. The worker removes it once its copy is whole. For a
source outside this cluster, dnv lets nothing in on the source. It points
the clone only at the addresses you give it: nothing follows a failover or
a new cntlr on either side. The gateway does not compare the layout
numbers you give with the source's.

Safe steps for a dnv transfer of another cluster: follow [Move a volume to
another pool](#move-a-volume-to-another-pool). Run the source pool's
commands against the other cluster, with its `--cluster`. For another
etcd, give them the `--gateway-address` of its gateways too. Make these
changes to the move:

1. Check 1 of the move holds across the two clusters: the cntlrs apart,
   and their cntlid slots apart. Nothing checks it. Put no cntlr of one
   pool on a controller node machine of the other, as the machine's
   `dnv_tgt` holds one subsystem for each NQN.
2. In step 6, give the transfer the clone-source host NQNs of every cntlr
   of the destination pool: `--hosts <nqn>,<nqn>`, at most 8.
3. In step 8, the transfer's NQN carries the other cluster's id and its
   pool's, and the layout numbers are the source pool's, read there.
4. In step 9, give the four address flags the listeners of every cntlr of
   the source pool. `dnvctl --sp <source> sp get` in the other cluster
   shows them in each entry of `cntlr_list` as `nvme_tr_conf`. The flags
   are `--src-tr-type <tr_type> --src-adr-fam <adr_fam> --src-tr-addr
   <tr_addr>,<tr_addr> --src-tr-svc-id <tr_svc_id>,<tr_svc_id>`. Give the
   addresses and their ports in the same order. One port alone serves
   every address. Without them `dnvctl` sends `tcp`, `ipv4`, 127.0.0.1 and
   4420, and the destination's primary connects to its own machine. The
   clone reads through whichever of those cntlrs is the source's primary,
   so it reads on after a failover of the source pool.
5. While the clone copies, read both pools' `dnvctl sp get` from time to
   time. When the source pool shows a cntlr at an address the clone lacks,
   as after a cntlr replacement, give the clone the whole new list:
   `dnvctl --sp <destination> clone set-tr --name <clone> --src-tr-type
   <tr_type> --src-adr-fam <adr_fam> --src-tr-addr <tr_addr>,<tr_addr>
   --src-tr-svc-id <tr_svc_id>,<tr_svc_id>`. The list replaces the old one,
   and an address it leaves out goes. When the destination pool shows a
   cntlr whose id the transfer's list lacks, give the transfer its whole
   new list in the other cluster: `dnvctl --sp <source> xfer set-hosts
   --name <transfer> --hosts <the whole new list>`.
6. In step 13, the end of the transfer cannot see a clone of this cluster.
   So end it only once `dnvctl --sp <destination> clone get` answers
   NOT_FOUND here. The same holds for an abort. After `clone delete
   --force`, end the transfer, or take the source away, only once `clone
   get` answers NOT_FOUND here. Until then the destination's primary still
   detaches the new volume from the source. Once it has, the volume keeps
   the store clusters copied and reads zeros in the others. When that wait
   does not end, delete the new volume as the move's abort says.

Hosts of the other etcd's cluster find this cluster's paths only when they
also list this cluster's cdc ([Give hosts the cdc
addresses](#give-hosts-the-cdc-addresses)), or connect by address.

Safe steps for a target that is not dnv:

1. On that target, let in the clone-source host NQNs of every cntlr of the
   destination pool.
2. Stop every writer of the source namespace for the whole copy, and
   unmount it on each host. Nothing parks it, and the copy misses each
   write to a store cluster it has already copied. The unmount also flushes
   the host's writes before step 4 drops its only path to the target. That
   drop loses every write not yet flushed. Step 4 cuts the hosts off every
   namespace of the target's subsystem, not only this one. So stop the
   users of each other namespace there too, and unmount it. Copy it as
   well, with a volume, a namespace and a clone of its own, as steps 3, 5
   and 6 say.
3. Read the source namespace's size in bytes on a host:
   `blockdev --getsize64 <its device>`. The new volume must have exactly
   that size, and the destination pool must be able to make it, as check 3
   of the move says. A volume of another size cannot take the copy: the
   destination's primary refuses the clone and copies nothing. If the
   new namespace is to keep the source's identity, read it there too.
   `nvme ns-descs <its device>` prints its `uuid`, and `nvme id-ns <its
   device>` prints its `nguid`. Each is in the form the gateway takes: the
   uuid with dashes, and the nguid as 32 hex digits with none. The new
   volume's logical blocks are 4096 bytes, whatever the source's are. A
   file system made with 512-byte sectors on a source of 512-byte blocks
   does not mount on it. XFS can be made that way. No test copies such a
   source.
4. Take the hosts off the target for good. First, on the target, let in
   only the clone-source host NQNs of step 1. Take every host off the
   subsystem's list of allowed hosts, and turn off any setting that lets in
   every host. The target then refuses the hosts' next connect. Then
   disconnect every host from the target: as root on each host,
   `nvme disconnect -n <the target's subsystem NQN>`. The refusal matters
   for a host that runs nvme-stas, the host program that follows the cdc
   ([Restart nvme-stas](#restart-nvme-stas)). Without the refusal, such a
   host can connect to the target again by itself. It does so when the
   `[Controllers]` part of its `/etc/stas/stacd.conf` names the target. It
   also does so when a discovery service that its `/etc/stas/stafd.conf`
   names lists the target. Take the target out of that configuration
   later, as that section says. A host may hold a path to the target and
   one to this cluster under one subsystem NQN, one namespace id and one
   identity. It then joins them into one device. It sends some of its
   writes to the target, which this cluster never holds, with no sign.
   When only one or two of the three match, the host can refuse this
   cluster's namespace while it holds the target's.
5. Create the new volume, of the size of step 3, and its namespace, as
   steps 2 to 5 of the move say. The namespace may be under the target's
   subsystem NQN or another one. It may be at the target's namespace id or
   another (a namespace's `--idx` is its NVMe namespace id, 1 to 4). It may
   carry the source's identity of step 3 or a new one: leave out `--uuid`
   and `--nguid`, and the gateway makes a new one. The gateway refuses a
   uuid or an nguid that another namespace of the pool already carries, in
   any letter case.
6. Create the clone as in step 9 of the move, with `--src-nqn <the target's
   subsystem NQN> --src-idx <its namespace id>`. Give the target's
   addresses in the four address flags, as in step 4 of the steps for a
   dnv transfer above. Give layout numbers that pass the gateway's bounds,
   such as the destination pool's own with `--src-slices 1`. The slice
   count is from 1 to 32. The stripe unit is a power of two from 4 KiB to
   1 MiB, and its product with the slice count is at most 4 MiB. The store
   cluster is a power of two from 1 MiB to 64 MiB, though a pool's own is
   at most 32 MiB. There is no written-block list for such a source. So
   the numbers map nothing, and the clone copies every store cluster.
7. Give the hosts this cluster's paths. A host that runs nvme-stas finds
   them through the cdc once it lists the cdc ([Give hosts the cdc
   addresses](#give-hosts-the-cdc-addresses)). A host that connects by
   hand connects to each cntlr that `dnvctl --sp <destination> sp get`
   shows, at the address of its `nvme_tr_conf`. Wait until the
   destination's namespace serves, ANA optimized. Wait also until
   `dnvctl cluster get-status` shows no line of the clone whose text
   begins `not started:` (When to stop). Then the hosts may mount this
   cluster's device of the volume and start their writers again. It is a
   new device, not the target's.
8. Wait as step 12 of the move says. While the clone copies, read
   `dnvctl --sp <destination> sp get` from time to time. The destination
   pool may show a cntlr whose clone-source host NQN the target does not
   let in, as after a cntlr replacement. Then let that NQN in on the
   target too: a primary on that cntlr cannot read the source otherwise.
   `dnvctl clone set-tr` points the clone at other addresses of its
   source, as in step 5 of the steps for a dnv transfer above.

Steps that can lose data:

- A source that takes writes during the copy.
- For a target that is not dnv, a mount of the target's device left at
  the disconnect of step 4. It loses the writes not yet flushed (step 2).
- For a target that is not dnv, a host still connected to it once this
  cluster gives the host the subsystem (step 4).
- A source lost before the copy is whole. It takes every store cluster
  not yet copied with it ([the scope page](scope.md)).
- A source taken away after a `clone delete --force` and before `clone
  get` answers NOT_FOUND. If a store of the destination pool loads
  meanwhile, the new volume serves nothing until you delete it ([the
  scope page](scope.md)).
- A new volume whose size is not the source's, or that holds data. The
  destination's primary refuses the clone. The namespace stays parked
  until `clone delete --force` sets it serving. It then serves the new
  volume as it is, unless you delete the namespace first (When to stop).
- For a dnv transfer of another cluster, layout numbers other than the
  source pool's beside a written-block list. The gateway does not check
  them. The clone then skips store clusters the source wrote, and reads
  zeros there once it has left.

When to stop:

- `dnvctl cluster get-status` shows a line whose object is `clone
  <clone>` and whose text begins `not started:`. The destination's
  primary refused the clone. Either the new volume holds data, or its
  size is not the source's: then the text says `source size differs` and
  names the two sizes. Nothing is copied, and the destination's namespace
  stays parked, `--auto-resume` or not. As the When to stop of the move
  says, the clone's forced delete would set that namespace serving the new
  volume as it is. So delete that namespace first with `dnvctl --sp
  <destination> ns delete`. Then delete the clone with `dnvctl --sp
  <destination> clone delete --name <clone> --force`, and wait until
  `clone get` answers NOT_FOUND. Delete the new volume, and start again
  with a new volume of the source's size.
- The clone cannot read its source, as the When to stop of the move says.
  Its `clone <clone>` line in `dnvctl cluster get-status` stays, and
  nothing ends that wait. Check the four address flags against the
  source's cntlrs, or the target, as they stand now. Point the clone at
  the right addresses with `dnvctl clone set-tr`. For a dnv transfer,
  check that its list of hosts holds the clone-source host NQN of the
  cntlr that is the destination's primary. For a target that is not dnv,
  check that the target lets that NQN in. When the line stays, ask for
  help, and keep the source.
- The clone does not leave and `hydrated` stops growing: ask for help, and
  keep the source.

Tested: not tested from another cluster or from a target that is not dnv.
The nearest run is the end-to-end suite's copy case, stage 07. It clones a
transfer of a second pool of the same cluster. There dnv finds the
source's paths and lets the destination in by itself.

## Remove a node

Words: an agent's **local files** are the files where it keeps the last
desired state it accepted. They are under its `--local-store` directory.
In the units dnv ships, that is `/var/lib/dnv-dn-<instance>` for the disk
node agent of the unit `dnv-agent-dn@<instance>`, and `/var/lib/dnv` for
the controller node agent. A disk node's **store** is the SPDK logical
volume store that dnv keeps on its disk. From it, dnv hands the disk's
extents to sides. The store carries the node's name.

When: a disk node or a controller node leaves the cluster, for example
because its machine is taken out of service, or because the node must be
created again with another location.

How to confirm the node is empty: `dnvctl dn get --addr <addr>` shows
`dn_conf.side_ptr_list` as `[]`, and `dnvctl cn get --addr <addr>` shows
`cn_conf.cntlr_ptr_list` as `[]`.

What dnv does alone:

- A node delete is refused while a side or a cntlr is on the node, with
  `--force` too. Nothing moves them off by itself.
- When the last side or cntlr leaves the node's desired state, the worker
  sends the node a syncup. Its agent then removes from the node's
  `dnv_tgt` the volumes' parts, the exports and the connections that are
  no longer wanted. While a sweep leaves something behind, the agent
  reports a leftover and the worker sends the syncup again.
- A delete without `--force` asks the node's agent for its latest report
  of the node. It is refused unless the agent has applied the node's
  latest desired state and reports no leftover. On a disk node, it is also
  refused unless its store reads every extent free. The refusal says what
  the agent reports. The first report that can pass comes a check round or
  two after the node's last sweep. A node check round comes every 2
  seconds at the default. `dnvctl cluster get` shows the interval as
  `cluster_conf.health_check_conf.dn_interval` and `cn_interval`.
- The delete removes the node from etcd, and the worker sends the node
  nothing more. The agent keeps the node's desired state in its local
  files, and applies it again each time it starts. After a delete without
  `--force`, that state is a node with nothing on it. The one exception is
  a disk node: there the disk is opened in the machine's disk node
  `dnv_tgt`, and its store is loaded. The store stays on the disk, under
  the node's name.

Safe steps:

1. Disable the node, so that nothing new is placed on it:
   `dnvctl dn set-disabled --addr <addr> --disabled`, or
   `dnvctl cn set-disabled --addr <addr> --disabled`.
2. Empty a disk node: delete the storage pools that have a leg on it, or
   move each such leg to another disk node with a migration
   ([Move a leg to another disk node](#move-a-leg-to-another-disk-node)).
   `dnvctl dn get --addr <addr>` lists each side on the node under
   `dn_conf.side_ptr_list`, with the `sp_id` of its pool, its `leg_id` and
   its `side_id`. `dnvctl sp find-names --ids <sp_id>` prints the name of
   the pool, the name that `--sp` takes.

   A pool is deleted from the inside out. Its delete is refused while the
   pool still holds a volume, a subsystem, a clone or a transfer, and the
   refusal names which. `dnvctl --sp '<pool name>' sp get` lists them under
   `sp_conf`: `td_name_list`, `nqn_list`, `clone_name_list` and
   `xfer_name_list`.
   `dnvctl --sp '<pool name>' ss list` shows each subsystem under its NQN
   in `nqn_to_subsystem`, with its namespaces under `ns_list`, each with
   its `ns_idx`. Delete them in this order:
   1. Each transfer: `dnvctl --sp '<pool name>' xfer delete --name <transfer>`.
      A namespace that a transfer reads from cannot be deleted while the
      transfer lives, so the transfers go first. A transfer is the source
      of a clone in another pool. While that clone, of this cluster, still
      copies, the gateway refuses the transfer's delete and names the
      clone. Wait until `dnvctl --sp '<other pool>' clone get --name
      <clone>` answers NOT_FOUND: the worker removes a clone by itself once
      its copy is whole. A clone in another cluster is not seen. Run that
      read there before you delete the transfer, with that cluster's
      `--cluster`, and for another etcd, the `--gateway-address` of its
      gateways ([Clone from another cluster](#clone-from-another-cluster)).
      The delete takes from that clone the only source of what it has not
      copied yet.
   2. Each namespace: `dnvctl --sp '<pool name>' ns delete --nqn <nqn> --idx <ns_idx>`.
   3. Each subsystem, once it holds no namespace:
      `dnvctl --sp '<pool name>' ss delete --nqn <nqn>`.
   4. Each clone: `dnvctl --sp '<pool name>' clone delete --name <clone>`.
      A clone's delete sets each namespace of its volume back to serving.
      A namespace still there would then serve the copy to the hosts: a
      second path beside the source, under the same identity. This is why
      the namespaces go first. The delete is refused unless the pool's
      primary shows the clone's copy whole. With `--force` it is deleted
      without that proof. Then wait until
      `dnvctl --sp '<pool name>' clone get --name <clone>` answers
      NOT_FOUND. The worker removes the clone in the background, and the
      deletes of its volume and of the pool are refused until then.
   5. A migration needs no step: the pool's delete removes it and frees
      its new leg's side.
   6. Each volume: `dnvctl --sp '<pool name>' td delete --name <td name>`.
      A volume with a snapshot that is not created yet is refused, and the
      refusal names the snapshot: delete the snapshot first.
   7. The pool: `dnvctl --sp '<pool name>' sp delete`. The worker then
      removes its parts in the background (its drain).
3. Empty a controller node: delete the storage pools that have a cntlr on
   it, as step 2 says, or move each cntlr on it to another controller node,
   one at a time.
   `dnvctl cn get --addr <addr>` lists each cntlr on the node under
   `cn_conf.cntlr_ptr_list`, with the `sp_id` of its pool and its
   `cntlr_id`, the id that `--id` takes below.
   `dnvctl sp find-names --ids <sp_id>` prints the name of the pool.
   `dnvctl sp get` lists the pool's cntlrs under `cntlr_list`, which shows
   no ids: its entries come in the order of the ids in
   `sp_conf.cntlr_id_list`. To move a cntlr:
   1. If the old cntlr is the primary and the pool's level is `NO_STORE`
      or further down, first step the level back to `NO_CLONE` or above.
      [Change a pool's level](#change-a-pools-level) says how. At those
      levels no failover follows sub-step 3. Give the pool a new cntlr with
      `dnvctl cntlr create --slot <slot>`. The slot is a cntlid slot, a
      range of NVMe controller ids. Take one of the pool's
      `sp_conf.cntlid_slot_list` in `dnvctl sp get` that no cntlr of the
      pool uses as its `cntlid_slot`. The `cntlr_id` of the reply is the
      new cntlr's id. In this move the create can be refused in three
      cases:
      - The pool has four cntlrs, the most a pool can have: the refusal
        says that the cntlr count has reached the maximum. Then do
        sub-steps 3 and 4 for the old cntlr first, and sub-steps 1 and 2
        after them. The pool keeps three cntlrs meanwhile.
      - No controller node can take the new cntlr. A new cntlr goes only
        on a controller node that is enabled, healthy and has room. That
        node must also hold no cntlr of the pool yet, nor one of another
        pool that shares a subsystem name with this one. A cluster of two
        controller nodes whose pools have two cntlrs each is such a case.
        Then add a controller node first. Or, if the pool has another
        enabled cntlr, do sub-steps 3 and 4 alone. The pool then has one
        cntlr fewer until you give it a new one. A pool left with one
        cntlr has no standby to take over from its primary.
      - Every slot of the list is in use: the refusal says that the slot
        is already used or is not in the list. Then first add a slot from
        0 to 7 that the list lacks, with
        `dnvctl sp set-cntlid-slots --slots <the whole new list>`, the
        slots separated by commas.
   2. Wait until the new cntlr is built. It is a standby: it holds the
      pool's subsystems and namespaces, and connects no leg until it
      becomes the primary. `dnvctl sp get` shows it with `err_epoch` 0.
      `dnvctl cntlr inspect --id <new cntlr id>` shows `applied_revision`,
      the revision its agent has applied. It must be at least the pool's
      `sp_rev.revision` in `dnvctl sp get`. The same read shows the new
      cntlr's rows under `cntlr_info.ss_id_to_subsystem`,
      `cntlr_info.ns_id_to_namespace` and `cntlr_info.ns_id_to_gate` as
      `RES_STATUS_OK`. If it is still not built a few minutes after
      sub-step 1, do not go on to sub-step 3: ask for help.
   3. Disable the old cntlr with
      `dnvctl cntlr set-enabled --id <cntlr id> --enabled=false`. If it is
      the primary, the worker hands its role over to an enabled standby
      with no health epoch. The old primary keeps its paths serving while
      the new one is built, and the hosts' IO pauses for a few seconds.
      Wait until `dnvctl sp get` shows two things. Another cntlr is the
      primary with `settling` false: the new primary reports its stack
      built. The old cntlr's `release_phase` is `RELEASE_PHASE_NONE`: the
      handover has ended. If no other cntlr becomes the primary within a
      minute, give the pool its IO back: run `dnvctl cntlr set-enabled
      --id <cntlr id>` on the old cntlr, and ask for help. Do the same if
      the new primary still shows `settling` true a minute after it became
      the primary. Do not delete the old cntlr then: it is the one that can
      take the role back.
   4. Then delete the old cntlr with `dnvctl cntlr delete --id <cntlr id>`.
      A primary, an enabled cntlr and a cntlr whose handover has not
      ended are never deleted.
   5. If sub-step 1 stepped the pool's level back and the pool must stay at
      its old level, set that level again once the move is done:
      `dnvctl sp set-level --level <the old level>`.
4. Check that the node is empty, as above. Note its id, `dn_conf.dn_id` or
   `cn_conf.cn_id`, and the cluster's `cluster_id`, which `dnvctl cluster
   get` prints. Step 6 names the node's files by them.
5. Delete the node, and run the delete again until it passes:

   ```
   for i in $(seq 90); do
     dnvctl dn delete --addr <addr> && break
     sleep 1
   done
   ```

   Use `dnvctl cn delete` for a controller node. Read each refusal: it
   names what the agent still reports. After 90 refusals the loop ends
   with no error of its own: `dnvctl dn get --addr <addr>` still shows the
   node, and the last refusal says why ([Leftovers on a
   node](#leftovers-on-a-node)).
6. Stop the node's agent if its machine leaves, or before an agent serves
   another node with the same store folder: `systemctl stop
   dnv-agent-dn@<instance>` or `systemctl stop dnv-agent-cn`. The node's
   local files still hold its desired state, and an agent started on them
   builds it again. Delete them, and only them: a controller node agent
   can also serve nodes of other clusters from the same folder. With the
   ids of step 4, list the files of a disk node, then run the same command
   with `-delete` after `-print`:

   ```
   cid=$(printf '%016x' <cluster id>); nid=$(printf '%016x' <node id>)
   sudo find <store folder> -maxdepth 1 -type f \( -name "dn-$cid-$nid*" -o -name "probe-dn-$cid-$nid*" -o -name "side-$cid-$nid-*" -o -name "fence-$cid-$nid-*" \) -print
   ```

   For a controller node, the names are these:

   ```
   cid=$(printf '%016x' <cluster id>); nid=$(printf '%016x' <node id>)
   sudo find <store folder> -maxdepth 1 -type f \( -name "cn-$cid-$nid*" -o -name "probe-cn-$cid-$nid*" -o -name "cntlr-$cid-$nid-*" -o -name "term-$cid-$nid-*" -o -name "made-$cid-$nid-*" -o -name "clone-bm-$cid-$nid-*" \) -print
   ```

7. The machine's `dnv_tgt` of the node's role keeps what the agent left in
   it: on a disk node, the disk and its store, open. When the machine
   leaves, or runs no other node of that role, stop it after its agents:
   `systemctl stop dnv-tgt@dn` or `systemctl stop dnv-tgt@cn`. When other
   disk nodes of the machine share it, leave it running. A stop takes
   every leg of the machine out ([the scope page](scope.md)). The disk
   stays open in it until its next planned restart. [Upgrade
   dnv](#upgrade-dnv) says how to restart a disk node machine's `dnv_tgt`
   one machine at a time. To use the disk again: [Reuse a disk from an old
   node](#reuse-a-disk-from-an-old-node); for a disk that leaves dnv for
   good: [A disk leaves dnv](#a-disk-leaves-dnv).

Steps that can lose data or leave state behind:

- The deletes of a pool's volumes in steps 2 and 3, each with its data,
  and of its transfers. The clones of those transfers in other clusters
  lose their source.
- A clone's delete with `--force`: its volume holds only what was copied
  so far.
- `--force` on the node's delete. `dnvctl dn delete --force` and `dnvctl
  cn delete --force` delete the node without asking its agent. Use them
  only for a node whose agent is gone for good, or whose disk is dead or
  holds no store of this node. Such a node never passes the check. The
  node keeps everything its last sweep had not removed. Each time its
  agent starts, it builds again what its local files still name. That
  includes exports, open to the controller nodes and hosts they named,
  over disk space that the cluster counts as free. So after a forced
  delete, stop that agent and delete its local files. Remove from its
  `dnv_tgt` what it built ([Leftovers on a
  node](#leftovers-on-a-node)). On a disk node, remove the store before
  the disk is used again ([Reuse a disk from an old
  node](#reuse-a-disk-from-an-old-node)).

[Replace a dead disk node](#replace-a-dead-disk-node) and [Replace a dead
controller node](#replace-a-dead-controller-node) give the steps for a
node whose machine is gone.

When to stop and ask for help:

- A new cntlr of step 3 that is still not built a few minutes after its
  create, as sub-step 2 says.
- A handover that does not end.
- A refusal that names the same leftover for several minutes, while the
  agent's log keeps showing it.
- A refusal that says the agent holds a newer desired state than etcd.
  This happens after an etcd restore. Do not force the delete.
- A disk node whose agent reports no counts of its store, and whose disk
  failed or holds another node's store. Such a node can only leave with
  `--force`.

Tested: the gateway's Go tests check each refusal and a clean delete.
They check `--force` on a node whose agent does not answer, and on a node
that still holds a side. They also check a node whose desired state
changed while its agent was asked, and a node that was deleted and created
again in that time. The gateway suite's faults case checks the refusals
and `--force` over fake agents. Its smoke case deletes every node of its
cluster over fake agents that answer clean. The tutorial suite runs both
tutorials' teardowns on real agents: their node deletes, without
`--force`, run again until they pass, as in the loop of step 5. The
end-to-end suite's ops case, stage 03, adds a third cntlr and deletes it
once disabled. Its copy case, stage 07, disables a primary and sees its
role handed over. No test removes a node emptied by moves.

## Disable a node

Words: **disabled** is a word of the core glossary. A **placement** is the
choice of a disk node for a new leg, or of a controller node for a new
cntlr.

When:

- before you empty a node to remove it ([Remove a node](#remove-a-node),
  step 1);
- while a disk node reads healthy but its new legs fail, so that the
  worker's next repair of a group does not go to it again;
- while a node that died is replaced, and while a node fails and comes back
  by turns. Its health epoch keeps new placements off it only while the
  epoch is set. The worker clears the epoch at the first check round that
  finds nothing wrong;
- to add a node that gets nothing until you are ready: `dnvctl dn create`
  or `dnvctl cn create` with `--disabled` ([Prepare a node](#prepare-a-node)).

What a disable does:

- The node gets no new placement. It gets no leg of a new pool or of a
  grow, and no new leg of a repair, the worker's or yours. It gets no new
  leg of a migration. It gets no new cntlr, by `dnvctl cntlr create` or by
  the worker's cntlr replacement. A white list is the node addresses that
  `--dn-white` or `--cn-white` gives a command, as the only nodes it may
  use. A white list that names only disabled nodes is refused with
  RESOURCE_EXHAUSTED, as for nodes with no room.
- It moves nothing and stops nothing. The node's sides and cntlrs keep
  serving, and nothing moves them off the node. A disable starts no
  failover, no repair and no migration, and it never reaches the node's
  agent.
- A standby on a disabled controller node can still become the primary.
  The failover chooses among the enabled cntlrs of the pool with no health
  epoch. It takes one on a controller node with no health epoch, the one
  that reaches the most legs, by the smallest id between equals. It does
  so whatever the node's flag. To keep primaries off a controller node,
  also disable its cntlrs, with
  `dnvctl --sp '<pool name>' cntlr set-enabled --id <cntlr id> --enabled=false`.
  A disabled cntlr serves no IO once its role has moved, is never made the
  primary and is never replaced by the worker. When a healthy primary has
  an enabled standby with no health epoch, its disable hands its role over
  at once. This holds at the levels where reactions run: `READWRITE`,
  `READONLY` and `NO_CLONE`. The old primary keeps serving until the new
  one serves, and the hosts' IO pauses for a few seconds. At the other
  levels it stays the primary. No handover follows either when no such
  standby's agent takes the worker's syncups. [Remove a
  node](#remove-a-node), step 3, gives the checks to make first and how to
  give the pool its IO back.
- A leg that fails on a disabled disk node is repaired onto another disk
  node, as on any node. The disable alone repairs nothing.

How to confirm: `dnvctl dn get --addr <addr>` shows `dn_conf.disabled` as
true, and `dnvctl cn get --addr <addr>` shows `cn_conf.disabled`.
`dnvctl cluster get-capacity` shows `disabled` for each node under
`addr_port_to_dn` and `addr_port_to_cn`, and counts a disabled node's free
space in the whole space only ([The cluster's
capacity](#the-clusters-capacity)). The status read names no disabled node.

What dnv does alone: nothing. Only these commands change the flag.

Safe steps:

1. Disable the node: `dnvctl dn set-disabled --addr <addr> --disabled`, or
   `dnvctl cn set-disabled --addr <addr> --disabled`.
2. Enable it again: `dnvctl dn set-disabled --addr <addr> --disabled=false`,
   or the same with `cn`. The command stores the value it is given, and
   with no `--disabled` it stores false: a command that leaves the flag out
   enables the node.
3. Like a node's delete, these commands take as `--rev` the node's own
   revision, not the pool's. `dnvctl dn get` prints it as
   `dn_rev.revision`, and `dnvctl cn get` as `cn_rev.revision`. A disable
   or an enable does not move it.

Steps that lose data: none. A disable can leave a group without its repair,
though. Leg repair needs an enabled disk node with room that holds no leg
of the group. When there is none, the worker logs `reaction skipped` with
the reason `no candidate`, and the group runs on its other legs until a
disk node can take the new leg. Auto-grow needs enabled disk nodes with
room for the new group too. With none, the worker skips the grow, and the
status read lists it, as [A pool's space](#a-pools-space) says. A slice
that fills up then gets no new group. Once its store is full, a host's
write that needs a new store cluster waits for the pool's gate hold, then
fails with Capacity Exceeded. A pool's create and a grow by hand are
refused the same way, with RESOURCE_EXHAUSTED.

When to stop: a group that waits for its repair while every disk node with
room is disabled, and you cannot enable one. Ask for help.

Tested: the end-to-end suite's ops case, stage 08, disables a disk node
and checks that a grow white-listed to it is refused. It disables a
controller node that holds no cntlr of the pool, and checks that a cntlr
create white-listed to it is refused. Then it enables both again. Its
copy case, stage 07, disables a primary and sees its role handed over
while a clone copies. No test makes a standby on a disabled controller
node the primary.

## Read a node's state

`dnvctl dn inspect --addr <addr>` and `dnvctl cn inspect --addr <addr>`
show a node's live state, not etcd's record. The live state is its
agent's latest observation of the node, made at the agent's latest
converge or read of it. `dnvctl dn get` and `dnvctl cn get` show the
record.

When:

- a `health` or `report/unknown` line of the status read names a node
  ([Read what is wrong](#read-what-is-wrong));
- after a restart of a node's `dnv_tgt` or of its agent;
- before a node delete;
- to compare a disk node's own free count with its record.

How to read it:

1. Run `dnvctl dn inspect --addr <addr>`, or `dnvctl cn inspect --addr <addr>`.
   In the reply:
   - `applied_revision` is the revision of the node's desired state that the
     agent held when the reading started. `dnvctl dn get --addr <addr>`
     prints the node's latest one as `dn_rev.revision`, and `dnvctl cn get`
     as `cn_rev.revision`. A lower one is a change that has not reached the
     node yet, or whose converge still runs.
   - `dn_info` holds a disk node's rows. `disk_info` is its disk as the
     machine's `dnv_tgt` opened it, and the agent's last read of the
     disk's first block. The agent makes that read at most every ten
     seconds. A read that failed or did not end makes the row
     `RES_STATUS_ERROR`, with a text that starts `probe: `. It also makes
     the node unhealthy, until a read succeeds. `lvstore_info` is the
     disk's store, where dnv records the disk's sides. `listener_info` is
     the NVMe-oF address the agent exports the node's legs at.
     `local_store_info` is its folder of local files. `cn_info` holds a
     controller node's `listener_info`, the address its hosts and the
     destinations of its transfers connect to, and its
     `local_store_info`. A row has its `status`, such as `RES_STATUS_OK` or
     `RES_STATUS_ERROR`, its text in `details`, and in `epoch` the time its
     status last changed.
   - `dn_info.lvstore` holds the disk's store as `dnv_tgt` reports it. Its
     `cluster_size` is the extent size. `total_data_clusters` counts its
     data clusters, and `free_clusters` its free ones, one extent each.
     `dn_info.disk_counts` holds the same counts as the disk node's own, in
     extents (below).
   - `data_plane`, in `dn_info` or `cn_info`, names the node's `dnv_tgt` of
     the agent's role. It holds the process's `version` and
     `api_version`. The agent checks that API version against the one it
     was built for. It also holds the `instance`, an id the process makes
     at each start, and the `build`, `product` on a node. A new `instance`
     is a restart of that `dnv_tgt`. `data_plane` is absent while the agent
     cannot read the process.
   - `obs_stamp.obs_time` is when the reading ended, and `obs_age` the
     reading's age when the agent answered. `obs_stamp.converge_start` is
     set while a converge runs. `obs_stamp.agent_start_time` is when the
     agent started. `obs_stamp.data_plane_restarted` is true once the agent
     has seen its node's `dnv_tgt` restarted since the agent last saved its
     instance. The node's data plane then held nothing of what it served,
     and the agent builds it again ([the scope page](scope.md)).
   - `disk_io_stat`, on a disk node, is the counters of the disk as
     `dnv_tgt` keeps them since it opened the disk, read at the call ([A
     slow leg](#a-slow-leg)).
2. An agent that is still starting answers with `applied_revision` 0, no
   `dn_info` or `cn_info`, no `obs_time` and `obs_age` as `null`: run the
   command again a little later. So does an agent that refuses its node's
   `dnv_tgt`, until the process it finds suits it. It refuses one of an
   `api_version` it was not built for, one that is not the product build,
   or one started with another role's settings. Its log names the
   refusal, and [Check a node before it
   joins](#check-a-node-before-it-joins) checks the process. An agent that
   does not answer makes the command fail with ABORTED, with the text
   `get dn info from` or `get cn info from` and the node's address.
3. The cntlrs and the sides on a node have rows of their own:
   `dnvctl --sp '<pool name>' cntlr inspect --id <cntlr id>` and
   `dnvctl --sp '<pool name>' sp inspect-side --id <side id>`.
4. `dnvctl cluster get-capacity` lists every node's record under
   `addr_port_to_dn` and `addr_port_to_cn`: its location, whether it is
   disabled, its health epoch, its extents and how many sides or cntlrs it
   holds ([The cluster's capacity](#the-clusters-capacity)).

The reply holds no code of the agent, so a leftover on the node does not
show in it ([Leftovers on a node](#leftovers-on-a-node)).

The free count of a disk node. The agent counts the free extents of its
disk from the disk's store; etcd's record counts them from what the
cluster placed there. The two counts are compared, never reconciled:

- The agent's counts are under `dn_info.disk_counts` of `dnvctl dn inspect`:
  `total_ext_cnt` and `free_ext_cnt`. The agent sends them only beside a
  `lvstore_info` row that reads `RES_STATUS_OK`; otherwise `disk_counts`
  is `null`.
- The record's counts are `dn_conf.total_ext_cnt` and `dn_conf.free_ext_cnt`
  of `dnvctl dn get`.
- Compare the two free counts only when `applied_revision` equals
  `dn_rev.revision`. At other times they count two different states. Both
  totals leave out the disk's first extent, which holds the store's own
  records.
- What dnv does alone: the worker makes the same compare at the check
  rounds that bring a new observation. When two compares in a row disagree,
  it logs `dn free count disagrees` at the error level, once until a compare
  agrees, with both counts. Nothing corrects either count, and no health
  epoch is set.
- What a disagreement costs: a record that counts more free extents than
  the disk has can place a side that the disk refuses, whose row then reads
  `RES_STATUS_ERROR`. A record that counts fewer leaves room unused.

Safe steps on a `dn free count disagrees` record: disable the node ([Disable
a node](#disable-a-node)), and ask for help. The disable keeps a count that
may be wrong from placing a new side on the node. The way to make the
counts agree again is to empty the node, remove it and add its disk again
([Remove a node](#remove-a-node), [Reuse a disk from an old
node](#reuse-a-disk-from-an-old-node)).

Steps that lose data: none. The reads change nothing.

When to stop:

- a `dn free count disagrees` record;
- a row that stays `RES_STATUS_ERROR`;
- `data_plane_restarted` true on a node whose `dnv_tgt` nobody restarted.
  It says that the process ended and was started again, as by its unit
  after a crash. Read its journal: `journalctl -u dnv-tgt@dn` or
  `journalctl -u dnv-tgt@cn`.

Ask for help.

Tested: the end-to-end suite's ops case, stage 04, runs `dnvctl dn
inspect`, `dnvctl cn inspect` and the inspects of a side and a cntlr. It
holds each row to what the node's `dnv_tgt` lists: a disk node's disk,
listener, local files and store with its counts. At the end of every case
but the upgrade case, the end-to-end suite waits until each disk node's
agent counts its whole store free, at its record's revision, as its record
does. It also checks that the worker logged no `dn free count disagrees`.
Its react case kills a controller node's `dnv_tgt` with its agent, starts
both again, and sees the agent report its data plane restarted. No test
makes the counts disagree; the worker's unit tests check the compare and
its record. The way back of the safe steps is not tested.

## Leftovers on a node

Words: a **leftover** is a word of the core glossary: an object a node's
`dnv_tgt` still holds although the desired state no longer wants it. An
agent's answer carries the **leftover code**, code 4, while its latest
sweep or read of the node found one. An agent's **store folder** is the
folder its `--local-store` flag names. The agent keeps its local files
there: `/var/lib/dnv-dn-<name>` for the disk node agent of the kit's unit
`dnv-agent-dn@<name>`, and `/var/lib/dnv` for the controller node agent.

When:

- a node delete without `--force` is refused for minutes, and its text
  says that the agent's latest observation of the node "answers code 4";
- an agent's log keeps showing `sweep leftover` records for the same
  objects;
- after any node delete, on the node's machine. The deleted node's agent
  still holds the node's request in its local files. Its `dnv_tgt` still
  holds what the agent built for it.

How to confirm: the agent's `sweep leftover` record names what is left.
Its `leftover_cnt` counts the objects. Its `leftovers` names each one as
`<kind>:<name>`, where the kind is the kind of `dnv_tgt` object:

- `gate`: a namespace's or a transfer's gate, the layer that holds or
  fails host IO;
- `stripe` and `view`: a volume's stripe over the slices, or a clone
  source's view of it;
- `lvol`: a volume, a hidden snapshot or a side;
- `lvstore`: a slice's store or a disk node's store;
- `concat`: a slice's chain of its groups' mirrors;
- `mirror`;
- `nvme_ctrlr`: a connection the node made as an NVMe-oF host, to a leg,
  to a clone's source or to a `pcie` drive;
- `subsystem`: an NVMe-oF subsystem the node exports;
- `bdev`: a disk node's disk or its adapter.

`failures` names each step that failed, with its cause. A failure is a
removal that `dnv_tgt` refused, or a listing that did not answer. A
listing that did not answer licenses no removal at all. The worker logs
`syncup leftover` for each answer to a syncup that carries the code, with
at most eight names in its `details`. A check round's answer gets no such
record. Both records are at the info level, so a program run with
`--log-level warn` logs neither ([The logs](#the-logs)). `dnvctl dn
inspect` and `dnvctl cn inspect` show no code, and the status read shows
no leftover.

What dnv does alone: the worker sends the node's desired state again at
each check round whose answer carries the leftover code. A check round
comes every 2 seconds at the default. Each converge's sweep then tries
again, from the top down. On a controller node, it goes through the gates,
the stripes, the volumes, the stores, the views, the concats, the mirrors,
the connections and the subsystems. On a disk node, it goes through the
subsystems, then the sides. Below an object that is left, it keeps what
that object still uses. An object that a syncup stops wanting goes at
once. Any other object that the desired state does not name may be a build
in flight. So it goes only once it has stayed unwanted for 30 seconds since
the agent process first listed it. An agent restart starts that wait
again. A leftover goes at the first sweep that can remove it, as once a
host lets go of a subsystem. Nothing keeps a memory of failures. A sweep
never removes:

- an object whose name carries another node's ids, or another cluster's.
  The disk node agents of one machine share its `dnv_tgt`, and each one
  touches only its own objects. So what a deleted node held stays in the
  process, since no agent owns it any more;
- what a node deleted with `--force` still holds. No worker sends that
  node anything any more. Its agent builds it again each time it starts,
  for as long as its local files stay;
- after any node delete, a disk node's disk and its store, which the agent
  loads again at each start while its local files name the node;
- an object whose name is not dnv's exactly: a name that does not decode in
  full, an NVMe-oF subsystem whose model and serial number are not dnv's;
- on a disk node, a store of another name on the agent's disk, such as the
  store of an older node on the same disk. The agent reports it as an
  error and never writes it ([Reuse a disk from an old
  node](#reuse-a-disk-from-an-old-node)).

`dnv_tgt` keeps every object in memory. So a restart of a role's
`dnv_tgt` removes every object of that role on the machine, the leftovers
with the rest. Only what lies on the disks stays: a disk node's store and
its sides, and the slice stores, which lie on the legs.

Safe steps:

1. For a node that still exists, read `failures` in the agent's latest
   `sweep leftover` record. A removal fails most often because something
   still uses the object: a host still connected to a subsystem, or a
   layer above it that is still there. End that use, and the next round's
   sweep removes the object. Do not remove by hand an object of a node
   that still exists while its agent runs: ask for help instead.
2. For a deleted node, or a node deleted with `--force`, on its machine:
   1. Note the cluster's id and the node's id, each in 16 hex digits. Once
      the node is deleted, no record holds its id. Read both from the name
      of the node's file in the store folder: `dn-<cluster id>-<node id>`
      for a disk node, and `cn-<cluster id>-<node id>` for a controller
      node. Take the file whose cluster id is the `cluster_id` of `dnvctl
      cluster get`, written with `printf '%016x' <id>`.
   2. Stop the node's agent and wait until its process has exited: `sudo
      systemctl stop dnv-agent-dn@<name>` for a disk node, `sudo systemctl
      stop dnv-agent-cn` for a controller node. A disk node agent serves its
      one node: keep it from starting at the next boot too, `sudo systemctl
      disable dnv-agent-dn@<name>`. A controller node agent can serve
      controller nodes of other clusters from the same store folder, each
      with a `cn-` file of its own there. When the folder holds a `cn-` file
      of another node, keep the stop short: it is a planned restart of that
      agent ([A planned restart of an
      agent](#a-planned-restart-of-an-agent)). Start the agent again after
      step 2.3. Disable `dnv-agent-cn` only when it serves no other node.
   3. Delete the deleted node's files from the store folder, and no other,
      with the two ids of step 2.1. List them first, then run the same
      command with `-delete` after `-print`. A disk node agent's:

      ```
      cid=$(printf '%016x' <cluster id>); nid=$(printf '%016x' <node id>)
      sudo find <store folder> -maxdepth 1 -type f \( -name "dn-$cid-$nid*" -o -name "probe-dn-$cid-$nid*" -o -name "side-$cid-$nid-*" -o -name "fence-$cid-$nid-*" -o -name 'tgt-dn' \) -print
      ```

      A controller node agent's:

      ```
      cid=$(printf '%016x' <cluster id>); nid=$(printf '%016x' <node id>)
      sudo find <store folder> -maxdepth 1 -type f \( -name "cn-$cid-$nid*" -o -name "probe-cn-$cid-$nid*" -o -name "cntlr-$cid-$nid-*" -o -name "term-$cid-$nid-*" -o -name "made-$cid-$nid-*" -o -name "clone-bm-$cid-$nid-*" \) -print
      ```

      Leave the file `tgt-cn`: it belongs to the agent, not to one node.
      Two disk node agents never share a store folder; a disk node agent
      and the controller node agent can, and the other role's files stay.
      Then start again a controller node agent that serves other nodes:
      `sudo systemctl start dnv-agent-cn`.
   4. Remove what the node left in its role's `dnv_tgt`. When no other node
      of the role runs on the machine, stop the role's `dnv_tgt`, and keep
      it from starting at the next boot: `sudo systemctl disable --now
      dnv-tgt@cn`, or `dnv-tgt@dn` for the disk node role. A controller node
      keeps nothing on a disk, so nothing of it is left. When the controller
      node agent serves other nodes, leave `dnv-tgt@cn` running: its stop
      fails over every pool whose primary is on the machine. A controller
      node deleted without `--force` left nothing in it: its delete passed
      only once its agent reported no leftover. After a forced delete, its
      objects stay there until the next restart of `dnv-tgt@cn`. They are
      those whose names start `dnv-<c>-<cn>-`, with the stores and
      subsystems that rest on them. Make that restart in order, as [Stop,
      start or upgrade a machine's
      dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt) says, or ask for
      help to remove them sooner. When other disk nodes of the machine
      still serve pools, there are two ways. The first is to restart the
      disk node role's `dnv_tgt` as [Stop, start or upgrade a machine's
      dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt) says for a
      planned stop. That takes every leg of the machine out for the
      restart, and builds nothing of the deleted node again. The second is
      to remove the deleted node's objects alone, with the calls of step 3.
      A stop or a restart leaves the deleted node's store on its disk,
      unloaded; the calls of step 3 delete it. [Reuse a disk from an old
      node](#reuse-a-disk-from-an-old-node) and [A disk leaves
      dnv](#a-disk-leaves-dnv) say what to do with the disk.
3. To remove a disk node's objects from a `dnv_tgt` that keeps serving
   other disk nodes, send the calls by hand. A release ships no client of
   the RPC socket, so make this short Python program, which sends one call
   and prints the answer:

   ```
   cat > tgt-call.py <<'EOF'
   import json
   import socket
   import sys

   request = {"jsonrpc": "2.0", "id": 1, "method": sys.argv[2]}
   if len(sys.argv) > 3:
       request["params"] = json.loads(sys.argv[3])
   sock = socket.socket(socket.AF_UNIX)
   sock.connect(sys.argv[1])
   sock.sendall(json.dumps(request).encode())
   data = b""
   while True:
       chunk = sock.recv(65536)
       if not chunk:
           sys.exit(sys.argv[2] + ": the connection closed before an answer")
       data += chunk
       try:
           answer = json.loads(data)
           break
       except ValueError:
           pass
   sock.close()
   print(json.dumps(answer, indent=1))
   sys.exit(1 if "error" in answer else 0)
   EOF
   ```

   Run it as `sudo python3 tgt-call.py /run/dnv-tgt-dn/tgt.sock <call>
   '<parameters>'`, after steps 2.1 to 2.3. In the names below, `<c>` and
   `<dn>` are the cluster's and the deleted node's ids of step 2.1, in 16
   hex digits.
   1. The node's leg subsystems: `nvmf_get_subsystems` lists every
      subsystem of the process. The node's are those whose NQN starts
      `nqn.2024-01.io.dnv:5:<c>:` and whose `listen_addresses` hold the
      deleted agent's own address and port. Those are its `--tr-addr` and
      `--tr-svc-id`: each disk node agent of a machine listens on a port of
      its own. Delete each one: `nvmf_delete_subsystem '{"nqn": "<nqn>"}'`.
      A cntlr connected to it loses that leg.
   2. The node's store: `bdev_lvol_get_lvstores` lists it under the name
      `dnv-<c>-<dn>`. `bdev_lvol_delete_lvstore '{"lvs_name":
      "dnv-<c>-<dn>"}'` deletes it with every side in it and zeroes its
      first block on the disk, so that no agent loads it again. This call
      loses data, as Steps that lose data says.
   3. The node's disk: `bdev_get_bdevs` lists `dnv-<c>-<dn>-da`, the
      adapter of a disk of 512-byte blocks, where there is one. It also
      lists the disk, `dnv-<c>-<dn>-dk`, or for a `pcie` drive its
      namespace, `dnv-<c>-<dn>-dkn1`. Delete the adapter first:
      `dnv_blk4k_delete '{"name": "dnv-<c>-<dn>-da"}'`. Then delete the
      disk: `bdev_aio_delete '{"name": "dnv-<c>-<dn>-dk"}'`, or for a
      `pcie` drive `bdev_nvme_detach_controller '{"name":
      "dnv-<c>-<dn>-dk"}'`.
   4. Check: `nvmf_get_subsystems`, `bdev_lvol_get_lvstores` and
      `bdev_get_bdevs` name nothing of the node any more.
4. On the machines of the other nodes nothing is left to remove: each
   agent's own sweep removes what it built for a pool once its desired
   state no longer names it.

Steps that lose data: the delete of a store deletes every side in it. Any
removal of an object that a pool still uses cuts that pool's legs or its
hosts. Remove only objects whose names carry the deleted node's ids, and
only once its agent has stopped and its node is deleted. Never delete an
object of another node of the same `dnv_tgt`: its name carries another
node id, or its subsystem listens on another agent's port.

When to stop: a removal that fails; an object whose owner its name does not
tell; a leftover that a node still in the cluster names for minutes while
nothing uses it. Ask for help.

Tested: the data plane's lab suite's `converge_sweep` case runs on the
real agents. It checks that a controller node's sweep removes objects made
by hand that no desired state names, once the agents' 30 seconds have
passed. The end-to-end suite (`integtest/e2e_test.sh`) checks at the end
of every case that every `dnv_tgt` holds nothing of the cluster but the
disk nodes' disks and their stores. Its react case checks that a dead
controller node agent, started again, sweeps its `dnv_tgt` empty of the
pool whose cntlr was replaced. The smoke of the disk node role
(`integtest/dn_smoke.sh`) runs three disk node agents on one `dnv_tgt`,
each touching only its own objects. Two have a leg each. The third has
none, and the smoke makes its disk fail its reads. The agents' unit tests
check that a sweep leaves another node's objects and names that do not
decode alone. The removals by hand of step 3, and a `dnv_tgt` restart to
clear a deleted node, are not tested.

## A fence record that cannot be read

Words: a disk node's agent keeps a **fence record** for each pool that has
a side on the node. It keeps the record in its store folder as the file
`fence-<cluster id>-<node id>-<pool id>`, each id in 16 hex digits.
[Leftovers on a node](#leftovers-on-a-node) says where that folder is. The
record holds the newest term of the pool the node has taken, and the one
host it lets in: the primary of that term. The node refuses a fence of a
lower term only because the record holds the term.

When: for every side of one pool on one disk node, `dnvctl --sp '<pool
name>' sp inspect-side --id <side id>` shows the side's export row,
`side_info.export_info`, reading `RES_STATUS_ERROR`. The row's text starts
`the fence record <store folder>/fence-...` and ends `until the file is
moved aside by hand`. The middle of a long text is cut, so it may not show
the cause, `does not decode`. A text that names the file and lacks that
end is a read of the file that failed. The agent tries that read again at
every round: look at the disk of the store folder first, and do not take
these steps. `dnvctl dn get --addr <addr>` lists the node's sides under
`dn_conf.side_ptr_list`, with the `sp_id` of each one's pool.

What dnv does alone: nothing that ends it. The agent reads the record
again at every request and every check round of each side of the pool.
It admits no host to the pool's legs on the node, and takes none off. It
starts and confirms no fence, and never writes over the file. A record it
cannot read hides the term below which it must refuse a fence, and no
request proves that term. The worker sends the pool's requests to the node
again at every round, with the same answer. It sets the health epoch of
each side of the pool on the node. The pool goes on serving while its
primary keeps its connections to those legs. A new primary, after a
failover, gets none of them. A group whose newest record calls such a leg
healthy waits for it ([the scope
page](scope.md#61-cases-where-dnv-does-not-come-back-alone)). Every
failover runs a fence round of the pool. Each fence round waits its whole
bound for the node, since the node's sides answer and never confirm. The
bound is five check intervals, 10 seconds at the default. A planned
handover then also waits the lease and the margin before the new primary
serves ([the scope page](scope.md#8-waits-a-host-can-see)). After a
failover, a group whose newest record holds such a leg out serves without
it. The worker repairs that leg once its side has been unhealthy for the
pool's `side_unhealthy`, 600 seconds at the default. The repair puts a new
leg on another disk node, and the mirror copies onto it the regions that
hold data. When the pool's last side leaves the node, the agent keeps the
file, which it cannot read. A later side of the pool on the node then
stops the same way: take the steps below then too.

How to confirm:

1. Read the pool's term: `dnvctl --sp '<pool name>' sp get` lists the
   cntlrs under `cntlr_list`; the primary's `primary_revision` is the
   pool's term.
2. On each other disk node of the pool, `dnvctl --sp '<pool name>' sp
   inspect-side --id <side id>` of a side there shows `side_info.fence`
   with that term, the primary's host NQN as `host_nqn`, and `confirmed`
   true.
3. Check that the workers of the cluster all run on the one etcd of the
   cluster. Check also that no restore of etcd is under way ([Restore etcd
   from a backup](#restore-etcd-from-a-backup)). No worker may drive the
   pool with an older view while the node holds no term.

Safe steps, on the disk node's machine, once all of step 1 to 3 hold:

1. Stop the node's agent and wait until its process has exited: `sudo
   systemctl stop dnv-agent-dn@<name>`. The pools of the node keep
   serving: a stopped agent leaves its `dnv_tgt` as it is.
2. Move the file out of the store folder, to a folder of your own, and
   keep it for a bug report: `sudo mv <store folder>/fence-<cluster
   id>-<node id>-<pool id> <a folder of your own>/`.
3. Start the agent: `sudo systemctl start dnv-agent-dn@<name>`. It has no
   record of the pool now. So its start, or the worker's next request,
   takes the pool's fence anew, at the term of the newest request it
   holds. It takes off the pool's legs on the node every host they let in,
   and waits until their connections are gone. Then it lets in the primary
   of that term and confirms the fence. A primary that was connected to
   those legs loses them for a few seconds. Its mirrors then copy back
   onto them what they missed; a group with no other healthy leg waits for
   them. A new primary after a failover gets those legs for the first
   time. The agent takes the fence as confirmed at once only when the legs
   let in that primary alone and no connection to them is open.
4. Check: `dnvctl --sp '<pool name>' sp inspect-side --id <side id>` of
   each side of the pool on the node shows `side_info.fence` with the
   pool's term and `confirmed` true, and its export row reading
   `RES_STATUS_OK`.

Steps that can lose data: step 2, when a worker still drives the pool with
an older view, as during a restore of etcd or beside a second etcd. The
node then has no term to refuse that worker's older fence with. It takes
that fence, and lets in the old primary of that term until a fence of a
higher term comes ([the scope page](scope.md#55-records-and-tools)). Steps
1 to 3 of How to confirm keep clear of it.

When to stop:

- the pool's sides on other disk nodes show another term, or an
  unconfirmed fence;
- the agent cannot be stopped;
- the file comes back and does not decode again, which points at the disk
  of the store folder;
- the export rows stay in error after step 3.

Ask for help.

Tested: the dn agent's unit tests write bytes that do not decode into a
pool's fence record. They check that the export row names the file and
the step by hand, and that no host is let in or taken off. They also
check that the file is kept, and that the fence begins anew once the file
is gone. The steps by hand are not tested.

## Reuse a disk from an old node

Words: a disk node's **store** is the space manager its agent makes on the
disk, in the disk node role's `dnv_tgt`. It holds the node's sides, each a
thick volume of whole extents. Its first block says which store it is. Its
name carries the cluster's id and the node's, `dnv-<cluster id>-<node id>`
in 16 hex digits each.

When: a disk that served a disk node of dnv must serve a new disk node.
Its node was removed and is created again, as for another location, or the
disk goes to another cluster or another machine. Also when a disk node's
agent gets a new disk: its old local files must go first (step 3).

How to confirm: a node created over a disk that still holds an older
node's store gets nothing. `dnvctl dn inspect --addr <addr>` shows its
`lvstore_info` row as `RES_STATUS_ERROR`, with the text
`dnv-<cluster id>-<node id>-dk holds the store dnv-<cluster id>-<old node
id> (<uuid>): never formatted over`. There `-dk` names the disk as the new
node's `dnv_tgt` holds it. Where the node has an adapter, the text names
the adapter, `-da`, instead; for a `pcie` drive it names the drive's
namespace, `-dkn1`. The reply shows no `disk_counts`. The node never takes
a side, and its health epoch stays set. A delete without `--force` is
refused, since its agent reports no counts of the disk's store. It holds
no side, so delete it with `dnvctl dn delete --addr <addr> --force`.

What dnv does alone: nothing removes or renames a store. A disk node's
agent takes the store it finds on its disk when the store carries its own
node's name. It makes a new store only when the disk holds no valid store
and its node has never reported one. Three cases are error rows: a store
of another name, a store whose cluster is not the cluster's extent size,
and a disk whose block size the agent refuses. The agent writes nothing to
such a disk. An agent started with the old node's local files loads the
old store under the old node's name. It exports its sides again, beside
the new node, so the files must go first.

Safe steps, as root on the machine of the disk:

1. If the old node still exists in a cluster, remove it first ([Remove a
   node](#remove-a-node)). If it was deleted with `--force`, its machine
   still holds what it built ([Leftovers on a node](#leftovers-on-a-node)).
2. Stop the disk node agent that uses the disk, and wait until its process
   has exited: `sudo systemctl stop dnv-agent-dn@<name>`.
3. Delete the agent's disk node files from its store folder, as step 2.3
   of [Leftovers on a node](#leftovers-on-a-node) says. When the disk
   comes from another machine, delete the files of the agent that used it
   there too, before that agent starts again.
4. Remove the old store. This step loses data. Read what the disk node
   role's `dnv_tgt` holds, with the program of step 3 of [Leftovers on a
   node](#leftovers-on-a-node).
   `sudo python3 tgt-call.py /run/dnv-tgt-dn/tgt.sock bdev_lvol_get_lvstores`
   lists the stores, with the disk each lies on, its `base_bdev`.
   `bdev_get_bdevs` lists the disks, each disk of the kernel with its path
   under `driver_specific`, `aio`, `filename`.
   - When it lists the old store, `dnv-<cluster id>-<old node id>`, remove
     the objects of every node whose disk in the process is this disk. Do
     it as step 3 of [Leftovers on a node](#leftovers-on-a-node) says.
     Those are the old node's objects. They are also those of a node
     created over the disk, as How to confirm says, and then deleted: the
     process holds the disk under that node's id. The store's delete
     zeroes its first block.
   - When it does not, and the disk is a file or a block device of the
     kernel, zero the store's first block, the first 4 KiB of the disk:

     ```
     sudo dd if=/dev/zero of=<disk> bs=4096 count=1 conv=fsync
     ```

     Check `<disk>` twice first: on any other device the command wipes its
     first 4 KiB.
   - When it does not, and the disk is a `pcie` drive, which the kernel
     does not see: go on to step 5. The new node's agent loads the old
     store and names it in its `lvstore_info` row, as How to confirm says.
     The process then lists it. Delete it with the calls of step 3.2 of
     [Leftovers on a node](#leftovers-on-a-node). Then restart the agent,
     `sudo systemctl restart dnv-agent-dn@<name>`: its start makes the new
     store.
5. Start the agent with the disk as its `--disk`:
   `sudo systemctl start dnv-agent-dn@<name>`.
6. Create the node ([Prepare a node](#prepare-a-node)). Within a few check
   rounds, `dnvctl dn inspect --addr <addr>` shows `lvstore_info` as
   `RES_STATUS_OK`, and `dn_info.disk_counts.free_ext_cnt` equal to
   `total_ext_cnt`. `dnvctl dn get --addr <addr>` then shows
   `dn_conf.formatted` true: the mark that the node has reported its
   store. After it, the node takes sides.

A new disk needs no step 4, but the agent's old files must still go
(step 3) before it serves the new disk.

Steps that lose data: step 4. With the old store gone, nothing of dnv reads
the old node's sides again, so their data is gone for dnv. The disk keeps
the old bytes, readable by root on the machine, until new sides are
written over them. A disk node zeroes nothing. Only the controller node's
zeroing of each new cluster of a volume keeps hosts from reading them
([the scope page](scope.md)). To erase a disk that leaves dnv for good,
follow [A disk leaves dnv](#a-disk-leaves-dnv) instead.

When to stop:

- `lvstore_info` still names another store a minute after the create;
- it reads an error that names no store, such as a load that fails ([A
  store that does not load](#a-store-that-does-not-load));
- `disk_info` reads an error, such as a block size the agent refuses.

Ask for help.

Tested: not tested as a whole. Every suite gives each disk node a new
image file, and no suite creates a node on a used disk. The disk node
agent's unit tests run on a fake `dnv_tgt`. They check that it never
formats over a store of another name or of another cluster size, and
never writes another disk node's store. They check that it makes a store
only where the load finds none and the node has never reported one. The
smoke of the disk node role (`integtest/dn_smoke.sh`) checks that a store
is made on a disk the node has not reported formatted. It checks that the
store is taken again after that. The calls of step 4 and the zeroing of
the first block are not tested.

## A disk leaves dnv

When: a disk that served a disk node leaves dnv for good: it goes to
another use, back to its owner, or out of the machine.

Why: a disk node never zeroes the space it gives a side, and a freed extent
keeps its old bytes. [Reuse a disk from an old
node](#reuse-a-disk-from-an-old-node) removes only the store's first
block. Root on the next machine, or whoever holds the disk, can read the
old bytes of every pool that had a side on it.

What dnv does alone: nothing. No agent erases a disk, and the disk node
role's `dnv_tgt` holds the disk open for as long as it holds the disk's
node.

Safe steps, as root on the machine of the disk:

1. Remove the disk's node ([Remove a node](#remove-a-node)), or, for a dead
   node, [replace it](#replace-a-dead-disk-node) first: the disk must hold
   no side.
2. Stop the disk node agent that uses the disk, and keep it from starting
   at the next boot. Delete its files, and remove what it left in the disk
   node role's `dnv_tgt`. Do all this as step 2 of [Leftovers on a
   node](#leftovers-on-a-node) says. Remove what it left by the calls of
   its step 3, the store and the disk included. Or, when no other disk node
   of the machine serves a pool, stop that `dnv_tgt`. Then check that a
   `dnv_tgt` that still runs holds nothing of the disk. `bdev_get_bdevs`
   must list no `dnv-<cluster id>-<node id>-dk`, `-dkn1` or `-da` of the
   node. It must list no other bdev whose `driver_specific`, `aio`,
   `filename` is the disk's path. Step 3 of [Leftovers on a
   node](#leftovers-on-a-node) gives the program.
3. For a `pcie` drive, give the drive back to the kernel's NVMe driver
   first: the kernel does not see a drive that `dnv_tgt` drives. Remove
   its PCI address from `DNV_PCIE_DRIVES` in `/etc/dnv/node.env`. Remove
   its `-A <PCI address>` from `DNV_TGT_PCI` in
   `/etc/dnv/dnv-tgt-dn.env`. This keeps any later start from taking it.
   Then, with `<bdf>` its PCI address:

   ```
   echo | sudo tee /sys/bus/pci/devices/<bdf>/driver_override
   echo <bdf> | sudo tee /sys/bus/pci/drivers/vfio-pci/unbind
   echo <bdf> | sudo tee /sys/bus/pci/drivers_probe
   ```

   `nvme list` then shows the drive's namespaces as `/dev/nvme<N>n<M>`.
   Unbind the drive only once the disk node role's `dnv_tgt` holds no
   controller of it. That is after the detach of step 2, or while that
   `dnv_tgt` is stopped, as [Stop, start or upgrade a machine's
   dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt) says for a planned
   stop. Its next start reads the settings without the drive.
4. Erase the whole disk with a step that writes zeros or erases for
   certain. A plain discard, such as `blkdiscard` with no option, is not an
   erase on every disk: some disks keep the old data, and some return it.
   For an image file, delete the file. Otherwise use one of:
   - `sudo blkdiscard --zeroout <disk>`. It writes zeros over the whole
     disk, or has the disk write them. It takes at most as long as writing
     the disk once. `blkdiscard` may ask for `-f` when it finds a known
     signature on the disk. Give it only once step 2's checks pass: `-f`
     also lets it run while another program holds the disk.
   - The disk's own erase: on an NVMe disk, `sudo nvme format <disk>
     --ses=1`, a user data erase, or `--ses=2`, a cryptographic erase,
     where the disk has one. Use it only when `<disk>` is a whole
     namespace: a name such as `/dev/nvme0n1`, with no partition number
     after it. Use it also only when no other namespace of the drive holds
     data you keep. A drive can apply a format to every one of its
     namespaces. `sudo nvme id-ctrl <disk> -H` shows this in its `fna`
     field, in the line "Format Applies to … Namespace(s)". For a format
     with `--ses` it also shows the line "Crypto Erase Applies to …
     Namespace(s)". When either line you use reads All, the format erases
     every namespace of the drive. Otherwise use the write of zeros.

   A write of zeros erases what the disk returns to reads. A flash disk
   can still hold old data in its spare cells, and any disk in blocks it
   set aside as bad. Someone who reads the disk's chips can recover that
   data. For a disk that leaves your hands, use the disk's own erase where
   it is safe, or destroy the disk.
5. Read the whole disk back. After a write of zeros,
   `sudo cmp <disk> /dev/zero` must stop only at the end of the disk. It
   prints a line that starts `cmp: EOF on <disk> after byte <N>`, where
   `<N>` is the disk's size, `sudo blockdev --getsize64 <disk>`. After
   `nvme format` a disk can read back as zeros, or as ones:
   `tr '\0' '\377' < /dev/zero | sudo cmp <disk> -` checks ones the same
   way. After a cryptographic erase it can also read back as random bytes,
   which no read back can tell from old data. Then run the write of zeros
   of step 4 after it, and check that.

Steps that lose data: step 4 erases everything on the disk, and an
`nvme format` can erase every namespace of the drive. Check `<disk>` twice
first.

When to stop: the read back of step 5 reports a difference before the end
of the disk after a write of zeros: the write did not reach that place.
Keep the disk where nobody else can read it, and ask for help. A `pcie`
drive that will not leave vfio-pci: ask for help.

Tested: not tested. No suite runs a `pcie` drive: the drives the suites
use are image files.

## Replace a dead disk node

Words: a **repair** replaces a bad leg of a group with a new leg on another
disk node. The pool's primary adds the new leg to the group's mirror. It
fills the new leg with the group's data from the group's healthy legs. A
bad leg that the mirror still counts healthy takes every write meanwhile.
Once the new leg is whole, the mirror drops the bad leg. The finish of the
repair then puts the new leg in the bad leg's place, and gives the bad
leg's side back to its disk node.
The worker makes repairs of its own, its **leg repair**, and an operator
can make one by hand. A **migration** moves a leg in the same way, its new
leg the leg's copy on the destination disk node.

When: a disk node's machine or disk is gone for good. If the machine runs
and only its agent stopped, start the agent again ([A planned restart of an
agent](#a-planned-restart-of-an-agent)). A node that comes back needs
nothing: its agent loads its store and exports its sides again, and the
primaries take its legs back, copying what they missed.

Symptom: `dnvctl cluster get-status` shows a `health` line for
`dn <addr>`, "health epoch set: the worker's checks of the disk node fail",
whose age grows. It also shows `row` or `health` lines for the node's legs
and sides in each pool that has one there. While the machine is gone,
`dnvctl dn inspect --addr <addr>` fails with ABORTED and
`get dn info from`. A node whose disk alone died reads its `disk_info` or
`lvstore_info` row as `RES_STATUS_ERROR` instead. A machine's disk nodes
share its `dnv_tgt`, so a dead machine is the loss of each of them at
once.

What the hosts see: the primary's mirror fails the dead node's leg in each
group once an IO to it goes unanswered for the pool's leg deadline, 2
seconds at the default. The group serves on from its other healthy legs.
A write waits about that long and is not lost, since a write completes
once every healthy leg holds it. A group that has no other healthy leg
loses its last one. That is the case in a pool of one leg per group, in a
group whose other leg is still being filled by a repair or a migration,
and in a group whose two legs were both on the dead machine. Its pool then
stops serving: the primary's lease ends, its namespaces fail IO with a
path error, and the hosts' IO waits. The worker may fail the pool over.
The new primary's start of that group waits for the lost leg, since the
newest superblock calls it healthy ([Read a failover](#read-a-failover)).
The pool serves again only when the node comes back or a forced start
leaves the leg out ([the forced-start guide](#the-forced-start-guide)).

How to confirm: find the pools. `dnvctl dn get --addr <addr>` lists each side
on the node under `dn_conf.side_ptr_list`, with the `sp_id` of its pool, its
`leg_id` and its `side_id`. `dnvctl sp find-names --ids <sp_id>,<sp_id>`
prints the pools' names. `dnvctl --sp '<pool name>' sp get` shows the legs
of each group under `sp_conf.bdev_conf.redund_conf.redund_mirror.leg_cnt`:
1 is a pool with no redundancy. The same reply lists each group's legs, with
the disk node of each leg's side as `addr_port`, under `slice_list`, in
`meta_grp_list` and `data_grp_list`.

What dnv does alone:

- In a pool of two or three legs per group, leg repair replaces each leg on
  the node. It does so once the leg's side has had its health epoch for
  the pool's `side_unhealthy`, 600 seconds at the default, while the
  primary reports the leg failed. It also does so once the leg has had its
  own health epoch for the pool's `leg_unhealthy`, 1200 seconds. It
  repairs one leg of a group at a time, and makes one change in a pool at
  each of its passes. It puts the new leg on an enabled, healthy disk node
  with room that holds no leg of the group, in another location when it
  can. The fill runs through the primary, at the pool's fill rate, over the
  parts of the group that the slice's store holds data in. Once the new leg
  is whole, the worker finishes its repair. The dead leg's side then leaves
  the dead node's `side_ptr_list`, and its extents are free.
- No repair comes in these cases, and the worker logs `reaction skipped`
  with the reason:
  - a pool of one leg per group (`no_redundancy`): its data on the node is
    gone;
  - a group with no other healthy leg (`no_healthy_leg`);
  - a leg the primary is adding back while its copy runs (`leg_filling`);
  - a group with a repair already (`grp_has_repair`);
  - no disk node can take the new leg (`no candidate`), until one can;
  - a group an operator has taken over, with a forced start on it, or
    whose leg the lineage rule holds ([the forced-start
    guide](#the-forced-start-guide)).
- A migration in a group whose leg needs a repair is ended first, in its
  safe direction. One whose copy is whole is finished. One that still
  copies is cancelled, save one that moves the dead leg itself: that one
  goes on, and its new leg takes the dead leg's place. A migration whose
  new leg was on the dead node does not end by itself while its group's
  own legs are healthy (step 3).
- At the pool's level `NO_STORE` or below the worker makes no leg repair
  ([Change a pool's level](#change-a-pools-level)).
- Nothing deletes the node.

Safe steps:

1. Disable the node, so that it gets no new leg if it comes back for a
   while: `dnvctl dn set-disabled --addr <addr> --disabled` ([Disable a
   node](#disable-a-node)).
2. If no other disk node has room for the new legs, add one ([Prepare a
   node](#prepare-a-node)); `dnvctl cluster get-capacity` shows the room
   ([The cluster's capacity](#the-clusters-capacity)).
3. For each pool with a side on the node, end each migration that has a
   side there. `dnvctl --sp '<pool name>' sp get` names the pool's
   migrations under `sp_conf.migr_name_list`.
   `dnvctl --sp '<pool name>' migr get --name <migration>` shows the side
   of the leg it moves as `migr.src_side_id`, and the side of its new leg
   as `migr.dst_side_id`. It also shows its `migr.state`, and the group's
   mirror as the primary reports it, with the new leg's fill. A migration
   with a `side_id` of the node's `side_ptr_list` has a side on the node.
   - Its new leg on the node: cancel it,
     `dnvctl --sp '<pool name>' migr cancel --name <migration>`. The new
     leg holds nothing the group needs, so nothing is lost. The first
     cancel asks the primary to take the new leg out. A cancel once
     `migr.state` reads `MIGR_STATE_ABORTED` ends the migration and frees
     the new leg's side. The worker ends such a migration too. Run the
     cancel again until `migr get` answers NOT_FOUND. A cancel may not be
     able to end, because the group's mirror does not run on the primary.
     When the pool is kept, end it with `--force` ([A migration that does
     not become whole](#a-migration-that-does-not-become-whole), case 6).
     A pool that step 5 deletes takes its migrations with it.
   - The leg it moves on the node, in a group with another healthy leg:
     let it run. Its copy reads the group's other healthy legs. Once
     `migr.state` reads `MIGR_STATE_WHOLE`, finish it with
     `dnvctl --sp '<pool name>' migr finish --name <migration>`, which
     frees the old side. Or let the worker finish it.
   - The leg it moves on the node, in a group with no other healthy leg,
     as in a pool of one leg per group: the new leg holds part of the group
     only. Cancel or finish nothing while the node may come back: stop and
     ask for help ([A migration that does not become
     whole](#a-migration-that-does-not-become-whole)). If it is gone for
     good, the group's data is lost, and step 5 deletes the pool.
4. For each pool of two or three legs with a leg on the node, wait for its
   leg repairs, or start them yourself ([Repair a leg by
   hand](#repair-a-leg-by-hand)). A leg's repair has finished when its
   side has left the node's `side_ptr_list` and `dnvctl --sp '<pool name>'
   repair list` no longer lists the repair. The new leg is whole by then:
   `dnvctl --sp '<pool name>' group inspect --grp <grp_id>` shows the
   group's mirror with every leg's slot in `mirror.slot_list` as
   `MIRROR_SLOT_STATE_HEALTHY`, with no fill.
5. This step is for two kinds of pool. One is a pool of one leg per group
   that still has a side on the node after step 3. The other is a pool
   with a group whose every leg was on a disk node that is gone for good.
   In such a pool, the data of that group is gone. With it goes every
   volume of the pool, since each volume is striped over every slice. If
   one of those disks survived, or one of those nodes may come back, stop
   here and ask for help: the data is on it. Otherwise delete the pool,
   from the inside out: its transfers (`xfer delete`), its namespaces (`ns
   delete`), its subsystems (`ss delete`), its clones (`clone delete`), its
   volumes (`td delete`), and then the pool (`sp delete`). The pool's
   delete is refused while it holds any of them. A migration needs no
   step: the pool's delete removes it and frees its new leg's side. A
   transfer's delete is refused while a clone in another pool of the
   cluster still copies from it, and the refusal names that clone. That
   clone's copy has lost its source, so delete the clone first, with
   `--force`, in its own pool. After each clone's delete, wait until
   `dnvctl --sp '<pool name>' clone get --name <clone>` answers NOT_FOUND.
   Until then the deletes of its volume and of the pool are refused. A
   clone whose copy is not whole is deleted only with `--force`. The
   pool's delete returns at once, and the worker takes the pool apart in
   the background. It needs no answer from the dead node. With `--rev`,
   read the pool's revision again before each command. This step loses
   data.
6. Wait until `dnvctl dn get --addr <addr>` shows `dn_conf.side_ptr_list`
   as `[]`. Then note the node's id, its `dn_conf.dn_id`, and the
   cluster's `cluster_id`, which `dnvctl cluster get` prints. Once the
   node is deleted, no record holds its id, and step 7 names the node's
   files and objects by the two ids. After that, delete the node with
   force: `dnvctl dn delete --addr <addr> --force`. Without `--force` the
   delete is refused: the agent does not answer, or, on a machine whose
   disk alone died, cannot prove the disk clean. With a side left on the
   node it is refused with `--force` too.
7. If the node's agent still runs, as on a machine whose disk alone died,
   or if the machine comes back, stop that agent at once, or before it
   starts. Delete its files and remove what it built, as [Leftovers on a
   node](#leftovers-on-a-node) says. Each time the agent starts, it builds
   again what its files name: the exports of its sides included, over
   extents the cluster counts as free. To use its disk again, or to give
   its agent a new disk: [Reuse a disk from an old
   node](#reuse-a-disk-from-an-old-node). For a disk that leaves dnv for
   good: [A disk leaves dnv](#a-disk-leaves-dnv).

Steps that lose data: step 5. Its deletes delete each volume of the pool,
with what it still holds on the other disk nodes. Its forced clone deletes
leave a volume with only the parts copied so far.

When to stop:

- a group with no healthy leg ([the forced-start
  guide](#the-forced-start-guide));
- a pool of one leg whose disk may still be read;
- a repair that does not start a few minutes after the thresholds above,
  or does not finish;
- a `no candidate` record that goes on once a disk node has room.

Ask for help.

Tested: the end-to-end suite's react case (`integtest/e2e_test.sh`) runs
on real agents with short thresholds, not the defaults. It kills a disk
node's agent and cuts its listener. It checks that the worker repairs the
dead leg with a fresh leg on another disk node. It checks the primary's
own calls, which show the add with a wipe. It checks that the bad leg is
out of the group and the group whole, and that the disk node, back,
removes the old leg's subsystem. The case also takes down the disk nodes
of both legs of one group. It checks that the group gets no repair until
one of them comes back. It lets a migrating leg's other leg's disk node go
silent. It checks that the mirror fails that leg while the host's writes
go on, and that the migration finishes and the worker repairs the leg.
Its copy case runs an operator's repair of a leg whose disk node agent
died with its listeners removed. The repair's cancel and an early finish
are refused while it copies. It finishes once whole, with no failover and
no write lost, and the agent, back, removes the freed side. The gateway
suite (`integtest/gateway_test.sh`), over fake agents, checks the forced
delete of a node whose agent does not answer. It also checks its refusal
while a side is on the node. The procedure as a whole, the forced delete
of a dead disk node with real agents, and the deletes of step 5 after a
lost group are not tested.

## Replace a dead controller node

Words: the **start hold** and a primary's `settling` flag are as in [A
planned restart of an agent](#a-planned-restart-of-an-agent). The start
hold is how long the worker waits for a starting agent to end its startup
pass. `settling` stays true until a new primary reports its stack built
and its term served. A **cntlid slot** is a range of NVMe controller ids.
Each cntlr of a pool uses one slot of the pool's list,
`sp_conf.cntlid_slot_list`, so that the controller ids a host sees through
two cntlrs never collide.

When: a controller node's machine is gone for good. If the machine runs and
only its agent stopped, start the agent again ([A planned restart of an
agent](#a-planned-restart-of-an-agent)). Its `dnv_tgt` serves on, and the
cntlrs that were failed over come back as standbys. If the machine
rebooted, or its `dnv_tgt` restarted, the node comes back with an empty
data plane, and its primaries are failed over. Its cntlrs serve again as
standbys once its agent runs ([A dnv_tgt restart](#a-dnv_tgt-restart)).

Symptom: `dnvctl cluster get-status` shows a `health` line for
`cn <addr>`, "health epoch set: the worker's checks of the controller node
fail", whose age grows. It shows one for each cntlr on the node too.
`dnvctl cn inspect --addr <addr>` fails with ABORTED and `get cn info from`.
Each pool whose primary was on the node has failed over to a standby, and
its hosts saw a pause ([Read a failover](#read-a-failover)). This holds
when the pool had an enabled standby with no health epoch whose agent does
not refuse the worker's syncups. It does not hold when the pool's level is
`NO_STORE` or below. A pool with no such standby, as a pool of one cntlr,
serves no IO.

How to confirm: `dnvctl cn get --addr <addr>` lists each cntlr on the node
under `cn_conf.cntlr_ptr_list`, with the `sp_id` of its pool and its
`cntlr_id`. `dnvctl sp find-names --ids <sp_id>,<sp_id>` prints the pools'
names. `dnvctl --sp '<pool name>' sp get` lists the pool's cntlrs under
`cntlr_list`, in the order of the ids of `sp_conf.cntlr_id_list`, and shows
which one is the primary.

What dnv does alone:

- Failover: two check rounds in a row may find a primary on the node
  unhealthy, with a health epoch as old as the pool's `primary_unhealthy`,
  4 seconds at the default. The worker then fails it over to an enabled
  standby with no health epoch whose agent does not refuse the worker's
  syncups. The disk nodes fence the pool's legs to the new primary. The new
  primary waits one lease plus a margin, 7 seconds at the defaults, before
  it serves, since the old primary may still have been writing. The hosts'
  IO pauses for all of it, about a quarter of a minute at the defaults
  ([the scope page](scope.md)). When every such standby's agent refuses
  the worker's syncups, no failover comes. The worker then logs `reaction
  skipped` with the reason `candidate_refuses`. It fails a pool over only
  at the levels where reactions run: `READWRITE`, `READONLY` and
  `NO_CLONE` ([Change a pool's level](#change-a-pools-level)).
- Cntlr replacement: the worker replaces each cntlr on the node that is not
  disabled and has had its health epoch for the pool's `cntlr_unhealthy`,
  600 seconds at the default. It deletes the cntlr and makes a new one with
  the same cntlid slot. It puts the new one on a controller node that is
  enabled, healthy, has room and holds no cntlr of the pool, in another
  location when it can. It replaces a primary only when the pool has no
  cntlr to fail it over to. The new cntlr is then the primary, under a new
  term. Each replacement takes the old cntlr off the dead node's
  `cntlr_ptr_list`. So with room elsewhere, the node empties itself about
  600 seconds after it died. With no controller node to take a cntlr, the
  worker logs `reaction skipped` with the reason `no candidate`, and tries
  again at its next passes. The replacement in a pool of one cntlr can cost
  a Kubernetes volume its path ([A one-cntlr Kubernetes volume after a
  cntlr
  replacement](#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement)).
  The worker replaces a cntlr only at the levels where reactions run. A
  pool held at `NO_STORE` or below keeps every cntlr it has on the dead
  node, primary or standby. The worker logs no `no candidate` record for
  them.
- The worker never replaces a disabled cntlr.
- A node that comes back before its cntlrs are replaced: its machine runs
  a new `dnv_tgt`, which holds nothing. So its agent reports its data plane
  restarted, and the worker gives it no start hold ([A dnv_tgt
  restart](#a-dnv_tgt-restart)). Its former primaries are failed over
  already. The exception is a pool with no other cntlr to fail over to:
  there the same cntlr is made the primary again under a new term, and
  builds its stack afresh. Its other cntlrs come back as standbys. Where
  only the agent had stopped, on a `dnv_tgt` that kept serving, the worker
  instead waits for the agent for up to the start hold ([A planned restart
  of an agent](#a-planned-restart-of-an-agent)). A node that comes back
  after: its agent removes the cntlrs it no longer holds.
- Copies between pools of this cluster need nothing. The worker gives a
  clone the paths of its source pool's cntlrs as they are, and admits a
  clone's new cntlr to its source transfer. Nothing changes the addresses
  a clone of another cluster holds, nor the host list of a transfer of
  another cluster (step 3).
- Nothing deletes the node.

Safe steps:

1. Disable the node, so that no cntlr is placed on it if it comes back for a
   while: `dnvctl cn set-disabled --addr <addr> --disabled` ([Disable a
   node](#disable-a-node)).
2. Wait for the replacements, or make them now. At `NO_STORE` or below
   none comes: make each one now. Do the sub-steps below for each cntlr on
   the node, in its pool. Give `--rev` the pool's `sp_rev.revision` from
   `dnvctl --sp '<pool name>' sp get`, read again before each command:
   1. If the old cntlr is the primary and the pool's level is `NO_STORE`
      or below, first step the level back to `NO_CLONE` or above. [Change
      a pool's level](#change-a-pools-level) says how. At those levels the
      worker makes no failover. Give the pool a new cntlr:
      `dnvctl --sp '<pool name>' cntlr create --slot <slot> --rev <revision>`.
      Take a slot of `sp_conf.cntlid_slot_list` that no cntlr of the pool
      uses as its `cntlid_slot`. [Replace a cntlr by
      hand](#replace-a-cntlr-by-hand) gives the create's refusals and their
      ways out. The `cntlr_id` of the reply is the new cntlr's id.
   2. Wait until the new cntlr is built. `dnvctl --sp '<pool name>' sp get`
      shows it with `err_epoch` 0.
      `dnvctl --sp '<pool name>' cntlr inspect --id <new cntlr id>` shows
      `applied_revision` at least the pool's `sp_rev.revision`, and no row
      as `RES_STATUS_ERROR`. A standby holds only the pool's subsystems
      with their namespaces, which fail IO with a path error. It holds no
      leg: it connects to the legs only once it is made the primary. If the
      old cntlr is the primary, the worker fails it over at its next passes
      to an enabled cntlr with no health epoch. That is the new one or
      another, before or after the new one is built. The pool serves again
      once `sp get` shows its new primary with `settling` false.
   3. Disable the old cntlr:
      `dnvctl --sp '<pool name>' cntlr set-enabled --id <old cntlr id> --enabled=false --rev <revision>`.
      Do it only once another cntlr is the primary. A disabled cntlr is
      never replaced. So a dead primary disabled while its pool has no
      other cntlr to fail over to is never replaced either. Its pool then
      stays without IO until you enable it again and the worker replaces
      it.
   4. Delete the old cntlr:
      `dnvctl --sp '<pool name>' cntlr delete --id <old cntlr id> --rev <revision>`.
      The gateway never deletes a primary or an enabled cntlr.
   5. If sub-step 1 stepped the pool's level back and the pool must stay at
      its old level, set that level again:
      `dnvctl --sp '<pool name>' sp set-level --level <the old level> --rev <revision>`.

   If the worker replaces the old cntlr while you do this, sub-steps 3 and
   4 find it gone, and the pool has one cntlr more than before. To get back
   to the count it had, disable one of the two new cntlrs that is not the
   primary, and delete it the same way.
3. Copies with another cluster, or another etcd, need a step of yours once
   each pool of the node serves again. For each pool of the node:
   - If it holds a transfer that a clone of another cluster reads, give
     that clone the addresses of the pool's cntlrs that serve now, in its
     own cluster. The pool's transfers are under `sp_conf.xfer_name_list`
     of `dnvctl --sp '<pool name>' sp get`. The command is
     `dnvctl --cluster <its cluster> --sp '<clone pool>' clone set-tr --name <clone> --src-tr-type <tr_type> --src-adr-fam <adr_fam> --src-tr-addr <tr_addr>,<tr_addr> --src-tr-svc-id <tr_svc_id>,<tr_svc_id>`.
     Give it the fields of `nvme_tr_conf` of each entry of `cntlr_list` in
     this pool's `sp get`, but the dead node's. Give the ports in the order
     of the addresses. For another etcd, give the `--gateway-address` of
     its gateways too. Type the address flags: without them `dnvctl` sends
     `tcp`, `ipv4`, 127.0.0.1 and 4420. A clone that holds the address of a
     cntlr that serves reads on. One that holds only the dead node's stops
     copying, and a host's read of a part not copied yet waits or fails.
   - If it holds a clone of a transfer of another cluster, that transfer
     must admit the new cntlr. The pool's clones are under
     `sp_conf.clone_name_list`. Give the transfer its new host list there:
     `dnvctl --cluster <its cluster> --sp '<transfer pool>' xfer set-hosts --name <transfer> --hosts <the whole new list>`,
     the host NQNs separated by commas. A cntlr reads a transfer as the
     host `nqn.2024-01.io.dnv:7:<cluster id>:<pool id>:<cntlr id>`, each id
     in 16 hex digits (`printf '%016x' <id>`). Replace the old cntlr's NQN
     in the list by the new one's.

   [Clone from another cluster](#clone-from-another-cluster) gives both
   commands.
4. Wait until `dnvctl cn get --addr <addr>` shows `cn_conf.cntlr_ptr_list`
   as `[]`. Then note the node's id, its `cn_conf.cn_id`, and the
   cluster's `cluster_id`, which `dnvctl cluster get` prints. Once the
   node is deleted, no record holds its id, and step 5 names the node's
   files by the two ids. After that, delete the node with force:
   `dnvctl cn delete --addr <addr> --force`. Without `--force` the delete
   is refused, since the agent does not answer.
5. If the machine comes back, stop its controller node agent at once, or
   before it starts. Delete the deleted node's files, as step 2 of
   [Leftovers on a node](#leftovers-on-a-node) says. Each time the agent
   starts, it builds again what its files name, the subsystems its hosts
   reach included. Delete that node's files alone. Stop the controller
   node role's `dnv_tgt` only when the agent serves no other controller
   node: an agent can serve controller nodes of other clusters from the
   same store folder. A machine that rebooted starts its `dnv_tgt` empty.

Steps that lose data: none deletes volume data, since a controller node
holds none: a slice's store lies on its legs, on the disk nodes. The
disable of step 2.3 on a cntlr that is still the primary keeps its pool
without IO.

When to stop:

- a new cntlr that is still not built, as step 2.2 reads it, a few minutes
  after its create. `applied_revision` may stay below the pool's
  `sp_rev.revision`, or `dnvctl --sp '<pool name>' sp get` may show the
  new cntlr's own `err_epoch` not 0. Do not go on to step 2.3;
- a pool whose IO does not come back, with no new primary whose
  `settling` is false a minute after it became primary;
- a `no candidate` record that goes on while a controller node has room.

Ask for help.

Tested: the end-to-end suite's react case (`integtest/e2e_test.sh`) runs
on real agents with short thresholds, not the defaults. It kills the
primary's controller node agent with its `dnv_tgt` alive. It checks that
the disk nodes fence the pool to the new primary, and that the old node's
mirrors lose their lease. It checks that the primary role moves, and that
the dead cntlr is replaced on the third controller node. It checks that
the dead agent, started again, sweeps its `dnv_tgt` empty of the pool. It
also kills the primary's node, its `dnv_tgt` and its agent at once, twice.
The second time is under a host's writes to new parts of a volume. It
checks the failover and the replacement. It checks that every write whose
flush had completed, or was in flight at the kill, reads back. It checks
that the node, started again, reports its data plane restarted and holds
nothing of the pool. Its opt-in many case cuts a controller node that
holds many primaries. It checks that each fails over once and that no
write fails. Not tested: a node back before its cntlrs are replaced, the
replacement by hand of step 2 on a dead node, a forced `dnvctl cn delete`
with real agents, and the commands of step 3 after a replacement. The
gateway suite (`integtest/gateway_test.sh`) checks the forced delete over
a fake agent.

## Set up the control plane

Words: an **etcd server** is one of the etcd processes that keep the same
store, which etcd's own tools call a member. A **control-plane machine** is
a machine that runs part of the control plane: an etcd server, a gateway, a
worker or a cdc. The kit's units for them are in `deploy/systemd/`:
`dnv-etcd.service`, an example for one etcd server, and
`dnv-gateway.service`, `dnv-worker.service` and `dnv-cdc.service`. The
examples of their settings are in `deploy/dnv/`.

When: once, before the first cluster of a new etcd is created; and when a
gateway, a worker or a cdc is added on a machine. To add an etcd server to
a running etcd, follow etcd's own steps in place of step 1. Such a server
is first added with `etcdctl member add`. It starts with
`--initial-cluster-state existing`, not `new` as in the example.

What dnv does alone: nothing. No dnv program installs or starts another,
none checks how etcd runs, and the kit enables no unit. Each dnv program
starts whether etcd answers or not: until etcd answers, the gateway fails
each call that needs it, and the cdc answers no host. A worker that has
started drives nothing for its join grace, the worker's
`--vote-grace-time`, 60 seconds at the default.

Safe steps, as root on each control-plane machine:

1. On each machine of an etcd server, install a release of etcd 3.5.13 or
   later as `/usr/local/bin/etcd`, and copy
   `deploy/systemd/dnv-etcd.service` into `/etc/systemd/system/`. In it,
   give the server its own `--name` and addresses, and list every server in
   `--initial-cluster`. Keep `--max-txn-ops` and `--max-request-bytes` at
   the unit's values or higher: etcd's defaults are far under what dnv
   writes in one request. Keep `--auto-compaction-retention`, since no dnv
   program compacts etcd. etcd keeps its data in `/var/lib/dnv-etcd`, which
   the unit makes. Keep it on a file system apart from the logs, or cap the
   journal (`SystemMaxUse=` in `journald.conf`): etcd refuses a write it
   cannot save. Then run
   `systemctl daemon-reload` and `systemctl start dnv-etcd` on each server.
   On a new etcd each start waits for the other servers too.
2. Open the network the control plane needs, and no more: [The
   networks](#the-networks) lists who connects to whom and gives the
   firewall example. Keep the machine's clock in time with a time sync
   service, as [Prepare a node](#prepare-a-node) says: the workers' clocks
   stamp the health epochs.
3. Copy from the release folder into `/usr/local/bin/` each of
   `dnv-gateway`, `dnv-worker` and `dnv-cdc` that the machine runs, and
   `dnvctl`. Copy their units from `deploy/systemd/` into
   `/etc/systemd/system/`. Make each program's settings file in
   `/etc/dnv/`, mode 0644, from its example in `deploy/dnv/`, under the
   same name. Give it your own values. `etcd-endpoints` is the client
   address of every etcd server in one string, separated by commas. The
   gateway's `grpc-address` is where `dnvctl` and the Kubernetes driver
   call it. The cdc's `tr-addr` and `tr-svc-id` are an address of the
   machine and the port hosts reach the cdc on. Settings for `dnvctl`,
   made from `deploy/dnv/dnvctl.yaml`, go in a file that its `--config`
   flag or the environment variable `DNVCTL_CONFIG` names. Then run
   `systemctl daemon-reload`.
4. Start every gateway and every cdc, in any order:
   `systemctl start dnv-gateway dnv-cdc`. Check that each gateway answers:
   `dnvctl --gateway-address <its address> cluster list` prints the
   clusters, an empty list on a new etcd. Check that each cdc has read
   etcd: `journalctl -u dnv-cdc` holds the record `cdc scan complete`.
5. Start the workers: `systemctl start dnv-worker`. On a new etcd, which
   holds no node yet, start them now. Once nodes exist, the workers start
   last, once every agent has logged `agent started`, and stop first (the
   order of [Upgrade dnv](#upgrade-dnv)).
6. Create the cluster, once:
   `dnvctl --gateway-address <address> cluster create --name <name>`. Its
   `--extent-size`, `--scrub-days` and `--start-hold-seconds`, left out
   for their defaults, stay as they are for the cluster's whole life: no
   call changes them. The extent size, 1 GiB at the default, is a power of
   two from 64 MiB to 1 GiB. It is the unit in which a disk node's space is
   handed out. Every disk node keeps its first extent for its store's own
   records. `--scrub-days`, 30 at the default, is how many days pass
   between two scrubs of a group's mirror, the read that compares its legs.
   0 turns the scrub off. `--start-hold-seconds`, 120 at the
   default, is the start hold of [A planned restart of an
   agent](#a-planned-restart-of-an-agent). Then prepare its nodes and
   create them ([Prepare a node](#prepare-a-node)).
7. `systemctl enable` a unit to start it at boot too. Before you enable a
   worker's unit, read the start order of [Upgrade dnv](#upgrade-dnv):
   at boot, nothing starts a worker after the agents of other machines.
   Take backups from then on ([Back up etcd](#back-up-etcd)).

Steps that lose data: none; no step writes to a node's disk. An etcd with
lower limits than the example's refuses the larger writes of dnv, such as
the create of a pool of many slices. An etcd without automatic compaction
fills its store and then refuses writes ([etcd refuses writes: its store is
full](#etcd-refuses-writes-its-store-is-full)).

When to stop:

- an etcd server whose start does not end once every server has started;
- a gateway that does not answer `cluster list` while etcd runs;
- a cdc that does not log `cdc scan complete`.

Read the program's log, `journalctl -u <unit>`, where a program that could
not listen says so, and ask for help.

Tested: the tutorial suite (`integtest/tutorial_test.sh`) runs [dnv on one
machine](tutorial_all_in_one.md) from a release archive on the test
machine. That tutorial starts etcd with the example's flags, and the
gateway, the worker and the cdc by hand. It checks `cluster list` and `cdc
scan complete` as steps 4 and 5 do, and creates the cluster. Unit tests
hold the kit's units and examples to the programs' flags, and the etcd
example to the request sizes dnv writes. They start nothing. The control
plane started from the kit's units, an etcd of several servers, a control
plane on machines of its own and a start at boot are not tested.

## etcd refuses writes: its store is full

Words: etcd runs as one **etcd server** or several that keep the same
store. etcd's own tools and output call each of them a member. etcd keeps
every old value of every key, its **history**. It counts every change to
the whole store in its **store revision**, which is etcd's own counter,
not a pool's revision. A **compaction** drops the history older than a
store revision. The store's file on disk may grow to the **quota**, set by
etcd's `--quota-backend-bytes` flag, 2 GiB when the flag is not given. The
quota counts the file's size, not the part of it in use. A
**defragmentation** gives the space a compaction freed back to the disk.
When the file reaches the quota, etcd raises its **NOSPACE alarm**. It
then refuses every write but a delete until the alarm is disarmed; reads
still work. etcd's `--auto-compaction-retention` flag compacts on its own.
Without it, or with a long retention, the history grows until the store is
full.

Symptom: every worker stops driving its pools. Its log shows `worker
fenced` again about every three vote intervals (the worker's
`--vote-interval`, 10 seconds at the default, so about every 30 seconds).
The worker's `etcd put` records carry the error `database space exceeded`. A
change through `dnvctl` that writes a value fails with the same error. Reads
still work, and the hosts' IO goes on.

How to confirm:

1. Run `etcdctl --endpoints <every etcd server> alarm list`. It prints
   `alarm:NOSPACE` for one etcd server or more.
2. Run `etcdctl --endpoints <every etcd server> endpoint status -w table`.
   The DB SIZE column is at the QUOTA column, close under it or above it;
   the alarm of step 1 is the sign. While any alarm stands, `etcdctl
   endpoint health` reports every etcd server unhealthy and names the
   alarm. That is the alarm, not a broken etcd server, so do not restart an
   etcd server for it. A restart does not clear the alarm.

What dnv does alone: nothing frees the store, since no dnv program compacts
etcd. While etcd refuses writes, no pool is driven: no failover, no repair,
no grow and no other reaction runs, as while etcd is down ([While the
control plane is down](#while-the-control-plane-is-down)). The nodes'
`dnv_tgt` processes keep serving what the agents last built. As soon as
etcd takes writes again, every worker registers again with no step from
you. It drives its pools again one grace time later (the worker's
`--vote-grace-time`, 60 seconds at the default).

Safe steps:

1. Read the store revision: `etcdctl --endpoints <every etcd server>
   endpoint status -w fields`. Use the largest `"Revision"` it prints.
2. Compact the history up to it, and wait until etcd has removed the old
   values: `etcdctl --endpoints <every etcd server> --command-timeout 10m
   compact --physical <revision>`. It returns once the etcd server that
   answers the call has removed them. That can take minutes on a large
   store. The other etcd servers remove theirs at about the same time, and
   step 4 shows one that had not finished. The current value of every key
   stays.
3. Only after step 2 has returned, defragment every etcd server: `etcdctl
   --endpoints <every etcd server> --command-timeout 10m defrag --cluster`.
   With `--cluster`, `etcdctl` defragments one etcd server after another,
   and an etcd server answers nothing while its own defragmentation runs.
   The command may report an etcd server failed with a deadline exceeded.
   That etcd server is still at work: wait until `etcdctl --endpoints
   <that etcd server> endpoint status` answers before you go on.
4. Read `etcdctl --endpoints <every etcd server> endpoint status -w table`
   again. If DB SIZE is now well under QUOTA, go on. If DB SIZE is still
   high but IN USE is small, the removal was still running when the
   defragmentation ran. Then defragment again, as in step 3, and do not
   raise the quota. If IN USE itself stays near QUOTA, the keys fill the
   quota, not their history: see when to stop, below.
5. Disarm the alarm: `etcdctl --endpoints <every etcd server> alarm disarm`.
6. Check: `alarm list` prints nothing, and each worker's log shows `worker
   registered` for each of its roles. A worker can log one more `worker
   fenced` right after the disarm, followed by `worker registered`; what
   counts is that no `worker fenced` comes after its last `worker
   registered`.
7. So that it does not come back, run every etcd server with
   `--auto-compaction-retention`, such as `1h`, as the tutorial does.

Steps that can lose data: deleting keys to free space. A delete still lands
while the alarm stands. Never delete a key that starts with `dnv `. Every
such key is part of the desired state, and the nodes act on what the store
no longer holds, as after a restore ([Restore etcd from a
backup](#restore-etcd-from-a-backup)).

When to stop: IN USE stays near QUOTA in step 4, or the alarm comes back
right after the disarm. Then the keys themselves fill the quota, not their
history, and no compaction helps. Raise the quota: restart one etcd server
at a time with a larger `--quota-backend-bytes`, each on its own data
directory. Before you restart the next etcd server, run `etcdctl
--endpoints <every etcd server> endpoint status -w table`. The restarted
etcd server must answer, and show the same RAFT TERM as the others (etcd's
count of its leader elections). It must show a RAFT APPLIED INDEX (how far
the etcd server has applied the store's changes) equal to theirs or close
to it. `endpoint health` reports every etcd server unhealthy until the
alarm is disarmed, so it is no sign here. Then disarm the alarm again. Ask
for help before you delete anything.

Tested: the worker suite's three-member mode (`integtest/worker_test.sh`
with `--etcd-members 3`, three etcd servers) runs these steps in its case
etcd_nospace, over fake agents. It fills their store at a small quota with
the history of one key. It checks that etcd refuses the filler's write,
and that a read and a delete still land. It checks that every worker stops
driving its pools again and again, each stop logging `worker fenced`. It
then compacts with `--physical`, defragments every etcd server and
disarms the alarm. It checks that every worker comes back with no other
step and none stops again. Its store is a few tens of MB, so it does not
show a removal that outlasts the steps. Step 3's wait on a large store,
step 4's second defragmentation and the raise of the quota are not tested.

## Back up etcd

Words: a **backup** is etcd's own snapshot of its whole store in one file,
made with `etcdctl snapshot save`. It holds the desired state of every
cluster of that etcd. etcd runs as one **etcd server** or several, as [etcd
refuses writes: its store is full](#etcd-refuses-writes-its-store-is-full)
says.

When to use: on a schedule, always; before an upgrade; and right after a
restore, as step 7 of [Restore etcd from a backup](#restore-etcd-from-a-backup)
says.

What dnv does alone: nothing. No dnv program backs etcd up, and nothing
warns when no backup is taken.

Safe steps:

1. Take the backup from one etcd server, as root or as etcd's user:
   `etcdctl --endpoints <one etcd server> snapshot save <file>`. With
   several etcd servers, one is enough, since each holds the whole store.
   But take it from etcd's leader, the server that orders every write.
   `etcdctl --endpoints <every etcd server> endpoint status -w table` shows
   the leader with `IS LEADER` true and the highest `RAFT TERM`, etcd's
   count of its leader elections. A server cut off from the others can hold
   an older store.
2. Check it: `etcdutl snapshot status <file> -w json` prints its store
   revision, its count of keys and its size. A file that this command
   cannot read is no backup.
3. Copy the file off the machines of etcd. Keep several, the newest ones
   and some older ones: a restore of one record may need a backup from just
   before a loss ([Restore one record from a
   backup](#restore-one-record-from-a-backup)).
4. Run steps 1 to 3 on a schedule, for example from a systemd timer or a
   cron job, every hour or more often. The time between two backups is what
   a restore loses. Every pool, volume and snapshot made after the backup
   is lost with its data. The disk nodes free the sides the restored state
   does not name, and the primaries delete the volumes it does not name.
   None of this can be undone. A pool grown after the backup, or whose legs
   moved after it, can break. A pool whose primary moved after the backup
   waits before it serves again ([Restore etcd from a
   backup](#restore-etcd-from-a-backup)).

Steps that can lose data: none in the backup itself. Keep the file where
only root can read it. It names every host, subsystem and address of each
cluster. It holds no volume data, though, and dnv keeps no secret in etcd.

When to stop: `etcdctl snapshot save` fails, or `etcdutl snapshot status`
cannot read the file. The etcd server is then in trouble. Read [etcd
refuses writes: its store is full](#etcd-refuses-writes-its-store-is-full)
and ask for help.

Tested: the end-to-end suite's upgrade case (`integtest/e2e_test.sh`, run
with `--only upgrade`) takes a backup with `etcdctl snapshot save` from its
one etcd server. It reads the backup with `etcdutl snapshot status`. A
schedule, and a backup taken from one of several etcd servers, are not
tested.

## Restore etcd from a backup

Words: a **backup** is as [Back up etcd](#back-up-etcd) says. A **restore**
is etcd's restore tool run on a backup: `etcdutl snapshot restore` on etcd
3.6. etcd's **quorum** is more than half of its etcd servers. etcd writes
and reads only while a quorum of its servers answer one another. The
**restore check**, `dnvctl cn check-restore`, compares what one controller
node's agent holds with the restored etcd, pool by pool. An agent's
**local files** are the desired state it last accepted. It keeps them in
its store folder, and builds again from them at each start ([Leftovers on
a node](#leftovers-on-a-node) names them).

When: etcd lost its data, or holds data that cannot be used, or lost its
quorum for good, and a backup is the copy of the desired state left.

How to confirm: etcd does not start on its data, or `dnvctl cluster list`
lists none of the clusters it held. A lost quorum: half of the etcd
servers or fewer answer `etcdctl --endpoints <every etcd server> endpoint
status`, and the others will not come back. While they may come back, etcd is
only down: wait for them ([While the control plane is
down](#while-the-control-plane-is-down)), since a restore loses every change
since the backup.

What dnv does alone:

- Nothing restores etcd by itself. While etcd is down the data plane goes
  on: each node's `dnv_tgt` keeps what its agents built, hosts keep their
  IO, and the workers change nothing. Every cdc stays stopped from step 1 to
  step 7: hosts keep their paths but learn of no change meanwhile ([While
  the control plane is down](#while-the-control-plane-is-down)).
- A restore brings the desired state back to the backup's time. What was
  made after the backup is lost. Disk nodes free the sides the restored
  state does not name, data included. Primaries delete the volumes it does
  not name, data included. A pool that grew, or whose legs moved, since
  the backup can break. Its slice's store spans groups the restored records
  lack, or the records name legs whose sides their disk nodes have freed.
  What was deleted since comes back. A volume whose data the primary has
  deleted comes back as an error, its rows reading `RES_REASON_VOLUME_LOST`.
  One whose data the pool still holds comes back working, with its old
  data. A side whose disk node has freed it since comes back as an error
  too, never made again (step 8). A node added since is unknown to the
  restored state, and a node deleted since comes back. A host added to a
  subsystem's list since the backup is off the restored list. Once the
  workers start, the primary ends that host's connection, and its IO fails
  ([Change a volume's hosts](#change-a-volumes-hosts)). A Kubernetes
  machine that started to use a volume after the backup loses it this
  way. A host taken off a list since the backup is on the restored list
  again, so it may connect again. The restore check does not name such
  hosts.
- A pool's term may have moved after the backup, by a failover, a
  handover, a cntlr replacement, a forced start or a new term in place.
  Such a pool goes back to the term the backup holds, and to the primary
  the backup names. The superblocks of its mirrors still carry the newer
  term. The disk nodes fence the newer term's primary off the legs. A
  mirror refuses to start under a term below the newest on its legs. So
  the pool's groups stay down until a promotion of the pool takes a term
  above that one. The primary may be the same cntlr as at the backup,
  after a forced start, a new term in place or a failover there and back.
  The restore check then reads the pool older, not may break, since what
  an agent tells it carries no term. This is a known issue ([the scope
  page](scope.md)).
- Each agent's local files hold what its node was told before the restore.
  An agent that keeps them refuses a syncup of the restored state until the
  pool's or the node's revision climbs back to the one it holds. Then it
  applies it. So keeping the files only delays the losses above. Deleting
  them lets the restored state reach the node at once. On a controller
  node it also takes each primary there down once the workers start. The
  service of its pool goes with it, until the pool comes back as after a
  crash (step 6).

Safe steps:

1. Stop every worker, every cdc and every gateway. Stop also the
   controller plugin of every CSI driver that calls the gateways: the part
   of the driver that calls the gateway. For example:
   `kubectl -n dnv-csi scale deployment dnv-csi-controller --replicas=0`.
   Keep every agent running. A worker would hand out ids from the restored
   counters, and the controller plugin would retry a volume create as soon
   as a gateway answers.
2. Stop every etcd server and move its data directory aside. When the data
   directory is the mount point of a file system of its own, `mv` cannot
   move it: move the `member` folder in it aside instead, to
   `<data directory>/member.old`. After a lost quorum, and only then, first
   choose what to restore. A server that survived with its data directory
   can hold a newer store than any backup. But one cut off before the loss
   can hold an older one. `etcdutl snapshot status <file> -w json` prints a
   file's store revision. Read it for the file `member/snap/db` in each
   data directory you moved aside. Where you moved the `member` folder
   alone, read it for `<data directory>/member.old/snap/db`. Compare these
   with the store revision of the newest backup. Use the file whose
   revision is the highest as the backup file below. A server's file needs
   `--skip-hash-check` added to each restore, etcd's own way for a file
   copied from a data directory.
   When etcd lost its data or holds data that cannot be used, restore no
   server's own file: restore the newest backup whose data can be used.
   Restore the backup into the data directory that etcd's own command line
   names, `--data-dir`. Use the name and the peer address of that command
   line:
   `etcdutl snapshot restore <backup file> --data-dir <data directory> --name <name> --initial-cluster <name>=<peer URL> --initial-advertise-peer-urls <peer URL>`.
   For the etcd command of [dnv on one machine](tutorial_all_in_one.md),
   that is `--data-dir ./etcd-data --name dnv --initial-cluster
   dnv=http://127.0.0.1:2380 --initial-advertise-peer-urls
   http://127.0.0.1:2380`, run in the tutorial's folder. For the kit's
   example unit, `dnv-etcd.service`, the data directory is
   `/var/lib/dnv-etcd`. The restored `member` folder must end up in that
   path and no other. etcd started on a data directory that is missing or
   holds no `member` folder makes a new, empty store there. It does so
   under `--initial-cluster-state new`, which is the kit unit's setting and
   etcd's default. systemd makes the unit's directory, empty, when it is
   missing. `etcdutl` refuses a data directory that is not empty, such as
   a mount point that holds `member.old`. There, restore into a new folder
   inside it, `--data-dir <data directory>/restored`. Then move
   `<data directory>/restored/member` to `<data directory>/member`, and
   remove the empty `restored` folder. Start etcd with its usual command
   line, with the request caps and the automatic compaction that [Set up
   the control plane](#set-up-the-control-plane) asks for. With several
   etcd servers, restore the same backup on each of them. Give each its
   own `--name` and `--initial-advertise-peer-urls`. Give each the same
   `--initial-cluster`, which names every server you restore:
   `<name 1>=<peer URL 1>,<name 2>=<peer URL 2>,<name 3>=<peer URL 3>`.
   Name there only the servers you restore and start now. After a lost
   quorum, those are the servers that are left, and any new machines in
   place of the lost ones, each restored the same way. A server that
   `--initial-cluster` names but that never starts counts against the
   quorum. When half of the named servers or fewer start, etcd elects no
   leader and answers nothing. `systemctl start` of the kit's example
   unit, `dnv-etcd.service`, then waits without end. Add a server later by
   etcd's own steps, as the When part of [Set up the control
   plane](#set-up-the-control-plane) says.
   Start every etcd server on its restored directory. Then read each
   server alone: a server started on an empty store can join the restored
   ones, and then answers from its empty store. The read is
   `etcdctl --endpoints <client address of that server> --consistency=s get 'dnv cluster_conf ' --prefix --keys-only`.
   `--consistency=s` makes the server answer from its own store at once,
   without asking the leader first. Every server must print the same keys,
   at least one: the key `dnv cluster_conf <name>` of each cluster of the
   backup. Also read each server alone with `etcdctl --endpoints <client
   address of that server> endpoint status -w fields`. Every server must
   print the same `"ClusterID"`, the id etcd gives the servers that elect
   one leader together. A server restored with an `--initial-cluster`
   unlike the others' gets another id and starts as an etcd of its own
   beside them, with the same keys. The gateways and the workers would then
   send their calls to both, and two workers could drive the same pools.
   The servers may print different keys, or none, or different ids. Then a
   server did not start on the restored backup, or started as an etcd of
   its own beside the others. Stop every etcd server. Move every data
   directory aside again, to a name not yet taken. Where you moved the
   `member` folder alone, move that folder to a name not yet taken, such
   as `member.old2`: `mv` onto a folder that exists moves into it. Then
   restore every server again, each with the same `--initial-cluster`,
   which names every server you restore. Only then start the gateways,
   and check that `dnvctl cluster list` names the clusters whose keys the
   first read printed. When it does not, stop the gateways and check that
   the `etcd-endpoints` of their settings name the restored servers.
3. For every cluster, run `dnvctl cluster advance-ids --name <cluster>`.
   Run it before any other call but `dnvctl cluster list`, which names the
   clusters. It moves every id counter of the cluster far forward. Without
   this step a new object can take the ids of an object made after the
   backup. With them it takes that object's remains on the nodes, data
   included: a side's volume on a disk node, a volume in a slice's store,
   an export in a `dnv_tgt`. On a cluster of many pools give it a longer
   `--timeout`.
4. Run the restore check for every controller node:
   `dnvctl --timeout 120 cn check-restore --addr <addr>`. Run it for each
   address `dnvctl cn list` prints, and for each controller node added
   after the backup, which the list does not hold. A node of many pools
   needs a longer `--timeout`. Each row of `pool_list` is one cntlr of a
   pool. Its `verdict` says what the restore does to what that cntlr was
   told. A standby can hold an older state than its primary. Its row then
   lists as lost a volume that was deleted later. So read each pool from
   its row with the highest `held_revision`, on any controller node: the
   cntlr the worker told last. `held_cn_list` lists the controller nodes
   the agent holds. When it is empty, the agent lost its local files.
   Every cntlr its node had in the backup then reads not held, or record
   lost where a record of its pool in the backup is lost (both below).
   - `RESTORE_VERDICT_SAME`: this cntlr was told nothing since the
     backup.
   - `RESTORE_VERDICT_OLDER`: the pool loses every change since the
     backup, and its layout stays as it is. `lost_td_list` lists its
     volumes that are lost, each by `td_id`, with its size, its origin
     (`origin_td_id`, for a snapshot) and whether it was created.
     `returning_td_list` lists the volumes deleted since the backup, by
     `td_id`: their records come back. `dnvctl td list` shows each volume
     with its name and `td_id`.
   - `RESTORE_VERDICT_MAY_BREAK`: as older, and the pool may not come back
     working. `break_reason_list` gives one line for each cause. The first
     is a change of the pool's layout. A side made since, by a grow, a
     repair or a migration, raises `held_max_side_id` above
     `restored_max_side_id`. A side removed since, by a finished or
     cancelled repair or migration or a withdrawn grow, makes
     `held_side_cnt` and `restored_side_cnt` differ. It can be a false
     alarm: a migration made after the backup and not yet finished gives
     it too, while the leg it moves still holds every write. The second is
     a cntlr the agent holds as the primary that the backup holds as a
     standby, or the other way round. The pool's primary moved since, and
     the pool waits, as What dnv does alone says. The third and the fourth
     are a namespace that serves in the backup but was parked or deleted
     since. An example is the namespace of a volume moved to a pool of
     another etcd, before or after the move's last step deleted it. The
     line names it by its `ns_id`, which `dnvctl ss list` shows with each
     subsystem's namespaces. On every pool with a row read may break, stop
     the hosts' IO before step 7 starts the workers: unmount its volumes on
     each host, or stop what writes them. Step 5's copy of a lost volume
     may read first. Once a worker starts, the old primary can be told to
     serve beside the new one. A volume can then have two serving copies,
     one of them old. The check's rows are the only record of this. Step 6
     deletes the agents' local files, so no agent can tell a new worker
     which node served. Start the hosts' IO on such a pool again only after
     step 7, once two things hold. The status read, `dnvctl cluster
     get-status`, lists no row of the pool. Each namespace the line names
     is parked again with `dnvctl ns set-suspended`, or deleted with
     `dnvctl ns delete`, as step 8 says for a namespace that came back.
   - `RESTORE_VERDICT_NEW`: the pool is not in the backup and is lost
     whole, with each volume `lost_td_list` lists. `nqn_list` names its
     subsystems; the NQN of a Kubernetes volume's subsystem carries the
     volume's name.
   - `RESTORE_VERDICT_BEHIND`: the agent holds an older state than the
     backup. Either this cntlr was behind its pool at the backup and was
     not told since, or its local files were put back from an older copy.
     Nothing can be compared. An agent that lost its local files holds
     nothing. Its rows read not held, or record lost where a record of the
     pool in the backup is lost, until the worker tells it the current
     state again.
   - `RESTORE_VERDICT_NOT_HELD`: a cntlr of the backup that the node no
     longer holds. Either the pool was deleted or the cntlr moved to
     another node after the backup, or the agent lost its local files
     (`held_cn_list` is empty). The cntlr comes back.
   - `RESTORE_VERDICT_NOT_LOADED`: the agent names the cntlr but holds
     none of its state. Either it could not load the cntlr's file, or the
     cntlr was made just before the failure and its state never came. The
     latter is often a cntlr of a pool made after the backup. Nothing can
     be compared.
   - `RESTORE_VERDICT_RECORD_LOST`: a record of the pool in the backup is
     missing or broken, or the backup's node names a cntlr of a pool the
     backup does not hold.
5. To keep a lost volume, copy its data off now, through a host that still
   has a path to it. No worker runs, so each node still serves what it held
   before the restore.
6. For each agent: stop it, copy its local files aside, delete them, and
   start it again. The copy is the last record of what the node was told
   before the restore. Never put the copy back, nor local files from any
   other older copy. An agent started on older files builds what they name
   until the worker's first syncup reaches it. Its sweeps can remove what
   they do not name, a primary's volumes included, with their data. Once
   the workers of step 7 send the restored state, the agent takes what its
   `dnv_tgt` still holds under the names that state gives. The primaries'
   stacks are the exception. A controller node's agent keeps, among its
   local files, the term each primary's stack on its node was built under.
   Started without them, it takes each such stack down at the workers'
   first request. The pool's lease on that node is then lost for that term
   ([the scope
   page](scope.md#61-cases-where-dnv-does-not-come-back-alone)). Each such
   pool then comes back as after a crash, once its primary threshold has
   passed. It comes back by a takeover, or by a new term for the same
   cntlr where no standby can take the role. It has the pause and the
   compare of the legs that a crash brings ([the scope
   page](scope.md#8-waits-a-host-can-see)). The hosts' IO waits meanwhile,
   and no write is lost. A disk node agent has no fence record left. It
   takes anew the fence of each pool whose primary is connected to its
   legs ([the scope page](scope.md#55-records-and-tools)). A pool whose
   term moved stays down, as What dnv does alone says.
7. First set each subsystem's list to exactly the hosts that use it now.
   `dnvctl ss list` shows each list. On each host, `nvme list-subsys` shows
   the subsystems it is connected to.
   `cat /sys/class/nvme/nvme*/hostnqn 2>/dev/null | sort -u` prints the
   host NQN of its connections. For a volume of the Kubernetes driver,
   `kubectl get volumeattachment` names the one Kubernetes node the volume
   is attached to. The list must hold that node's host NQN alone, or
   nothing when the volume is attached to no node. The driver attaches a
   volume to a node only when the list is empty or names that node alone.
   Where a list misses a host that uses the volume, or names a host that
   stopped using it after the backup, give the whole list again, as
   [Change a volume's hosts](#change-a-volumes-hosts) says. Then start
   the workers and the cdc, and let clients call the gateways again. Start
   the CSI controller plugin again with its former count of copies. Take a
   new backup: a later restore of a backup from before step 3 would hand
   out again the ids handed out since. Discard every revision token read
   before the restore. A restored revision can climb back to the same
   number, and the token would then pass.
8. Kubernetes still holds its record of each volume whose pool step 4 found
   new: delete the record, or make the volume again. Delete again each
   volume step 4 listed in `returning_td_list`: it was deleted after the
   backup. A namespace that exported the volume at the backup comes back
   too. The delete is then refused, with the number of that namespace and
   the NQN of its subsystem. First delete the namespace,
   `dnvctl ns delete --nqn <nqn> --idx <number>`. Or point it at the
   volume it used before the restore,
   `dnvctl ns set-dev --nqn <nqn> --idx <number> --td <volume name>`. A
   pool deleted after the backup comes back. It is a pool whose rows of
   its `sp_id`, on every controller node, all read
   `RESTORE_VERDICT_NOT_HELD`. Each of those checks must list its node in
   `held_cn_list` with a `revision` at or above that check's
   `restored_revision`. Delete that pool again. A node held at a lower
   revision was never told of a cntlr the backup names, so its rows do not
   show a delete. A pool that has any other row lives on another node. A
   pool seen only by a node whose agent lost its local files, or only by
   nodes held at a lower revision, is not known to be deleted. Delete
   neither. A side whose disk node freed it after the backup, with its
   pool deleted or its leg moved or repaired away, comes back as an error
   that does not heal. `dnvctl --sp '<pool name>' sp inspect-side --id
   <side id>` shows its row, `side_info.side_info`, reading error with the
   text `lvol missing: the side is provisioned and its lvol is not in the
   disk node's store; it is never made again`. The disk node never makes
   such a side again, since an empty side would pass for the leg's lost
   data. When the pool was deleted after the backup, delete it again, as
   above. In a pool that lives, a repair replaces its leg: the worker's,
   once the side has read unhealthy for the pool's `side_unhealthy`, or
   yours, as [Repair a leg by hand](#repair-a-leg-by-hand) says.
   A node deleted after the backup comes back as well. It reads unhealthy
   while no agent answers for it; delete it again, as [Remove a
   node](#remove-a-node) says. A node added after the backup is unknown,
   and what it built stays on its machine. Remove it as [Leftovers on a
   node](#leftovers-on-a-node) says before you create it again. For a disk
   node, remove also its old store, as [Reuse a disk from an old
   node](#reuse-a-disk-from-an-old-node) says. Created again, it takes a
   new id, and its agent never formats over the store of the old one.

Steps that can lose data:

- Step 6 makes every loss of step 4 happen, with no undo. Every volume
  made after the backup, snapshots included, is deleted with its data. An
  agent whose files are kept meets the same losses later, once the
  revisions climb back.
- Step 7 ends the connection of each host that a restored list leaves
  out, and that host's writes fail, unless step 7 gave it back first.
- A host taken off a list after the backup may stay on the restored list
  after step 7. It may then connect to the volume again, as a host that
  uses nvme-stas does by itself once the cdc lists the subsystem to it.
  What writes on it then writes beside the host that uses the volume now.
- Step 6 before step 3, or a worker started before step 3, can give a new
  object the remains of one made after the backup, data included.
- Step 1 keeps every cdc stopped until step 7. A host that uses nvme-stas
  keeps its paths meanwhile. An outage longer than the cdc suite runs is
  not tested (While the control plane is down).
- Step 8 deletes again the volumes and the pools that came back, with any
  data they hold: a volume that came back working holds its old data.
- A volume made in a cluster created after the backup is lost unseen: no
  call names that cluster.

When to stop and ask for help, before step 6:

- a node whose agent does not answer the check: a pool none of whose
  controller nodes answers is not seen;
- a node whose check lists no held node while its node in the backup
  names cntlrs: its agent lost what the node was told;
- a pool with a `RESTORE_VERDICT_BEHIND` or `RESTORE_VERDICT_NOT_LOADED`
  row, and no row read `RESTORE_VERDICT_SAME`, `RESTORE_VERDICT_OLDER`,
  `RESTORE_VERDICT_MAY_BREAK` or `RESTORE_VERDICT_NEW`: its losses are
  then not known;
- a row read `RESTORE_VERDICT_RECORD_LOST`;
- a lost volume that must be kept and that no host can reach.

A pool whose every row is not held, from nodes whose agents hold their
nodes at or above the restored revision, was deleted after the backup:
step 8 deletes it again. The check lists no disk node's sides. The sides a
disk node frees at step 6 belong to the pools the check finds new, older
or breaking, and to the pools it does not see. After step 7: a pool whose
term moved after the backup and whose groups do not start. Ask for help.

Tested: the gateway's Go tests check every verdict against planted records
and a fake agent. The controller node agent's tests check what it answers.
The gateway suite's smoke case (`integtest/gateway_test.sh`) runs the id
step on a live pool, and then the check over a fake controller node. The
end-to-end suite's opt-in upgrade case (`integtest/e2e_test.sh`, run with
`--only upgrade`) runs on real agents. It runs steps 1 to 6 and, of step
7, the start of the workers and the cdc and the new backup. That is a real
`etcdutl` restore into etcd's data directory, the old one moved aside, the
id step, and the check on every controller node. A host's writes into a
pool made after the backup go on with no failure through the restore, and
every agent's files are reset. The case then checks that each pool's
primary is taken down at the workers' first request, its agent holding no
term file for it. Its pools wait far longer than the case for their
primary threshold. So it disables the primaries of two of them, and their
standbys take the roles under new terms. It checks that a pool made
before the backup keeps its data, read through its new primary. It checks
that the pool made after the backup reads new, with its lost volumes. It
checks that a pool grown after the backup reads may break and then
breaks: its new primary refuses the store on the chain of groups the
restored records want. It checks that a new pool's id lies above that of
the pool made after the backup. It checks that a new volume's id lies
above every id the grow after the backup took. It checks that the disk
nodes free the sides made after the backup. The case runs one etcd server
and no Kubernetes. It adds or takes away no node or host after the backup,
and moves no primary between the backup and the restore. So step 2's
reads of each etcd server alone, step 7's list change and step 8 do not
run. The wait of a pool whose primary moved is not shown, and no pool
comes back by its own threshold. No suite tests the restore of several
etcd servers, after a lost quorum or otherwise. No suite tests a restore
from a server's own data directory, or a restore into a data directory
that is the mount point of a file system of its own. What step 2 says of
etcd servers that start on an empty store, or with another
`--initial-cluster`, was seen in checks by hand with three etcd servers
on one machine.

### Restore one record from a backup

Words: a **lost record** is a record that a pool's lists name and that etcd
no longer holds, after a hand edit or a bug. Its key names its kind, its
cluster, its pool and its name, the ids in hex with 16 digits. An example
is the key of a volume: `dnv thin_device <cluster id> <pool id> <volume
name>`. A **scratch etcd** is a second etcd you start on a copy of a
backup, on ports of its own, for reading alone.

Symptom: `dnvctl cluster get-status` shows a `lost-record` line whose
object is the key. Its text says that the pool's records name this key and
etcd does not hold it, and that the worker sends the pool nothing. It also
says never to remove the name from its list. For a volume's record,
`dnvctl td list` of the pool fails with the error code ABORTED, naming the
key as missing. `dnvctl td delete` of the volume answers NOT_FOUND, and a
create of its name ALREADY_EXISTS. The worker's log shows the record
`invalid stored conf` at `error` with `listed record missing:` and the
key.

Confirm: `etcdctl --endpoints <every etcd server> get '<key>' --keys-only`
prints nothing. Quote the key: it holds spaces.

What dnv does alone: the worker sends the pool's nodes nothing, and runs no
reaction for the pool, a failover among them. It tries again every 2
seconds at the default. What the nodes built keeps serving. A change of the
pool made meanwhile is stored but reaches no node: a volume created
meanwhile is not built. Once the record is back, the worker drives the pool
again at its next try, with no step from you.

Safe steps, for a volume's record:

1. Change nothing in the pool until step 10.
2. Pick the newest backup that holds the record with `created` true: one
   taken after the volume was recorded as created.
3. Restore that backup into a scratch folder, with two free ports of your
   choice for the scratch etcd:
   `etcdutl snapshot restore <backup file> --data-dir <scratch folder>/etcd --name scratch --initial-cluster scratch=http://127.0.0.1:<peer port> --initial-advertise-peer-urls http://127.0.0.1:<peer port>`.
4. Start the scratch etcd on it:
   `etcd --name scratch --data-dir <scratch folder>/etcd --listen-client-urls http://127.0.0.1:<client port> --advertise-client-urls http://127.0.0.1:<client port> --listen-peer-urls http://127.0.0.1:<peer port> --initial-advertise-peer-urls http://127.0.0.1:<peer port> --initial-cluster scratch=http://127.0.0.1:<peer port> --max-txn-ops=2048 --max-request-bytes=33554432`.
   Never start a worker or a cdc on it: a worker there would drive the
   nodes back to the backup's state.
5. Read the record as the backup holds it, through a gateway of its own on
   the scratch etcd:
   `dnv-gateway --grpc-address 127.0.0.1:<gateway port> --etcd-endpoints 127.0.0.1:<client port>`,
   then
   `dnvctl --gateway-address 127.0.0.1:<gateway port> --cluster <cluster> --sp <pool> td list`.
   Check that `name_to_td.<volume>` shows `created` true, and note its
   `td_id`. Send no write through this gateway.
6. Check that the record is the one of the live volume, through the live
   gateway. While the record is lost, the worker sends the primary nothing.
   So the primary keeps the volumes it last built, each under its `td_id`.
   `dnvctl cntlr inspect --id <primary cntlr id>` must show a row of the
   backup's `td_id` in `cntlr_info.td_id_to_volume`. The primary is the
   cntlr whose `primary` is true under `cntlr_list` of `dnvctl sp get`. Its
   id stands at the same place in `sp_conf.cntlr_id_list`. If the volume
   was deleted and made again under the same name after the backup, it has
   another `td_id`. The primary's rows show that one, not the backup's. The
   backup's record is then of the old volume, so stop, as When to stop
   says.
7. Check again that the live etcd lacks the key, as Confirm says, and that
   the scratch etcd holds it:
   `etcdctl --endpoints http://127.0.0.1:<client port> get '<key>' --keys-only`
   prints the key.
8. Copy the record's value into a file. etcd prints a value in base64 in
   its JSON output:
   `etcdctl --endpoints http://127.0.0.1:<client port> get '<key>' -w json | jq -r '.kvs[0].value' | base64 -d > <scratch folder>/record.bin`.
9. Put it back on the live etcd:
   `etcdctl --endpoints <every etcd server> put '<key>' < <scratch folder>/record.bin`.
   It prints `OK`.
10. Stop the scratch gateway and the scratch etcd, and delete the scratch
    folder.
11. Check: within a few seconds, three things hold. The `lost-record` line
    is gone from every page of `dnvctl cluster get-status`.
    `dnvctl td list` answers again and shows the volume as the backup held
    it. A change made meanwhile reaches the nodes, such as a volume created
    meanwhile that is now recorded as created.

Steps that can lose data:

- Removing the volume's name from the pool's lists, by a hand edit of the
  pool's record, instead of restoring the record: the primary then deletes
  that volume's data for good.
- The record of an older volume of the same name, put back without the
  check of step 6. Such a volume was deleted and made again after the
  backup. The primary takes the live volume for one the pool no longer
  holds, and deletes its blocks for good.
- A record from a backup taken before the volume was recorded as created.
  It loses nothing but keeps the volume down. The primary takes it for a
  volume to make, and finds the volume's data where it would make an empty
  one. It leaves the data alone, and the volume's rows read an error,
  `RES_REASON_VOLUME_NOT_ADOPTED`. Ask for help, as When to stop says.
- A worker started on the scratch etcd, or a put of another key or value.

When to stop:

- no backup holds the record with `created` true;
- the primary shows no row of the backup's `td_id`, as when the volume was
  made again after that backup;
- the volume's rows read `RES_REASON_VOLUME_NOT_ADOPTED` once its record
  is back;
- the line names another kind of record: a slice, a cntlr, a subsystem, a
  clone, a transfer, a migration or a repair. Such a record changes with
  the pool's legs, its health and its hosts, so a backup's copy is older
  than the pool;
- the line names the pool's revision key, the pool's id-to-name record, or
  a disk node's or a controller node's record.

Ask for help.

Tested: no suite runs it. The gateway's Go tests check the status read's
`lost-record` line, and the worker's tests that a pool with a lost record
gets no syncup, with the record `invalid stored conf`.

## Upgrade dnv

Words: the Go programs of dnv upgrade **in lockstep**. Every Go program of
one etcd stops, and every program file is replaced. Only then does any
program start again, since no two builds may run at once. The Go programs
of one etcd are every gateway, worker and cdc, the agents of every cluster
the etcd holds, and every CSI driver that calls its gateways. For a CSI
driver, that is its controller plugin, the part that calls the gateway, and
its node plugins, the part on each Kubernetes node. `dnv_tgt` is not part
of this upgrade. It serves on while the agents stop and start. It is
upgraded machine by machine on its own ([Stop, start or upgrade a
machine's dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt)). A
**build** is one version of the dnv programs. The **install kit** holds the
units of the Go programs, in `deploy/systemd/`: `dnv-agent-dn@.service`,
one instance for each disk, `dnv-agent-cn.service`, `dnv-gateway.service`,
`dnv-worker.service` and `dnv-cdc.service`. The commands below use those
names. A machine set up another way stops and starts its programs its own
way. The folder also holds `dnv-etcd.service`, an example for etcd, which
an upgrade of dnv does not touch. It also holds `dnv-tgt@.service` and
`dnv-node-prep.service`, which the next section uses.

When to use: a new release is out and its notes allow an upgrade from the
build you run. There is no rolling upgrade of the Go programs and no
downgrade: no build may replace a newer one ([the scope page](scope.md)). A
release whose notes say that the disks must be made again cannot be
upgraded to in place: its data must be copied to a new cluster.

The calls an agent sends its `dnv_tgt` carry a version of their own, the
**API version**. `dnv_tgt` answers it beside its build's version. An agent
accepts exactly the API version it was built for, and refuses any other
`dnv_tgt`. So these steps work only when the new agents accept the API
version of the running `dnv_tgt` processes. The new build's node check of
step 1 shows it, and the release's notes say it. A release whose agents
need another API version than the running processes answer is upgraded as
its notes say, not by these steps.

What dnv does alone: nothing during the upgrade. A stopped agent, and a
stopped node plugin, leave their node's data plane and mounts in place.
Each `dnv_tgt` keeps serving what its agents built. A primary's mirrors
keep their lease by their own IO to the legs. So the hosts' IO goes on
while every Go program is stopped, with no failover and no repair. Once
the workers start, each drives nothing for its join grace, the worker's
`--vote-grace-time`, 60 seconds at the default. Each agent checks its
`dnv_tgt` as it starts. It refuses an API version it was not built for, a
build other than the product build, or a process of the other role. Such
an agent stays starting and builds nothing. Its replies name the reason.
Its log holds the record `agent data plane waited for` with the reason, or
`cn agent data plane refused` on a controller node.

Safe steps, in this order:

1. Before the upgrade: take a backup ([Back up etcd](#back-up-etcd)). Note
   what `dnvctl cluster get-status --name <cluster>` shows for each
   cluster, every page of it ([Read what is wrong](#read-what-is-wrong)).
   Run the new build's node check on every node, as root. Run it from the
   release folder, with the flags its agent will run with: `<release
   folder>/dnv-agent check dn --config /etc/dnv/dnv-agent-dn-<name>.yaml`
   for each disk, and `<release folder>/dnv-agent check cn --config
   /etc/dnv/dnv-agent-cn.yaml` ([Check a node before it
   joins](#check-a-node-before-it-joins)). No line may read `FAIL`. Its
   `dnv_tgt process` line reads the running process as the new agent will.
   A `FAIL` there stops the upgrade. An API version the new agent refuses
   shows there as a `FAIL`. On each host, compare `nvme list-subsys` with
   `dnvctl ss list`. A host may be off a subsystem's list but still
   connected. The primary ends the connections of a host off the list at a
   converge, so such a host loses its connection at the new agent's first
   converge. On such a host, stop the volume's users and run
   `nvme disconnect -n <subsystem nqn>` first.
2. Stop every worker first: `systemctl stop dnv-worker.service` on each
   control-plane machine. It returns once the worker has ended. Check with
   `systemctl is-active dnv-worker.service` that none still runs.
3. Stop every gateway and every cdc, in any order:
   `systemctl stop dnv-gateway.service dnv-cdc.service`. Stop the CSI
   driver: `kubectl -n dnv-csi scale deployment dnv-csi-controller
   --replicas=0` and `kubectl -n dnv-csi delete daemonset dnv-csi-node`.
4. Stop every agent: `systemctl stop dnv-agent-cn.service` on each
   controller node, then `systemctl stop 'dnv-agent-dn@*'` on each disk
   node machine. Do not stop `dnv-tgt@cn` or `dnv-tgt@dn`: an agent's stop
   leaves its `dnv_tgt` running, and the hosts' IO goes on through it.
5. Replace every Go program file of the new release on every machine,
   `dnvctl` included. On a machine set up from the install kit, also copy
   the new release's units of the Go programs over the installed ones.
   These are the five units that Words names. Make your own changes of
   each unit again. Then run `systemctl daemon-reload`: until then systemd
   keeps the old units. Leave `/usr/local/bin/dnv_tgt` as it is: the next
   section replaces it, machine by machine.
6. Run the node check of step 1 again on every node: this run decides. No
   line may read `FAIL`; a `WARN` is handled as [Check a node before it
   joins](#check-a-node-before-it-joins) says.
7. Start the agents: `systemctl start dnv-agent-dn@<instance>.service` for
   the instance of each disk on each disk node machine, then
   `systemctl start dnv-agent-cn.service` on each controller node. Wait
   until each agent's log holds `agent started`, the record that it has
   checked its `dnv_tgt` and read back what it holds. While an agent is
   still starting, the worker waits before it judges it. It waits for the
   cluster's start hold at most, 120 seconds by default ([A planned restart
   of an agent](#a-planned-restart-of-an-agent)).
8. Check that every program runs the new build. `--version` on each
   program file prints its build, such as `dnv-agent --version`. The first
   record each agent logs, `agent node versions`, carries the `version` the
   running agent was built as. A program that was not stopped still runs
   the old build from a file the new one replaced.
9. Start every gateway and every cdc, `systemctl start dnv-gateway.service
   dnv-cdc.service`, and check the `version` of their start records,
   `gateway starting` and `cdc starting`.
10. Build the driver's image from the new release's folder. Build it under
    the name its `deploy/controller.yaml` gives it, `dnv-csi:` and the
    release's version. Import it into every Kubernetes node's image store,
    as the CSI tutorial's "The image" does: the new manifests name the new
    tag, which no node holds yet. Then start the CSI driver from the new
    release's files, as the list below names them, with
    `kubectl apply -f <file>` for each. This starts the node plugins again.
    Give the controller plugin back its copies:
    `kubectl -n dnv-csi scale deployment dnv-csi-controller
    --replicas=2`. Their start records carry `version` too.
11. Start the workers last: `systemctl start dnv-worker.service`, and check
    the `version` of the `worker starting` record.
12. Check once the join grace has passed. For each cluster,
    `dnvctl cluster get-status --name <cluster>`, every page of it, shows
    no line that step 1 did not show. The worker's log holds no
    `reaction applied` record. Take a new backup.
13. If the release ships a new `dnv_tgt`, upgrade it now, one machine at a
    time ([Stop, start or upgrade a machine's
    dnv_tgt](#stop-start-or-upgrade-a-machines-dnv_tgt)).

The CSI driver's files: apply these files of the new release's `deploy/`
folder by name: `namespace.yaml`, `csidriver.yaml`,
`controller-serviceaccount.yaml`, `node-serviceaccount.yaml`,
`controller-clusterrole.yaml`, `controller-clusterrolebinding.yaml`,
`controller-role.yaml`, `controller-rolebinding.yaml`, `controller.yaml`
and `node.yaml`. Make your own changes of each file again, such as another
driver image name or another directory of the kubelet, the Kubernetes
program on each machine. Do not apply `config.yaml`, `storageclass.yaml`
or `networkpolicy.yaml`: they are examples that hold placeholders, and you
keep your own copies. If applied, the example `config.yaml` would point
both plugins at the placeholder addresses. Then every create of a volume
would fail, and so would every attach, the step that lets a Kubernetes
node into a volume's subsystem. The storage class is the Kubernetes record
that names the cluster, the legs of each group and the cntlr count of each
new volume. The example storage class would name the placeholder cluster.
Where your class of its name names another cluster, the example would be
refused, since Kubernetes lets no one change a storage class's settings.
The example policy names no Kubernetes namespace. So it would replace your
own copy in the current Kubernetes namespace. The rights of the controller
plugin within its Kubernetes namespace are a file of their own,
`controller-role.yaml`. The new `controller-clusterrole.yaml` applied
without it takes them away. The controller plugin's provisioner, the
helper program that asks it for volumes, then stops at its start.

Unless the new release's notes say that the disks must be made again, a
disk node's disk keeps its store across every upgrade, and each new build
reads it as it is.

Steps that can lose data:

- A worker left running while the agents stop: it reads each stopped agent
  as a failed node, fails primaries over, replaces cntlrs and repairs legs.
- An older build started after a newer one: it ignores what the newer one
  added and can undo it.
- A host still connected but off a subsystem's list, when the new agent
  ends its connection: its writes fail.
- An agent that refuses its `dnv_tgt` and stays starting past the start
  hold: the worker then reacts as to a failed node, at the pools'
  thresholds.
- Every cdc stopped from step 3 to step 9 for longer than the cdc suite
  runs, on a host that uses nvme-stas: that is not tested. If nvme-stas
  drops the host's paths, the volumes' IO fails and writes not yet flushed
  are lost ([While the control plane is
  down](#while-the-control-plane-is-down)).

When to stop: stop, start no more programs, and ask for help in any of
these cases. A program prints or logs another version than the new one. A
line of the node check reads `FAIL`. An agent does not log
`agent started`, or logs that it refuses its data plane. At step 12, a line
that step 1 did not show, or a `reaction applied` record, shows. Never go
back to the old build by starting its files again.

Tested: no suite installs one build over another. The end-to-end suite
(`integtest/e2e_test.sh`) runs the parts. Its react case stops the
primary's controller node agent in order while its `dnv_tgt` serves. A
host reads the volume while no agent runs. The case then starts the agent
again on the same `dnv_tgt`. It checks that the agent reports no
data-plane restart and builds or tears down nothing, and that nothing
fails over. Its opt-in reboot case stops and kills the agent alone, with
the same outcome. Its opt-in upgrade case stops the control plane, etcd
included, while a host writes, with no failed write. It then stops and
starts every agent. The agents' unit tests, on a fake `dnv_tgt`, check
that an agent refuses an unknown API version and a process of the other
role, and stays starting. The node checks of steps 1 and 6, the units of
step 5 and the CSI driver's part, steps 3 and 10, are not tested.

## Stop, start or upgrade a machine's dnv_tgt

Words: a machine runs one `dnv_tgt` for each role it has, as the systemd
unit `dnv-tgt@dn` for the disk node role and `dnv-tgt@cn` for the
controller node role. Each start of a `dnv_tgt` is a new **instance**,
with a new random id. It starts empty. The agents of its role tell the new
instance from the old one and build their objects again. The
**version check** is the agent's check of the process it connects to: its
API version, the one the agent was built for, and its role's settings.

When: use these steps to give a machine a new `dnv_tgt`, the program file
of a release, one machine at a time. Use them to change a setting of a
`dnv_tgt` within the bounds of step 5: its core mask, its memory or its
drives, in `/etc/dnv/dnv-tgt-<role>.env`, or its start-up config,
`/etc/dnv/dnv-tgt-<role>.json`. Use them also to restart it. A machine that
reboots, or a `dnv_tgt` that stops by a fault, goes through the same
restart, unplanned ([A dnv_tgt restart](#a-dnv_tgt-restart)).

What dnv does alone:

- A stopped `dnv_tgt` takes its role's whole data plane on the machine
  down. A controller node loses every stack it built. Each pool whose
  primary was there fails over to a standby after its `primary_unhealthy`,
  and its hosts see the pause of a failover ([Read a
  failover](#read-a-failover)). A disk node machine loses every leg of
  every disk node it holds at once. The primaries' mirrors fail those legs
  after the pool's leg deadline and serve on from the groups' other legs.
  A group that has no other healthy leg, as in a pool of one leg per
  group, serves no IO until the machine's `dnv_tgt` is back.
- If a `dnv_tgt` exits with an error, the unit starts it again after 5
  seconds. A role started 5 times within 300 seconds is left failed until
  `systemctl reset-failed dnv-tgt@<role>`. `systemctl --failed` lists it.
  A clean stop, `systemctl stop`, is not started again. A start runs the
  node preparation first, `dnv-node-prep.service`, when it has not run
  since the boot or its last run failed. The node preparation reserves the
  hugepages and binds the `pcie` drives.
- When the new instance answers, each agent of the role checks it. An
  agent that accepts it reports the data plane restarted, and the worker
  then waits no start hold for it. A disk node agent loads its store again
  and exports its sides again to the pool's confirmed primary alone. The
  primaries take the legs back and copy what they missed. A controller
  node agent builds its standbys' subsystems again at their next converge.
  A cntlr that was the primary stays down, its rows reading
  `RES_REASON_DATA_PLANE_RESTARTED`, until the worker fails its pool over.
  Where the pool has no other cntlr to fail over to, the worker instead
  makes the same cntlr the primary again under a new term. That cntlr then
  builds its stack again from the legs up.
- An agent may refuse the process: for its API version, for a build other
  than the product build, or for settings that are not its role's. Such an
  agent stays starting and builds nothing. Its log holds
  `agent data plane refused` on a disk node, or
  `cn agent data plane refused` on a controller node. The worker then
  reacts at the pools' thresholds as to a failed node.

Safe steps, one machine at a time; finish each machine, with every pool of
it healthy again, before the next:

1. Read the version the process runs. `dnvctl dn inspect --addr <addr>`
   shows the running process's version, API version and instance under
   `dn_info.data_plane`. `dnvctl cn inspect --addr <addr>` shows them under
   `cn_info.data_plane`. As root on the machine, `dnv-agent check dn` and
   `check cn` name the version on their `dnv_tgt binary` and
   `dnv_tgt process` lines. They warn when the process runs a file replaced
   since its start.
2. For a controller node: hand each of its primaries over first. Skip
   this step for a pool whose level is `NO_STORE` or below: there the
   worker makes no failover. `dnvctl cn get --addr <addr>` lists the node's
   cntlrs in `cn_conf.cntlr_ptr_list`. Take each of them that is its pool's
   primary. First check that `dnvctl --sp '<pool name>' sp get` shows
   another cntlr of the pool with `disabled` false and `err_epoch` 0: an
   enabled standby with no health epoch. If it has one, disable the
   primary:
   `dnvctl --sp '<pool name>' cntlr set-enabled --id <cntlr id> --enabled=false`.
   The worker then hands the role to that standby in order. The old
   primary holds the hosts' IO on its path while the new one is built.
   Then it turns its path away. A host that follows the discovery log has
   dropped that path at the disable already, and its IO waits until the
   new primary serves ([Read a failover](#read-a-failover)). Wait until
   `dnvctl --sp '<pool name>' sp get` shows another cntlr as the primary
   with `settling` false. The pool may have no such standby, such as a
   pool of one cntlr or one whose standbys are all disabled or carry a
   health epoch. Then do not disable the primary. No failover would follow,
   and the disabled cntlr would leave the cdc's list, so the hosts would
   lose their last path. Give the pool a standby first ([Replace a cntlr by
   hand](#replace-a-cntlr-by-hand)), or leave the primary enabled and
   accept the pause of its takeover once the process stops ([Read a
   failover](#read-a-failover)).
3. For a disk node machine: check its groups first. Find each pool with a
   side on any disk node of the machine: `dnvctl dn get --addr <addr>`
   lists a disk node's sides in `dn_conf.side_ptr_list`. For each such
   pool, `dnvctl --sp '<pool name>' sp get` lists each group's legs, under
   `slice_list`, `meta_grp_list` and `data_grp_list`. It shows the disk
   node of each leg's side as `addr_port`. No group may have two legs on
   the machine's disk nodes, since the stop takes both out at once. A group
   of one leg on the machine stops serving for the time of the stop: move
   its leg first ([Move a leg to another disk
   node](#move-a-leg-to-another-disk-node)), or plan that pool's outage.
   Then wait until `dnvctl cluster get-status` lists no row of these pools,
   so that every other leg of their groups is healthy and no copy runs.
4. Stop the process: `sudo systemctl stop dnv-tgt@<role>`. It stops
   cleanly: a disk node role's `dnv_tgt` writes each store's clean state
   before it exits, so the next start loads them fast. The agents keep
   running; until the process is back, their rows read errors, and each
   node's health epoch is set. Keep the stop short. A side whose disk node
   stays unhealthy for the pool's `side_unhealthy`, 600 seconds at the
   default, gets its leg repaired onto another disk node. A cntlr on a
   controller node that stays unhealthy for `cntlr_unhealthy`, 600 seconds,
   is replaced.
5. If the release ships a new `dnv_tgt`, put it in place:
   `sudo install -m 0755 <release folder>/dnv_tgt /usr/local/bin/dnv_tgt`.
   This replaces the file rather than writing into it. So it works while
   the machine's other role still runs the old file. That process takes
   the new file at its own restart, and its node check warns until then.
   Change the settings files now, if that is the purpose of the stop,
   under these rules:
   - The hugepages and the `pcie` drives' binding come from
     `/etc/dnv/node.env`. Its unit `dnv-node-prep` runs once a boot: a
     `dnv_tgt` start does not run it again once it has succeeded. A
     larger `DNV_TGT_MEM_MB`, or a new `-A` drive in `DNV_TGT_PCI` of
     `/etc/dnv/dnv-tgt-<role>.env`, needs `DNV_HUGEPAGES` or
     `DNV_PCIE_DRIVES` of `/etc/dnv/node.env` changed with it. Then run
     `sudo systemctl restart dnv-node-prep` and read `journalctl -u
     dnv-node-prep` before step 6. Otherwise the process fails its start
     five times and the unit is left failed, with every leg of the machine
     out, and repairs follow after the pools' `side_unhealthy`.
   - In the start-up config, `/etc/dnv/dnv-tgt-<role>.json`, keep every
     setting the agents check as shipped but one. The agents check the
     duplicate-host policy, bdev examine off and zero-on-allocate. They
     check the TCP transport's queue depth, connections for IO per
     controller and in-capsule data size. On a controller node they also
     check the `bdev_nvme` timeout and retry options. An agent refuses a
     process with any other value. The one exception is a disk node's
     subsystem limit, `max_subsystems`: it may be raised, never lowered. An
     agent refuses a value below the shipped 4096 and accepts a larger one.
     A larger one costs the process memory, so size `DNV_TGT_MEM_MB` by the
     formula of `/etc/dnv/dnv-tgt-dn.env` with it. The one addition you may
     make is a subsystem `iobuf` with its pool sizes, which gives a
     controller node more buffers for the IO its gates hold.
   - A controller node's core mask sets how many connections each of its
     legs opens to the disk nodes. The disk nodes' cap must hold them.
     After a change of the mask, the node check's `transport caps` line
     must not read `FAIL`.
6. Start it: `sudo systemctl start dnv-tgt@<role>`. Check with the node
   check, `dnv-agent check dn` for each disk and `dnv-agent check cn`, that
   no line reads `FAIL`. Check with `dn inspect` or `cn inspect` that
   `data_plane` shows the new version and a new instance.
7. Wait until the machine serves again. On a disk node machine, wait until
   the status read lists no row of its pools, each leg back in its group
   and its copy done. On a controller node, wait until `dnvctl sp get`
   shows each of its cntlrs with `err_epoch` 0. Then enable again each
   cntlr step 2 disabled: `dnvctl --sp '<pool name>' cntlr set-enabled --id
   <cntlr id> --enabled=true`. It serves as a standby; the role stays where
   it moved.

Steps that can lose data: none writes over data; a stop takes the machine's
role down. A group may have no other healthy leg, or two legs on that
machine. A stop of a disk node machine then stops that group's pool. With
a second fault meanwhile, the copies of that group may all be on stopped
or failed disks. A pool may have no enabled standby with `err_epoch` 0,
such as a pool of one cntlr. A disable of its primary then moves no role:
the primary keeps it. But the cdc lists no cntlr of the pool, so a host
that follows the discovery log drops its last path. The device goes,
writes not yet flushed are lost, and a Kubernetes mount does not survive
it ([A Kubernetes mount that lost its last
path](#a-kubernetes-mount-that-lost-its-last-path)). If this happened,
enable the cntlr again at once. A cntlr left disabled is never replaced
and never made the primary.

When to stop: stop in any of these cases. No other cntlr becomes the
primary within a minute of step 2's disable. A `dnv_tgt` does not start,
or the unit leaves it failed. A node check line reads `FAIL`. An agent
logs that it refuses its data plane. A pool does not serve again within a
minute of the start. Then do not start the next machine; ask for help.

Tested: the smoke of the controller node role (`integtest/cn_smoke.sh`)
runs a planned handover in order. Its host is connected by hand and
follows no discovery log. A load on the volume never fails, and no sample
of the host shows every path down. The smoke also runs a takeover after
the primary's `dnv_tgt` is killed. Once the killed node's process is back,
its agent reports the restart and takes its standby request. The smoke of
the disk node role (`integtest/dn_smoke.sh`) kills `dnv_tgt` and starts it
again. The agents report the restart, the stores load, the exports admit
the stored host alone, and the host reads its data back. The end-to-end
suite's copy case kills a disk node machine's `dnv_tgt` and agents under a
host's writes and starts them again. It checks that its legs catch up and
no write is lost. Its react case kills a primary's controller node,
`dnv_tgt` and agent together, and checks the failover. Its copy case hands
a primary over by its disable in the middle of a clone's copy. The
conformance suite of `dnv_tgt`
(`integtest/tgtconform/run_lane.sh`) starts each build's process as its unit
starts it and holds its info and settings to what the agents check. A
planned stop of a `dnv_tgt` while its pools serve, a new program file put
in its place and the machine-by-machine order are not tested.

## While the control plane is down

Words: the control plane is etcd, the gateways, the workers and the cdcs,
as the [core glossary](core_glossary.md) says. A worker **stops itself**
when it cannot prove that it still holds its pools. It then stops driving
them, and its log shows the record `worker fenced`. This is not the fence
of a failover, which a disk node makes.

When: etcd, every gateway, every worker or every cdc is down, by a fault or
for an upgrade.

What dnv does alone: the data plane serves on. Each node's `dnv_tgt` keeps
serving what its agents built. A primary's mirrors keep their lease by
their own IO to the legs, with no call from the control plane. Hosts keep
their paths and their IO. What stops, and how long the workers wait, by
what is down, at the shipped settings:

- etcd down, or without its quorum: no `dnvctl` call works, reads
  included. A gateway waits for etcd up to 10 seconds and then fails the
  call with the error code ABORTED. `dnvctl`'s own `--timeout`, 10 seconds
  by default, can end it first. A write that failed so may have been made:
  read the state before you send it again. The calls of the CSI driver's
  controller plugin, the part of the driver that calls the gateway, fail
  the same way, and Kubernetes tries them again. Its node plugin, the part
  on each Kubernetes node, calls no gateway. A pod whose volume is already
  attached to its node, with the node on the list of the volume's
  subsystem, still mounts it while a cdc serves what it last read.
  Each worker stops itself about 30 seconds after its last write to etcd
  that went through. That is two vote intervals, the worker's
  `--vote-interval`, 10 seconds at the default, plus one more. It stops
  itself later when its writes hang, each up to 10 seconds. Its log shows
  `worker fenced` with the reason `heartbeat_stalled`. Once etcd is back,
  each worker joins again with no step from you. It drives its pools again
  one join grace later, the worker's `--vote-grace-time`, 60 seconds at the
  default. It can stop itself once more first. A cdc that runs keeps
  serving what it last read; a cdc started during the outage answers no
  host until it has read etcd once.
- Every gateway down: no `dnvctl` call works, and no call of the CSI
  driver's controller plugin: no volume is created, deleted, attached or
  detached. The node plugin calls no gateway, so a pod whose volume is
  already attached to its node still mounts it. The workers go on.
- Every worker down: nothing reacts. No failover, no cntlr replacement, no
  leg repair, no auto-grow, no end of a clone whose copy is whole, and no
  change reaches the nodes. A worker that starts again drives nothing for
  its join grace, 60 seconds, even when it is the only one. When one of
  several workers is down, the others take its pools about 45 seconds after
  its last write. That is twice the vote interval, plus the worker's
  `--vote-leave-grace-time`, 25 seconds at the default.
- Every cdc down: hosts keep their paths but learn of no change. A new
  host finds no path. After a failover, a host stays on the path that the
  failover withdrew. On a host that uses nvme-stas, the host keeps its
  paths, and its writes go on, with every cdc down. The kernel gives up
  the host's connections to the cdcs after about 620 seconds: their
  `ctrl_loss_tmo` of 600 seconds at the kernel's default and a reconnect
  delay. nvme-stas keeps the paths it made all the same. Once a cdc
  answers again, nvme-stas connects to it again at its next try, once a
  minute. An outage longer than the cdc suite runs is not tested. A node
  of dnv's Kubernetes driver keeps its paths while a cdc of its list cannot
  be reached.

Safe steps: bring the program back; nothing else is needed, except on a
host where nvme-stas dropped every path of a volume. There the volume's
device went. Once a cdc of the host's list that serves the volume's pool
answers, nvme-stas connects the paths again, under a new device. That can
take a minute or more. stafd is the part of nvme-stas that holds the
connections to the cdcs. It tries about once a minute to connect again a
cdc whose connection the kernel ended, as the source of nvme-stas 2.4.1
reads. A file system mounted on the old device must be unmounted and
mounted again on the new device, which replays its journal. The mount may
fail, or the kernel log may then report an error. Then unmount the file
system if it is mounted, and check it with its own check tool. Mount it
again once the check finds nothing more to repair. Do not let the check
tool throw the journal away, as `xfs_repair -L` does: that loses the
changes the journal holds. Send no write through `dnvctl` until the state
reads again, and read the state of each call that failed before you send
it again.

Steps that can lose data: no run shows a loss from the outage itself.
While no worker drives, a primary that dies is not failed over. Its
volumes have no IO until a worker drives again. A slice whose store fills
gets no auto-grow meanwhile. A write that needs a new cluster of space
then waits for the pool's gate hold on each try, and fails with Capacity
Exceeded ([A pool's space](#a-pools-space)).

When to stop: etcd does not come back: see [Restore etcd from a
backup](#restore-etcd-from-a-backup). A worker that logs `worker fenced`
again and again while etcd answers: see [etcd refuses writes: its store is
full](#etcd-refuses-writes-its-store-is-full). A host may have dropped its
paths during the outage. It may still find no path two minutes after a
cdc of its list that serves the volume's pool answers again. Then read
[Read what is wrong](#read-what-is-wrong). When that read lists nothing
wrong in the volume's pool, restart nvme-stas on that host ([Restart
nvme-stas](#restart-nvme-stas)). A file system whose check still finds
damage, whose check tool asks to throw its journal away, or that still
does not mount: ask for help.

Tested: the end-to-end suite's cutoff case (`integtest/e2e_test.sh`)
stops etcd under a host's write loop until the worker has stopped itself.
It then starts etcd again on its data. Not one write fails, the cdc serves
what it read meanwhile, and the stored state reads the same before and
after. The worker joins again and drives the pool. It runs at the suite's
shorter vote times, not the shipped ones. Its opt-in upgrade case stops
the control plane, restores etcd and keeps the workers and the cdc stopped
while a host writes, with no failed write. The cdc suite
(`integtest/cdc_test.sh`) kills every cdc for a few seconds under hosts
that keep their connections, and starts them again. Its outage case kills
every cdc under a host's writes for longer than the kernel's 600 seconds,
or as long as a run of the case alone asks. It checks that the host keeps
its path with no failed write. It checks that the kernel gives up the
connections to the cdcs, and that nvme-stas connects to the cdcs again
once they are back. An outage longer than a run asks is not tested. The
worker suite's three-member mode stops one etcd server at a time. The
times at the shipped settings are read from the code, not measured. No
suite runs the CSI driver while etcd or the gateways are down. That the
node plugin still mounts an attached volume then is read from the code.
The driver's Go tests, with a fake host, show that a node of the
Kubernetes driver keeps its paths while a cdc of its list cannot be
reached; no suite shows it. nvme-stas drops no path in the cdc suite's
outage case, so its connect after such a drop is not tested.

## Give hosts the cdc addresses

Words: a host's **discovery** is how it learns where its subsystems are.
It holds a connection to each cdc it lists. The cdc answers with the
addresses of the controller nodes that serve each subsystem whose list
names the host. A **range** is the part of the pools one cdc serves. Its
`--range` flag sets it, all of the pools by default. Two cdcs of one range
are **twins**, which serve the same pools. To **front** the gateways is to
put them behind one address that clients call.

When: a host is set up; a cdc moves, is added or is removed, or the pools
are split among cdcs in another way; or several gateways should serve one
client.

What dnv does alone: each cdc follows etcd by itself and tells each host
connected to it when its answer changes. A cdc never checks that every
range has one, and nothing says so when a range has none. A host whose
listed cdcs all answer and leave out a range drops its paths to that
range's pools. When every cdc of a range is stopped, hosts keep their
paths to its pools but learn of no change to them. [While the control
plane is down](#while-the-control-plane-is-down) says the same of every
cdc down: on a host that uses nvme-stas, the host keeps its paths. An
outage longer than the cdc suite runs, and an outage of one range's cdcs
alone, are not tested.
The gateways keep no state: any one of them answers any call.

Safe steps for the cdcs:

1. Run one cdc on each control-plane machine. Give each `--tr-addr <its
   own address>`, an IP address, and `--tr-svc-id`, 8009 by default. Leave
   out `--range`, so that each serves every pool and they are twins. Where
   `--range` splits the pools among cdcs, give each range two cdcs on
   different machines.
2. On each host, copy `deploy/modules-load.d/dnv-host.conf` into
   `/etc/modules-load.d/`. Then nvme-tcp, which a host needs to reach its
   volumes, loads at every boot. Load it now too:
   `sudo systemctl restart systemd-modules-load.service`. On each host that
   uses nvme-stas, list every cdc in `/etc/stas/stafd.conf`, section
   `[Controllers]`, one line for each:
   `controller = transport=tcp;traddr=<cdc address>;trsvcid=<port>`. Set
   `persistent-connections=true` and `zeroconf=disabled` as in [dnv on one
   machine](tutorial_all_in_one.md). The subsystems' lists name the host
   by its NQN. The host's NQN is the `nqn` of the `[Host]` section of
   `/etc/stas/sys.conf`, as the tutorial sets it. Where that names none, it
   is the content of `/etc/nvme/hostnqn`. On each host, a Kubernetes node
   included, switch off nvme-cli's own connect unit:
   `sudo systemctl mask nvmf-connect@.service nvmf-connect.target`. That
   unit connects every path a cdc's change notice announces. Its
   reconnects give up after 600 seconds, so a longer outage of every path
   ends the mount. The node plugin of the Kubernetes driver lifts that
   limit on the paths of its volumes, but the unit is still a second
   program that connects the node's paths.
3. Restart nvme-stas in its safe order ([Restart
   nvme-stas](#restart-nvme-stas)) so that it reads the list.
4. Check on the host: `stafctl adlp -d` shows each cdc's address with its
   `connected` field `True`, as step 4 of [Restart
   nvme-stas](#restart-nvme-stas) reads it.
5. A cdc may move, be removed or be about to serve a narrower `--range`.
   Keep it serving what it serves now until every host's list names
   another running cdc of each range it gives up. First start the cdc at
   its new address, or another cdc of each range it gives up, or check that
   a twin serves that range, as step 1 says. Then give every host its new
   list, which names such a cdc. On a host that uses nvme-stas, write the
   list as the nvme-stas part of step 2 says, and do steps 3 and 4. For the
   Kubernetes driver, do steps 1 to 4 of [Change the cdc addresses of the
   Kubernetes
   driver](#change-the-cdc-addresses-of-the-kubernetes-driver). Only then
   stop the old cdc, or restart it with its narrower `--range`. A host
   whose list names no other cdc of the range learns of no change once the
   old cdc stops. After a failover, it stays on the path that the failover
   withdrew, and it finds no path to a new subsystem. Once a cdc restarted
   with a narrower `--range` answers, such a host drops its paths to the
   pools of each range the cdc gave up (Steps that can lose data).
6. For the Kubernetes driver, the list is its config map. [Change the cdc
   addresses of the Kubernetes
   driver](#change-the-cdc-addresses-of-the-kubernetes-driver) gives its
   whole order. After the old cdc stops, its step 6 drops each node's
   connection to the old address.

Safe steps for the gateways:

1. Run several gateways on the same etcd, each with its own
   `--grpc-address`; they need nothing else to share the work.
2. `dnvctl` and the CSI driver's controller plugin each call one address:
   `dnvctl --gateway-address`, or `DNVCTL_GATEWAY_ADDRESS`, and the
   `gatewayAddress` of the driver's config map, `deploy/config.yaml`. To
   give them several gateways, put the gateways behind one address, such as
   a TCP load balancer that passes each connection to a gateway that
   answers. A call that fails while its gateway goes away can be sent again
   to another; read the state first, as a write that failed may have been
   made.
3. The gateway checks no caller: keep its port reachable only from the
   machines of the operators and of the controller plugin ([The
   networks](#the-networks)).

Steps that can lose data: stacd is the part of nvme-stas that connects the
host to the cntlrs. Two changes make stacd drop a host's paths to the
volumes of a range. One is a cdc restarted with a narrower `--range` while
no other cdc the host lists serves a range it gives up. Once that cdc
answers again, none of the cdcs the host lists names those paths. The
other is a host's new list that leaves out every cdc of a range whose
volumes the host uses. Once stacd starts on that host, none of the cdcs it
lists names those paths. stacd then drops them: the volumes' IO fails, and
a write not yet flushed is lost. [Restart nvme-stas](#restart-nvme-stas)
stops at its step 4, before stacd starts, when the records of a new list
are missing. A host that lists no cdc of a range gets no path to that
range's volumes. On a Kubernetes node the same two changes drop the
volumes' paths, as [Change the cdc addresses of the Kubernetes
driver](#change-the-cdc-addresses-of-the-kubernetes-driver) says.

When to stop: a host that lists every cdc still finds no path to a volume
whose subsystem lists it: read [Read what is wrong](#read-what-is-wrong).

Tested: the cdc suite, `integtest/cdc_test.sh`, runs four cdcs, two twins
of each half of the ranges. Its hosts list several cdcs through nvme-stas.
It kills one cdc, lets its twin serve alone, and restarts it. It kills
every cdc for a few seconds under hosts that keep their connections. It
kills every cdc under a host's writes for longer than the kernel's 600
seconds, or as long as a run of that case alone asks. The gateway suite,
`integtest/gateway_test.sh`, runs three gateways on one etcd and sends
calls to each in turn. The move, the removal or the narrower range of a
cdc of step 5, with its change of each host's list, is not tested. A
longer outage of every cdc of a range and a load balancer in front of the
gateways are not tested either. No suite loads the host's module file of
step 2.

## The logs

Words: each dnv program written in Go writes its **log** to stderr as
JSON, one record per line. These programs are the agents, the worker, the
gateway, the cdc, the CSI driver and `dnvctl`. Every record names its time,
its log level, its message and the trace id of the call it belongs to.
**`dnv_tgt`** is the SPDK program that holds a node's data plane, one for
each role of a machine. It writes SPDK's own lines of text instead, which
the journal of its unit keeps (`dnv-tgt@dn` or `dnv-tgt@cn`). SPDK marks an
error line with `*ERROR*`. The **log level** is the least serious kind of
record a Go program writes: `debug`, `info` or `warn`; `error` records are
always written. `info` is the default of every program but `dnvctl`. At
`info`, a program writes each change, each failure and each event, and
leaves out the reads it repeats. A check round that finds nothing to do
writes nothing, and neither do the reads behind it, of etcd and of the
node's `dnv_tgt`. An agent writes one record for each call to `dnv_tgt`
that changes something, at `info`, and one for each read call only at
`debug`, or when the read failed. Two repeated reads are written at `info`
all the same. One is the capacity read the CSI driver's controller plugin
makes for Kubernetes, once a minute per storage class. Both the plugin and
the gateway write its request and its reply. The reply names every disk
node and controller node of the cluster, about 100 bytes each. So at 1,000
nodes each poll writes about 100 KB to each of the two logs, about 140 MB a
day per storage class. The other is the controller plugin's wait in a
detach, the step that takes a Kubernetes node off a volume's list of
hosts. It also waits in an attach that puts a node on an empty list. Once a
second while the wait lasts, it reads the volume's pool and the report of
the pool's primary through the gateway. The plugin and the gateway write
each request and its reply, the gateway's read of the report from the
primary's cn agent among them. That cn agent writes each read of its
report, with the whole report, at `info` too. A wait lasts a second or two
in the common case, and longer while the primary does not answer or does
not end the old host's connection. At `debug` a program also writes each
read and each message of a check round. The records at `warn` and `error`
are the ones an operator must look at, with one exception:
`log level changed`. A signal writes it at `warn` so that every log level
shows it.

When: a log grows fast or a disk fills; a fault needs more detail than the
default log level writes; or you are about to reproduce a fault for a bug
report.

Confirm:

1. Look at the size of each log file, and at what fills it.
   `jq -R -r 'fromjson? | .level' <log file> | sort | uniq -c` counts the
   records of each log level.
   `jq -R -r 'fromjson? | .msg' <log file> | sort | uniq -c | sort -rn | head`
   counts the records of each message. `-R` with `fromjson?` skips a line
   that is not JSON. Such a line is the `nohup: ignoring input` line
   `nohup` puts first when started from a terminal, or the trace of a
   program that crashed. Without it, `jq` stops at that line. For a program
   under systemd, `journalctl -u <unit> -o cat` gives the same lines.
2. The log level a running program writes at is the `log_level` of its
   last `log level changed` record. With none, it is the log level it
   started with: its `--log-level` or the environment variable of safe
   step 1, or `info` when neither was given.

What dnv does alone: nothing. No program rotates, cuts or compresses its
log, and a log level a signal set stays until the next signal or until the
program ends.

Safe steps:

1. Start every Go program at `--log-level info`, the default, or set it
   with the environment variable of the program: `DNV_AGENT_LOG_LEVEL`,
   `DNV_WORKER_LOG_LEVEL`, `DNV_GATEWAY_LOG_LEVEL`, `DNV_CDC_LOG_LEVEL` or
   `DNV_CSI_LOG_LEVEL`. `dnvctl` writes `warn` by default; with
   `--log-level info` it also prints each call it makes to stderr.
   `dnv_tgt` takes no log level.
2. Keep the logs on a filesystem apart from the agents' local stores and
   from etcd's data. Rotate them yourself: logrotate with `copytruncate`,
   since a program keeps its log file open, or journald with a size cap.
3. For more detail, send SIGUSR1 to the program's main process:
   `kill -USR1 <pid>`. It writes a `log level changed` record at `warn`,
   and from then on writes `debug` records. `kill -USR2 <pid>` takes it
   back to the log level it started with, with one more such record. Under
   systemd, signal the main process alone:
   `kill -USR1 $(systemctl show -p MainPID --value <unit>)`. The unit is an
   agent's (`dnv-agent-cn`, or `dnv-agent-dn@<instance>` for each disk),
   `dnv-worker`, `dnv-gateway` or `dnv-cdc`. Never signal a `dnv-tgt@`
   unit (Steps that can stop the data path). In Kubernetes, the CSI driver
   runs in pods, the Kubernetes units of one or more containers. Its
   controller plugin runs in two copies, two pods. Its node plugin, the
   part that runs on each Kubernetes node, runs in one pod per node. Each
   pod is signalled on its own (`kubectl -n dnv-csi get pods -o wide` lists
   them and their nodes). Send the signal on the pod's node, as root, to
   the pid the container runtime reports for the pod's `dnv-csi` container.
   On k3s:
   `cid=$(k3s crictl ps -q --label io.kubernetes.pod.name=<pod> --label io.kubernetes.container.name=dnv-csi)`,
   then `kill -USR1 $(k3s crictl inspect --output go-template --template '{{.info.pid}}' $cid)`.
   A `kubectl exec <pod> -c dnv-csi -- kill -USR1 1` does not work for a
   controller copy: the container runtime's AppArmor profile refuses the
   signal under the copy's least rights. For a node pod, which runs
   privileged, that way has not been checked.
   `dnvctl`, `dnv-agent check` and `dnv-agent collect` take no signal; give
   `dnvctl` its `--log-level` instead.
4. Before you reproduce a fault for a bug report, send SIGUSR1 to the
   agent, reproduce the fault, then
   [gather the node's state](#gather-a-nodes-state-for-a-bug-report). The
   archive then holds the agent's reads of its `dnv_tgt`. Send SIGUSR2
   after.
5. Alert on the records at `warn` and `error` but `log level changed`, for
   example with
   `jq -R -c 'fromjson? | select((.level == "WARN" or .level == "ERROR") and .msg != "log level changed")'`.
   Alert also on the `*ERROR*` lines of each `dnv_tgt` journal.
   A failure a program clears alone is an `info` record, so it sets off no
   alert. An example is a path connect a controller node refuses before it
   has built the volume. A cdc a node plugin cannot reach or read is a
   `warn` record, as it holds until the cdc comes back or the list is
   fixed.

Steps that can stop the data path:

- A log on the filesystem of an agent's local store: once the log fills
  that filesystem, the agent cannot save a syncup and refuses it, a
  failover's among them. So a failover that needs that node waits until
  space is free. The worker logs each refusal as `syncup rejected` at
  `error`.
- SIGUSR1 or SIGUSR2 to `dnv_tgt`. It catches neither: the signal ends the
  process, and its unit starts it again a few seconds later as a new
  process that holds nothing. On a controller node, every pool whose
  primary runs there then fails over. On a disk node machine, every leg of
  every disk of the machine is out until the controller nodes add it back.
  A group whose every leg is on that machine stops until then. A `pkill`
  or a `killall` whose pattern also matches `dnv_tgt`, such as
  `pkill -USR1 dnv`, does the same. Signal a process by its pid.
- A signal to an agent's whole process group, or to every process of its
  systemd unit: `systemctl kill` does the latter by default. Such a signal
  also reaches a short command the agent runs at that moment, such as a
  `stat` of its disk. It ends the command, since the command does not
  catch it. The agent then sees a failed command, and its work waits for
  the next try.
- At `debug`, each agent writes several records per object on every check
  round, so a long time at `debug` fills a disk fast. Go back with SIGUSR2.

When to stop: the program writes no `log level changed` record after a
signal. Check that the signal went to the main process of the right
program, not to a shell or a wrapper, before you send another.

Tested: unit tests check the log level of the records every program shares.
These are the reads and the writes of files and of etcd, the messages of a
check round, and the records of an agent's calls to `dnv_tgt`. They check
the log level of the worker's skipped reactions, its stops (`worker fenced`)
and its late rounds. They check it for the CSI driver's calls and for its
records of a cdc it cannot reach. They check that every program but the
agent's node check and gather parses `--log-level` and refuses a word other
than the three. They check that SIGUSR1 and SIGUSR2 change the log level of
a running program. On the test machine, the end-to-end suite's smoke case
checks two facts by the log level of each record. An idle primary's cn agent
writes no record of its check rounds, of its reads of `dnv_tgt` or of its
commands at `info`. The worker writes no record of its check rounds or of
its etcd reads at `info`. The disk-node smoke test, a script that the
automated test pass runs on the test machine, sends SIGUSR1 and SIGUSR2 to a
dn agent. The Kubernetes suite sends SIGUSR1 and SIGUSR2 to the CSI
controller plugin from its node, as step 3 says. No suite sends a signal to
`dnv_tgt`. That SIGUSR1 ends it is read from SPDK's source, which catches
SIGINT, SIGTERM and SIGPIPE alone.

### Read the logs

Words: the **trace id** is as the [core glossary](core_glossary.md) says;
each record carries it as `trace_id`.

When to use: to follow one call through the programs it passed, or to find
why something did or did not happen.

What dnv does alone: nothing; reading changes nothing.

Safe steps:

1. Follow one call. A `dnvctl` call that fails prints `(trace_id <id>)` at
   the end of its message, and `dnvctl --trace-id <id>` gives a call an id
   of your choice. The gateway's records of that call, and those of each
   agent it called, carry the same id:
   `jq -R -c 'fromjson? | select(.trace_id == "<id>")' <log file>`. The
   work the worker does after a call runs under ids of its own.
2. Look for the records that say what dnv did or did not do. The worker
   writes `reaction applied` and `reaction skipped`, each with the reaction
   and its reason. It writes `worker fenced` when it stops driving its
   pools, and `membership committed` when the workers share the pools
   anew. It writes `syncup rejected` at `error` when an agent refused a
   syncup for its revision, for its term or because it could not save it.
   It writes that record at `info` for any other refusal. It writes
   `syncup leftover` for what a node still holds that it should not. It
   writes `invalid stored conf`, at `error`, for a pool it refuses to drive
   and why. It writes `clone latched` and `clone drain failed` for the end
   of a clone. It writes `grow done` for a slice whose store the primary
   reports grown, with the seconds the grow took.
   For a failover, it writes `sp demotion unsynced` when the old primary
   did not report its demotion within the wait. It writes
   `sp fence round ended` with the time the disk nodes took to fence the
   old primary and the count of sides that did not confirm. It writes
   `sp release phase moved` at each step of a planned handover. It writes
   `sp handover ended unanswered`, at `warn`, for a handover whose old
   primary stopped answering. An agent writes `agent started` once it has
   rebuilt its node. It writes `agent data plane seen` as it starts, with
   `restarted` true when its `dnv_tgt` is a new process since its last
   save. A controller node agent that finds a new process while it runs
   writes the same record. In that case, a disk node agent writes
   `agent data plane restarted`. An agent writes `sweep leftover` for what
   its removal left, and `tgt rpc` for each call to its `dnv_tgt`. On a
   controller node, it writes `cn host's controllers remain` for a host
   taken off a subsystem whose connection did not end within the watch.
   The worker writes an `agent started` record of its own when it sees a
   node's agent start, so look in the log of the program you mean.
3. Know what five kinds of record do not say:
   - Some calls read the state first and write after, such as a pool
     create, a volume delete or `dnvctl ns set-dev`. Such a call reads
     again when the state moved in between. After a fixed count of rounds,
     it gives up with the error code ABORTED and the message
     `candidate allocation did not settle in <N> rounds`. It names no node
     and no change: other calls kept changing what it read. Send it again.
   - An `etcd put` or `etcd delete` record inside a transaction is written
     when the write is prepared. That is before etcd takes or refuses the
     whole transaction, so the record does not say that the write was
     made. Read the state.
   - The worker's `syncup leftover` record names eight objects at most,
     then `[+<N> more]`; the agent's own `sweep leftover` record names them
     all.
   - The cdc's `host disconnected` record gives the reason `closed` both
     for a host that went away and for a write to a host that timed out.
   - An agent's call may get no answer, because its time ran out or its
     connection to `dnv_tgt` broke. Its `tgt rpc` record then does not say
     that the call changed nothing: `dnv_tgt` may have done it. The agent
     reads the object again before it acts on it.

Steps that can lose data: none.

When to stop: a record at `error` that none of the sections of this
document names: keep the log, gather the node's state ([Gather a node's
state for a bug report](#gather-a-nodes-state-for-a-bug-report)) and ask
for help.

Tested: not tested as a procedure. The suites read several of these
records to judge their runs. The end-to-end suite counts
`reaction applied`. It reads `worker fenced` with its reason, each agent's
`agent started` and its records of its calls to `dnv_tgt`. Its cutoff case
reads `sp fence round ended`. The worker suite reads
`sp demotion unsynced` and `sp fence round ended`. The five kinds of
record of step 3 are read from the code.

## Gather a node's state for a bug report

Words: the **gather** is `dnv-agent collect`, a run of the agent program
that writes one archive of a machine's state for a bug report. It reads the
versions of the kernel, the distribution and the agent. It reads the
machine's memory and its pool of 2 MiB hugepages, and the settings files of
each role's `dnv_tgt` and of the node preparation under `/etc/dnv`. It
reads the kernel log and a dump of each `dnv_tgt` of the machine. It reads
the end of the agent's log and of the journal of each `dnv_tgt`. It reads
the names, sizes and times of the files of the agent's local store. The
dump of a `dnv_tgt` is one JSON file per read. It holds the process's
identity, version and instance, the settings it runs with, its block
devices and their IO counters, and its stores and the volumes in them. It
holds its NVMe controllers, and its NVMe-oF subsystems with the
controllers and the listeners of each. It holds the ANA states of each
listener of a subsystem that reports them, which say which path a host
takes. A controller node's subsystems, those a pool shows to hosts, and
its transfer subsystems report them; a disk node's leg subsystems do not.
It also holds the objects of dnv's own modules: the mirrors, the gates,
the concats, the stripes and their views, and the adapters that give a
disk of 512-byte blocks blocks of 4 KiB. Each read has a time limit of its
own, and the archive's read list, `reads.txt`, says how each one ended.

When: a node or a pool on it behaves wrongly and you want to report it. Or
you want to keep the machine's state before you change anything, such as
before a restart of its `dnv_tgt`. A restart loses every object the dump
would show. An agent at the default log level leaves its reads of
`dnv_tgt` out of its log. To have them in the archive, send it SIGUSR1
before you reproduce the fault ([the logs](#the-logs)).

Safe steps:

1. On the machine, as root: `dnv-agent collect --journal-unit <unit>`.
   The unit is the agent's, `dnv-agent-cn` or `dnv-agent-dn@<instance>`.
   When the agent writes to a file, give
   `--log-file <the agent's log file>` instead. Add `--local-store` with
   the agent's own value when it is not the default, /var/lib/dnv. The cn
   agent's unit uses the default; a dn agent's unit uses
   /var/lib/dnv-dn-<instance>. Otherwise the archive lists the default
   folder, not the agent's local store. One run takes one agent's log and
   local store, and dumps every `dnv_tgt` of the machine. On a machine of
   several disks, run it once for each agent you report on, each with its
   own `--out`.
   `--tgt-socket` and `--tgt-unit` name the `dnv_tgt` processes to dump and
   their units, both roles' by default. A role the machine does not run
   answers nothing, which the read list notes. `--tgt-timeout` bounds each
   call to a `dnv_tgt`, 10 seconds when not given. A call that gets no
   answer ends the dump of that process, and every read after it is noted
   as skipped. So a process that does not answer costs one bound.
   `--deadline` bounds each read of a log or of a journal, 20 seconds when
   not given. `--etc-dir` names the settings directory, /etc/dnv when not
   given. `--out` is the archive's path; by default it is
   `dnv-collect-<host>-<time>.tar.gz` in the current directory. An `--out`
   that names a directory, or a link to one, is refused before anything is
   read. The archive takes the end of each log: the last 16 MiB of the
   agent's log file, or the last 100000 records of a unit, newest first. A
   log read that runs out of its time limit keeps what it read. It ends
   with the line `[cut at the bound: the read did not end by itself]`. For
   a unit, what it kept is the newest records. Keep an older part by hand
   if the trouble began earlier.
2. It prints `wrote <path>` and a warning that the archive names hosts,
   NQNs and addresses. In the archive, `reads.txt` lists each read with
   `done`, `failed` and its error, or `skipped` and the call the process
   did not answer. A read that failed or was skipped is a fact for the
   report: a `dnv_tgt` that answers no call is itself the fault to report.
3. Read the archive before you share it. It names the cluster's hosts,
   NQNs and addresses. It holds the kernel log, which on most distributions
   only root may read. The gather writes it so that only its owner can read
   it (mode 0600). It holds no contents of the agent's local store, only
   the store's file names, sizes and times.

What dnv does alone: nothing. The gather only reads. Every call it makes
to a `dnv_tgt` is a read, so it changes nothing in the data plane. It
writes only the archive. The reads are no snapshot: an object can change
between two of them.

Steps that can lose data: none.

When to stop: the gather exits with status 2. That means it could not run
or could not write the archive: it is not root, a time limit is not above
zero, its `--out` names a directory, or a flag is wrong. It says why on
stderr.

Tested: unit tests run on a machine made of the install kit's own settings
files, with a fake `dnv_tgt` of each role on its socket. They check that
the archive holds every part in order with the warning first, made 0600
before it reaches its path. They check that the agent's log is taken by
its end, and that a log read cut by its bound is marked. They check that
each `dnv_tgt` is dumped with every read and the reads of each subsystem.
They check that a call that gets no answer ends the dump of that process
within its bound while the gather goes on; an error answer is kept. They
check that a socket no process serves is read once, and that only reads
are sent. They check that the gather refuses to run when it is not root,
and refuses an `--out` that names a directory before it reads anything. No
suite runs the gather against a real `dnv_tgt`.

## A Kubernetes volume the node plugin will not format

Words: the **node plugin** is the part of dnv's Kubernetes driver that runs
on each Kubernetes node. A **pod** is the Kubernetes unit of one or more
containers. A **filesystem volume** is one the plugin formats and mounts
for a pod; a **raw block volume** is one a pod gets as a bare block device.
A **claim** is a pod's request for a volume. A **persistent volume** is
Kubernetes' record of the volume that serves a claim; its handle names the
dnv volume. A **workload** is the Kubernetes record that keeps pods
running, such as a Deployment or a StatefulSet. It makes a new pod at once
when one of its pods is deleted. A **Kubernetes namespace** is a named
group of Kubernetes records, such as claims and pods; it is not an NVMe
namespace. A persistent volume's **reclaim policy** says what deleting it
does to the volume under it: `Retain` keeps the volume. Before a pod can
use a volume, the kubelet, the Kubernetes program on each node, asks the
node plugin to make the volume ready there. The plugin connects the node
to the volume. For a filesystem volume, it also formats the volume when it
is new, and mounts it. The plugin formats a volume only when dnv's driver
made it for a filesystem. The persistent volume's record says so with the
attribute `may-format: "true"` under `spec.csi.volumeAttributes`. Even
then, the plugin formats it only when blkid finds nothing on it and its
first MiB, read straight from the device, is all zeros. A new volume reads
as zeros, since a volume reads zeros wherever nothing was written to it.

Symptom: a pod that uses a filesystem volume stays in `ContainerCreating`.
`kubectl -n <Kubernetes namespace> describe pod <pod>` shows events with
the plugin's refusal. This section covers the three refusals of the check
that the volume may be formatted:

1. **The read failed**: "reading the start of the device <device> ... the
   driver formats only a device whose start it has read".
2. **Data at the start**: "the device <device> of the volume holds data at
   byte N of its first M bytes and no filesystem or partition table blkid
   knows; the driver never formats over it", for a volume whose record
   carries the attribute.
3. **Not made by the driver**: "the device <device> of the volume carries
   no filesystem, and the volume's context has no may-format=true, which
   the driver writes only into a volume it made for a filesystem, so it
   does not format it". The persistent volume's record was written by
   hand.

The text tells the three apart. `<device>` is
`/dev/disk/by-id/nvme-uuid.<uuid>` on the node that runs the pod. A
refusal may name a partition table ("carries a ... partition table and no
filesystem"). It may name a filesystem other than the one the claim asks
for ("carries ..., not ...; the driver never reformats"). Either means that
the volume holds someone's content, which the plugin never formats over.
The plugin disconnects the node from the volume after each such try, as
after data at the start. Reach the volume and keep a copy as under "Data
at the start", steps 1 to 6, and ask for help.

What dnv does alone: the kubelet asks again and again, waiting longer each
time, up to about two minutes between tries. After a failed read the node
keeps its paths to the volume, and each try reads again, so the volume is
formatted and mounted once a read works. After data at the start, and
after a volume not made by the driver, the plugin disconnects the node
from the volume. It does so since Kubernetes never asks it to undo a
refused try. Every try connects, refuses and disconnects again: nothing
changes by itself.

### The read failed

Confirm, as root on the node: `nvme list-subsys` shows the volume's paths
and their state, and the kernel log (`dmesg`) shows any IO errors of the
device.

Safe steps: check that the volume's pool serves. `dnvctl sp get` lists the
pool's cntlrs; `dnvctl cntlr inspect --id <primary cntlr id>` shows the
primary's rows. The node reconnects its paths by itself; once a path
serves, the next try formats the volume.

When to stop: the read keeps failing while the pool's cntlrs serve, which
is a fault only the host sees ([A fault only a host
sees](#a-fault-only-a-host-sees)). Ask for help.

Tested: a unit test of the node plugin checks that a failed read formats
nothing and keeps the volume's paths, and that the next try formats the
volume once the read works. No suite case fails a read under a Kubernetes
volume.

### Data at the start

Between tries the node holds no path to the volume, so `<device>` does not
exist there. Do not run blkid, hexdump or dd on it on the node. blkid
answers a missing path as it answers an empty device. `dd of=` a missing
path makes a plain file and leaves the volume as it was. Reach the volume
through a pod that gets it as a raw block volume, as below. Two causes are
known:

1. **A first format cut off part way.** The plugin started `mkfs` on the
   new volume and the try ended before `mkfs` did: the kubelet's time for
   one try ran out, or the plugin restarted. The bytes `mkfs` had written
   are no filesystem blkid takes. Such a volume never held a pod's data.
   The plugin logs one `os command` record when a command ends
   ([the logs](#the-logs)). It logs it at the `info` log level for a
   command that writes, such as `mkfs`, or that fails. It logs it at
   `debug` only for a read that succeeds. For this cause, its log shows the
   device's `mkfs` ending with an error. Or the plugin restarted during the
   `mkfs`: `kubectl -n dnv-csi get pods` counts a restart of the node's
   plugin pod.
2. **The volume held data already.** Someone wrote to the volume before,
   through a raw block volume or by hand, under a record that carries the
   attribute. A record written by hand without it gets the refusal "Not
   made by the driver" instead, before any read past blkid's probe. That
   data is someone's.

Safe steps:

1. Stop the tries: scale the workload that owns the pod to zero. Delete
   the pod only when no workload owns it, since a workload makes a new pod
   with the same claim at once. Wait until `kubectl get volumeattachment`
   lists no attachment of the claim's persistent volume
   (`kubectl -n <Kubernetes namespace> get pvc <claim>` names it). A try
   still running would disconnect the node from the volume under the steps
   below.
2. Read the volume's handle:
   `kubectl get pv <pv> -o jsonpath='{.spec.csi.volumeHandle}'`.
3. Give the same volume to a pod as a raw block volume, through a second
   persistent volume over that handle. `Retain` is what keeps the second
   one's delete from deleting the dnv volume:

   ```
   kubectl apply -f - <<'EOF'
   apiVersion: v1
   kind: PersistentVolume
   metadata:
     name: inspect-<pv>
   spec:
     capacity:
       storage: 1Gi
     accessModes: [ReadWriteOnce]
     volumeMode: Block
     persistentVolumeReclaimPolicy: Retain
     storageClassName: ""
     csi:
       driver: csi.dnv.io
       volumeHandle: <the handle from step 2>
   ---
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: inspect-<pv>
     namespace: <the claim's Kubernetes namespace>
   spec:
     accessModes: [ReadWriteOnce]
     volumeMode: Block
     storageClassName: ""
     volumeName: inspect-<pv>
     resources:
       requests:
         storage: 1Gi
   ---
   apiVersion: v1
   kind: Pod
   metadata:
     name: inspect-<pv>
     namespace: <the claim's Kubernetes namespace>
   spec:
     containers:
       - name: inspect
         image: busybox:1.37.0
         command: ["sleep", "86400"]
         volumeDevices:
           - name: vol
             devicePath: /dev/vol
     volumes:
       - name: vol
         persistentVolumeClaim:
           claimName: inspect-<pv>
   EOF
   ```

   The plugin connects the node and gives the pod the device; it formats
   nothing for a raw block volume.
4. Look at the start:
   `kubectl exec -n <Kubernetes namespace> inspect-<pv> -- hexdump -C -n 1048576 /dev/vol | head -n 20`.
5. Keep a copy before you change anything:
   `kubectl exec -n <Kubernetes namespace> inspect-<pv> -- head -c 1048576 /dev/vol > <volume>.start`
   copies the first MiB to the machine you run kubectl on. To keep the
   whole volume, use `cat /dev/vol` in place of `head -c 1048576 /dev/vol`.
6. Delete the pod, then the claim, then the persistent volume of step 3.
   Each delete leaves the dnv volume as it is.
7. Start the workload again. If the start still holds data, the next try
   refuses it again.

Steps that can lose data: zeroing the start, between steps 5 and 6:
`kubectl exec -n <Kubernetes namespace> inspect-<pv> -- dd if=/dev/zero of=/dev/vol bs=1M count=1 conv=fsync`.
It erases what the first MiB holds; the try after step 7 then formats the
volume, which erases the rest of any filesystem on it. Do it only for a
volume that never held data, as after a first format cut off part way.
`wipefs -a` is no help here: it erases only what blkid knows, and blkid
knows nothing on this device. A `mkfs` by hand loses the data the same way
as the zeroing. Deleting the second persistent volume with any reclaim
policy but `Retain` deletes the dnv volume and all its data.

When to stop: you cannot tell who wrote the data. Keep the workload
stopped, keep the copy, and ask for help; do not zero the volume.

Tested: unit tests of the node plugin check that a failed read formats
nothing and keeps the volume's paths. They check that a byte that is not
zero in the first MiB formats nothing, and that an all-zero start is
formatted. They check that a volume smaller than a MiB is read whole. No
suite case fails a read under a Kubernetes volume or puts data at the
start of one. The steps of "Data at the start", the second persistent
volume over the same handle above all, have not been run. The Kubernetes
suite's volume case shows that
a new volume is formatted, xfs with the profile of the oldest kernel series
a node may run, and that a raw block volume reaches its pod.

### Not made by the driver

Confirm: `kubectl get pv <persistent volume> -o
jsonpath='{.spec.csi.volumeAttributes}'` shows no `may-format`. The
plugin formatted nothing and read no more of the device than blkid's
probe.

Safe steps:

1. Find out what the volume held. A volume used before as a raw block
   device, by a host or a pod, can hold data that blkid does not know,
   past its first MiB. If it may, do not format it: reach it and keep a
   copy as under "Data at the start", and ask for help.
2. A volume that holds nothing and whose record you wrote by hand:
   Kubernetes lets no one change the attributes of a record that exists,
   so write it again. Stop the workload that uses the claim, or delete
   its pod, and set the record's reclaim policy to `Retain`, which keeps
   the volume: `kubectl patch pv <persistent volume> -p
   '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'`. Delete the
   claim, then the record. Write the record again with `may-format:
   "true"` under `spec.csi.volumeAttributes`, beside the `nqn` and the
   `uuid` it held. Give it a `claimRef` that names the claim. Write the
   claim again with `volumeName` set to the record's name, so it binds to
   it. Start the workload again: its next try proves the volume blank and
   formats it.

Steps that can lose data: step 2 on a volume that holds data past its first
MiB. The plugin finds its first MiB all zeros and formats it, which erases
what the filesystem's maker writes over.

When to stop: the volume held data, or you cannot tell. Ask for help.

Tested: unit tests of the node plugin check that a volume with no mark is
refused before any read past blkid's probe. They check that one with the
mark and a blank device is formatted. A unit test of the controller plugin
checks that a create marks only a volume asked for as a filesystem. The
Kubernetes suite's volume case writes a raw block volume past its first
MiB alone, and keeps it by the reclaim policy `Retain`. It writes its
record again by hand as a filesystem volume with no mark, under a new
claim. It sees the node plugin refuse it in the pod's events, the pod
never running.

## Change the cdc addresses of the Kubernetes driver

Words: the **node plugin**, a **pod** and a **Kubernetes namespace** are as
in [A Kubernetes volume the node plugin will not format](#a-kubernetes-volume-the-node-plugin-will-not-format).
The **controller plugin** is the part of dnv's Kubernetes driver that calls
the gateway. It runs as two copies, two pods. It has two helper programs,
which watch Kubernetes for it, and each acts in one copy at a time ([A
Kubernetes machine is lost](#a-kubernetes-machine-is-lost)). To **attach**
a volume to a Kubernetes node, the controller plugin puts the node's host
NQN in the allowed hosts of the volume's subsystem. To **detach** it, it
empties that list, and the cdcs then list no path of the volume to any
host. The **config map** `dnv-csi-config`, in the Kubernetes namespace
`dnv-csi`, holds the cdc addresses both plugins start with. Its key
`cdcAddresses` is a list of `ip:port` joined by commas. A **range** is the
part of the pools one cdc serves, set by its `--range` flag. Two cdcs of
one range are **twins**, which serve the same pools.

When: a cdc moves to another address, a cdc is added or removed, or the
pools are split among cdcs in another way.

What dnv does alone: each node plugin follows the cdc addresses it read
from the config map when it started, and no other. A change of the config
map reaches a plugin only when the plugin starts again. A listed cdc may
not be reached, or its answer may not be read. Such a cdc keeps the node
plugin from dropping any path on its node, so a node keeps its paths while
a cdc is away. The plugin logs `csi follower sync error` naming that cdc
on each try. But every listed cdc may answer and none list a path of a
volume. That happens, for example, when the only listed cdc that served
the volume's pool runs with a range that leaves that pool out. The node
plugin then takes it as a detach and drops the volume's paths. A node
plugin that restarts leaves the paths and the mounts of its node in place.

Safe steps, in this order:

1. Start the new cdcs, each with its range, while the old cdcs still serve
   every pool they served. Do not yet stop an old cdc or restart it with a
   narrower range.
2. Write the new list. It holds the address of every cdc that still serves
   after step 5, the new cdcs and the old ones that stay, so that a cdc of
   the list serves each pool. Leave out each address that step 5 stops: a
   listed cdc that cannot be reached keeps the node plugin from dropping
   any path, a failed-over primary's path included. Edit the config map,
   `kubectl -n dnv-csi edit configmap dnv-csi-config`, or apply the edited
   `deploy/config.yaml`.
3. Start both plugins again:
   `kubectl -n dnv-csi rollout restart deployment/dnv-csi-controller daemonset/dnv-csi-node`,
   and wait for `kubectl -n dnv-csi rollout status daemonset/dnv-csi-node`.
4. Check each node plugin: `kubectl -n dnv-csi logs <node plugin pod> -c dnv-csi`
   shows `csi node starting` with the new list. On a node that holds a dnv
   volume, it shows `csi discovery connection opened` for each new
   address, and no `csi follower sync error` after it.
5. Only at this step stop an old cdc, or restart it with its narrower range.
6. On each node, drop the connection to an address the new list leaves out,
   since the node plugin leaves a connection to an address outside its list
   alone. As root on the node, `grep -H . /sys/class/nvme/nvme*/address`
   shows the address of each NVMe connection. Find the one at the old cdc
   address whose `subsysnqn` file in the same folder reads
   `nqn.2014-08.org.nvmexpress.discovery`. Run `nvme disconnect -d nvmeN`
   for it, with its folder's name. It carries no volume's IO.

Steps that can lose a mount: either of these changes. One is a cdc that a
node's list names, restarted with a narrower range while no other cdc of
that list serves the pools it gives up. That can happen before step 4 ends
on that node. The other is a list that leaves out the only cdcs of a range
that serves volumes on a node. Once the listed cdcs answer, none of them
lists a path for those volumes. The node plugin takes that as a detach. It
drops their paths, their mounts fail, and their pods must be stopped and
started again, as [A Kubernetes mount that lost its last
path](#a-kubernetes-mount-that-lost-its-last-path) says ([the scope
page](scope.md)). No data on the disks is lost, but a write a pod had not
yet flushed is. A listed cdc that is stopped, by contrast, only holds the
drops while it cannot be reached. Keep the order of the steps, and check
the new list against every range before step 3.

When to stop: after step 3 or step 5, a node logs
`csi follower sync error` naming a cdc of the list on every try: the
address is wrong or the cdc is down. Fix the list or the cdc before you go
on and before any volume fails over.

Tested: unit tests of the node plugin check that it follows its own list
alone, and not an address the controller plugin passes at attach. They
check that it reads its volumes back at a restart, and that it leaves a
connection to an address outside its list alone. The Kubernetes suite's
failover case changes the list in the config map and restarts the
controller plugin alone. Every attach then passes on a dead cdc address.
The case checks that the node, which follows its own list, drops its path
to the old primary. No suite case restarts the node plugins with a new
list or runs steps 1, 4, 5 and 6.

## A Kubernetes node plugin that does not start

Words: the **node plugin**, a **pod** and a **Kubernetes namespace** are as
in [A Kubernetes volume the node plugin will not format](#a-kubernetes-volume-the-node-plugin-will-not-format).
The words **attach** and **detach** are as in [Change the cdc addresses of
the Kubernetes driver](#change-the-cdc-addresses-of-the-kubernetes-driver).
Native NVMe **multipath** is the kernel's joining of a host's paths to one
volume into one device, which the setting `nvme_core.multipath` switches
on. The **NVMe
over Fabrics device**, `/dev/nvme-fabrics`, is the file through which every
NVMe-oF connection of the host is made. The kernel module nvme-fabrics
makes it, and the module nvme-tcp loads nvme-fabrics with it.

Symptom: `kubectl -n dnv-csi get pods -o wide` shows the node plugin pod of
a node in `CrashLoopBackOff`, or its `dnv-csi` container restarting. Pods
on that node that use a dnv volume stay in `ContainerCreating`; pods that
already run keep their volumes.

Confirm: `kubectl -n dnv-csi logs <pod> -c dnv-csi --previous` ends with the
plugin's refusal, which names each fact it read wrong and its fix:

1. "the node's identity file ...": the host NQN or host id file is missing,
   empty or holds no host NQN. The refusal names both fixes of step 1.
2. "native NVMe multipath is off" or "native NVMe multipath is not built
   into this kernel": without multipath, the loss of one path of a volume
   takes the device its mount uses.
3. "the NVMe over Fabrics device is not there": nvme-fabrics is not loaded.
4. "... cannot be read: ...": a read of the kernel's facts failed.
5. "the node holds connections of the driver's volumes made under another
   host NQN than ...": the identity files were changed on a node that holds
   dnv volumes, or someone connected a dnv volume by hand under another
   host NQN. The refusal names the files' host NQN and a few of the
   connections with the host NQN each was made under. A plugin that started
   under the new files would hear from the cdcs no path of those volumes and
   drop all their paths, so it does not start.

The plugin reads the host NQN file first, then the host id file, then the
kernel's facts, then the node's connections. It stops at the first
identity file it finds wrong. So a refusal of an identity file names that
file alone. Only once both files are right does a refusal name every fact
of the kernel it read wrong. The plugin reads the connections only once
the kernel's facts are right. The plugin does not ask for nvme-tcp itself:
the kernel loads it at the first connect.

The check compares the host NQN alone. A host id file changed while the
host NQN stays passes it. The plugin starts and drops nothing. But the
kernel refuses every new connection of the node while its old connections
carry the old host id. So no new path and no new volume can be made
([the scope page](scope.md)). Write back the host id its connections
carry, as step 1 says.

What dnv does alone: nothing; the worker reads no Kubernetes node.
Kubernetes starts the container again and again, waiting longer each time,
up to five minutes between tries.

Safe steps:

1. Fix what the refusal names, as root on the node.
   - The identity files, on a node with any NVMe-oF connection, a dnv
     volume's or another tool's, as `nvme list-subsys` shows: write back
     the host NQN and host id its connections carry. The kernel shows them
     for each connection.
     `cat /sys/class/nvme/nvme*/hostnqn 2>/dev/null | sort -u` prints one
     host NQN, to put in `/etc/nvme/hostnqn`.
     `cat /sys/class/nvme/nvme*/hostid 2>/dev/null | sort -u` prints one
     host id, to put in `/etc/nvme/hostid`. Stop if either prints more than
     one line.
   - The identity files, on a node with no NVMe-oF connection:
     `nvme gen-hostnqn > /etc/nvme/hostnqn` and
     `uuidgen > /etc/nvme/hostid`, only for a file the refusal names as
     missing, empty or holding no host NQN.
   - Multipath: add `nvme_core.multipath=Y` to the kernel's command line and
     reboot the node; a kernel built without native NVMe multipath must be
     replaced.
   - The fabrics device: `modprobe nvme-tcp`, and copy the release's
     `deploy/modules-load.d/dnv-host.conf`, which names nvme-tcp, into
     `/etc/modules-load.d/`, so that it loads at boot.
2. Delete the node plugin pod, `kubectl -n dnv-csi delete pod <pod>`, so
   that Kubernetes starts it at once rather than after its wait. Its log
   then shows `csi node serving`, or a refusal of another fact. For
   example, once the host NQN file is fixed, it may refuse the host id
   file: go back to step 1 for it.
3. To give a node that holds dnv volumes a new identity after all: write
   the old one back as step 1 says, and start the plugin. `kubectl drain`
   the node so that its pods move away. Check that `nvme list-subsys` shows
   no subsystem whose NQN starts with `nqn.2024-01.io.dnv.csi:` on it. Then
   write the new files and delete the plugin's pod. Once its log shows
   `csi node serving`, `kubectl uncordon` the node.

Before you deploy the driver, check every Kubernetes node, so that no node
plugin refuses its first start.
`cat /sys/module/nvme_core/parameters/multipath` prints `Y`.
`/sys/class/misc/nvme-fabrics` exists. nvme-tcp is named under
`/etc/modules-load.d`. Both identity files hold a value. The host NQN of
each connection of a dnv volume is the one `/etc/nvme/hostnqn` holds: this
prints that one line, or nothing:

```
for c in /sys/class/nvme/nvme*; do
  case $(cat "$c/subsysnqn" 2>/dev/null) in
  nqn.2024-01.io.dnv.csi:*) cat "$c/hostnqn" ;;
  esac
done | sort -u
```

A node plugin that refuses to start leaves the paths and the mounts of its
node in place. But it unmounts nothing. A pod on that node that stops
stays `Terminating` until the plugin starts. A `kubectl drain` of the
node, which moves its pods to other nodes, waits until then too.

Steps that can lose data: disconnecting a node's connections by hand under
running pods so that a plugin under new identity files starts. The host NQN
is the node's name to dnv: an attach lets that name alone into the volume's
subsystem, and the node's connections carry it. The node plugin refuses to
start over connections of its volumes made under another host NQN than its
files (confirm 5). A disconnect by hand takes those volumes' paths from
their mounts, which fail, and writes their pods had not flushed are lost.
Make new identity files only on a node with no NVMe connection of a dnv
volume, after a `kubectl drain` of the node has moved its pods away (safe
step 3).

When to stop: the log names none of these facts, the plugin still refuses
for a fact you fixed, or the node's connections carry more than one host
NQN. Ask for help.

Tested: unit tests of the node plugin check each refusal, the refusal of
connections under another host NQN with nothing dropped, and that the
plugin starts on a node where nvme-tcp is not loaded. The Kubernetes
suite checks native NVMe multipath on its node and writes the node's
identity files before the driver starts, and the plugin starts there. No
suite case starts the plugin on a node that lacks one of these.

## A Kubernetes machine is lost

Words: the **node plugin**, a **pod**, a **workload** and a **Kubernetes
namespace** are as in [A Kubernetes volume the node plugin will not
format](#a-kubernetes-volume-the-node-plugin-will-not-format). The
**controller plugin**, **attach** and **detach** are as in [Change the cdc
addresses of the Kubernetes driver](#change-the-cdc-addresses-of-the-kubernetes-driver).
A **node**, in Kubernetes' words, is a machine of the Kubernetes cluster, and
its **Node object** is Kubernetes' record of it. The controller plugin runs as
two **copies**, two pods on two machines where the cluster has two. Each of
its two helper programs, the provisioner and the attacher, acts in one copy
at a time: the copy that holds that program's **lease**. The lease is a
Kubernetes record that the copy renews every few seconds. The other copy
takes it once it runs out. The **cut** is what the primary cntlr of a
volume's pool does to a host that a detach took off the volume's list of
hosts. It removes the host from the volume's subsystem in its `dnv_tgt`,
which ends each connection of that host to the subsystem. Then it
watches, for up to two minutes, until none is left.

Symptom: `kubectl get nodes` shows a node `NotReady`, and the pods on it
show `Terminating` or `Unknown`.

Confirm: `kubectl get nodes`. `kubectl -n dnv-csi get pods -o wide` shows
where the controller plugin's copies run. `kubectl -n dnv-csi get lease`
shows which copy holds the two leases, `csi-dnv-io` and
`external-attacher-leader-csi-dnv-io`.

What dnv does alone:
- If the lost machine ran the copy that held one lease or both, the other copy
  takes them within about 20 seconds and goes on creating, deleting, attaching
  and detaching volumes. Kubernetes gives up on the lost machine's copy 30
  seconds after it marks the machine unreachable. It then starts a new copy
  on another machine. The new copy runs about 75 seconds after the loss
  when its images are there already, and later when that machine must pull
  them first.
- The pods of other workloads on the lost machine stay `Terminating` for as
  long as Kubernetes keeps the Node object. Their volumes stay attached to
  the lost machine for that long too. Kubernetes does not detach a volume
  while it cannot tell whether the machine still writes to it. Their
  workloads' new pods on other machines wait for those volumes.
- If the machine comes back, its kubelet stops the pods Kubernetes gave up
  on, and the volumes detach and move by themselves.
- A detach waits for the cut. An attach to another machine waits for the
  same cut before it lets that machine in. So dnv alone keeps a second
  machine off a volume until the primary has ended the first machine's
  connections to it. The exception is a connection that outlives the cut's
  two-minute watch (Steps that can lose data).

Safe steps, for a machine that does not come back. Check "When to stop"
below before step 1.
1. Make sure the machine cannot write to a volume any more: power it off, or
   cut it from the network that reaches the controller nodes. The cut of
   step 2 ends its connections on the primaries. This step is the second
   guard: it covers a connection that outlives the cut's watch (Steps that
   can lose data).
2. Mark it out of service:
   `kubectl taint nodes <node> node.kubernetes.io/out-of-service=nodeshutdown:NoExecute`.
   Kubernetes deletes its pods and detaches their volumes; the workloads'
   new pods attach them on other machines. Each detach takes the machine off
   the volume's list of hosts and then waits for the cut. The primary's cn
   agent takes the machine off the subsystem at its next converge, a second
   or two after the detach. Its report reads the subsystem's row
   `RES_STATUS_OK` once the machine's connections are gone. The primary may
   hold IO of the volume, as it does for up to the pool's hold time after a
   leg fails. The removal then waits until that IO has gone on or failed.
   Every other cntlr of the pool takes the machine off its own subsystem at
   its next converge as well. Once a detach call has failed, Kubernetes may
   already ask to attach the volume to another machine. That attach waits
   for the same cut, and it is this wait that keeps the other machine out.
   Kubernetes gives each call 15 seconds and then tries it again. The pause
   between tries grows from one second up to five minutes, so a volume
   moves up to one pause after its cut. A primary whose cn agent does not
   answer holds the detach and the attach until it answers or another
   cntlr becomes the primary. The worker fails such a primary over once the
   pool's `primary_unhealthy` has passed, 4 seconds at the default, where
   the pool has an enabled standby with no health epoch. A pool with no
   such standby, such as a pool of one cntlr, waits for the cntlr
   replacement. The replacement comes after the pool's `cntlr_unhealthy`,
   600 seconds at the default, and the volume waits with it. While the cut
   waits, `dnvctl cntlr inspect --id <primary cntlr id>` shows the
   subsystem's row `RES_STATUS_PENDING`, naming what it waits for. To serve
   a volume from another node meanwhile, first check that `dnvctl sp get`
   shows another cntlr of the pool with `primary` false, `disabled` false
   and `err_epoch` 0. If there is none, do not disable the primary. No
   other cntlr would become the primary, and the cdc would then list no
   cntlr of the pool. So every host that follows the discovery log would
   lose its paths. If there is one, disable the primary's cntlr with
   `dnvctl cntlr set-enabled --id <cntlr id> --enabled=false`. The worker
   hands the role to that cntlr without a threshold to wait out. The new
   primary took the machine off its own subsystem as a standby, so it
   serves without it. Enable the old cntlr again
   with `dnvctl cntlr set-enabled --id <cntlr id>` once its row for the
   volume's subsystem reads `RES_STATUS_OK` in
   `dnvctl cntlr inspect --id <cntlr id>`.
3. Once the machine is back and clean, or replaced, remove the mark:
   `kubectl taint nodes <node> node.kubernetes.io/out-of-service-`.

Steps that can lose data: the out-of-service mark, a forced delete of the
lost machine's pods (`kubectl delete pod --force --grace-period=0`), or a
delete of its Node object. Each can lose data while the machine still runs
and reaches a controller node, without step 1. The cut ends the machine's
connections in the common case. But a connection of the machine that does
not end within the cut's two-minute watch stays open. The primary then
reports the subsystem's row `RES_STATUS_OK` all the same. It logs
`cn host's controllers remain` with the subsystem and the host, and
watches that connection no more. So the detach and the attach to another
machine go on. The lost machine can then write through that connection
beside the machine the volume moves to ([the scope page](scope.md)). Only
the machine's own disconnect, or a restart of that controller node's
`dnv_tgt` once its primaries are handed over, ends such a connection.

When to stop: before step 1, the machine answers, by ssh or on its console,
while Kubernetes shows it `NotReady`. That is a fault of its network or of
its kubelet, not a lost machine. Fix that and do not mark it. A machine that
you cut from the network yourself in step 1 still answers on its console:
that is no reason to stop, and step 2 marks it. Stop too when a primary's
log shows `cn host's controllers remain` for the lost machine and step 1 is
not done: do step 1 first, then ask for help.

Tested: the Kubernetes suite runs on one Kubernetes machine. Its detach case
has a pod write a pattern. It stops the worker, so that no cn agent
converges and the primary cannot cut, and deletes the pod. Kubernetes
detaches the volume: the detach takes the node off the subsystem's list
and waits. For longer than two calls of the attacher, the attachment
stands and the primary's `dnv_tgt` still lets the node in. Meanwhile the
controller plugin logs a detach that ran out of time. Once the worker runs
again, the primary's cut ends the node's admission, and only then does the
attachment go; the claim's next pod reads the pattern back. Some steps are
not run, as each needs a second Kubernetes machine. One is the loss of the
machine of the copy that holds the leases, with the other copy taking both
and a new copy running elsewhere. The others are the out-of-service mark,
the attach to a second machine that waits for the same cut, and the late
writes of the old machine. A connection that outlives the cut's watch is
not tested.

## A one-cntlr Kubernetes volume after a cntlr replacement

Words: as in [A Kubernetes machine is lost](#a-kubernetes-machine-is-lost).
A **filesystem volume** and a **raw block volume** are as in [A Kubernetes
volume the node plugin will not
format](#a-kubernetes-volume-the-node-plugin-will-not-format). The
**node's mount** of a volume is as in [A Kubernetes mount that lost its
last path](#a-kubernetes-mount-that-lost-its-last-path).
A **controller id** is the number the target gives each connection of a
subsystem; one host's kernel refuses two connections of one subsystem with
the same number. Each cntlr of a pool gives its connections ids from a range
of its own, its **cntlid slot**. So the paths of one host to the pool's
cntlrs never share an id.

Symptom: a pod's IO to a volume of a storage class with one cntlr waits
with no end. This happens after the worker replaced the volume's cntlr.
That reaction follows the loss of the cntlr's controller node by the
pool's cntlr threshold, 600 seconds at the default.

Confirm:
- `dnvctl sp get` for the volume's pool lists one cntlr, on another
  controller node than before. The pool's name is the persistent volume's
  (`kubectl -n <Kubernetes namespace> get pvc <claim>` names it).
- On the node of the pod, as root, `nvme list-subsys` shows the volume's
  subsystem with one path, to the old controller node's address, in the
  state `connecting`. `dmesg` shows "Duplicate cntlid" for the subsystem.
- The node plugin's log, `kubectl -n dnv-csi logs <node plugin pod> -c dnv-csi`,
  shows `csi follower sync error` for the connect to the new controller
  node's address on each try.

What dnv does alone: nothing ends it. The new cntlr takes the old one's
cntlid slot. Its new subsystem gives the node's connect the first id of
that range. The old path, the node's first connection to the old cntlr,
can hold that id. The node plugin keeps the old path until a path to the
new cntlr shows the volume. The kernel refuses the connect to the new
cntlr while the old path holds the id.

Safe steps:
1. On the node, as root, find the old path:
   `grep -l <subsystem NQN> /sys/class/nvme/nvme*/subsysnqn`, and among those
   folders the one whose `address` file names the old controller node.
2. Drop it: `nvme disconnect -d nvmeN`, with that folder's name.
3. Within a minute the node plugin connects the new cntlr: `nvme
   list-subsys` shows the new path `live`.
4. The pod's mount does not follow the new device. For a filesystem
   volume, deleting the pod is not enough. Its workload's new pod can start
   on the same node while the node's mount of the volume, the old one,
   stands. The new pod would then get that old mount. Stop the volume's
   pods and start them again once the
   node holds nothing of the volume, with steps 2, 4 and 5 of [A Kubernetes
   mount that lost its last
   path](#a-kubernetes-mount-that-lost-its-last-path). For a raw block
   volume, delete the pod: its workload makes a new one, whose start takes
   the new device.

Steps that can lose data: step 2 fails the IO that waits on the old path,
so writes the pod had not yet flushed to the volume are lost.

When to stop: the pool lists more than one cntlr, or the kernel log shows no
"Duplicate cntlid": that is another fault. Ask for help.

Tested: not tested. The suites give every volume two cntlrs, where the
failover's new primary serves while the old path goes.

## Restart nvme-stas

Words: **nvme-stas** is the host program that [dnv on one
machine](tutorial_all_in_one.md) uses to follow the cdc. It has two
daemons. **stafd** holds a connection to each cdc of its configuration and
reads the cdc's answer, the **discovery log**. The discovery log lists the
address of each cntlr of each subsystem the host may use. **stacd**
connects the host to the cntlrs the discovery logs list. With that
tutorial's setting `disconnect-scope=only-stas-connections` in
`/etc/stas/stacd.conf`, it also disconnects a connection it made once no
log lists it. `stafctl` and `stacctl` are the commands of the two daemons.
A host's **path** to a subsystem is one of its connections to one cntlr of
the pool; the kernel joins the paths to one volume into one device.

When: stafd must start again on a host that holds paths to dnv volumes, for
example after a change of `/etc/stas/stafd.conf`, such as a new cdc
address. Or stacd alone must start again.

What dnv does alone: nothing. dnv runs no program on such a host and does
not see what nvme-stas does. stacd reads a stafd it cannot reach as an
empty discovery log. The next time it compares its connections with the
logs, it then disconnects every path it made. It does so at its start, at a
reload, and at a pass that a removed controller, a device audit or one of
its timers starts. The source of nvme-stas 2.3.1 reads so; the suites run
nvme-stas 2.4.1. A stop of stacd keeps the paths it made. A stop of stafd
keeps its connections to the cdcs under the tutorial's setting
`persistent-connections=true` in `/etc/stas/stafd.conf`. A hand check with
nvme-stas 2.4.1 showed both. While stacd is stopped, nothing on the host
follows the discovery log. A failover meanwhile leaves the host on the old
primary's path, where its IO waits until it has a path to the new primary
([A host that keeps a withdrawn
path](#a-host-that-keeps-a-withdrawn-path)). The host also gets no path to
a new cntlr.

Safe steps, as root on the host:

1. Note what the host uses. `stafctl adlp -d` lists the records stafd
   holds at that moment, read as step 4 says. `nvme list-subsys` lists
   each subsystem with its paths, their addresses and their states.
2. Stop stacd: `systemctl stop stacd`. Keep the time until step 5 short, for
   the reason What dnv does alone gives.
3. Restart stafd: `systemctl restart stafd`. To restart stacd alone, leave
   this step out.
4. Wait until stafd holds its connection to every cdc again.
   `stafctl adlp -d` prints one entry for each cdc address of stafd's
   configuration. In each entry, the `discovery-controller` part names the
   address, as `traddr` and `trsvcid`, and its `connected` field must read
   `True`. The `log-pages` part lists the records the cdc gave this host.
   It holds the cdc's record of itself. For each subsystem the host may
   use, it holds the subsystem's NQN, `subnqn`, with the address of each
   of its cntlrs that the cdc lists. Read it again until every cdc address
   reads connected and the records name every subsystem that they named at
   step 1. stacd keeps a path while some cdc lists the path's subsystem at
   the path's address, and drops it once none does. A cdc address may
   still not read connected after a minute. Then go on to step 5 only when
   the records of the connected cdcs together list each path of step 1:
   its subsystem's `subnqn` with its `traddr` and `trsvcid`. They may leave
   out a path whose cntlr the cdc does not list, by step 1 of Confirm of
   [A host that keeps a withdrawn
   path](#a-host-that-keeps-a-withdrawn-path). Such a cntlr is one that
   `dnvctl sp get` does not show, or shows with `disabled` true, or with
   `primary` false and `err_epoch` set. stacd then drops that path, as it
   should. If they leave out any other path, stop (When to stop). After
   step 6, repair the cdc whose address does not read connected, or its
   address in stafd's configuration. A change of that configuration needs
   this procedure again. Then read `stafctl adlp -d` again until that
   address reads `connected` `True`. If it still does not a minute after
   the repair, do this procedure again. No run shows that a stafd started
   while a cdc did not answer connects to that cdc once it answers.
5. Start stacd: `systemctl start stacd`.
6. Check that `nvme list-subsys` still shows the paths of step 1, `live`,
   save a path to a cntlr that the cdcs do not list.

Steps that can lose data: these things can make stacd disconnect every
path it made. One is a restart or a stop of stafd while stacd runs.
Another is a start of stacd while stafd is down or before step 4 shows its
records; `systemctl restart stafd stacd` can do that on a host that holds
paths. The last is a reload of stacd while stafd is away. A cdc address
may not read connected while the connected cdcs leave out a path of step 1
whose cntlr the cdc still lists. A start of stacd then makes stacd drop
that path; step 4 forbids it. When a connected cdc serves old records,
that path can be the one to a new primary after a failover. The host is
then left on the fenced old primary alone. Its IO waits there until the
host has a path to the new primary again. Once a subsystem has no path
left, its device goes: IO to it fails, and writes not yet flushed to it
are lost. A later connect makes a new device, which a mount of the old one
does not follow: unmount it and mount the new device. Also, while stafd
runs, never disconnect by hand a connection that stafd made to a cdc. Such
a connection is one whose `subsysnqn` file reads
`nqn.2014-08.org.nvmexpress.discovery`. The host then hears of none of
that cdc's changes until stafd connects it again. The source of nvme-stas
2.4.1 reads that stafd tries again at its next retry, most often a minute
later; no run shows that it does. The cdc suite never touches these
connections while stafd runs, for this reason.

When to stop: at step 4, in either of these cases. After a minute, the
records of all the connected cdcs together still leave out a subsystem
that they named at step 1 and whose paths the host must keep. Or, while a
cdc address does not read connected, they leave out a path of step 1 whose
cntlr the cdc still lists. Do not start stacd then: it would drop the
paths that only the missing records name. A connected cdc that leaves out
such a path may serve old records ([A host that keeps a withdrawn
path](#a-host-that-keeps-a-withdrawn-path), step 3 of Confirm). Fix stafd's
configuration, the network to the cdc, or the cdc first, and keep the time
short, as What dnv does alone says. Ask for help if you cannot.

Tested: not tested. No suite restarts stafd while stacd is stopped, or
starts stacd after such a restart. The suites start both daemons together
before the host holds any path, and stop them after. The read of step 4 is
the one the cdc suite, `integtest/cdc_test.sh`, makes in its manyhosts case
on nvme-stas 2.4.1. There each cdc address must read connected and carry
its records. That a stop of stacd or of stafd keeps their connections rests
on a hand check; no suite checks it. The same suite's ha case kills every
cdc for a few seconds while nvme-stas runs on the hosts, and starts the
cdcs again. stafd, which held a connection to each of them, connects to
each again. The hosts keep the device of every subsystem they use
throughout. Not tested: the start of stacd at step 4 while a cdc address
does not read connected, and the later connect of a stafd that was started
while a cdc did not answer.

## A host that keeps a withdrawn path

Words: **nvme-stas**, **stafd**, **stacd**, the **discovery log** and a
**path** are as in [Restart nvme-stas](#restart-nvme-stas), and a **range**
and **twins** as in [Change the cdc addresses of the Kubernetes
driver](#change-the-cdc-addresses-of-the-kubernetes-driver). The cdc lists a
cntlr of a subsystem while the cntlr is enabled and is either the primary
or has no health epoch. A **withdrawn path** is a host's path to a cntlr
that the cdc does not list. Such a cntlr is disabled, deleted or replaced.
Or it is not the primary while its health epoch is set, such as an old
primary after a failover, until that health epoch clears. A host that
follows the discovery log drops a withdrawn path by itself. nvme-stas
drops it once no cdc it reads lists the cntlr. The node plugin of dnv's
Kubernetes driver drops it only while every cdc of its list answers. It
then drops it once it also holds a path to a listed cntlr that shows the
volume, or once no cdc lists a cntlr of the volume.

Symptom: a host holds a withdrawn path, and one of these follows:

- After a failover, on a host whose only path to the volume is the
  withdrawn one, the IO to the volume waits with no end and no error. The
  old primary answers each IO with a path error once it has given up the
  role. The host's kernel keeps the IO queued while it holds no other path
  it can use. A host that also holds a path to the new primary sends its
  IO there and keeps the withdrawn path beside it, inaccessible.
- After a cntlr replacement, the host gets no path to the new cntlr, and
  `dmesg` shows "Duplicate cntlid" for the subsystem. A **controller id** is
  the number the target gives each connection of a subsystem. One host's
  kernel takes no two connections of one subsystem with the same number.
  The new cntlr takes the old one's range of controller ids. It gives the
  host's connect the number that the old path holds.

The causes:

1. **A path nothing manages**: one connected by hand with `nvme connect`,
   or a controller named in stacd's own configuration, the `[Controllers]`
   part of `/etc/stas/stacd.conf`, rather than learned from the cdc.
   Nothing ever drops it.
2. **A stale cdc**: a cdc that cannot reach etcd serves the records it last
   read. So does a cdc whose stream of changes from etcd stopped while
   etcd still answers. That cdc serves them until its next full read of
   etcd, at most 300 seconds later. After that it serves the right records
   again by itself. nvme-stas keeps a path while any cdc it reads lists it,
   so one stale twin is enough.
3. **stacd is stopped**: nothing drops a path until it runs again ([Restart
   nvme-stas](#restart-nvme-stas)).

Confirm:

1. `dnvctl sp get` lists the pool's cntlrs under `cntlr_list`, each with its
   address as `nvme_tr_conf.tr_addr` and `nvme_tr_conf.tr_svc_id`. The cdc
   lists those whose `disabled` is false and whose `primary` is true or
   whose `err_epoch` is 0.
2. As root on the host, `grep -H . /sys/class/nvme/nvme*/address` shows the
   address of each connection. The `subsysnqn` file in the same folder
   names its subsystem. `nvme list-subsys` shows the state of each path. A
   path of the subsystem whose address is not that of a cntlr the cdc lists,
   by step 1, is withdrawn.
3. What the cdcs tell the host: on an nvme-stas host, `stafctl adlp -d`
   lists the records stafd read from each cdc ([Restart
   nvme-stas](#restart-nvme-stas), step 4). A cdc whose records still name
   the address of a cntlr that the cdc should not list, by step 1, is stale.
   On a host with no follower of the discovery log, the path is one of
   cause 1.

What dnv does alone: a takeover takes the old primary out of the cdc's
records in the same write that moves the role. A planned handover's
disable takes it out before the role moves. The cdc tells its hosts at
once. What the old primary does with the IO that still reaches it depends
on the kind of failover ([Read a failover](#read-a-failover)):

- In a takeover, of a primary that is unhealthy or that the worker cannot
  reach, the worker first gives the old primary its demotion. It waits up
  to three seconds for the old primary to report it applied. The three
  seconds are the time a host that follows the discovery log needs to drop
  the path. An old primary that takes the demotion sets its namespaces ANA
  inaccessible and answers every IO with a path error. So a host that also
  holds a path to the new primary sends its IO there once that path
  serves. Then the disk nodes fence the old primary: each takes it off
  every leg of the pool that the disk node holds and ends its connections
  there. Within one lease of its last leg IO, 4 seconds at the default,
  the old primary's mirrors stop. Its gates then answer every IO with a
  path error, whether its agent took the demotion or not.
- In a planned handover, of a healthy primary that an operator disabled,
  the old primary keeps its path optimized. It holds the IO that reaches it
  while the new primary is built. Once the new primary serves, the old one
  turns its path inaccessible and fails the IO it held with a path error.
  So the hosts send it again on the new primary's path. A host that
  follows the discovery log has dropped the old path by then, and its IO
  waited for the new primary's path meanwhile.

A stale cdc that reaches etcd again catches up by itself and tells its
hosts of the change, and nvme-stas then drops the path. Nothing drops a
path nothing manages.

Safe steps, as root on the host:

1. For a path nothing manages, on a pool whose cntlr was failed over or
   disabled: first connect the host to the primary, if it holds no path to
   it:
   `nvme connect -t tcp -a <tr_addr> -s <tr_svc_id> -n <subsystem NQN> --hostnqn <host NQN> --hostid <host id>`.
   Use the primary's address from step 1 of Confirm. Use the host NQN and
   host id that the host's other connections carry, which
   `/sys/class/nvme/nvme*/hostnqn` and `/sys/class/nvme/nvme*/hostid` show.
   Wait until `nvme list-subsys` shows that path `live`: the IO the host
   held goes on through it. Then drop the withdrawn path by its folder's
   name from step 2 of Confirm: `nvme disconnect -d nvmeN`. With a live
   path left, the device stays.
2. For a path nothing manages whose cntlr was replaced: the new cntlr's path
   cannot join while the old path holds its controller id. So drop the old
   path first, `nvme disconnect -d nvmeN`, and then connect the new cntlr
   as in step 1. If the old path is the host's only path to the subsystem,
   this drop can lose data (Steps that can lose data).
3. For a controller named in `/etc/stas/stacd.conf`: take it out of that
   file, restart stacd as [Restart nvme-stas](#restart-nvme-stas) says, and
   drop the path as in step 1 if it stays.
4. For a stale cdc: if its machine cannot reach etcd, repair that link, and
   the cdc catches up by itself. If it reaches etcd and still serves the old
   records, restart it with the same flags: when it starts, it reads etcd
   whole before it accepts a host. Never restart a cdc that cannot reach
   etcd: it then accepts no host until it can, and logs
   `cdc waiting for first scan` once a minute. Do not stop the stale cdc to
   be rid of its records. In the cdc suite's ha and outage cases, hosts
   that run nvme-stas keep the device of every subsystem they use while
   every cdc is down. They keep it for a few seconds and for 900 seconds,
   so a stop does not make nvme-stas drop a path at once. How long
   nvme-stas keeps the records of a cdc it cannot reach past that is not
   known. And a node of dnv's Kubernetes driver drops no path at all while
   a cdc of its list cannot be reached.
5. For a stopped stacd: finish [Restart nvme-stas](#restart-nvme-stas).
6. On a node of dnv's Kubernetes driver, drop no path by hand that a cdc
   still lists: the node plugin connects every path a cdc lists. A pool of
   one cntlr after a cntlr replacement has steps of its own: [A one-cntlr
   Kubernetes volume after a cntlr
   replacement](#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement).

Steps that can lose data: `nvme disconnect -n <subsystem NQN>` drops every
path of the subsystem, the live ones too: never use it to drop one path. A
drop of the host's only path to a subsystem, as step 2 can be, fails the
IO that waits on it. The device goes, writes not yet flushed to it are
lost, and a mount of the old device must be unmounted and mounted again on
the new one. A path dropped by hand while a stale cdc still lists it may be
connected again by stacd; whether it is, is not known.

When to stop: the path you would drop is the primary's, since `dnvctl sp get`
shows its address on the cntlr whose `primary` is true. That path is not
withdrawn: see [A fault only a host sees](#a-fault-only-a-host-sees). Stop
too when the cdcs still disagree after step 4 while each reaches etcd.
Stop also when a node of the Kubernetes driver keeps a withdrawn path while
it holds a `live` path to the primary and every cdc of its list answers.
Ask for help.

Tested: the end-to-end suite's cutoff case hands a Linux host to nvme-stas
against the run's cdc. It runs a write loop with fsync on it and stops the
primary's cn agent. The failover takes the old primary out of the records,
and nvme-stas drops the host's path to it. The disk nodes fence the old
primary at the new term, and the host's writes run again on the new
primary, with no write failed. The old primary then tears its devices
down, keeps a standby's shape, and the cdc lists it again. While etcd is
stopped, nothing moves and no write fails. The same case then stops the
primary's cn agent again, with a write in flight from a second host. That
host is an SPDK initiator the suite drives, connected to the old primary
alone on a subsystem of the case's own. The write neither completes nor
fails while the old primary is deposed. It completes once that host has a
path to the new primary, and its blocks verify. The cdc suite's stas case
checks that nvme-stas drops a connection whose record goes. It checks that
nvme-stas keeps the device when a record moves to a new address, the new
address first. Its ha case, with nvme-stas 2.4.1 on the hosts, kills one
cdc and starts it again. The cdc reads etcd and then serves the same
records as its twin. The case then kills every cdc for a few seconds and
starts them again. It checks at each of its reads meanwhile that the hosts
keep the device of every subsystem they use. The Kubernetes suite's
failover case checks that a node drops its path to the old primary after a
failover. Not tested: a path nothing manages on a Linux host, and the
connect before the drop of step 1 there; and a drop by device of one path
among several. Also not tested: the lost cntlr's path of step 2, and a
stale cdc during a failover and its recovery. The same goes for the
restart at step 4 of a cdc that serves old records, a controller named in
stacd's configuration, and the start of a stopped stacd at step 5.

## A Kubernetes mount that lost its last path

Words: the **node plugin**, a **pod**, a **filesystem volume**, a **raw
block volume**, a **claim**, a **persistent volume**, a **workload**, a
**Kubernetes namespace** and the **kubelet** are as in [A Kubernetes volume
the node plugin will not
format](#a-kubernetes-volume-the-node-plugin-will-not-format). The words
**attach** and **detach** are as in [Change the cdc addresses of the
Kubernetes driver](#change-the-cdc-addresses-of-the-kubernetes-driver), and
a **path** as in [Restart nvme-stas](#restart-nvme-stas). The node plugin
mounts a filesystem volume once on each node that uses it, in a folder of
the kubelet. It gives each pod of that node that uses the volume this one
mount: it is the **node's mount** of the volume. When the last pod of the
volume on a node is gone, the kubelet asks the node plugin to **let go** of
the volume there. The plugin unmounts the node's mount. Once nothing holds
the volume's device, it drops every path of the volume.

Symptom: a pod's IO to its volume fails or waits with no end, in one of two
ways:

1. **The mount waits.** No cntlr of the volume serves the node, and the IO
   waits with no error, since the node plugin's connects never give up. On
   the node, `nvme list-subsys` shows each path of the volume's subsystem in
   a state other than `live`, such as `connecting`. A pod whose IO waits
   like this does not stop when it is deleted.
2. **The mount is dead.** The volume's last path on the node ended once:
   by someone's `nvme disconnect`, or by the node plugin. The node plugin
   drops every path of the volume once every cdc of its list answers and
   none lists a cntlr of the volume. The volume's device went with it, and
   the node's mount kept that device. A later connect made a new device,
   which the mount does not follow: the pod's IO fails while
   `nvme list-subsys` on the node shows a `live` path of the subsystem.

Confirm:

1. Find the volume. `kubectl -n <Kubernetes namespace> get pvc <claim>`
   names its persistent volume, and the `Used By` line of
   `kubectl -n <Kubernetes namespace> describe pvc <claim>` names the pods
   that use the claim.
   `kubectl get pv <pv> -o jsonpath='{.spec.csi.volumeHandle}'` prints the
   volume's id: the cluster's name, a slash and the name of the volume's
   storage pool, which `--cluster` and `--sp` take below. The subsystem's
   NQN is
   `kubectl get pv <pv> -o jsonpath='{.spec.csi.volumeAttributes.nqn}'`.
   The volume's device on a node is `/dev/disk/by-id/nvme-uuid.<uuid>`,
   with `<uuid>` read the same way from `{.spec.csi.volumeAttributes.uuid}`.
2. `dnvctl sp get` for that pool. For the mount that waits, every cntlr
   shows `err_epoch` set, and `dnvctl cluster get-status` shows a `health`
   line for each. For the dead mount, a cntlr is primary with `err_epoch` 0.
   A pool of one cntlr may be on another controller node than before, with
   "Duplicate cntlid" for the subsystem in the node's `dmesg`. That is the
   case of [A one-cntlr Kubernetes volume after a cntlr
   replacement](#a-one-cntlr-kubernetes-volume-after-a-cntlr-replacement):
   follow it first.
3. On the node of the pod, as root, `nvme list-subsys` shows the
   subsystem's paths and their states, as the symptom says.

What dnv does alone:

- The node plugin's connects never give up: while a path of the volume is
  left, the kernel holds the IO and reconnects onto the same device. So the
  mount that waits goes on by itself, with no loss, once a cntlr of the
  volume serves again. The worker makes an enabled standby with no health
  epoch the primary once the primary has been unhealthy for the pool's
  `primary_unhealthy`, 4 seconds at the default. It replaces a cntlr that
  has been unhealthy for the pool's `cntlr_unhealthy`, 600 seconds at the
  default. A pool of one cntlr whose controller node's `dnv_tgt` restarted
  gets a new term on the same cntlr, which builds its devices again.
- Nothing reports a dead mount, and nothing ends it: the node plugin tells
  Kubernetes nothing of a volume's health.
- While a volume is in use on a node, the node plugin runs a pass, in which
  it matches the node's paths to what the cdcs list. It runs one at each
  change notice of an NVMe connection of the node. It also runs one every
  30 seconds, its `--sync-period`, which `deploy/node.yaml` does not set.
  Each pass connects the node to every cntlr the cdcs list for the volume
  that it holds no path to. After a connect that failed, it tries again
  one second later, then at waits that double up to 30 seconds. So once
  the last path is gone, the next pass after a listed cntlr answers makes a
  new device.
- When a pod of a filesystem volume starts on a node where the node's mount
  of the volume stands, the node plugin takes that mount as it is. It does
  not check the device under it. So a pod that starts there while a dead
  mount stands gets the dead mount. A raw block volume has no node's mount.
  Each pod's start takes the device that `/dev/disk/by-id/nvme-uuid.<uuid>`
  names at that moment, so a new pod gets the new device.
- Kubernetes detaches the volume from a node only once the node plugin has
  let go of it there; this order is Kubernetes' own, and no dnv test checks
  it. The detach waits until the pool's primary reports, and an attach to a
  node waits the same way, as [A Kubernetes machine is
  lost](#a-kubernetes-machine-is-lost) says. So while no cntlr serves, the
  volume stays attached, and no pod can start with it on any node.
- When the last pod of a mount that waits is gone, the unmount waits too:
  it must first write what the pods had not flushed. The node plugin keeps
  every path of the volume until nothing holds the volume's device: while
  something holds it, the kernel refuses to open it for exclusive use. The
  plugin keeps them however often the kubelet asks it again to let go: it
  answers each such request with an error. So the writes reach the volume
  once a cntlr serves again.
  Anything else on the node that holds the device does the same. One
  example is a copy of the node's mount that another container keeps.
  Another is a device that the node's own tools built over a raw block
  volume, such as an LVM volume or a software RAID array made of what a pod
  wrote there. The volume then stays attached to the node until that
  holder goes ([the scope
  page](scope.md); [A Kubernetes volume held on a
  node](#a-kubernetes-volume-held-on-a-node)).

Safe steps, for a filesystem volume:

1. If a cntlr of the volume can serve again, bring it back: start its
   controller node, or repair the network to it. The mount that waits then
   goes on by itself: once its IO goes on, stop here. Steps 2 to 5 are for
   the dead mount. Do them for a mount that waits only when its pods must
   stop before a cntlr can serve again: step 3 then loses the writes they
   had not flushed, which waiting keeps.
2. Stop the volume's pods. Find the workload of each pod of step 1 of
   Confirm:
   `kubectl -n <Kubernetes namespace> get pod <pod> -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}'`
   prints its owner, such as `StatefulSet/<name>`, and `/` alone for a pod
   with no owner. A pod of a Deployment prints `ReplicaSet/<name>`: a
   ReplicaSet is the record through which a Deployment keeps its pods. The
   same read of `replicaset <name>` in place of `pod <pod>` then prints
   `Deployment/<name>`, or `/` alone for a ReplicaSet with no owner, which
   is then itself the workload. Note the workload's pod count:
   `kubectl -n <Kubernetes namespace> get <kind>/<name> -o jsonpath='{.spec.replicas}'`,
   where `<kind>` is `deployment`, `statefulset` or `replicaset`. Then
   scale the workload to zero:
   `kubectl -n <Kubernetes namespace> scale <kind>/<name> --replicas=0`.
   A StatefulSet's scale to zero stops all of its pods, each with a claim of
   its own, so their IO stops too until step 5. Delete the pod only when the
   read prints `/` alone: a workload makes a new pod with the same claim at
   once, which can start on the same node and get the old mount. For any
   other owner, this step has no command: stop that owner by its own means,
   or ask for help. Examples are a DaemonSet, which keeps one pod on each
   node, and a Job, which runs a pod until its work ends.
3. If a pod of the volume does not stop, because its IO waits: on its node,
   as root, run `nvme disconnect -n <subsystem NQN>`. This fails the IO that
   waits, and the pod stops. Until a cntlr serves again, the node plugin's
   connects to the volume fail.
4. Wait until the node holds nothing of the volume.
   `kubectl get volumeattachment` lists no attachment of the persistent
   volume to the node. As root on the node, `nvme list-subsys` shows no
   path of the subsystem. While no cntlr serves, the attachment stays, as
   What dnv does alone says: do step 1 meanwhile.
5. Scale the workload back to its count:
   `kubectl -n <Kubernetes namespace> scale <kind>/<name> --replicas=<count>`,
   or make the pod again. Its start connects the node again and mounts the
   volume's new device.

Safe steps, for a raw block volume: for the mount that waits, do step 1,
and the pod goes on by itself. Otherwise delete the pod, and if it does not
stop because its IO waits, do step 3. Its workload's new pod takes the
device that the volume's link names at its start, so it starts once a cntlr
serves and a path of the volume is `live` again.

Steps that can lose data: step 3 fails every write that waits on the volume
on that node, so writes the pod had not flushed are lost. A pod stopped while
its IO fails, as for a dead mount, loses what it had not flushed as well.
What was written and flushed stays on the pool.

When to stop: `dnvctl sp get` shows a primary with `err_epoch` 0 while the
node's paths to it are not `live`: that is [A fault only a host
sees](#a-fault-only-a-host-sees). Stop too when step 4 does not end once a
cntlr serves, or when the new pod's IO still fails. Ask for help.

Tested: in part. The Kubernetes suite's unstage case cuts a node off from
every controller node. It has a pod write data that can then be in the
node's page cache alone, and deletes the pod. It checks that the node
keeps its paths while the unmount waits. It checks that the writes reach
the volume once the node is no longer cut off. This shows the mount that
waits, and the node plugin's wait before it lets go. It also keeps a copy
of the node's mounts in another process while a pod goes, and checks that
the node keeps the volume's paths until that copy goes. No suite case
makes a dead mount, ends a pod's waiting IO with `nvme disconnect -n` or
starts a pod over a new device. The Kubernetes suite's failover, restart
and detach cases keep a path, or detach, by design. A unit test of the
node plugin checks that a second request to make
a filesystem volume ready, over a mount that stands, mounts nothing again.
The CSI tutorial, which the tutorial suite runs, deletes a pod and waits
until the node shows no path of the volume, the reading of step 4.

## A Kubernetes volume held on a node

Words: a **mount namespace** is a set of mounts of its own that a process
can have, as every container has. A copy of the node's mounts taken into
one keeps them there after the node unmounts them. A device **built
over** a volume is one the node's own tools made of it, such as an LVM
volume or a software RAID array.

Symptom: a pod that uses a claim does not start on another node, and
`kubectl -n <Kubernetes namespace> describe pod <pod>` shows that the
volume is still attached elsewhere. On the node it was on, the node plugin
refuses each request of the kubelet to let go of it.
`kubectl -n dnv-csi logs <node plugin pod> -c dnv-csi` shows: "volume
<id>: its device <device> is still held, by a mount in some mount
namespace, an unmount that still writes, or a device built over it, so its
paths stay". The node plugin keeps the volume's paths until nothing holds
its device, and it can end neither of the two holders below.

Confirm, as root on that node: the device is
`/dev/disk/by-id/nvme-uuid.<uuid>`, with the uuid of `kubectl get pv <persistent
volume> -o jsonpath='{.spec.csi.volumeAttributes.uuid}'`. Its kernel
numbers are `lsblk -dno MAJ:MIN /dev/disk/by-id/nvme-uuid.<uuid>`, as
`259:3`. When no cntlr of the volume serves, the holder is the unmount
that still writes. It ends once a cntlr serves again ([A Kubernetes mount
that lost its last path](#a-kubernetes-mount-that-lost-its-last-path)). So
check first that the volume's pool serves, with `dnvctl sp get`.

What dnv does alone: the node plugin keeps the volume's paths and answers
each request to let go with that refusal. The kubelet asks again and
again. Nothing in dnv or in Kubernetes ends the holder.

Safe steps, as root on that node:

1. A device built over the volume: `lsblk /dev/disk/by-id/nvme-uuid.<uuid>`
   shows it under the device. `ls /sys/class/block/<nvme device
   name>/holders/` names it, as `dm-0`, whose `dm/name` file gives its
   name. Find who uses it before you end it: a mounted LVM volume or a
   software RAID array in use belongs to someone. Once nothing uses it, end
   it with the tool that built it: `vgchange -an <volume group>` for LVM,
   `mdadm --stop /dev/<array device>` for a software RAID array, `dmsetup
   remove <name>` for a device-mapper device made by hand.
2. A copy of the mount in another mount namespace: `grep -l ' <MAJ:MIN> '
   /proc/[0-9]*/mountinfo` lists the processes whose mount namespace holds
   a mount of the device. `ps -o pid,comm -p <pid>` names each.
   `findmnt -N <pid> -rno TARGET -S <MAJ:MIN>` shows where it is mounted
   there. A container's process belongs to a pod or a service: stop that
   pod or service. Or, once you know that nothing in it uses the volume,
   unmount it there: `nsenter -t <pid> -m -p umount <target>`. This enters
   the container's processes as well as its mounts, as a container's own
   `/proc` holds its processes alone.
3. The kubelet asks again by itself; once nothing holds the device, the
   node plugin lets go of the volume, and the pod starts on its new node.

Steps that can lose data: ending a device built over the volume, or
unmounting a copy of its mount, while a program still writes through it.
The program's writes not yet flushed are lost, and it sees IO errors.

When to stop: a holder you cannot tell the owner of, or one that still
writes to the volume. Ask for help; do not end a device or a mount that
another program still uses.

Tested: a hand check ran each command of the steps against a holder of
its kind over a loop device in place of the volume's device. One holder
was a copy of a mount in a mount namespace of its own, also in one with a
process namespace of its own, as a container has. `grep` and `findmnt -N`
found it, and `nsenter ... umount` ended it. The other was a device-mapper
device built over the loop device, which `lsblk` and the `holders` folder
named and `dmsetup remove` ended. An exclusive open of the device read it
busy before each end and free after. The Kubernetes suite's unstage case
makes the first kind under the node plugin itself and sees its refusal and
its end. No suite builds a device over a raw block volume under
Kubernetes.

## A fault only a host sees

Words: a **path** is as in [Restart nvme-stas](#restart-nvme-stas), and the
**status read** as in [Read what is wrong](#read-what-is-wrong). The
**check interval** is the time between two of the worker's check rounds of
a cntlr, 2 seconds at the default. The worker also passes over each pool
once every check interval, which is when it decides a failover. A **fault
only a host sees** keeps hosts from a pool's primary while the worker still
reaches the primary's agent. For example, the network between the hosts
and the primary's controller node is cut, and the network between that
node and the control plane is not.

Symptom: the IO of hosts to the volumes of one pool stops or waits, while
dnv sees nothing wrong.

Confirm:

1. `dnvctl cluster get-status` lists no line for the pool, and
   `dnvctl sp get` shows the cntlr whose `primary` is true with `err_epoch` 0.
   `dnvctl sp get` lists the cntlrs under `cntlr_list` in the order of the
   ids in `sp_conf.cntlr_id_list`, so the primary's id stands at the same
   place in that list. `dnvctl cntlr inspect --id <primary cntlr id>` shows
   no row of the primary that reads `RES_STATUS_ERROR`.
2. As root on a host, `nvme list-subsys` shows the volume's subsystem with
   its paths. The path to the primary's address, its `nvme_tr_conf` in
   `dnvctl sp get`, is not `live`, for example `connecting`, while the path
   to a standby is `live`.

What dnv does alone: nothing, for as long as the fault lasts. The worker
judges the agents' answers and never reads a host, so the primary stays the
primary, and the cdc keeps listing it. A host's IO waits while the host
holds a path to a standby, since no path it can use is optimized. On a
node of dnv's Kubernetes driver, it waits with no end.

Once the operator disables the primary, the worker moves the role at its
next pass over the pool, with no event threshold to wait out. It chooses
among the other cntlrs that are enabled and have no health epoch. It takes
the one that reaches the most legs, the smallest id between equals. It
passes over one whose agent refuses its syncups, one its node does not
know, and one whose node left an old stack of it behind. While another can
take the role, it also passes over one that reaches no leg of some group
and one on a controller node with a health epoch. When it finds no
candidate, its `reaction skipped` record names the cntlrs it passed over.
It does not ask whether the hosts reach that cntlr.
Since the primary is healthy, the role moves by a **planned handover**
([Read a failover](#read-a-failover)):

1. The worker waits until the primary reports that it serves its term. A
   primary that does not report it within five check intervals is taken
   over instead, as a failed primary is, with none of the hold below.
2. The old primary keeps its path optimized and holds the IO that reaches
   it, for up to 20 seconds, while it stops its devices in order.
3. The disk nodes fence the old primary off every leg of the pool, and the
   new primary connects the legs and builds its devices. Once the disk
   nodes have confirmed the fence of every leg, the new primary serves. It
   serves at once, with no wait for the lease, when the old primary stopped
   its mirrors in order within the worker's 15-second wait for its release.
   After a slower release it waits the lease and the margin first ([Read a
   failover](#read-a-failover)). Until it reports its devices built and its
   term served, `dnvctl sp get` shows it with `settling` true.
4. The old primary turns its path inaccessible and fails the IO it held with
   a path error, so the hosts send that IO again on the new primary's path.

A disabled primary keeps serving until its role moves. But the gateway
takes a disabled cntlr out of the cdc's records in the same write that
disables it, so the cdc lists it to no host. A disabled cntlr is never
made the primary and is never replaced. The status read lists a disabled
primary until its role moves, and never says that a cntlr which is not the
primary is disabled.

Safe steps:

1. Find the cntlrs the worker can make the primary: those that
   `dnvctl sp get` shows with `primary` false, `disabled` false and
   `err_epoch` 0. Each entry of `cntlr_list` has its id at the same place in
   `sp_conf.cntlr_id_list`. The worker takes the one that reaches the most
   legs, the smallest id between equals. `dnvctl cntlr inspect` lists the
   legs a standby does not reach, under `unreached_leg_id_list`. So the
   hosts must reach that cntlr: on each host that holds a path to it,
   `nvme list-subsys` must show that path `live`. Disable first each of
   these cntlrs whose path is not `live`, with the command of step 2 and its
   own id. It is not the primary, so no failover follows, and the worker
   then passes it over. If none is left whose path is `live`, do not
   disable the primary (Steps that can lose data): enable again each cntlr
   you disabled here, and repair the network instead.
2. Disable the primary:
   `dnvctl cntlr set-enabled --id <primary cntlr id> --enabled=false`.
3. Wait until `dnvctl sp get` shows another cntlr as primary with `settling`
   false. If no other cntlr becomes primary within a few check intervals,
   enable the old cntlr again at once, with the command of step 6. It is
   still the primary, and while it is disabled the cdc lists it to no host.
   If another cntlr became primary but still shows `settling` true a minute
   later, as when its agent refuses the syncup that makes it primary, the
   hosts' IO waits on its path. In that case, do not enable the old cntlr
   while the hosts cannot reach it. The worker can give it the role back.
   It does so at once if the new primary is disabled. Otherwise it does so
   once the new primary's health epoch is as old as the longer of the
   pool's `primary_unhealthy` and `cntlr_unhealthy`, 600 seconds at the
   defaults. The cdc then stops listing the new primary, so a host that
   follows the discovery log drops its last path (Steps that can lose
   data). Step 1 may have left another cntlr that `dnvctl sp get` shows
   with `primary` false, `disabled` false and `err_epoch` 0. Then disable
   the new primary too, with the command of step 2 and its id. The worker
   then gives the role to such a cntlr, whose path the hosts reach. If none
   is left, repair the network first, as step 5 says, check that the hosts
   reach the old cntlr, as step 6 says, and enable it. Then wait until
   `dnvctl sp get` shows it with `err_epoch` 0. Wait also until, on each
   host that uses the pool, `nvme list-subsys` shows the path to it `live`,
   as step 1 says. Only then disable the new primary. Ask for help in each
   of these cases: a standby whose agent refuses its syncups can take the
   role and then serve nothing.
4. Check the hosts: `nvme list-subsys` shows the path to the new primary
   `live`, and their IO goes on. A host that runs nvme-stas, and a node of
   dnv's Kubernetes driver, drop the old primary's path by themselves; a path
   connected by hand stays ([A host that keeps a withdrawn
   path](#a-host-that-keeps-a-withdrawn-path)).
5. Repair the network between the hosts and the old primary's controller
   node, and the controller nodes of the cntlrs step 1 disabled.
6. For the old cntlr, and for each cntlr step 1 disabled, check that the
   hosts reach its controller node again. `nvme list-subsys` cannot show
   this: the cdc does not list a disabled cntlr, so a host that follows the
   discovery log has dropped its path to it. Instead, on each host that
   uses the pool, `timeout 3 bash -c '</dev/tcp/<tr_addr>/<tr_svc_id>' && echo open`
   must print `open`. Use the cntlr's `nvme_tr_conf.tr_addr` and
   `nvme_tr_conf.tr_svc_id` from `dnvctl sp get`. A disabled cntlr that is
   not the primary still exports its subsystems there, as a standby does.
   Every host must print it: the fault can cut some hosts and not others,
   so a host that was never cut tells nothing of the rest. Then enable the
   cntlr: `dnvctl cntlr set-enabled --id <cntlr id>`. It comes back as a
   standby, and the cdc lists it again once its `err_epoch` is 0. While it
   stays disabled it is no standby: in a pool of two cntlrs, no cntlr can
   take over from the new primary. Do not enable it while the hosts cannot
   reach it: an enabled cntlr is a candidate for the next failover, and a
   failover to it brings the fault back. Leave a new primary that step 3
   disabled as it is, and ask for help about it.
7. Check that `dnvctl sp get` shows each cntlr you disabled in steps 1 and
   2 with `disabled` false. Nothing else reminds you of it: the status read
   never says that a cntlr which is not the primary is disabled.

Steps that can lose data: a disable on a pool with no enabled standby whose
`err_epoch` is 0, such as a pool of one cntlr. No failover follows: the
primary keeps the role and serves the hosts that keep a path to it. But
the cdc lists no cntlr of the pool, so a host that follows the discovery
log drops its last path. The device goes, writes not yet flushed are lost,
and a Kubernetes mount does not survive it ([A Kubernetes mount that lost
its last path](#a-kubernetes-mount-that-lost-its-last-path)). The worker's
log then shows `reaction skipped` with the reason `no candidate` at each
pass. If this happened, enable the cntlr again at once. The same loss
follows an enable of the old cntlr while the hosts cannot reach it, once
another cntlr has taken the role, as step 3 says. The worker can give the
role back to it, and the cdc then stops listing the new primary.

When to stop: `dnvctl sp get` shows the primary with `err_epoch` set, or
`dnvctl cluster get-status` lists lines for the pool: dnv sees a fault, and
[Read what is wrong](#read-what-is-wrong) leads on. Stop too when the hosts
reach no cntlr of the pool, a fault of the whole host network, or when step
3 or step 4 does not end as it says. Ask for help.

Tested: the worker suite, `integtest/worker_test.sh`, reaction case, runs
on fake agents. A disable of a primary with no health epoch that serves
its term, and no other change, hands the role to the enabled standby
within one pass. No failover is counted and no threshold is waited out,
and the old primary gets its hold and then its flip. The suite writes that
disable straight to etcd, not through the gateway. The same case checks
that a disabled standby is not replaced. Unit tests of the worker check
that a disabled cntlr is never made the primary. They check that a
disabled primary that has not reported its term served is waited for and
then taken over, and that one with a health epoch is taken over at once.
On the test machine, the controller-node smoke test, a script that the
automated test pass runs, hands a primary over under a verified load. No
write fails, and no sample of the host shows every path inaccessible. The
end-to-end suite's copy case hands the primary of a pool over in the
middle of a clone's copy, and the copy goes on. Its ops case disables a
third cntlr it has just made and sees the cdc stop listing it. Each cycle
of its soak case, a long run, disables a standby and enables it again with
no reaction of the worker. Not tested: the fault itself, a host cut off
from a primary that the worker reaches. Also not tested: a host that
follows the discovery log, nvme-stas or the node plugin, through these
steps; a failover past a disabled standby in any suite; and the check of
step 6.
