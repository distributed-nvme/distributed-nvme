# dataplane.md — the Go side of `dnv_tgt`

This document owns the contract between dnv's Go programs and `dnv_tgt`,
the SPDK process that serves a node's data plane: the process model, the
unit, start-up configs and node preparation that run it, its two builds
and the one the release ships, the client package `tgt` with its
connections, timeouts, error classes and records, the checks an agent
makes of the process it connects to, the app's probe of a bdev, the names
of the SPDK objects dnv makes in it, the failover timers, and the tests
that hold the Go side to the process: the fake `dnv_tgt`, the conformance
suite, the lane harness and the data plane's lab, the agents' suite on the
full stack. What runs inside `dnv_tgt`, the blobstore fork
and the five dnv bdev modules, belongs to `dataplane/`, a folder under its
own rules (`dataplane/README.md`); this document points into it and
restates none of it. It leans on `architecture.md` for the system, the ids
and the etcd records, on `dnagent.md` and `cnagent.md` for what each agent
role builds in `dnv_tgt` and when, on `log.md` for the records, and on
`layout.md` for the packages and their dependency rules.

## Scope and placement

| piece | path | role |
|---|---|---|
| the client | `agent/tgt/` | package `tgt`: the JSON-RPC client of `dnv_tgt`, its timeouts and error classes, the records of its calls, and a typed method for every RPC the agents call, with SPDK's and the modules' exact JSON names; it imports `common` and the standard library only |
| the fake | `integtest/tgtfake/` | package `tgtfake`: a fake `dnv_tgt` for the Go unit tests (The fake dnv_tgt) |
| the conformance suite | `integtest/tgtconform/` | the driver, its scripts, `run_lane.sh` and its restart helper `restart_lane.sh` (Conformance suite) |
| the lane harness | `integtest/lanelib.sh` | what a Go-driven suite needs to run `dnv_tgt` on the lane (The lane harness) |
| the data plane's lab | `dataplane/lab/` | the agents on the full stack, driven by a scripted worker, and the consistency campaign (DP27) |
| the unit | `deploy/systemd/dnv-tgt@.service` | one `dnv_tgt` per role of a machine (DP6) |
| the start-up configs and settings | `deploy/dnv/dnv-tgt-dn.json`, `deploy/dnv/dnv-tgt-cn.json`, `deploy/dnv/dnv-tgt-dn.env`, `deploy/dnv/dnv-tgt-cn.env` | the settings of each role's process (DP6, DP7) |
| the node preparation | `deploy/systemd/dnv-node-prep.service`, `deploy/dnv/dnv-node-prep.sh`, `deploy/dnv/node.env` | hugepages and the drives' driver, before either process starts (DP8) |
| the node check and the gather | `agent/nodecheck/` | the read-back of a node's preparation, settings and process, and the dumps of its processes for a bug report (`dnagent.md` CM5, CM6) |
| the release's check | `scripts/check_release_tgt.sh` | the release's refusal of a `dnv_tgt` that is not the product build it ships (DP9) |
| the program | `dataplane/` | `dnv_tgt`, the fork, the modules, their tests and the data plane's own lane suites |

Where to read inside `dataplane/`: `dataplane/README.md` for the folder,
its rules, its builds and its suites; `dataplane/mirror/design/DESIGN.md`
for `dnv_mirror`, and `dataplane/mirror/design/CONTRACTS.md` for what the
mirror asks of the agents and the process around it (the fence, the
initiator's settings, the lease); `dataplane/gate/design/DESIGN.md`,
`dataplane/concat/design/DESIGN.md`, `dataplane/stripe/design/DESIGN.md`
and `dataplane/blk4k/design/DESIGN.md` for the other four modules;
`dataplane/blobstore/README.md` for the fork's changes to SPDK's lvol
stack and its lvol RPCs; `dataplane/app/dnv_tgt/dnv_tgt_info.c` for
`dnv_tgt_get_info` and `dataplane/app/dnv_tgt/dnv_tgt_probe.c` for
`dnv_tgt_probe_bdev`; `dataplane/lab/README.md` for the lab's cases and
what each shows; `dataplane/docs/DECISIONS.md` for the data plane's
decisions with their reasons; and `dataplane/open_questions.md` for what is
still open.

## Process model

DP1. **One `dnv_tgt` per machine and role.** A disk node machine runs one
DN-role `dnv_tgt`, which serves every disk of the machine; a controller
node machine runs one CN-role `dnv_tgt`. A machine with both roles runs
both, two processes, because zero-on-allocate is a setting of the whole
process and the two roles want it opposite (DP7). The machine's DN agents,
one per disk, share the DN-role process, and its one CN agent the CN-role
one: a host-facing subsystem's NQN is the one the user gave, which every
cntlr of its pool exports, and a transfer's NQN carries no node id
(`architecture.md`, NQNs), so two CN agents of one process would converge
one subsystem. A host runs no `dnv_tgt`.

DP2. **The process's settings are its unit's.** What holds for the whole
process — its cores, its memory, the PCI devices it may take, and every
option of its start-up config (DP7) — comes from its unit and its files,
never from an agent: an agent calls no start-up-only method and changes no
process-wide option. It reads the process's `bdev` and `nvmf` settings when
it connects and refuses a process that does not carry its role's (DP19).

DP3. **Each agent touches only its own objects.** The agents of one role
share one process and every object in it: an agent makes, changes and
sweeps only the objects its names attribute to it (DP22), and never an
object of another agent of the same process, a sibling DN agent's
included. Each DN agent on a process takes its own disk, its own gRPC
port, its own NVMe/TCP listener port and its own local store folder.

DP4. **The lifetimes are independent.** An agent's restart never touches
IO: `dnv_tgt` keeps serving every object, and the agent's start reads them
back. A CN-role `dnv_tgt` that stops fails over every pool whose primary is
on its machine; a DN-role `dnv_tgt` that stops takes every leg of its
machine out until the controller nodes add the legs again. So an agent's
unit never binds itself to a `dnv-tgt@` unit with Requires=, BindsTo= or
PartOf=, which would restart the one with the other.

DP5. **`dnv_tgt` is upgraded machine by machine.** The agents and the
control plane keep the lockstep upgrade (`architecture.md`, Upgrade in
lockstep) while `dnv_tgt` serves throughout. `dnv_tgt` itself is stopped
and started one machine at a time: a controller node machine's CN-role
process after its primaries are handed over to other nodes; a disk node
machine's DN-role process by a clean stop, after which its stores load
clean, and a start. The stop takes out every leg of every disk node of the
machine at once, so a mirror keeps serving through it only if no group
holds two legs on that machine. Allocation keeps that true while the disk
nodes of a machine share a location, as they do by default, and no leg of
the group came from the tier 2 scan of a later round, which ignores the
locations of the group's other legs (`architecture.md`, Finding DN
candidates); so the operator checks the groups of a machine before its
stop. Each start is a new data-plane instance (DP20).

## Units, start-up configs and node preparation

DP6. **The unit.** `dnv-tgt@.service` is a template with one instance per
role, `dn` or `cn`. An instance starts `dnv_tgt` with its role's start-up
config (`--json`), with its RPC socket in a runtime directory of the
instance's own, `/run/dnv-tgt-<role>/tgt.sock`, so that the stop of one
role's process never removes the other's socket, and with the core mask,
the hugepage memory and the PCI devices of its settings file,
`/etc/dnv/dnv-tgt-<role>.env`, made from `deploy/dnv/dnv-tgt-dn.env` or
`deploy/dnv/dnv-tgt-cn.env`. The unit keeps no private `/tmp`: SPDK keeps
its JSON loader's socket, its core locks and its PCI locks in `/var/tmp`,
which the two roles' processes share, and the two roles' core masks never
overlap. It stops the process with SIGTERM and kills it once the unit's
stop timeout has passed; it starts again a process that failed, and its
start limit leaves an instance that keeps failing in the failed state,
rather than restarting it, and the node preparation each start pulls in,
forever. The unit wants the node preparation and network-online.target and
starts after both, and requires neither: the process starts once the
network is online, and at a stop of the machine, where systemd stops the
units in the reverse of their start order, it stops before the network
does, so that the IO it finishes as it stops still has the network, a
controller node's IO to its legs and a disk node's from its hosts. The
agents of the role reach the process through its socket, as
root, and their units want the instance of their role and start after it
(`architecture.md`, Components: invocation reference). The process runs as
root, which holds CAP_IPC_LOCK, so no bound of locked memory limits the
memory vfio-pci pins for the `pcie` drives it takes, and the unit sets
none; a process run otherwise needs a bound at least its memory, which the
node check reads (`dnagent.md` CM5).

DP7. **The start-up config.** Each role's config, `deploy/dnv/dnv-tgt-dn.json`
or `deploy/dnv/dnv-tgt-cn.json`, is in SPDK's `--json` subsystem-config
format. SPDK's loader runs every method allowed before the framework
starts, those allowed at any time included, starts the framework, then runs
the methods allowed only once it runs, so the file holds neither
`framework_start_init` nor `framework_wait_init`. It sets, each for a
reason:

- socket zero copy off, for the server and the client
  (`sock_impl_set_options` of the posix implementation): with it on, a read
  at queue depth one from a controller node to a disk node stalled for tens
  of milliseconds on the lane, and a dirty store load took about ninety
  seconds rather than one or two (the socket zero copy question of
  `dataplane/open_questions.md`);
- bdev examine off (`bdev_set_options`, `bdev_auto_examine`): nothing
  assembles itself when a bdev appears; a store loads and a mirror starts
  only when an agent asks, which the agents' non-destructive creation rests
  on, and the fork's store load refuses to run while examine is on;
- zero-on-allocate (`bdev_lvol_set_options`, `zero_on_allocate`): on for a
  controller node, so that a thin volume never reads what an earlier volume
  left in a cluster; off for a disk node, which never zeroes a side, since
  the mirror's create wipes its superblock area and zeroes the start of its
  data area (where the slice store's super block goes, so that a new
  slice's first load finds no store), the slice store zeroes its metadata
  region and the controller node zeroes each new cluster;
- on a controller node, the leg controllers' options
  (`bdev_nvme_set_options`: no command timeout, no action on one, no retry):
  the mirror's leg deadline replaces the initiator's timeout, and an IO that
  failed reaches the mirror rather than being sent again behind its back,
  where it could still land after the mirror moved on
  (`dataplane/mirror/design/CONTRACTS.md`); and a TCP connect bound of
  three seconds (`tcp_connect_timeout_ms`): SPDK's default waits out the
  kernel's SYN retries, about two minutes, so an attach to a disk node
  silent to new connections held its syncup past the worker's 60 s bound
  on every pass, where with the bound the attach fails within it, only that
  disk node's legs wait, and a lost controller's reconnects end at its
  `ctrlr_loss_timeout_sec`. The process-wide options carry no Fabrics
  Connect bound: each leg and clone-source attach carries its own
  (`cnagent.md` CN10, CN18);
- the duplicate-host policy `restrict_per_listener` (`nvmf_set_config`,
  `dup_host_policy`): a target refuses a new controller whose Host ID
  matches a controller still listed on the same listener, so a host's
  reconnect waits until its old connection's IO has ended, which the fence
  rests on;
- on a disk node, a raised subsystem limit (`nvmf_set_max_subsystems`),
  since each leg is a subsystem of its own: at least the shipped one, which
  an operator may raise and never lower;
- the NVMe/TCP transport (`nvmf_create_transport`) with its queue depth, its
  in-capsule data size and its cap of IO queue pairs per controller: a disk
  node's cap at least the number of a controller node's threads that do IO
  through one leg controller, and a controller node's cap at least the
  number that do IO through one clone source controller, since another
  controller node serves the transfer subsystem behind it (Known limits).

A controller node whose gates' queue limits need larger IO buffer pools
adds `iobuf_set_options` under a subsystem `iobuf` to its copy of the config
(`dataplane/gate/design/DESIGN.md`). Every setting shows in
`framework_get_config` for its subsystem once the process runs, and a
start-up-only method called later is refused with SPDK's wrong-state answer
(`IsWrongState`).

DP8. **Node preparation.** `dnv-node-prep.service` runs `dnv-node-prep.sh`
as root, once per boot and before either role's process starts, since each
`dnv-tgt@` instance pulls it in and starts after it, with the settings of
`/etc/dnv/node.env`, made from `deploy/dnv/node.env`: the count of 2 MiB
hugepages the machine's processes share, at least the sum of the roles'
memory, and the PCI addresses of the NVMe drives the disk node role takes as
`pcie` disks, which it binds to vfio-pci. It checks every setting before it
changes anything, and refuses a device that is no NVMe drive, a drive in
no IOMMU group, one bound to a driver other than nvme or vfio-pci, and a
drive in use: one of its block devices mounted, used for swap, held by
another device, or carrying the signature of a ZFS pool member, a btrfs, an
LVM physical volume or a RAID member, or several signatures. A second run
with the same settings changes nothing. A failed run fails the unit; the
`dnv_tgt` instances still start, and a process whose memory or drive is
missing fails its own start. The node preparation sets the pool and the
drives' driver; the core masks, the memory and the PCI devices of each
process are its settings file's, which the operator writes for the
machine. `dnv-agent check` reads all of it back, the pool against the sum
of the roles' memory, the masks, the IOMMU and each `pcie` drive's binding
among it, beside the process the role's unit started (`dnagent.md` CM5).

## The two builds

DP9. **The product build and the test build.** `dataplane/` builds
`dnv_tgt` twice from one source. The product build links SPDK's event
framework with the subsystems the NVMe-oF target and the bdev layer depend
on, the NVMe-oF target, the aio and nvme bdev modules, the fork's lvol
stack and the five dnv modules, from an explicit list of SPDK libraries,
and no other bdev module (no raid, malloc, null, error, delay, split,
passthru, ftl, gpt or zone block) and no `dnvtest` RPC; an audit of its symbols fails the data
plane's build when it holds more or less. The test build is the product
build plus the `dnvtest` RPCs and SPDK's other bdev modules, among them the
error, delay, split, passthru, null and raid bdevs that fault injection, the
stand-in targets and the stock stacks use. Both carry `dnv_tgt_get_info`,
`dnv_tgt_probe_bdev` (DP28) and `dnv_mirror_read_superblock`, and each says
in `dnv_tgt_get_info` which build it is (DP18), which it takes from whether
the `dnvtest` RPCs are linked, since both builds compile the same objects.
The product build is the one a node runs; the
lane's suites run the test build, except the e2e suite's smoke case, the
node check's lane test and the tutorial suite, which run the product build
(the node check's lane test the one of the release variant, the tutorial
suite the one of the release archive); the conformance suite runs both. A
method a process's build does not register is answered method-not-found
(`IsMethodMissing`), so a call that needs the test build fails plainly on a
product process. `dataplane/` builds each in two variants, each against an
SPDK tree of its own, of the pinned SPDK release, which its bootstrap
makes: a debug one with the sanitizers, which the lane harness stages
unless a suite asks for the release one (DP26), and a release one. The
fault suites run the debug variant; the lab's core fault cases also run on
the release variant's test build once before a change set ends (the part
"The core fault cases on the release variant" of
`dataplane/lab/README.md`). A constant SPDK
compiles by variant is the same for both only where the agents pass it:
every attach carries the Fabrics Connect timeout (`cnagent.md` CN10,
CN18). The release ships the product build of
the release variant, linked once and taken as the same file by every
release build of a commit, so that two release builds of one commit give
one checksum; the release refuses a file that is not that build, or
whose version, the one `dnv_tgt_get_info` answers, is not the release
tree's (`layout.md`, Directory tree). SPDK, DPDK and ISA-L are linked into
it statically, and the archive carries their license notices, their
license files with the copyright notices of the linked libraries' sources,
in a tracked file of `dataplane/` that the data plane's static checks hold to
its SPDK tree and to the static archives of the link, since a release
build has no SPDK tree to make it from; it takes its runtime libraries
from the node (`architecture.md`, Components: invocation reference).

## The client

Package `tgt` is the one way Go code calls `dnv_tgt`: every Go caller of
it, the fake's tests and the conformance driver among them, reads every
answer through it, so that all of them read each the same way. It imports
`common` and the standard library only (`layout.md`, Dependency rules). It
names every RPC the agents, their test hooks and the conformance scripts
call by a constant (`MethodDnvTgtGetInfo`, `MethodBdevGetBdevs`, ...) and
gives each one the agents or their test hooks call a typed method on
`Client`, named after it (the conformance driver sends a script's call by
its method's name, `CallRaw`); a mode of one RPC that answers another shape
has a method of its own (`DnvMirrorStartDryRun`, `dnv_mirror_start` with
`dry_run`, which `DnvMirrorStart` refuses unsent). What each RPC does and
answers is its owner's, stock SPDK's, the fork's or a module's (Scope and
placement); which answers of a method an agent acts on, and how, is its
role document's.

### Connections

DP10. **One call per connection.** A `Client` (`New`) calls one `dnv_tgt`
over its Unix socket with JSON-RPC 2.0 requests. It keeps a pool of
connections (`Options.Conns`, `DefaultConns` when unset), and each call
holds a place in the pool and a connection of its own for its whole
exchange, so that up to `Options.Conns` calls run at once without waiting
on each other's answers and an answer read on a connection is always the
answer of its one request. A connection opens on first need; when its call
has its answer it is kept for the next call while the client keeps fewer
than `Options.Idle` (`DefaultIdle`, one, when unset) idle, and closed
otherwise. One whose call timed out, broke, or whose context ended
is closed and never used again, so that a late answer is never read as
another request's; an idle connection that `dnv_tgt` closed, as its
restart closes them all, is dropped before reuse, so that the first call
after a restart is not lost on it. A call waits for its place in the pool
only as long as its context allows. A call whose context is marked bulk
(`WithBulk`, `IsBulk`) first takes a place among the client's bulk calls
(`Options.Bulk`: half of the pool when unset, never fewer than one), and
only then its place in the pool, so that the bulk calls together never
hold more than that share and, with a share smaller than the pool, a call
not marked is never kept waiting by bulk calls alone. No call holds a
connection while it waits for its bulk place, so the two waits cannot
deadlock; the bulk wait too lasts only as long as the call's context
allows, and its error names the share. The call's timeout counts from the
moment it has its place in the pool (DP13).

DP11. **The connections of one process are a budget.** SPDK serves a fixed
number of JSON-RPC connections per process and accepts no more until one
ends, and a connection whose request still runs in `dnv_tgt` keeps its
place after the client closed it. So the clients of one `dnv_tgt`, every
agent of its role on the machine, each keep no more connections between
calls than `Options.Idle`, and what they hold at once, those kept ones and
one for every call in flight, together with the one-off readers, such as
the node check and the gather, and the calls abandoned at their timeout
whose requests still run, stays below that number (Known limits). A
controller node's `dnv_tgt` serves one cn agent, whose client has
`TgtConns` connections, half of them its converges' bulk share
(`cnagent.md` CN64); the dn agents of a disk node machine share its
`dnv_tgt` and keep the default pool, marking nothing.

DP12. **What a request may hold.** SPDK reads a request into a buffer of a
fixed size and parses at most a fixed number of JSON values in it; it
closes the connection of a request beyond either and never answers it. So
the client refuses unsent a request over `MaxRequestBytes`; a mirror's data
bitmap travels in pieces of at most `BitmapPieceBytes`, which the mirror
joins into one (`DnvMirrorSetDataRegions`); and a scrub carries at most
`MaxScrubRegions` regions in one call. A listing sent with no filter carries
no params member at all, since some methods refuse any.

### Timeouts

DP13. **Timeouts by class.** A call is bounded by its context and by its
timeout, counted from the moment it has its place in the pool: the client's
(`Options.Timeout`, `DefaultTimeout` when unset), or the one its method
names (`CallTimeout`):

- a store load (`BdevLvolLoadLvstore`) takes its caller's timeout, for
  which the agents give `common.StoreLoadTimeout` of the store's metadata
  pages, a base and `common.StoreLoadPageTimeout` for each page, since a
  load after an unclean stop reads every page; a call that gives none
  takes `LoadTimeout` of no page;
- a host removal (`NvmfSubsystemRemoveHost`) takes `RemoveHostTimeout`: the
  wait it asks of `dnv_tgt` (`timeout_ms`; SPDK's own, `DefaultRemoveHostMs`,
  when unset) and `RemoveHostMargin` beyond it, so that `dnv_tgt`'s own
  answer, its timeout included, always comes first;
- a probe of a bdev (`DnvTgtProbeBdev`) takes `ProbeTimeout`: the time it
  gives `dnv_tgt`'s read (`timeout_ms`; `DefaultProbeMs` when unset) and
  `ProbeMargin` beyond it, for the same reason;
- a hydrate (`BdevLvolHydrate`) takes its caller's timeout, past which the
  hydrator judges the source by its read counters (`cnagent.md` CN53).

### Error classes

DP14. **An answer, no answer, or never sent.** A call fails in one of three
ways. An error answer of `dnv_tgt` (`Error`: the method, the JSON-RPC code
and the message) says what `dnv_tgt` did, and the classes of DP15 read it.
No answer (`ErrNoAnswer`, `IsNoAnswer`) — the call's timeout or its
context ran out after the call took its place in the pool, or its
connection broke or could not be opened, as when the socket is missing —
says nothing: a call that went out may have applied, so the caller probes
the object again and never reads it as absent or as refused. A call the
client never sent — a closed client (`ErrClosed`), params that do not
encode, a request over the size limit, a context that ended while the call
waited for its place in the pool — changed nothing. A result that does not
decode into the caller's type is an error of its own: `dnv_tgt` answered,
so a mutating call applied, and the caller reads the object again.

DP15. **The classes of an answer.** An error answer is read through:

- its errno (`Error.Errno`, `ErrnoOf`, `IsErrno`): the modules and the
  fork answer a negative errno as the code, as some stock methods do, and
  SPDK's wrong-state code (`CodeWrongState`) reads as EPERM; most stock
  methods answer `CodeInvalidParams` or `CodeInternalError`, and such an
  answer carries an errno only when its message is an errno's text, as
  strerror writes it, compared ignoring case, which is how the fork's
  `bdev_lvol_delete` answers EPERM (the lvol has clones) and EBUSY; SPDK's
  "Invalid parameters" and "Internal error" carry none;
- not found (`IsNotFound`): ENODEV or ENOENT; a `CodeInvalidParams` answer
  whose message says "not found", "does not exist" or "no such"; and, for
  `bdev_nvme_get_controllers` alone, an EINVAL answer that says "does not
  exist", which is a refusal for every other method;
- the host removal's timeout (`IsRemoveHostTimeout`): a `CodeInternalError`
  answer whose message says "timeout": the host is off the subsystem's
  list, but a controller of it outlived the wait, so the caller polls the
  host's controllers until none is left and never confirms a fence on that
  answer; any other internal error of the removal leaves the list unknown,
  and the caller reads it again;
- method missing (`IsMethodMissing`): the process's build does not register
  the method (DP9);
- wrong state (`IsWrongState`): the answer to a call in the wrong phase of
  the process's start, such as a start-up-only method's once the framework
  runs.

Seven of the mirror's messages are read beyond their class, by the cn
agent, and the conformance scripts hold `dnv_tgt` and the fake to each
text (DP25):

- a start refused because healthy legs are missing ("healthy legs
  missing:"), which EAGAIN says as well: the group waits for its legs
  (`cnagent.md` CN12);
- a start refused for one leg, its verdict followed by "leg" and the leg's
  bdev, with ENOENT, EIO or EINVAL: the agent starts the mirror again
  without that leg whatever its role for an unreadable leg or one with a
  superblock slot not read (EIO), one removed from the array ("leg was
  removed from the array", ENOENT) and one of another array ("leg belongs
  to another array", EINVAL), and for the other EINVAL verdicts when the
  leg is joining or leaving; a forced start and its dry run leave a leg
  out for the two verdicts it names alone (`cnagent.md` CN12, CN42);
- every error answer of a start that wrote nothing begins with
  `tgt.MirrorNothingWritten`, but for the RPC's refusal of its params,
  which comes before any leg is opened (`StartRefusal` cuts it from the
  message, which a row shows without it): a forced start so refused is tried
  again at the next converge of its term, and one refused without it
  never again (`cnagent.md` CN42);
- a start refused with ERANGE ("below the group's forced-start term"): the
  newest superblock among the given legs is older than the group's last
  forced start, and the group waits for a leg that start kept
  (`cnagent.md` CN12);
- a leg removal's EBUSY that says the leg is the last healthy one ("last
  healthy"): a refusal, an error row, where any other EBUSY is a busy
  mirror, tried again by the next pass (`cnagent.md` CN43);
- a re-add's EINVAL that says the leg holds no usable superblock ("no
  usable superblock"): the leg is removed and added again with a wipe,
  where any other EINVAL, a superblock of another array or geometry,
  writes nothing to the leg (`cnagent.md` CN43);
- a create's or a start's EPERM that says the lease of the group at the
  term is lost ("the lease of group", then "is lost" or "was lost"): the
  term is deposed on the node and the build ends (`cnagent.md` CN34),
  where any other EPERM, a leg another claim holds, is an error row.

DP16. **A lookup never reads silence as absence.** The lookups by name
(`GetBdev`, `GetLvstore`, `GetSubsystem`, `GetNvmeController`, `GetMirror`,
`GetGate`, `GetConcat`, `GetStripe`, `GetStripeView`, `GetBlk4k`) answer nil
only when `dnv_tgt` answers that the object is not there (`IsNotFound`), and
an error on every other failure, no answer above all.

### Records

DP17. **One record per call.** The client writes one record, `MsgRpc`, for
every call it sends or refuses unsent, all but a call whose params do not
encode and one its typed method refuses before it calls (a scrub of more
than `MaxScrubRegions` regions, a dry run given to `DnvMirrorStart`), which
never leave the program: one record when the call ends, as
`log.md` R9 has each logging point do, with the method, the parameters and
how long the call took, the result when the process logs at Debug, and the
error when it failed. A mutating call logs at Info. A read — a method one
of whose words is `get`, or one of the three reads named otherwise,
`dnv_tgt_probe_bdev`, `dnv_mirror_read_superblock` and `dnvtest_read_raw`
(`IsRead`) — logs at Debug when it got an answer, or the answer that the
object is not there, which its caller decides by, and at Info when it
failed otherwise, the levels `log.md` R6 gives a read. Data buffers, bitmaps and secret keys show
only their size. The same line splits a test's calls: the fake's
`Mutations` are the calls `IsRead` refuses, but for a `dnv_mirror_start`
with `dry_run`, which decides only, so that a test can assert that a pass
sent reads only. Such a dry run is a mutating call by its method's name to
the client's records and to the lane suites' count of the calls a restarted
agent makes; the agent makes it only for an `InspectGrp` that names a leg.

## Checks at connect

DP18. **The process says what it is.** `dnv_tgt_get_info` (`DnvTgtGetInfo`,
`TgtInfo`), which takes no params, answers the build's version, the API
version of its RPCs, the SPDK version it links, its instance — a random UUID
made at each start of the process — its pid, its start time and its build,
product or test (DP9). The API
version counts the changes of the RPC surface the agents call: a client
accepts the versions `APIVersionSupported` accepts, exactly the one it is
built for (`APIVersion`), and no other.

DP19. **An agent checks the process before it trusts it.** When an agent
connects, before its first converge, it reads `dnv_tgt_get_info` and
refuses a process whose API version its client does not accept, and one of
a build it does not run on (DP18): the product agent refuses the test
build, whose fault-injection RPCs no node may carry, and the agent of the
test build, which the lane's suites run, takes either build; both refuse
an answer that names no build. It then reads
`framework_get_config` for `bdev` and `nvmf` and refuses a process that
does not carry the role's settings those two reads show, a process of the
other role included; `dnagent.md` SH36 owns the list. An agent whose
process is refused stays starting, the details of its replies naming the
reason, and builds nothing until a process it accepts answers. The
settings of DP7 outside that list are held by no check (Known limits).

DP20. **The instance tells a restart.** An agent compares the instance with
the one its local store saved for its role's process. Another instance
means that the data plane restarted under the agent: every object of the
old instance is gone, the agent reports the restart with its observations,
and its role builds again what `architecture.md`, A data-plane restart,
says. The
agent reads the instance again at the start of every converge and every
background read, and takes a change while it runs the same way. It saves a
new instance only after its first complete converge under it, so that an
agent that ends before then sees the same restart again at its next start.

## The probe RPC

DP28. **The probe of a bdev.** `dnv_tgt_probe_bdev` (`DnvTgtProbeBdev`,
`BdevProbe`), a product RPC of the app itself
(`dataplane/app/dnv_tgt/dnv_tgt_probe.c`), reads one block of a bdev named
by its name or an alias: the block `offset_blocks` names, the first when
unset, within the time `timeout_ms` gives, the app's default when unset and
refused outside its range. It opens the bdev read-only with no claim, so
that a store's base or a block-size adapter's base reads as well, and closes
it when the read ends. Its result says that the read succeeded and carries
the bdev's write-cache flag as SPDK reports it (`write_cache`): a namespace
bdev of an NVMe controller takes it from the controller's volatile write
cache bit, and an aio bdev always reports one, so the flag tells something
of a `pcie` drive alone. An error answer carries a negative errno: ENODEV,
no bdev of that name; EINVAL, a block beyond the bdev's end or a timeout
outside its range; EIO, a read that failed, its message naming the read's
NVMe status and aio result; ETIMEDOUT, a read that did not end within the
timeout; ESHUTDOWN, a call at the process's stop; ENOMEM, a process with no
memory for the read; any other negative errno that the open of the bdev or
the submit of the read answered, its message naming which; and params that
do not decode get SPDK's invalid-params answer. One bdev has at most one
probe read in flight: a call that finds one reads nothing and answers at
once, EBUSY while that read is younger than the call's own timeout and
ETIMEDOUT once it is as old, so a disk that never answers holds one read
and one descriptor in the process however many calls come. The read is
never aborted or reset,
since the bdev may be a store's base whose IO a reset would fail: a timeout
answers the call and leaves the read to end by itself. The call is a read
(`IsRead`, DP17); the dn agent's probe of its disk is `dnagent.md` DN50.

## Names of SPDK objects

Every object dnv makes in `dnv_tgt` is named from ids, so that an agent
finds its own objects again by their names after any restart. In the names
below `{c}` is the cluster id, and the other ids are the ids of the records
(`architecture.md`, Globals: id allocation + shard buckets), each written
as 16 lower-case hex digits; `{bdf}` is a PCI address; `{term}`, a pool's
term, and `{i}`, the index of a stripe's member, are written as the ids
are; `{nqn}` is `NqnPrefix`.

DP21. **The names.**

| Object | Node | Name |
|---|---|---|
| disk bdev (aio), or disk controller (pcie, namespace bdev `…n1`) | DN | `dnv-{c}-{dn}-dk` |
| size probe controller (pcie, before the DN's ids exist) | DN | `dnv-probe-{bdf}`, the PCI address with `:` and `.` as `-`; detached at once |
| blk4k adapter | DN | `dnv-{c}-{dn}-da` |
| DN store | DN | `dnv-{c}-{dn}` |
| side lvol | DN | `d4-{sp}-{side}` in the DN store |
| test wrappers (test build only) | DN | an error bdev, `EE_` before the name of the bdev it wraps (a side lvol's alias, or the store's base); a delay bdev `dnv-{c}-{dn}-dl-{sp}-{side}` |
| leg subsystem | DN | `{nqn}:5:{c}:{sp}:{leg}`; serial `{leg}`, model `dnv`, the cntlids of slot zero (`architecture.md`, cntlid slots); one namespace, nsid 1, its UUID and NGUID from `DnNsIdentity` |
| cntlr host NQN | CN | `{nqn}:6:{c}:{sp}:{cntlr}:{term}`, with the pool's term |
| clone-source host NQN | CN | `{nqn}:7:{c}:{sp}:{cntlr}` |
| leg controller | CN | `dnv-{c}-{cn}-c9-{sp}-{leg}` (bdev `…n1`) |
| mirror | CN | `dnv-{c}-{cn}-ca-{sp}-{grp}`; lease group `dnv-{c}-{sp}` |
| concat | CN | `dnv-{c}-{cn}-c1-{sp}-{slice}` |
| slice store | CN | `dnv-{c}-{sp}-{slice}`, with no CN id: the store moves with its legs |
| volume lvol, hidden snapshot | CN | `c3-{td}`, `cb-{td}` in each slice store |
| stripe | CN | `dnv-{c}-{cn}-c4-{sp}-{td}` |
| namespace gate | CN | `dnv-{c}-{cn}-c6-{sp}-{ns}`; its UUID is the namespace's |
| transfer gate, transfer subsystem | CN | `dnv-{c}-{cn}-c8-{sp}-{xfer}`, `{nqn}:4:{c}:{sp}:{xfer}` |
| clone source controller, member view | CN | `dnv-{c}-{cn}-c7-{sp}-{td}` (bdev `…n{src_ns_idx}`), `dnv-{c}-{cn}-cd-{sp}-{td}-{i}` |
| host-facing subsystem | CN | the user's NQN; serial `{ss}`, model `dnv`, the cntlids of the cntlr's slot |

A cntlr's host NQN carries its term: each cntlr has one host NQN per term,
so that a fence admits exactly one primary's host. The clone-source host
NQN carries none: a transfer subsystem serves only reads of its origin's
volume and is never fenced, and the NQN stays valid across failovers of the
destination pool.
The mirror's array UUID, the stripe's and the transfer gate's are
deterministic UUIDs of a kind word and the object's ids, so that an agent
tells its own array from a stranger's on a leg's superblock. Every name
stays within SPDK's bounds: an lvol or store name within 63 characters, an
NQN within 223 bytes. A parser of these names is strict: a name that does
not decode exactly is not dnv's, and no agent touches it.

DP22. **Attribution.** What a name attributes to an agent:

- a DN agent: its disk bdev, its adapter and its store, by its DN id; the
  side lvols inside its store; a leg subsystem whose namespace is a side
  lvol of its store or, with no namespace, whose only listener is its own
  NVMe/TCP port; a size probe controller of its own disk's PCI address;
  and, in the test build alone, the wrappers of its test hook over its side
  lvols and its store's base (`dnagent.md` DN49);
- a CN agent: the names `dnv-{c}-{cn}-…` of its cluster and CN; the slice
  stores of its cluster and the `c3-` and `cb-` lvols in them; the transfer
  subsystems of its cluster, by the pool their NQN names; the host-facing
  subsystems its held requests name, and otherwise one of model `dnv` whose
  serial is 16 hex digits, which alone it ever removes (`cnagent.md` CN21).

How each role sweeps what it attributes to itself, and how long it waits
before it removes an orphan, is its role document's.

## Timers

DP23. **The failover timers.** A pool carries four timers, fixed when it is
created; no call changes them:

- the lease (L): how long a primary's mirrors serve after the send of their
  newest successful leg IO; past it the mirror's lease ends, and the
  namespace gates fail the IO bound for the stack below them with a path
  error, whatever the process does (`dataplane/mirror/design/DESIGN.md`);
- the leg deadline (D): how long a leg IO may go unanswered before the
  mirror fails the leg, and the bound of each Fabrics Connect of a leg or
  clone-source controller, which every attach carries (`cnagent.md` CN10);
- the margin (M): how long a new primary waits beyond one lease before it
  serves the pool, timed on its own monotonic clock; from when the wait
  counts, and when it is skipped, is `architecture.md`'s (Failover,
  new_primary step 5);
- the gate hold (H): how long a namespace gate holds an IO that failed
  below it, and the IO that follows, waiting for a resume — the cn agent's
  gate watch within a second, or a converge (`cnagent.md` CN65) — before it
  fails them with a path error so that the hosts retry on another path
  (`dataplane/gate/design/DESIGN.md`); it also bounds a wait for space, a
  write that needs a new cluster of a full store while the pool can grow,
  which it then fails with Capacity Exceeded (`cnagent.md` CN66).

The timers keep one rule:

- D is below L, so that a leg that stops answering is failed within one
  lease;
- D and a tenth of a second stay below eleven sixteenths of L: an idle leg
  is probed at the first lease poll a quarter of the lease after its last
  IO, the polls are a sixteenth of the lease apart, and the deadline's own
  poll adds the tenth, so a hung probe still ends within the lease;
- M is at least D, and at least one sixteenth of L plus half a second: the
  old primary's lease flag is set one lease poll after its lease ends, and
  the half second covers clock rate and delay;
- H is at most the gate's own bound, and L and H together stay below the
  hosts' IO timeout (Linux's default), as every suspend deadline and the
  gate's age cap do, so that a host never times out an IO the system still
  holds.

Each timer also has ends of its own, part of the same rule:

- L lies from `MinLeaseMs` to `MaxLeaseMs`. The floor: with D at its floor
  the relations above already need nearly as long a lease, and from it up
  a sixteenth of the lease is the mirror's own lease poll, which has a
  floor of its own. The ceiling: twice the mirror module's default lease,
  at which the least margin the rule admits still keeps a new primary's
  wait, L and M, below the hosts' IO timeout, and the rule between L and H
  still leaves a hold above its floor.
- D is at least `MinDeadlineMs`: five periods of the mirror's deadline
  poller (`LegDeadlinePollMs`), so that the poller's step is at most a
  fifth of the deadline, and the bound SPDK's own build gives a Fabrics
  Connect, which D replaces on every attach. D has no ceiling of its own
  beside the relations.
- M is at most `MaxMarginMs`, twice the hosts' IO timeout: the margin is
  slack for clock rate and delay over one lease poll, no step of a failover
  needs more, and every unplanned failover of the pool waits L and M, so a
  larger value is a unit typed wrongly. Its floor is the relations'.
- H lies from `MinGateHoldMs` to `MaxGateHoldMs`. The floor: two periods
  of the cn agent's gate watch (`cnagent.md` CN65), which resumes a held
  gate, while the gate itself takes any hold from a millisecond; a shorter
  hold can reach its deadline between two passes of the watch, and then
  holds nothing.

The pool create gives each timer its default and refuses timers that break
this rule, ends included (`architecture.md`, Storage pools; Common
validation); the rule is judged on the create's request and the conf it
stores, and nothing judges a stored pool's timers again, so a pool stored
with other values keeps working. How long a crash takeover
pauses the hosts' IO follows from the timers and the worker's detection
(Known limits).

## Tests of the contract

### The fake dnv_tgt

DP24. **The agents' unit tests run on a fake.** The Go unit tests of the
agents run against `integtest/tgtfake`, a stateful, in-memory model of one
`dnv_tgt` of one role and one build, served over a Unix socket in the
test's folder with SPDK's framing, so that the agents' own client runs
against it unchanged. A fake whose test names no build plays the one the
agent of the test binary's own build accepts (DP19): the product build in
a plain test binary, the test build in one built with the agents' test
tag. A fake applies its role's start-up config in the
two rounds of SPDK's loader (DP7) and refuses a start-up-only method once
its framework runs. Each start of a fake is a new instance, with a new
instance UUID and every object made anew; only the node's media, its disks and what stores and
mirror superblocks wrote on them, outlive it, as only the disks outlive a
process. The fakes of one test share a network, through which one fake's
leg controllers reach another fake's listeners. Answers, errors included,
follow the sources of SPDK and the modules; where a detail is unclear, the
conformance suite decides. A test reads what the agent sent (`Calls`,
`Mutations`), injects faults (`AddFault`: answer an error, hold a call until
released, delay it, or apply it and never answer), ends and starts
instances (`Stop`, `Boot`, `Restart`), and plays a host or a remote node
with levers (`ConnectHost`, `SetControllerState`, `LoseLease`,
`CorruptSuperblock`, ...). The fake has no data path, and is test code
only (`layout.md`, Dependency rules).

DP29. **What the fake plays alone is listed.** A test plays each of these
behaviours of `dnv_tgt` on the fake with a lever; the fake's play of them
follows the sources alone, and no run compares it with `dnv_tgt`: the
missed regions of an out leg, a count the test sets (`SetMirrorMissed`),
and a bdev's IO counters, counts the test adds (`AddIO`); the progress of
a fill, a resync or a scrub between its start and its end
(`HoldMirrorProgress`, `FinishMirrorWork`), and a fill that stops because
no healthy leg reads a region (`StopMirrorFill`); a mirror listed in a
transition such as stopping (`SetMirrorListedState`) and a stripe listed
deleting while its delete waits for its destruct (`SetStripeDeleting`),
which need a race; a scrub's mismatches (`SetMirrorScrubMismatches`), as
the fake holds no data to compare; a controller's states during a
reconnect and its end at the controller-loss timeout
(`SetControllerState`, `LoseController`, `Reconnect`), as the fake runs no
timer for a lost path; a damaged superblock (`CorruptSuperblock`) and a
store whose create was cut short, whose load answers EILSEQ
(`PlantCutShortStore`), which need a raw write; a gate's IO in flight and
its failed IO (`SetGateInFlight`, `FailGateIO`) and a volume's used
clusters (`WriteClusters`), which need IO: where a script holds `dnv_tgt`
to them on the lane, the fake cannot run that script yet (DP25); a host's
controllers (`ConnectHost`, `SetHostSticky`, `DrainHosts`); a `pcie`
drive with its namespace bdev and its write-cache flag (`AddDrive`), as
the lane has no NVMe drive; and the refusals no script brings about on
demand (Known limits, Refusals no script brings about). A leg failed by
its deadline needs an IO that waits past it, and the fake has none that
lasts, so it never plays one.

### Conformance suite

DP25. **One set of scripts holds the fake and `dnv_tgt` to the same
answers.** `integtest/tgtconform` holds scripts, each a sequence of calls
with the answers expected, each a pattern of the members it names, a
generated UUID, time or counter compared by its type or range or with a
value an earlier step saved, and the driver that runs them through the
agents' own client. A step can also end a process, by a kill or by SIGTERM,
and start it again with the same role config, socket, mask and memory, the
steps after it going to the new instance: the fake plays it as the end of
an instance and a boot (DP24), the lane as a signal to the real process and
a start as the harness starts it (`integtest/tgtconform/restart_lane.sh`).
So the suite holds the fake's restart and the mirror's own state changes (a
leg out by a probe or by a write error, the lease lost with the last
healthy leg, a filling leg out when its fill fails a write, a replace's
new leg dropped at its deadline) to a real `dnv_tgt`; the package's tests
fail when those scripts lose their restarts, their clean and unclean
starts, their legs out by a probe and by a write error, or their lost
lease.
`go test` runs every script against the fake on the build host;
`integtest/tgtconform/run_lane.sh` runs them on the lane against a real
DN-role and CN-role `dnv_tgt`, first of the product build and then of the
test build, each started as its unit starts it, and a CN script that
attaches legs talks to the DN-role process of the same run; the runner's
first run holds it (`layout.md`, Directory tree, The runner). Every method the agents and their test hooks call, and every refusal the agents tell
apart that a script can bring about on demand, has a script, and the
package's tests fail when one has none. A difference fails the suite: the
fix goes into the fake, or, where `dnv_tgt` is wrong, into the known
limits. A step, or a whole script, the fake cannot play yet is listed in
the package's tests with the fix the fake needs, and the list fails once
it passes, so that it never outlives the gap.

### The lane harness

DP26. **SPDK runs only on the lane.** No SPDK program runs on the build
host, not even to print its help. A Go-driven suite that starts `dnv_tgt`
runs it on the lane through `integtest/lanelib.sh`, which stands on the
data plane's own scripts: it stages both builds, of the debug variant
unless the suite asks for the release one (`LANE_STAGE_VARIANT`), deploys
the stage and checks the lane, the test-machine marker among the rest; it
takes the lane's lock, the one the data plane's suites take, so that one
suite uses the lane at a time; it reserves the hugepage pool and gives it
back at the end, interrupted or not; it starts each `dnv_tgt` as root with
its own socket, a core mask disjoint from every other's and its own memory
size; it stops each, failing the run when one hangs, exits with a failure
or reports a sanitizer finding; and it checks that no SPDK process and no
hugepage is left. No tracked file names a machine: the lane comes from the
suite's argument or from the data plane's ignored settings file.

### The data plane's lab

DP27. **The lab runs the agents on the full stack.** `dataplane/lab/` is
the agents' suite on a real data plane, beside their unit tests on the fake
(DP24) and their lane smokes (`dnagent.md` and `cnagent.md`, Integration
test plan). A case starts a small cluster as processes on the lane: each
node's `dnv_tgt` of its role, started with its role's start-up config
(DP7), with the test build of `dnv-agent` beside it on ports, a local store
and a log of its own. The case's flows drive the agents as a scripted
worker: a record of the cluster stands in for etcd, the flows send the
agents over their gRPC what the worker sends — the syncups, the fence round
with the relayed confirmations (`dnv-worker.md` RW24), the release, the
check rounds — and write into the record only what the typed replies
report. The worker's part never calls into an agent and never changes an
object in a node's `dnv_tgt`; a case's faults are process signals, packet
drops, the agents' test hooks (`dnagent.md`, The test hook; `cnagent.md`,
The test hooks) and changes the case makes by hand in `dnv_tgt` or on a
disk, each named as the fault, and its checks read `dnv_tgt` and the legs
directly. The cases cover every procedure of the agents on the full stack,
under host loads and faults, the agents' own rules on a real data plane (a
restart of an agent and of its `dnv_tgt` (DP4, DP20), every reply code, the
planned handover's hold and flip, the creation that never builds over what
may exist), and a consistency campaign that judges crash and fault
scenarios by one oracle; with the fork's, the modules' and the performance
kit's suites they make the data plane's regression (`dataplane/README.md`).
A case that shows an agent wrong is fixed in the agent, with a unit test on
the fake that fails without the fix; a pause a case measures is logged,
never judged. The lab's core fault cases and the campaign also run once on
the release variant's test build (DP9): the lab's document names the
cases, gives the command and says what a case that passes on one variant
and fails on the other means (the part "The core fault cases on the
release variant" of `dataplane/lab/README.md`).

## Known limits

- **The connections of one process.** SPDK's JSON-RPC server serves a
  fixed number of connections per process, and a call abandoned at its
  timeout holds its connection's place until `dnv_tgt` finishes the
  request. Each agent's client keeps one connection between calls and up
  to its whole pool while calls run at once, and nothing adds up the
  connections of the clients of one process: agents, calls in flight,
  one-off readers and abandoned calls beyond the budget of DP11 leave a
  caller waiting for a connection until another ends, and a call whose
  wait outlasts its timeout ends without an answer. Within one cn agent the
  converges hold at most their share (DP10, `cnagent.md` CN64), so a call
  that is not a converge's waits for a connection only behind calls of its
  own kind; those are not bounded among themselves, and many clones
  hydrating at once, each hydrator's call lasting up to seconds, can hold
  the rest of the pool, a read then waiting behind them. A request already
  written to a connection the server has not yet accepted is run once a
  place frees, whether or not its caller gave it up: a fence's host call
  that a dn agent abandons at its timeout while every place is taken can
  run in `dnv_tgt` after a later pass listed the subsystem, admitting
  an older fence's host or removing the current one, until the next read
  names the export and a converge mends it (`dnagent.md` DN41).
- **A controller node's cores.** A leg controller does IO on the
  poll-group thread of each core of the controller node's mask, on the app
  thread, which loads the slice stores, and on the mirror's two owner
  threads: cores + 3 IO queue pairs, within the disk node's cap. A clone's
  source controller does IO on the poll-group thread of each core and on
  the app thread, which copies the clusters: cores + 1 IO queue pairs,
  within the cap of the controller node that serves the transfer subsystem.
  A thread whose queue pair the target refuses fails its IO through that
  controller, and with no retries a mirror loses the leg, or a clone's read
  fails. So the caps of the role configs bound the cores of a controller
  node's mask (`deploy/dnv/dnv-tgt-cn.env` works the bound out), and each
  controller node's node check holds its mask to them; nothing holds the
  disk node machines' caps to the controller nodes' masks across machines
  (`dnagent.md` CM5).
- **A disk node's memory per leg.** Each NVMe/TCP queue pair a target
  accepts, an admin one too, takes hugepage memory for its whole queue
  depth of in-capsule buffers, whatever depth the host uses, and a leg
  served to a controller node of C cores takes C + 4 of them; an
  initiator's IO queue pair on a controller node takes memory as well. At
  its default memory a disk node's process serves fewer legs than one disk
  may hold. The memory of a queue pair is an estimate from SPDK's structure
  sizes, not a measurement (`deploy/dnv/dnv-tgt-dn.env` and
  `deploy/dnv/dnv-tgt-cn.env` give the formulas).
- **Subsystems per disk node machine.** Each leg is a subsystem of its own,
  and the disk node's raised subsystem limit is the process's, shared by
  every disk of the machine. The shipped limit
  (`deploy/dnv/dnv-tgt-dn.json`) is sized for a fixed count of disks, each
  at the most legs one disk may hold, and one id of it is the discovery
  subsystem's, so it holds one leg fewer; a leg export beyond the limit is
  refused. The agents accept a larger limit (`dnagent.md` SH36), which
  costs the process memory, and nothing counts a machine's legs. A unit
  test of the dn agent meets the cap on the fake `dnv_tgt` (`dnagent.md`,
  Integration test plan).
- **Start-up settings no check holds.** The agents' check (DP19) and the
  node check, which runs the same check, hold a process only to the
  settings `dnagent.md` SH36 lists. Two settings of DP7 are not among them:
  socket zero copy, which shows only in the `sock` subsystem, and a
  controller node's TCP connect bound, which the `bdev` read shows beside
  the initiator options the check does hold. A process started with a
  config that differs only there is accepted, and runs with the stalls of
  queue-depth-one reads and dirty store loads, or the syncup held past the
  worker's bound by an attach to a silent disk node, that DP7 gives as the
  reasons for each. Only the shipped role configs carry them, and a unit
  test holds those files to them (`common/deploytgt_test.go`).
- **Subsystems per controller node process.** The CN-role config sets no
  subsystem limit, so the process keeps SPDK's default, of which its
  discovery subsystem takes one. Every cntlr of a pool, primary or standby,
  holds on its controller node a subsystem for each of the pool's
  host-facing subsystems and one for each of its transfers; a controller
  node may hold `MaxCntlrCntPerCn` cntlrs, and those at the most
  subsystems and transfers a pool may hold (`MaxSsCntPerSp`,
  `MaxXferCntPerSp`) pass that default. Nothing in the gateway or the
  worker counts a controller node's subsystems: a create past the limit is
  refused, its row reads error, and the worker judges the cntlr by it, so
  a primary is failed over and a standby replaced. A known issue.
- **The units and the node preparation are not run under systemd.** No
  suite starts `dnv-tgt@.service` or `dnv-node-prep.service`: the lane
  harness starts each `dnv_tgt` itself, with its role's config, socket,
  mask and memory (DP26), and the tutorial suite and the node check's lane
  test run the node preparation script by hand for the hugepages alone. So
  no run shows the unit's restart of a failed
  process, its start limit, its runtime directory or its order after the
  node preparation and the network, which at a stop of the machine stops
  the process before the network, nor the agents' units' wants and order
  (DP6); and none
  binds a `pcie` drive to vfio-pci, probes it or reads its volatile write
  cache (DP28; `dnagent.md` DN50, DN51, CM5), or meets the IOMMU checks and
  the refusals of a drive in use (DP8), since the lane has no NVMe drive
  and no IOMMU. Unit tests read the shipped unit files and run the script
  over a fake system tree (`common/deploytgt_test.go`). Not run.
- **An upgrade that changes the API version.** A client accepts exactly
  the API version it is built for (DP18). After a release that changes it,
  each upgraded agent refuses the process still running on its machine,
  stays starting and builds nothing (DP19) until that machine's `dnv_tgt`
  is replaced as well. The order of DP5, the Go programs first while every
  `dnv_tgt` serves, then `dnv_tgt` one machine at a time, then leaves the
  agents of every machine not yet done unable to converge: no failover, no
  repair and no planned handover runs through them, and a controller node's
  handover before its stop needs both agents it involves. Such a release
  has no rolling path; its own notes give the steps.
- **A crash takeover pauses the hosts' IO.** When a primary's machine or
  its CN-role process ends, the hosts' IO to the pool waits for the sum of
  these steps: the worker's detection of the unhealthy primary; the
  demotion hold, which waits for the old primary to report its demotion
  and runs to its bound when the old primary's machine is down
  (`dnv-worker.md` RW22); the fence round; the new primary's wait of one
  lease plus the margin, counted on its own clock from its receipt of the
  request that completed the confirmations, which a crash never skips,
  since no mirror of the old primary stopped in order; and the part of the
  new primary's build that outlasts that wait (`architecture.md`,
  Failover; DP23). The pause is always longer than one lease plus the
  margin; the suites measure and report it, and no suite fails on its
  length.
- **A stop of a controller node's process is a crash for its primaries.**
  The unit stops the process with SIGTERM and has no stop step of its own
  (DP6), at a reboot of the machine too: the process answers its modules'
  waiting calls, releases its gates and ends, and its mirrors are torn
  down without their orderly stop: they write neither their saved maps nor
  the orderly-stop superblock, though the stores above still unload
  through them, so the next start of each of their groups is unclean and
  compares every region that holds data. Each pool whose primary was on
  the node pays a crash takeover, unless that primary was handed over
  first, by hand, one cntlr at a time: no command drains every primary of
  a node. Not built.
- **A cut shorter than the lease can fail the primary over.** The lease
  runs from the send of the mirrors' newest successful leg IO (DP23), and
  while every leg of a group is cut, the TCP retransmissions of its leg
  connections back off, so the first leg IO to succeed after the cut waits
  for the next retransmission, which can come past the lease. A cut of
  every leg of a group that ends inside the lease can so end the lease all
  the same: the primary is deposed and the pool fails over, as after a
  longer cut. The end-to-end case `react` asserts, for a cut of three
  seconds, one failover at most and no failed write, and where none comes,
  that no gate stays held.
- **A stall of a mirror's owner thread can cost the lease.** A mirror's
  lease poll, which also probes an idle leg (DP23), runs on the mirror's
  owner thread and ages each healthy leg's contact from the send of its
  newest IO that succeeded: a leg with IO keeps its contact from the
  threads its IO completes on, an idle leg only from the probes. When the
  owner thread, or the whole process, stalls for about three quarters of a
  lease, an idle leg's contact is a lease old at the next poll though the
  leg answers: the poll fails each such leg while another healthy leg is
  left, and the last healthy leg, which it never fails, loses the lease,
  so the primary is deposed (`cnagent.md` CN34). A mirror with no IO meets
  it whatever its leg count, its legs' contacts ageing together. The same
  loss follows a superblock write in flight for a lease and the deadline,
  and writes held over the durable generation for a whole lease, which no
  leg's contact shows; nothing bounds the poller's own lateness
  (`dataplane/mirror/docs/DESIGN_ISSUES.md` issues 17 and 21). Read from
  the code; not run.
- **A paused machine resumes its leases where they stopped.** A mirror's
  lease, and the expiry the gates read, count on the tick counter of
  SPDK's environment (`dataplane/mirror/design/DESIGN.md`). A hypervisor
  that pauses a controller node's virtual machine and resumes it, for a
  snapshot or a move of the machine, can restore that counter as it stood,
  so an old primary paused past a takeover still counts the lease it had
  left once it runs again: its gates pass host IO until that expiry, and a
  read of a cluster its store never allocated completes with no leg IO,
  though the new primary may have written that cluster since. Its leg IO
  fails, as the disk nodes fenced it (`architecture.md`, Failover). Read
  from the code; not run.
- **Refusals no script brings about.** Some refusals the agents tell apart
  need a race, a corrupt superblock or a source that stops answering, which
  no conformance script makes happen on demand (the conformance package's
  tests list them): the fake answers them after the sources of SPDK and the
  modules alone (DP24), and no run compares those answers with
  `dnv_tgt`'s (DP25). DP29 lists them with the rest of what the fake plays
  alone.
- **Defects of SPDK that `dnv_tgt` keeps.** The fork fixes the defects of
  SPDK's lvol stack that dnv's steps meet and a test shows
  (`dataplane/blobstore/README.md`, the change table), and keeps the
  others: the failure paths of a snapshot, a clone and a snapshot's delete
  after a failed write of the store's metadata, and a crash inside the
  merge of a snapshot, which can leave a volume and its snapshot sharing a
  cluster or a store that no longer loads; a clean load that takes the
  store's three masks as read, with no checksum, and a discard of a whole
  cluster that frees it without waiting for a write to it in flight, either
  able to give one cluster to two volumes of the pool, and the masks of a
  disk node's store, which holds the thick sides of every pool with a leg
  on its disk, a cluster or a metadata page to two sides of different pools
  (`dataplane/open_questions.md` B35, B36); a store's create that fails late
  and keeps its base open; a store's load that fails before it reads the
  base, for want of memory or on options no agent gives, and an offline
  grow that fails for want of memory, which keep the base open too; an
  lvol open that fails for want of memory, which answers with no lvol and
  ends the process in the store's examine; a load that sizes the
  extent-page buffers of the metadata thread's channel before it reads the
  store's metadata page size from the super block, so that in a store made
  with a larger page than a load's defaults give, each cluster that IO
  through that channel allocates or frees writes past them, which no
  agent's store reaches, as the agents make every store with the default
  page; the shutdown paths of the lvol bdev, which use a
  freed lvol when a stop of `dnv_tgt` meets a delete in flight; defects of
  operations no agent calls, such as an inflate, a decouple, a rename or
  the growth of a thick lvol; the defects of the set of an lvol's external
  parent, which the step of `cnagent.md` CN14 that makes a created, empty
  lvol a clone of its source reaches: an unmap or Write Zeroes across a
  cluster's edge that lands while the back device is swapped, which the
  gates' suspend for that step keeps out while it holds, and a failed write
  of the metadata right after the swap, which frees the device the blob
  then reads through, each able to end the process; the state "enabled" that
  SPDK's NVMe initiator reports for a moment during a reconnect, which can
  make the leg step re-add a leg too early (`cnagent.md` CN43); the error
  bdev of the test build, which writes its corrupted copy at the start of
  the bdev; and a walk over a device's channels whose iterator SPDK's
  thread library cannot allocate, which logs, asserts and never calls its
  completion, so that in the release variant a gate's suspend, resume or
  release that meets it never ends, the gate refuses every later step, and
  a delete of the gate or a stop of `dnv_tgt` waits on it. No allocation of
  the gate's own keeps it in a transition, but in the race in which a
  drain or a release finds its walk busy and the walk it allocates instead
  cannot be had (`dataplane/gate/design/DESIGN.md` section 3). Each is
  written up with its reach in `dataplane/open_questions.md`, and each but
  three with its report for SPDK in `dataplane/docs/upstream/`: the failed
  write of the metadata after an external parent's swap, the clean load's
  masks and the whole-cluster discard have none. A known issue.
- **Host reservations, in each process on its own.** A controller node's
  start-up config makes its NVMe/TCP transport (DP7) with SPDK's default
  set of optional commands, every one of them on, so each controller of a
  host-facing subsystem reports NVMe reservations supported, and the
  target runs the reservation commands itself, for each subsystem, in its
  own process: they never reach a gate (`dataplane/gate/design/DESIGN.md`).
  A standby's process knows nothing of a reservation taken through the
  primary, and a failover, a planned handover or a restart of `dnv_tgt`
  drops it: the namespace then has no registrant, and a host that a
  reservation kept out can write again. Hosts must not use reservations
  on a dnv volume (`scope.md`). A known issue.
- **Held IO and the shared buffer pools.** A held IO keeps its data
  buffer, a read's too, since the target takes it from the process's IO
  buffer pools before it submits the IO. Each namespace's gate holds up to
  `gateQueueLimit` IOs (`cnagent.md` CN49), as many as SPDK's default pool has
  large buffers, so one held busy namespace can stall the IO of every
  other namespace of its controller node that needs a large buffer, until
  its hold ends. A wait for space keeps them for the gate hold at most on
  each try, and each namespace of a volume holds through a gate of its
  own. Larger pools (DP7) ease it; nothing bounds the holds of a node's
  gates together. Read from the code; not measured.
