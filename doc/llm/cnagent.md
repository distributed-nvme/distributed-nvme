# cnagent.md — the cn role of `dnv-agent`

This document owns the cn role of `dnv-agent`: the cn's part of the
packages both roles share (the cn constants and name helpers of `common`,
the cn side of the probe-IO carve-out that keeps the leg health probes out
of the `OsClient`, which controller `NvmeHost.DisconnectDevice` selects,
and the cn-only flags and the start check of `cmd/dnv-agent`), and the
role package `cnagent`, which serves `ControllerNodeAgent`: the server
type and its lock mapping, the startup
reconcile, `GetCnSize`, `SyncupCn` with the node's base state,
`SyncupCntlr` with its whole converge (the pass structure and the
effective desired state, the leg connections and their pass budget, the
leg health probes, the md-raid1 groups, the per-slice pools, the thin
volumes and the snapshot pre-pass, the raid0, ns-dev and nvmet stacks, the
transfers and the clones, the level gating and the reply), the sweep,
`PushCloneBitmap`, the info and check handlers, the bitmap reads, probing
and the read-only verdict. The mechanism both roles share — bootstrap and
lifecycle, the local store, the revision and conf gates, the lock
hierarchy, `ResInfo` tracking, the OS wrappers, the bitmap-chunk store,
the check-stream rules and the observations (SH1 to SH33) — and the
`cmd/dnv-agent` command, the node check and the gather included (CM1 to
CM6), are `dnagent.md`'s and are not restated here. This document leans
on `dnagent.md` for them, on `log.md`, `osclient.md` and `grpc.md`
for the logging, OS-access and interceptor rules, on `schema.proto` for
the service and its messages, and on `architecture.md` for the
controller-node device stacks and the on-leg layout, the names, the common
agent rules, the side provisioning protocol, live-state reporting, the
bitmap push protocol, teardown by sweep, failover, migration, the
transfer-and-clone copy, the raid0 bitmap math, namespace suspend
semantics, the levels, the cntlid slots and the
decisions [D1] to [D4], [D6] to [D8] and [D11] to [D16].

## Scope and placement

Package `cnagent`, at `agent/cnagent/`, is the cn policy: the
`ControllerNodeAgent` service, which decides which leg connections, md
arrays, thin pools, dm and nvmet objects to build and when. It may import
`common`, `pb` and `agent` (`layout.md`, Dependency rules). Everything
mechanism-shaped that both roles use lives in `agent` (`dnagent.md`, Scope
and placement, states the split rule) and is reused verbatim. Tooling only
the cn role runs — mdadm's array commands, the thin-metadata reader — is
not promoted into `agent`: by the same split rule a wrapper with a single
role is role code and lives in `agent/cnagent/` (`md.go`, `thinbm.go`).
The mdadm version read, which the cn start record and both roles' node
checks share, is `agent`'s (`MdadmVersion`; `dnagent.md`, Files). There is
no LVM anywhere in dnv (`architecture.md`, [D14]), and the CN keeps no
clone's metadata: a clone keeps its dm-clone metadata on its clone meta
group, on DNs (CN18). Agents never talk to etcd (`layout.md`, Dependency
rules). The gRPC server carries the server interceptors and the message
limit of `grpc.md`, Wiring; the cn agent's outbound connections are its
`nvme connect`s and the TCP dial before each (CN10), never gRPC.

## The cn's part of the shared packages

### Names and constants in `common`

The cn constants live in `common/constants.go` and the cn name helpers in
`common/name_fmt.go`. The parsers that invert the names, `ParseDmName` and
`ParseNqn`, are shared by both roles and are stated in `dnagent.md`,
Names and constants in `common`: strict, because a half-decoded name is one the
caller would remove. The constants this document relies on, whose values
and comments `common/constants.go` holds:

* `CnLegProbeInterval` and `CnLegProbeStallSeconds`, the pace of a
  primary's leg health-probe rounds and how long one probe round — the
  write and its read-back — may stay in flight before the leg is reported
  stalled (CN11). Probes are
  single-flight per leg and run outside every lock.
* `LegHealthBlockSize` and `LegHealthMagic`, the health block at the tail
  of the leg's meta region (`architecture.md`, Group on-leg layout: meta
  region, data region, health block): the payload is the magic, the writer
  id and a timestamp, never interpreted on read (`architecture.md`, [D6]).
* `CnConnectPassBudget`, `CnConnectRetryPause`, `CnNsScanPause`,
  `CnNsHeadPause` and `CnConnectDialTimeout`, the connect step's one wait
  budget per converge pass (CN10, CN18), shared by every leg and clone
  source of the pass and drawn on by exactly four things: a failed
  attempt's own elapsed time, its dial and its `nvme connect`; the pause
  before each in-pass retry; the steps of the wait for the namespace head
  after a connect this pass made, with a pause of its own while a picked
  head is not complete; and the `CnRescanPause` steps of a primary's wait
  for a rescanned leg path's write cache (CN10, The write cache of a leg's
  path). `CnConnectDialTimeout` bounds the dial before each attempt, half
  as much again as the budget (CN10).
* `CnSubsysOrphanGrace`, the age under which the node-level sweep leaves
  alone a subsystem that has no namespace device, no allowed host and no
  port link and that no held cntlr request claims (CN21).
* `CnThinDiscardChunkBytes` and `CnThinDiscardPassChunks`, the chunk size
  of the primary's discard of a deleted volume and how many chunks one
  pass sends over all its volumes (CN14).
* `CnStrayCutPassBudget` and `CnStrayCutPause`, the cut's one wait budget
  per converge pass, shared by every subsystem the pass steps, the pool's
  and the transfers', and the pause between its listings of a subsystem's
  debug directory, the only thing that draws on the budget (CN33).

Two dm kinds in the cn namespace are the cn's own — `DmKindCnLeg`, the
leg wrapper; `DmKindCnGrp`, the `RedundNone` group device — with their
name helpers (methods on `NameFmt`), and `architecture.md`, dm-device
kinds, points here for them:

* `CnLegName`, the cn-local leg wrapper (`architecture.md`, [D1], and
  Primary cntlr): one dm-linear over the leg's single nvme multipath
  namespace device, sized from the desired state, never from probing the
  device (CN10). md and groups consume it as the member device instead of
  the namespace device, whose name is the kernel's and can change across
  reconnects: a dnv-named member is what a group finds its array by and
  matches its members against `leg_list` by (CN12), and what the sweep
  attributes an array by (CN21).
* `CnGrpName`, a `RedundNone` group device: a dm-linear over the single
  leg's data region, a slice's group's or a clone meta group's alike,
  since a group id is unique in its pool. `RedundMdRaid1` groups use the md
  names (`architecture.md`, md names) instead, a clone meta group their
  clone form (`CnCloneMdDevName`, `CnCloneMdArrayName`), and have no dm
  name.

[D1] of `architecture.md` leaves the leg wrapper agent-internal; fixing
its name here makes it observable (`dmsetup ls`, cleanup by prefix)
without making it part of any cross-component contract — nothing outside
the cn agent ever addresses these two devices.

The role letter of a dm kind, and why a dnv-prefixed NQN that decodes to
nothing (`IsDnvNqn`) is never touched, are `architecture.md`, dm-device
kinds; CN21 removes by the names it reads back, so it attributes by that
letter and leaves such an NQN's subsystem alone rather than attributing
it by its namespaces. NQN kinds keep a bare digit (`architecture.md`,
NQNs): an NQN already carries the dnv prefix, and no kind digit means one
thing to the dn and another to the cn.

One `common/name_fmt.go` formatter is pair-addressed: a clone bitmap chunk
is addressed by the pair `(src_slice_idx, bm_idx)` (`architecture.md`,
Bitmap push protocol), so `LocalCloneBmPath` carries both as its last two
segments, where `LocalMigrBmPath` carries the migration chunks' flat
`bm_idx` (`dnagent.md` SH21 to SH23). Both clone fields fit their segment:
`src_slice_idx` is below the clone's `src_slice_cnt`, itself at most
`MaxSliceCntPerSp` (enforced by `CreateClone`), and `bm_idx` is below
`MaxCloneBmCnt`, which caps the chunks of one source slice's bitmap, each
of the fixed capacity `CloneBmChunkBytes` (`gateway.md`, Constants this
document owns). The file name is only an address: the persisted
`PushCloneBitmapRequest` inside the file is what CN2 decodes the pair
from.

### Leg-probe IO leaves the `OsClient`

The carve-out itself — the two raw helpers `WriteBlockAt` and
`ReadBlockDirectAt`, why the read-back is O_DIRECT, why probe IO may block
indefinitely and must never hold a lock or a semaphore slot, and the two
records the prober writes — is `osclient.md`, Exported raw helpers and the
probe-IO carve-out. The cn's part: the CN11 probers are the only callers
of the helpers outside `common/osclient.go` itself, whose
`LimitedOsClient.WriteBlock` wraps the write half and
`LimitedOsClient.ReadBlockDirect` the read half, and they reach the
helpers through `LegProbeIO`, the small fakeable
dependency defined in `healthcheck.go`, with a write half and a direct
read half, so unit tests can still script probe IO. Its real
implementation calls the exported helpers and logs the two records
itself, on the prober's per-attempt trace id (CN2); its fake mirrors
`FakeOsClient`'s fn-field style. The ctx a half takes exists only to carry
that trace id into the record and to fast-fail an attempt whose ctx is
already done (silently — an operation that never happened is not logged);
it cannot interrupt a syscall in flight. So a prober is cancelled and
never joined (`cmd/dnv-agent cn`; CN11), and every round issues its IO:
no transport-health gate skips a round.

### `NvmeHost.DisconnectDevice`

The two sides of a migrating leg share one subsystem NQN
(`architecture.md`, [D1]), so `nvme disconnect --nqn` would kill both
paths. When a leg's desired side set shrinks (after `FinishMigration` or
`CancelMigration`), and when a primary cuts a migrating leg's live path
(CN10, The cut of a migrating leg's path), the cn agent must disconnect
only the controller of the side that leaves or is cut:
`nvmehost.go`'s `DisconnectDevice` issues `nvme disconnect --device` for
one controller device, found by the sysfs walk of CN10 and never by nvme
list-subsys: match "subsysnqn" under "/sys/class/nvme-subsystem" against
the leg NQN, then for each controller entry inside that subsystem
directory read its "address" and parse it as comma-separated key=value
pairs (traddr, trsvcid) to find that side's controller — never by
field position; a controller whose "address" did not answer, or is
absent, is never taken for it (CN10). The node-level sweep's disconnect
of a clone source judged by its host NQN takes, by the same wrapper, each
controller of the source's subsystem whose "hostnqn" reads this cn's host
NQN (CN21). `dnagent.md` SH20 places the wrapper among the nvme-host
wrappers.

## `cmd/dnv-agent cn`

CN-CM1. The `dnagent.md` CM2 flags gain two cn-only flags. `--capacity`: the
capacity budget in bytes this CN is willing to host; `GetCnSize` replies it
verbatim, and zero means "use the control-plane default" (`DefaultCnCap`,
the largest budget). `--ignore-host-disconnection`, a bool, false by
default: it lets the agent start where its start check finds a cause
(CN-CM2), and the agent then runs in no cut mode, under which a host taken
off a subsystem's list keeps its connection (CN33); where the check finds
none, the agent cuts with the flag or without it, so the flag never turns
the cut off. Reason: not cutting where the kernel can has no use, and an
agent that later gets a kernel that can starts to cut with no change of its
settings. `dnv-agent check cn` takes both, as it takes every flag of `cn`,
and judges its host cut row by the second (`dnagent.md` CM5). A value of
the flag goes after `=`, where pflag's bool parse refuses a word it does not
take; a word after a space is no value of the flag, and `cn` refuses it
as an argument (`dnagent.md` CM1). From the
environment, or as a config file's string, a word that parse does not take
reads false, the safe side, as viper's bool parse drops its error, and the
agent then refuses where the check finds a cause, naming the flag; a config
file's number reads true unless it is 0. The dn takes neither.
`--nvmet-port-id` and `--nvmet-qid-max` are both-roles flags and live in
`dnagent.md` CM2 itself: the cn resolves and checks both exactly as the dn
does (`dnagent.md` CM3; the queue cap's rule is `dnagent.md` SH32), and a cn
that keeps the default port id co-owns the default port with a dn agent on
the same node (`architecture.md`, Controller node, common).

Run at most one cn agent per kernel: `--nvmet-port-id` is not a licence for two,
and the rule — the cn names that carry no cn id, and why placement
does not reliably keep two cntlrs of one SP off one kernel — is
`architecture.md`, Controller node, common. CN21's attribution assumes
the rule as well: a host-facing subsystem that no cntlr this agent holds
claims, with no namespace device, is unowned and removed at node level
when it carries dnv's model and has a host or a port link, or when it has
neither and is older than the grace, and another cn agent's subsystem
passes through those shapes while it is being built.

CN-CM2. `runCn` has the shape of `runDn` (`dnagent.md` CM4), with four cn
differences. Its start record (`agent.LogStartVersions`) carries, beside the
build version and the kernel release, the version line of the mdadm the
agent runs, the mdadm its model of mdadm's start rests on (`mdadmStarts`;
Known limits); a read that fails is logged and the start goes on, since no
version the agent reads stops its start (its flags' checks and the start
check below do, `dnagent.md` CM3): `dnv-agent check cn` reports a version
other than the tested one, and its md replay checks the model against the
node's mdadm (`dnagent.md` CM5). After the start record and before the
server is built and its listener opened, the start check reads whether the
kernel can end an nvmet connection (`agent.HostCutCauses`, the one read the
node check's host cut row makes too, `dnagent.md` CM5): nvmet loaded and
configfs mounted (`agent.NvmetRoot` there), debugfs mounted at
/sys/kernel/debug, nvmet's debug directory there, which needs
`CONFIG_NVME_TARGET_DEBUGFS` and a kernel of 6.11 or newer, and no lockdown
in force, a missing lockdown file read as no lockdown; a read that does not
answer counts as a cause, and the debug directory is judged only once nvmet
is loaded and debugfs mounted, since before that its absence says nothing
more. The lockdown file is a securityfs file, so on a node where
securityfs is not mounted at /sys/kernel/security a lockdown in force shows
only at the cut, as a refused write, its subsystem's row pending since no
lockdown file shows it (CN33). Where the check finds no cause, the agent
runs in cut mode (CN33), the flag set or not, so also under such a
lockdown. Where it finds one and `--ignore-host-disconnection` is not set,
the start ends with an error, printed as a flag's refusal is (`dnagent.md`
CM3), that names the flag and every cause the check found, so a start
refused for nvmet or debugfs can be refused again for the debug directory
once those are fixed. Where it finds one and the flag is set, the agent
writes one warning, `agent host cut disabled`, with the causes (`log.md`,
Agent start), and runs in no cut mode, with no row of its own for it. So,
unless `--ignore-host-disconnection` is set, debugfs must be mounted at
/sys/kernel/debug before a cn agent starts, and nvmet loaded and configfs
mounted by then, as every agent needs them (`dnagent.md` CM5); the agent
loads and mounts nothing. Reason for the place: no listener is open yet, so
a refused agent never answers a check round, and the startup reconcile keeps
its rule that only an unreadable store is fatal (`dnagent.md` SH3).
`--capacity` is optional, since zero is a value (CN3), and a value from the
flag, the environment or a config file's string that is not a plain
unsigned decimal number, with no leading zero, is refused at start; a
config file's YAML number is taken by the value YAML decodes, and one that
is no whole number is refused (`capacityFromViper`, `dnagent.md` CM3). And
`agent.Serve` gets the `dnagent.md` SH27 background waiter
(`WaitBackground`): the cn joins its store test loop and its checks of a
thin pool's metadata (CN13, CN28); its CN11 probers, its CN10 path
watchers, its sweep's background `nvme disconnect` (CN10) and its
background reads, the last three running children too (a path watcher's
cut runs `nvme disconnect`), are cancelled at `rootCtx` and never joined,
for the reasons `dnagent.md` SH27 gives.

## The cn role — package `cnagent`

### Files

`server.go` holds the `CnAgentServer` type, the lock mapping and the RPC
entry points other than the check streams of `check.go` and the bitmap reads
of `bitmapread.go`; `plan.go` the per-cntlr derived names and sizes and the
ns-dev backing and ANA state machines of CN16; `reading.go` the reading of
CN28 that a cntlr's read takes, and where the helpers both channels share
take a dm device's facts and a device's number from; `syncup_cn.go` and
`syncup_cntlr.go` the two converges; `leg.go` the CN10 side connections, the
walk a cntlr's converge or read takes and the lookups in it (the walk's code
is the one both agents share, `dnagent.md` SH20), and the wrappers;
`healthcheck.go` the CN11 probers and their `LegProbeIO` (direct syscalls,
never the `OsClient`); `wcache.go` CN15's write cache loop device and CN10's
write cache of a leg's path; `fence.go` CN34's fence watch; `term.go`
CN35's term of a primary's stack;
`nvmetconn.go` CN33's cut of a removed host's
nvmet connection, its read, the list step and whether a subsystem is
safe, and the move of an unsafe subsystem's namespaces; `md.go` the mdadm wrapper, the sysfs reads of the
arrays, the assembly cases, the member reconciliation with a group's repair
(CN12) and what the primary reports beside a group's row (CN28);
`mdcheck.go` CN12's md check; `mdreading.go` the agent's own read of a
member's superblock area (`Md.ReadMember`, CN12); `replay.go` the md replay
of `dnv-agent check cn --md-replay` (`MdReplay`, `dnagent.md` CM5);
`pool.go` the concats, thin pools and thin volumes; `td.go` the raid0,
dm-error, ns-dev and flakey tables; `clone.go` CN18; `xfer.go` the
transfers; `push_clone_bm.go` the bitmap push; `sweep.go` the CN21 sweep —
the two scopes' enumeration, attribution, wanted set and layered removal;
`dmutil.go` the dm ensure and probe helpers (`ensureDmSingle`,
`ensureDmError`, `ensureDmLinear`, `ensureDmMulti`, `probeDmTarget`,
`probeDmArgs`, `probeDmConcat`, `removeDm`, `removeExport`) shared by the
converge files, `probe.go`, `sweep.go` and the build phase of
`syncup_cntlr.go` (`ensureDmClone` stays in `clone.go`); `thinbm.go` the
thin-metadata snapshot reader behind `GetThinDeviceBm` and `GetLegBm` (CN25
to CN27) and the clone-geometry fold of `architecture.md`, raid0 bitmap
math; `bitmapread.go` those two RPC entry points; `inspect.go` the
`InspectGrp` entry point (CN31) and the device counters and probe times an
inspect call's `GetCntlrInfo` reads at the call (`cntlrIoStats`, CN23);
`check.go` the check rounds; `observation.go` what the check rounds and the
info reads answer from, the background reads and the converge marks, as the
cn holds them (`dnagent.md` SH28 to SH30); `probe.go` the probes. Package
boundaries are binding, file names are not.

### Server type and lock mapping

`CnAgentServer` embeds the generated unimplemented server and holds the
process's single `OsClient`, the `NameFmt`, the shared `Cmd`, `Store`,
`Dm`, `Nvmet` and `NvmeHost` wrappers, the cn-only `Md` wrapper, the
`LegProbeIO` of the CN11 probers, the `LockSet` (object key: the
`LocalCntlrPath` id tuple), the `--capacity` value, the port conf
(`PortConf`: the transport flags, `--nvmet-port-id` and `--nvmet-qid-max`),
the cut mode the start check decided (`strayCut`, CN-CM2, CN33), which never
changes while the agent runs, and the startup state of `dnagent.md` SH33. A leaf mutex guards the
in-memory mirrors of the local store — two maps: cn requests, and cntlr
states (last accepted request, `ResInfo` tracker, a per-clone
`CloneChunkSet` keyed by the `(src_slice_idx, bm_idx)` pair) — and what
mirrors nothing: in each cntlr's state the prober and path-watcher
registries; in each CN's and each cntlr's state its observation slot, which
holds its latest observation and its running background read (`dnagent.md`
SH28, SH29); the converge marks (`dnagent.md` SH30); and the CN10
disconnect and cut registries, all in memory only, never persisted. Eight more fields
of a cntlr's state sit outside that mutex, touched only under the cntlr's
object lock or the node write lock: the marks of CN14's activation sweep
(`pendingSweep`), CN14's torn marks (`tornTds`), CN35's kept term
(`stackTerm`) and whether its file holds it (`stackTermSaved`), CN12's
acted marks (`forcedStarts`), CN12's md checks (`mdChecks`), CN10's marks
of a leg whose path's write cache reads stale or that it watches for a
live path not optimized (`wcStale`) and
`reqFromRpc`, which says whether the request this process holds counts as
delivered (CN8, CN12, CN14); the torn marks and the kept term are the ones
the local store also holds (CN14, CN35), and the rest are in memory only. Each state's request is an atomic pointer, stored and loaded without
that mutex: other cntlrs' passes and the
node-level verdict read every cntlr's request holding none of its object
lock, and a request is never modified once stored. The tracker has its own
lock; the chunk sets are touched only under the cntlr's object lock, or
under the node write lock, which excludes it. A buffered channel of
`disconnectConcurrency` slots caps how many of the disconnect registry's
disconnects run at once, and one of `connectConcurrency` places how many
connect attempts of all the cntlrs' passes run at once (CN10). The fence
watches of CN34 and their loop's start are guarded by the server's mutex,
and each cntlr's fence flag is atomic. `rootCtx` anchors the CN10
background disconnects and path watchers, the CN11 probers, CN34's fence
watch loop and the background reads, so shutdown cancels them and joins
none (CN-CM2). No cn lock is held across OS calls but the `LockSet`'s own,
the write cache loop device's own (CN15), under which nothing else is
taken, and a CN's `addsMu` (CN1), which a `SyncupCn` that only adds cntlrs
holds under the node read lock across its save, its probes and its sweep's
listings, and under which it takes no other lock of the hierarchy.

CN1. Lock mapping (instantiates `dnagent.md` SH10 to SH13): `SyncupCn` and the startup
reconcile — node write, save a `SyncupCn` that only adds cntlrs (CN7),
which takes the node read lock and the CN's own lock (`cnState.addsMu`),
so that two of them of one CN run one at a time; `SyncupCntlr`, `PushCloneBitmap`, one background
read of a cntlr (`dnagent.md` SH29), `GetThinDeviceBm`, `GetLegBm` and
`InspectGrp` — node read plus that cntlr's object lock (key = the cluster, cn, sp and cntlr
ids); one background read of a CN — node read; `GetCnSize`, `GetCnInfo`,
`GetCntlrInfo` and one `CheckCn` or `CheckCntlr` round — no lock, since
the last four answer from the object's latest observation (`dnagent.md`
SH28), and the counters an inspect call's `GetCntlrInfo` reads beside it
take none either (CN23); `GetCnStore` — no lock either, since it reads
the requests the states hold (CN32). How a syncup cancels a read and how every other holder waits for
one is `dnagent.md` SH30. While the agent starts, every RPC above that
takes a lock is refused before it takes one, and no background read
starts (`dnagent.md` SH33), so no RPC queues behind the startup
reconcile's node write lock.
The CN11 leg probers take no
lock at all: their IO can block far past every command timeout, without limit
while no path of the leg can serve and one stays live (`osclient.md`, Exported
raw helpers and the probe-IO carve-out), and nothing that holds a lock ever
waits on them — they only publish results into their own registry, which probes
read. They also take no `OsClient` semaphore slot: their IO is issued by the
direct-syscall path of Leg-probe IO leaves the `OsClient`, so a wedged prober
can starve neither the lock hierarchy nor the node's OS-command budget — which
is what keeps the teardown `nvme disconnect` that releases it runnable. That
disconnect takes no lock either: the sweep issues it through the CN10
disconnect registry, and under its locks the pass only probes the connection.
The CN10 path watchers take no lock either (CN10, The cut of a migrating
leg's path); their lookups, md reads and disconnects take `OsClient`
slots, and the cut registry, like the disconnect registry, is a map the
agent's own mutex guards around the map alone, never across an OS
call. CN34's fence watch reads with no lock, and takes the node read lock
and then the cntlr's object lock only to move a fenced primary's
namespaces, each with a try that skips the tick when the lock is held, and
only for a cntlr the agent still holds, so it never waits behind a
converge or a read and leaves no object lock entry behind a drop.

### Startup reconcile

CN2. Enumerate the store (`dnagent.md` SH6) for the cn's six store kinds —
`StoreKindCn`, the CN request file; `StoreKindCntlr`, the cntlr request
file; `StoreKindCloneBm`, the clone bitmap chunk file; `StoreKindCnProbe`,
the probe file of CN28, which the enumeration deletes and never loads;
`StoreKindTorn`, a cntlr's torn marks file of CN14; `StoreKindTerm`, the
term a cntlr's stack was built under, of CN35 — and
load every CN and cntlr request into memory first, saving the cntlr files
skipped with their CN (below). Then reload every chunk into the owning
cntlr's `CloneChunkSet` (`dnagent.md` SH21), keyed by the `(src_slice_idx,
bm_idx)` pair the chunk is addressed by — before any converge runs, so that
a dm-clone the converge (re)builds re-applies in the same pass every chunk
the node already holds (CN18 step 4). Owner and address come out of the
file's content: the file is a persisted `PushCloneBitmapRequest`, and its
`cluster_id`, `cn_id` and `cntlr_pointer`, its `clone_id` and its
`src_slice_idx` and `bm_idx` are what the reload reads. The name carries the
same pair (Names and constants in `common`), but only as an address —
nothing here parses it. A file that does not decode is logged and skipped; a
skipped file is deliberately not an orphan and is not deleted — a decode
failure says nothing about who owns it, so nothing here may conclude the
owner is gone. The reload reads a store file an older build wrote as it
reads any other, since an upgrade keeps the store (`architecture.md`,
Upgrade in lockstep). Loading the chunks after the converges would lose none
of them — a chunk in memory is advertised as applied by the next reply's
`chunk_id_list` (CN20), so the worker's diff (`dnv-worker.md` BM2) would not
push it again — but their discards would then wait for the next event that
re-applies the whole set: a create of that dm-clone, a converge resume of
it or reload of its table onto a changed length, devno or region size (step
4 runs on each — the converge treats them exactly as a create), a build that
finds the dm-clone with hydration off (step 4 runs then too), or another
chunk's own push (CN22), each with the ns-devs paused for the apply when
they map the dm-clone (`architecture.md`, Bitmap push protocol, The apply
pauses the writers). Until then the clone re-copies regions it never needed
to.

Then load every torn marks file into its cntlr's torn marks, before any
converge, which drops the marks its request no longer wants (CN14); the
cntlr comes out of the file's content, `TornMarks`, never out of its name.
Such a file follows the chunk files' rules below for an owner that is not
loaded: deleted as an orphan, or skipped while a CN or cntlr file that did
not load may name its cntlr. A torn marks file that does not decode is
logged and left; the drop of its cntlr deletes it by name (CN7). Then load
every term file into its cntlr's kept term (CN35); the cntlr comes out of
the file's content, `StackTerm`, never out of its name. Such a file
follows the torn marks file's rules for an owner that is not loaded:
deleted as an orphan, or skipped while a CN or cntlr file that did not
load may name its cntlr. A term file that does not decode is logged and
left, and its cntlr keeps no term (CN35); the drop of its cntlr deletes it
by name (CN7).

A decoded chunk file whose cntlr is not among the loaded cntlr
requests, or whose `clone_id` is absent from that cntlr's stored
`clone_list`, is an orphan — its cntlr or clone was deleted while the
chunk file survived (`dnagent.md` SH7) — and is deleted here, because it names an
owner no later pass will ever look for, unless it is skipped (below). A
chunk whose cntlr is not loaded is no orphan while a cntlr file does
not load and the chunk's loaded CN still names its cntlr: that file names
no cntlr, so it may be this cntlr's, and the chunk is skipped like the
files of a CN that did not load — neither loaded nor deleted — until that
cntlr's `SyncupCntlr` rewrites its file and the worker pushes the chunk
again (CN20). A chunk whose loaded CN no longer names its cntlr is an
orphan whatever cntlr file failed to decode. A CN file that does
not load — its reads fail (`dnagent.md` SH6) or it does not decode — is
skipped, and while
one is unread, so is every cntlr file and chunk file whose CN
is not loaded: a file that did not load names no CN (`dnagent.md` SH6), so any of
those cntlrs may be one its list still names, and a list that could not
be read proves nothing about which cntlrs left it. Skipped is neither
loaded nor deleted: none of them is converged or applied, and every one
of those files stays on disk exactly as the restart found it — loaded,
each cntlr would reach the pointer-absent branch below, which would
delete its request and its chunks for want of a list that could not be
read. The node-level sweep (CN21) keeps a skipped cntlr's sp stacks
while its pointer is in the list; but its request-derived set — the clone
sources some request names (CN21) — is read from the cntlrs in memory
alone, so a skipped cntlr's clone source — a transfer of this cluster,
or, at node level, a connection whose controllers carry this cn's host
NQN (CN21) — survives a sweep whose listings answered only while a live
dm-clone maps it: the source reads as in use. So is the ownership of its
host-facing subsystems: with no cntlr in memory to claim it, a subsystem
of its sp that holds no namespace device reads as nobody's when it
carries dnv's model and has a host or a port link, or when it has neither
and is older than the grace, and is removed, and its connected hosts can
lose that controller:
a reconnect attempt that finds the subsystem gone while the port still
carries another subsystem is refused with DNR and ends the host's
reconnects, so such a host must connect again once the cntlr's
`SyncupCntlr` has rebuilt it, while a host whose attempts land after the
rebuild, or while the port carries nothing and so does not listen,
reconnects by itself (CN21; `dnagent_integtest.md`, Assumptions and
preflight checks).
Nor is anything hidden: with none of it in memory, once the agent has
started, the CN and each of those cntlrs answer their Check rounds
`ReplyCodeUnknownObject`
(`dnagent.md` SH25), and the worker re-sends each `Syncup*` (`dnv-worker.md` RW4). The
`SyncupCn` rewrites the file, and from there each skipped cntlr the list
still names is where a lost `--local-store` leaves one — known by its
pointer alone (CN21) — until its `SyncupCntlr`, which CN8 admits only
after that `SyncupCn`, and only at the revision of its skipped file or
above (CN8, the floor), converges from the request it carries and rewrites
its file; that reply's `bm_info_list` acknowledges no chunk, so the
worker pushes each chunk of its clones again (CN20). A skipped cntlr the
re-sent list no longer names is in no list and not loaded, so the
node-level sweep removes its resources by name (CN21); its files wait for
a later restart, whose pass finds its pointer absent and drops them
(`dnagent.md` SH7).

Then, for each CN request: re-run the `SyncupCn` converge (CN5). Then each
cntlr request: if its pointer is absent from the stored
`SyncupCnRequest.cntlr_pointer_list` — a CN with no request loaded reads as
a list that names no cntlr, and its cntlrs get this far only while no CN
file is unread — the cntlr is dropped: its cntlr file, chunk files and torn
marks file, its memory entry, its object lock and its goroutines go, and
nothing of its is removed from the node here. Its resources are found
afterwards, by name, by the node-level sweep (CN21): the one that runs next
in this pass for a CN whose request loaded, or, for a cntlr dropped because
its CN has no request loaded — which only a `cn-*` file that is lost leaves:
the agent never removes one, and CN8 admits a cntlr only while the agent
holds its CN's request, which it holds only from a `cn-*` file, loaded at
startup or just saved by a `SyncupCn` (CN7) — the sweep of the `SyncupCn`
the worker sends again when its list no longer names the cntlr; one it still
names is re-adopted probe-first by its `SyncupCntlr` (CN8), and nothing
sweeps them if that CN no longer exists. That split is the point: a teardown
that deletes the same state after a best-effort removal pass whose every
step only logs its failure forgets a cntlr whose array would not stop with
its devices still live, and nothing ever enumerates them again
(`architecture.md`, Teardown by sweep). Ids are never reused, so a dropped
cntlr never comes back, an etcd restore aside (`architecture.md`, etcd
backup and restore). Every other cntlr request: re-run the `SyncupCntlr`
converge from the stored request, which acts on no forced-start mark it
carries until the request the agent holds counts as delivered (CN8, CN12),
and deletes no thin id and discards no thin volume, keeping each volume the
request does not list whose pool it still wants and naming it as a leftover
(CN14, CN21) —
and which, per CN18, finishes by its steps 4 and 5 a clone whose dm-clone is
up with hydration off, as an agent killed between steps 3 and 5 leaves it,
and creates the dm-clone again over its clone meta group's metadata where it
is gone; a dm-clone whose table has drifted — a changed length, devno or
region size — is reloaded by step 3's probe-first converge (`dnagent.md`
SH16) with step 4's locally held source chunks tried again, the ns-devs
paused for the apply (`architecture.md`, Bitmap push protocol, The apply
pauses the writers). A reboot clears the dm state, the md arrays and the
connections, but not the clone meta group's legs, which are sides on disk
nodes: the converge connects the legs, assembles the group (CN12) and
creates the dm-clone over the metadata it holds, so the copy goes on from
where it was. A plain agent restart preserves the whole stack, and the
converge is a no-op re-apply for a clone whose build had enabled hydration.
The pass order is therefore: load, then converge every CN's base state, then
drop the orphan cntlrs, then the node-level sweep per CN, then converge
every remaining cntlr.

All under the node write lock, with the `dnagent.md` SH2 trace id, while
the agent answers every round and info read that it is starting
(`dnagent.md` SH33): none of the observations the pass stores is answered
before the whole pass ends. Probers (CN11) and path watchers (CN10) mint a
fresh trace id per round. Each CN's converge and node-level sweep, and each
cntlr's converge, end in the object's observation (`dnagent.md` SH28): its
rows, with the code of its own sweep, a cntlr's with the rows of its build
named too (CN30). Whatever this pass could not remove is remembered only as
the code of the object's observation, which the next read or converge
replaces, and no later pass reads it (CN30): the object's `Check*` rounds
answer from that observation until then, and each later read names afresh
what is still there.

### `GetCnSize`

CN3. Reply `--capacity` verbatim. Zero means "no local opinion" and the
control plane substitutes `DefaultCnCap`, the largest budget
(`architecture.md`, Size → extents); the agent never clamps, and
refuses at start only a value that breaks the flag's syntax: from the
flag, the environment or a config file's string, one that is not a plain
unsigned decimal number, with no leading zero, that fits 64 bits, and from
a config file's YAML
number, read by YAML's own syntax, one whose value is not a whole unsigned
number that fits 64 bits (CN-CM2, `dnagent.md` CM3) — the
gateway owns the mapping onto the range from `MinCnCap` to
`MaxCnCap`. The reply also carries the machine's host name
(`dnagent.md` SH34), the call's one OS access, read on every call; a read
that fails leaves it empty. `cn_id` may be zero (a pre-registration call);
it is for logging only. No locks, no store. This RPC has no `AgentReply`;
it cannot fail.

### `SyncupCn`

CN4. Gate the revision (`dnagent.md` SH8) against the stored `SyncupCnRequest`.

CN5. Converge the once-per-CN base state of `architecture.md`, Controller
node, common, probe-first (`dnagent.md` SH16), building `CnInfo` as it goes.
The base state is the agent's one nvmet port: `EnsurePort` (`dnagent.md`
SH19: the agent's `--nvmet-port-id` port, default `NvmetPortId`, from the
transport flags plus the three fixed ANA groups), whose outcome is
`port_info`. `CnInfo` also carries the node's store row, `store_info`, as
`dnagent.md` DN18 gives it, and its write cache row, `wcache_info`, from
the last look or make of the write cache loop device, or a failed load of
a two-target table over it, which the converge
asks for while the agent does not know it to work (CN15, CN28). CN host-facing namespaces only ever use
the optimized and the inaccessible group — the non-optimized group exists on
every port (`architecture.md`, [D4]) but no cn code path assigns it. The CN
keeps no clone's metadata: a clone's dm-clone keeps it on the clone's clone
meta group, on DNs (CN18; `architecture.md`, [D14]).

CN6. QoS is accepted, persisted and not applied: the agent persists
`qos_ratio` with the request (`dnagent.md` SH5 does that for free),
programs nothing and reports no QoS row in `CnInfo` (`architecture.md`,
Controller node, common: QoS is not enforced).

CN7. Persist first, then drop, then sweep. The request is written to
`LocalCnPath` as soon as the CN4 gate admits it, before it becomes the
CN's desired state and before the converge, as `dnagent.md` SH5 states
for every request and for SH5's reason: the node-level sweep below is
what removes the resources of a cntlr whose pointer has just left the
list, and it can block for a whole failfast window on a dead leg. A
request whose save fails is refused with `ReplyCodeSaveFailed`, and
nothing below runs (`dnagent.md` SH5). Reason for the save ahead of the
desired state: CN8 admits a cntlr only while the CN's held list names its
pointer, so a list held over a failed save would let a cntlr that list
alone names be built, and the next restart, reading the older list from
the cn file, would drop that cntlr, and its sweep would remove the
devices its hosts use.

Then the CN5 base-state converge. Then the `cntlr_pointer_list` diff
against the loaded cntlr states (`architecture.md`, Common agent rules:
full sync) — never against the files: a cntlr whose file CN2 skipped is
not in memory and keeps its file (CN2). A pointer in the request without
local state needs nothing
yet — resources come with its first `SyncupCntlr`; the accepted request
the agent holds for the CN is what makes the pointer known (CN8). A local
cntlr whose pointer left the list is forgotten: its cntlr file, chunk files, torn marks file and term file are deleted, its
leg probers, its path watchers (CN10) and its running read are cancelled, its memory entry and object lock are dropped
(`dnagent.md` SH7) — and nothing of its is removed from the node by this
step. The diff also drops the object lock entry of every pointer that
left the list since the request the agent held for the CN before this
one, whether or not the agent holds that cntlr: a `SyncupCntlr` that CN8
admitted for a cntlr the agent does not hold, and whose save then failed,
leaves the entry it took (`dnagent.md` SH5), and no teardown runs for a
cntlr the agent never held. A pointer leaves the held list only at a
`SyncupCn` that is accepted, whose diff drops its entry; the node write
lock is held, so no call holds an object lock or waits for one. Reason:
such an entry would otherwise stay for the life of the process
(`dnagent.md`, Concurrency — `locks.go`). Then the node-level sweep
(CN21) finds the resources of each cntlr the agent forgot by name and
removes them. What the sweep could
not finish is remembered only as the code of the CN's observation, which
the next read or converge replaces, and no later pass reads it (CN30); the reply's code is that of
the sweep's own verdict. The base state itself is never swept — like the DN port, it
outlives every cntlr, and no agent removes it: only a removal by hand, once
the node is deleted (`operations.md`, Remove a node), or lab cleanup does. Reply
`agent_reply`, `revision`, `cn_info`, and the `obs_stamp` and
`save_time` of `dnagent.md` SH28: the CN's observation, stored before the
reply, holds that code and that `cn_info`.

A request that only adds cntlrs runs another way (`syncupCnAdds`). Such a
request is newer than the one the agent holds for the CN, keeps every
pointer of the held list, adds at least one and carries the same
`qos_ratio` (`addsCntlrsOnly`), and arrives while the store's latest save
holds; one that arrives while it failed runs as above (`dnagent.md`
SH30). It takes the node read lock and the CN's
own lock (CN1), runs the CN4 gate again, saves the request as above and
holds it, and then does what a read of the CN does (`dnagent.md` SH29):
it probes the base state with CN28's probes and writes none of it, and
takes the node-level sweep's read-only verdict (CN21, CN30). It stores
those as the CN's observation and replies them, with the same fields as
above. It forgets no cntlr and removes nothing from the node: a write of
the base state or a removal is what the write lock is for, while cntlr
converges run beside it under the read lock. So a base state that reads
wrong, or a leftover the verdict names, gives a code that is not zero,
and the worker sends the request again at the held revision
(`dnv-worker.md` RW4), which runs as above. A request that no longer
only adds cntlrs once it holds its locks (another syncup landed between
its arrival and its locks, so it is at the held revision or adds nothing
by then) runs as above, under the write lock; one the gate refuses by
then is refused there. Reason: a build of many pools sends one such
request for each new cntlr, back to back, and one under the write lock
waits behind every cntlr converge in flight, so no read of a cntlr built
already would start or end while the build lasts (`dnagent.md` SH30),
and those cntlrs' rounds would be missed rounds that fail their pools
over (`dnv-worker.md` HL7). Cost: the repair of a base state that a
build meets comes one round later, at the re-send.

### `SyncupCntlr`

CN8. Gating. The pointer must be present in the `cntlr_pointer_list` of the
`SyncupCnRequest` this process holds for the CN (`dnagent.md` SH8) — else
`ReplyCodeUnknownObject` (`SyncupCn` introduces pointers first;
`architecture.md`, Common agent rules). Then the `dnagent.md` SH8 revision
gate against the `SyncupCntlrRequest` this process holds. While it holds
none, the gate reads the cntlr's floor: the revision of the cntlr's file
that CN2's reload decoded and skipped with its CN, the highest one if
several files name the cntlr. The floor ends once a request of the cntlr
is accepted, whose revision gates from then on. The gate reads zero for a
cntlr with no floor, as for one whose file did not load: a file that does
not load names no cntlr and carries no revision. For a cntlr the process
does not hold, a refusal of the revision gate or of the conf gate below
carries the floor as its `revision`, as one for a held cntlr carries the
held revision; a request the gates admit whose save fails keeps the floor
and is refused at zero, the revision the process holds (`dnagent.md`
SH5). Reason: two
workers can drive one pool for a short time at a change of its owner
(`dnv-worker.md` VW7), so an old owner can still send a request older than
the skipped file, and with the gate at zero the agent would take it; on a primary
its converge removes what the request does not name, a volume made since
with its thin id (CN14). The floor refuses no request that a start which
loaded the file would take, save where two files name one cntlr, which
only a file copied by hand under another name gives. Then, last and still
with zero side
effects, the conf gate of `architecture.md`, Common validation:
`agent.ValidateBdevConf` (`dnagent.md`, Files) refuses a request whose
`dm_pool_conf` carries a zero `data_block_size` or `low_water_mark_pct`,
whose `dm_raid0_conf` carries a zero `stripe_size`, or whose `redund_conf`
selected md-raid1 with a zero `bitmap_chunk_block_cnt`. The control plane
resolves all four when it writes the conf, so a zero here is a geometry no
agent may invent a replacement for — those values become the thin-pool's,
the raid0's and the md bitmap's own arguments (CN12, CN13, CN15), and a
geometry this node guessed is one the rest of the cluster does not share.
The same gate holds every NQN the agent builds a path or a connect from —
each key of `nqn_to_subsystem`, each subsystem's and each transfer's
`allowed_hosts` and each clone's `src_nqn` — to the gateway's rule,
`ValidNqnPattern` within `MaxNqnLength` and no "..", copied as `conf.go`
copies `model`'s (`agent.ValidateCntlrNqns`; `validateCntlrConf`): the
configfs paths of `SubsysPath`, `HostPath` and the port links are built
from the first two, so a "/" or ".." would reach outside the subsystem's
directory, and the source NQN goes into the kernel's connect, whose options
a "," would add to. A clone's `src_nqn` in the dnv namespace must also
decode as a transfer NQN (`IsCloneSrcNqn`), the gateway's rule for
`CreateClone`: the sweep removes a clone source once its clone has gone
only when it is a transfer, or in no dnv namespace (CN21), so any other
source in the dnv namespace would stay connected for good. Every NQN a
released gateway stored passes the NQN rule, and only a store written
before the gateway held NQNs to that rule, or by hand, breaks it; but a
gateway from before the transfer rule, the released one among them, took
any `src_nqn` that passes the NQN rule, so a stored clone can carry a
source in the dnv namespace that is no transfer. A pool with such a record
takes no new request until the record that carries the NQN is removed or
replaced. The gateway keeps a way for each: `DeleteNamespace` and
`DeleteSubsystem` check a stored subsystem NQN for its length alone, so
such a subsystem can be emptied and deleted; `UpdateSubsystemHosts`
replaces a subsystem's host list, and `UpdateTransferHosts` a transfer's
(`architecture.md`, `service Gateway` — RPC specifications); and the worker
leaves a deleting clone, and its source NQN, out of the request
(`dnv-worker.md` CLD5). Each bumps the pool's revision, and the agent holds
no memory of the refusal, so the next request, which no longer carries the
NQN, is taken. The refusal is `ReplyCodeInvalidConf` (`dnagent.md` SH9)
carrying the validator's message, and the reply echoes the stored revision,
not the request's, so the worker sees that the request was not accepted.
One Error record, msg "invalid stored conf", names the ids and the field. A
request the three gates admit is persisted at once, before it becomes the
cntlr's desired state and before its converge (`dnagent.md` SH5). A request
whose save fails is refused with `ReplyCodeSaveFailed` (`dnagent.md` SH5).
Such a call for a cntlr the process does not hold leaves its lock entry
(`dnagent.md`, Concurrency — `locks.go`; CN7).

Placement is load-bearing: the gate sits before the local-store persist and
before the request becomes this cntlr's desired state, so it skips the
persist, the desired-state promotion and the whole converge — whose sweep
phase alone rewrites ANA states, reloads ns-dev linears and removes dm
devices; the skipped persist is what keeps a refused request from being
replayed by the next startup reconcile. The same check is repeated in the
converge itself for the one entrance that does not come through this RPC,
the CN2 startup reconcile, which converges from a file that may have been
persisted with zeros, or with an NQN that a store from before the gateway's
rules holds, a released gateway's clone source among them, and again in a
cntlr's read (`readCntlr`). There it returns an empty `CntlrInfo`,
enumerates nothing and converges nothing — and it carries no leftover
verdict either (CN30), because a cntlr this agent deliberately did not
build must not have its objects named as removable; a read takes no
reading, so it builds no path from such an NQN and names no row the
converge refuses to build.

The request the agent holds for a cntlr **counts as delivered**
(`reqFromRpc`) while a `SyncupCntlr` of this process stored it, its save
having held, and no `SyncupCntlr` newer than it has been refused for a
failed save since. Only from such a request does a converge act on a
forced-start mark (CN12), run CN14's thin-id sweeps, or discard a thin
volume and delete its thin id (CN14, CN21 L7). The request the
startup reconcile loaded (CN2) never counts, and a refused request never
makes it count. A request refused for a failed save at a revision above
the held one makes the held request count no more, until a `SyncupCntlr`
whose save holds, even one at the held revision (CN30, Known limits);
one refused at the held revision changes nothing, since the clear and the
withdrawal of a mark each raise the pool's revision (`architecture.md`,
Revision keys and the sync fan-out), so a request at the held revision
clears no mark the held request carries. Reason: the refused request
may be the worker's clear of a mark (`dnv-worker.md` AR13) or the
operator's withdrawal of it (`architecture.md`, Repairs,
`ForceStartGroup`), so a mark the held request carries may be one the
worker no longer wants, and a start from it would zero the other members
the forced start keeps, one of which may hold newer data (CN12). So no
converge acts on a mark of the held request, and the cntlr's reads name
its marks as stored, not as a forced start a converge would carry
through, and report none acted on (CN28, CN30): the name brings the
worker's re-send of the refused request (`dnv-worker.md` RW4), and only a
`SyncupCntlr` whose save holds brings a converge that acts on a mark. Of
the held requests that do not count, only the one the startup reconcile
loaded is ever converged.

CN9. Role and pass structure. The effective role is primary iff
`primary` is set and `disabled` is not; anything else converges the
standby shape of `architecture.md`, Standby cntlr (a disabled cntlr
additionally moves every host-facing namespace to inaccessible — which
the standby shape already does, so `disabled` never needs its own
mechanism).

**Effective desired state (the provisioning gate, `architecture.md`,
[D15]).** Before either phase the agent derives an effective desired
state from the raw one, and both converges and probes against it. A
resource present in the raw desired state but excluded from the
effective one reports `RES_STATUS_PROVISIONING` with details
"provisioning" — deliberately not created yet, healthy, no action needed
— never `RES_STATUS_ERROR`, and it never feeds `err_epoch`
(`architecture.md`, Live-state reporting). The details string carries no
progress counter on purpose: a value that changed every round would
defeat the `proto.Equal` suppression of the Check stream (`dnagent.md` SH26) and
re-send `CntlrInfo` on every tick; the dn's zeroing counter is affordable
only because it changes just while its side zeroes and its stream is
per-side. The exclusions:

* a leg is provisioning iff its `side_list` is non-empty and every side
  in it has `provisioned` false. Mid-migration a provisioned source plus
  an unprovisioned destination leaves the leg serving, so it is not
  provisioning; and an empty `side_list` stays the malformed-request error
  it already is (CN10), never a healthy `PROVISIONING` row that would hide
  it.
* a group whose `leg_list` contains a provisioning leg is
  deferred: no md array, no `CnGrpName`, and the group is excluded from
  the pool-meta and pool-data concat targets and from pool sizing (CN12,
  CN13).
* the concat exclusion is a prefix truncation, never a filter: each of a
  slice's two group lists contributes only its longest leading run of
  non-deferred groups, so a deferred group takes every group after it in
  the same list out of the concat too (those groups still assemble their
  md arrays — CN12 defers an array only on the group's own legs; only
  concat membership is truncated). A concat target's offset is the sum of
  the lengths before it, so dropping a group out of the middle would
  re-base every later target and silently relocate live pool-data blocks
  the moment the deferred group cleared. A prefix leaves the concat
  exactly the one that is already live, which is what makes CN13's "a
  not-yet-grown concat is `OK`, not a mismatch" true and what keeps CN27's
  span arithmetic answering about the live table.
* a slice either of whose two group lists (meta, data) is non-empty in
  the raw desired state and has no effective group left is deferred whole
  — not merely a slice all of whose groups are deferred. An empty concat
  is an error, not a shape: the concat would be built from an empty
  segment list, so the initial `CreateStoragePool` — where every leg
  provisions, and where the two lists routinely clear at different times,
  one DN finishing its zeroing before the other — would report "concat
  has no segments" as an `ERROR` on `slice_id_to_meta` or
  `slice_id_to_data` and "pool concat missing" on `slice_id_to_dm_pool`,
  raising `err_epoch` on a freshly created SP, which is exactly what this
  gate exists to prevent.
* a td backed by a deferred slice is deferred, and with it its ns-devs
  and namespaces (CN16), its transfers (CN17) and its clones (CN18) —
  each reporting `PROVISIONING` for its own rows. Deferral must reach that
  far: building a transfer or a clone over a raid0 that does not exist
  would fail into `ERROR` and `err_epoch`, and promoting a namespace over
  a non-existent device is the very hazard CN16's ANA conjunct prevents.
* a clone whose clone meta group is deferred is deferred, and with it,
  below `SP_LEVEL_NO_CLONE`, the ns-devs and namespaces of its
  destination td (CN16, CN18), each reporting `PROVISIONING`: the
  dm-clone has no metadata device yet, and rule 5 would otherwise park
  those namespaces in a wait that ends with the sides' provisioned flip, a
  new revision. At `SP_LEVEL_NO_CLONE` and
  above no dm-clone is wanted, so the level wins and CN16 rule 4 or an
  earlier one backs them (CN19). A transfer of such a namespace is
  deferred too, as is every transfer whose origin td a `clone_list` entry
  targets: that td's raid0 has holes below the dm-clone until the copy is
  whole (CN17).
* an unprovisioned new leg of a repair defers only itself — a new leg is
  a candidate of the assembly only once it is available (CN12), so the
  group's own assembly is unaffected — and `leg_id_to_leg` reports it
  `RES_STATUS_PROVISIONING` like any other provisioning leg (CN10).
* bitmap reads follow the effective state as well: CN27's data-group span
  walks the effective `data_grp_list` (leaving a deferred group in the
  walk would silently shift every later group's offset), and `GetLegBm`
  for a leg whose group is not an effective concat target — the
  provisioning leg's own group, or a group after a deferred one — fails
  the RPC (CN27) rather than answering "not in its slice's
  `data_grp_list`".

An initial `CreateStoragePool` in which every leg is still provisioning
therefore converges to an empty-ish cntlr reporting `PROVISIONING`
throughout: no error, no `err_epoch`, no failover flapping. Deferral is
not CN19's `sp_level` suppression, and where both apply `sp_level` wins
(`RES_STATUS_MISSING` with the level's reason): the level is a state
the operator asked for, and claiming a resource "is coming" would
contradict them.

One converge pass has two phases, and the phase order is what implements
`architecture.md`, Failover, without special cases:

* **Sweep phase, top-down** (CN21) — everything of this cntlr's sp that
  exists on the node and the desired state does not want. What to remove
  is derived by enumerating the node and subtracting the wanted set,
  never from a diff of plans (`architecture.md`, Teardown by sweep): a
  removal computed as "the plan applied last time minus the plan applied
  now", with the applied plan overwritten whether or not the removals
  worked, forgets a removal that failed together with the plan that named
  it — and the flows in which the remote end is dead and a removal does
  fail (a level change, a finished migration or repair, a failover) are
  exactly those. The layer order, the verification rule and
  the stop rule are CN21's; the pre-steps below are this pass's.
* **Build phase, bottom-up** — legs (CN10) → groups (CN12) → per-slice
  pools (CN13) → thin volumes (CN14) → raid0 and error (CN15) → clones
  (CN18) → each pool subsystem's list step and, in cut mode, its cut
  (CN33), every namespace of a subsystem that is not safe moved to
  inaccessible right after it → transfers (CN17), each transfer's list
  step and cut, with that move, before its device step → ns-devs (CN16) →
  the host-facing namespace objects and port links (CN16) → ANA rewrites
  to optimized last, each namespace and each transfer only in a pass that
  leaves its device serving, or on the error device the desired state
  selects, and none of a subsystem that is not safe in the pass, whose
  namespaces stay inaccessible to the pass's end (CN16, CN17, CN33).
  This is the new primary's part of `architecture.md`, Failover.

**The wanted set** is the object-level wanted set of `architecture.md`,
Teardown by sweep — what the build phase would ensure for this plan, with
every object a provisioning deferral merely postpones left in it (a
deferred group's array, a provisioning leg's wrapper). It is read off the
plan's own level and
role flags, and each row is pinned against the ensure that creates it
rather than against any prose: the leg wrapper `CnLegName` and its
side-export connection under `wantLeg`; the md array (or the `CnGrpName`
linear of a `RedundNone` group) under `wantGrp` — a slice's group's and a
clone meta group's alike (CN12), the latter for as long as its clone is in
`clone_list`; the pool concats and thin
pool (`CnPoolMetaName`, `CnPoolDataName`, `CnPoolFinalName`), the
`CnThinDevName` thin volumes and the `CnRaid0Name` raid0 under `wantPool`;
the per-td `CnErrorName`, the `CnNsDevName` ns-dev with its nvmet
namespace, the host-facing subsystems, and the `CnXferFinalName` transfer
with its subsystem and namespace under `wantAny`; the `CnCloneFinalName`
dm-clone and the clone-source connection under `wantClone` — a flag that,
for this connection, decides only whether it is made (CN18): its removal
follows the
sweep's in-use test alone, whatever the role or level (CN19, CN21), so a
standby, or a cntlr at `SP_LEVEL_NO_CLONE`, keeps a connection while a
stored `clone_list` names it or a live dm-clone maps it. The raid0
sits with
the pool, not with `wantAny`, because at `SP_LEVEL_NO_THINPOOL` there is
no thin volume left to stripe over (CN19) — a standby keeps only what
that list gives it, which is what makes a primary-to-standby flip nothing
but a smaller wanted set.

The legs are every leg the plan builds: each group's `leg_list` and the
new legs of its repair, at every stage of the repair (CN10, CN12). An md
array is wanted only while every member is a wrapper of the legs of one
group the plan wants, so an array that holds an aborted repair's new leg
stays while the request still carries the repair, and the member
reconciliation takes that leg out (CN12). A retired
leg is no leg of any cntlr's request (`architecture.md`, Repair), so the
finish that retires a leg makes its wrapper and its connection unwanted
(CN21's L10), and an array that still held it would be unwanted and
stopped (CN21's L9). That is why the bad leg leaves md before its repair
can start (CN12).

**Pre-steps**: the transitions derived from the plan and the live tables
(`architecture.md`, Teardown by sweep, whose attribution and derivation
rules are what this implements). Pre-steps 2 and 3 exist so the layers
below them can remove anything at all, and run only on a pass whose
listings all answered (CN21). Pre-step 1 exists so that a namespace the
plan wants inaccessible, a transfer's included, is moved there before the
device under it is parked or demoted — by pre-step 2 or 3, or by the
build phase — and runs on every converge:

1. **ANA.** Every namespace of the plan whose desired "ana_grpid" is
   `AnaGrpIdInaccessible` — a suspended one, a standby's, a deferred one,
   one at `SP_LEVEL_DISABLE` (CN16), and every transfer namespace the
   same — is moved there first, probe-first. The loop is over the plan,
   not over the wanted set, and the difference is the whole of
   `SP_LEVEL_DISABLE`: `wantAny` is false there, so the wanted set holds
   no namespace and no subsystem at all, the chain takes the subsystems
   whole, and L1 writes no per-namespace "ana_grpid" before the rmdir.
   CN21's P0 moves every namespace of each unwanted subsystem, but only
   on a pass whose listings all answered, so this pre-step is that
   level's only move on a stopped sweep, and the one that comes before
   pre-steps 2 and 3 and the build. It is the old primary's first step of
   `architecture.md`, Failover, and it precedes the park below for the
   reason given there: the host is told to stop using the path before the
   path stops working. The move reads the namespace's group alone
   (`Nvmet.NsAnaGrpId`) and is tried even when that read does not answer:
   inaccessible is the safe direction. A move that fails is only logged,
   and no later step of the pass tries it again, short of P0 at
   `SP_LEVEL_DISABLE` on a pass that removes, or the move of every
   namespace of a subsystem that is not safe (CN33): the namespace stays
   in the group it had, over a ns-dev the same pass may park, as a
   demotion's does, whose IO then fails; its row reads `RES_STATUS_OK`
   with `RES_REASON_DIFFERS`, and the converge's own verdict names it
   (CN30), so the worker sends the `SyncupCntlr` again and its pre-step 1
   moves it. It is also the one pre-step a converge still runs when an
   unanswered listing has stopped its sweep (CN21): it removes nothing,
   and the build phase that follows parks ns-devs whether or not the sweep
   ran (CN16), so the move has to come first there too.
2. **Park of a planned ns-dev.** A `CnNsDevName` of the plan whose CN16
   backing is its td's `CnErrorName` (rules 0 to 4), or whose live table
   still maps a device this pass is about to remove, is reloaded onto
   that error device; a namespace whose td is not in the plan at all has
   no error device to park on and is skipped. The live table answers
   "does this namespace's previous td still exist?" with no memory, and
   it is also right for a device an interrupted pass left mapping
   something no plan ever described. An ns-dev whose rules want a serving
   device (CN16) — one still mapping a dm-clone the plan dropped, say —
   has its namespace moved to inaccessible before the reload, and the
   build moves it back in a pass in which its subsystem is safe (CN33)
   and that puts the ns-dev on that device, or finds it still serving
   there after a park whose load failed (CN18's hold);
   an ns-dev of rules 0 to 4 needs no move, since pre-step 1 has moved
   every namespace the plan wants inaccessible and rules 3 and 4 keep
   theirs optimized on purpose (CN16). The reload's own flushing suspend is
   what completes the in-flight host IO — the old primary's next step of
   `architecture.md`, Failover — and without it the removal below fails
   EBUSY behind a live ns-dev. The park creates its error device when it
   is missing, so it does not run at `SP_LEVEL_DISABLE`: the wanted set
   holds no dm-error there, and one created after the sweep's enumeration
   would be in no chain — the pass would remove the ns-dev parked on it,
   reply clean, and leave an unwanted device for the next read to find.
   Nothing is lost by skipping it: the wanted set holds no ns-dev at that
   level either, so P0 parks every one by its own live table (CN21),
   which needs no planned dm-error — where the td's is missing, it
   reloads the device onto an error table of its own size.
3. **Demote of an unserved transfer.** A transfer device
   (`CnXferFinalName`) this cntlr no longer
   serves (`xferServed` false in the plan) is reloaded onto an error table
   of its own size, so that it lets go of the origin td's raid0 (CN17) and
   L6 can remove that raid0.

A fourth park runs inside the chain rather than here, because its set is
the chain's own: every unwanted ns-dev and transfer device, whether or not
a plan names it — at `SP_LEVEL_DISABLE` the plan names them all and the
wanted set holds none of them. See CN21's P0.

A primary-to-standby flip is therefore nothing but "the desired set
shrank to the standby shape"; standby-to-primary is "it grew".
The CN's whole part in a migration is a leg's two-sided `side_list`
(CN10) and the path rows it reports for such a leg (CN28): the cntlr
request names no migration.

CN10. Legs (`leg.go`; every leg of every group of every slice in
`id_to_slice` and of the clone meta group of every clone in `clone_list`
(`architecture.md`, Terminology and object model), the new legs of the
group's repair included, at every stage of the repair (CN12), both roles;
a clone record without a group adds none). Per side
in the leg's `side_list`: `nvme connect` to the `SideToCnNqn` of the cluster,
sp, leg and this cn at the side's `nvme_tr_conf`, with the host NQN
`CnHostNqn` and the `dnagent.md` SH20 flags, the fast IO fail timeout
among them the request's `leg_fast_io_fail_tmo`, or
`DefaultNvmeFastIoFailTmo` for a request that carries none, as one from a
worker without the field does. A controller found connected is adopted as
it is, its timeout never read: the pool's is fixed at its create, and a
build before the setting connected with the default, which is what a pool
of that time resolves to. A side with `provisioned` false is skipped: the
dn exports nothing for it yet (`dnagent.md` DN9, DN10), so a connect
could only fail. Provisioned sides of the same
leg connect normally, which is what keeps a two-side migrating leg
serving while its destination side zeroes, and what connects every cntlr
to the destination once it is provisioned, before the migration's
cutover (`architecture.md`, Migration), save a primary's leg of an
md-raid1 group while its serving path is down (The cut of a migrating
leg's path, below). A leg all of whose sides are
unprovisioned is provisioning (CN9): no connection, no `CnLegName`
wrapper, no prober, and `leg_id_to_leg` reports `RES_STATUS_PROVISIONING`
(CN28). All sides of a leg share that one NQN, so the kernel merges them
into one multipath namespace (`architecture.md`, [D1]); the agent finds
its head device without udev by the **sysfs walk**, the listing of
"/sys/class/nvme-subsystem" and each entry's "subsysnqn", and the leg's
**lookup** in it: the entry whose "subsysnqn" matches the leg NQN, then
the single namespace entry inside that subsystem directory names the
device node; the controller entries inside it are the paths, each read
through its "address" and "state" under "/sys/class/nvme", and ANA state
exists only per path, never under the multipath head; a connecting path
keeps its last-known ANA state, which is why the availability test (CN12)
reads a path's "state" beside its "ana_state". The walk, never
nvme list-subsys, is the one source for every outbound connection's
state (CN11, CN12, CN18, CN28): that command emits no ANA state unless it
is given a namespace block device, and with one it answers an
all-inaccessible namespace with an empty subsystem list, indistinguishable
from "not connected". On top of the head the **leg wrapper** `CnLegName`,
a whole-device dm-linear over the leg's meta and data blocks that names
the head by the number in the head's "/sys/block/<name>/dev" (CN28) —
sizes come from the desired state, never from probing the device.

**Lookups share a walk.** A cntlr's read takes one walk, in its reading
(CN28), and makes all its lookups in it. A
converge takes one right before its sweep, and its lookups share it,
except that it walks again after a connect step that ran a connect
(below), and once more when a clone source's lookup reads no subsystem,
before it connects the source (CN18, step 1). The sweep's check that a
removed connection is gone reads that connection's entry of the walk its
pass took — its "subsysnqn" again, then its controllers — as a lookup
does, so a sweep walks once however many connections it checks (CN21). The
list of connections of a converge's sweep comes from the walk the
converge takes before it, and that of the verdict of a cntlr's read from
the reading's (CN21, CN30). Reason: a walk lists
the class directory and reads every entry's "subsysnqn", so a walk for
each lookup would cost a cntlr with many legs reads that grow with the
square of its leg count. A lookup reads the entry's "subsysnqn" again
just before it reads the entry's directory and controllers. An entry gone
since the walk, or one whose "subsysnqn" names another NQN at that read,
reads as no subsystem, as an absent "subsysnqn" does (below), and so even
beside another entry whose read failed: the walk found this NQN in this
entry, and the host keeps one subsystem per NQN (`architecture.md`,
[D1]). Reason: the walk
can be as old as the pass, and meanwhile the kernel can drop an entry and
give its number to a subsystem that another cntlr, or a dn agent on the
same machine, connects; without the check a converge could build a leg's
wrapper over another pool's namespace and write the group's data there.
The check costs one read per lookup. A connect step that ran a connect,
whether or not the connect worked, makes the converge walk again before
its next lookup, since the subsystem the connect made may hold the number
of an entry freed since the walk.

**The head is looked up again around its number.** A converge reads the
number its leg wrapper maps from "/sys/block/<name>/dev", by the head
name its last lookup of the leg found, and takes it only once one more
lookup of the leg, in the pass's walk and made after that read, finds
the same head (`legHeadNo`). A head that changed, or that lookup failing,
fails the leg for the pass, and the wrapper is left as it is. Reason: the
steps between the lookup and the wrapper's — the disconnect of a dead path
(below), and a primary's reads of its stale paths when no rescan of them
goes through, or the lookup after one fails, and so the view stays the
older one (The write cache of a leg's path, below) — can take seconds. A head's name holds its
subsystem's number ("nvme<subsystem>n<head>"), the number of the
subsystem's first controller, which the kernel frees with the subsystem
and gives to the next new controller; one that starts a new subsystem,
which another cntlr's converge, running beside this one, or a dn agent on
the same machine can connect meanwhile, can name that subsystem's head
as the leg's was named. A number read by the old name would be that head's,
and the wrapper would map another pool's leg. The lookup before the read
and the one after it bound the read of the name: the name must pass to
another subsystem and back to the leg between them to get past. A step
that creates or reloads the wrapper over the number is checked once more
once its table holds its devices and before any IO reaches it
(`takeCheckedStep`; `legHeadHolds`, `headHolds`): the leg's head must still
carry that name and the name that number. A create is checked once the
wrapper exists, before md gets it, and removed when the check fails. A
reload is split: the wrapper is suspended, the table loaded, checked while
it waits, and only then resumed live; when the check fails the waiting
table is dropped and the old one resumed (`Dm.Resume`), so md's IO never
reaches the other head. A check that fails, a lookup that does not answer
included, fails the leg for the pass, its row naming why, and the next pass
builds it again; a reload whose live table maps the number already, which
it held throughout, is not checked. Reason: the two lookups bound the
name, not the number up to the build, a few reads later in the step, and a
head that goes in that time frees its number, which the next new block
device can take; a loaded table holds its devices open, so the check
closes that window (CN18 checks a clone's source the same way). The second lookup is the
plain one, and it reads no path's write cache: the primary's write cache
step keeps the view it read that cache in. A wrapper that exists holds its
head open, so the kernel frees neither the head nor its subsystem; the
case is a leg with no wrapper yet, as at its first build or for a
repair's new leg, and a leg whose subsystem went and came back with a new
head, whose wrapper's reload the check covers. The read builds nothing,
and its number read (`wrapperStepOf`) takes no second lookup, nor does a
read's of a clone source (`cloneDmName`); a converge's build of a dm-clone
takes both (CN18, step 3).

**The connect step waits, briefly and boundedly, for what it has just
asked for.** A primary's connect to a new side can reach the disk node
before its export is linked into the port — the worker's sides-first hold
(`dnv-worker.md` RW14) makes that rarer, not impossible: the hold is
bounded, and a new side whose disk node refuses its first `SyncupSide`
(`dnagent.md` DN8) usually reports only after it, so the cntlrs go
without it — and a single re-read after a connect can equally come before
the kernel has added the head. Each converge pass — one `convergeCntlr`,
whether a `SyncupCntlr` or the startup reconcile runs it — gets one wait
budget,
`CnConnectPassBudget`, made at the start of that pass, shared by every
leg and by the clone sources of CN18, and never carried into another pass
or another cntlr. Exactly four things draw on it, the fourth a primary's
wait for a rescanned leg path's write cache (The write cache of a leg's
path, below). (1) Every failed
connect attempt, its dial and its `nvme connect` (below), is charged its
own elapsed time. (2) After a failed attempt at a provisioned side the
pass pauses `CnConnectRetryPause` and tries again — an in-pass retry — as
long as the budget still covers the pause. The error is not classified: a
disk node that has not linked the export into its port yet refuses the
dial at TCP, or, when the port already listens for another export,
rejects the connect with the same fabrics write error a permanently
rejected export gets; every failed attempt is a candidate until the
budget is gone. A dial of a disk node whose machine is down runs to its
timeout, spends the whole budget at once and so is never retried in the
pass (below). (3) After a
connect made in this pass, the subsystem is looked up again until its
multipath head is complete, as long as the budget covers the pause before
the next lookup: `nvme connect` returns once the controller is live and
only queues the namespace scan that adds the head, and the kernel adds the
head in steps — its directory, its "nsid", its "/sys/block" entry, then
what lets it be opened by its number, and its **ng device** last. The
wait counts the head complete only when a lookup picks the head and the
head's ng device is listed beside it. Reason: a head picked before that
can still lack the "/sys/block" entry its number is read from (CN28), or
not yet open by that number when the wrapper's table names it, and the
leg would fail for the pass on a head a few steps from done; the ng device
is the last step, and the lookup reads it from the listing it already
makes (`dnagent.md` SH20). The pause is `CnNsScanPause` while the lookup
picks no head, none listed or none whose "nsid" reads the one asked for,
and the far shorter `CnNsHeadPause` while it picks one whose ng device is
not listed yet. Reason: the steps left once the head is picked end well
inside one scan pause, and a pass that connects many legs needs the rest
of its budget for the heads not listed yet. The first of those lookups
walks again (above); each later one reads only the entry found, with the
check above, but walks again after a lookup that found no entry or whose
entry failed the check. Only this wait judges the ng device: a subsystem
that was already connected is judged on its one read, whether it has no
head — a leg whose only path is ANA inaccessible never gets one — or a
head whose ng device is not listed. Reason: a head that never gets an ng device, as
on a kernel that makes none, then costs at most what is left of the budget
of the pass that connected it, and is used as it is, never failed for the
missing sign. A pause starts only while it fits in what is left, and a
failed attempt is charged after it has run, so a retried attempt that runs
long can overdraw the budget; the dial bounds the first attempt at an
address that does not answer, and nothing bounds a connect to an address
that does (Known limits).
Once the budget is spent the pass behaves exactly as it does without one:
every attempt it makes is made once, the first that fails still ends its
leg's converge (the leg's other unconnected sides wait for a later pass), a
leg that did not connect, or whose head did not appear, fails with the
same error, and a head that is picked but not complete is used as it is:
its number is read and the wrapper is created, and a failure of either
fails the leg with its own error. A head wait that the budget stops writes
one record naming the subsystem, the head it picked, if any, and the
pauses it took of each kind. Reason: a leg row that reads that the head's
block device is not there can then be the budget's kept case, and the
record in the same pass tells it from a wait that ended too early. The
waiting is part of a converge, which holds the cntlr's object lock and
keeps the cntlr's reads off while it runs (CN1; `dnagent.md` SH30), so
the cntlr's observation ages for as long as the pass waits; that is why
the budget is one per pass and not one per leg.

**A connect attempt takes a place and dials the address first.** Each
attempt, at a leg's side or at a clone source's endpoint (CN18), takes one
of the agent's `connectConcurrency` connect places, which every cntlr's
pass shares, before it takes any `OsClient` slot, and gives it back when
the attempt ends. The wait for a place takes no lock and no `OsClient`
slot and draws nothing on the budget: it is no failed attempt. Holding
the place, the attempt dials the side's address — a TCP connect, in the
agent's own process, to the address and service id of the side's
`nvme_tr_conf` (`NvmeHost.Dial`; `osclient.md`, DialTcp) — with the
timeout `CnConnectDialTimeout`, and runs `nvme connect` only once the dial
has answered. Reason: the kernel runs one fabrics connect at a time on the
machine; an `nvme connect` to an address whose SYNs go unanswered holds
that turn for about three seconds, and a connect that waits for the turn
cannot be killed, so every other connect of the machine, another cntlr's,
a dn agent's or a host's, waits behind it. The dial meets such an address
in the agent's own process and takes no turn of the kernel's. Places
beyond one only queue in the kernel, each holding an `OsClient` slot;
more than one leaves room for a dial to an address that does not answer
beside the connects to live ones. The timeout is built from the budget,
half as much again, so a dial outlives one lost SYN, which Linux sends
again after a second. A dial the address refuses — a port that does not
listen yet — is a failed attempt, tried again within the budget as a
failed connect is. A dial that times out spends the whole budget at once,
save in a clone source's first round of tries, which draws on no budget
(CN18 step 1), and the pass marks its address dead in the pass's plan: every later
attempt of the pass at that address, at another leg's side or at a clone
source's endpoint, fails at once with the dial's error, and takes no
place, dials nothing and draws nothing. So a disk node whose machine is
down costs a pass at most one dial timeout, whatever the count of its
sides the pass tries to connect, and each such leg reads
`RES_STATUS_ERROR` with the dial's text; a leg that still holds its
controller to that node, connecting, is not dialled (Known limits). The
mark goes with the plan: the next pass dials again. Only a `DialTransport`
side is dialled; a side of another transport, which only a record stored
before the gateway took TCP alone can carry (`architecture.md`, Common
validation), is connected with no dial.

**No converge in the background.** A connect failure marks that leg
`RES_STATUS_ERROR`, and nothing in the agent runs the converge again by
itself: a cntlr converges only in a `SyncupCntlr` and in the startup
reconcile (CN2). The RPC itself retries a connect, or waits for its head,
only as far as the pass's budget allows. What a pass leaves undone is run
again by the converge of the `SyncupCntlr` the worker re-sends on a
round that answers a code that is not zero (`dnv-worker.md` RW4), and a
cntlr's verdict names what a converge would act on, as far as a read can
test it (CN30; Known limits lists where it names a state no converge
cures, or withholds a name). The converge's own reply names the rows its
build left not as wanted: a failed step of an export, an ns-dev, an ANA
move, a transfer device, a leg's wrapper, a `RedundNone` group's dm-linear
or a dm-clone, among them. A read names those rows too and, beside them,
what only a read sees: the sides and clone source endpoints with no
controller (below; CN18), a migrating leg's path to cut (The cut of a
migrating leg's path, below), the md members to fail early, put back, add
or remove, a broken or inactive array to assemble again, an absent array the assembly
would start, a forced start a converge would carry through or the stop of
an array it begins with, and an md check a converge would start, stop or
adopt (CN12), the forced-start marks of a held request that does not count
as delivered (CN8), and an uncreated
snapshot whose create message the pre-pass would send (CN14). Some states
no converge cures are named by nothing and cost nothing: a late member
whose controller the kernel keeps reconnecting, once the early fail has
failed it where md held it in sync (CN12, The early fail: one name and one
`SyncupCntlr` that runs `mdadm --fail`), a disconnect of the leg's
subsystem still in flight (its sides are named once it ends, below), a
read that did not answer (the next read judges again). Others are named
on every read and cost one `SyncupCntlr` every second round at most, such
as a side whose controller is gone and whose connect keeps failing (Known
limits). Reason: a converge holds the cntlr's object lock and keeps the
cntlr's reads off while it runs (CN1; `dnagent.md` SH30); run again on a
timer for a state no converge cures, such as a late leg whose disk node is
dead, it would spend commands and age the cntlr's observation for as long
as the state lasts, while the worker's re-send already brings a converge
for every name, at the pace of its rounds (`dnv-worker.md` RW12). A name
only a read gives brings a converge on every second round at most
(`dnv-worker.md` RW4 step 5); a row both channels name brings one on every
round while a converge keeps failing on it (Known limits).

Only a converge connects a side, and the worker brings one on a reply's
code or a new revision, never on a row (`dnv-worker.md` RW4). A
controller the kernel deleted — after a reconnect nvmet refused with DNR,
or lost to a CN reboot — therefore stays gone until a converge runs, so a
cntlr's read names each side the converge would connect (CN30; on a
primary, a one-sided leg's once its row stops reading `OK`): the
provisioned sides of a wanted leg that the leg's subsystem holds no
controller for, in any state, where no controller's address read failed to
answer, save on a primary the sides of a migrating leg of an md-raid1
group whose serving path is down (`sidesToConnect`, the connect step's own
test; The cut of a migrating leg's path, below).

**The wrapper name.** Only a converge builds a leg's wrapper too, so a
cntlr's read names the wrapper (CN30) while a converge would create,
reload or resume it (`wrapperName`): a wanted leg that is not
provisioning, whose subsystem no sweep is disconnecting and whose lookup
answered with every controller's "address" known and a multipath namespace
head, has a wrapper that is missing, is not the leg's whole-size dm-linear
over that head's number, is read-only, or is suspended. The read makes the
converge's own steps up to the wrapper's and takes none (`wrapperStepOf`):
the check of the lookup before the wrapper step (`wrapperUnder`), the
head's number from its "/sys/block/<name>/dev", and the step the wrapper's
shape against the dm-linear over that number decides (`dmSingleStep`), the
wrapper read from the reading with its read-only flag. That is at most one
file read in the agent's own process for each leg the read's leg loop
looks up, and none where the lookup has no head or a controller whose
address is unknown (CN28). So a lookup the converge fails the leg on names
nothing, and neither does a number read that fails, the head's
"/sys/block" entry not there included, nor a read that did not answer. A
connect the converge makes before the wrapper step, of a side with no
controller, can still fail and leave the wrapper as it is; that side's own
name covers it (above). A converge whose create, reload or resume of the
wrapper fails names the wrapper in its own verdict too. The read takes the
lookup the sides with no controller take, so a primary's one-sided leg
whose row reads `OK` takes none: its wrapper reads as the leg's whole-size
dm-linear, there and resumed, since the row reads the wrapper before the
prober, and its last probe wrote through it, so the wrapper is writable
and the head it maps serves. Reason: only a converge builds the wrapper,
and the worker brings a converge on a code, never on a row
(`dnv-worker.md` RW4), so without the name a standby's leg, a repair's new
leg or a clone meta group's leg whose head completed after the converge's
wait, or whose wrapper step failed, reads code zero; and so does a leg
whose wrapper still maps the number of a head the kernel replaced after
the leg's last controller went, when the converge that connected the leg
again stopped before the wrapper step.

**A read-only device is made writable.** A converge that reloads a device
of the cntlr because it reads read-only — a leg wrapper or another device
it takes through `ensureDmSingle` (a thin pool, a thin volume, a raid0, a
dm-error or a transfer device), a `RedundNone` group's dm-linear, a pool
concat (CN13) or an ns-dev (CN16) — reloads it onto the table it wants and
then clears the block layer's read-only flag of the device with
`blockdev --setrw` (`Dm.SetWritable`; `dmStepReloadWritable` is the step
of `ensureDmSingle` and of the group's dm-linear). A dm-clone is not
reloaded for the flag, and no read names it for the flag (CN18 step 3).
The clear is part of the device's step, so a clear that fails fails the
step. For a wrapper and a group's dm-linear both channels then name the
device: the converge's reply with blockdev's error, the read "differs:
read-only" (CN30). The rows of every other device listed — a thin pool, a
thin volume, a raid0, a dm-error, a transfer device, a pool concat and an
ns-dev — do not read the flag (CN28), so a failed clear there is the
converge's row alone: its reply names the row with blockdev's error, the
read after it names nothing, and the worker's re-send on the round that
answers from the converge's observation tries the clear again, after a
reload of the device. A concat whose clear failed is there, resumed and
on its table, so the slice goes on to its pool; on any other device a
failed clear fails the device's step, an ns-dev's as CN16 says. The cost
lasts only while blockdev keeps failing on a device that is there, a
fault of the node. Reason: dmsetup reads a device read-only while either
its table's mode or the block layer's own flag of the device says so, and
a reload of a read-write table clears only the first. In the lab on kernel
7.0.0-42, after `blockdev --setro` a read-write reload, suspend and resume
left the device read-only and a dd write to it failed with EPERM, and only
`blockdev --setrw` cleared the flag; a reload with `--readonly` set the
mode, and a read-write reload cleared it. dnv never makes a device
read-only ([D11]); an operator's `blockdev --setro` does, and without the
clear the read's name of such a device would bring a converge on every
second round that cures nothing.

**Dead paths**: a controller of the leg NQN whose traddr and trsvcid
match no desired side (the source side after `FinishMigration` — its
controller died with DNR and will never reconnect) is disconnected by
device (`NvmeHost.DisconnectDevice`), never by NQN. A controller whose
"address" read did not answer — any error but ENOENT, such as the soft
timeout spent waiting for an `OsClient` slot, which stalled sysfs reads
can hold — is unknown, never unwanted: it may be a desired side's live
path as easily as a dead one. It is never taken for a dead path; while
the pass's first read of the subsystem shows one, no side of the leg is
connected, since it may be that side's; and the leg's converge fails for
the pass — `RES_STATUS_ERROR` naming the read. No read names a side of
the leg while such a controller stands (CN30), and the first read whose
address reads answer judges the leg again. An absent "address" is an answer: a fabrics controller has one for
as long as its device exists, and its subsystem keeps listing it after
the device was deleted, until the last reference to it drops. Such a
controller is gone, no side's path: it is not unknown and never taken
for a dead path, and a side it alone served reads unconnected and is
connected again. The walk and the lookup are read the same way. A
listing of "/sys/class/nvme-subsystem" that did not answer, or a
walk's "subsysnqn" read that failed — any error but ENOENT — on an entry
while no other entry names the leg's NQN, leaves the pass not knowing
whether the leg is connected, and so does the lookup's own "subsysnqn"
read failing that way; a listing of the matching entry's own directory
that fails, whatever the failure, leaves its controllers and namespace
unread; and a read of the namespace's "nsid" with no node picked, of a
controller's "state", a listing of its directory, or a read of a path's
"ana_state", that did not answer leaves the namespace or the path unknown,
where taken as absent it would fail the leg with no multipath namespace,
read a live path as not live or an optimized one as having no ANA state.
Unlike an "address" read, which marks its own controller unknown (above),
such a read fails the lookup for every side of the leg. In each case the
lookup fails naming the read, a lookup in the head wait after a connect
included, which ends the wait, and the leg's converge fails
with it for the pass — `RES_STATUS_ERROR` naming the read, and a read
whose lookup does not answer names nothing for the leg — connecting
nothing on that answer. A
"/sys/class/nvme-subsystem" that answers absent is an answer, no
subsystem at all (nvme-core creates it when it loads, and a host holds no
fabrics controller before it has), and so is an absent "subsysnqn", a
subsystem gone since the listing. An entry whose "subsysnqn" names the
leg's NQN is the answer even beside one whose read failed: the host keeps
every controller of one NQN in the one subsystem (`architecture.md`,
[D1]). CN18's source step reads its source through the same lookup, and
the CN28 rows that come from it — a standby's leg, a clone's target —
read `ERROR` naming the read too.

**The write cache of a leg's path.** A leg path reads the write cache its
controller node read at its last scan of the side's namespace
(`architecture.md`, The write cache a path reads). On a primary, the leg's
first lookup of a converge reads it beside each path's ANA state
(`lookupSubsysOf` with the write cache asked for, as `lookupLegWcache`
does for the later lookups), and the leg's step asks, after the connect and before
the wrapper's step, the target of each live, optimized controller whose
path reads "write through" what it reports now (`NvmeHost.NsWriteCache`); a
path that reads "write back" is not asked: it sends flushes, and a target
with no write cache completes them at once. An answer that does not come,
or a command the target fails, leaves its path unjudged, logged at Info. A
leg whose path the pass connects or cuts is looked up again without the
write cache (`awaitNsHead`, `lookupSubsys`), so none of its paths is asked
in that pass: a path the pass connected read its target's setting at its
connect, and the leg's other paths are asked at a later converge, or by a
read while the leg carries a mark (below). A
path whose target reports a write cache is stale: the step writes its
controller's `rescan_controller` (`NvmeHost.Rescan`) and, for each rescan
written, looks the leg up again, after up to `common.CnRescanPauses`
`common.CnRescanPause` steps drawn from the pass's wait budget, until those
paths and the leg's multipath head read "write back". Reason: a leg's
wrapper takes the head's write cache only at a load, and md's array takes
no setting of its members, so the scan comes before the arrays start; the
cap keeps one leg whose rescan does not take from spending the budget the
pass's other legs need. The wrapper's step follows, and a wrapper as wanted
that reads "write through" over a head that reads "write back" is loaded
again. Then the leg's mark is set (`cntlrState.wcStale`, `markLegWcache`):
stale while a path or the wrapper still is, watched while a live path of
the leg is not optimized, and dropped otherwise. A stale leg's row reads
error whatever its probe says, which the worker counts as any error row of
a leg (`dnv-worker.md` HL2), so a leg whose flushes keep stopping at a path
gets the leg repair its threshold brings; and the verdict names its
wrapper, so the worker sends the syncup again (CN30). A cntlr's read looks
again at each marked leg, its paths' targets asked and its wrapper read,
sets the mark again, and names the wrapper while the leg is stale and the
lookup answered: a lookup that does not answer stops the converge's step
too. The watch is for a path a disk node opens with no converge of the
cntlr: a migration's new side at its cutover, whose dm-clone reports a
write cache whatever the disk's, and a new primary's path opened after its
converge. A read asks no target of a leg with no mark: its paths are open
over devices that report the write cache they will keep. A standby asks
nothing, and its paths are read with no write cache: its disk nodes serve
it from dm-errors that report the disk's write cache (`dnagent.md` DN10),
and a failover's converge reads them.

**The cut of a migrating leg's path.** On a primary, a leg with two sides
— a migration's — of an md-raid1 group, one of whose paths is down (its
controller "connecting", as the kernel's reconnect loop leaves a path
whose disk node stopped answering, or "dead"; a "resetting" one is not
yet down, and a "deleting" one is on its way out) while every live path of
the leg reads ANA inaccessible gets its live paths disconnected by device
(`pathsToCut`), and nothing while a controller's "address" read did not
answer, as for the connect (above). A path watcher does it, one per leg
with two sides of an md-raid1 group on a primary, while the leg is not
provisioning and the level builds legs: a goroutine each converge starts
and stops from its plan alone, before its sweep (`keepPathWatchers`), as
it trims the probers, that looks the leg
up in a walk of its own every probe interval (CN11) and takes no lock,
since a converge can wait for the cntlr's object lock (CN1) behind a read
whose status read of the leg's own pool waits behind a commit that waits
on the leg (CN28, The reading; `dnagent.md` SH17); the converge
makes the same cut on its pass, and a cntlr's read names each path it
would cut (CN30). A path is cut by one cutter at a time: a cut registry
holds the path, by the leg's NQN, the path's address and the controller's
device, while its lookup and its disconnect run (`cutPath`), and a second
cutter that meets the path in it passes over it and does not wait, so each
cut is made and logged once, and a cutter that comes after finds the
controller gone in its own lookup. A converge that passed over reports the
path as its own lookup then reads it, which can still read live until the
kernel's delete; a cut in hand that fails leaves the path to the next
converge or watcher tick. Each cut is logged (`leg path cut`, or `cutting a leg
path failed`, which the next tick or converge tries again). The converge
connects no side of such a leg while its serving path is down — a down
path whose last ANA state, which a down controller keeps, read anything
but inaccessible (`sidesToConnect`) — since the other side's path would
come up inaccessible and be cut again; a down path that last read
inaccessible was not serving when it went down, so the other side is
connected as usual. The test reads the
node alone, and nothing is remembered. Reason: the kernel counts a live
inaccessible path as one IO may still go to, so with the serving path down
a write to the leg waits without limit, md never fails the member and the
group's writes stop; with the live path cut, once the down path's fast IO
fail time has passed, a write fails at once, md fails the member and the
write completes on the group's other legs (seen in the lab on the 7.0
kernel; by its source, the kernel stops counting such a path from 7.4). The leg then behaves
as a leg with one path, whose death md and the leg probe already handle,
and the worker's leg repair ends its migration in its safe direction
before it repairs it, or waits, logged, after a cutover whose copy is not
whole (`dnv-worker.md` AR8). One rule covers the case before the cutover
(the source serves, the destination's path is inaccessible) and after it
(the destination serves). The cut is made only while md holds another
member of the group in sync, read from sysfs just before it
(`otherMemberInSync`): md fails the cut leg's member, and with no other
member in sync the cut would end the wait in an IO error on the array's
last member, where waiting lets the write complete once the disk node
returns, unless leg repair ends the migration first (`dnv-worker.md`
AR8): that end keeps the serving side, so the path to the side that
leaves goes, by its disk node's removal of the export or the converge's
disconnect (`NvmeHost.DisconnectDevice`), and the write fails then, as
the cut would have, and md marks the array broken (CN29); after a
cutover whose copy is not whole it ends nothing, and the write waits on.
Leg repair acts only once the primary reports the leg's stalled probe
(CN11), which a read whose status read waits behind a commit of the
slice's pool that waits on the leg does not report (`architecture.md`,
Known limits). Not on a standby, which holds no array, so
nothing of it waits, and whose two paths keep it ready for a promotion;
not for a group that is not md-raid1, which has no other leg to take the
write, so a cut would turn the wait into IO errors to the hosts; not while
a live path reads anything but inaccessible; and not in the migration's
gap, both paths live and inaccessible. A cut before the cutover also holds
the cutover back, which waits for the primary's live path to the
destination (`dnv-worker.md` RW18): a destination cannot copy from a dead
source.

**The disconnect registry.** The CN21 sweep's `nvme disconnect` —
`--nqn` for L10's legs, L5's clone sources and the node-level pass's
unowned transfer connections, `--device` for each controller of this cn's
host NQN of the node-level pass's other unowned clone sources (CN21) —
is never run inline: when the target vanishes mid-delete the kernel cannot
enter error recovery on a DELETING controller, the controller's shutdown
command waits out the admin timeout, and `nvme disconnect` waits with it
in an uninterruptible write that no signal of `dnagent.md` SH15 ends.
Inline, that would hold the converge, and the cntlr's object lock with
it, for the whole timeout: no read of the cntlr would run meanwhile
(CN1), so its observation would age that long and could become too old
(`dnv-worker.md` HL7), and the worker's `SyncupCntlr` would run into its
own deadline. So the pass probes the
connection under its locks and nothing more: one with no controller is
gone; one the probe could not read is a leftover and nothing is issued for
it; one with a controller is a leftover of that pass, which sets its
disconnect going — unless one already runs — from a goroutine on `rootCtx`
that carries the pass's trace id, or a fresh one when the pass had none,
and takes none of the CN1 locks. A later pass's probe is what finds it
gone. At most `disconnectConcurrency` of these disconnects — a fixed
fraction of `DefaultOsClientLimit` — run at once; the rest wait for a
slot and stay registered while they wait.
Uncapped, one L10 of many legs or one pool drain would set them all going
together, and each delete a vanished target stalls holds an `OsClient`
slot for the admin timeout — enough of them, and the node's converges and
reads are refused a slot at the soft timeout and report `ERROR` rows on
healthy objects. The registry is a server-wide set of subsystem
NQNs under the leaf mutex, and it is bookkeeping of work in progress,
never memory of work that failed: an entry lives exactly as long as its
goroutine, and it is read for two things. A later pass issues no second
disconnect of a subsystem whose first one is still running or waiting for
a slot. And the connect steps read it too: a converge that wants a
subsystem whose disconnect is still in flight neither adopts nor connects
it — the controller it would adopt is about to be deleted under it, and
one connected beside it could go with it, the disconnect being by NQN — so
the step fails. A disconnect by controller is registered under its
subsystem's NQN as well, and runs its controllers one after another on
one slot, each read again right before its disconnect (CN21). Once the goroutine has gone, a read names each side and
each clone source endpoint the subsystem holds no controller for (CN30),
and the converge of the worker's re-send reads the subsystem afresh and
connects whatever is missing. The CN28 probe asks the same question: while the disconnect is in
flight it reports the leg's row, or the clone's target row, `ERROR` with
the converge's own details, and reads that clone's source as not ready,
as the converge does (CN18) — so the two channels neither flip those
rows, and their epochs, against each other nor disagree on how far the
clone got. Whether a connection is
left over is never read from the registry, only off the node — so a
disconnect that failed is issued again by the next pass that still finds
the controller. The goroutine is not joined at exit (`dnagent.md` SH27).
The dead-path `nvme disconnect --device` above is the build's, not the
sweep's, and runs in the pass, so it can still meet the same wait under
the object lock (Known limits). `Side.err_epoch` is control-plane
bookkeeping and is ignored.

CN11. Leg health probes (`healthcheck.go`; `architecture.md`, [D6], and
Group on-leg layout: meta region, data region, health block). Only the
primary runs the block probe, and only for legs that are not provisioning
(CN9 — an unprovisioned leg has no connection to probe): a standby's path
deliberately exports dm-error (`architecture.md`, Disk node), so block IO
through it can never succeed. Per connected leg, a clone meta group's
included (CN10), the agent keeps one prober goroutine (no locks, CN1):
every `CnLegProbeInterval` it writes the health block — the last
`LegHealthBlockSize` bytes of the meta region, through the leg wrapper,
with the payload `LegHealthMagic`, the `cn_id` and a nanosecond
timestamp, via `LegProbeIO`'s write half — and
reads it back with its direct read half (O_DIRECT), never interpreting
the content. Both halves are issued as direct syscalls, outside the
`OsClient` and its semaphore, and each logs its own record (`log.md`, OS
commands and file IO) on the prober's fresh per-attempt trace id (CN2).
The loop is single-flight: a blocked IO simply delays the next round.
Probers publish since when an attempt has been in flight, whether any
has completed, the last error and how many completed rounds in a row
failed, which a round that succeeds sets to zero. Each also keeps, in
memory, the times of its last completed round — when it began, how long
its write half took (a buffered write and an fsync), how long its read
half took, which runs only after a write that succeeded — and when its
last round that succeeded ended; each half's record carries its own time
too (`log.md`, OS commands and file IO). Only an inspect read reports the
times (CN23), and no health rule reads them (Known limits). The member
reconciliation reads that count, plus one for a round in flight longer
than `CnLegProbeStallSeconds`, which a failed end of that round then does
not count again, and takes a leg at `deadLegRounds` or more that is not
available as dead (CN12, The early fail). The CN28 probe reports, per leg: an
attempt in flight longer than `CnLegProbeStallSeconds` ⇒
`RES_STATUS_ERROR` "health probe stalled"; else the last completed
outcome; before any completion — or before a prober is registered — ⇒
`RES_STATUS_PENDING` "health probe pending" when the wrapper exists.
`PENDING` rather than `OK` there, because an `OK` clears `Leg.err_epoch`:
a dead leg's would be cleared at every promotion, whose probers start
over, a repair's new leg's among them, whose health epoch the worker's leg
repair reads (`dnv-worker.md` HL2, AR8). For a registered prober the
window is one `CnLegProbeInterval` tick plus the probe itself, and a fresh
wrapper, a promotion and an agent restart each open it. A primary's
converge whose step of a leg fails (CN10) — a lookup that did not answer,
a refused connect, a head number read that failed — registers the leg's
prober all the same when the leg has none, no sweep is disconnecting its
subsystem, and its wrapper is there as the leg's whole-size dm-linear,
resumed and writable (`keepLegProber`). Reason: the prober needs only the
wrapper's path, takes no lock and needs no converge, while a leg with no
prober reads `PENDING` until a converge registers one; no read names a
leg whose lookup or head number read did not answer, and a converge that
a refused side's name brings (CN30) fails again at the same connect, so
after a restart no converge would register the prober before a new
revision; a wrapper over a head the kernel replaced fails its probe, which
is the leg's truth, and a read names that wrapper once a lookup answers
(CN10, The wrapper name). A wrapper that is absent, of another shape,
suspended or read-only gets no prober: a probe through it fails or hangs
for a reason the leg's paths do not have, and the early fail would count
it. A pass whose read of the wrapper did not answer either starts none;
where the leg's lookup or its head number's read did not answer too, no
read names such a leg, so it reads `PENDING` until a converge something
else brings (Known limits). Each failing converge marks the leg
`RES_STATUS_ERROR`. A standby reports the transport probe instead: the
sysfs walk (CN10) shows a live controller per desired (provisioned) side
and, for a leg with exactly one desired side, an "ana_state" of optimized
or non-optimized — non-optimized is a standby path's designed steady state
(the DN grants the optimized group to the primary CN alone) and optimized
the pre-promote window after the DN's flip, while inaccessible, or any
state the DN never sets, cannot serve a promote and reports
`RES_STATUS_ERROR`. A leg whose `side_list` holds two sides (a migration,
CN10) is checked for liveness only: its ANA is wrong-by-design for the
hydration and the phase is the DN's knowledge, not this CN's. Probers
start when the leg converges, or as above after a step of it that failed,
and are cancelled by the first converge
whose plan no longer probes their leg — every converge trims them before
its sweep, whether or not the sweep's descent reaches the legs (CN21) —
or when the cntlr is dropped (CN7); a goroutine wedged in D state on its leg is
released when the IO ends (`osclient.md`, Exported raw helpers and the probe-IO
carve-out): for a leg the sweep removes, at the latest by the teardown's own
disconnect, which deletes every controller of the leg's NQN and so errors its
queued IO; after a flip to standby, or on a disabled primary, the leg stays and
only the IO's own end releases it; until then it is accepted as unreclaimable.
Because that wedged probe still holds an open fd on the leg wrapper after its
cancel, CN21's L10 order is: set the leg's disconnect going, then remove the
wrapper — a `dmsetup remove` fails EBUSY until the disconnect, which runs off
the pass (CN10), has errored the queued IO, so such a wrapper normally goes on
a later pass. The cancel itself comes before L10: in the converge's trim ahead
of its sweep, or, for a cntlr that is forgotten, in the drop step that precedes
the node-level sweep (CN7, CN2). Cancellation is never a join — the direct read
is uninterruptible, so waiting for it would hang shutdown forever (Leg-probe IO
leaves the `OsClient`; `dnagent.md` SH27). A wedged prober costs nothing else:
it holds no lock (CN1) and no `OsClient` slot.

CN12. Groups (`md.go`; primary only — a standby has none,
`architecture.md`, Standby cntlr). The groups are those of every slice and
the clone meta group of every clone in `clone_list` (`architecture.md`,
Terminology and object model). Every rule here holds for a clone meta
group as for a slice's group, its md names aside: its array takes their
clone form (`CnCloneMdDevName`, `CnCloneMdArrayName`; `architecture.md`, md
names), since a slice's md names carry the group's place in its slice.
Reason: the group has legs, an array and a repair as a slice's group has, and
one set of rules for both is one set to get right. A clone meta group is
in no concat (CN13): its device is the metadata device of its clone's
dm-clone (CN18).

* `RedundNone`: the group device is `CnGrpName`, a dm-linear over the
  single leg wrapper at the data region's offset and of the data region's
  length, created or reloaded only while that leg is available (below).
* `RedundMdRaid1`: an md-raid1 array under `CnMdDevName` (the version-1.2
  superblock format, The superblock format, below; `--name` is
  `CnMdArrayName`, an internal bitmap with its chunk from
  `bitmap_chunk_block_cnt` and the block size, the data offset from
  `meta_blocks` and the block size, every member `--failfast`,
  `--homehost any`), whose members are the leg wrappers of `leg_list`,
  and those of an open repair's new legs once the repair's add has run
  (A group's repair, below). Every member carries md's failfast flag, from
  its create or its add, so that an IO error on a member fails that member
  at once, with no retry; a read error in md's own check does not fail it
  (The md check). Reason: a
  disk node that stays connected but never completes IO then costs the
  array that member instead of hanging the whole array; the fast IO fail
  timeout every connection is made with (`dnagent.md` SH20) covers only a
  path whose controller is lost. The flag also lets a short fault fail a
  member, such as an IO that reaches a migration's source in the moment
  after its export turns inaccessible (`architecture.md`, Known limits),
  and the member reconciliation (below) puts such a member back, unless
  the in-sync guard (below) holds over the array. Assembly
  is the step of `architecture.md`, Failover, that makes every group
  available; its cases are these, decided by the superblock read of
  each available member (The superblock read, below), and of each available
  new leg of an open repair beside them (A group's repair, below). A
  superblock read that failed or did not answer ends the assembly for the
  pass, the group's error: with no answer the pass cannot tell case 1 from
  case 2, and guessing case 1 creates over live data.
  1. No member has a superblock, nor any such new leg ⇒ `mdadm --create` with
     `--run --assume-clean` over the `leg_list` members alone (a create
     killed between its superblock writes is What a killed mdadm means,
     below) —
     but only when every `leg_list` member is available and was read:
     with any member missing, the group is simply unavailable this pass
     ("only k of n legs available and none carries a superblock"),
     because creating over a subset would mint a fresh array while an
     absent leg may carry the real one. Never for a group whose array has
     run (`Group.array_made`, which the sp worker sets from the first
     report that reads the group's row `OK`, `dnv-worker.md` AR15): its
     legs that carry no
     superblock were zeroed by a forced start that ended before its
     assembly or before each one's add, and hold data, so the converge
     reads the group's row `ERROR` ("has run before") and a read reads it
     `MISSING`, no array running. A read names nothing for the refusal,
     whose dry run meets it too (CN30), until a leg with a superblock
     serves, which case 2 takes and the read then names, or which an
     operator's forced start names, since a start from a leg with no
     superblock is refused (`architecture.md`, Known limits). Nor while the `CnMdDevName` node
     already resolves to a device (`Md.NameInUse`, an `lsblk` of the node,
     which reads no member; one that did not answer is an error that
     refuses the create this pass, like a superblock read that did not
     answer above): the
     array is found by its members (below), so one that runs under the
     group's name holding none of the wrappers the group keeps (its
     `leg_list` wrappers and its open repair's new legs) reads as absent,
     and with legs that carry no superblock it reaches case 1, where a
     create would put a second array under the name mdadm gives the
     group's array ("an array runs under … holding none of the group's
     legs"). The guard keeps that second array from being
     created; the pool's concat finds the group's array by its legs as
     well (below), never by that name. The guard errs only towards
     refusing, and a false refusal
     needs a stale node of this very name — which, short of the case the
     guard exists for and of the members a forced start zeroed, a group
     whose legs carry no superblock has never had an array to leave.
     `--assume-clean` is correct here, the flag above keeping out a group
     whose members a forced start (below) zeroed, short of a group whose
     array broke before the first report that read it running
     (`architecture.md`, Known limits): a side
     is never
     exported before the provisioning protocol has written zeros over at
     least its meta region and its first data block and the side's
     `provisioned` flag has opened the gate (`architecture.md`, Side
     provisioning protocol), ids are never reused, and the agent zeroes a
     leg's superblock only in the forced start and the recopy — so a
     superblock-free leg is
     otherwise a freshly provisioned side (a host's md superblock of
     another format at a fresh leg's end is no superblock here, The
     superblock format, below).
     The rest of a data leg's data
     region is never zeroed, and the members need not agree there:
     dm-thin writes a block whole before a host can read any of it
     (`architecture.md`, [D15]; CN13), so nothing dnv builds on the array
     reads a block of it before writing it through the array, and the
     first data block, which the node's udev, partition scan and LVM
     activation read when the array appears, is zeroed on every member.
     A clone meta group's legs are zeroed as a data group's are, and the
     same holds for the dm-clone over its array (CN18): it finds the
     zeroed first data block, where its superblock goes, formats its
     metadata there, and reads only metadata blocks it has written
     through the array.
  2. Some have one ⇒ `mdadm --assemble` with those of one identity, the new
     legs after the `leg_list` members; then the sysfs read of the array
     (below) and `--add --failfast` any available `leg_list` member the
     array left out, other than an open repair's bad leg, under the add's
     identity check (Member reconciliation, below), and a repair's new leg
     under its add's conditions (A group's repair, below). Freshly
     provisioned additions and stale-metadata re-adds both land here; with a
     single available member mdadm itself decides whether a degraded start
     is safe, and a refusal leaves the group `RES_STATUS_ERROR`. The
     identity is that of the first of three sets, in order of trust, in
     which a candidate carries a superblock: the `leg_list` legs other than
     a bad leg of the group's repair, then the open repair's new legs, then
     the repair's bad leg, at any stage of the repair, an ABORTED one's
     included. A member of another identity is not handed to mdadm. Two
     identities inside that first set are the group's error, which no read
     names, and every leg of that set that carries a superblock reads
     `RES_REASON_IDENTITY_UNDECIDED` on its row, the row's status and
     details kept, on the converge whose assembly meets them and on a read
     of the absent array (`absentArrayNamed`): the agent cannot decide which
     identity is current, so a repair that replaces such a leg rests on the
     operator's judgement alone, which `CreateRepair` asks for with its
     `force_undecided` while the primary's latest report names that reason
     (`architecture.md`, Repairs, A leg of another identity; Known
     limits). The operator ends it with a forced start, which names the
     leg to start from, or with a repair whose bad leg is the leg of the
     identity not wanted, which moves that leg to the last set and, taken
     for that reason, keeps its data at the finish; a report that does not
     name the reason leaves the record's answer (Known limits). Reason:
     mdadm refuses an assembly handed members of two identities, in any
     order (`cnagent_integtest.md`, Lab facts), as a forced start leaves
     them when it starts the array from one leg under a new identity while
     the repair's bad leg keeps the old one, or a taken-back leg its own;
     a plain majority ties one against one in a group of two legs; the bad
     leg is the leg the repair replaces, also once an abort let it stay,
     and the new legs join only by the repair, so the `leg_list` legs that
     stay decide first.

  While the group's forced-start mark stands, the forced start (below)
  starts an absent array in place of both cases.

  The case selection, its refusals among them, is one step that runs no
  command that changes the node (`planAssembly`): it reads the members'
  superblocks and, for case 1, asks whether the name is in use; the
  converge then runs the one mdadm command the step decides
  (`assembleGroup`). A cntlr's read runs the same step over the members it
  finds available as the converge would (`readAvailable`, below), to name
  the group's absent array (CN30), and adds mdadm's
  own degraded gate (`mdadmStarts`): mdadm starts an assembly from a device
  list with neither `--run` nor `--force`, the form case 2 runs, only when
  at least one member it takes is whole and the members it takes are at
  least as many as the working members the newest superblock's role table
  records; it keeps one member a place, and drops one whose role table
  records the newest member's place as failed, and of those it keeps it
  takes one whose change count is the newest's or one below. mdadm adds
  every member it keeps, taken or not, and the kernel refuses the add of a
  member whose bad-block list holds an entry of length zero, a list it
  cannot import (the forced start, below): mdadm takes each refused add
  off the members it takes, and md runs no mirror without a whole member
  whose add went through. A replacement member, which mdadm keeps beside
  the member of its place, is not modelled: dnv's adds never make one,
  since a repair takes its bad leg out of its place before its new leg's
  add and a `leg_list` member is added only to a free place (Known
  limits). The converge leaves the gate to mdadm. Reason for one step: the
  read then names the absent array exactly while the converge's assembly
  would start it, short of the states Known limits lists, so a name brings
  a converge that acts, and a refusal that
  lasts — two identities, a name another array holds, a group whose array
  has run with no member that carries a superblock, a start mdadm refuses,
  as it refuses a lone survivor whose superblock counts its dead peer
  (`cnagent_integtest.md`, Lab facts) or a stopped broken array whose
  in-sync member's list the kernel refuses — brings no `SyncupCntlr` on
  every second round (`dnv-worker.md` RW4 step 5). Reason for leaving the
  gate to mdadm in the converge: mdadm decides its own refusal, so a guess
  of it in the converge that erred would refuse a start mdadm makes. The
  read's guess never refuses a start either: where it names an array
  mdadm or the kernel refuses for a reason it does not read, the name
  stands and costs a `SyncupCntlr` every second round while that state
  lasts, and where it withholds a name mdadm would start, the array waits
  for another re-drive (Known limits).

  A leg is **available** iff its CN10 converge succeeded this pass — its
  provisioned sides connected, every controller's "address" answered, its
  multipath namespace found and its wrapper built — and that namespace has
  a path that is both live and optimized, probed from sysfs (CN10's walk).
  A `leg_list` member that is not available this pass — whether its group
  was left unbuilt ("no available leg", "only k of n legs available …"),
  started degraded without it, holds the array while the member
  reconciliation below skips its `--add`, or runs the array with md still
  holding the member (its side died under the array — the leg repair's
  case, `dnv-worker.md` AR8 — or its path is otherwise no longer both live
  and optimized, or its CN10 converge failed this pass: a connect, an
  "address" read that did not answer, its multipath namespace or its
  wrapper; the reconciliation below leaves such a member held) — is a
  **late member**. The worker fans a promotion's `SyncupCntlr` and the
  sides' `SyncupSide` out (`architecture.md`, [D16]; `dnv-worker.md` RW14's
  sides-first hold is bounded and releases the cntlrs whether or not every
  side has reported), so the new primary's first converge can read its
  paths before the sides' ANA flips have reached them, and the worker
  re-syncs on a revision or a reply code, never on a row. Nothing in the
  agent runs the converge again for a late member (CN10, No converge in the
  background); a read names what a converge would do once the member
  serves: the group's absent array where the assembly would start it
  (above), its broken array where the re-assembly would act (The
  re-assembly, below), a member to put back or add under a running array
  (Member reconciliation, below), a `RedundNone` group's dm-linear (below)
  and a forced start (below), each by CN30, and the worker's re-send brings
  the converge. A late member whose leg's paths do not serve is named by
  nothing while its controllers stand, whatever keeps the paths from
  serving: a disk node that is dead, a controller the kernel keeps
  reconnecting, a side not flipped yet — but for a wrapper a converge would
  create, reload or resume, which the wrapper's own name names (CN10, The
  wrapper name), for the live path of a migrating leg whose serving path is
  down, which a read names while another member is in sync and which the
  path watcher, or the converge that name brings, cuts with a disconnect
  (CN10, The cut of a migrating leg's path), and for the early fail's one
  name of a member md still holds in its place and does not show faulty,
  once its leg is dead (The early fail, below), which costs one
  `SyncupCntlr` and one `mdadm --fail`, and for the stop a forced start
  that waits for the member begins with, which a read names while an array
  of the group is there, does not run, passes the stop's member test and
  shows no holder, until a converge makes the stop (the forced start,
  below, step 1; CN30). Past those such a member costs no
  `SyncupCntlr` and no command, and the leg repair (`dnv-worker.md` AR8) or
  the operator ends a member that stays late. A side whose controller the
  kernel deleted is named by the sides with no controller (CN10, CN30).
  Only availability counts, and only for a wanted group's members: a
  standby wants no group, nor does a primary whose `sp_level` suppresses
  its groups (CN19); a deferred group (below) never counts, and a held
  member md has failed on a leg that is available is not late: while the
  array runs, the member reconciliation (below) puts it back once md has
  moved it out of its slot and its leg can take it, unless the in-sync
  guard (below) holds over the array. Nor is a repair's new leg late short
  of the forced start's wait (below), nor an open repair's bad leg while
  the group's array runs (A group's repair, below): the read's verdict
  names a new leg once its add can run (CN30), and no converge adds the bad
  leg back to a running array while its repair is open. While the array
  does not run, the bad leg is late as any other member is: the assembly
  takes it once it is available (case 2, above), and mdadm can refuse to
  start the array without it. An assembly that needs a repair's new leg
  that is not available yet fails, and the read names the absent array once
  that leg serves. A group's build that fails with its legs as they are —
  its md walk or array read that did not answer, its create, assembly or
  superblock read that failed or did not answer, its refusal to create over
  a group whose array has run (case 1), its start that did not show, or a
  `RedundNone` group's dm-linear step — is the group's error, a row. A read
  names what a converge would then do: the absent array while the assembly
  would start it (above), the broken array a failed stop left while the
  re-assembly would act (The re-assembly, below), the group's dm-linear
  while a converge would change it (below), and a converge whose own
  create, reload or resume of that dm-linear fails names it in its own
  reply too. It names nothing for a refusal that lasts or a read that did
  not answer. A grow's new group under a pool that serves (CN13) has no
  namespace that waits for it, so only these names bring its converge. An
  array state the pass finds and leaves alone is named by nothing — a
  member that is not a dm device, an array that does not run, two arrays
  that both hold legs of the group, an md attribute that does not parse —
  short of a group whose forced-start mark stands (the forced start,
  below), and neither is the create's refusal while another array holds the
  group's name: only an operator ends those. While the group's forced-start
  mark stands and its array does not run, a member the forced start keeps
  (below) that is not available is late too, a repair's new leg among them:
  the forced start waits for it, and a read names the forced start only
  once the named leg and every member the start would zero serve, short of
  the stop the forced start begins with, which a read names, whether or
  not they serve, while an array of the group is there that the forced
  start would stop (CN30). A provisioning new leg is not late even then:
  its sides' provisioned flip
  raises the pool's revision, whose fan-out brings the converge
  (`dnv-worker.md` RW18). A `RedundNone` group's leg counts too, and its
  dm-linear (above) is created or reloaded only over an available leg: the
  layers over it do IO through it, and a side that has not flipped to this
  CN yet exports dm-error to it (`architecture.md`, Disk node), so a pool,
  a raid0 and an ns-dev built over a late leg would serve that leg's blocks
  as IO errors, and a promotion would move their namespaces to optimized
  (CN16). A late leg under a group device that is missing, that maps
  another table or that is read-only fails the group ("no available leg")
  and touches nothing. A missing device fails the slice's concat that names
  it (CN13). A pool that is not built yet, such as the pools of a
  promotion's first converge, waits for it, and every layer above the pool
  waits too, their namespaces inaccessible (CN16). A pool that serves when
  a grow adds the group keeps serving at its old size, and so do the raid0s
  and ns-devs over it, their namespaces optimized, while that concat's row
  reads `ERROR`, until the converge the group device's name brings (below)
  builds the group and grows the concat and the pool. The pool's row reads
  `ERROR` too on a converge ("pool concat missing") and on a read after a
  grow of the data concat, whose length the old table no longer matches; a
  read after a grow of the metadata concat alone reads the pool's row `OK`,
  its table unchanged (CN14). A group device that is there with the table
  the group wants and is not read-only is kept whatever the leg's
  availability, with no teardown and no reload, and resumed if it is
  suspended: a primary that serves keeps serving through a short loss of
  its leg's path. One test decides the device's step for the converge and
  whether a cntlr's read names the device (`linearGroupStep`), the read
  taking the device's read-only flag as the converge does: the read names
  it (CN30) while it is missing, maps another table or is read-only and its
  leg serves, and while it is suspended on the table the group wants and
  not read-only, whatever the leg. A read takes the leg as serving where
  the converge would find it available (`readAvailable`): the leg not
  provisioning, no sweep disconnecting it, the leg's lookup answering, the
  converge's steps up to the wrapper's taking none (CN10, The wrapper
  name), the head's number read and the wrapper there, resumed, not
  read-only and the leg's whole-size dm-linear over that number among them,
  and a path both live and optimized, as `legServes` reads it. A read-only
  device the converge reloads is made writable too (CN10, A read-only
  device is made writable), and a converge whose create, reload or resume
  of it fails names it in its own verdict too. So once a late leg's side
  flips, the worker's re-send on the round whose read finds the leg serving
  builds the group and the stack over it. No log record of its own: the
  rows already report it — a group's error, or degraded once a probe reads
  an md array, and the member's own leg row.

  **The array is read from sysfs.** The **md walk** lists "/sys/block"
  for the array nodes and each array's "md" directory, reading every
  member's "block/dm/name", as the sweep's `ListArrays` does — once per
  converge or read of a cntlr, shared by all of its groups and by the
  pool concats (below): a walk per group would list every array once per
  group. Its listings are made in the agent's own process
  (`osclient.md`, ReadDir). A converge takes it with `Md.Walk` at the
  first group that needs it; a read takes it in its reading (CN28), with
  `Md.Scan`.
  An array node is "md" followed by digits, or "md_" followed by a name:
  the node mdadm puts the "/dev/md" link on when mdadm.conf says to
  create names, which `architecture.md`, md names, sizes `CnMdDevName`
  for. The walk reads every array on the node, other sps' included, so
  an array whose "md" listing or a member's dm name did not answer — a
  listing or a read held past the soft timeout on the agent's `OsClient`
  semaphore, which every cntlr it serves shares, ctx cancelled, or a
  listing or a read failing with an errno other than ENOENT — is
  recorded as unanswered instead of failing the walk: failing this pass
  for another sp's array would turn this sp's md rows `ERROR` — which
  count toward cntlr health — for a fault that is not this sp's. An array
  another cntlr is stopping never reads as unanswered: md removes a
  member's "block" link as it unbinds it, so that member's dm name reads
  ENOENT and the member is recorded with no dm name, which no group's
  names match; an "md" directory that went makes its listing answer
  absent and drops the array. The sweep's `ListArrays` reads such an
  array as foreign while a member is unbound, but not for the whole stop:
  from the moment md marks the array deleted until its "md" directory goes,
  "array_state" reads EBUSY, and `ListArrays`' strict rule fails that
  pass's md enumeration — a Leftover the worker re-drives, from a sweep
  that removed nothing (CN21). By default md marks it when the stopped
  array's last reference goes — a close, or the end of a read of one of
  its "md" attributes, whichever is last — after its member directories
  are gone; with the md module's legacy asynchronous gendisk deletion
  switched off it marks it in the stop itself, while the unbound member
  directories are still there. A converge's md walk reads no
  "array_state" and is unaffected. The md walk of a cntlr's read reads
  every array's "array_state" as well, for its verdict,
  and keeps it apart: the group rows read the walk under `Md.Walk`'s rule
  and never see it, and only the verdict, under `ListArrays`' rule, fails
  on it, as the sweep's enumeration does (CN30). Only a "/sys/block"
  listing that did not answer fails the walk. After an assembly
  `Md.Refresh` lists "/sys/block" again, drops the nodes that went
  (recorded or unanswered), and re-walks only a node
  that is new, was recorded with no member or as unanswered, or has a
  recorded member directory that is gone, carries another dm name or did
  not answer the check — another cntlr's converge may have stopped an
  array and freed the very node this one's assembly took; a re-walk that
  does not answer drops the node's record and records it as unanswered.
  The check reads each recorded member's "block/dev" and "block/dm/name",
  never its own "state": when another cntlr stops an array or removes a
  member, md unbinds the member by removing its "block" link, and the
  member directory stays until md deletes it, every attribute of its own
  reading ENODEV meanwhile. A check that did not answer is not an error
  of this group: it only makes `Refresh` walk that node again, and a walk
  of it that does not answer records it as unanswered.

  `Md.Detail` takes from the walk the one array whose members include a
  wrapper of a member the group keeps: of its `leg_list`, or a new leg of
  its open repair (A group's repair, below), so that an array a whole new
  leg started alone is found. An aborted repair's new leg is no key: one
  md holds is an extra, found through the member that stays. No such array
  is "absent" and runs the assembly above — unless an array of the walk is
  unanswered, which may be
  the group's own: then no answering array proves absence, the group's error
  names the unanswered array, and nothing is created or assembled. Only a
  listing of an array's "md" directory that failed with anything but ENOENT,
  or a member dm-name read failing with something other than ENOENT, makes
  an array unanswered; a foreign array's non-dm member reads ENOENT and is
  recorded, so a foreign array cannot hold an assembly off for good. The
  group's error is a row, not a reply code (CN29), and the cntlr's verdict
  reports a leftover only while its md enumeration still fails (CN30);
  once the array answers, a read names the group's absent array where the
  assembly would start it (above), as for a failed build. Beside an
  answering match an unanswered array
  is left alone (it cannot be told from another sp's array whose read was
  cut off; the one thing it hides is a second array of this group). Two
  answering arrays are an error; a member with no dm name (a foreign member)
  of the matched array is an error. Of that array it reads "array_state"
  first and then, for a running array only, "degraded", "sync_action" and
  "sync_completed" — an inactive array has none of the three, and each of
  its members' "state" reads md's bare "spare" — and each member's "state"
  (a flag list, in_sync and failfast on a healthy dnv member), "slot" (its
  place number in the array, or none for a member that holds no place) and
  "block/dev".
  Running means "array_state" is clean, active, active-idle, write-pending,
  readonly or read-auto; an array in any other state (inactive, broken, …)
  is left exactly as it is and its state is the group's error, unless the
  group's forced-start mark stands, whose start stops it first (below), or
  the array reads broken and the re-assembly stops it and assembles it
  again (below). A
  read of the matched array that did not answer is an error, never absent.
  A matched array whose "array_state" has gone by that read (stopped since
  the walk) reads absent — unless an array of the walk is unanswered, which makes it
  the same error as no match: absent always means every array of the walk
  answered.

  **The group's device number** comes from the same match: the pool's
  concat (CN13) maps a `RedundMdRaid1` group by the number in
  "/sys/block/<node>/dev" of the array the match finds in the md walk, a
  degraded array included, read once per group in a converge or a read,
  apart from the array's other attributes, so a failed read of one of
  those fails the group's row alone. Reason: the group's row and its
  concat rows then read one array, so a read and a converge check and
  build the concat over the same array, and
  nothing waits for the link udev makes under "/dev/md". A group the
  match gives no array — none holds its legs, two do, or the md walk
  could not read the group's own array (no answering array holds its
  legs while an array of the walk is unanswered, above) or list
  "/sys/block" — gives its concat no number (CN28 states its rows, CN13
  what a converge does).

  **Member reconciliation** takes out a member the array holds that the
  group does not keep, adds a `leg_list` member the array lacks, and puts
  back a member md has failed, unless the in-sync guard (below) holds. A
  member the array holds is compared by its "block/dm/name" with the names
  of the wrappers the group keeps — its `leg_list` wrappers and
  the new legs of its open repair (A group's repair, below) — never by
  device number, because a number read of a wanted wrapper that did not
  answer would otherwise read as "not wanted" and fail and remove an in-sync
  member. A held member the group does not keep — such as an aborted
  repair's new leg (A group's repair, below) — is `--fail`ed and
  `--remove`d by the dm path sysfs named, while another member keeps the
  data (the in-sync guard, below); then a repair's removals; then a
  `leg_list` member whose leg is dead is `--fail`ed and not removed, while
  another in-sync member is a copy source (The early fail, below); then a
  `leg_list` member md has failed and moved out of its slot ("faulty" in its
  "state", its "slot" none), on a leg that can take it, is `--remove`d; then
  an available `leg_list` member the array lacks, one just removed included,
  is `--add --failfast`ed, an open repair's bad leg in neither of these two
  steps; then a repair's new legs are added (below). The put-back and both
  adds wait for a copy source (below). md then resyncs: a
  bitmap catch-up for a briefly absent leg or a member put back, a full
  copy for a repair's new leg, a retired leg taken back among them, which
  the primary adds as a fresh member (the take-back check, below;
  `architecture.md`, Repair). A leg **can
  take** a member back when it is available and its own leg row reads `OK`,
  which on the primary is the CN11 probe's last result. Reason: a leg whose
  disk returns errors usually fails its probe too, and is then left to the
  leg repair (`dnv-worker.md` AR8) instead of being put back on every pass.

  **The in-sync guard.** A member the group does not keep is
  `--fail`ed only while another member keeps the data: one md marks in
  sync ("in_sync" in its "state", and not "faulty"), whose wrapper is in
  `leg_list` and whose leg is available this pass. With none, the
  reconciliation leaves the array exactly as it is — no `--fail`, no
  `--remove` and no `--add` for the group that pass, the put-back
  included — and the group's error names the member and the array. The
  test is made once, before the first `--fail` of the pass: the member
  it asks for stays in `leg_list`, so the pass fails it only as an open
  repair's bad leg or as a member whose leg is dead, and then only under
  the test of that step (A group's repair, The early fail, below), and
  the answer is the same for every member
  that leaves, whatever that member's own state. Reason: md answers a
  fail of the last in-sync member of a mirror by marking the whole array
  broken (CN29), so without the guard the fail of a member the group does
  not keep breaks the group whenever that member is md's only copy. The
  member that keeps the data
  must be on an available leg because md learns that a member is dead
  only from IO to it: on an array with no IO a dead member still reads
  in sync, the fail would go through, and the copy onto the added member
  would read the dead member and break the array. And it must stay in
  `leg_list` because a member that leaves is about to be failed as well.
  And it must not read "faulty": md shows "faulty" beside "in_sync" for a
  member whose bad blocks it has not yet acknowledged, and the member
  that leaves may then hold the only good copy of those regions, which
  its fail would lose. A read applies the same test to the running array it reads, with the
  part of the leg's availability a read can see (CN28), so a converge and
  a read report the same row, short of a step only the converge takes
  (Known limits), and the read's verdict names no member of the group
  (CN30). That row reads `RES_STATUS_ERROR`, which counts
  toward the primary's health (`dnv-worker.md` HL2), so a guard that
  holds for the primary-unhealthy threshold can fail the primary over
  (Known limits). The guard lets go once a member that stays is in sync
  on an available leg — its copy ends, or its path returns: the next
  read then reads the row `OK` and names the member the array lacks once
  that member's leg can take it (CN30), and the converge of the
  `SyncupCntlr` that name brings finishes the reconciliation. A `leg_list`
  member md has failed is not put back while the guard holds, since the
  put-back is part of what the guard leaves undone. On a leg that is
  available it is not late either (above), and no read names it while the
  guard holds, so nothing brings it back in sync while the guard holds.

  **The copy source.** A member joins the array — a put-back of a member
  md has failed, the add of a `leg_list` member the array lacks, the add of
  a STARTED repair's new leg — only while another member can feed the copy
  md starts onto it: one the array holds, md marks in sync and not faulty,
  of a `leg_list` leg or of an open repair's new leg, on a leg available
  this pass whose leg row does not read `ERROR`: a row that reads
  `PENDING`, as before a new primary's first probe, does not hold a source
  back, but a copy that reads errors from the last in-sync member makes md
  mark the array broken (CN29). A bad leg counts, since nothing leaves the
  array here. With
  none, the member is left out, which is no error: a `leg_list` member
  whose leg is not available is late (above), and the read's verdict names
  the member left out once its leg can take it and a source serves again
  (CN30). Reason: it is the in-sync guard's reason, md
  learning that a member is dead only from IO to it, so on an idle array a
  copy would read a dead member that still reads in sync and break the
  array.

  **The early fail.** A `leg_list` member, an open repair's bad leg
  included, that md holds in its place and does not show faulty (a slot
  number, no "faulty" in its "state"), whose leg is dead, is `--fail`ed
  and not removed, while another member is a copy source (above). A leg
  is **dead** when it is not available this pass and its prober counts
  `deadLegRounds` failed rounds in a row (CN11), the set of such legs read
  once at the
  start of the pass's groups. Each such member is failed in the order of
  `leg_list`, after a repair's removals and before the put-back; when the
  repair's add then takes the same bad leg out in the pass, it is removed
  with no second `--fail`. A member it fails is on a leg that does not
  serve, so it is never a copy source: the step never fails the member
  that keeps the data. Reason: md learns that a member is dead only from
  IO to it, so on an idle array it goes on counting a dead member in sync,
  and the survivor's superblock records both members in sync; mdadm then
  refuses to start the survivor alone after a failover or a reboot
  (`architecture.md`, Make sure all groups are available). The fail writes
  the death into the survivor's superblock, and leaves the member in the
  array, faulty, so the put-back takes it back from md's bitmap once its
  leg can take it again. More than one failed round, so a single passing
  fault of the probe fails no member; and a leg that is available keeps
  its member whatever its probe says, since the leg repair (`dnv-worker.md`
  AR8) is what handles a leg whose disk returns errors. A standby, and a
  new primary before its probers count `deadLegRounds` failed rounds,
  fail nothing this way.

  **The identity check.** The add of a `leg_list` member the array lacks,
  one the put-back just removed included, first takes the member's
  superblock read (The superblock read, below): one with no superblock is
  added, and md copies it whole; one whose superblock carries the identity
  of the running array, read from the array's "md/uuid" in sysfs, is added,
  and md takes it back from its bitmap or copies it whole; one of another
  identity is not added, unless it is a bad leg of the group's repair that
  carries the operator's force (`Repair.force`) and the repair is ABORTED,
  since the add loop never adds an open repair's bad leg. A superblock read
  that failed, or an identity that did not read, is the group's error for
  the pass, as a failed add is. A refused member is named in the group's
  reading (`GrpInfo.refusal`, CN28), a text for people, and its leg's row,
  while it reads `OK`, reads `RES_REASON_OTHER_IDENTITY` on both channels,
  the row's status and details kept, the probe's (`markLegRows`), on a
  converge whose reconciliation then fails too, or whose read of the array
  after its member changes does not answer: the running array tells which
  identity is current, and the reason tells the operator, in the
  primary's report, why the leg stays out, and lets `CreateRepair` take
  the leg as a repair's bad leg with no health epoch (`architecture.md`,
  Repairs, A leg of another identity); no health rule reads it. A
  row that does not read `OK` carries no reason, since a read makes the
  check only for a leg whose row reads `OK` and that serves
  (`putBackNames`), and a converge that a failed command or superblock read
  stops before it checks a leg leaves that leg's row unmarked for the pass,
  where a read checks the legs after the one whose read failed. No health
  rule moves, and the read's verdict does not name it (CN30), so no syncup
  comes for it on every round. It stays out while the array runs: the
  gateway refuses a forced-start mark while the primary reads the array
  running; an operator's repair whose bad leg is that leg replaces it, which
  `CreateRepair` takes by the row's reason though the leg has no health
  epoch (`architecture.md`, Repairs, A leg of another identity). Once the
  array is down with two identities, as after a failover, the operator's
  forced start from the leg wanted, or a repair of the leg not wanted, takes
  the group back (Known limits). Reason: a member of another identity is of an older
  history, as a forced start from another leg leaves the open repair's bad
  leg, which the move of the repair to ABORTED then makes a member like any
  other; it can hold data the array lacks, and md's copy would overwrite it
  with no error; the refusal is a field of the group's reading, never the
  group's error, which would set the primary's health epoch (`dnv-worker.md`
  HL2) and fail it over for a refusal the next primary makes again.

  The put-back is a remove and then an add, run by mdadm. md keeps its
  claim on a failed member until the member is removed, so an `--add`
  alone is refused; after the remove, mdadm turns the add into a re-add —
  save for a new leg taken from a retired leg, which is added fresh and
  copied whole (the take-back check, below) — and md resyncs only the
  regions its write-intent bitmap marks, since
  md keeps every region written while the array is degraded marked in
  that bitmap, save the regions behind a copy onto another new leg, which
  md clears as that copy passes them, the reason a retired leg taken back
  is added as a fresh member (the take-back check, below), and a repair's
  bad leg md did not hold in sync when its repair moved to ABORTED carries
  a recopy mark and is added fresh too (The recopy, below). It is not a write of "re-add" to the member's "state":
  that write is made in the agent's own process and waits on md's own
  lock, which a superblock write stuck on a member holds for as long as
  that member's IO is held; it cannot be killed and would hold the
  cntlr's object lock with it, while mdadm is a child the soft timeout
  kills. The slot test keeps the remove from being refused: md moves a
  failed member out of its slot by itself once no IO to it is pending,
  and refuses to remove one that still has IO pending, which on a leg
  that can take it is only an IO the cutover window of a migration's
  source absorbed (`dnagent.md` DN12). Nothing limits how
  often one member is put back: a limit would need the agent to remember
  past attempts (Known limits).

  Every `leg_list` name is wanted, available or not: a leg this pass cannot
  use (no path both live and optimized, or its CN10 converge failing: a
  connect, an "address" read that did not answer, its multipath namespace or
  its wrapper) is never added, and a member md still holds for it is never
  removed, whatever its state, and failed only when its leg is dead (The
  early fail, above), but for an open repair's bad leg, which the repair's
  add takes out, and which the converge removes when md holds it without a
  place once the repair has started in md (A group's repair, below). `--fail` and
  `--remove` open the member's path (no IO) and act on its device number. A
  `--remove` issued within seconds of the member's side dying, while a
  superblock write is stuck on that member, sleeps in md's suspend until the
  write fails at the path's error recovery, so it can be killed at the soft
  timeout with the member still held: that pass reports the group `ERROR`
  and does not reach the `--add --failfast` that would follow either — of
  a `leg_list` member, since extras leave before any member is added, or
  of a repair's new leg, since its bad leg goes out first. A remove or an
  add that fails or is
  killed is the group's error for that pass, a row, not a reply code (CN29),
  and nothing in the agent runs it again by itself. What re-drives it is
  the read-only verdict of the cntlr's read, which names each `leg_list`
  member the reconciliation would put back or add, on a leg the read reads
  as able to take it (CN30): on the round that answers from that read the
  worker re-sends the `SyncupCntlr` (`dnv-worker.md` RW4), whose converge
  tries again. So work whose `--remove` was killed is finished by the
  converge that the named member brings; a member whose leg the read does
  not read as able to take it is named by nothing until it does, a
  repair's new leg that is available but whose leg row does not read `OK`
  among them (Known limits). A member the group
  does not keep is never named itself. Nothing remembers the failure.

  The cn agent runs mdadm --zero-superblock only in the forced start
  (below), which an operator's call asks for, and in the recopy (The
  recopy, below), which a forced migration cancel's mark or a repair's
  move to ABORTED asks for, and the node check's md replay runs it in its
  own forced start, on loop devices it makes for the run (`dnagent.md`
  CM5), never on a leg.
  Otherwise a leg leaves an
  array only as a repair's bad leg, which the finish keeps as a retired
  leg and an abort leaves in `leg_list`; as a repair's new
  leg taken from a retired leg, which a cancel gives back as that retired
  leg; or out of existence with its side. Its superblock stays as md left
  it: that can make a later re-add of a `leg_list` member cheap, while a
  retired leg taken back is always added fresh (the take-back check,
  below), and an assembly handed the leg
  reads it, beside the array's own, as no member in sync
  (`architecture.md`, Repair), short of an array the forced start gave a
  new identity: its assembly leaves such a leg out while the leg ranks
  below a set that carries a superblock, as an open repair's bad leg does
  (case 2, above), and fails on two identities once a cancel has made it a
  `leg_list` leg (Known limits).

  **A group's repair** (`architecture.md`, Repair, owns the procedure: its
  stages, its abort flag and what the sp worker does with the repair
  verdict).
  The cntlr finds a group's repair through the group's `rep_name` in the
  request's `name_to_repair`; a name the request holds no repair under, or a
  repair of another group, is none. Every cntlr connects, wraps, probes and
  reports the repair's new legs as it does the group's legs, at every stage
  (CN10, CN11, CN28), and the sweep keeps them (CN9); a new leg never
  defers its group (CN9) and is a late member only while a forced start
  waits for it (above), and an open repair's bad leg is none while the
  group's array runs (above). A repair is open while it is CREATED
  or STARTED. While it is open its new legs are members the group keeps —
  keys of the match and never extras — and its bad leg is never added and
  never put back, and the verdict never names it as a member to put back or
  add (CN30), though md may still hold it, or take it in again at an
  assembly (case 2, above), until the add, or the removal once the repair
  has started in md, takes it out (both below). Reason: the sweep runs
  before the build and judges an array by its members, so a bad leg that
  md still held once the finish retires it would make the sweep stop the
  group's array (CN9); and a bad leg put back would hold the place the new
  leg needs. An aborted repair's new leg is no member the group keeps, so
  one md holds is an extra, and its bad leg is a `leg_list` member like
  any other. The repair's steps, after the extras leave:

  * **The add.** For a CREATED repair whose abort flag the request does not
    carry, a new leg the array lacks is added once it is available, a
    provisioning leg never being so, while another member keeps the data:
    one md marks in sync and not faulty, of a `leg_list` leg other than
    the bad leg, on a leg that can take a member (the in-sync guard's
    test, with the leg row besides). The bad leg goes out first, in the
    same pass: one md holds out of its place is `--remove`d; one in its
    place that cannot take a member — it does not serve, or its leg row
    does not read `OK` — is `--fail`ed and `--remove`d; one in its place
    that serves with an `OK` row is `--fail`ed and `--remove`d too while
    its member carries md bad-block ranges and another `leg_list` member
    md holds in sync, bad legs aside, carries none (The md check); any
    other in its place that serves with an `OK` row stays, and the repair
    waits, adding nothing. So the add fails the bad leg only in a pass whose add's
    conditions hold, so that the new leg can follow at once; a bad leg
    whose leg is dead is failed earlier by the early fail (above), which
    keeps it in the array, as any `leg_list` member. Reason: the
    leg row made the leg bad and md may never see that, since md learns
    that a member is dead only from IO or the early fail, so waiting for
    md could never start the repair; failing a bad leg that still serves
    before the add can follow gains nothing and leaves the group on one
    copy; and a copy that reads a dead member
    breaks the array, so the member that keeps the data must be on a leg
    that can take a member. md refuses to remove a failed member while
    IO to it is pending: that refusal is the group's error for the pass
    and leaves the new leg out, and once md has moved the member out of
    its place the next converge removes it and adds the new leg. A
    STARTED repair's new leg that the array lacks is added once available,
    as a `leg_list` member is, beside a copy source (above). Either add of a new leg taken from a
    retired leg passes the take-back check first (below).
  * **The put-back.** A new leg md has failed and moved out of its place, of a
    STARTED repair or of a CREATED one whose abort flag the request does
    not carry, is `--remove`d once its leg can take a member, and the add
    above adds it again under its conditions. Reason: as for a `leg_list`
    member, one IO error fails a member at once (failfast, above), and
    while md holds the failed new leg nothing else takes it out, so the
    repair's copy would never resume. For a CREATED repair whose flag is
    set it is not put back, since the abort needs md to hold nothing on
    it.
  * **The abort.** For a CREATED repair whose abort flag the request carries,
    no new leg is ever added (`architecture.md`, Repair, gives the abort
    protocol), and one md holds without a place — its "slot" none, failed
    or not — is `--remove`d, so that md holds nothing on it and the
    repair verdict confirms the abort (CN28). A new leg that holds a place
    stays, and the repair verdict says started once md holds nothing on
    the bad leg (below); one md has failed that still sits in its place
    stays too, with neither repair verdict, until md moves it out. While
    no array of the group is there — the md walk and the array read find
    none — both channels confirm the abort when the superblock read of
    every new leg, on a leg that serves, answers with no md superblock
    (`unheldAbortVerdict`), and give no verdict otherwise, nor a reading.
    Reason: md writes its superblock onto a member at its add, so such a
    leg holds nothing md kept of the array, and with the flag in the
    request no pass adds a new leg and a forced start keeps none unless
    its mark names it, which needs a full member's superblock, so the
    confirmation stays true until the cancel; without it a CREATED repair
    of a group whose array cannot start, as when its other leg is gone for
    good while a mark waits for it, would never end, and the group could
    get no other repair. A new leg that carries a superblock — a leg md
    added before the array stopped, or one taken back from a retired leg
    that no forced start zeroed — and one whose leg does not serve, which
    is not read, are not confirmed so.
  * A bad leg that md holds without a place is `--remove`d once the
    repair has started in md: it is STARTED, or it is CREATED, with or
    without the abort flag, and md holds every new leg in a place. The
    primary reports started only once md holds nothing on the bad leg
    (CN28), so md holds it again only from an assembly that took it back,
    as after a failover that comes before or after the worker's move to
    STARTED. Reason: left there, it would keep a CREATED repair from being
    reported started and, its new leg holding a place, from having its
    abort confirmed, so the repair would never move on; and the finish of
    a STARTED repair would retire a leg md holds, which makes the sweep
    stop the group's array (the reason above). md removes a member that
    holds no place with no IO to it, so the removal runs whatever the
    leg's path.
  * **The take-back check.** Before the add of a new leg taken from a retired
    leg — one the repair records a retired time for — and before its bad
    leg goes out, the converge compares the new leg's superblock read with that of
    the member that keeps the data (the add's test above: in sync and not
    faulty, of a `leg_list` leg other than the bad leg, on a leg that can
    take a member; The superblock read, below). A new leg whose
    superblock carries another identity than the keeper's is of an older
    history, as a retired leg from before a forced start is, and can hold
    data the array lacks; one of the same identity whose change count is
    above holds newer data than the array. The add of either is refused,
    the first unless the repair carries the operator's force
    (`Repair.force`): the leg is left out of the add, and when the pass
    adds no other new leg of the repair the bad leg stays as it is too,
    since a step with no add takes nothing out, the repair waiting; the
    repair verdict carries the refusal's text, which names the new leg, its
    identity beside the keeper's or its count, and the leg that keeps the
    data, but not the keeper's count, which md raises as the array runs, so
    that the text stays the same from one pass and one read to the next
    while the refusal stands (CN28). A new leg that carries no superblock
    is copied whole and never refused; one that carries one while no
    member keeps the data waits, with no refusal, and so does one whose
    keeper's superblock read shows no superblock, since in both there is nothing to
    compare it with and an add could copy over newer data. A superblock
    read that failed or did not answer is the group's error for the pass, as a
    failed add is. A new leg taken from a retired leg that the check lets
    in is added with `--add-spare`, mdadm's add of a fresh member, which
    never re-adds a device from the write-intent bitmap, so md copies it
    whole. Reason: md clears that bitmap behind a copy onto another new
    leg, so a re-add after such a copy — the other new leg dead in its copy
    and the array built anew since, or its copy ended with no write after
    it and the leg then dead — marks the taken-back leg in sync within
    seconds while it holds its old bytes over every region that copy
    passed (`cnagent_integtest.md`, Lab facts). Reason for the refusals:
    md copies the array over such a leg, so the newest copy would be lost
    with no error; a retired leg keeps its data so that a take-back can use it,
    and only a forced start zeroes one, once a repair has taken it back as
    a new leg the forced start keeps (below); and the refusal is a verdict
    field, never the group's error, which would set the primary's health
    epoch (`dnv-worker.md` HL2) and fail it over for a refusal the next
    primary makes again. The add of a `leg_list` member, the open repair's
    bad leg once the repair is ABORTED among them, has its own identity
    check (The identity check, above). A read makes the same check (CN30),
    so that its verdict never names a leg the converge refuses and both
    channels report the same refusal once the new leg's own leg row reads
    `OK` (CN28); nothing is kept from one pass to the next. A count that is
    not above, of the same identity, proves less than it seems (Known
    limits).

  The assembly takes an open repair's available new legs as candidates
  beside the `leg_list` members (case 1 and case 2, above). Reason: the
  legs handed to mdadm are candidates, and membership is judged from the
  superblocks, by mdadm and by the kernel, which takes a member's role from
  the freshest superblock when the member's event count is behind; so a
  half-copied new leg resumes its copy after a failover and never starts
  the array alone, a stale one is dropped, and a whole one starts the
  array degraded when both `leg_list` legs are dead only if md recorded
  them as failed, the group waiting for its legs otherwise
  (`architecture.md`, Known limits). Case 1's create holds only when no
  candidate carries a superblock, and its members are the `leg_list` legs
  alone: a new leg that carries one shows that the group's array exists,
  and a new leg that carries none joins an array only by the add, under
  its conditions. A converge reports the repair verdict and the whole
  flag and in-sync list of CN28 from the array as the pass leaves it: a
  pass whose member reconciliation ran an `--add`, `--fail` or `--remove`
  against the array reads the array's node again (`Md.RefreshArray`), since
  `Md.Refresh` sees no member an `--add` made, and a read again that
  fails, or that finds the array not running, gives neither that pass,
  the group's row staying the reconciliation's. A read again whose listing
  of the array's node fails leaves the md walk the pass shares as it was,
  so it fails neither the slice's concat rows nor a later group of the
  pass, which find their arrays in that walk.
  A remove or an add of a repair that fails is re-driven as the put-back's
  is: the read's verdict names the new leg the converge would add, or the
  member it would remove (CN30).

  **The forced start** (`architecture.md`, Repair, owns the mark: who
  writes it, how it reaches every cntlr and who clears it). While the
  group's record in the request carries a forced-start mark, the primary
  starts the group's array from the one leg the mark names, alone, instead
  of assembling it (cases 1 and 2, above). Reason: md will not start an
  array whose only full copy sits on a leg the superblocks call stale, as
  when the leg that kept the data dies while md copies onto a repair's new
  leg, and only the operator, who reads in the leg rows which leg died
  last, can say which leg holds the data; a start from an older copy
  restores the group alone, not the pool (`architecture.md`, Known
  limits). **The members the forced start
  keeps** are the group's `leg_list` legs and the new legs of its open
  repair but those of a CREATED repair whose abort flag the request
  carries, unless the mark names one: such a new leg is a member the group
  keeps (A group's repair, above) but none the forced start keeps, so a
  mark that names another leg neither reads nor zeroes it, while a mark
  may name it, since after a forced start from it that zeroed the other
  members and did not start the array it can be the group's one full
  member; a STARTED repair's new leg is kept whatever the flag says
  (`architecture.md`, Repair, Forced start). A
  mark that names the bad leg of a STARTED repair is the group's error,
  and nothing is read or zeroed, since the mark may not name that leg
  (`architecture.md`, Repair, Forced start). The primary acts on a mark only
  from a request that counts as delivered (CN8; `reqFromRpc`, as for
  CN14's sweeps): a converge of any other request — the one the startup
  reconcile loaded from the store (CN2), the only such request a converge
  takes (CN8) — converges every group as with no mark, and the cntlr's
  read names each mark of a held request that does not count, a held one
  after a newer `SyncupCntlr` was refused for a failed save among them, in
  its verdict (CN30), so the worker re-sends the `SyncupCntlr`, which
  carries the mark only while it still stands. Reason: such a request can carry a mark the worker has
  cleared since — the clear changes only etcd, the copy on disk changes
  only when a `SyncupCntlr` reaches this agent and its save puts it in place
  (`dnagent.md` SH5), and the refused request may be the clear itself —
  and a start from that mark's leg, stale by then, would zero the member
  with the newest data: after a reboot no array runs, and a converge acts
  on a mark once it reads the array not running (below).
  Each pass that acts on the mark, in this order:

  1. An array of the group that runs leaves the mark waiting: the member
     reconciliation runs over it as it does without a mark, and nothing
     below runs; one that holds a member that is not a dm device is the
     group's error, as it is without a mark (above). md shows a broken
     array's "array_state" as write-pending, a running state (above),
     during each superblock write it makes to a dead member while it
     retries a copy (`cnagent_integtest.md`, Lab facts), so a pass cannot
     tell such an array from one that runs. A read names the forced start
     once it reads no array of the group running, a broken array read
     between two such writes among them (CN30): the start when the checks
     of steps 2 and 3 hold, and otherwise, while an array of the group is
     there that this step would stop, this step's stop alone. The converge
     that name brings acts on the mark when it too reads the array not
     running, and leaves it waiting otherwise, and the next read that reads
     the array not running names it again. Reason for the stop's name: a
     mark written while the leg that kept the data is still dead is meant
     to stop the broken array before that leg is back (Known limits), and
     the checks do not hold while it is dead, so without the name a pass
     that read the array running would leave the stop to the leg's return.
     While a read of a request that counts as delivered finds the array
     running it names nothing for the mark, and no converge runs for it. A
     read of a held request that does not count names the mark as stored
     whether or not the array runs (above; CN8, CN30), and the converge
     that name brings leaves the mark waiting while the array runs. An
     array that holds a member that is not a dm device, read broken, meets
     the refusal below, which no read names. The mark
     waits until a converge acts on it, or until a request hands the agent
     none: the worker's clear (`dnv-worker.md` AR13), the operator's
     withdrawal of the mark (`architecture.md`, Repairs,
     `ForceStartGroup`), a finish of the group's repair that retires the
     bad leg the mark names (`architecture.md`, Repair, Forced start), or a
     request by which the cntlr builds no array of the group, a standby's
     or one at a level that builds none (CN19). A converge of a request
     that does not count as delivered (CN8) acts on no mark either, and the
     held request counts as delivered no more once a newer `SyncupCntlr` is
     refused for a failed save. An array of the group that does not run —
     broken, or inactive — is stopped, by the node sysfs named, but only
     when every member it holds is a leg wrapper of this cn naming the
     cntlr's sp, the test by which the sweep calls an array ours (CN21);
     one that holds any other member — no dm device, or a dm device of
     somebody else, such as a co-hosted dn agent's export device in an
     array udev assembled — is the group's error, and nothing stops it. The
     stop is verified as the sweep verifies one (`Md.Gone`); a stop that
     fails is the group's error and ends the pass for the group, and so is
     a verify that does not answer, though the stop may have gone through:
     "array_state" reads EBUSY from the moment md marks a stopped array
     deleted until its "md" directory goes (the md walk, above). Reason:
     such an array serves nothing and holds its members, so mdadm could
     neither zero them nor assemble the named leg, and a forced assembly
     that fails can itself leave one that holds the named leg. Reason for
     the member test: an array with a member that is not ours may serve
     someone else, so the forced start stops no array the sweep would leave
     alone, and the operator stops it. Nothing stops an array that runs:
     the mark is for a group whose array does not.
  2. The named leg is a member the forced start keeps, it is available
     this pass, and its superblock read (The superblock read, below) answers
     and shows a full member: the role of a place in the array and no copy
     position. Otherwise the group's row reads `RES_STATUS_ERROR` saying
     what it shows instead, and the pass ends for the group. Reason: md
     writes a copy position on a member it was copying onto, so a
     half-copied leg is refused here, and md starts no array from one alone
     anyway; and a read that fails is no answer, never "no superblock".
     A bad-block list on the read is a refusal an override passes, of the
     kind `BAD_BLOCKS` (`badBlocksRefusal`): it does not end the checks,
     which go on to step 3, and it is judged with step 3's at its end. Reason: the start drops
     the list (step 5), and
     md then serves the regions it listed from what the leg holds there; on
     a half-copied leg that md marked in sync by mistake (Known limits)
     those are regions it never copied, another pool's bytes among them, so
     the drop is the operator's choice, which `InspectGrp`'s list length per
     member and the dry run's update show first. A named leg that is a new
     leg of the open repair, which is no leg of the `leg_list`, and carries
     a bad-block list is a second refusal, of the kind `COPY_TARGET`
     (`copyTargetRefusal`), met right after the list's and judged the same
     way. Reason: md ends a copy onto a repair's new leg, once the leg it
     copied from comes back before the broken array is stopped, by marking
     the new leg in sync with the regions it never copied in its list, and
     writes a list onto the leg that came back too, with the same change
     count (Known limits); the leg that kept the data is the one to start
     from, and a word of its own for the new leg keeps `BAD_BLOCKS`, which
     that leg needs, from also passing a start from the copy. The guard
     holds while the repair is open: after its finish the leg is a leg of
     the `leg_list`, and a leg of the list md re-added earlier looks the
     same.
  3. Every other member the forced start keeps, the open repair's bad leg
     excepted, is available this pass and its superblock read answers, each
     read before step 4 zeroes any; otherwise the row names the first that is
     not, and the pass ends for the group with nothing zeroed. The bad leg is
     read too when it is available, and compared as below when its read
     answers; it is never waited for and never zeroed. Each of them, the bad
     leg among them,
     that is a full member of the named leg's identity with a higher change
     count is a refusal an override passes, of the kind `OLDER_LEG`
     (`olderNamedLeg`), which names that member and both counts; the checks go
     on past it. Once every such member is available and its read answers, the
     refusals of step 2 and of this step that the mark does not pass are the
     group's error (`forcedStartRefused`). The mark passes a refusal when its
     `override_list` names the refusal's kind, and passes every kind when it
     carries the force a mark an older gateway wrote can carry
     (`ForcedStart.force`; `forcedStartPasses`; `architecture.md`, Upgrade in
     lockstep); the gateway alone judges `PARTIAL`, at the mark's write.
     Nothing is zeroed. The error reads "forced start refused (", the kinds'
     words ("bad-blocks", "copy-target", "older-leg"), each once in the order
     met, joined by
     ", ", then "): ", then each refusal, joined by "; ", so the row, cut to
     the row text cap (`architecture.md`, Live-state reporting), keeps the
     kinds at its head; and a Warn record, `forced start refused`, names the
     group, the named leg, each such refusal whole, its kind's word first, and
     the words of the kinds the mark passed among those met. Reason for
     meeting them all: the operator names each override, so the dry run (CN31)
     shows every refusal, passed or not, and the record and the row every one
     the mark does not pass, the row with their kinds at its head, before the
     operator chooses; and an override given for one kind passes no other, so
     passing a bad-block list never also passes a member with newer data. The
     bad leg is neither waited for nor zeroed, because the repair replaces
     it: the finish retires it with its data kept, and the move to ABORTED
     ends the open repair with the leg still in `leg_list` as it is, where the
     identity check of the member reconciliation refuses its add (Member
     reconciliation, above). It is compared all the same, as it can hold
     newer data than the named leg, which a start from the named leg would
     leave out of the array with no word; a started repair's bad leg left the
     array before md copied onto the new leg, so its count is lower and it
     brings no refusal.
     Reason for the count: within one identity md raises the count on
     every change of the array, so such a member holds newer data than the
     named leg, which the zero and the copy from the named leg would lose,
     as when the mark was written over an array that ran; across identities
     the counts mean nothing, and a member that is not full holds no whole
     copy, so neither is compared.
  4. Each of them whose superblock read of step 3 shows a superblock has it
     zeroed and read again; one whose read shows none counts as zeroed, and
     no zero runs for it. A zero that fails or is killed, a superblock read
     that does not answer, or one that still shows a superblock, ends the
     pass before any assembly. Reason for zeroing only a member that shows
     one: the zero names the 1.2 format (The superblock format, below),
     with which mdadm fails the zero of a member that carries none
     (`cnagent_integtest.md`, Lab facts), and mdadm's own force flag on the
     zero, which would let such a zero through, also drops mdadm's refusal
     of a member an array holds. Reason for the read: the agent takes no tool's answer for
     a member's superblock (The superblock read, below), and a member whose
     zero did not take would keep the old identity beside the named leg's
     new one.
     Reason for the zero: step 5 hands mdadm
     the named leg alone, so the array starts from that leg whatever the
     others hold, and the zero settles what becomes of the others after
     the start. A zeroed member's later add is a fresh add, which md copies
     whole from the array, so none comes back in sync with data of its own
     (the new identity of step 5 guards the same); and a zeroed member is
     no candidate of a later assembly (case 2, above). The price
     is a full copy of each other member, which a half-copied one needed
     anyway. Zeroing every member before the assembly keeps each pass
     whole: a member a pass zeroed before it ended reads blank at the next,
     which counts it as zeroed and goes on; a member that comes back with a
     superblock newer than the array, which md would trust, cannot arise.
  5. The array is assembled from the named leg alone with mdadm's run and
     force flags and a new identity (`Md.AssembleForced`). When that fails,
     the same pass reads what the failed run left: it stops an array of the
     group that does not run, under step 1's member test, and takes one
     that runs, which a killed run can have started in the kernel, as
     started. A second run drops the named leg's bad-block list in place
     of giving it a new identity, mdadm taking one superblock update a run,
     in two cases. When the first run started the array and the named
     leg's superblock read of step 2 showed a list: such a start keeps the list, so
     the pass stops the array, under step 1's member test and verify, and
     starts it again. And when the first run failed and the named leg's
     superblock, read again, shows an identity other than the one step 2
     read. A second run that fails is read again the same way, and is
     otherwise the group's error, with both runs' outputs when the first
     failed and with the second's alone when the first started the array;
     a first run that failed and left the identity as it was is the
     group's error, and the next pass runs the first run again; a stop between the two runs that
     fails is the group's error, the array running under its new identity
     with the list, and that start is not done: a Warn record names the
     group, the named leg and the stop's error, and the converge drops the
     group's acted mark (CN28), so the mark stands and acts at the array's
     next stop (Known limits). Reason for the identity: a leg of the
     old history added later is then copied whole, never re-added from the
     bitmap, which would leave the array serving two histories at once
     (`cnagent_integtest.md`, Lab facts). Reason for the drop: a list the
     kernel takes makes md serve IO errors over regions the leg holds, as
     a stop of the array after the leg came back writes one, and a list
     with an entry of length zero, which such a stop can write too, is one
     the kernel refuses to import at all (`cnagent_integtest.md`, Lab
     facts). Reason for its gate: mdadm writes a run's update into the
     member's superblock before the kernel takes the member, so a first run
     the kernel refused for that list has already given the leg its new
     identity, which the second run keeps, while a run that failed before
     the write leaves the old one, and a second run would start the array
     under it; so the array never starts under its old identity. A Warn
     record names the group, the named leg, the members zeroed, a member
     read blank counted among them, and the updates of the runs that
     started the array.
  6. The member reconciliation (above) then adds the zeroed `leg_list`
     members, and the repair's add (A group's repair, above) its zeroed new
     legs under the add's conditions; md copies each whole.

  The agent never clears the mark: the worker clears it from the primary's
  report once the row reads `OK` with a member in sync on a leg whose own
  row reads `OK` and the group's reading names the mark as the acted mark,
  the one whose forced start this agent process ran, a start whose stop
  between its two runs failed excepted (CN28;
  `dnv-worker.md` AR13), and until then a pass that finds the
  array not running starts it again from the same leg. A pass whose
  forced start ends in an error — a wait for a member that is not
  available, the named leg or one of step 3, or any error it ends in by
  itself: a stop that fails or does not verify, a refusal of the named leg
  or of another member, a superblock read, a zero or an assembly that
  fails or does not answer — leaves the mark standing, and so does a pass
  whose read of the group's array before step 1, the md walk's or the
  array's own, fails while the mark stands, as when it does not answer or
  finds two arrays that hold legs of the group, since that pass cannot
  tell whether the array runs. Nothing in the agent runs the converge
  again for it (CN10, No converge in the background): a read names the
  forced start once its checks pass and the named leg and every member the
  start would zero serve, and, while an array of the group that does not
  run is there, step 1's stop whatever the checks say (CN30), and the
  converge of the worker's re-send tries again from the first step. That
  covers a step that failed for a passing reason, such
  as a run killed at the soft timeout, a stop that went through
  unverified, a first assembly that left the old identity or a member
  that serves again. Once no array of the group is there, an error that
  lasts, such as a named leg that is no full member, is named by nothing,
  and neither is a member that stays dead; a stop a layer above refuses is
  named by nothing either, short of a stop refused by a
  process that holds the array open: md's holders listing does not show
  that process, so every read names the forced start (Known limits). A pass whose forced start
  starts the array leaves nothing for the mark: the array then
  runs from the named leg, and the worker's clear follows the primary's
  report of it. At a level that
  builds no group array the mark does nothing (CN19); and a layer above
  can hold an array of the group that does not run open, so that the stop
  of step 1 fails on that primary: at a level that builds thin pools the
  slice's concat over a slice's group, and at a level that builds clones a
  clone's dm-clone over its clone meta group (CN18; Known limits). A converge reports the forced start's rows; a read
  reads an array md left absent `RES_STATUS_MISSING`, and one it left
  inactive, as a refused assembly can, `RES_STATUS_ERROR` with its state
  (CN28; Known limits).

  A cntlr's read names the group's forced start (CN30) while a converge
  would carry it through to its zeroes and its assembly: the mark stands in
  a request that counts as delivered, no array of the group runs, an array
  of the group that is there passes step 1's member test and its holders
  listing shows no device above it, so no layer above blocks step 1's stop,
  and the checks of steps 2 and 3, run over the members the read finds
  serving (`planForcedStart`), hold. While those checks do not hold, the
  read names step 1's stop alone, by the same name, where a converge would
  make it: the mark stands as above, and an array of the group is there,
  does not run, passes step 1's member test and shows no holder. Once the
  stop is made, no array of the group is there and the read names nothing
  until the checks hold, so the stop's name brings at most one converge for
  each read that finds the array not running, and none over an array that
  reads running. Reason: the read runs the converge's own checks and step
  1's member test, and reads the holders that would refuse step 1's stop,
  so it names nothing for a member that is no leg of this pool or a device
  above that holds the array, and, with no array of the group there,
  nothing for a refusal that lasts — a named leg
  that is no full member, carries a bad-block list under a mark that does
  not pass `BAD_BLOCKS`, is a new leg of the open repair that carries one
  under a mark that does not pass `COPY_TARGET`, or is older than a member
  the start would zero under a mark that does not pass `OLDER_LEG` — nor
  while the
  named leg or a member the start would zero is not available, a kept new
  leg still provisioning among them, whose sides' provisioned flip raises
  the pool's revision (`dnv-worker.md` RW18); the open repair's bad leg,
  which step 3 never waits for and never zeroes, is compared only when it
  serves and its read answers, and its refusal as older than the named leg
  lasts too; and a name brings a
  converge that acts when it too reads the array not running (step 1),
  short of a stop refused by a process that holds the array open, which no
  holders listing shows (Known limits). Reason for the stop's name: step
  1, above.

  **The re-assembly.** A group's array that reads broken or inactive, with
  no forced-start mark in the group's record and the group's
  `operator_in_charge` flag clear, is stopped and assembled again by the
  assembly above, in the same pass, once nothing speaks against it: the
  array holds no member that is not a leg wrapper of this pool (the
  forced start's refusal to stop such an array, above), no device holds
  it open (its sysfs "holders" directory is empty), and the reading of
  its members is clear — every member the group keeps, its `leg_list`
  legs and the new legs of its open repair, is on a leg that is available
  and whose leg row does not read `ERROR`, the copy source's test (above),
  and its superblock reads (The superblock read, below); every superblock
  read is a full member's, a place in the array and no copy position,
  with no bad-block list, all of one identity; no new leg the repair took
  back from a retired leg carries one, since only the take-back check (A
  group's repair, above) may let such a leg in; and at least one member
  carries a superblock, a member that carries none being left to the
  member reconciliation's add, as at any assembly. Otherwise the array stays as
  it is and the group's error names it broken and says why. A mark held
  from a request that does not count as delivered, which the pass does
  not act on, holds the re-assembly too, since the operator's choice of a
  leg may still stand. Reason: a broken array is md's own record that
  every member failed under IO, or the last one in sync; a stop writes
  nothing to full members that come back, and mdadm's plain assemble then
  starts the array from the newest members and leaves an older one out,
  which the member reconciliation adds back from md's bitmap
  (`cnagent_integtest.md`, Lab facts). A half-copied member, a bad-block
  list and two identities are the cases where only the operator knows
  which leg holds the data, and a member not read may hold the newest
  copy. A leg row that reads `ERROR`, as a disk that returns errors on
  writes leaves it, keeps the re-assembly off, since the array would
  break again at the next write and a stop and an assembly would follow
  on every round. The reading is made before the stop: a stop with a
  half-copied member back can write a bad-block list onto it (Known
  limits), a member the reading refuses already; once stopped, the
  group's array is absent and its assembly is the ordinary one above, a
  failure of which is re-driven as any build failure is, by the read's
  name of the absent array (above). md refuses to stop an array a device holds open: at a level that
  builds thin pools the slice's pool devices hold every slice group array, and
  at a level that builds clones the dm-clone holds its clone meta group's
  array, so the re-assembly acts only where nothing holds the array, as
  after an operator steps the level down; elsewhere the broken group's
  `ERROR` row brings the failover or the cntlr replacement, whose new
  primary assembles the group once its legs are back (`architecture.md`,
  Known limits). A stop or an assembly that fails, and a listing of the
  holders that does not answer, are the group's error, a row: a read
  names the broken array again while the re-assembly would act, and the
  absent array once a stop went through (CN30). A reading that is not
  clear is named by nothing, and the read's verdict brings the converge
  once it is.
  An array that reads inactive is re-assembled as a broken one is: an
  assembly stopped after md added a member leaves one. An assembly that
  fails in a pass is followed by a read of the array in the same pass:
  one that does not run is stopped when every member is a leg wrapper of
  this pool, so that the next assembly finds the legs free (the forced
  start's own clean-up, above), and one that runs after all is the
  group's array, while the group's `operator_in_charge` flag is clear.
  Every `--create` and `--assemble` runs under `MdBuildTimeout` in place of
  the soft timeout (`dnagent.md` SH15): on a node that builds many arrays at
  once an assembly can outlast the soft timeout. An Info record
  ("array assembled again") names the group, the node stopped and
  the node started, once the assembled array is there: the agent mended the
  group alone (`log.md` R6).

  A group whose `leg_list` holds a provisioning leg (CN9) is
  **deferred**: no superblock read is taken and none of `--create`,
  `--assemble`, `--add`, `--fail`, `--remove`, `--stop` or
  `--zero-superblock` runs, no
  `CnGrpName` is built, and `grp_id_to_md_raid` reports
  `RES_STATUS_PROVISIONING`. The assembly cases above and the forced start
  are evaluated only once every `leg_list` leg of the group is
  provisioned, so a forced-start mark on a deferred group waits until
  then. (An unprovisioned new leg of a repair does not defer the
  group (CN9): a new leg joins only once it is available.) Deferral here is
  decided by
  the group's own legs only: a group that CN9's prefix truncation keeps
  out of its slice's concat because an earlier group is deferred still
  assembles its array normally — it is the concat that waits, not the md
  layer (CN13).

**The superblock format.** Every dnv array carries md's version-1.2
superblock, which sits 4 KiB into a member, inside the meta region no host
writes (`architecture.md`, Group on-leg layout: meta region, data region,
health block). The create, both assemblies and the zero name that format
(`--metadata=1.2`; one helper builds them, `mdFormatArgs`): the create and
the assemblies right after the md device, the zero right after its mode
word, so that each command ends with its members. An add, a fail, a remove
and a stop name none: mdadm refuses the flag in its manage mode, where an
add writes the array's own format, and a stop reads no member
(`cnagent_integtest.md`, Lab facts). Reason: without the flag mdadm reads,
of every superblock format it finds on a member, the one whose array was
created last, and the 0.90 and 1.0 formats sit at a device's end, which on
a leg holds a host's data or a recycled extent's old bytes. A superblock
there of an array created after the leg's own — one a host makes on a
volume whose end maps there, or one a host of an earlier pool left on an
extent that a repair gives to a new leg of an older array, whose superblock
carries that array's first creation time — makes a plain assembly refuse
the leg for the name it reads, and would make a plain examine read the
host's name and so let the stock incremental assembly take the leg, which
is why the md assembly mask's examine names the format too
(`architecture.md`, Components: invocation reference); a plain create or
add over such a leg goes through (`cnagent_integtest.md`, Lab facts). With
the flag mdadm reads only dnv's superblock, where the agent's own read
reads it (The superblock read, below). The flag also changes the zero: it
removes only the 1.2 superblock and fails on a member that carries none,
which the forced start allows for (the forced start, above).

**The superblock read.** The assembly, the forced start, the re-assembly,
the inspect (CN31), the take-back
check, the identity check of an add, and a cntlr's read for its names of an
absent array and of a forced start (CN30), decide from one read of each
member's superblock area, which the agent reads itself
(`Md.ReadMember`): one O_DIRECT read through the OsClient
(`OsClient.ReadBlockDirect`; `osclient.md`, ReadBlockDirect) of the area
where md's version-1.2 superblock sits (`mdSbOffset`), and, when the
superblock's feature map says its bad-block list is not empty, one more of
the window that holds the list. The agent parses the area in the kernel's
version-1.2 superblock layout: the identity, the change count, the
member's role, its copy position, the length of its bad-block list and
whether that list holds an entry of length zero, which the kernel refuses
to import, the array's number of places, and the role table, the role md held each
member in when it last wrote the superblock, which mdadm's degraded gate
weighs (the assembly, above). A
read that fails or does not answer is an answer of its own, the error,
never "no superblock"; an area that answered with no superblock magic holds
none; a superblock of another version or another place, a member number past
its roles, or a checksum that does not match, is an error too, so a torn or
foreign block never passes for a member. Only a leg that serves is read: in
a converge one available this pass, in a read one whose path the read finds
serving and, for the names of an absent array and of a forced start (CN30),
one the converge would find available as a read reads it, as for a
`RedundNone` group's dm-linear (above; `readAvailable`), so the leg's
wrapper is there, resumed, not read-only and the whole-size dm-linear over
the head the lookup finds, as the converge's own wrapper step would leave
it; a read through a suspended wrapper would wait
for its resume, and one through a wrapper over another number would read
another device. Reason: mdadm's `--examine` answers a read of the member that fails
with an IO error — once the path's failfast has expired, or while the
member's disk returns errors behind a path that stays live — exactly as it
answers a member with no superblock, with the same message and exit status,
and that answer would send the assembly into case 1 and `--create
--assume-clean` over live data, or let a take-back copy over a leg that holds
newer data; only the agent's own read tells the two apart. The read is
O_DIRECT because md writes a superblock with bios of its own, past the
member's page cache, so a buffered read can answer an old copy. The read
can wait for as long as the leg holds the IO: on a leg whose disk node
stalls while its path stays live and optimized, without limit (Known
limits). mdadm
reads no member in the agent but at its create, assemble, add and zero.

**What a killed mdadm means.** A run that did not answer (killed at the
soft timeout, never started, ctx cancelled: `agent.Reported` is false) is
an error and must never read as absent. A `--create` that is killed between
its members' superblock
writes — mdadm writes them one after the other, and a slow write to one
leg's side can outlast the bound of an array build (`MdBuildTimeout`), a
longer one than the soft timeout, which makes it rarer — leaves one leg
with a superblock
that counts both legs as working and the other with none: the next
converge takes case 2 from that one leg, without `--run`, and mdadm
refuses to start a lone leg whose superblock counts another leg, leaving
no array (`cnagent_integtest.md`, Lab facts), while a cntlr promoted after
it meets the same refusal from the same lone leg; an inactive array the
create killed partway left is stopped in the same pass (above). Only an operator's forced
start from the leg that carries the superblock recovers the group; the
group is new — a slice group of a new pool, a group `GrowSlice` appends, or
a clone meta group with no dm-clone over it yet — so no data is lost.
`Md.ZeroSuperblock` names the 1.2 format, so mdadm fails a zero whose read
of the member fails, as it fails one of a member that carries no 1.2
superblock (CN12, The superblock format). A zero killed at the soft
timeout is the group's error for the pass, though mdadm may have written
it, and the next pass, in the converge the read's name of the forced start
brings (CN12, the forced start; CN30), reads the then blank member and
counts it as zeroed with no zero run. A
forced assembly killed after the kernel started the array, of either
form, is taken as started when the same pass finds the array
running; a killed first run that left none goes on to the second form only
when it wrote the leg's new identity first, and is otherwise the group's
error, as a killed second run is (CN12, the forced start).

**Nothing in the agent runs mdadm --detail** (CN21, CN28). It loads the
superblock from the first array member that opens; when that member's DN
side has gone, the read sits in the multipath head's requeue list until the
path's failfast expires — the controller stays live until its keep-alive times
out, error recovery starts after it, and the fast IO fail timeout runs from the
reconnect that follows — or without limit while another path of the leg stays
live and none can serve (`osclient.md`, Exported raw helpers and the probe-IO
carve-out), far past the soft timeout. A read's probe killed that way would
read the group's row `ERROR` for a member fault the leg row already reports,
and that row counts toward cntlr health: it would fail the primary over. What
the sweeps, the member reconciliation, the md rows and the pool concats need
about an array they read from sysfs, which touches no member device and
therefore cannot block on a dead leg (only the superblock read, above,
reads a member, and only of a leg that serves): `ListArrays` walks "/sys/block" for the array nodes
(numbered or named, above), reads each array's "array_state", and names each
member through its "block/dm/name" under the array's "md" directory — which is
what attributes an array to an sp, and a member with no such attribute is not a
dm device at all. `Md.Walk` makes the same listings and dm-name reads (not
"array_state"), once per converge for the md groups (above), under a different
rule for an array that did not answer: `ListArrays` keeps the strict one — one
array whose "array_state", "md" listing or member dm name did not answer fails
the whole md enumeration, because a removal decision needs the whole node; that
is the sweep's "enumeration failed: md arrays …" and a `ReplyCodeLeftover`,
never a row, and the worker counts a Leftover reply as accepted, so it does not
reach cntlr health — while `Md.Walk` records such an array as unanswered. The
md walk of a cntlr's read, `Md.Scan`, makes `ListArrays`' reads once and serves
both rules: its group rows and concat rows read it under `Md.Walk`'s, its
verdict under `ListArrays`'. `Md.Gone` verifies a stop from the same
"array_state": only an absent directory or clear counts, never inactive, which
is an assembled-but-not-running array that pins its members just as hard. A
read that fails is an error, never gone — the EBUSY a stopped array's
"array_state" reads until its "md" directory goes (above) included:
`stopArrayVerified` logs that verifying an md stop failed and reports the array
as a Leftover, which the worker re-drives, and the forced start's stop
that does not verify is the group's error, re-driven by the read's name of
the forced start (the forced start, above). "mdadm
--detail --scan" is deliberately not the enumerator: it loads superblocks. The
node a sweep stops is the one sysfs named — never the `CnMdDevName` link under
"/dev/md", which depends on udev having run.

**The recopy.** A forced migration cancel after the cutover marks the
migration's leg (`Leg.recopy_revision`, `architecture.md`, Migrations, The
forced cancel): its one side, the migration's source, serves the leg's
content as of the cutover, which md counts whole. A repair's move to
ABORTED marks each of its bad legs md did not hold in sync the same way
(`architecture.md`, Repair; `dnv-worker.md` AR11): md may have copied part
of the new leg and cleared its record of the regions written meanwhile,
so the bad leg, once it serves again and its repair is no longer open, is
a marked leg like any other here, added fresh and copied whole rather than
taken back by a plain add. Every primary's pass
looks such a leg up in its walk, on both channels, and reads whether its side alone
serves it on this node (`legServingSide`, `subsysView.servingSide`): every
live controller of the leg's subsystem has that side's address and one
reads live and ANA optimized, none of another address can take IO again,
and no controller's address read failed to answer (CN28 gives the leg
row's reason). The converge copies the leg again
(`recopyLegs`, in the member reconciliation), one leg of a group a pass:
for a leg of
an md-raid1 group's `leg_list` whose mark carries a revision this
incarnation has not acted on (`cntlrState.recopies`), that is no bad leg
of an open repair, is available, is served by its own side alone, and
beside a member in sync on a leg that is a copy source (`hasCopySource`),
it fails and removes the leg's member if md holds it, zeroes its md
superblock where a reading shows one (a member read blank counts as
zeroed), and adds the leg fresh (`Md.AddFresh`), so md copies it whole
from that member; it logs `leg copied again for its recopy mark` and
records the mark's revision. A marked leg md does not hold whose
superblock carries another identity than the running array's is no
recopy: nothing zeroes it, the add loop's identity check refuses it as it
refuses a plain add (`legListAddRefusal`), and its mark stands, so a
forced start's kept bad leg or an operator's leg of another identity keeps
what it holds. A marked leg the recopy does not take up in a pass is not
added by a plain add either: it waits for the recopy. Reason: the leg of
an aborted repair's mark is out of the array, and a plain add would take
it back by a short copy. A second marked leg of the group,
as two forced cancels leave, waits for a later pass, once the first is
back in sync, so the recopy never fails the group's last member in sync. Both channels report that
revision in the group's reading while the request's mark carries it
(`GrpInfo.leg_id_to_recopy_revision`, `recopiedLegs`), which the worker's
clear reads (`dnv-worker.md` AR13); each converge drops the memory of a
leg whose request carries no mark or another revision (`keepRecopies`).
A read names the member of a leg the converge would copy again, under
`agent.LeftoverKindMdMember` (`recopyDue`, CN30), so the worker's re-send
brings that converge once the leg's side alone serves it. Reason for the
serving-side test: until the destination's controller is gone, a fresh add
could copy onto the destination, which the cancel throws away; reason for
the zero: a plain add after an agent restart between the remove and the
add is then a whole copy too, never a re-add from the bitmap. The memory
lives in this incarnation alone, so an agent restart copies the leg once
more, which costs time and, beside a member in sync, loses nothing.

**The md check.** The worker asks for md's check of one group at a time
through the group's `md_check.request_epoch` (`dnv-worker.md` AR16). A
group suits a check, from the request alone, while it has no repair, no
forced-start mark in its record, no operator-in-charge flag and no leg
with two sides, which a check would read whole through the destination's
dm-clone (`mdCheckSuits`); the mark of a request that does not count as
delivered keeps the check off too, though the pass does not act on it
(CN8; The forced start, above). A primary's converge, from the array as
the pass left it, while the array runs (`stepMdCheck`): with a request,
a check md runs is stopped (writing "idle") while the group does not suit
a check or the array is degraded, whoever started it, an operator
included, so that, while a request stands, a repair's copy does not wait
behind it, and forgotten once the stop is written, so it starts again
once the group suits one; otherwise one this agent process has no memory of is
adopted as the request's. While md reads "idle" and this process holds no
check for the request, one is started, when the group suits a check and
the array runs whole with two members or more, every one in sync, and is
not held read-only (md takes a "check" written to a read-only array and
starts nothing, so the start would be decided on every pass), by
writing 0 to "md/sync_min", where md would otherwise resume a check it
stopped, and then "check" to "md/sync_action"; md runs it at its own speed
settings. With no request, a check this process started and md still
runs is stopped, and the memory of it goes once the stop is written: a
stop whose write fails keeps the memory, so the next converge tries the
stop again. Any other check, such as an operator's this process adopted,
or one the system's own check timers start on a node that leaves them
unmasked (`architecture.md`, Components: invocation reference), is left to
run, and the memory of it goes at once. Every write that fails
is logged, and the next converge tries it again. One decision
(`mdCheckActionOf`) is what a converge does and what a cntlr's read names
the group by (`mdCheckDue`): while the group's row of the read reads `OK`,
a read names the group's md check where a converge, over the array the
read found and the memory the process holds, would start it, stop it or
adopt it (CN30), a name only a read gives, so a write md keeps refusing
brings a converge every second round at most. A converge whose member
reconciliation fails over a running array still steps the check, over the
array as its pass last read it (read again when the reconciliation changed
a member before it failed, `arrayAfter`), so the name is one a converge
cures whatever made the reconciliation fail; it stands only while the
converge's own read of the array does not answer — its read before the
member reconciliation, which its group row then reads, or its read again
after member commands that changed the array, while its group row reads
the command's error — and while the converge's in-sync guard holds where
the read's does not (Known limits). Not while the in-sync guard holds (The
in-sync guard, above): there the read's group row reads the guard's error
too, and neither channel acts, since the members md shows in sync may be
on legs that do not serve. Reason for the step beside a failed member
command: md starts no check while a resync or a recovery is due or runs,
and runs that sync in place of the check; it refuses a check while a sync
runs; the step stops a running check once the array reads degraded, so a
recovery that a member command made due waits behind it no longer than
the next step; a check's read error fails no member (below); and a stop
only ends md's own check; and without the step a reconciliation that
keeps failing, on a member no read names (an extra's fail or remove, an
add on a leg whose row is not `OK`), would leave the name standing with
no converge to cure it. Reason for the name: a request whose delivering
converge met an array read that did not answer would otherwise stand,
with no converge to come, until the sp worker's bound on a request ends
it (`MdCheckRequestBound`, `dnv-worker.md` AR16). Both channels end a
check of the request once md reads "idle" again
(`noteMdCheck`): done when md ran it to its end — its last action
("md/last_sync_action") the check, "md/sync_min" back at 0 and the array
whole — and forgotten otherwise, md having stopped it, as it does when a
member fails, so that a later converge starts it again from the array's
start; the group's reading names a done request (CN28). The agent keeps
which request a check was for, whether it started it, and whether md ran
it to its end, in memory alone (`cntlrState.mdChecks`), as it keeps the
acted forced-start mark: a converge forgets it once the pass leaves the
array not running, finds the array holding a member that is not a dm
device, cannot read the array, before its own member changes or after
them, at a level that builds no group, once the request no longer lists the group,
once the group's request names another check or none (above), and once
the cntlr is no primary; a member change that fails on a running array
steps the check as above, and keeps the memory where the array's read after
it does not answer or the in-sync guard holds; a restart forgets it, after which a check md still runs is
adopted again and one that ended is started again. Reason: md runs the
check itself, so the agent only starts, stops and reads it; the schedule
lives in the group's record (`dnv-worker.md` AR16), whose bound ends a
request no process reports done, so a memory a restart loses costs one
check run again.

md's check reads every member and rewrites from another member a sector one
member cannot read; a read error in a check does not fail a failfast
member. A sector whose rewrite lands is healed, and md counts it only in
"mismatch_cnt", which is no health (below); one whose rewrite fails too goes into that member's bad-block list, md marks
the member "write_error" and "want_replacement", keeps it in sync and reads
that range from the other members from then on (read in the kernel's md
raid1 code and seen in the lab on the 7.0 kernel). The reading of a running
array therefore counts each member's ranges, by leg, in "dev-*/bad_blocks",
which lists every range md records, acknowledged or not (CN28), and no leg
row changes for them: the worker's leg repair reads the count and replaces such a leg from a
leg clean of ranges, while the leg, which serves every other region, stays
a copy source of another leg's repair (`dnv-worker.md` AR8). A repair's bad
leg whose member carries ranges is failed out of the array for the new leg
though it serves with an OK row, as one that cannot take a member is, while
another `leg_list` member md holds in sync, bad legs aside, carries none
(`repSteps`, `cleanKeeper`); with none such, the repair waits, since its copy would bring
the ranges back. md's "mismatch_cnt" is not health: the legs differ
wherever the pool has not written ([D15]), so it counts those regions too
(`architecture.md`, Known limits).

**Why a repair waits.** The step that adds a repair's new legs
(`repSteps`) and the take-back check after it (`takeBackStep`) name one
reason they hold the repair back, from the same reading and the same tests
they decide by, and the repair's verdict carries the text as `waits`
(CN28), cut to the row text cap of `architecture.md`, Live-state
reporting, on a read and on a converge alike. The reasons, in the order the
tests meet them: for a STARTED repair, or a CREATED one whose abort
flag the request does not carry, the first new leg the array lacks that the
step cannot add — its side not provisioned yet, or the leg not available
otherwise (on a read: its leg row does not read `OK` or the leg does not
serve, CN30); for a STARTED repair, the first new leg no member in
sync can feed (`hasCopySource`). For such a CREATED repair: no member in
sync on a leg whose row reads `OK` and that serves to keep the data
(`keepsData`), as on a new primary before its first probe round (CN11); a
bad leg md holds in its place while it serves and carries no bad-block
range; or one that serves with ranges while no other `leg_list` member md
holds in sync, bad legs aside, is clean of them (`cleanKeeper`). Last, for
a new leg taken from a retired leg, no member that keeps the data whose
superblock the check can compare it with. The text is the first reason
met, save that for a CREATED repair the keeper reason of `keepsData`, or a
bad leg's reason, replaces one about a new leg the step cannot add; the
take-back check's keeper reason replaces none. A
verdict that says neither started nor abort confirmed with none of these
names what md still holds (`heldWaits`): for a repair whose abort flag the
request carries, the first new leg md holds without a place, which keeps
the abort from being confirmed; and for an open repair whose every new leg
holds a place, the first bad leg md still holds, which keeps the verdict
from saying started. A verdict that moves the repair names nothing. The
take-back check's refusal is the verdict's `refusal`, not this text. Like
the refusal, the text is for people: the worker logs it (`dnv-worker.md`
AR17) and no rule reads it. Reason: a repair that waits changes nothing in
etcd, so without the text the operator cannot tell why it does not move.
An array that does not run gives no verdict (CN28); the worker names the
group's row instead for a CREATED repair (`dnv-worker.md` AR17).

CN13. Per-slice pools (`pool.go`; primary only). Per slice of
`id_to_slice`: the multi-target dm-linears `CnPoolMetaName` (meta group
devices, `meta_grp_list` order) and `CnPoolDataName` (data group
devices), tables via stdin; then the thin-pool `CnPoolFinalName` with the
block size in sectors and the low-water mark derived from the data
device's blocks and `low_water_mark_pct` as `architecture.md`, Primary
cntlr, states — a zero percentage never reaches that arithmetic, since
CN8's conf gate refuses the request before any planning runs; above one
hundred passes a zero mark; nothing is clamped in either direction. A
fresh pool needs its metadata to read zero, and it does: a side of a meta
group is zeroed over its whole leg span before it is ever exported, with
an actual write of zeros rather than a discard whose read-back is
hardware-optional (`architecture.md`, Side provisioning protocol).

The targets are the slice's own groups; a clone meta group (CN12) is the
target of no concat. Each concat target names its group's device by
number: a `RedundNone` group's `CnGrpName` by its `dmsetup info` number,
an md group by the number CN12 reads from the array the group's match
finds. A group the match gives no array — none holds its legs, two do, or
the md walk could not read the group's own array or list "/sys/block" —
fails its concat
for the pass: the live concat is left as it is, the failure is reported
the way any unbuildable concat is (below; CN28), and the converge skips
that slice's pool step, and with it the slice's snapshot messages, until
its next pass, so a snapshot whose messages that pass sends is torn
(CN14, "A torn snapshot is reported").

The pool table carries no feature arguments but one, so dm-thin's
defaults apply otherwise. dm-thin then writes every block the pool
provisions whole before a host can read any of it, because the table never
asks it to skip block zeroing (the "skip_block_zeroing" feature, which
`architecture.md`, [D15], rules out): that is what keeps the never-zeroed
part of a data leg unreadable, and what CN12's `--assume-clean` rests on. A
pool out of data space queues writes and then fails them when its own
timeout runs out (`architecture.md`, Known limits).

**Discards during a migration.** While a leg of any group of the slice,
in the request, has two sides or more, which only a migration gives it,
the pool table carries the one feature `no_discard_passdown` after its
four arguments (`1 no_discard_passdown`), and none otherwise. A host's
discard then still frees the block in the pool and goes no further, so it
never reaches a leg, where a migration's destination would mark its region
copied with no copy (`architecture.md`, Migration, Host discards stop at
the pool). The converge and the read compare the pool's four arguments and
whether its live table carries the word: dm-thin prints in its table line
exactly the features its last load asked for, so the word is there only
when a load put it there, and no other word is compared. A converge
reloads a live pool whose table is against the rule, either way, as after a
grow, and creates a pool with the feature when the rule asks for it, as a
new primary's in the middle of a migration; the read reports such a table
as any other pool table that differs. The pool row's details, its raw
status line, carry the pool's live discard word (`discard_passdown`,
`no_discard_passdown` or `ignore_discard`), which the worker's cutover
reads (`dnv-worker.md` RW18).

**The needs-check mark.** dm-thin sets a mark in the metadata superblock
when a commit fails, as when every leg of a data group is lost for a few
seconds, and opens a pool whose metadata carries the mark read-only,
wherever it is loaded. So before the primary creates a slice's pool device
it reads the superblock at the start of the meta concat with direct IO
(`readThinNeedsCheck`): a block whose magic is not dm-thin's, as a fresh
pool's zeroed metadata, carries no mark, and with no mark the pool is
created as usual. Only a pool device removed by hand between the step's
two `dmsetup info` reads of it is created by the step's second create,
unchecked. With the mark set it loads no pool and runs one
`thin_check --clear-needs-check-flag` on the meta concat in the background
(`thinCheckGate`, `startThinCheck`), which checks the whole metadata and
clears the mark only when the check passes, under `ThinCheckTimeout`.
The run is a background task of the agent's process (`dnagent.md`
SH27): its context derives from the root context with a trace id of its
own, the agent's stop cancels it and joins it (`WaitBackground`), and at
most `ThinCheckConcurrency` runs hold a command place at once, so the
checks of many slices take at most that many of the command places the agent's
commands share.

While a run goes on, the pool's row reads `RES_STATUS_PROVISIONING` with
the details "checking the thin pool's metadata", on the converge and on
the read. The converge that starts the run made its plan before it could
read the mark, so it reads the slice's thin rows `RES_STATUS_MISSING` and
each td's raid0 and ns-dev rows `RES_STATUS_ERROR`, as any pass whose pool
step fails does; from the next pass on, the read included, the plan holds
the slice as checking, every thin row of the slice reads
`RES_STATUS_PROVISIONING`, and every td waits as for a deferred slice,
since its raid0 spans every slice. The concats are built as usual. The
verdict names none of these rows (CN30).

A run that passes ends the slice's checking: the read finds the pool absent
and names it (CN30), and the converge the worker's re-send brings finds
the mark gone and loads the pool. A run that ends without a pass leaves
the slice checking for `ThinCheckRetrySeconds`; then the read names
the pool absent with the details "the check of its metadata may run again"
(`nameThinChecksDue`), and the converge the re-send brings runs the check
again. Once `thinCheckRefusals` runs in a row refused the metadata,
`thin_check` having run and exited non-zero, the pool's row reads
`RES_STATUS_ERROR` with `RES_REASON_POOL_META_DAMAGED`, its details the
last refusal, on both channels, the slice's thin rows
`RES_STATUS_PROVISIONING`, and the pool stays unloaded: every node meets
the same metadata, so the worker's shared-state class reads the reason
(`dnv-worker.md` HL2), the verdict does not name the row (CN30), and the
case stays with the operator (`operations.md`, Repair a thin pool's
metadata). A run that judged no metadata counts no refusal: one killed at
its time limit or stopped, and one that ends naming a device another
process holds open or an IO error of the device (`thinCheckCannotRead`),
as when a `thin_check` an earlier agent process left running still holds
the meta concat. A pass sets the count back to zero. While the metadata
reads damaged, the read looks at the mark: once it reads gone, as when
that earlier `thin_check` or an operator cleared it, the read names the
pool absent with the details "the needs-check mark of its metadata is
gone", and the converge the re-send brings finds no mark and loads the
pool. Reason: a refusal can also come from a cause of the moment that
`thin_check` does not name, which a later run does not meet, and the
damaged reason stops every failover for the pool.

The runs live in this incarnation's memory (`cntlrState.thinChecks`), and,
unlike a disk node's zeroing (`dnagent.md` DN9), neither a run's progress
nor its count of refusals is saved: an agent restart checks again from
the start, at the next converge that finds the mark. What a check that
passes does lands on the disk itself, as it clears the mark in the
metadata superblock (above). A pass that builds no pool for
a slice, as a demotion's, a level below the pools, a request that no longer
lists the slice or a cntlr the agent drops, stops the slice's run, waits
for it to end and forgets it (`keepThinChecks`), before the pass's sweep, so
no `thin_check` holds the meta concat when the sweep tears it down. A
pool that is already loaded is not read: a pool that a commit marks while
it is loaded serves read-only on that node, its row reading
`RES_REASON_POOL_NEEDS_CHECK` (below), until a failover or a level step
takes the pool down and the next load checks it. Reason: LVM checks a thin
pool's metadata at each activation the same way, a passed check proves the
metadata whole up to its last commit, and `thin_check` can run for minutes
on large metadata, far past an agent command's limit and a syncup's.

The pool's row (`slice_id_to_dm_pool`) reads the status line's state, on the
converge and on the read alike, its details the raw line (`poolHealth`); a
status read that fails reads `RES_STATUS_ERROR` with its error. A line that carries `Fail` in place of its numbers — dm-thin
failed the loaded pool — or `Error` — the status read could not read the
pool's metadata — reads `RES_STATUS_ERROR` with `RES_REASON_POOL_FAILED`: the
failure is a state of the loaded pool alone, and a new primary opens the
pool from its last commit, so it is the cntlr's own fault (`dnv-worker.md`
HL2). A line with needs_check reads `RES_STATUS_ERROR` with
`RES_REASON_POOL_NEEDS_CHECK`: dm-thin keeps that flag in the pool's
metadata and serves the loaded pool read-only, and a new primary checks
the metadata before it loads the pool (The needs-check mark, above), so a
failover cures it and the reason is the cntlr's own fault (`dnv-worker.md`
HL2). Every other line reads `RES_STATUS_OK`: a pool that
writes; one out of data space; and one whose mode reads `ro` with no
needs_check, which is a pool out of metadata space, since the table never
asks for read-only. dm-thin makes that pool writable again when a resume
finds a larger metadata device, so its cure is the metadata auto-grow
(`dnv-worker.md` AR6), which an error row would stop. The verdict names
neither error row (CN30): a converge opens no pool again.

`GrowSlice` arrives as longer group lists: the converge reloads the
concats with the appended targets and then reloads the pool. The pool
table carries the data length and the low-water mark derived from the
data blocks, so a data grow changes it, while a metadata grow changes
nothing in it, since the metadata device is named there, not sized;
dm-thin takes the data size from the table's length and reads the
metadata device's size, each only when the pool resumes, so the converge
that appended the groups reloads the pool even over an unchanged table
(`concatGrew`); no pool message is involved. A pass that grew the metadata
concat and stopped before the pool's reload, as one killed between the
two does, leaves a pool whose table matches; so every converge that does
not reload the pool for a grown concat also reads the pool's status
(noflush) and reloads the pool while its total metadata
blocks are fewer than dm-thin takes from the concat — the concat's size
capped at `ThinMetaMaxBlocks` blocks of `ThinMetaBlockSize`, the kernel's
own arithmetic (`common.ThinMetaBlocks`), so a pool that took its device
is never reloaded again. A status line that does not parse, a failed
pool's among them, or that carries needs_check is not judged: dm-thin
grows no metadata device under needs_check, and a reload would change
nothing on every pass. A read makes the same comparison and reports such
a pool's row `RES_STATUS_OK` with `RES_REASON_DIFFERS`, its details still
the raw status line, so its verdict names the row (CN30) and the worker
sends the `SyncupCntlr` whose converge reloads it.

A converge that reads that status also releases a metadata snapshot the pool
holds, whose held metadata root the line shows
(`common.ThinPoolStatus.HeldRoot`): it sends `release_metadata_snap`
(`poolHeldSnap`). Every reserve of the pool runs under this cntlr's object
lock or inside its converge (CN1, CN14, CN25), so a snapshot a converge
finds held is no live reader's: an agent died between a reserve and its
release, or the release failed. dm-thin keeps it in the pool's metadata, so
it outlives the process, and a pool created over that metadata — on the next
primary, or after a reboot — comes up holding it: so a converge that creates
the pool reads its status right after the create and releases a snapshot it
finds held the same way. Held, it pins the pool's metadata blocks until a
later reserve meets it, which may never come. A release that fails is
logged. The pool's row reads `RES_STATUS_OK` with `RES_REASON_DIFFERS` while
a snapshot is held, on a converge and a read alike, its details still the
raw status line, so the verdict names the row (CN30): a converge that
reloads the pool for a grown concat, and reads no status before it, or whose
release failed, and a read, bring the worker's `SyncupCntlr` whose converge
releases it. A line that does not parse, or whose mode reads `ro` — under
needs_check, or out of metadata space — is not judged: dm-thin serves no
pool message to such a pool, so a release there would fail on every pass. A
deferred group (CN9) is left out of both concats and out of the pool sizing
until it clears, and so is every group after it in the same list — the
concat takes each list's leading run of non-deferred groups, never a
filtered subset, because a target's offset is the sum of the lengths before
it and a re-inserted middle target would move every later group's data under
a live pool. Concat and pool tables are therefore built and probed at the
effective size, so a not-yet-grown pool is `RES_STATUS_OK` and not a
mismatch, and the grow completes on the converge that follows the last leg's
provisioning — out-of-order provisioning of two appended groups simply waits
for the earlier one. A grown group whose leg never provisions can be
withdrawn by the worker under the conditions of `dnv-worker.md` AR6, which
removes it from the request before any array is built from it. The serving
pool's `slice_id_to_dm_pool` row reads by its mode (above) — `RES_STATUS_OK`
for a pool that writes — and carries its raw `dmsetup status` line
throughout: the auto-grow of `architecture.md`, Automatic reactions, parses
that line, as do the gateway's read of a pool's space (`architecture.md`,
Storage pools, InspectStoragePool) and its status read (`architecture.md`,
Clusters, GetClusterStatus), and a `PROVISIONING` pool row would silently
switch auto-grow off. In the pool layers `PROVISIONING` marks only the
deferred resources, never the live ones. A concat may only ever grow, and
the agent enforces that rather than trusting the plan: when the live table
totals more sectors than the desired one, `ensureDmMulti` refuses the
reload, and the refusal is reported the way any unbuildable concat is —
"refusing to shrink the concat" with the live and desired sizes, as an
`ERROR` on `slice_id_to_meta` or `slice_id_to_data`, and "pool concat
missing" on `slice_id_to_dm_pool` — because the target list is the physical
layout of every block the pool above has already allocated: reloading a
shorter one remaps live pool data, after which dm-thin either refuses the
resume and leaves the pool suspended or accepts it and serves the wrong
device. That shape can only mean the effective state lost a group that is
already serving, which the provisioning deferral is never allowed to
produce, so the refusal leaves the live concat untouched for the reactions
or an operator to repair the group.

CN14. Thin volumes (`pool.go`; primary only). Per td and slice:
`CnThinDevName`, with the td's size divided evenly over the slices as its
virtual size, attached by `dmsetup create` of the thin table — preceded
by a pool message only when the control plane has not yet seen the td
materialized. A snapshot message requires a quiesced origin: when the
origin's thin volume device is live, the agent suspends it across the
message and resumes immediately after — a second deliberate, bounded
suspension beyond the window of `architecture.md`, [D12], held only for
the duration of one `dmsetup message`, short of a `dmsetup` command on
it that fails (CN16).

Three cases, decided per td by two request fields:

1. `created` true, any `ori_id` — nobody messages. `dmsetup create` of
   the thin table when the device is absent; the id is known to exist in
   every slice pool (`architecture.md`, sp role).
2. `created` false, `ori_id` zero — `ensureThin` messages the thin create
   of `dev_id` when the device is absent, then `dmsetup create`. A device
   already there is adopted as it is, the restart of this node's own
   build. A create that fails, whatever the failure, is followed by the
   pool's device headers, and the volume is built over the id only while
   they show it maps no block, or do not list it (below, A new volume's
   thin id). The pool may hold the id: the create is refused with EEXIST
   after a crash between the message and the create, after a message a
   previous primary already sent, and after an etcd restore handed the id
   out again while an old volume still holds it (`architecture.md`, Known
   limits). Or the message may never have been carried out or answered: a
   pool that takes no message — read-only, out of metadata space, or
   waiting for a check — refuses it with EOPNOTSUPP, while dm-thin still
   loads a thin table over an id that pool holds, and a message the
   `dnagent.md` SH15 soft timeout killed may have made the id. Reason for
   every failure: only the headers tell an id that holds another volume's
   data from one that does not, and a thin table over such an id serves
   that data to the new volume's host.
3. `created` false, `ori_id` non-zero — the pre-pass messages, and only
   it: the snapshot message of `dev_id` from `ori_id` per slice whose pool
   takes the message (below) and whose snapshot device is absent, inside
   the quiesce above when
   the origin's raid0 is live; then the thin loop's `dmsetup create`. A
   failed message is logged and tolerated, because the `dmsetup create`
   that follows decides the outcome: the pool may already hold the id
   after a crashed earlier pass, which the message's refusal says with
   EEXIST, an errno the command wrapper hands back in the error's type
   (`dnagent.md`, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`) and
   the torn rule below reads.

Both clauses are re-derivable from the request alone, which is why
`ensureThin` never messages a td with a non-zero `ori_id` whatever the
pre-pass did, and why no handoff between the two is needed.

A created td is never messaged on any pass — fresh primary after a
failover, startup reconcile from the local store (`dnagent.md` SH1 to SH3), a device
removed by hand, ever. `ensureThin` reads the device's info and, when the
device is absent, runs `dmsetup create` directly. If dm-thin refuses the
thin table — that create, or the reload of a volume whose table differs —
because the pool does not hold the id, with ENODATA, which the command
wrapper hands back in the error's type (`dnagent.md`, OS wrappers —
`dm.go`, `nvmet.go`, `nvmehost.go`), the row reads `RES_STATUS_ERROR` with
the dmsetup output in its details and the reason `RES_REASON_THIN_ID_LOST`
(`architecture.md`, Live-state reporting), which the worker's shared-state
class reads (`dnv-worker.md` HL2); the worker records `err_epoch`, and no
later converge sends a message either: pool-metadata loss surfaces as an
event for an operator instead of an empty volume under a live `dev_id`,
which is what an unconditional thin create would produce. This build is
the one place the reason is set, and only for a created td: an uncreated
snapshot's table meets the same refusal until its message has made the id,
and its row carries no reason, and a read's probe finds a created td's
absent volume `MISSING` with no reason (CN28). Reason: the worker
decides by the field, and a tool's wording is no contract. Standby cntlrs
build no thin volumes and are unaffected. The delete message a td leaving
`td_list` triggers is not gated on `created` (below).

**A new volume's thin id.** When the thin create of case 2 fails, whatever
the failure (`adoptThinId`), no device is there to read the id from, so the
agent reads the slice pool's device headers — each thin id the pool holds
and the blocks it maps, never a mapping — with
`thin_dump --metadata-snap --skip-mappings`, between a metadata snapshot's
reserve and its release, under the reserve, release and file rules of CN25
(`readThinHeaders`). The read runs once per slice per pass, at the first
such volume of the slice, and serves every other one of that slice in the
pass. An id that maps blocks is not adopted: the row reads
`RES_STATUS_ERROR` with the reason `RES_REASON_THIN_ID_NOT_ADOPTED` and the
blocks in its details, and no thin volume is built over it. An id that maps
none is adopted, and the `dmsetup create` that follows decides; so it does
for an id the headers do not list at all: one the create's message did not
make, which the thin table's create then refuses, or, since one read serves
the whole slice for the pass, one that a later volume's create message,
killed by the soft timeout after the kernel carried it out, made after the
read, a new empty id that the create then attaches. A reserve refused
because a metadata snapshot is already held, after CN25's release and
retry, is a wait: the row reads `RES_STATUS_MISSING` with the refusal's
text and no reason, which the converge's verdict names, so the worker's
re-send tries again (CN30). Any other failure of the read — a timeout, a
tool or option that is missing, a document that does not parse, a reserve
refused by a pool that takes no message, as its create was — reads
`RES_STATUS_ERROR` with `RES_REASON_THIN_ID_NOT_ADOPTED` and the read's
text. The verdict names no row of that reason (CN30), and the worker counts
it, for a td created or not, among the faults a failover cannot cure
(`dnv-worker.md` HL2): the pool and its ids live on the sp's legs, so every
new primary meets the same id. A read finds such a volume absent and names
it, so the worker re-sends every second round, as for a lost id (Known
limits), and each re-send's converge reads the headers again: a read that
then answers decides as above; otherwise the volume waits for the operator.
Reasons: a full dump walks every mapping of the pool under the `dnagent.md`
SH15 command limit, which on a large pool even the agent's own empty id
would never get through; a probe device over the id is a thin device, which
the sweep deletes by id when it removes it over a wanted pool. Cost: a
promotion over uncreated volumes in S slices runs at most S header reads
ahead of the namespaces' ANA step under the cntlr's lock, each up to eight
commands and one file read in the agent's own process, every one under a
command limit of its own — the dump directory's mkdir and stat, the
reserve, with a release and a second reserve when it is refused as held,
the dump, the file's read and removal, and the release. What the refusal
does not cover: a snapshot's id maps its origin's blocks, so a snapshot
after an etcd restore can still take an old volume's id; and a host write
between a new volume's build and its created flip, followed by anything
that makes a primary build the volume again before the flip — a failover, a
reboot of the primary's node, or a level that drops the pool and is raised
again, since the build keeps no memory of an earlier one — makes that
primary refuse the pool's own volume (`architecture.md`, Known limits).
Both stay inside one pool.

**Cross-slice point-in-time.** The per-slice suspend quiesces one pool's
origin only; a striped td snapshots atomically only if no host write
lands between two slices' messages. When any slice still needs this td's
snapshot message and the origin td's raid0 (`CnRaid0Name`) is live, the
agent therefore suspends that raid0 first, issues every needed slice's
snapshot message (each under its own per-slice origin-thin suspend —
dm-thin's own requirement), and resumes the raid0 afterwards, on the
error paths too, so no device outlives the sequence suspended
(`architecture.md`, [D12]) short of a `dmsetup` command on it that fails
(CN16). Only the messages sit inside the window — the snapshots' own thin
devices are created after the resume, since the content is fixed at
message time. The window is bounded by up to four commands per slice that
needs the message — the `dmsetup info`, the suspend and the resume of the
origin's thin volume in that slice, and the message to its pool — each
under its own `dnagent.md` SH15 timeout. The trigger is liveness and
nothing else: when the origin
td's raid0 is not live — never built on this cntlr, or already removed —
there is no dnv IO path to quiesce and the messages go unquiesced (at a
pool-suppressing `sp_level` the pre-pass does not run at all, so no
snapshot message is sent, CN19). A deferred origin is not a case of that:
deferral suppresses the raid0's converge, not the device, so a raid0 an
earlier revision built stays live and is quiesced like any other.

**The pre-pass owns every message of an uncreated snapshot.** Its claim set
is every slice whose pool takes the message and whose snapshot thin device
is absent; an info error skips the slice, because `ensureThin` will fail it
with the same error. A pool takes the message while the pass built it
(`ensureSlice`) and its pool row reads `OK` with a status line that shows
the mode "rw" or "out_of_data_space" (`poolTakesMessages`): dm-thin refuses
every message to a pool read-only for want of metadata space or for any
other reason, which the line shows as "ro" and whose row can read `OK`
(CN13), and to one that has failed or needs a check, whose row reads
`ERROR`, so the origin is not suspended for a message bound to fail. The
gate is the pool, never the td's deferred flag — that flag is plan-global
(`anySliceDeferred`), and gating messages on it would drop a ready slice's
snapshot message whenever some sibling slice were still provisioning. There
is no filter on the origin's own thin device: the gateway refuses a snapshot
whose origin is not materialized in every slice pool (`architecture.md`,
Thin devices), so the snapshot message cannot be inverted with the origin's
create, and whether this CN has built the origin's dm device is irrelevant
to a message the pool metadata answers. The quiesce is `suspendSnapOrigin`
when the plan holds the origin, which suspends the raid0 iff it is live —
covering a fresh primary, a plan with nothing built yet and a raid0 someone
else holds suspended. An origin absent from the plan means there is nothing
to quiesce, not that the messages belong to someone else. A quiesce that
fails — the raid0's info read does not answer, or its suspend fails — still
sends every needed message, and a run whose messages then make ids in two or
more slices marks the snapshot torn (below). Reason: a run that sent no
message would leave the snapshot unmade for as long as the quiesce keeps
failing, since a cntlr's read names the snapshot whatever the quiesce
(`snapshotDue`, below), so the converge each name brings, every second round
at most, would fail the same way; a run that sends the messages makes the
snapshot, and the torn mark flags it whenever its slices' ids may date from
different instants. One id made alone tears nothing; a later run that makes
another beside it marks the tear by the rule below.

**A read names an uncreated snapshot while the pre-pass would message.**
One test decides the pre-pass's claim set and whether a cntlr's read names
the snapshot (`snapMessageSlices`, `snapshotDue`): on a primary at a level
that builds pools, a snapshot not yet created is named while a slice that
is not deferred reads its snapshot thin device absent and its pool row
takes the message by the same test, with the slice's metadata and data
concat rows reading `OK` and the pool device not reading read-only beside
it, in place of the converge's own test that it built the pool
(`readPoolTakesMessages`). Reason: a grow whose metadata concat a late leg
leaves unbuilt keeps the old pool's table, so the read's pool row reads
`OK` while the converge builds no pool over the concat; only the read tests
the concat rows, since a converge builds a pool over a concat whose
read-only flag it failed to clear, whose row then reads that failure, while
a read's concat row does not read the flag (CN10, A read-only device is
made writable). The pool's own flag is the other way round: a converge
whose clear of it fails builds no pool for the pass, and sends no message,
so the read, whose pool row does not read the flag either, reads it from
the pool device itself. So a pool that reads read-only by that flag
alone, which a converge would make writable and then message, gets no
snapshot name, and no read names the pool: that snapshot waits for a
converge something else brings (Known limits). It is a name only a read
gives (CN30): the converge's verdict leaves the snapshot's rows out, so a
create that keeps failing brings a converge, and with it one suspension
of the origin's raid0, every second round at most (`dnv-worker.md` RW4).
A pool that takes no message and a device read that did not answer name
nothing. Reason: the next converge's pre-pass cures a
create that failed once — a message killed at the soft timeout, a pass cut
off by its call's deadline — and without the name nothing would bring that
converge before a new revision, while the snapshot's raid0 row reads
`ERROR` on every read and sets the health epoch; on every round, as a row
named on both channels would be, the name would stall the origin's host
IO on every round instead.

**Order independence.** Neither the thin loop nor the pre-pass depends on
the relative position of an origin and its snapshot in `td_list`, and the
plan keeps request order with no sort. Same-pass creation of an origin
and its snapshot is not a state the gateway can produce.

**A violated precondition is left to dm-thin.** A snapshot message whose
`ori_id` the pool does not hold fails at the message; the `dmsetup
create` behind it fails; the row reads `RES_STATUS_ERROR` with the
dmsetup output; the td stays uncreated, so every converge retries. No
detection, no distinct status and no reason — the origin guarantee is the
gateway's contract to keep, not the agent's to re-check.

**A torn snapshot is reported.** A primary that stops between two slices'
messages, or a slice the pre-pass skips or whose message fails, leaves a
snapshot that a later pass finishes from another instant: a torn snapshot
(`architecture.md`, Thin devices). The pre-pass marks the td torn when one
run of it makes a new thin id in one slice while another slice of the
snapshot already has its id: that slice's snapshot thin device exists, or
its message is refused with EEXIST, read from the error's type, never from
its text; the device of every slice that is not deferred is read,
whether or not its pool takes the message this pass. A message that never
answered — the soft timeout killed it — counts as one that made the id:
the kernel may have carried it out, and the thin loop of the same pass
then builds the device over it, after which no run messages that slice
again. Reason for no read of the id: a killed message that made nothing
leaves the slice to a later run, which makes its id beside the others and
tears the snapshot as well, so the mark is false only for a run whose
quiesce failed and two or more of whose killed messages made nothing — a
snapshot flagged as possibly inconsistent, the safe side. A slice whose
device read fails, one with no device whose pool takes no message, one
whose message is refused otherwise, and one whose message never went,
after a failed read or suspend of its origin thin volume, count as
neither, and a run that makes every slice's id, or none, marks nothing,
but for a run whose quiesce failed (above). The
agent keeps the mark (`tornTds`) from that run until a request lists the
td `torn` or the td leaves `td_list`, and saves it at once in the local
store, before the thin loop, in a file of the cntlr's own
(`LocalTornPath`, `architecture.md`, Agent local-store paths), which the
startup reconcile loads (CN2) and a converge that drops a mark rewrites,
or removes once it holds no mark (`keepTornMarks`). A save that fails is
logged and keeps the mark in memory and reported; nothing remembers the
failure, and the next write of the file, at another tear or a dropped mark,
holds every mark the cntlr then holds. Every
report carries the mark in the td's entry of `td_id_to_thin_info`, a
converge's and a read's alike (CN28), in any role, created or not: a
cntlr that is not the primary builds no thin volume and reports it in an
entry with no rows. The worker records it in the thin device record from
the first report that shows it (`dnv-worker.md` RW19), and the request then
lists the td `torn`. Reason: after a failover only the old primary knows
the tear, and its node may come back long after the new primary's
created flip. What still loses the mark is under Known limits. `created`
certifies materialization, not point-in-time consistency: a later pass
sends the remaining messages, every row goes `OK`, and the flag flips,
whether the mark is recorded yet or not. Reason: the one remedy is to
delete and re-create the snapshot, and nothing else tells the operator
which one.

The persisted `SyncupCntlrRequest` carries `created` too (`dnagent.md`
SH5). Between a td's materialization and the flip's re-sync the stored copy
still says false. While the devices stand that is harmless, since nothing
messages, and the bump's higher-revision request corrects it. After a node
reboot the startup reconcile converges the copy over absent devices: its
create meets the id, and a volume a host has written to is refused (A new
volume's thin id) until the bump's request, which carries `created`, builds
it; a reboot before the worker's flip leaves the volume to an operator,
since the flip waits for rows that read OK (`dnv-worker.md` RW19).

A td leaving `td_list` is deleted by the sweep (CN21), which is where its
layer order already puts the pieces: its namespaces, ns-devs, raid0 and
dm-error go first because they reference it (L1, L2, L6), then the thin
volume devices (L7), each discarded first (below), then the delete message
of its `dev_id` per slice pool. The discard and the delete run only under a
request that counts as delivered (CN8): under any other, the startup
reconcile's from a local file among them, the thin volume and its id stay,
and L7 names the volume as a leftover, so the round's verdict brings the
worker's request, which builds on the kept volume where it lists the td and
deletes the id where it does not. Reason: a local file older than the node
lacks every td made since, and the worker's newer request would build each
such td again over the deleted id: a new id where it lists the td
uncreated, empty for a plain td and a new snapshot of the origin for a
snapshot, with no report, and a row that reads the id lost
(`RES_REASON_THIN_ID_LOST`) where it lists the td created; so a delete at
the start would lose that data.

Both halves of that message are read from the volume's own live table — the
thin target's pool device and its `dev_id` — right before the volume's
discard and removal, never from the request: the table is what the kernel
will act on. The pool is resolved from a devno back to a dm name through the
same `dmsetup ls` snapshot the sweep enumerated with. A table that cannot be
read (the device may already be gone) skips the message rather than guess an
id.

The message is sent only while this cntlr holds the pool — the pool must
be in the sweep's own wanted set, which takes `wantPool`, and it must
still answer a `dmsetup info` probe: a standby has no pool device, only
the primary may write pool metadata, and a delete against a pool that a
later layer is about to remove is both pointless and unsendable. The
fan-outs where that skips every cntlr (a demote and a delete coalesced
into one revision, a delete at a pool-suppressing `sp_level`, a failover
and delete race) are healed by the **activation sweep**: creating a
slice's pool device arms the sweep, and the first converge whose request
counts as delivered (CN8) then enumerates the pool's device ids
through the CN25 reserve, `thin_dump` and release machinery and deletes
every id not among `td_list`'s `dev_id`s — correct because such a
request is the newest accepted desired state, `dev_id`s are never reused
(`architecture.md`, Known limits, names the etcd restore that can break
that) and thin ids belong to tds alone. An agent restart under a
surviving pool device does not sweep (nothing else writes the pool, and
the CN2 zero-mutation reconcile stays intact, save the release of a
metadata snapshot an agent died holding, CN13), and a startup reconcile that
re-creates the device (a node reboot) arms but does not run it: the
reconcile converges the stored request, and the sweep runs only from a
request that counts as delivered (CN8), the gate CN12 puts on the
forced-start marks for CN12's own reason — the first revision-gated
`SyncupCntlr` after boot whose save holds runs the sweep instead. A
sweep failure is logged and retried on later converges until it succeeds
once; a stray surviving a crash between creation and sweep waits for the
next sweep of the pool's ids that gets through. A
delete message that fails, refused or unanswered, runs the same sweep of
that pool in the same pass, on the same condition — the request the pass
converges counts as delivered — and that sweep keeps every id
that a thin volume of the sp the pass lists still maps in that pool, read
from the volume's live table, since such an id is no stray; a volume
whose table names a device the pass's listing does not resolve keeps its
id in every pool swept, and one whose table cannot be read while it is
still there stops every such sweep of the pass. A sweep that gets through
also ends a pending activation sweep of its slice. Nothing of the failure
is remembered: a sweep that fails too leaves the id to the next sweep of
that pool's ids that gets through — the one after a later failed delete
in that pool, or an activation sweep — and no pass aims at it. Reason: only
a sweep of a pool's ids finds an id that has no dm device, so without the
one after a failed delete, the id's blocks can stay allocated for the
life of the pool device.

**The discard before the delete.** The delete message frees the id's
blocks in the pool's metadata alone, and nothing tells the disk nodes under
the pool that those blocks are free. So L7 discards each volume whose id it
is about to delete, before the volume's removal, in chunks of
`CnThinDiscardChunkBytes` rounded down to whole pool blocks, through one
`DiscardRanges` call in the agent's own process (`osclient.md`,
DiscardRanges). The range runs down to the volume's first sector from the
lower of two points, the end of its highest mapped block as its own status
reads it (`dmsetup status --noflush`) and the end of its last whole pool
block, the top chunk sent first. dm-thin unmaps each whole block a chunk
covers and passes the discard down to the pool's data device only for a
block no other volume maps, so a snapshot keeps every block it shares with
the volume. The discard takes the delete's gate: a volume removed
while its pool is unwanted keeps the data the next primary attaches, and
gets neither. Reason: a volume whose id the pass deletes loses its data to
that delete, so its discard loses nothing more. Only a volume gets a
discard. A sweep of a pool's ids — the activation sweep, or the sweep
after a failed delete — deletes ids that have no volume and discards
nothing, so a td deleted while its pool was unwanted, whose volume was
only deactivated and whose id such a sweep deletes later, keeps its blocks
on the disk nodes until the pool writes them again.

The discard is best effort and bounded, since each chunk holds the pass,
and its CN1 locks, until the kernel answers it. A slice takes no discard
while a leg of its groups has two sides, as its pool then passes no discard
down to its data device (CN13, Discards during a migration), so a discard
would free the blocks in the pool alone, which the delete does anyway; the
blocks of a volume deleted then stay in use on the disk nodes until the
pool writes them again. Nor does a slice take a discard
in a pass when one of these reads, each made once in the pass, says a
discard could wait there or do nothing: a leg of the slice's groups that
carries IO — a leg of a group's `leg_list` or a new leg of its open
repair, a provisioning one excepted — has a disconnect in flight, or its
lookup in the pass's walk fails or finds no path both live and optimized,
as a discard into a dead leg waits out the leg fast IO fail timeout; the
pool, its two concats, a `RedundNone` group's dm-linear or such a leg's
wrapper reads suspended in one `dmsetup info` listing of the node, or that
listing fails or answers partial; or the pool's status does not read, or
reads read-only or needs_check, as dm-thin completes a discard on a
read-only pool and unmaps nothing (a pool out of data space takes it). A
volume that reads suspended in that listing takes none either.
A pass sends at most `CnThinDiscardPassChunks` chunks over all its
volumes.

A slice's volume is the td's size over the slice count, a whole number of
stripes, and a stripe can be smaller than the pool's block, so a volume can
end inside its last block. dm-thin unmaps only the blocks a discard covers
whole and completes a shorter discard with nothing unmapped, so that
part-block, once written, stays mapped until the delete: the range stops at
the last whole block, and a volume whose status reads that part-block alone
mapped gets no discard. What a volume keeps undiscarded — skipped, past the
pass's count, behind a chunk that failed, or a mapped part-block — is
logged with its bytes and why, and nothing of it stops the removal or the
delete; once the volume is removed no pass discards it again, since the
delete ends the volume and nothing remembers what was left. The dm udev
rule takes udev's watch off every dnv dm device (`architecture.md`,
Components: invocation reference), so the discard's close brings no udev
probe of the volume, and its removal follows in the same pass. A removal
that fails all the same, busy under another opener, leaves the volume
behind while the layer goes on with its other volumes, and the chain goes
no lower than L7, as with any layer that leaves anything (the stop rule,
CN21); the re-send's pass reads the volume's status again and discards from
there. The top-first order is what makes that pass go on: the status names
only the highest mapped sector, which a pass's top chunks lower as they
unmap the top, so after a pass the count cut the next one starts below
where it stopped, and after a whole discard the volume maps no whole block,
so the next pass sends nothing and removes it. A mapped part-block keeps
the highest sector at the volume's end, so there a re-send after a pass the
count cut starts again at the last whole block and sends the same top
chunks again. Not taken: one discard of the whole volume, whose time under
the locks has no bound; holding the delete until the volume reads unmapped,
which keeps a large volume's deletion going for many passes; and a disk
node's discard of the extents its sweep frees, which frees space behind the
disk and changes nothing a host reads, since a thin volume never shows a
host a block it has not written.

A whole sp leaving this CN — the pointer removed, or `SP_LEVEL_DISABLE` —
instead only deactivates: the pool is unwanted too, so by the rule above
the thin volumes' removal sends no delete message and no discard at all,
because the pool metadata lives on the DN legs and the next hosting CN must
find the thin volumes intact.

CN15. Per-td devices (`td.go`; the primary builds both, a standby only
the error): the raid0 `CnRaid0Name` (dm-striped across the td's per-slice
thin volumes in `slice_idx` order, with its chunk from `stripe_size`) and
the permanent reload target `CnErrorName`, both of the td's size.

**The dm-error reports a write cache.** `CnErrorName`'s table is
`agent.ErrorWcTable` over the agent's **write cache loop device**
(`wcache.go`), so every ns-dev over it reports a write cache while every IO
fails (`architecture.md`, The write cache a path reads). The loop device is
a read-write loop device over the file `NameFmt.CnWcacheFile` in
`common.CnWcacheDir`, a memory file system, one for each agent: a
read-only loop device has no write cache, and the file and the loop device
both end with a reboot. A converge asks for it: the device last found is
checked again by its backing file and its write cache; with none, the
converge looks for the one an earlier process of the agent made
(`losetup -j`), and makes one where none is; a read that does not answer
keeps the device last found, and a loop device the make put there that
does not read as wanted is detached again. A CN's converge asks for the
device too while the agent does not know it to work, so a node has it, or
shows that it cannot, from its first `SyncupCn` on, before any cntlr is
placed there. A look or a make that fails is logged at Warn and not tried
again before `common.CnWcacheRetry`, and so is a two-target table whose
load fails; after either the node's write cache row (`CnInfo.wcache_info`,
CN28) reads `RES_STATUS_ERROR` with its error until a look or a make finds
or makes the device, which turns it OK, and once the retry wait has passed
the CN's read names the device absent among its redrive pieces (CN30), so
the worker re-sends the `SyncupCn` whose converge tries again. The
dm-error then gets `agent.ErrorTable`, as it does after a two-target table
whose load fails, and a writable dm-error that had the one-target table is resumed on
it, while a failed create leaves none in that pass and a failed reload over
any other table, or over a read-only device, leaves it suspended for the
next pass (`Dm.Reload` fails closed). A read neither looks nor
makes. While the agent has no loop device either table is the one wanted;
once it has one, a converge loads an older agent's one-target table again
into the two-target one, and a read reads such a table OK with
`RES_REASON_DIFFERS` while the agent knows its loop device and the device
is larger than the two-target table's small part twice over, which names
it, so the worker sends the syncup that loads it (CN30); a read reads the
two-target table, and a one-target table it does not name, OK, and any
other table, or a suspended device, `ERROR`. Nothing removes the loop
device; a reboot does. A td no larger than the two-target table's small
part twice over gets the one-target table, which reports no write cache;
the gateway creates no new td that small (`gateway.md` GW17), so only a
td an older build made, or a snapshot of one taken at its size, has it.

CN16. Namespaces and host-facing nvmet (`td.go`, `plan.go`). Per
`Namespace` of every `Subsystem` in `nqn_to_subsystem`, the namespace's
own dm-linear `CnNsDevName` (`architecture.md`, Primary cntlr) with a
backing state machine, evaluated in this order (first match wins;
`sp_level` per CN19):

0. the td is provisioning-deferred, or a clone whose clone meta group is
   (CN9; a side under it is still zeroing) targets the td below
   `SP_LEVEL_NO_CLONE` ⇒ table → the
   td's `CnErrorName` (the ns-dev and the nvmet namespace exist
   throughout, `architecture.md`, [D15] — the "rule 0" the code comments
   cite);
1. the namespace is effectively suspended (below) ⇒ table → the td's
   `CnErrorName`, live — the parked rule (`architecture.md`, Namespace
   suspend semantics, and [D12]); never under dm-flakey;
2. standby or disabled cntlr ⇒ table → the td's `CnErrorName`;
3. `sp_level` at or above `SP_LEVEL_NO_THINPOOL` ⇒ → `CnErrorName`;
4. a clone targets the td (a `clone_list` entry whose `dst_td_id` is the
   namespace's `td_id`) and `sp_level` at or above `SP_LEVEL_NO_CLONE` ⇒
   → `CnErrorName` (a raid0 with holes must never serve);
5. a clone targets the td ⇒ → `CnCloneFinalName` (via dm-flakey when rule
   7 applies) — only while that dm-clone serves: its `dmsetup status`
   shows hydration enabled, the mark CN18 step 5 alone sets, after step
   4's source chunks, and its metadata in read-write mode. Reason:
   hydration on marks a build that finished, so a namespace is optimized
   over a dm-clone only once the dm-clone copies and records what it has
   copied; and a dm-clone whose metadata is read-only or failed cannot
   record a copy, so a write to a region it has not copied fails, and a
   namespace over it would hand its hosts IO errors that a wait avoids.
   While it does not serve — a build that has not
   finished, whatever stopped it; a dm-clone whose metadata is read-only
   or failed; and a dm-clone that does not exist, whether a sweep removed
   it, the build has not reached it, or its clone meta group is not ready
   (CN18 step 2) — the ns-dev gets the td's `CnErrorName` instead, parked
   like rule 1: live, never under dm-flakey, its row `OK`, and its
   namespace waits in the inaccessible group (the ANA rule below), moved
   there before the reload where the ns-dev was serving. Every converge
   and every probe reads that status afresh (`nsDevNow`); nothing is
   remembered. A dm-clone's absence is confirmed, never assumed: only when
   the status read fails does a `dmsetup info` ask whether the device is
   there, and only its answer that it is not reads as not serving
   (`cloneServes`). A read that fails or does not answer, of a dm-clone
   that is there or whose absence that `dmsetup info` did not confirm,
   moves the ns-dev nowhere: it keeps its table, its `ns_id_to_dm_linear`
   row is `RES_STATUS_ERROR`, and its namespace keeps its group unless
   that table is the park (the ANA rule below). The namespace turns
   optimized in the pass whose read here finds the dm-clone serving and
   moves the ns-dev onto it. Every pass before it leaves the namespace
   waiting for what a read names where a converge would cure what stopped
   the build: the dm-clone while a converge would change it (CN18, The
   clone names), or the layer under it (CN30), after which the ns-dev's
   own name follows once the dm-clone serves (the ANA rule below). A cause
   no converge cures, such as a dm-clone whose metadata is read-only or
   failed, and some source faults, such as a source with a controller at
   every endpoint and no namespace head, are named by nothing (CN18; Known
   limits);
6. otherwise ⇒ → `CnRaid0Name` (via dm-flakey when rule 7 applies);
7. `sp_level` at or above `SP_LEVEL_READONLY` (primary only): the table
   is a dm-flakey table with the error-writes feature over the rule-5 or
   rule-6 backing — reads pass, writes error (`architecture.md`, [D11]).

**An ns-dev with a stale write cache is loaded again.** An ns-dev over its
td's `CnErrorName` that reads "write through" while the dm-error reads
"write back", which an older agent's build leaves, is loaded again with the
same table (`architecture.md`, The write cache a path reads): a
device-mapper device takes the write cache of the device under it only at
a load of its own. The same table moves no data, so CN33's fence lets the
load through. A read does not name it.

Rules 4 and 5 and the `auto_resume` override below combine into one flip
worth stating out loud. An `auto_resume` clone's destination namespace
is stored suspended, which on its own would leave it inaccessible and its
host queueing; the override makes it serve, so below `SP_LEVEL_NO_CLONE`
it is optimized over `CnCloneFinalName` once that dm-clone serves (rule
5). At or above
`SP_LEVEL_NO_CLONE` the override still applies (it keys on the
`clone_list` entry, not on whether the clone stack was built), so the
namespace stays exported and stays optimized while rule 4 parks its
ns-dev on `CnErrorName`: what changes is the backing, and the host
therefore takes IO errors instead of queueing. That is deliberate and
consistent with the `SP_LEVEL_NO_THINPOOL` posture (CN19: a host sees IO
errors, not a vanished device); it is not a bug. "Queueing
(inaccessible)" describes only the stored-suspended baseline and rule
5's wait for the dm-clone, never the state the override leaves behind at
that level.

**Effective suspend** (`architecture.md`, Namespace suspend semantics,
Transfers, and Clones): a namespace is effectively suspended iff its
`suspended` field is set or an `xfer_list` entry with `auto_suspend`
names it (`ori_nqn`, `ori_ns_idx`) — unless a `clone_list` entry with
`auto_resume` targets its td, which overrides to not-suspended. (That
override is the flow of `architecture.md`, Transfer + clone = cross-SP
live migration: the destination namespace is created suspended and
serves anyway while the clone runs; `DeleteClone`, or the worker's
latch of a whole copy (`dnv-worker.md` CLD13), flips the stored field
to false in its latch transaction, together with the `deleting` flag, so
that the override and the clone's disappearance from the plan arrive in
one syncup. Deferred to the end of the teardown it would leave this
namespace effectively suspended with no `clone_list` entry left to
override it.) An effectively suspended namespace is **parked**: its
ns-dev's table is a dm-linear over the td's `CnErrorName` (rule 1 above,
the same table a standby has) and the device is live; the namespace is
in `AnaGrpIdInaccessible` on every cntlr. Parking: the namespace moves to
`AnaGrpIdInaccessible` first (CN9 pre-step 1), then the ns-dev reload —
which CN9 pre-step 2 performs, because rule 1 has already made the
backing the dm-error, and the build phase then finds the table it wants;
on a pass whose sweep an unanswered listing stopped (CN21) pre-step 2
does not run and `ensureNsDev` makes the same reload itself, still after
pre-step 1. Unparking: the reload onto the backing the remaining rules
select first, then ANA per the rule below — except onto the td's raid0
while a dm-clone the plan does not want may still write into that td
(CN18's hold): the namespace then stays parked and inaccessible, its
ns-dev row `ERROR`, until a pass that leaves no such dm-clone live (CN18).
No path of a pass leaves a CN device suspended unless a `dmsetup` command
on it fails, and one such failure leaves it so
on purpose: a reload fails closed (`dnagent.md`, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`). A reload
whose load fails returns the error with the device still suspended on
its old table — any reload, since the rule is `Dm.Reload`'s own: for a
park, resuming that table would put the ns-dev back onto the backing it
retires and replay onto it the IO the suspend absorbed. A resume that
fails can leave a device suspended too. A device found suspended is one
that such a failure, an interrupted `Reload`, or an agent
killed inside CN14's quiesce bracket left, and every path that meets it
resumes it — by a reload or by a bare resume, never by leaving it; one
whose reload keeps failing its load stays suspended, queueing its IO,
until a reload or a resume of it succeeds. A bare resume keeps the live
table the path compared: it drops a table a stopped reload left waiting
(`dnagent.md`, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`), so an
unpark that finds the park's dm-error table waiting under a live table
that is the one it wants resumes the ns-dev on that table and never on the
park's. An unwanted one that no path
of a pass meets — below a layer the chain stopped at, or anywhere on a
pass whose sweep an unanswered listing stopped (CN21) — is met by the
first pass whose chain reaches it. `ensureNsDev` bare-resumes a device
whose table already matches, and one it holds off its raid0 (CN18) as
well. `parkNsDev` — CN9's pre-step 2,
the park of an ns-dev of the plan, which has a plan to reload from —
reloads one whose table does not match, and one whose table does match
while it is suspended, and that reload resumes it as a side effect.
CN21's P0 is neither of those two: it is `parkByTable`, which has no plan
at all for an ns-dev nothing wants, so it bare-resumes an already-parked
one and reloads only an unparked one; a load onto the td's dm-error that
fails is followed at once by the plain error table, and an ns-dev it
cannot prove out of suspension stops its chain before L1 (CN21). `removeDm` resumes any suspended
device it is about to remove, whatever its table: `dmsetup remove` does
not succeed on a suspended device. `UpdateNamespaceDev` arrives as a
changed `td_id` and is exactly one ns-dev reload — the nvmet
"device_path" never changes.

**nvmet objects** on the node port: per `Subsystem` a subsystem with
"attr_cntlid_min" and "attr_cntlid_max" from `Cntlr.cntlid_slot`, written in
the order `architecture.md`, cntlid slots, states (an unchanged range writes
neither; the transfer subsystem's range, CN17, moves the same way),
"attr_serial" and "attr_model" verbatim from the record (the gateway stamped
them, `architecture.md`, [D2]), the "attr_allow_any_host" write and the host
links per `allowed_hosts` as `architecture.md`, Primary cntlr, states (an
empty list admits no host), and, in cut mode, the cut of each nvmet
connection whose host is off that list, which runs with the list step before
the ns-devs (CN9, CN33); per `Namespace` an nvmet namespace whose nsid is
`ns_idx`, whose "device_path" is its own ns-dev, with "uuid" and "nguid"
from the record. An enabled namespace whose live device or identity differs
from the record's is disabled first, unless its live device is a dm device
that reads suspended or does not read: the disable waits, unkillable, for
every request in flight on the namespace, which a suspended dm device never
completes. That is the namespace whose id a request gives to another
namespace, while it still sits over the old namespace's ns-dev, which CN21's
park step parks as unwanted and could not prove out of suspension; the step
fails, its row names it, and the converge the worker's re-send brings parks
the ns-dev first. The step enables such a namespace again, under its new
device and identity, in the inaccessible group: it is a new namespace, which
starts where a host queues, as a fresh one does, and the build's last loop
moves it as the ANA rule below selects, optimized included, in the same
pass, where its subsystem is safe (CN33). A namespace that has left
`ns_list` under a subsystem that stays is not the build's to remove: CN21's
L1 alone removes it (and so nothing does under a subsystem whose NQN decodes
as a dnv kind other than a transfer of this cluster, such as one shaped like
a side export's NQN, which the sweep never attributes, claimed or not —
`architecture.md`, Common validation; one whose NQN carries the dnv prefix
but decodes to nothing is attributed by the held request that names it,
CN21), moved `AnaGrpIdInaccessible` by P0 before P0 parks or resumes the
ns-dev under it, only once P0 knows that ns-dev out of suspension (CN21),
and only from an enumeration that answered. A pass in which one did not —
one of the four listings, or the sweep's own listing of that subsystem's
namespaces — leaves it where it is with a non-OK verdict, and the next pass
whose listings answer removes it.

**ANA**: the desired group is `AnaGrpIdOptimized` iff primary and not
disabled and not effectively suspended and its backing chain is not
provisioning-deferred (CN9) and the `sp_level` is below `SP_LEVEL_DISABLE`
(CN9's `wantAny`) and the cntlr's fence flag is not set (CN34); else
`AnaGrpIdInaccessible` (single "ana_grpid" writes,
`dnagent.md` SH19). The
deferral conjunct is what makes initial provisioning painless for hosts:
while the td's legs are still zeroing, the namespace stays inaccessible
and hosts queue on the path instead of eating IO errors from an
error-backed ns-dev; it flips to optimized on the converge that follows
the last leg's provisioning. A deferred namespace's own rows
(`ns_id_to_dm_linear`, `ns_id_to_namespace`) report
`RES_STATUS_PROVISIONING` — the ns-dev and the nvmet namespace do exist,
on the permanent dm-error, but reporting them `OK` would show a fully
healthy `CntlrInfo` while no host can do IO.

**A namespace turns optimized only over what the rules select, and never
while its subsystem is not safe.** A subsystem is not safe in a pass while
its list step failed and a strict read does not show the kernel admitting
only desired hosts, or, in cut mode, while its cut has not held (CN33):
every namespace of it moves to inaccessible right after the subsystem's
list step and cut, before the ns-dev loop and before a transfer's device
step (CN9), and the build's last loop leaves it there to the pass's end;
its row wants the inaccessible group (CN28), and the subsystem's row names
the cause, so the worker's re-send steps it again. A converge whose list
step failed steps none of the subsystem's namespace objects and writes no
row for a pool subsystem's namespaces, nor for a transfer's whose device
step held; a read gives those rows (CN28). A namespace whose move fails
gets no data put under it: its ns-dev step creates the ns-dev, or loads a
table on it other than the one it has, only to park it on the td's
`CnErrorName` or to put the read-only level's error-writes table over the
device it maps, and otherwise keeps what it maps; the step may still
resume, or make writable, one already on the table the rules select, which
moves no data under the namespace. Its ns-dev's row reads `ERROR`
"namespace <nqn>/<idx> not moved to inaccessible", named, where the step
would create the ns-dev or load another table on it but the park or the
read-only wrap, and where CN18's hold keeps the ns-dev off the table the
rules select, whatever the step did with it; a device already on what the
rules select, or one the step parks or wraps read-only, reads by its own
rules otherwise, and the subsystem's row brings the re-send (CN28, CN33).
Reason: it holds by the order of the pass and by a failed move keeping its
device off new data, not by tracking what a namespace served through each
device change of it: no namespace of a subsystem that is not safe is served
anything new on this cntlr, whatever the pass changes under it; the cost is
in Known limits.
Where the subsystem is safe, the build's last loop moves a namespace whose
desired group is optimized there only in a converge whose ns-dev step put
the ns-dev on the backing the rules select, or found it there — its
**serving device** under rules 5 to 7, the raid0 or the dm-clone that
serves, through the dm-flakey at the read-only level, or the td's
`CnErrorName` under rules 3 and 4 — or held it on a device it still serves
through (CN18's hold, below). An ns-dev the step leaves or finds on the
td's `CnErrorName` while the rules want a serving device — rule 5's
fallback, CN18's hold, a promotion's stack not built yet — puts its
namespace in the inaccessible group, where it waits: its hosts queue their
IO. An ns-dev CN18's hold keeps on a device it still serves through puts
its namespace in the desired group: pre-step 2 may have moved it to
inaccessible before a park whose load failed, and the ns-dev serves on, so
a wait would pause its hosts for nothing. Every park of a planned ns-dev
whose rules want a serving device — CN9's pre-step 2, rule 5's fallback —
moves the namespace to inaccessible before the reload. After the level that
removes the clone stacks is lowered, the ns-dev is still on the
`CnErrorName` rule 4 selected, its namespace optimized over it, so it
serves IO errors until the pass that builds the dm-clone moves it onto it,
or, when that build does not finish, until the end of that pass, which
moves the namespace inaccessible (CN19); a clone whose clone meta group
still provisions defers the namespace instead (rule 0), so CN9's pre-step 1
moves it inaccessible at the start of the first pass after the level is
lowered, which builds no dm-clone. A move that fails is logged and the park
goes on, since the park guards the data and the move only saves the hosts
IO errors. An ns-dev step that fails, whatever read or command failed — the
number of a raid0 not built yet included, which is how the step fails at a
promotion that came before the sides' ANA flips (`architecture.md`, [D16])
— reads the ns-dev's live table afterwards, and the namespace keeps the
group it has unless that read shows the table on the td's `CnErrorName`
while the rules want a serving device: a failed read never moves an
optimized namespace back, since the ns-dev may still serve and the move
would pause its hosts for nothing. A namespace object the build creates, or
finds not enabled, gets `AnaGrpIdInaccessible` before its enable, never the
kernel's default group, so only the last loop moves a namespace to
optimized. A converge that leaves the ns-dev of a namespace whose desired
group is optimized off the backing the rules select — waiting, held or
failed — leaves the namespace waiting for what the converge's own reply or
a read names (CN30): a failed ns-dev step and a held ns-dev are named on
both channels, and a wait on a layer a converge would build or change waits
for that layer's name — the group's absent array or dm-linear (CN12), the
dm-clone (CN18), a row of the stack, a snapshot not yet created whose
create message the pre-pass would send (CN14) — after which the ns-dev's
own name follows. A wait on a layer no read names, such as a pool that
reads needs_check or failed, a group whose legs' paths do not serve, an
absent array whose assembly the read's guess of mdadm refuses (CN12), a
dm-clone whose metadata is read-only or failed, or a source fault no read
names (rule 5, CN18), is named by nothing and costs nothing until a
converge something else brings (CN30; Known limits). A failed step of a
subsystem's export — its `EnsureSubsystem`, a namespace object's step or
its port link — and a cut whose stray is still connected, pending (CN33),
are a row both channels name; a cut whose nvmet connections cannot be read,
or that a lockdown the lockdown file shows keeps from being ended, is a
name only a read gives (CN30, CN33). A move of the last loop that fails
leaves the namespace out of the group this rule gives it, even over an
ns-dev on its serving device; its row reads the group it has against the
one its ns-dev's table earns, which both channels name (CN28). Reasons: an
IO error the target returns with the do-not-retry bit reaches the
application and cannot be taken back, while a wait ends by itself, and
everywhere else the design makes a host wait when the stack is not there
(the deferral conjunct above, CN18's hold); and the worker re-syncs on a
revision or a reply code, never on a row, so without a name a short cause
would leave the hosts waiting for a revision that may never come. Rules 3
and 4 serve IO errors on purpose, their namespaces optimized over the
dm-error (above; CN19): each is a level the operator chose, and a wait
there would never end. A stack that never builds keeps its namespaces
inaccessible with no time limit; an operator ends the wait by disabling the
cntlr, by a level step or by a delete.

**A shared NQN.** The kernel holds one nvmet subsystem per NQN, and two
pools can hold a subsystem of one NQN, as the two pools of a move do
(`architecture.md`, Subsystems, namespaces). A host-facing NQN that the
stored request of another cntlr of this agent also names is shared
(`markShared`), on the converge, on the read, and on the standby plan of
an earlier term's sweep (CN35). For a shared NQN a cntlr's build changes
nothing under the kernel subsystem but the ANA group of a namespace over
its own ns-dev, and its sweep removes a namespace of its own that it drops
(below): no list step, so no serial, model, cntlid bounds, host links or
cut (CN33); no namespace object and no port link. A namespace whose
"device_path" is this cntlr's own ns-dev, read in the pass
(`markOwnShared`), is its own: it moves as any namespace of the cntlr, by
P1, before a park, by the fence watch (`mayDarken`, `ownsFenceNs`; CN34)
and by the build's ANA loop, to optimized too, and gets its row as any
namespace. A namespace over another pool's device never moves, gets no
row, and the fence watch counts it as none of its cntlr's. The subsystem
is safe in the pass only while the kernel admits no host off its desired
list (`admitsOnlyDesired`, CN33): a host taken off the list is not cut
while the NQN is shared, so while it is admitted every namespace of its
own moves inaccessible at once (`darkenOwnShared`). Its ns-devs are its
own and are built as any. The cntlr with a namespace of its own under the
kernel subsystem built it and keeps it as built: a host added to its list,
a new namespace and a serial wait until the NQN is no longer shared,
while a namespace it drops is taken out by its sweep (below), and its
hosts keep their paths. Rows (`reportSharedSubsys`), alike on both
channels, with `RES_REASON_SHARED_NQN` and naming the other cntlrs'
pools: the builder's subsystem row, and that of a cntlr with no namespace
under the NQN, read `RES_STATUS_PENDING`; any other cntlr's reads
`RES_STATUS_ERROR`. The verdict (CN30) names the rows of its own
namespaces, on their ns-devs' rows alone, whose ANA group a re-send
moves, and never the subsystem row, which no re-send can change, as it
cannot make the read's missing port. The sweep attributes a shared NQN to
no pool (`nvmetOwner`; CN21), so no cntlr removes or changes the
subsystem, its links or its hosts, or another pool's namespaces; under a
host-facing subsystem that is shared, or that another pool of the node
holds, a pool's sweep moves each namespace over an ns-dev of its own pool
that its chain removes inaccessible before its park (P0), and its L1 then
removes the namespace (`sharedOwnNs`), so that no park leaves it serving
over dm-error and L2 can remove the ns-dev. Once a single cntlr names the NQN it builds the subsystem
again; when a namespace under the kernel subsystem still stands over an
ns-dev of another pool of this node — the builder's request went with no
sweep after it, as across a restart — its converge first moves every
namespace of it inaccessible and removes the subsystem, then builds its
own (`replaceForeignSubsys`, `removeOldSubsys`); a namespace that does not read back
inaccessible, or a removal that fails, is the subsystem row's error, and
the subsystem stays and is not safe in the pass; a read reads such a
subsystem `RES_STATUS_ERROR` naming the other pool's ns-dev
(`foreignNs`). Reason: the rule is the same for every cntlr, so none takes
over the subsystem another built, whichever came first, and a host of one
pool never reaches the other pool's volume; a request is stored before
its converge acts, so of two cntlrs that come at once at least one sees
the other's, and at most one builds; the ANA moves of its own namespaces
keep a demoted builder from serving on and let a promoted one serve; the
pending row sets no health epoch, so the builder's hosts keep their
paths, and the other's error row sets the cntlr's health epoch, so the
worker's cntlr replacement moves it off the node (`dnv-worker.md` AR7),
and the gateway and the cntlr picks keep such cntlrs apart
(`architecture.md`, Finding CN candidates), while a cntlr with no
namespace under the NQN loses nothing and is not moved for it; the other
pool's serial, hosts and namespaces are not the new builder's, and the
kernel refuses a new serial once a host has discovered the subsystem, so
the subsystem is built anew rather than changed.

**A subsystem made again.** An operator can delete a subsystem and create
it again under its NQN; the new record has a new `ss_id` and so a new
serial ([D2]), and nvmet takes no new serial once a host has identified
the kernel subsystem. The list step's `EnsureSubsystem` then fails with
`agent.SerialFrozenError`: the serial write was refused and a strict read
finds a live serial other than the wanted one, so the kernel subsystem is
an older one of the NQN. The list step (`ensureSubsysAnew`) then moves
every namespace the kernel lists under it inaccessible and reads each back
so, removes the subsystem (`removeOldSubsys`: port link, namespaces, host
links, the directory; a Warn record `nvmet subsystem replaced`, `log.md`,
A subsystem replaced) and builds it again in the same pass; the
namespaces and the port link of the new subsystem are built by the pass
as usual. The removal ends the hosts' connections to the old subsystem,
and a host connects again as to any new subsystem. A namespace that does
not read back inaccessible, one over a dm device that reads suspended or
does not read (`disableSafe`), whose disable would wait for IO that never
completes, or a removal that fails, is the list step's error; the old
subsystem then stays and is not safe in the pass, so the pass moves its
namespaces inaccessible, and one that does not move gets no data put
under it (CN33). A serial write the kernel took but that reported a
failure leaves the wanted serial live, which is a plain error. When the
delete and the create reach the cntlr as one change, the new namespace at
an old index has a new ns-dev, and the sweep, which runs before the build,
moves the old namespace inaccessible before its park puts the old ns-dev on
dm-error (P0), and its L1 then takes the namespace out (CN21). Reason:
without the removal the subsystem would never be built again on that node;
the move first makes a host queue rather than read errors; a namespace
left optimized over the parked ns-dev would serve IO errors on a path that
reads as serving.

CN17. Transfers (`xfer.go`; both roles; `architecture.md`, Transfers).
Per `xfer_list` entry: resolve the origin namespace by `ori_nqn` and
`ori_ns_idx` in `nqn_to_subsystem` (unresolvable ⇒ the transfer's
resources report `RES_STATUS_ERROR` and the pass continues, CN29).
`CnXferFinalName`: on the primary a dm-linear over the origin td's raid0
(→ dm-error at `sp_level` at or above `SP_LEVEL_NO_THINPOOL`); on a
standby a plain dm-error table of the same size. Subsystem `XferNqn` on
the node port: "attr_serial" from the transfer id and "attr_model"
`NvmeModel` (the rule of `architecture.md`, [D2], applied to the
transfer — every cntlr exports the same identity so the destination clone
sees one multipath device), "attr_cntlid_min" and "attr_cntlid_max" from
`Cntlr.cntlid_slot`, `allowed_hosts` from the record and the cut of each
nvmet connection whose host is off it (CN33); one namespace whose
nsid is `ori_ns_idx`, with the transfer device as its "device_path" and,
for a record that carries `own_identity`, as `CreateTransfer` sets on
every new transfer, the "uuid" and "nguid" of `common.XferNsIdentity`,
made from the cluster, pool and transfer ids; a record without it keeps
the origin namespace's, so a transfer that runs keeps its identity across
an upgrade (the reason is `architecture.md`,
Transfers); ANA optimized on the primary,
inaccessible on standbys (below). The origin namespace's own retirement is
CN16's effective-suspend rule. A cntlr that keeps the transfer device but
stops serving it — demoted to standby, or at a level from
`SP_LEVEL_NO_THINPOOL` up to but excluding `SP_LEVEL_DISABLE`, or the
origin td provisioning-deferred or the destination of a `clone_list`
entry (below), or, on a primary too, an origin that no longer resolves
(CN29) — reloads the live `CnXferFinalName` onto an error
table of its own size, as CN9's pre-step 3, before any layer touches what
is under it: a linear still mapping the origin td's raid0 holds it open
and the raid0's removal would fail EBUSY (CN19's no-thin-pool level). On
a pass whose sweep an unanswered listing stopped (CN21) pre-step 3 does
not run, and the build phase makes the same reload when it converges the
device — still after pre-step 1 has made whatever ANA move the plan wants
for the transfer's namespace. At `SP_LEVEL_DISABLE` the pre-step still
runs — nothing serves the device at that level either — but it no longer
decides anything: the wanted set is empty, so the transfer device is
removed outright a layer later with every other cntlr-scoped object
(CN19's disable level, CN21's L2). When the plan cannot size that table —
the origin namespace is not in it at all, or it is but its td left
`td_list` in the same request, which leaves the namespace's size unknown
— the size is summed from the device's own live table instead, by
pre-step 3 and, on a pass whose sweep an unanswered listing stopped, by
the build's converge of the transfer, which records the origin error rows
after it; without that fallback the demotion would be skipped and the
departing raid0 never released. A primary is no exception: an unresolved
origin makes `xferServed` false there as well, so the primary demotes the
device like a standby and the transfer no longer holds the departed raid0
against L6 — a linear left serving would keep that raid0's
`dmsetup remove` failing EBUSY on every pass while the transfer stays in
the request. Its namespace stays `AnaGrpIdOptimized` all the same, as it
does at `SP_LEVEL_NO_THINPOOL`: the transfer's desired group follows the
role, the level, deferral and the fence flag (CN34) only, so the
destination is handed IO errors
from the error table, not a queue: an origin gone from the request is
lost for good, a level is the operator's choice, and a wait for either
would never end. A transfer whose origin is gone gets no export step, so
no list step and no cut (CN33), and it counts as safe: once demoted, its
device is an error table, which serves no data, so a host the same
request takes off the transfer keeps its connection and reads only IO
errors; a demotion that fails leaves the departed td's raid0 mapped
(Known limits). The live table is deliberately not the
plan applied last time: it is the same answer, from the kernel, with
nothing remembered. A transfer whose origin td is provisioning-deferred
(CN9) is deferred with it: its three rows report
`RES_STATUS_PROVISIONING` and its namespace stays `AnaGrpIdInaccessible`
— mapping a linear over a raid0 that does not exist yet would only
produce an `ERROR` and an `err_epoch`. So is a transfer whose origin td
is the destination of a `clone_list` entry (the plan's `cloneByTd`, as
CN16's clone rule keys on it): that td's raid0 has holes below the
dm-clone until the copy is whole, which a transfer must never export, and
the transfer waits on its error table until the clone leaves the request.
The gateway refuses such a pair in either order (`architecture.md`,
Transfers, Clones); a record written before those refusals can still hold
one.

**A transfer turns optimized only over what the desired state wants, and
never while its subsystem is not safe**, by CN16's rules and for their
reasons. Its subsystem's list step and, in cut mode, its cut (CN33) come
before its device step, and a transfer whose subsystem is not safe has its
namespace moved to inaccessible right after them and kept there to the
pass's end; one whose move fails gets no linear over the origin in place of
what its device maps (CN33). Where its subsystem is safe, the build's transfer loop moves a
transfer whose desired group is optimized there only in a converge that
put its transfer device where the desired state wants it, or found it
there: the linear over the origin td's raid0 where the transfer is
served, the error table where it is not on purpose, and for an origin
that no longer resolves a demotion that succeeded or a device that is
not there. A transfer whose device step fails keeps its group, except a
served one whose device's live table is an error table, which moves to
inaccessible — at a promotion that came before the sides' ANA flips the
origin's raid0 is not there yet. A transfer namespace the build creates,
or finds not enabled, gets `AnaGrpIdInaccessible` before its enable, and so
does one the step disables to enable it again under another device or
identity, a new namespace, a state no request reaches through the
gateway. A device step that fails after the list step leaves the rest of
the export alone, the namespace and the port link; the subsystem's row
then comes from the list step and a read of the port link. A
converge that leaves the device of a transfer whose desired group is
optimized off what the desired state wants, a transfer's move that fails
and a failed step of the transfer's export, its subsystem, its namespace
or its port link, each leave a row that the converge's own reply and a
read name (CN30), so the worker's re-send runs the step again; a device
left off what is wanted because the origin's raid0 is not built yet
waits for the names of the stack under it, as a namespace does (CN16).
The clone in the other pool then waits rather than reads IO errors. The
cntlr's verdict names a transfer device that is not as wanted (CN30) only
while its origin td's raid0 reads `OK` where the transfer is served
(`xferServed`); elsewhere the device is an error table, which rests on no
row of the cntlr, so the verdict names it whatever the raid0's row reads
— save a transfer whose origin the request no longer names, whose rows
the verdict leaves out (CN30; Known limits). Reason: at a level from
`SP_LEVEL_NO_THINPOOL` up to but excluding `SP_LEVEL_DISABLE` the raid0's
row is the level's, which never reads `OK`, so an error-table step that
failed there would be named by nothing.

CN33. The cut of a removed host (`nvmetconn.go`; both roles;
`architecture.md`, Primary cntlr). nvmet checks a subsystem's allowed
hosts only when a host connects, so a host the desired state takes off a
subsystem's list keeps its **nvmet connection** — the kernel's controller
of that host on that subsystem — until the controller node ends it. A
kernel built with `CONFIG_NVME_TARGET_DEBUGFS`, of 6.11 or newer, with
debugfs mounted, shows each nvmet connection as a directory of the
subsystem's debug directory (`agent.NvmetDebugRoot`), whose "hostnqn"
names the host and whose "state" ends the connection on a write of
"fatal", which a kernel under lockdown refuses; the kernel frees the
directory once the connection's requests in flight have completed, in the
common case a moment later. A **stray
connection** is one whose host is not on its subsystem's list in the
desired state. The listing with its reads of "hostnqn" is
`agent.Nvmet.ListNvmetConns`, the read of a connection's "state" is
`agent.Nvmet.NvmetConnState`, and the write with its read of "hostnqn"
just before it is `agent.Nvmet.EndNvmetConn`; the dn agent never calls any
of them. Nor does it call `agent.Nvmet.AdmitsOnly`, the strict read of
what the kernel admits to a subsystem below.

**Cut mode** is decided once, by the start check (CN-CM2): cut where the
check finds no cause (`agent.HostCutCauses`), no cut where it finds one and
`--ignore-host-disconnection` let the agent start. It never changes while
the agent runs: a node that gains the ability later, by debugfs mounted at
/sys/kernel/debug, by nvmet loaded, or by a reboot into a kernel with the
option and no lockdown, cuts only once the agent is started again, and a
debug directory that goes under a running agent in cut mode (nvmet
reloaded without the option) reads as a cut that did not hold, never as a
pass. In no cut mode no converge and no read reads the debug directory,
the rows and the safety of each subsystem read as if every cut held, and a
removed host keeps its connection (`architecture.md`, Known limits).

**The list step and the cut.** Every converge steps each subsystem's list,
its `EnsureSubsystem`, first: a pool subsystem's before the transfers and
the ns-devs, a transfer's before its device step (CN9). A step that fails
is followed by a strict read of what the kernel admits
(`agent.Nvmet.AdmitsOnly`: its "attr_allow_any_host" reads 0 and no host
linked into its allowed_hosts is off the desired list, a subsystem that is
not there admitting none). That read decides. The step links the new hosts
before it unlinks the removed ones and stops at its first failure, so in a
request that removes a host, a step that fails at a link or an unlink
leaves that host linked, and the list is not safe. A step that fails in a
request that removes no host is safe only when the read answers and finds
"attr_allow_any_host" 0, as after a failed attribute write or a failed add
of a host; a failed close of a subsystem found open, or a read that does
not answer, is not safe. Once the list admits no host off the desired list,
the converge in cut mode cuts: it lists the subsystem's debug directory,
writes "fatal" to each stray connection and lists again, pausing between
listings, until no stray connection is left or the pass's budget is spent
(`CnStrayCutPassBudget`, one budget for every cut of the pass, so a pass
whose cuts do not hold waits that long in all). A host the cut ends is then
refused when it connects again. It covers every subsystem of the pool
(CN16) and every transfer whose origin resolves (CN17), on the primary and
on every standby. It never runs while the list still admits a removed host,
since that host would connect again, nor for a transfer whose origin is
gone, which has no list step, and it never reads a subsystem the request
does not name: a dn agent's export, a subsystem made by hand and another
agent's subsystem on the same kernel are never listed or cut. Each listing
judges a connection by the host its directory names alone: the kernel gives
a freed cntlid, and with it the directory's name, to the next connection at
once, so a directory a new connection of an allowed host took over is no
stray connection. The pass writes each name and host once while its
listings keep showing that pair: a pair a listing no longer shows is
forgotten, so one that went and came back is written again, and a pair
still shown is written a second time only when its "state" reads neither
"fatal" nor nothing. A written connection reads "fatal" until it is freed,
unless its host enables it after the write, which sets "ready", and then
the second write only repeats the end; a new connection of the same stray
host under the freed name reads "ready" once its host has enabled it, and
nothing before, which waits for a later listing or the next pass and only
delays its end; a stray of another host under a freed name is a new pair.
Each write reads the connection's host again just before it and leaves
alone a directory that now names another host. A file that is not there is
a connection that has gone, and so is a write that answers EIO, which
debugfs gives through a file the kernel removed after its open, never a
refusal; a read that answers EIO is read once more: a file then not there
has gone, one that answers is judged by what it says, as a new connection
that took the freed name, and a second EIO is a read that failed. A
listing, or a read of a connection's host before a write, that fails
otherwise, and a subsystem with no debug directory, end the cut not held as
connections not read; a write the kernel refuses, logged, and a read of a
written connection's "state" that fails end it with the stray still listed,
as a wait the budget ends does. The write goes by the directory's name, so
it can end an allowed host's connection that takes a freed name between
that read and the write (Known limits). The cut **held** when its last
listing answered and showed no stray connection. The cut keeps nothing: a
host that passed the kernel's check before a list change can show its
connection after the cut, and the next converge cuts it: the one a later
change of the pool brings, or, with none, the one of the worker's re-send
once the next read names it. Reason for the wait in the converge: a
connection's directory goes a fraction of a second after its write, so the
converge's own row and code say held in the common case, and no re-send is
needed for it, and a reader of that row, such as the CSI driver's detach
and attach (`csi.md` CSI10), finds the cut held in that converge's own row,
with no wait for a check round's re-send.

**Safe.** A subsystem is **safe** in a pass when its list step held, or
failed while the strict read finds the kernel admitting no host off the
desired list, and, in cut mode, its cut held; a read that fails is not safe.
A subsystem that is not safe has every namespace of it — the planned ones,
and every one the kernel lists under it, which a listing that fails leaves
to the planned ones — moved to inaccessible right after its list step,
before the ns-dev loop and before a transfer's device step, each move read
back strictly, a namespace that is not there counting as moved, since the
build's object step, where it runs, creates it in the inaccessible group and
the last loops leave it there; one that fails, or whose group does not read
back inaccessible, is logged, its row wants the inaccessible group (CN28),
and its device step puts no data under it: an ns-dev is created, or gets a
table other than the one it has, only to park it on the td's `CnErrorName`
or to put the read-only level's error-writes table over the device it maps
(one target over that device, of the ns-dev's own length, so no grow), and
one already on the table the rules select is at most resumed or made
writable, which moves no data; a transfer device gets no linear over the
origin where it is not on that linear already; each keeps what it maps (a
transfer device on that linear is at most resumed or made writable, as an
ns-dev is), the device's row `ERROR` "namespace <nqn>/<idx> not moved to
inaccessible" where the step would create the device or load another table
on it otherwise, and its own row on a device already on what the rules
select or one the step parks or wraps read-only, save an ns-dev CN18's hold
keeps off the table the rules select, which reads "not moved" whatever the
step did with it, a missing one the step creates parked included. A read
gives the same row, from the namespace's group and the subsystem's safety, a
held ns-dev's included (CN18), and the same error where the backing's number
does not read; it differs in one case: where the move's write went through
and only its read-back failed, a later read finds the namespace inaccessible
and gives the device's own row: its table not the desired one, or the device
missing. The build's last loops leave these namespaces there to the pass's
end (CN16, CN17). Where the subsystem is safe no namespace of it is held
back: the last loops move each one as CN16 and CN17 select. A transfer whose
origin is gone has no list step and counts as safe: its device, once
demoted, is an error table, which serves no data (Known limits: a demotion
that fails). A read decides safety the same way: configfs as desired, or the
strict read where it is not, and in cut mode its own listing. Reason: in cut
mode no device of the pass serves a removed host anything new, by the pass's
order and by a failed move keeping its device off new data, whatever the
pass changes under the namespace, save a host whose connect passed nvmet's
check before the list step took it off and whose connection shows only after
the cut's last listing (The cut keeps nothing, above): the pass counts the
subsystem safe and serves that host until the next converge cuts it. The
costs are that window and that the allowed hosts of a subsystem stall while
it is not safe (Known limits). In no cut mode every subsystem whose list is
safe counts as safe, and a removed host keeps its connection and is served
as CN16 and CN17 select (Cut mode, above).

**The read.** A read in cut mode lists, once, the debug directory of each
subsystem it reads whose list is safe, reads the lockdown file when that
listing shows a stray, and writes nothing. A converge
whose transfer device step fails after the transfer's list step writes
the subsystem's row from that step and a read of its port link.

**The row and its name.** A subsystem's row, the pool's or a transfer's,
reads, while its cut has not held and everything else of the row reads
`OK`, one of three, which a converge and a read give alike for the same
node: `RES_STATUS_PENDING`, "host <nqn> still connected" with the count of
the others, while a stray connection is still listed — after the wait,
after a write the kernel refused (logged, `log.md`, The cut of a removed
host) or after a failed read of a written connection's "state";
`RES_STATUS_ERROR`, "nvmet connections not ended: lockdown <mode>", in its
place while the lockdown file shows a mode in force, which
refuses every write that ends a connection (a read of the file that does
not answer is read as no lockdown, and the row reads pending); and `RES_STATUS_ERROR`, "nvmet connections
not read: " and the cause, after a listing or a read of a connection's
host that failed, or with no debug directory. A read never writes and
never reads "state", so the refusal and the failed "state" read are no
part of the row: what both channels read, the listing and the lockdown
file, decides it. An error of configfs or of the port link wins, and a
deferred transfer's subsystem reads `RES_STATUS_PROVISIONING` only where it
would read `OK`. The cntlr's verdict names a pending row as "<nqn>:
pending: <its text>" on both channels (CN30), so the worker sends the
syncup again every round until the cut holds (`dnv-worker.md` RW4), and
leaves the namespace under it unnamed, the subsystem's name bringing the
re-send. A pending row sets no health epoch (`dnv-worker.md` HL2), so a
stray connection that outlasts the wait fails no cntlr over. The cut's
error rows are a name only a read gives, "<nqn>: differs: <its text>"
(CN30): a converge, which would only meet the same fact again, leaves them
unnamed, so its reply's code is zero for them, the next round's read is
not cancelled by a re-send, completes and names the row with the leftover
code, and its round, a new observation a round asked for, counts the
error row (`dnv-worker.md` RW4 step 5, RW23); the next round's re-send
brings a converge, and the round after it reads again, so every second
round counts toward the worker's threshold reactions, the failover and the
replacement (`dnv-worker.md` AR5, AR7, AR10). Reason: a node that cannot
read its nvmet connections, or whose lockdown the lockdown file shows
refuses every end, stays unsafe until an operator acts, while a stray
connection ends by itself, mostly within the wait.

CN34. The fence watch (`fence.go`; primary only). A failover fences the
old primary on every side: each disk node moves its export to that
cntlr's node onto a dm-error and into the standby's ANA group,
non-optimized (`dnagent.md` DN10). An old primary that heard nothing of
the failover, its network cut or its agent stopped, still serves its
namespaces optimized: a host still on its path has its writes fail, and
its reads of a block written through the new primary can return zeros
from a thin pool that maps no block there and needs no leg to say so. A
disk node gives a primary's path the standby group only when the role
moved, so the fence is read as: no leg path live and optimized, and at
least one live and non-optimized. Reason for one path and not all: after a
network cut a host's controller and the node's own leg controllers
reconnect each at its own retry, and a host whose path comes back first
must meet a node that has already read its fence. A migration's gap moves
a path to inaccessible, not to the standby group. Each converge of a
primary that builds legs keeps one watch of the cntlr (`keepFenceWatch`),
made anew when the plan's legs, their sides or its namespaces change and
ended, with its fence flag dropped, when the cntlr is dropped or its plan
builds no leg it watches: it is no primary, its level builds no leg, or
every leg it builds still provisions (`fenceInputs`). One loop of the agent's (`fenceWatchLoop`) reads every watch each
`common.CnFenceCheckInterval` over one NVMe walk of the node, and a watch's
read stops at the first optimized live path, so a serving primary costs
one leg lookup a tick. A lookup or an address read that did not answer
reads as neither picture, unless another leg's path reads optimized. A
watch is armed once it has seen the cntlr serve: a leg path optimized, a
namespace of the cntlr in the optimized group, or a pool device of the
cntlr, which a standby never holds and an agent's restart leaves in place.
Reason: a new primary whose disk nodes have not opened its paths shows the
fence's picture, and has not served. A tick reads the leg paths and the
namespaces' groups from sysfs and configfs and runs no command; a
primary's converge arms its watch after its build when a namespace reads
optimized or a pool device of the cntlr stands (`armFenceWatch`), and one
that stops after a teardown sweep that left a stack (CN35) serves the
standby's shape and arms nothing. Reason: a watch not armed yet, of a new
primary or of one at a level with no thin pool whose paths have not read
optimized, would otherwise run `dmsetup info` once per slice each tick,
between two syncups. An armed watch that reads the fence
takes the node read lock and the cntlr's object lock, each only when free,
so it never waits behind a converge or a read and a held lock leaves the
move to the next tick, and only for a cntlr the agent still holds; it reads
the legs again in a walk of its own, sets the cntlr's fence flag
(`cntlrState.fenced`), and moves each namespace of the cntlr's host-facing
subsystems and transfers that is not inaccessible to the inaccessible group
(`moveDark`), logged at Warn, on every tick while the fence reads so, so a
move that failed is made again. A host on that path then queues its IO, and
its multipath sends it on through the new primary's path. The plan of every
converge and read of a primary reads the flag once (`applyFence`) and wants
every namespace and transfer in the inaccessible group while it is set, so
a converge keeps the move and a read names nothing (CN30). A primary's
converge also reads the fence itself, from the lookups of its leg step,
before its build moves any namespace (`fenceAfterLegs`): a cntlr that has
served and reads it gets the flag. Reason: an agent that restarts after
its watch moved the namespaces forgets the flag, and its startup converge
would move them back before a watch reads anything. A leg path read
optimized drops the flag, and so does the end of the watch (above). Nothing of this runs while the agent is stopped. A disk
node that, from older local files, serves the primary as a standby while
every other leg of the primary has no live path, makes the primary read
fenced until that disk node's syncup: a pause of its hosts, which the
watch's next read of an optimized path and the read that names the groups
end.

CN35. The term of a primary's stack (`term.go`). A demotion's sweep can
stop part way, as when a listing does not answer or a command runs into
its time limit, and leave an md array, a thin pool, a thin volume, a raid0
or a pool concat of the cntlr. dm-thin reads a pool's metadata from its
legs only when the pool device is made, and the build keeps an array or a
pool it finds; so an old primary that got the role back while such a pool
stood would serve from mappings that miss every block the other primary
wrote in between, reading zeros there, and its next commit would write its
old metadata over the newer. The stack's device names carry the pool and
the node, not the cntlr, so a cntlr made on a node that held an earlier
cntlr of the same pool can find such a pool too. Each term of a primary has
a number, the cntlr record's `primary_revision` (`architecture.md`,
Terminology and object model), written by the failover that makes the cntlr the primary and by a
replacement made as the primary, and the agent keeps the number its stack
was built under in the local store (`LocalStackTermPath`, a `StackTerm`;
`cntlrState.stackTerm`), loaded at its start (CN2).

A primary converge whose request carries a term the kept one is not, none
included (`termMismatch`), first reads what the node holds of a primary
stack of the pool (`termStep`, `stackThere`): a device-mapper device of the
pool of a stack kind (the pool concats, the pool, the thin volumes, the
raid0s and a RedundNone group's linear) or an md array of one of its
groups.

1. Nothing there: nothing is left to remove, and the converge saves the
   new term and goes on as any primary converge. A failover onto a clean
   standby, the usual case, so costs one listing of the node's devices and
   arrays more.
2. A piece there, no term kept, and a namespace of the cntlr in the
   optimized group: the stack serves, so it is the one this role's primary
   built and lost its term file with (a lost store disk, whose stack is
   re-adopted probe-first, CN21; a term file that does not load; or a
   cntlr file that does not load, whose cntlr comes back by the re-send
   with no term). The converge takes it as it stands under the request's
   term, logged at Warn, and saves the term. A demotion's sweep moves the
   namespaces to the inaccessible group before it removes anything, and
   the fence watch (CN34) does on a fenced primary, so a stale stack reads
   served here only when both moves failed, or, for a cntlr new on its
   node, when the node-level sweep of an earlier cntlr of the pool there
   left its stack and namespaces as they stood (`scope.md`).
3. Any other piece there, and a read that does not answer: the converge
   runs its first sweep with the plan of a standby (`standbyPlanOf`). The
   sweep removes what a standby does not hold, parks the namespace devices
   on their dm-errors and moves the namespaces to the inaccessible group.
   Only when that sweep is clean does the agent save the new term and
   build as the primary, in the same pass, from the legs, as a new primary
   does. A sweep that is not clean ends the pass with the standby's shape
   built and nothing served, logged at Warn: the report holds an `ERROR`
   row for each slice's pool naming both terms (`termLeftRows`), so the
   primary reads unhealthy and settling, and the failover can move the
   role to a clean standby (`dnv-worker.md` HL2, AR5); the sweep's
   leftovers make the code.

While the kept term is not the request's, a cntlr's read names the cntlr,
so the worker sends the syncup again until the converge has taken the
term. A request with no term, a pool's first primary or a record an older
build wrote, never tears down: a primary that served before an upgrade
keeps serving and removes nothing. A save of the term that fails is logged
and keeps the term in memory with the file marked unsaved; each later
primary converge under that term saves it again until it lands
(`saveTermAgain`). A standby converge whose sweep is clean forgets the
term and removes the file. A standby's converge and read say in its report
whether its sweep left a piece of a primary stack (`CntlrInfo.stack_left`,
a field and no row, so it moves no health epoch), by which the worker
passes over it in a failover's election (`dnv-worker.md` AR5).

CN18. Clones (`clone.go`; primary only; `architecture.md`, Clones;
`sp_level` below `SP_LEVEL_NO_CLONE`). Per `clone_list` entry, in order.
A clone whose stored `src_ns_idx` names no one namespace, zero or
`NvmeNsidAll`, which an older gateway took, passes no step: the converge
and the read read nothing of its source and connect nothing, the target row
reads `RES_STATUS_MISSING` with `RES_REASON_SOURCE_FAULT` and details that
name the number and say the clone is not built, and the dm-clone row,
while no dm-clone is there, reads the source not ready
(`cloneSource.badNsIdx`); a dm-clone that an older build's primary built
over it reads its own status (below). Reason:
the source's lookup reads zero as any namespace (`nsidIs`), so a build
would copy whichever namespace the source lists first, and no namespace
has the broadcast number; the row, not the cntlr gate, carries it, as a
gate's refusal would stop every cntlr of the pool, and a missing row with
that reason sets no health epoch. A dm-clone an older build's primary built
over such a clone is left alone: its pass ends before any step on it, so
its copy goes on until its primary moves, its node restarts or a level step
at or above `SP_LEVEL_NO_CLONE` removes it, and it is never resumed or
given back its hydration.

1. `nvme connect` to `src_nqn` at every entry of `src_tr_conf_list` that
   the source's lookup holds no controller for, in any state
   (`srcToConnect`, the one test the converge connects by and a cntlr's
   read names the entries by: The clone names, below) — one subsystem, one
   path per source cntlr; the source's own ANA picks the serving path —
   with the host NQN `CnHostNqn` and the `dnagent.md` SH20 flags, its fast
   IO fail timeout `DefaultNvmeFastIoFailTmo` whatever the pool's
   (`dnagent.md` SH20 gives the reason). The source passes step 1 once its
   namespace device is there and either every entry has a controller, in
   any state, or one has a live controller (`cloneSource.ready`), so a
   source address that does not answer, as a dead or replaced source
   cntlr's, does not hold the build. A source that passes before any
   connect connects nothing here: the entries with no controller are tried
   at the end of the converge, after every clone's build and the ns-devs
   and namespaces (CN16) (`connectClonesLate`), their dials first, beside
   each other and outside the pass's budget, so the addresses that do not
   answer cost the pass one dial timeout at most and are marked dead for
   it, then their connects in what is left of the budget; the target row
   is then written again from the read after them. Otherwise the entries
   are connected in order, and with several to connect each is first tried
   once, with no retry and no draw on the budget, so an address that does
   not answer takes nothing from the connect of one that answers or from
   its head wait: a refused one costs its one attempt, and a dead one
   listed before one that answers its dial timeout, outside the budget. A
   connect that fails does not end the step; the ones that failed are tried
   again in the budget while the source does not pass; once a connect
   leaves the source passing step 1, the entries left wait for the end of
   the converge, as above. The connects that failed lead the target row's
   details, in their order, and that row names each entry with no live
   controller (the shared rule below); a read names each entry the source
   has no controller for (The clone names, below), whose re-send tries it
   again. Reason: the move procedure gives a clone every cntlr of the
   source pool, so one source machine that is down would otherwise keep
   every host of the volume waiting until an operator gave the clone the
   addresses that answer. The source namespace device
   is found by a lookup in the pass's sysfs walk like CN10's, by
   `src_nqn` and the nsid `src_ns_idx`. When the walk holds no entry for
   the source, or its entry fails CN10's check, the converge walks once
   more before it connects the source: every cntlr of the node may
   connect a clone source, so another may have connected it since the
   walk, and a source that walk finds connected is adopted. The connect
   step is CN10's, drawing on the same pass budget the legs drew on: a
   failed connect is retried within the pass while the budget covers the
   pause, and after a connect this pass made the source is looked up
   again, as CN10's head wait looks a leg up, until the source namespace's
   head is complete, on CN10's terms. With the budget spent — the legs
   may have spent it — a source that did not connect, or whose namespace
   did not appear, fails step 1 ("no namespace … on …" for the latter),
   and a source whose head is picked but not complete passes step 1 and is
   used as it is: step 1 reads no number, and step 3's table names the
   source by its number (CN28), so a read of that number that fails fails
   step 3. CN10's unknown-controller rule is not applied here: a source
   controller whose "address" did not answer matches no entry, so an
   entry it alone serves reads unconnected and is connected again — a
   duplicate the host refuses while that controller lives, which step 1
   passes over once the budget is spent, trying the next entry — and
   nothing is disconnected, since
   step 1 retires no path; a cntlr's read names no entry while such an
   address read does not answer (The clone names, below). CN10's rule
   for a walk or a lookup that did not answer is applied: it fails step 1
   naming the read, and nothing is connected on it; `clone_id_to_dm_clone`
   then reads, while no dm-clone of the clone is up, `MISSING` "source
   unknown: …" naming the read, where step 1's other failures read "source
   not connected" (the shared rule below). A source whose disconnect a
   sweep has set going is neither adopted nor connected while that
   disconnect runs: step 1 fails naming it, a read names nothing for the
   source meanwhile, and once the disconnect has returned a read names
   each entry with no controller, whose re-send reads the source afresh
   and connects it (CN10's disconnect registry).
2. The metadata device: the clone's clone meta group (`architecture.md`,
   Terminology and object model), whose legs CN10 connects and wraps and
   whose md array or `CnGrpName` linear CN12 builds earlier in the same
   pass. The group is ready when its row of the pass (`grp_id_to_md_raid`,
   CN28) reads `OK`, and the destination is ready when the td's raid0 row
   of the pass (`td_id_to_raid0`, CN28) reads `OK`: on a converge, when
   CN15's step of the raid0 in the same pass did not fail; on a read, when
   the raid0 is there with the stripe the td wants and resumed. A running
   array's row reads `OK`, degraded or not,
   unless a read of the array fails, another array also holds legs of the
   group, it holds a foreign member, the in-sync guard holds over it, on
   a converge and a read alike, or, on a converge, its member
   reconciliation fails otherwise (CN12, CN28): each of these reports
   the group `ERROR`, and the group is not ready for that pass. A group or
   a destination that is not ready ends the pass for the clone: no
   dm-clone is created over it, and one an earlier pass built is left as
   it is; a dm-clone that serves serves on (CN16 rule 5). The group's own
   fault is re-driven as a slice's group's is, by the group's names (CN12,
   CN30), the raid0's by its row's name on both channels (CN30), and once
   both rows read `OK` a read names the dm-clone the build would create or
   change (The clone names, below). Reason: a dm-clone created over a device that is not
   the group's assembled array would format new metadata there and copy
   the source over what the hosts wrote; one over a raid0 that is not the
   stripe the td wants would copy regions into blocks the raid0's later
   reload moves away, while its metadata counts them copied, and one over a
   suspended raid0 would hold its copy and the hosts' writes behind it;
   a destination raid0 not as the td wants over thin volumes that are is
   named by its own row on both channels (CN30), and the re-send that name
   brings builds the raid0 and then the dm-clone; the row is the one test
   of readiness, the one the worker
   judges and the one the probe writes; and the group's or the raid0's own
   row says what is wrong with it, so the clone's row says only which of
   them holds the dm-clone back (below). The build
   then reads the dm-clone, and that read decides steps
   3 to 5. The build goes on to step 3 by the one test a cntlr's read
   names the dm-clone by (`cloneDmGate`): the source ready, the group and
   the destination ready, and the dm-clone's read answered with its
   metadata neither read-only nor failed. A read that fails or does not
   answer, of a dm-clone that is there, ends the pass the same way:
   nothing is created or enabled, and
   CN16 reads the status again and moves no ns-dev onto a dm-clone it has
   not seen serve. A dm-clone that a `dmsetup info` after a failed read
   confirms gone reads as absent, and step 3 creates it. A dm-clone whose
   metadata is read-only or failed — dm-clone leaves read-write mode when
   an operation on its metadata device fails — ends the pass too and is
   left as it is: no chunk lands and no enable takes in that mode, its row
   reads `ERROR` naming the mode, CN16 does not serve through it, and
   nothing the agent does takes it back to read-write mode (Known limits).
3. The dm-clone `CnCloneFinalName`: metadata = the clone meta group's
   device, named by its number by the rule the pool concats name a group
   by (CN13: an md array's from the pass's md walk, a `CnGrpName`'s from
   `dmsetup info`), destination = the destination td's `CnRaid0Name`,
   source = the connected device by the number its head name holds, taken
   only once one more lookup of the source, made after that read, finds
   the same head, and checked once more after a create or a reload, which
   load the table with hydration off, so before step 5: the head must
   still carry the name and the name the number (`takeCheckedStep`,
   `headHolds`; CN10, The head is looked up again around its number). A
   source that changed fails the clone for the pass: before the step no
   step runs; a dm-clone the step created is removed before anything maps
   it; and a reload, of a dm-clone an ns-dev maps, is checked while its new
   table waits, and dropped for the old one, so no read ever reaches
   another pool's volume. A step whose live table maps the number already
   takes neither look. Region size = one block in sectors,
   created with the two features "no_hydration no_discard_passdown" always
   — the second feature is not optional: a discard is this design's
   metadata-only "mark hydrated" primitive (`architecture.md`, Bitmap push
   protocol, and raid0 bitmap math), and with passdown enabled dm-clone
   also remaps the discard to the destination, unmapping a block a host
   wrote through the dm-clone; `agent.CloneTable` carries the parameter
   and every caller passes it, because a discard must stay a
   metadata-only mark for the dn migration clone as for the cn clone. Over
   a group that holds the clone's metadata already — a new primary, a
   rebooted node, a dm-clone the level or a sweep removed —
   dm-clone loads that metadata, and the copy goes on from where it was;
   over a fresh group it finds the first data block zeroed
   (`architecture.md`, Side provisioning protocol) and formats new
   metadata there. A dm-clone that is there is converged probe-first: only
   its target, its size and its four positional arguments are compared,
   since `dmsetup table` prints
   the constructor's feature and core arguments back and never the live
   hydration state, which `dmsetup status` alone shows: the table's feature
   arguments are the create's own fixed pair and its core arguments the
   create's own copy of `dm_clone_conf`, which no request changes after the
   create, and the live knobs are converged by message from the status, so
   a compare of them would find nothing a reload could change; one that
   differs is reloaded, with hydration off. One predicate decides step
   3's create, reload or resume and steps 4 and 5, for the converge and for
   a cntlr's read (`cloneDmBuild`); the knob messages below are not part of
   it. Step 3 creates a dm-clone that is absent, reloads one whose table
   differs — in its target, its size or one of the four positional arguments: the
   metadata device's number, the destination's, the source head's and the
   region size — and resumes one suspended on the table it wants; step 4
   applies the chunks after any of those and on a dm-clone found with
   hydration off, and step 5 enables hydration wherever it is off. The
   read-only flag is not read: a dm-clone that an operator's `blockdev
   --setro` made read-only is neither reloaded nor made writable, and no
   read names it (CN30), unlike the devices of CN10 (A read-only device is
   made writable). Reason: the flag stops no write of the hosts. Their IO
   reaches the dm-clone as bios the ns-dev above it remaps, and the block
   layer only warns once on such a bio to a read-only device
   (`architecture.md`, SpLevel); the flag refuses only IO through the
   dm-clone's own node, such as the discards of step 4's chunks, a failure
   of which costs only an extra copy. So the flag is no fault a converge
   has to cure. Then the `hydration_threshold`
   and `hydration_batch_size` messages from `dm_clone_conf`, one per
   non-zero member the probed status does not already show (probe-first,
   `dnagent.md` SH16; a zero leaves the target's own default in place,
   `architecture.md`, Common validation).
4. On a pass whose step 3 created, resumed or reloaded the dm-clone — a
   dm-clone found suspended on the table it wants is resumed, and a chunk
   pushed while it was suspended sent no discard (CN22) — or whose read
   before step 3 found hydration off, apply every bitmap chunk of the
   applied set (`dnagent.md` SH21) — the CN22 fold over the
   `(src_slice_idx, bm_idx)`-addressed chunks this node holds, read in
   place. A dm-clone found with hydration off is one a build left short of
   step 5 — an agent killed between steps 3 and 5, a create killed after
   its ioctl ran, a refused enable — and its metadata is on its clone meta
   group, so the build finishes it rather than rebuilds it. Re-applying is
   idempotent: a chunk marks hydrated only a region not copied yet whose
   source is unmapped, and dm-clone drops a discard of a region it has
   copied.
5. The `enable_hydration` message to the dm-clone (`dmsetup message`) —
   only after step 4, so the chunks the node holds land before the copy
   starts.
6. Put the destination td's ns-devs onto the dm-clone and set ANA per
   CN16 — a reload when they already exist; a fresh converge simply
   creates them in CN16 with the clone backing (rule 5), which CN16
   installs only once the dm-clone serves: its status shows the hydration
   step 5 enabled and its metadata read-write. With `auto_resume` false
   the namespaces stay effectively suspended until
   `UpdateNamespaceSuspended`, or until the clone's latch — the worker's
   once the copy is whole (`dnv-worker.md` CLD13), or `DeleteClone`'s —
   clears the stored flag.

**The clone names.** Only a converge connects a clone's source and builds
its dm-clone, and the worker brings a converge on a code, never on a row
(`dnv-worker.md` RW4), so a cntlr's read names (CN30) the entries step 1
would connect and the dm-clone while step 3's create, reload or resume, or
steps 4 and 5, would act on it, from
the one lookup of the source and the one read of the dm-clone its rows take
(below). It names each entry of `src_tr_conf_list` the lookup holds no
controller for (`srcToConnect`) while no sweep's disconnect of the source
is in flight, the lookup answered and every controller's "address" read
answered (`cloneSource.toName`); a read alone gives this name. It names the
dm-clone past the build's gate (`cloneDmGate`) while the build would act
on it (`cloneDmBuild`): absent, suspended, with a table other than the one
step 3 would load, by its target, its size and its four positional
arguments, or with hydration off. For the table it takes step 3's reads:
the dm-clone's table, the destination's number and a `CnGrpName` group's
from its reading, and the source head's number and an md group's array's
from "/sys/block" (CN28). A converge names the dm-clone in its own verdict
when step 3's create, reload or resume, or the enable's message, fails; a
failed knob message is only logged. A read that did not answer names
nothing, on either channel, and neither does a dm-clone whose metadata is
read-only or failed.
So the worker's re-send connects a source whose controller the kernel
deleted, reloads a dm-clone onto a source that came back under a new head
number, which only the table compare shows, and finishes a dm-clone whose
create, reload, resume or enable failed or that was left suspended; once
it serves, CN16 rule 5 serves the namespaces of an `auto_resume` clone that
waited parked, and a failed step of their ns-devs is named in turn (CN30).
The read names no entry while a controller's "address" read does not
answer, though the converge connects such an entry: that controller may be
the entry's own, which the host then refuses to connect again as a
duplicate while it lives, so the name would bring a `SyncupCntlr` every
second round for a connect the host refuses. Reason: without the names
each of those states reads code zero until a new revision, and a name over
a state no converge cures, which the converge's own reply would not carry,
would bring a `SyncupCntlr` on every second round (`dnv-worker.md` RW4
step 5) for a converge that changes nothing.

**One rule decides the clone's rows.** For a clone whose destination td
resolves, that carries a clone meta group and that is not deferred, the
converge, wherever its pass ends, and the CN28 probe decide the status of
each of its two rows by one rule, from what each reads of the node: the
source's lookup in the walk, the clone meta group's and the destination
raid0's rows of the pass, and the dm-clone's presence, suspend bit and
status line. The converge reads
after its own steps and a read only reads, so for the same state the two report the
same status, and a row's epoch moves only when the state does:

* `clone_id_to_target`: `RES_STATUS_MISSING` with `RES_REASON_SOURCE_FAULT`
  for a clone whose stored `src_ns_idx` names no one namespace (above),
  first; `RES_STATUS_ERROR` while a sweep's disconnect of
  the source is in flight or the walk or the lookup did not answer, both
  on this node's own side, not the source's; `RES_STATUS_MISSING` with no
  subsystem entry, and for a fault of the source, which is an endpoint
  with no live controller, its details the path states and each such
  endpoint's address and port ("no live path at …"), or no source
  namespace, each with the reason `RES_REASON_SOURCE_FAULT`, save a
  namespace still to come after a connect of the pass (below); an
  endpoint with no live controller reads so beside a dm-clone that serves
  through another endpoint too, since step 1 does not wait for it, so the
  row shows the address that does not answer; and `RES_STATUS_OK` with the
  path states otherwise;
* `clone_id_to_dm_clone`: `RES_STATUS_ERROR` when the dm-clone's read did
  not answer; `RES_STATUS_MISSING` when the dm-clone is absent, its
  details saying why — "source not connected", "source src_ns_idx names
  no one namespace" for a clone stored with such a number (CN18), or
  "source unknown: …" when the walk or the lookup did not answer, while
  step 1 does not read
  the source as connected, each with the reason `RES_REASON_SOURCE_FAULT`
  while the clone meta group is ready, save in the state below that a
  connect of the pass leaves, and with none while the group is not, and
  "metadata group not ready" beside a source step 1 reads as connected
  while the group is not, and "destination raid0 not ready" beside such a
  source and a ready group while the destination's raid0 row is not `OK`,
  each with no reason, as a `MISSING` with no details has none — the
  group's or the raid0's own row says what is wrong with it;
  `RES_STATUS_OK` with the raw status line while the dm-clone serves,
  resumed, its hydration on and its metadata read-write; and
  `RES_STATUS_ERROR`, followed by the line, when it does not: "metadata
  read-only" or "metadata failed" for its metadata mode, then "suspended"
  for a dm-clone suspended, which serves no IO until step 3 resumes it, as
  a suspended pool, concat or raid0 reads (CN28), then "hydration not
  enabled" for hydration off, and "metadata mode not read-write" for a
  line that shows hydration on and no mode.

The source's text on the dm-clone row carries no reason while the clone
meta group is not ready. Reason: a group still to be assembled is a build
in progress, and the worker's settle waits for a `MISSING` row with no
reason but reads one with the source-fault reason as built (`dnv-worker.md`
HL2), so a source this node does not read as ready must not hide that
build from it. For the same reason, a converge whose step 1 ran a connect
of the source in its own pass, and whose read after it finds a controller
at an endpoint it tried, a source that would pass step 1 but for the head,
and no source namespace — the head wait ended with the budget spent, or a
connect failed after the kernel made its controller (`dnagent.md` SH15) —
writes the target row's "no namespace" and the
dm-clone row's source text with no reason: step 1 connects only an
endpoint its lookup found with no controller, so a controller found there
after is one a connect made since that lookup — the pass's own, a failed
one included, or, in a race, another cntlr's — and the kernel adds the
namespace head after it makes the controller, so that namespace may be a
scan still in progress, which a later read reads again, naming the
dm-clone a converge would build once the head is there (The clone names,
above); a controller whose "address" did not answer at that lookup, found
there once it answers, reads the same way, on the side that holds the
settle. A target
row that reads an endpoint's controller not live keeps the reason, so in
that state the dm-clone row alone holds the settle. A read gives that
state the reason (below); the two channels then differ in the reason, and
after a failed connect in the target row's details too, neither of which
moves an epoch (`dnagent.md` SH14), and from the next converge on, which
finds the source connected and connects nothing, a namespace not there
carries the reason on both, whether it stays away or is still to come
(below).

**Only a pass that ran a connect can tell a source still coming up.** The
agent reads the source at one moment and keeps nothing of it from one
pass to the next, so a reading that connected nothing gives the rows of a
source still coming up on this node the source-fault reason by the rule
above, as it gives those of a source that is not ready. Such a reading is
a read — of the state above, or, after a converge whose step 1 connected
nothing because a sweep's disconnect of the source was in flight or a
walk or a lookup did not answer (that converge's own target row reads
`ERROR`), of a source with no subsystem entry until the converge that a
read's name of its endpoints brings connects it — or a converge that finds
a source that would pass step 1 but for the head through controllers
made before its step 1 looked, by an
earlier pass of its own cntlr, as a converge that a re-send for another of
the cntlr's names or a new revision brings, by another clone's step 1 or
by another cntlr's pass, before the kernel adds the namespace head. The
worker's settle reads those rows as built (`dnv-worker.md` HL2), so it can
judge a new primary settled before the converge a read's name brings
builds the rest of the clone, and that build is then judged as a settled
primary's is. Reason: a rule that told those moments apart would have the agent
remember its work from one pass to the next, or would keep a source that
is not ready holding the settle, which the reason exists to end.

A step that fails in a converge decides no status: the error of a failed
connect leads the details of the source's row, and the error of step 3's
converge of the dm-clone or of the enable leads those of the dm-clone's
row when that row is not `OK`. The reads of the dm-clone that the rows are
written from are reads, not such steps, and the row takes them by the
rule above: when one does not answer, its error is the dm-clone row's own
details. `clone_id_to_dm_clone` carries the raw status line whenever the
pass read it, whatever its status — the line `dnagent.md` SH17's status
read answers, none when its read without the flag failed — because
`DeleteClone`'s hydration
check reads it (`architecture.md`, Clones). Where the namespaces serve
from does not follow the rows: CN16 rule 5 reads the dm-clone's status
itself, and no suspend bit, so the ns-devs over a dm-clone suspended on
the table it wants stay on it, their IO waiting in the dm-clone until step
3 resumes it. Reason: a park of such an ns-dev would wait on that IO too,
its reload's suspend flushing the ns-dev under the cntlr's lock until the
soft timeout (`dnagent.md` SH15), while step 3's resume is what ends the
wait. A dm-clone up with hydration off therefore reads
`RES_STATUS_ERROR` on every read as on every converge, and a fault of the
source reads `RES_STATUS_MISSING` on both, while a dm-clone that serves
serves on (Known limits); so does a dm-clone that serves while its clone
meta group's row is not `OK`, its row read from its own status line.
Reason: two reports of one device cannot both be right, and rows that
differ between the channels flip their status, and the health epoch with
it, each time a converge's observation and a read's follow each other. A
clone whose destination td does not resolve, or whose record carries no
clone meta group, reads `RES_STATUS_ERROR` on both rows, naming which, on
both channels, and nothing of it is read or built: there is nothing to
clone onto, or no metadata device to clone with.

**A fault of the source does not itself move the role.** It reads
`RES_STATUS_MISSING`, not `ERROR`, and a missing row sets no health epoch
(`dnv-worker.md` HL2), so the row leads to no failover and no cntlr
replacement; nor does it keep a new primary settling, since the settle
reads a row with the source-fault reason as built (`dnv-worker.md` HL2).
Reason: moving the primary cannot repair the source, and the worker cannot
tell a fault in the primary's own path to the source from one at the
source; the operator can move the role by disabling the primary cntlr
(`dnv-worker.md` AR5). The reason names what this node reads of the
source, not a fault proven on the source's own node: a walk or a lookup
of this node that did not answer leaves the dm-clone absent for the same
cause, a source the pass cannot read as connected. A fault that fails
step 1 brings a converge only while a read names an endpoint with no
controller (The clone names, above), on every second round at most
(`dnv-worker.md` RW4 step 5), each a whole converge that holds the
primary's reads off while it runs; a controller that reconnects by
itself, a walk or a lookup that did not answer and a head not there yet
name nothing and cost nothing (Known limits). A dm-clone up with hydration off, suspended, or
with its metadata read-only or failed, is this node's own fault and reads
`ERROR`:
the primary that takes the role assembles the clone meta group and creates
the dm-clone over the metadata it holds (steps 2 and 3). A clone meta group
no cntlr can assemble leaves the clone's dm-clone row `MISSING` and its
namespaces parked on each primary that has to build the dm-clone, wherever
the role goes, until enough of its legs are back for a cntlr to assemble it
or an operator force-starts it from a leg that holds a full copy, a leg of
its `leg_list` or a retired leg a repair of theirs takes back (CN12, the
forced start; `architecture.md`, Known limits). Reason: a repair adds its
new leg only to a running array (CN12), and leg repair creates no repair for
a group whose array does not run (`dnv-worker.md` AR8). The operator may
delete the clone instead. A dm-clone that serves and whose copy is whole
serves on over such a group, since it writes no metadata (Known limits).

Nothing in the agent runs a stopped build again by itself (CN10, No
converge in the background); each failure is re-driven by what a read or
the converge's own reply names (The clone names, above; CN30). A failure
of step 1 is re-driven by the read's name of an endpoint with no
controller, and by nothing where no converge would connect one. The later
failures each stop the build before the dm-clone serves in the row's
sense, resumed included (step 2): a clone meta group or a destination
that is not ready waits for the names of the group or the raid0 (step
2), and then the read's name of the dm-clone; a read of the dm-clone
before step 3 that does not answer is judged again by the next read, and
one that shows its metadata read-only or failed is named by nothing,
since no converge takes it back (Known limits); a create, reload or
resume of step 3 that fails, and the enable's message, are named by the
converge's own reply and by a read while the build would act, while a
read inside step 3 that did not answer, a device number's among them, is
judged again by the next read, and a clone geometry of 0 is named by
nothing; and a read after the enable that fails or does not show a
dm-clone that serves, whose line the dm-clone row carries
(`architecture.md`, Live-state reporting), leaves the dm-clone to the
next read's name. Some failures stop nothing and are only logged: a
failed knob message of step 3 (the knob keeps the value it had) and a
failed source-chunk discard of step 4 (it costs an extra copy). Step 6 is
CN16's, and a namespace of the td that a pass leaves waiting waits for
the dm-clone's name, where a read gives one, and then its own (CN16);
where the cause is named by nothing, as for the read-only or failed
metadata above, it waits for a converge something else brings, if any
cures it (Known limits). Whatever stopped a pass, CN16 puts the td's
ns-devs on the dm-clone only while it serves (rule 5), which no dm-clone
does before step 5 has run on it; a later pass, the one a name or
something else brings, finishes the build.

**Removing a clone** is not a step of its own: it is the CN21 sweep finding
the clone's objects unwanted and taking them in layer order, which is
exactly the order this stack needs. A clone that left `clone_list` loses its
dm-clone, its source connection — a transfer of this cluster by L5 or the
node-level pass, one in no dnv namespace or a transfer of another cluster by
the node-level pass alone, through its controllers of this cn's host NQN
(CN21); CN8's gate refuses any other source in the dnv namespace — and its
clone meta group's array or group device and legs; one the role or the level
merely suppresses loses its dm-clone, and of its clone meta group only what
the role and the level take from any group — a standby has no array or group
device (CN12), and the level takes the array or group device from
`SP_LEVEL_NO_REDUND` and the legs from `SP_LEVEL_NO_SIDE` (CN19) — and the
source connection stays, because both scopes' in-use test (`srcNqnsInUse`)
reads "in use" off every stored cntlr's `clone_list` (plus the live dm-clone
tables), and a suppressed clone is still in that list.

* The ns-devs above the destination td go first. A wanted ns-dev whose
  live table still maps the dm-clone is parked on the td's `CnErrorName`
  by CN9's pre-step 2 — it has to be, or the removal below fails EBUSY —
  and the build phase of the same pass then puts it on whatever CN16 now
  wants: the raid0 while this cntlr still serves it (rule 6), the
  `CnErrorName` otherwise (a standby; a still-listed but level-suppressed
  clone at or above `SP_LEVEL_NO_CLONE`, rule 4; or at or above
  `SP_LEVEL_NO_THINPOOL`, rule 3). An ns-dev that is itself unwanted is
  parked by P0 and removed at L2. On a pass whose sweep an unanswered
  listing stopped (CN21) neither pre-step 2 nor L3 runs, so the dm-clone
  stays loaded, and one whose hydration is on and not finished goes on
  copying into the raid0 whether or not anything has it open: its copy
  of a region not yet hydrated would overwrite a write a host made to
  that region of the raid0 directly. A pass whose listings answer can
  leave it loaded too: L3's remove fails or is killed — behind an ns-dev
  whose park failed its load, say, which stays suspended over the
  dm-clone (CN16) — or the descent stops above L3. So while a dm-clone
  the plan does not want may still be live — L3 did not run, or did not
  verify it gone; on a pass an unanswered listing stopped, the dm listing
  names it — the build puts no ns-dev onto the raid0 of a td that
  dm-clone may write into, unless the ns-dev is on that raid0 already. A
  lingering dm-clone writes into the td whose raid0 its live table names
  as the destination device: the pass reads that table, resolves the
  device's major:minor to a name through its dm listing and holds only
  that td's namespaces. When the dm listing did not answer, or a
  lingering dm-clone's table read fails while the device is still there,
  is not one dm-clone target or names a device the listing does not hold,
  nothing is known of what it writes, and every namespace of the cntlr is
  held. One held over the dm-clone stays there and serves on through it,
  and, where its subsystem is safe (CN33), its namespace takes the desired
  group: pre-step 2 may have moved it to inaccessible before a park whose
  load failed, and its hosts should not wait while it serves. One parked
  stays parked and, where its subsystem is safe, goes inaccessible, as
  every namespace does whose ns-dev is on the dm-error while its rules want
  a serving device (CN16): its hosts should queue rather than take IO
  errors. One the pass cannot tell from the park, because the number of its
  td's `CnErrorName` device cannot be read, counts as parked: where its
  subsystem is safe it goes inaccessible, a wait rather than an IO error,
  and its namespace row reads `ERROR` (CN28). Under a subsystem that is not
  safe each namespace stays where the move after its list step left it,
  inaccessible or, where that move failed, in the group it had, and its row
  wants the inaccessible group (CN28, CN33). A new one is created parked.
  None of them is put on the raid0 on that pass, and none parked is moved
  to optimized; each reports its ns-dev row `ERROR` in the probe's words
  ("table is not the desired namespace backing", or "namespace <nqn>/<idx>
  not moved to inaccessible" where its unsafe subsystem's move failed,
  CN33), which the converge's own reply and a read both name (CN30), so the
  worker's re-send brings the pass that takes the order below; a hold that
  an unanswered `dmsetup ls` alone caused is named the same way, and the
  re-send's converge, whose listing answers, reloads the ns-dev.
  The first pass whose L3 removes the dm-clone takes the order above — the
  park of one still over the dm-clone, L3, then the reload. Reason: a
  lingering dm-clone writes into one td, and holding every namespace of
  the cntlr for it would park every other volume of the pool for nothing.
* L3 removes the dm-clone, before its source connection dies — dm-clone
  flushes through the source on removal and blocks without it — and
  before its clone meta group goes, since the dm-clone's removal writes
  its last metadata through the group.
* L5 disconnects the source subsystem — the one a clone that has left
  `clone_list` loses beside its clone meta group when its NQN is a
  transfer NQN of this cluster (CN21); by NQN is safe here, as every path
  of it is going. A source under any other NQN is the node-level pass's,
  which judges it by its controllers' host NQN (CN21). The disconnect runs off the pass (CN10), so
  the connection is that pass's leftover until a later pass finds it
  gone, and a clone created on the same source meanwhile waits for it
  rather than adopt it (step 1). The set of unowned sources is computed
  at L5 rather than when the chain was built, because until L3 has
  actually removed it the dm-clone still maps its own source and would
  keep it claimed.
* L9 and L10 take the clone meta group's array or group device and then
  its legs, as for a slice's group: once the clone has left `clone_list`,
  nothing wants them (CN9's wanted set).

The clone's chunk files are not part of that chain. They are
swept separately, at the end of the cntlr-level sweep (CN21), against
the stored `clone_list` (`dnagent.md` SH7) — a clone that left the list loses them,
one the role or the level merely suppresses keeps them applied-by-file
(CN19, CN22 — deleting them on every standby converge would make the
worker re-push them forever, and a promoted standby's step 4 would have
no chunk to apply). Keying that deletion off the dm-clone's removal
instead would leak every deleted clone's chunks on a standby, which
builds no dm-clone at all. A clone whose destination td or clone meta
group is provisioning-deferred (CN9) is not built: no dm-clone and no
source connect, and below `SP_LEVEL_NO_CLONE` its two rows report
`RES_STATUS_PROVISIONING` and the namespaces of its destination td are
deferred with it (CN16 rule 0) until the provisioned flip of the group's
last zeroing side arrives as a new revision; at that level and above its
rows report the level (CN9, CN19). Reason: the group's sides zero only
their data-group length (`architecture.md`, Side provisioning protocol),
so the wait is short, and a host that queues on an inaccessible path
through it loses nothing.

CN19. `sp_level` gating (`architecture.md`, SpLevel; numeric comparisons
— the enum values are ordered). Levels are desired state, and they act on
the converge through the wanted set alone (CN9): raising a level shrinks
it, so the sweep phase takes the layers down; lowering it grows the set
again and the build phase rebuilds them. There is no level-specific
teardown code anywhere. Bitmap chunks stay applied-by-file throughout
(`dnagent.md` SH21). A resource suppressed by the level is reported
`RES_STATUS_MISSING` with the reason `RES_REASON_SP_LEVEL`, on the
converge and the read alike, which the worker's settle reads
(`dnv-worker.md` HL2), and the details "sp_level", which are for people
(CN29). A resource deferred by CN9's provisioning gate is a different
thing — `RES_STATUS_PROVISIONING` with the details "provisioning", at
every level — and where both apply, the level wins (CN9). The additional
cn behavior per level, each holding at that level and above:

* `SP_LEVEL_READONLY`: every user-facing ns-dev on the primary carries the
  dm-flakey error-writes table over its normal backing (CN16 rule 7) —
  reads served, writes error (`architecture.md`, [D11]); the exemption of
  an effectively suspended namespace and what the level leaves running
  are `architecture.md`, SpLevel. Transfers and health probes are
  unaffected.
* `SP_LEVEL_NO_CLONE`: no clone stacks: the dm-clone is removed, but a
  clone-source connection made at a lower level stays connected, and is not
  even reported as a leftover — the sweep's in-use test is level-blind
  (CN21: a source is in use while any stored cntlr's `clone_list` names it,
  which `sp_level` does not shorten, or a live dm-clone table maps it), so
  it is disconnected only once the clone leaves `clone_list` or the cntlr's
  stored state goes — a transfer NQN of this cluster by the L5 of any
  cntlr's converge on this CN or by the node-level pass, whether or not
  this cntlr's stored state remains; one in no dnv namespace or a transfer
  of another cluster by the node-level pass alone, through its controllers
  of this cn's host NQN (CN21); the ns-devs of clone-target tds go on
  `CnErrorName` (CN16 rule 4), so an `auto_resume` clone's destination
  namespace stays exported and optimized and its host takes IO errors
  instead of queueing (CN16). A clone's clone meta group is a group, so its
  array or group device stays under the group gate until
  `SP_LEVEL_NO_REDUND`, and its legs under the leg gate: the metadata it
  holds is there when the level is lowered, and the dm-clone the build
  creates over it goes on from where the copy was (CN18 step 3). Lowering
  the level leaves a destination namespace optimized over the dm-error
  until the pass that builds the dm-clone moves its ns-dev onto it, where
  its subsystem is safe (CN33); one whose build does not finish in that
  pass goes inaccessible at the end of it (CN16). One whose clone's clone meta group still provisions is
  deferred instead (CN9, CN16 rule 0): the first pass after the level is
  lowered builds no dm-clone and moves the namespace to inaccessible at its
  start (CN9's pre-step 1), and it waits there until a dm-clone built after
  the sides' provisioned flip serves (CN16 rule 5).
* `SP_LEVEL_NO_THINPOOL`: no thin pools, thin volumes, raid0s or pool
  concats; every ns-dev and every primary transfer device on
  `CnErrorName` or an error table; namespaces stay exported with CN16's
  ANA (a host sees IO errors, not a vanished device).
* `SP_LEVEL_NO_REDUND`: no group devices (md arrays stopped, `CnGrpName`
  linears removed), a clone meta group's included; legs stay connected,
  wrapped and probed.
* `SP_LEVEL_NO_MIGRATION`: nothing — the level has no CN-side behavior
  (the migration dm-clone is a DN object; the CN's leg multipath needs no
  gating).
* `SP_LEVEL_NO_SIDE`: no leg connections or wrappers (their sides are no
  longer exported) and no health probes; host-facing and transfer
  subsystems remain, error-backed.
* `SP_LEVEL_DISABLE`: the wanted set is empty, which is the whole of this
  level: the CN21 sweep removes every cntlr-scoped object of the sp, and
  only the base state of `architecture.md`, Controller node, common,
  remains (the port, which is node-wide). The cntlr file and chunk files
  stay — desired state persists. One thing an empty wanted set cannot express is done
  explicitly beside it, because it is no object on the node: every
  `ResInfo` history of the cntlr is dropped.

CN20. Reply `agent_reply`, `revision`, `cntlr_info`, `bm_info_list`, and
the `obs_stamp` and `save_time` of `dnagent.md` SH28.

**`agent_reply` is the sweep's verdict.** It is `ReplyCodeLeftover` when
this cntlr's sweep was not clean — the node still holds an object of this
sp that the desired state does not want, or one of the enumerations did
not answer — and when a row of the build is not as wanted (CN30), and zero
otherwise. The details list the leftovers by kind
and name, a bounded number of them with a tail saying how many more,
plus an "enumeration failed" entry naming each unanswered enumeration,
and one naming each row of the build that is not as wanted, with its
cause (CN30), at most `maxLeftoverNames` of them, each error cut to `AgentTextMax`, and
a "[+k more failures]" tail for the rest (`architecture.md`, Teardown by
sweep); the full list goes to the agent log from every pass and every read whose
verdict is not clean, in the leftover record of `log.md`, Leftovers, so
a lingering leftover is visible on every pass and every read that still
finds it, not only once. The code means accepted with residue, not a rejection
(`architecture.md`, Teardown by sweep), and `revision` is the request's
own. No pass remembers it: every converge and every read recomputes it
by enumerating the node, and a `Check*` carries the code of the cntlr's
latest observation (CN30). A `SyncupCntlr` the conf gate refused
has no verdict at all (CN8): nothing was converged and nothing
enumerated, so its reply carries `ReplyCodeInvalidConf` and the sweep
never ran; a stored conf refused at startup or by a read stores code zero
(CN23). A `SyncupCntlr` whose save failed has no verdict either (CN8):
nothing was converged and nothing enumerated, so its reply carries
`ReplyCodeSaveFailed` and neither `cntlr_info` nor `bm_info_list`
(`dnagent.md` SH5).

`bm_info_list` is one `BitmapInfo` per `clone_list` entry of the
(now-stored) request, its `res_id` the clone id and its `chunk_id_list`
derived from the chunk files present, save those CN2's reload
left unloaded and those a push left out of the applied set when its save
failed only at the directory sync (`dnagent.md` SH21; CN22): one
`BmChunkId` of `src_slice_idx` and `bm_idx` per chunk in that clone's
applied set, ascending by the pair.
`bm_idx_list` is left unset — that field is the migration applied set
(`SyncupSideReply.bm_info`), and a flat index cannot name a
pair-addressed chunk. A clone with no chunks reports a `BitmapInfo` with
an empty `chunk_id_list`, which is what tells the worker (`dnv-worker.md` BM2) to push everything
etcd holds.

### The sweep

CN21. Two scopes, one chain. The principle — removal is actual minus
desired, verified by probe, with nothing about a past failure remembered
— is `architecture.md`, Teardown by sweep, and is not restated here. The
cn agent runs it at two scopes:

* **node-level**, in `SyncupCn` (CN7) and the startup reconcile (CN2),
  under the node write lock: every sp that appears on the node and is
  not in the stored `cntlr_pointer_list` — wanted set empty — plus the
  cross-sp objects of the attribution rules below. The write lock is
  what makes judging an unowned object safe: no cntlr converge, no read
  and no push runs beside the pass. A disconnect the pass sets
  going can complete after the lock is released (CN10), so it is CN10's
  registry, read by the CN10 and CN18 connect steps, that keeps a
  converge from adopting that connection meanwhile.
* **cntlr-level**, in `convergeCntlr` as CN9's sweep phase, under that
  converge's CN1 locks — node read plus that cntlr's object lock on the
  `SyncupCntlr` path, the node
  write lock on the startup one, which is only stronger: this cntlr's sp
  minus the CN9 wanted set. It removes only objects attributed to its own
  sp, so two cntlrs of one CN sweep concurrently without meeting. The one
  exception is L5's clone-source connections of our cluster's transfers,
  which belong to no sp at all and which both scopes disconnect — safe
  because "in use" is read
  from every stored cntlr's request (and from the live tables), and a
  cntlr's request is stored before its converge issues any
  `nvme connect`, so a source another cntlr is about to use is already
  claimed; and a converge that finds a source whose disconnect is still
  in flight neither adopts nor reconnects it until that disconnect has
  returned (CN10). One window stays open. Another cntlr's request can be
  stored after this pass has read the stored requests, and that cntlr's
  CN18 step 1 can run before this pass has set the disconnect going. That
  converge finds the source still connected and adopts it, and the
  disconnect then deletes the source under the new dm-clone (Known
  limits).

An sp that is in the pointer list gets no chain of its own at node
level, even with no cntlr file: CN8 introduces the pointer before the
`SyncupCntlr`, and after a lost `--local-store` the resources exist and
must be re-adopted probe-first by that syncup rather than swept. That is
a statement about the sp-scoped chains only. The node-level scope's other
steps — the unowned subsystems and source connections — do reach an sp
that is in it: they are keyed on the stored cntlr requests, not on the
pointer list.

**Enumeration.** `dmsetup ls` (name to major:minor, which is also how a
live table's device argument is resolved back to a name); the sysfs md
enumeration of CN12 (`ListArrays`, strict: one array that did not answer
fails it — never `Md.Walk`'s unanswered rule); the sysfs walk of CN10
for nvme host connections — at cntlr level the converge's own, taken
right before its sweep and shared with its build, at node level one of
its own — whose list fails on any entry whose "subsysnqn" read did not
answer (`SubsysWalk.Briefs`; `dnagent.md` SH20), and which the pass keeps:
each of its checks that a removed connection is gone reads that
connection's entry again (below), so a pass lists the host's subsystems
once; and the listing of the nvmet subsystems tree, in the agent's own
process, where only a tree that is not there is empty and a listing that
failed otherwise did not answer (`dnagent.md` SH15, SH18) — linked to the
port or not, a partially removed subsystem is unlinked but present. A cntlr's
read takes its verdict's dm, md and nvme listings from its reading
instead (CN30). An enumerator that did
not answer leaves its part of the snapshot empty and is reported as
"enumeration failed", and an
enumeration that did not answer licenses no removal (`architecture.md`,
Teardown by sweep): with any one of the four unanswered the sweep
removes nothing from the node at either scope — no chain runs, neither do
CN9's pre-steps 2 and 3, and what the chain would have removed is only
reported. The md enumeration is the sharpest case: unanswered, it would
leave L9 no array to stop and let L10 disconnect unwanted legs from under
a live one. A cntlr-level converge whose sweep is stopped this way still
runs three things that read no snapshot, besides CN19's two explicit
steps at `SP_LEVEL_DISABLE`. One is CN9's pre-step 1, the ANA move: it
decides from the plan alone and removes nothing, and the build phase
that follows parks whether or not the sweep ran — it reloads an ns-dev
whose CN16 backing is the td's `CnErrorName` onto it, and CN17's converge
demotes a transfer device this cntlr does not serve — so without the move
a demoted or suspended namespace would be served from an error table
while its path still reads optimized. The second is the pair of
local-state sweeps ("Not on the node" below): they decide from the
request alone, so an unanswered listing is no reason for them to wait.
The third, ahead of the sweep, is the trim of the CN11 probers (below),
which decides from the plan alone and removes nothing from the node. The
build phase of such a converge in turn holds back the one thing that is
safe only after a step the stopped sweep skipped: while a dm-clone the
plan does not want may still be live it puts no ns-dev onto the raid0 of
a td that dm-clone may write into — the one its table names, or every td
of the cntlr when the dm listing is what did not answer or that
destination cannot be read (CN18) — unless the ns-dev is on it already;
that waits for L3 to remove the dm-clone, as it does after a chain whose
L3 did not run or did not verify one gone. A namespace
that has left `ns_list` it never touches, stopped sweep or not: that is
L1's alone (below), after P0 (CN16). The snapshot is thrown away at the
end of the pass: it decides only what to attempt, and every removal
re-probes its own object.

**Attribution** follows `architecture.md`, Teardown by sweep — by name, and
by what a nameless object is built out of — with these cn rules. A dm device
is ours by its parsed name (`architecture.md`, dm device names): the cn role
letter (`DmRoleCn`), our cluster, our cn; its sp is the first id. An md
array carries no sp in its name and is ours only when every member is a leg
wrapper (`CnLegName`) of ours naming one sp — an array with a foreign,
unparsable or differently-owned member is silently skipped and never
stopped, which is what leaves a co-hosted dn agent's udev-assembled array
alone. A side-export host connection is ours by the cn id inside the NQN,
which is how it is told from one another CN of this cluster holds. A host
connection whose NQN is a transfer NQN of our cluster (`XferNqn`), the one
kind of NQN that says a clone of this cluster dials it, is a clone source of
ours at both scopes. Such a connection belongs to no sp — its NQN names the
source sp, not the cntlr that dials it — so the only test there is is "does
somebody here still want it": it is in use iff some cntlr this process holds
names it as a clone's `src_nqn` or a live dm-clone table maps its namespace
device, and unowned otherwise. A clone source under any other NQN — another
pool's subsystem, whose NQN its user chose, or a transfer of another cluster
— names no owner in its NQN, so the node-level scope alone judges it, by the
mark the kernel keeps of who opened a controller: the controller's "hostnqn"
(`dnagent.md` SH20). It judges so a connection whose NQN is in no dnv
namespace, or is a transfer of another cluster: any other NQN in the dnv
namespace is no clone source the cn opens, as CN8's gate refuses a clone
whose `src_nqn` is one (`IsCloneSrcNqn`) — a leg is its sp's chain's, a
migration source a co-hosted dn agent connects is that agent's — and one
that decodes to nothing is left alone, as a newer build's may be after a
rollback (`architecture.md`, dm-device kinds). A source of that kind a build
without the gate's rule connected stays (Known limits). Such a connection,
one of whose controllers reads this cn's host NQN (`CnHostNqn`), is a clone
source of ours, since the cn opens nothing else with that NQN but its legs;
it is unowned by the same test of use, the live dm-clones' half reading its
namespace device too. Its disconnect takes only the controllers that read
this cn's host NQN, one by one by device, never the NQN: the host keeps one
subsystem per NQN, so a host stack on the same machine can hold a controller
of it under a host NQN of its own, which a disconnect by NQN would cut
(CN10's registry holds it under the NQN all the same). The disconnect runs
later, off the pass, and the kernel gives a freed controller's number to the
next controller connected, so right before each controller's disconnect it
reads that controller again, as the cut of a migrating leg's path does
(CN10): still listed under the source's entry, whose "subsysnqn" still reads
the source, and its "hostnqn" this cn's; one that fails that read is passed
over. A connection a held request names costs no read; every other
connection it judges costs a listing of its entry and a "hostnqn" read per
controller up to the first that reads ours, in every node pass, the node's
reads included (Known limits); a cntlr's pass reads none, as it would in
every cntlr read, every round. A "hostnqn" read that did not answer leaves
the connection alone for the pass, named as a failed enumeration. A
subsystem in the nvmet tree whose NQN is dnv-format says whose it is
outright: a transfer subsystem of our cluster is the transfer export of the
sp its NQN names. An NQN that carries the dnv prefix but decodes to nothing
is judged by a claim alone: one a held request's `nqn_to_subsystem` names is
that cntlr's sp's, so L1 removes its namespaces that left the request, and
an unclaimed one is left alone (`architecture.md`, dm-device kinds) rather
than falling through to the rule below — it may be a newer build's subsystem
over a wanted ns-dev after a rollback. Only a name that decodes as neither —
no dnv prefix at all — reaches that rule. A host-facing nvmet subsystem
carries a user-chosen NQN and therefore carries no ids at all, so it is
attributed in three steps, the requests first for the reason
`architecture.md`, Teardown by sweep, gives. First, an NQN that the stored
requests of two cntlrs or more name is no pool's (CN16, A shared NQN): no
chain takes the subsystem, its hosts or its links, and a chain takes a
namespace under it only when its device is an ns-dev of the chain's own
pool that the chain removes (`sharedOwnNs`), as it does under a
host-facing subsystem another pool of the node holds. Second, a cntlr this process holds whose
`nqn_to_subsystem` still names it settles it, under that cntlr's sp, with
nothing read from configfs: a cntlr's request is in memory (`putCntlr`)
before its converge builds anything, so no subsystem a converge of this
process builds can exist whose claim is not already visible here. The
guarantee is about this process's state, not about the files: the claim of a
cntlr whose file CN2 skipped is in that file alone (CN2). Third, for a
subsystem no held request claims, its namespaces, in the listing's order:
the first with a "device_path" decides for the whole subsystem (the kernel
reads one never written as "(null)", which names nothing, as an empty one
does) — an ns-dev of ours (`CnNsDevName`) makes it that sp's; any other
device, another cn's or another cluster's ns-dev or a device that is no
ns-dev at all, makes the subsystem foreign and untouchable, since dnv
exports a host namespace only over an ns-dev. A subsystem with no namespace
device is no pool's at cntlr level, and nothing more of it is read there. At
node level its allowed hosts and its port links — a listing of the ports
directory and one of each port's links, built at most once a pass — are
listed next, in the agent's own process (`dnagent.md` SH18); a listing looks
up no attribute file. With a host or a port link its "attr_model" alone
decides, with no age: dnv's model name (`common.NvmeModel`), which the
gateway stamps on every subsystem record and the converge writes right after
it closes the subsystem and, when the new cntlid range lies above the live
one, raises its cntlid max, before any namespace or link, makes it unowned —
what a deletion leaves once its namespaces have gone, or a teardown cut off
before its unlinks — and any other model foreign. A build of this agent in
flight never reaches that read: a cntlr's request is stored before its
converge builds anything, so its subsystems are claimed (above). With
neither link its configfs directory's age decides, read in process too, and
no attribute file of it is read: younger than `CnSubsysOrphanGrace` it is
left alone, as another program's build between its `mkdir` and its first
namespace may be; older, it exports nothing and is unowned whatever its
model — what a converge cut off between its `mkdir` and its model write
leaves. A model, age, hosts or port read that did not answer makes it not
ours for the pass, named as a failed enumeration. Reasons: on a kernel that
stamps a subsystem directory on every lookup of one of its attribute files
(`dnagent.md` DN6), a model read in each cntlr read would keep a directory
young for good, and the model read of the node's read, which runs every
round, would make a linked one young again for the `SyncupCn` that read
brings, so the age can judge only a subsystem whose model is never read; no
memory decides a removal (`architecture.md`, Teardown by sweep); the dn's
export age rule works so (`dnagent.md` DN6); and an empty subsystem with no
link exports nothing. The price is an operator's own empty subsystem on a
controller node (Known limits). Unowned subsystems only the node-level scope
removes. Reason: the node-level sweep is the only remover of a host-facing
subsystem a teardown or a cut-off build left behind with no namespace that
names it, while an operator's own export on the same kernel must never be
touched. Calling anything unowned assumes at most one cn agent per kernel
(`cmd/dnv-agent cn`); a co-hosted dn agent is fine, because its NQNs are all
dnv-format dn kinds, which never reach that arm.

**P0, before every layer, the park step.** First every unwanted namespace
moves to `AnaGrpIdInaccessible` — one dropped under a subsystem that stays,
and every namespace of an unwanted subsystem (one that left the request, or
every one at `SP_LEVEL_DISABLE`), listed for it — so nvmet refuses new host
IO to it, the order a planned park has too (CN16). Then every suspended dm
device of ours that the live dm tables below an unwanted ns-dev or transfer
device of the chain lead to is resumed, on whatever table is live, children
before their parent; the walk ends at an md array, whose members it does not
read (Known limits). Then each unwanted ns-dev and each unwanted transfer
device is parked. A park has no plan — nothing wanted names the device, and
its td may be leaving in the same pass — so it is derived from the device's
own live table. For an ns-dev only one backing names a td: a raid0
(`CnRaid0Name`), whose ids are also its td's dm-error's (`CnErrorName`), so
there the target is CN16's own when the ns-dev is a dm-linear over that
raid0 and the td's dm-error reads present. Anywhere else — a table this
build never wrote, the dm-flakey of a read-only ns-dev, an ns-dev over a
dm-clone, a raid0 whose td's dm-error is missing or does not read, a
transfer device, whose shape off service is an error table of its size
(CN17) — the device is reloaded onto an error table of its own size, which
is the same thing one indirection shorter; a load onto the td's dm-error
that fails is followed at once by the plain error table, since an error
target names no device that can have gone since the read. A device already
parked is left alone but resumed if it is suspended. Each step matters: L1's
disable of an nvmet namespace waits, unkillable, for every request in flight
on it, and a suspended dm device under it never completes one, so the pass
would hold its CN1 locks in the kernel for as long as the device stays so;
the reload's own flushing suspend is what completes the in-flight host IO
instead of replaying it at resume onto a stack that is about to go; and a
suspended device below holds the IO that suspend waits for. Nothing on a
controller node stays suspended across passes on purpose (`architecture.md`,
Namespace suspend semantics), so a suspended device of ours below — a raid0,
a thin volume — was left so by a reload or a quiesce that failed or was cut
off, and a bare resume releases its IO where it was going, as the dn's P0
does (`dnagent.md` DN6). One `dmsetup info` listing of the node comes first,
and when it answered whole and reads no device of ours suspended but the
ones being parked, no table below is read: the common case costs one command
whatever the stacks' depth. **A device the park cannot prove out of
suspension stops the chain before L1**, as a layer that left something
behind does: proved out means absent, never suspended, or its reload or
resume went through; a `dmsetup info` that did not answer proves nothing,
nor does a suspended device whose table did not read, as a bare resume would
replay its IO onto the stack being retired (CN16). The layers below report
their objects untouched, so the reply names the device, and the converge the
worker's re-send brings (`dnv-worker.md` RW4) parks it again. A failed ANA
move, or a failed read or resume below, stops nothing: the park's own result
is what the chain stops on.

**Layers, strictly top-down.** Within one sp's chain:

L1. nvmet. Each unwanted namespace under a surviving subsystem attributed
to the sp (above) — one whose index the request no longer names, and one
whose index it names but whose "device_path" is an ns-dev of the sp that
L2 removes, as a namespace deleted and made again at its index, which the
build then makes again over its new ns-dev (CN16, A subsystem made again) —
which P0 has moved `AnaGrpIdInaccessible` (a host still
holding a path is told to stop using it rather than losing it under IO), is
removed — by this layer alone: the build phase's `ensureSubsystem` converges
the wanted namespaces and removes none, so a pass whose enumeration did
not answer removes none either, but for the list step's removal of a whole
kernel subsystem it cannot make the cntlr's (`removeOldSubsys`; CN16, A
shared NQN and A subsystem made again), which reads its own listing; then
the unwanted subsystems whole (port
link, namespace disable, namespace rmdir, allowed-hosts unlink, subsystem
rmdir). First because nvmet must release the dm devices below before
anything can remove them.

L2. ns-devs and transfer finals: what L1 just released.

L3. dm-clones, before their source connections: dm-clone flushes through
the source on removal (CN18).

There is no layer L4: the id is retired and never reused.

L5. clone-source connections of our cluster's transfers (attribution,
above) that nothing maps any more. The set is
evaluated here, not when the chain was built: a snapshot taken before L3
still shows the dm-clone this pass is removing mapping its own source,
and deciding early would never disconnect it. Their disconnects run off
the pass (CN10), so a pass that sets one going leaves it behind and, by
the stop rule below, the layers under L5 wait for the pass that finds it
gone.

L6. per-td raid0s and dm-errors.

L7. each thin volume removed and then, only if its pool is one the
desired state still wants, the pool-side delete of its id under CN14's
rule, the volume discarded before its removal under that same condition,
best effort and within CN14's bounds; a delete that fails has that pool's
ids swept later in the same pass (CN14). Where the pool is wanted and the
pass's request does not count as delivered (CN8), the volume is neither
discarded nor removed and its id stays, the volume named as a leftover
(CN14).

L8. thin pools, then the concats under them. An arming of CN14's
activation sweep ends with its pool's life, but the layer drops its
pools' armings together, and only once every pool removal of the layer
is verified; while any is unverified the layer keeps them all, and each
unverified pool is reported as a leftover. An unverified pool may have
survived, and the next converge that wants it again finds the device
present and arms nothing (`ensurePool` arms only a pool it creates), so
dropping the arming there would lose its activation sweep for good:
every id deleted meanwhile could keep its data blocks for the life of the
pool. Keeping an arming too long costs one idempotent sweep; dropping one
too early cannot be repaired.

L9. md arrays (`mdadm --stop` on the node sysfs named, CN12) and
`CnGrpName` linears, a clone meta group's included, which L3 has freed of
the dm-clone over it.

L10. legs — a leg a finish retired among them, which is no leg of any
cntlr's request (CN9) — in the one order that is deliberately not
top-down: set the legs' disconnects going (whole-NQN is fine here: every
path of an unwanted leg is going; off the pass, through the CN10
disconnect registry), then remove the leg wrappers without waiting for
them. Their probers are cancelled already, by the converge's trim (below)
or by CN7's drop step, but a wedged prober still holds an open fd on the wrapper, so
its removal fails EBUSY until the disconnect has errored the queued IO
and the prober's fd has closed (CN11); setting the disconnects going
first only gives a quick one the chance to release such a wrapper within
the pass — otherwise it goes on a later pass. A wrapper is removed even
when its own connection is still there: they are two different objects,
and the connection is a leftover of this pass that a later pass's probe
finds gone.

No delete message and no discard are ever sent for a thin volume whose
pool is itself going (CN14: this is deactivation, the metadata on the legs
is the next CN's to find, and a created td's volumes are re-attached there
without any message), and nothing in any layer runs mdadm --detail (CN12).

**"Gone" is probed, never inferred from an exit status**
(`architecture.md`, Teardown by sweep): `dmsetup info` for a dm device,
"array_state" for an array, a configfs read for a namespace or subsystem,
the connection's entry of the pass's walk, its "subsysnqn" read again, for
a connection — where "gone" is the absence of any controller (for a clone
source judged by its host NQN, of any controller that reads this cn's host
NQN), not of the subsystem directory; an entry whose "subsysnqn" now reads
another NQN is another subsystem, as the kernel gives a freed entry's
number to the next new one; and a controller the
subsystem still lists after its device was deleted is no controller
(CN10): read as present, either would hold the descent below its layer
and set a disconnect going on every pass; a probe that itself did not
answer counts as not removed.

**The stop rule** is `architecture.md`, Teardown by sweep: every removal
of a layer is attempted, and the chain does not descend below a layer
that left anything behind; the layers underneath report their objects as
leftovers without being touched.

The same rule applies inside a layer that has an order of its own. L8
names the concats as leftovers without attempting them when any pool of
the layer would not go: they are present and unwanted whether or not a
pool still maps them, and a leftover nothing names is a leftover
nothing re-drives. L5 is the one layer whose set is computed when it is
reached rather than when the chain was built, so a stopped descent still
gets a truthful answer there too: a source still mapped by a clone that
would not go reads as in use and is not named, while the source of a
clone that did go is.

**Not on the node.** Two pieces of the cntlr's local state follow the
same rule and are swept at the end of the cntlr-level sweep of every
converge — one that an unanswered listing stopped included — ahead of the
build phase: the chunk files of every clone no longer in
`clone_list` (`dnagent.md` SH7 — a sweep of the store against the request, not a side
effect of removing the clone's dm-clone, because a standby builds no
dm-clone at all and keying the deletion off one would leave a deleted
clone's chunks on disk for ever), and the `ResInfo` histories, pruned to
the keys this plan's objects can use (`dnagent.md` SH14) so a later rebuild of the
same id reports a fresh epoch rather than the dead object's. A clone the
role or the level merely suppresses keeps its chunks (CN19, CN22). The
cntlr's in-memory index of its chunk files lets a clone's entry go only
once the `rm` of its files succeeded: one that failed or did not answer
keeps them indexed, and the converge that tried names each as a leftover
of the record kind (`LeftoverKindRecord`), as does the read-only verdict
(CN30) until a pass removes them. Dropping the entry first would leave
the files on disk with nothing short of a restart ever listing them
again, and no reply naming them.

The leg probers and the path watchers (CN10) are not swept — they are
goroutines, not objects on the node. A cntlr that is dropped loses all of
them in CN7's drop step; every converge keeps the path
watchers in step with its plan before its sweep (CN10); and
every converge trims the probers to the legs the plan still
probes (CN11) before its sweep, whether or not the sweep's chain runs or
reaches L10: the trim decides from the plan alone and removes nothing
from the node. Left to L10, it would wait on every layer above, and a
descent stopped at an array that would not stop, or a sweep stopped by
an unanswered listing, would leave a demoted primary's probers probing
through the standby's legs, and a departed leg's through its wrapper,
until some pass got that far. Coming before the sweep, it still precedes
L10's disconnect, which is what releases a prober still wedged on a leg the
sweep removes.

### `PushCloneBitmap`

CN22. Gate: this process must hold a request for the cntlr (CN23) whose
`clone_list` contains `clone_id`, and the chunk's two indexes must each
be in range —
`src_slice_idx` below that clone's `src_slice_cnt` and `bm_idx` below
`MaxCloneBmCnt` — bounded independently, in one `ReplyCodeUnknownObject`
naming both indexes and both limits. Neither bound may stand in for the
other: `src_slice_cnt` is the clone's own source geometry,
`MaxCloneBmCnt` the cap on the chunks of one slice's bitmap, and an
in-range `bm_idx` says nothing about `src_slice_idx` or the reverse.
Those three refusals are the whole gate: the request carries no
`revision` field and this handler compares none. A chunk is
position-addressed data at a `(clone_id, src_slice_idx, bm_idx)` whose
ids are never reused, and a push never advances the stored revision, so
a chunk the worker planned against a report the cntlr has since
replaced is still exactly the right bytes at exactly the right offset
— a revision gate here would only throw away work that is about to be
redone (`architecture.md`, Bitmap push protocol; `dnv-worker.md` BM3).
Then `dnagent.md` SH21 with the clone twists of that protocol: persist the chunk at
the `LocalCloneBmPath` of the cluster, cn, sp, clone and the pair —
overwriting when the payload differs, because clone chunks may grow in
place (`architecture.md`, [D8]); a byte-identical payload is already
persisted and counted as applied, and is skipped outright, though its
apply may not have run — one skipped because the dm-clone's `dmsetup info`
did not answer, or whose discard failed, waits for the next event that
applies the whole set (a create, resume or reload of the dm-clone or a
build that finds hydration off, CN18 step 4, or another chunk's push,
below), at the
cost of
copying only — then recompute
and apply. Clone chunks are self-positioned by the pair (`dnagent.md` SH22): the chunk
(s, b) holds the bytes of source slice s's bitmap from the offset b times
the chunk capacity `CloneBmChunkBytes` for its own length, at an offset
no other chunk's existence or length can move. They carry raid0
geometry, and `thinbm.go` folds the chunks present in place — never
through a reassembled per-slice bitmap, which a missing chunk would
shift every later chunk inside — into one device-order wire bitmap over
the dm-clone's regions: a region is skippable iff every source bit it
covers under the address mapping of `architecture.md`, raid0 bitmap math
(`src_slice_cnt`, `src_stripe_size`, `src_block_size`, the region size of
one block) reads as set, and a bit of a slice reads as set only when the
chunk holding it is present, the byte holding it is within that chunk's
length, and that bit is one. An absent chunk, the tail of a
present-but-short one (`architecture.md`, [D8]: `AppendCloneBitmap` may
still be growing it) and a slice holding no chunks at all therefore all
count as written — the safe direction, which can only cost an extra
copy. The folded bitmap feeds the shared `agent.SkipRanges` with no
region shift (clones have no meta region — that shift is the dn's) and
is discarded onto `CnCloneFinalName`, every range in one call of the
agent's own process (`osclient.md`, DiscardRanges: one open and one
BLKDISCARD per range, each waited for until the kernel answers), with the ns-devs
that map the dm-clone paused and its background copy stopped for the moment
(`architecture.md`, Bitmap push protocol, The apply pauses the writers). If
the dm-clone does not currently exist (standby, not built yet,
level-suppressed) or is suspended, the file still counts as applied; chunks
are re-applied whenever CN18 step 3 creates, resumes or reloads the
dm-clone (CN18 step 4). A failed persist is logged and still acked
code zero, with neither the fold nor the discard attempted. For a
pair the node does not hold yet that heals itself: the chunk stays out
of the applied set, so it stays out of the clone's `BitmapInfo`
`chunk_id_list` (CN20) and the worker's diff (`dnv-worker.md` BM2) pushes it again. That
diff is the whole recovery, and it is eventual rather than prompt: no
push outcome arms anything on the worker (`dnv-worker.md` BM6 — a failed push is logged
and ends its plan, and there is no flag to raise), and `bm_info_list`
rides no `CheckCntlr` reply, so the re-push waits for the next
`SyncupCntlr` the agent accepts, whatever makes the worker issue it
(`dnv-worker.md` RW4, BM2) — a revision change, a
round this cntlr rejects or answers with another revision, or a round
whose reply carries `ReplyCodeLeftover` (CN30). A failed persist of a
grown chunk (`architecture.md`, [D8], and Bitmap push protocol) is the
one case that does not heal that way: the pair is already in the
applied set with the shorter payload, so `chunk_id_list` keeps
advertising it, and the code-zero ack also refreshes the worker's memo (`dnv-worker.md` BM5)
— which keys on the clone id and the pair, so only that one chunk
is affected — and the node keeps the shorter version until
`AppendCloneBitmap` grows that chunk again or, when only the directory
sync failed and the longer file is in place, until an agent restart
loads it (`dnagent.md` SH21), the same bounded, correctness-neutral loss
`architecture.md`, [D8], already accepts. Reply
`agent_reply` only.

### `GetCnInfo` / `GetCntlrInfo`

CN23. Answer from the object's latest observation (`dnagent.md` SH28),
taking no lock of CN1, reading nothing of the node and starting no read:
reply `agent_reply`, `revision` and the info of that observation, and its
`obs_stamp`; an object held with no observation yet is answered with no
info and no observation time. An unknown CN or cntlr pointer — one this
process holds no request for, as when none was ever accepted, or when
the startup reload could not load or skipped its file (CN2) and none has
been accepted since — ⇒ `ReplyCodeUnknownObject` with a zero `revision` and a stamp
with no observation time. For a known object the `agent_reply` is the
observation's code (CN30), and a `CheckCn` or `CheckCntlr` round at the
same moment answers the same observation (CN24). While the agent starts,
every info read, of a known object or not, answers `ReplyCodeStarting`
with no observation instead (`dnagent.md` SH33).

**The one exception: an inspect call's counters.** A `GetCntlrInfo` with
`read_io_stats`, which only the gateway's `InspectCntlr` sends
(`gateway.md`), answers as above and, for a cntlr the agent holds once it
has started, then also reads, at the call, each leg wrapper's and each
ns-dev's block counters, the kernel's sysfs "stat" file under the device's
number (`Dm.BlockStat`), and each leg's probe times from its prober (CN11),
into the reply's `io_stats`, keyed as the rows are; a starting or
unknown-object answer carries none. It reads the devices the held request's
plan names, as far as its level keeps them: no provisioning leg, which has
no wrapper, and no deferred namespace's ns-dev. The read takes no lock of
CN1, starts no read and stores nothing in the observation; a stat file is
read with no IO and waits on no device, so a suspended device or a leg whose
paths are all dead answers at once. A device whose counters do not read
carries the read's text, cut to its last `IoStatErrorMax` bytes, in place of
its counters, never zeros. Reason: the counters and the times are for a
person who looks for a slow leg; read in every observation, they would cost
every cntlr two reads per leg and per namespace every round, and, moving all
the time, they would change every round's reply. So no check round, no
syncup reply and no other `GetCntlrInfo` caller carries them, and the worker
sees nothing new. The counters are raw running counts since the device
appeared, never rates: a person compares two reads.

What the observation holds was read by the object's background read,
which a round starts (`dnagent.md` SH29), or made by a converge, whose
observation carries the converge's own rows and code (`dnagent.md` SH28).
A cntlr's read takes the node's reading first (CN28), then builds the
rows and then the verdict from that one reading, so its rows and its code
tell of one look at the node. The reading is the read's own, taken under
its CN1 locks and shared with nothing, so every read reads the node
afresh. A read of a cntlr whose stored conf the gate refuses (CN8) takes
no reading, and the startup reconcile's converge of it (CN2) converges
nothing: each stores empty info and code zero,
since only a syncup's reply carries `ReplyCodeInvalidConf` (CN8), so a
round at the same revision brings no new syncup and the cntlr stays as the
node holds it, converged by no pass and read by nothing, shown by the
gate's Error record and its empty rows alone. A CN's
read
takes no reading: its probe runs first and its verdict second. A read
never creates, changes or removes an object of the node, though a
cntlr's read makes the kernel commit the metadata of each dm-clone it
reads whole; its other status reads, of thin pools and of every dm-clone
whose copy does not read whole, commit nothing (`dnagent.md` SH17).

### `GetCnStore`

CN32. Answer the desired state the agent holds, for the gateway's restore
check (`architecture.md`, Controller nodes, CheckControllerNodeRestore): for
each CN of the request's cluster it holds — the one `cn_id` names, or every
one for a zero `cn_id` — the held `SyncupCnRequest`'s `revision` and
`cntlr_pointer_list`, and, for each pointer whose cntlr it holds a request
of, a summary of that request: its pointer, `revision`, `cntlr.primary`,
`td_list`, the keys of `nqn_to_subsystem` in order, and the largest side id
and the count of the sides of its layout: every leg of the meta and data
groups of `id_to_slice`, of the meta group of each clone of `clone_list` and
the new legs of each repair of `name_to_repair`, and each retired leg those
groups list, by the side id the request's `retired_leg_id_to_side_id` gives
it. A retired leg with no side id there, as in a request from a worker that
sends no map, is counted and makes the summary say a side id is missing
(`retired_side_id_missing`), since the largest id can then miss its side;
the `ns_id` of each namespace of `nqn_to_subsystem` the request keeps
effectively suspended, in order (`parked_ns_id_list`), by the rule of CN16
that parks it (`nsEffectivelySuspended`); and the `ns_id` of each namespace
of `nqn_to_subsystem`, in order (`ns_id_list`), so that the restore check
compares the parks with the restored state's and finds a namespace deleted
since the backup.
The agent builds nothing from `retired_leg_id_to_side_id`: it keeps the map
with the request it holds, for this summary alone, so the map changes no
converge, gate, sweep or other reply of the agent. A pointer whose cntlr the
agent holds no request of, as when the startup reload skipped its file
(CN2), is in the pointer list only. It reads the requests the states hold,
the atomic pointers of Server type and lock mapping, under the server's leaf
mutex alone: it takes no lock of CN1, reads nothing of the node, starts no
read and changes nothing. While the agent starts it answers
`ReplyCodeStarting` and no CN (`dnagent.md` SH33), since the startup reload
is still filling the states; with no CN held that the request asks for —
none of the cluster, or not the one a non-zero `cn_id` names —
`ReplyCodeUnknownObject`. Reasons: after an etcd restore, what each node was
told before the restore is what the restore loses, no observation holds it,
and for a pool made after the backup only the controller nodes know it; a
summary rather than the whole requests, which at `MaxCntlrCntPerCn` cntlrs
do not fit one reply; and the gateway counts the restored layout over the
same places, so that a side made and a side removed since the backup each
show, and a side moved inside the set does not (`architecture.md`,
Controller nodes, CheckControllerNodeRestore, MAY_BREAK).

### `CheckCn` / `CheckCntlr`

CN24. Instantiate the `dnagent.md` SH24 to SH26 loop: one round answers
from the object's latest observation as the corresponding `Get*Info`
does (CN23), taking no lock of CN1 and reading nothing of the node, and
then starts the object's background read when `dnagent.md` SH29 allows
one; while the agent starts, every round answers `ReplyCodeStarting` with
no observation and starts no read (`dnagent.md` SH33). The read runs the probes of Probing and error capture — `probe.go`: a
cntlr's read takes the node's reading (CN28) under its CN1 locks and
builds its rows and its verdict from it (CN23); a CN's read takes none.
The round's `agent_reply` is the observation's code (CN30), which is what
drives the worker's re-sync on each round whose observation is not
too old and names a leftover — a converge's observation names only what its own removing
sweep names (CN30) — and, on a
`CheckCn` round that answers from a read, while a piece of the base
state that a `SyncupCn` would build reads absent or an ANA group that it
would rewrite reads in the wrong state (CN30). Like every `dnagent.md` SH24
round it runs under its request's `trace_id` (the stream's id when that is
empty), and so does the read it starts.

### `GetThinDeviceBm` / `GetLegBm`

CN25. Both serve a bitmap read (`architecture.md`, Bitmap reads) — the
gateway's `GetThinDeviceBitmap` and the worker's read of a migrating leg
(`dnv-worker.md` BM7) — from a dm-thin metadata snapshot and report failure
only through the gRPC status (`architecture.md`, Common agent rules — they
have no `AgentReply`): an unknown cntlr, a non-primary role, a missing
pool, or a failing command all end the RPC with an Internal status naming
the step, and an agent still starting ends it with Unavailable before any
lock (`dnagent.md` SH33). Under the CN1 locks (node read plus object — the
snapshot must not race a converge): the `reserve_metadata_snap` message to
the `CnPoolFinalName` (`dmsetup message`), then `thin_dump --metadata-snap`
on the `CnPoolMetaName`'s device path with `-o` naming the output file (the
thin-provisioning-tools reader), then the `release_metadata_snap` message
on every path after a reserve that succeeded or did not answer — on a
context the caller's cancellation does not reach (still under the soft
timeout), because a leaked reservation blocks the next reserve and pins the
pool's metadata blocks; on the caller's own context, a caller that went
away before the release, such as one whose client gave up in the middle of
the dump, would take the release with it and leave the reservation held
until some later reserve on that pool met it. A reserve that did not answer
— killed at the soft timeout, or its caller gone — may have run in the
kernel, so the release follows it too, on the same kind of context; a
reserve the kernel refused for any other cause holds nothing and gets no
release of its own. A reserve refused because a metadata snapshot is
already held — one an earlier reserve made and nothing released — is
retried once after a release; that refusal is read from the error's type,
EBUSY, or EEXIST for an output that words it "already exists", never from
its text (`dnagent.md`, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`).
An agent that dies between a reserve and its release leaves the snapshot
held in the pool's metadata. The next converge of the cntlr that reads the
pool's status releases it, and so does the next reserve on that pool, which
releases a held snapshot before it tries again (above). Until one of them
runs, every read of the cntlr names the pool, as CN13 says. The XML goes to
a file, never to stdout: the OS command record logs a command's stdout in
full (`log.md`, OS commands and file IO), and a dump is one element per
mapped run — large on a fragmented slice, once per slice per read — while
the record of reading the file back carries a truncated excerpt. The file
is named after the `CnPoolMetaName` in the private directory `thinDumpDir`.
Before the reserve, every dump creates that directory with a mode that
admits nobody else and checks with `stat` that it is the agent's own
user's, carries that mode and is a directory — `stat` reads the entry
itself, so a symlink answers as one — and anything else fails the dump
before the pool is touched. The agent writes the dump as root, and
`thin_dump` opens its output with a plain create-and-truncate: under a
fixed name in a world-writable directory, another local user could create
the file first, own it through the dump and rewrite it before it is read
back, and a forged dump forges the bitmaps `GetThinDeviceBm` and `GetLegBm`
answer, which mark regions of another pool's clone, or of a migration,
copied that never were, and forges CN14's header read (`readThinHeaders`),
which would let a new volume take a thin id that holds another volume's
data. Nobody else can create an entry in such a directory, and only root
can create, replace or rename an entry of its parent, the system's runtime
directory, which is root's. That parent is the runtime directory and not a
world-writable temp directory because nothing repairs an entry that fails
the check: `mkdir -p` leaves an existing directory's owner and mode as they
are. A local user who created the name first in a world-writable directory
would then fail every dump on the node until an operator removed it — the
bitmap reads, CN14's sweeps of a pool's thin ids and its header read after
a failed thin create. In the runtime directory only root can have made such
an entry. That directory is a tmpfs, so until its `rm` the file holds as
much memory as the document, which the command timeouts bound. The file is
read back under the soft timeout, and once `thin_dump` has run an `rm -f`
of it follows whatever the outcome, before the release and, like it, on a
context the caller's cancellation does not reach — a dump that did not
answer included, whether the soft timeout killed it or the caller went
away, since a killed `thin_dump` may already have written it. Only an `rm`
that fails, or an agent that dies between the dump and the `rm`, leaves the
file behind; the name is fixed, so the pool's next dump overwrites it, and
one whose pool is gone stays until a reboot clears the runtime directory.
The command timeouts of `architecture.md`, Common validation, bound the
dump; a pool whose metadata outgrows what `thin_dump` emits inside
`CmdSoftTimeout` fails the RPC, and the caller falls back to a full copy —
a bitmap read when `architecture.md`, Clones or Migration, says is an
optimization, never a correctness input; the worker reads a leg's bitmap
again on a later round (`dnv-worker.md` BM7). CN14's sweeps of a pool's
thin ids — the activation sweep and the sweep after a failed delete — and
its header read after a failed thin create share this reservation machinery
and its `CmdSoftTimeout` bound: metadata too large to dump inside the bound
fails a sweep the same way it fails a bitmap read; an armed activation
sweep retries on later converges, and the sweep after a failed delete does
not (CN14). The header read skips the mappings, so only a pool whose thin
devices alone outgrow the bound fails it, and a read that fails so, or for
any cause but a metadata snapshot already held, refuses the id; a held
snapshot makes the volume wait for the worker's re-send (CN14).

CN26. `GetThinDeviceBm`: from the `slice_idx` pool's dump, the mapping
bitmap of the td's thin volume (its `dev_id` looked up in the stored
`td_list`) over the virtual blocks from `start_block` for `block_cnt`
blocks (a zero `block_cnt` ⇒ through the volume's per-slice size in
blocks); reply bit k is one iff the block is unmapped — thin metadata
answers mapped, which is written, and this boundary inverts exactly once
(`architecture.md`, raid0 bitmap math). Wire encoding: bits are
LSB-first within each byte — bit k is bit k mod 8 of byte k div 8 — the
reply is the bit count rounded up to whole bytes, and every trailing pad
bit is zero. `agent/bitmap.go` states that convention for the whole
agent (`dnagent.md` SH22); the reply itself is built by `agent/cnagent/thinbm.go`'s
own bit helpers, which is also where the inversion above happens.
Before the snapshot, the read is refused with FAILED_PRECONDITION, naming
the device, while a namespace device of the cntlr's pool on this node maps
the volume: a device whose name parses as an ns-dev of the pool, of any
namespace id, and whose live table names, as an argument of any target,
the volume's raid0 or a device whose own table names the raid0, as a
clone's dm-clone does with its destination. Such a device passes its
namespace's IO to the volume until the converge takes it away, a deleted
namespace's or one pointed at another volume among them, which no request
names any more and which only the node's own tables show. A parked ns-dev
maps the volume's dm-error and is no refusal; one at the read-only level
takes no write and is refused all the same, as the gateway asks for every
namespace parked; a transfer device is no ns-dev and is not checked
(`architecture.md`, Known limits). One listing of the node's tables, then
one of its devices, give the answer, so a device of the first is in the
second unless it went in between. An unsure answer refuses the read too,
as it must not read as "nothing serves": a listing that may lack a device,
a raid0 or a device over it with no device number, and a raid0 in the
tables and gone from the devices. A listing that fails ends the RPC with
an Internal status naming it. A volume with no raid0 on the node has
nothing over it. The read holds the cntlr's lock (CN1), so no converge of
the cntlr runs between this check and the snapshot.

CN27. `GetLegBm`: locate the leg's group and slice in the stored
`id_to_slice`. A meta-group leg replies all-zero (nothing skippable): the
pool metadata device's own utilization is not derivable from thin
mappings, and over-copying is always safe. A data-group leg: the group's
span within the `CnPoolDataName` starts at the summed `data_blocks` of
the preceding `data_grp_list` groups; leg data-region block k is
pool-data block span start plus k; bit k is one iff no thin device of
the pool maps that pool-data block (every member leg of the group mirrors
it, so the leg identity beyond its group never enters the math; a
repair's new leg is answered with its group's bitmap all the same, which
costs copies at most). Windowed
from `start_block` for `block_cnt` blocks over the group's
`data_blocks`, a zero `block_cnt` ⇒ to the end. Same wire encoding as
CN26 (LSB-first, zero-padded); the CN22 clone-chunk fold uses it too.
The span is summed over the effective `data_grp_list` (CN9), and a leg
whose group is not in that effective prefix fails the RPC with an
Internal status naming it — the provisioning leg's own group, and
equally a group after a deferred one, since deferral is a prefix cut
(CN9): neither is a concat target, so neither has a span. Answering
anyway would report one group's bitmap under another group's offsets and
return silently wrong data. A leg of a clone meta group (CN12) fails the
RPC with an Internal status naming its clone, before any snapshot is
taken: its group backs no pool, so no thin mapping says which of its
blocks are written, and no migration moves such a leg, so the worker
never asks for it (`architecture.md`, Bitmap reads); the refusal here
guards the agent's own arithmetic, which reads the leg's slice.
Before a data leg's snapshot the read drains the slice's thin devices:
dm-thin records a new block only once the data write has ended on every
leg of the group, so in an md-raid1 group a write can have landed on the
leg while its block is not recorded yet, and a snapshot then would read
the block as never written; until it is recorded the write is open on its
thin device. The devices are every dm device the node holds whose table is
a thin target over the slice's `CnPoolFinalName`, found in one listing of
the node's tables, and so a device the plan does not hold too, with their
flags from one listing of the node's devices. Each one that is not
suspended is suspended and then resumed, one at a time, whatever the
kernel's count of its writes in flight reads: dm-thin holds a write back
while it zeroes or copies a new block, and dm core counts the write only
once dm-thin sends it down, so a count of zero proves nothing, while a
suspend returns only once every write the device took has ended, and so
has its block recorded. A write that starts after the device's resume is
no concern, as the old side takes no more writes by the time the worker
reads (`architecture.md`, Migration). Each suspend runs under the
agent's command limit (SH15), so a write dm-thin holds back longer than
that refuses the read. The drain takes its time under the cntlr's lock and
the node read lock, inside the time the worker gives the read: on the lab,
1024 idle thin devices over one pool took about 18 s, their suspend, clear
and resume each, and the snapshot of their metadata 0.04 s more. A device
found suspended holds no write below it and is left as it is; a device
with a table waiting fails the read, as `Dm.Resume` would drop that table, which a reload left
for the converge that finishes it; a listing that may lack a device fails
it too, every refusal coming before the first suspend. A suspend that
fails may still have taken effect, so the device is
resumed either way, on a context the caller's cancellation does not reach,
and the read fails; a resume that fails leaves the device suspended for
the cntlr's next converge and fails the read. The worker reads again
later, and gives a leg's bitmap up after a few refused reads
(`dnv-worker.md` BM7). A meta-group leg reads no snapshot and drains
nothing.

### `InspectGrp` — `inspect.go`

CN31. `InspectGrp`: the primary's look at one md-raid1 group's members,
for an operator choosing the leg of a forced start (`architecture.md`,
Repairs, `InspectGroup`). It answers only a cntlr whose held request makes
it the primary, and nothing while the agent starts, which it refuses with
Unavailable before any lock (`dnagent.md` SH33). It holds the node read
lock and the cntlr's object lock,
as `GetLegBm` does, only while it reads the plan of the held request, the
group's array and which legs serve, so no converge changes them under that
read; the superblock reads and the dry run run after the locks are let
go, in a goroutine the call waits for until its deadline, the call
answering `DEADLINE_EXCEEDED` when a read does not end by then. Reason: a
read of a member whose disk node stalls can block without limit, and a
lock held through it would wedge every converge and read of the node; a
read that outlives the call ends on its own, its answer dropped. For every
member the group keeps — each leg of its `leg_list`, an open repair's bad
leg named as such, then each new leg of its repair while the repair is open,
since an ABORTED repair's new legs are no members of the group — it
reports whether the leg serves, by the read path's test (`legServes`),
which builds nothing, so a leg the converge would connect first reads as
not serving; the leg's superblock read (The superblock read, CN12) when it
serves, its error otherwise; and md's state and slot for the leg in the
group's array that is there. It reports the array's state, none when no
array of the group is there, and the read's error when that read fails,
the members being read all the same. With a leg in the request it also
runs the forced start's checks (CN12, the forced start) on a mark of its
own naming that leg and passing the kinds of refusal the request's
`override_list` names, and reports what the start would do: an array of the group that runs, or
a read of the array that failed, is the refusal, as the primary leaves a
mark waiting over a running array and the read's error ends the real
start; an array that is there and does not run is stopped first, so the
reply says so, unless it holds a member that is no leg wrapper of this
pool, which the real start refuses to stop (`MdDetail.strangerErr`), word
for word; and the reply still says it stops the array when a device holds
the array open (`Md.Holders`, read as the re-assembly reads it), but then
refuses in words of its own, since the real start's stop fails there and
the start waits: the refusal names the holders and the step that frees the
array: for a slice's group the step to `SP_LEVEL_NO_THINPOOL` where the
pool builds thin pools, for a clone meta group the step to
`SP_LEVEL_NO_CLONE` where the pool builds clones, and otherwise the removal
of a device dnv did not remove or did not make; a listing of the
holders that does not answer is a refusal too, which says only that; then
the start's checks: the first that does not hold, or else
the refusals the request does not pass, make the refusal, word for word the
real start's, both cut alike to the row text cap (`architecture.md`,
Live-state reporting), or else the reply names the members it would zero,
in order, and the assembly's update; and, beside either, the list of every refusal an
override passes that the checks met (CN12, step 2's bad-block list and
copy target and step 3's older members), passed or not, in that order, each with its kind
(`ForcedStartOverride`), its text cut to the row text cap and whether the
request names its kind, so one dry run shows them all, where the row
of a start they refuse is cut to the cap with their kinds at its head. The
real start and this dry run
run one function (`planForcedStart`), so a broken check fails the tests of
both. It runs no mdadm command and writes nothing, the mark of its own
included, which no request carries and nothing keeps. It recommends no
leg.

### Probing and error capture — `probe.go`

CN28. Probe map (`dnagent.md` SH17 conventions plus the cn probes fixed here:
listings of the nvmet configfs tree in the agent's own process
(`dnagent.md` SH18) — except in the
port probe the two agents share (`Nvmet.ProbePort`,
`Nvmet.ProbePortState`), which tests whether the port's own directory is
there by reading the directory's modification time in the agent's own
process (`dnagent.md` SH18), while the port build (`Nvmet.EnsurePort`),
which runs only once that probe found the port short, lists it —
`dmsetup info` and `dmsetup table` for dm
devices — over the whole node at once in the reading below, of one
device elsewhere — with `dmsetup status` for thin pools and dm-clones
and, outside the reading, `dmsetup ls` for the sweep (CN21), CN12's sysfs
read of the array's "md" directory
for arrays — never mdadm --detail — the sysfs walk of CN10 — never
nvme list-subsys — for every outbound nvme connection,
"/sys/block" for the device numbers below, and, outside the reading, the
superblock reads of CN12's take-back check and identity check, the
holders listing and superblock reads of CN12's re-assembly, and those of
the names of an absent array and of a forced start (CN30), the first of
which, for CN12's case 1, also asks whether the array's name is in use
with one `lsblk`, the superblock reads of the new legs of a repair whose
abort waits with no array (CN12, The abort), and the direct read of a
slice's metadata superblock for the needs-check mark (CN13, The
needs-check mark)). Every
row
reports against
the effective desired state (CN9): a resource the provisioning gate
excluded is `RES_STATUS_PROVISIONING` with the details "provisioning",
never `RES_STATUS_ERROR`, and it never feeds `err_epoch`.

**The reading.** A cntlr's read (`dnagent.md` SH29) first takes one
reading of the node under its CN1 locks (CN23, CN24): one
`dmsetup info` listing of every dm device of the node, with each one's
number and attr flags (`Dm.ListInfo`); one `dmsetup table` listing of
every dm device's live table (`Dm.ListTables`); the sysfs walk of CN10;
and the md walk of CN12. Its rows and its verdict (CN30) take from
it which dm devices, nvme subsystems and md arrays the node holds, and
each dm device's attr flags, number and table: a row reads its dm device
there, and finds its
leg's or clone source's entry in the walk and its group's array in the
md walk; its other reads stay outside the reading (below). The read-only
flag among the attr flags is set while the device's table is read-only or
the block layer's own flag of the device is (CN10, A read-only device is
made writable); no row reads it. The names of a leg wrapper and of a
`RedundNone` group's dm-linear, which a converge's step decides, do read
it (CN30), and so do the availability a read weighs for the names of a
group's dm-linear, an absent array and a forced start (`readAvailable`,
whose wrapper test counts a read-only wrapper as one a converge would
reload) and the pool test of an uncreated snapshot's name
(`readPoolTakesMessages`, CN14). Reason: most
of a read's time goes to starting processes, and one listing of the
whole node costs about what one device's read does, so such a read
starts a few processes whatever the slice count, besides its status
reads, and lists the configfs tree of its exports in its own process
(`dnagent.md` SH18); the
superblock reads CN12's take-back check, identity check and re-assembly
take, and those of the names of an absent array and of a forced start,
are reads in the agent's own process, no processes, save the one `lsblk`
of the name of a group whose case 1 holds. A
converge reads each of its own dm devices on its own, because it
changes them during the pass, and takes its sysfs walk and its md walk
itself (CN10, CN12).

A partial listing still answers (`osclient.md`, RunCommand): `dmsetup`
gives one when another cntlr, or a dn agent on the same machine, removes a
device during the listing, and read as unanswered it would turn every dm
row of the read `ERROR`, on a standby too, which sets its health epoch and
takes it out of the cdc's answer to hosts (`dnv-worker.md` HL2;
`architecture.md`, [D18]). A device this cntlr
wants that a partial `dmsetup info` listing lacks is read on its own
once, at its first lookup, and that answer — the device, its absence or
the read's error — serves the rest of the read; a device a complete
listing lacks is absent, with no read; and a table the `dmsetup table`
listing lacks is read on its own once in the same way. A listing that
did not answer makes every row whose first read goes to it
`RES_STATUS_ERROR` with the listing's error, and the verdict names it
(CN30).

Outside the reading stay: the `dmsetup status` of each thin pool, and of
each dm-clone once for its rows and once more for each namespace it backs
(CN16 rule 5), each of them with the noflush flag and, for a dm-clone whose
copy reads whole, once more without it (`dnagent.md` SH17), because a
status read can wait on IO: a thin pool's and a dm-clone's wait behind a
commit already running on that device, and the status read of a dm-clone
whose copy reads whole makes the kernel commit the clone's metadata. Read
per device,
a read's status reads wait only on its own cntlr's pools and dm-clones; one
read over the whole node would wait behind a commit on any pool or dm-clone
of the node, another cntlr's too. Also outside stay the configfs reads of
the exports; each walk entry a lookup uses — its "subsysnqn" read again,
its namespace and its controllers (CN10); the attributes of the array the
md walk matches to a group (CN12); the numbers "/sys/block" holds
(below); the `dmsetup info` that confirms a device gone after its own
status or table read failed, which is always the device's own fresh read,
never the reading's (CN16 rule 5; CN18 step 2); and the superblock
reads of CN12: the take-back check's of a repair's new leg taken from a
retired leg and of the member that keeps the data, and the identity check's
of a `leg_list` member the array lacks, each of a leg whose own row reads
`OK` and that serves as the read finds it, and the re-assembly's reads of
every member a broken array's group keeps, each of a leg whose row does
not read `ERROR` and that serves, all of which read member devices and so
can wait on them, beside its listing of the array's holders in sysfs,
which reads no member (CN12, CN30); the superblock reads of CN12's case
selection for a wanted group with no array and no mark a converge acts
on, and of the forced start's checks for a group whose mark a converge
acts on and whose array does not run, each of a member the read finds
available, its wrapper as the converge would leave it (`readAvailable`),
beside the forced start's
listing of the holders of an array of the group that is there and the
case selection's `lsblk` of the group's name (CN12, CN30): their member
reads wait on a member's disk node as the others do, and they are taken
only for a group with no array running, on members that serve; and, on a primary, the md walk and
array read of CN10's cut test (`otherMemberInSync`), taken afresh for each
leg whose paths `pathsToCut` names, its answer deciding whether the
verdict names them; and the reads CN28's list above adds, the superblock
reads of the new legs of a repair whose abort waits with no array and the
direct read of a slice's metadata superblock for the needs-check mark, and
the "device_path" reads under a kernel subsystem: for a shared NQN, of each
of the pool's own namespaces (`markOwnShared`, `ownNs`), and for a
subsystem that is not shared, of every namespace under it, for one over
another pool's ns-dev (`foreignNs`; CN16, A shared NQN).

**Device numbers.** A dm table names each device it maps by its number.
The number the agent writes into a table, or checks a live table
against, is read for an md array or an nvme multipath head from the
device's own "/sys/block/<name>/dev" — an md array's
from the array CN12's match finds — and for a dm device from
`dmsetup info`: from the reading in a cntlr's read, from one
`dmsetup info` of the device elsewhere. A cntlr's read checks a leg's
wrapper against the number of the multipath head the leg's lookup finds,
as the converge builds the wrapper over it (CN10, The wrapper name): at
most one file read for each leg the read's leg loop looks up, none where
that lookup has no head or a controller whose address is unknown, and at
most one more for each leg a group's name weighs to find whether the
converge would find it available (`readAvailable`; CN12) — a `RedundNone`
group's leg, and each member an absent array's or a forced start's name
weighs (CN30) — with the same exceptions, read only once the leg's path
serves. That test leaves out at once, with no read of its own, a leg whose
lookup in the read's leg loop found no path both live and optimized, and
looks every other leg up afresh, as on a primary a one-sided leg whose
row reads `OK`, which the loop does not look up: its path can have
stopped serving since the loop's lookup, and the superblock read the
group's name makes next through such a path can wait (Known limits). So
an md group with no array, or one whose mark a converge acts on and whose
array does not run, costs a read, for each member the loop found serving
or did not look up, one more lookup, one more number read once that
lookup finds the path serving, one superblock read and, with a bad-block
list, one more; and for the group the case selection's `lsblk` for a
create, or the forced start's holders listing of an array of the group
that is there. A group whose array runs costs none of them. A cntlr's
read checks a clone's dm-clone against the numbers CN18 step 3 would load
(CN18, The clone names): the destination raid0's and a `CnGrpName`
group's from its reading, and the source head's and an md group's array's
from "/sys/block", one file read each for each clone whose dm-clone the
read tests. The sweep turns a live table's numbers back into dm names
through the dm listing it enumerates with: `dmsetup ls` (CN21), or in a
cntlr's verdict the reading's
`dmsetup info` listing (CN30). No number comes from `lsblk`: the cn
agent's one `lsblk` is CN12's check that no array already runs under a
group's name, which a converge's case 1 and a read's name of an absent
array make, and which takes no number from its answer. Reason: a file read
in the agent's own process costs far less than a process, and a read
and a converge then read each number from one source, so the two
channels check and build over the same device.

The rows, each with its `res_name` and what its probe checks:

* `CnInfo.port_info`, named by the agent's port id as a decimal string
  (so on a node running several agents the rows differ): the configfs
  transport attributes match the transport flags; the three groups of
  `architecture.md`, [D4], are present with their fixed states. It is the
  one base-state row `CnInfo` carries: the CN holds no clone's metadata
  (`architecture.md`, [D14]), and a clone's metadata health is its clone
  meta group's rows (`grp_id_to_md_raid`, `leg_id_to_leg`) and its
  dm-clone's metadata mode (`clone_id_to_dm_clone`).
* `CnInfo.store_info`, the store row, named by the `--local-store`
  directory: the agent's local store, as `dnagent.md` DN18 gives
  `DnInfo.store_info`, on both channels, the `SyncupCn` converge and the
  CN's read; the probe file the CN's read writes while the store refuses
  writes, the one file a read writes itself, is `LocalCnProbePath`. A
  cntlr's refused save marks the node and no cntlr. The agent tests its
  store disk as a dn agent does (`dnagent.md` DN18, The store test), at the
  dn agent's interval and size: from the end of its startup pass, a loop
  writes and removes the probe file of the first CN it holds while no
  refusal holds (`startStoreTest`), and a refused write marks the node as
  a refused save does, until a read's probe or a save holds. The loop takes
  no node lock and is joined at the stop with the thin-pool metadata
  checks (`WaitBackground`; `dnagent.md` SH27), as its removal of the file
  runs `rm`. Reason: a quiet node whose store disk is full shows nothing
  until a save fails, and is offered for new cntlrs meanwhile, which it
  cannot save.
* `CnInfo.wcache_info`, the write cache row, named by
  `NameFmt.CnWcacheFile`: `RES_STATUS_ERROR` with the error of the last
  look or make of the write cache loop device while it failed, or of a
  two-target table's load over it that failed (`wcacheLoadFailed`),
  `RES_STATUS_OK` once one found or made it, and no row before any ended
  (CN15; `wcacheRow`), on both channels; a read reports what the last
  converge tried, as it never looks or makes. Reason: while the device
  cannot be made, the td's dm-errors report no write cache, and a host that
  connects meanwhile reads its path as having none and keeps that reading,
  so after a failover onto it its fsyncs send no flush; the error row gives
  the node a health epoch, so it takes no new cntlr (`dnv-worker.md` HL1),
  and the status read lists it. The row marks the node alone: it moves no
  cntlr off the node, and a failover can still choose a standby there
  (`dnv-worker.md`, Known limits).
* `ss_id_to_subsystem`, named by the subsystem NQN: configfs: present,
  "attr_allow_any_host" "0" (one found with it set reports
  `RES_STATUS_ERROR`), cntlid range, serial and model (trimmed,
  `dnagent.md` SH17), allowed hosts exactly as desired, and linked to the
  port (`probeExport`), and, in cut mode, no stray connection, read only
  once the kernel's list admits no host off the desired one: a row those
  reads find `OK` reads `RES_STATUS_PENDING` while a stray connection is
  left and the lockdown file shows no mode in force, and
  `RES_STATUS_ERROR` while the subsystem's nvmet connections could not be
  read, or while a stray is listed and the lockdown file shows a mode in
  force, on both channels (`readExport`, `exportRow`, CN33); a converge's
  row comes from its cut's last listing. While the node's port itself
  is not there the row reads `RES_STATUS_ERROR` "the port is not there", on
  a converge too, which reads the subsystem again after a link that failed
  (`linkRow`); the same holds for a transfer's subsystem. A subsystem of a
  shared NQN reads by CN16's rule instead (`reportSharedSubsys`: the
  builder or a cntlr with no namespace under the NQN `RES_STATUS_PENDING`,
  any other `RES_STATUS_ERROR`, with `RES_REASON_SHARED_NQN`), and a read
  that finds the kernel subsystem holding a namespace over another pool's
  ns-dev, which the converge replaces, reads `RES_STATUS_ERROR` naming it
  (`foreignNs`; CN16, A shared NQN).
* `ns_id_to_namespace`, named by the NQN and the namespace index: the
  nvmet namespace is enabled, with the "device_path", "uuid" and "nguid"
  as desired (the identity compared through `agent.SameNsId` — configfs
  reads both back dash-separated and lower-cased whichever form was
  written, so a byte-wise compare fails a healthy namespace forever;
  `dnagent.md` SH17), and the "ana_grpid" as CN16 wants it for the
  ns-dev's live table: inaccessible while that table maps the td's
  `CnErrorName` and the rules want a serving device, and otherwise the
  desired group, which is inaccessible while the backing chain is
  provisioning-deferred (CN9), the row itself `RES_STATUS_PROVISIONING`
  then; and the inaccessible group, whatever that rule gives, while the
  subsystem is not safe in the pass (CN33), so a namespace kept
  inaccessible there reads `OK`, not `ERROR`, one still in another group
  reads `OK` with `RES_REASON_DIFFERS` (`agent.AnaServesAsWanted`), and the
  subsystem's row carries the cause. Reason: a stray connection is the
  subsystem's state, not the namespace's, and its pending row sets no
  health epoch, while an `ERROR` namespace row would. Both channels compare
  the group by this one rule from the ns-dev's live table: a read with the
  table from its reading, which it takes also when the backing's number
  cannot be read, and a converge after its ANA loops, with a read of the
  namespace and, where the rule depends on it, of the table, an error of
  the namespace object's own step winning; a converge whose subsystem's
  list step failed steps no namespace object of it and writes no row for
  its namespaces (`ensureSubsystem`), which a read gives. The
  converge's ANA move goes by what its ns-dev step did instead (CN16), so
  a held ns-dev whose `CnErrorName` number cannot be read goes
  inaccessible while the row wants the desired group. So in
  the window of a promotion that came before the sides' ANA flips the
  ns-dev row of a namespace on CN16 rule 6 reads `ERROR` — a clone
  destination's reads `OK` over its park (rule 5) — and the namespace row
  `OK`, in the inaccessible group, on both channels. A namespace that is
  there, enabled over the right device with the right identity, and whose
  "ana_grpid" alone differs while the wanted group is not optimized
  (`agent.AnaServesAsWanted`) reads `RES_STATUS_OK` with
  `RES_REASON_DIFFERS` and the difference in its details on both channels,
  and the cntlr's verdict names it (CN30); one wanted optimized and not in
  that group leaves the primary without its optimized path and reads
  `RES_STATUS_ERROR`.
* `ns_id_to_dm_linear`, named by the `CnNsDevName`: `dmsetup table` matches
  the CN16 backing (flakey line included) — for a rule-5 ns-dev the one CN16
  installs now, read the same way (`nsDevNow`): the td's `CnErrorName` while
  the dm-clone does not serve — its status shows hydration enabled and its
  metadata read-write only while it does (CN16 rule 5) — or is confirmed
  absent, and `RES_STATUS_ERROR` with the read's error when that status read
  fails on a dm-clone that is there or whose absence is not confirmed; an
  effectively suspended ns-dev is expected live on the td's `CnErrorName`
  and reports `RES_STATUS_OK` with the details "parked" and
  `RES_REASON_PARKED`, on a converge's report and a read's alike, which the
  gateway's bitmap read of the td reads (`architecture.md`, Bitmap reads); a
  dm-suspended ns-dev is `RES_STATUS_ERROR` "unexpectedly suspended"
  whatever the plan says; a provisioning-deferred one reports
  `RES_STATUS_PROVISIONING` over its permanent dm-error. An ns-dev whose
  step would create it or load a table on it other than the one it has, save
  a park on the td's `CnErrorName` the rules select or the read-only level's
  wrap of the device it already maps in full (`wrapsLive`) — a create, a
  move onto another device, a grow, an unwrap — while its subsystem is not
  safe and a strict read does not find its namespace inaccessible or absent,
  a read that does not answer included, reads `RES_STATUS_ERROR` "namespace
  <nqn>/<idx> not moved to inaccessible" on both channels, a held one's
  included: the converge's ns-dev step makes no such change then (CN33),
  save where the move's write went through and only its read-back failed,
  which a later read finds inaccessible. One already on the table the rules
  select reads by the rules above: its step may resume it or make it
  writable, which moves no data under the namespace.
* `td_id_to_raid0` and `td_id_to_dm_error`, named by the `CnRaid0Name`
  and the `CnErrorName`: `dmsetup table`. A raid0, a td's dm-error, a thin
  volume, a concat or a thin pool found dm-suspended on the table it wants
  serves no IO and reads `RES_STATUS_ERROR` "suspended", which the cntlr's
  verdict names (CN30); the ns-dev has its own text above, and a dm-clone
  found dm-suspended, whatever its table, reads "suspended" too, its status
  line after it, unless its metadata is read-only or failed, which its row
  names first (CN18), and the verdict names it by its own test (CN30).
* `td_id_to_thin_info` with its `slice_id_to_dm_thin`, named by the
  `CnThinDevName`: `dmsetup table` (pool and `dev_id`); a created td's
  volume a read reads absent is `RES_STATUS_MISSING` with no reason
  (CN14). The td's entry also carries its torn mark, which a read reports
  from the agent's memory as the converge does, in any role, a cntlr that
  is not the primary in an entry with no rows (CN14).
* `slice_id_to_dm_pool`, named by the `CnPoolFinalName`:
  `dmsetup status` with the `--noflush` flag (`dnagent.md` SH17); the
  details are the raw status line — the worker
  parses data and metadata used and total out of it for the auto-grow of
  `architecture.md`, Automatic reactions. The row reads as CN13 says,
  on a converge and a read alike: `RES_STATUS_ERROR` with
  `RES_REASON_POOL_FAILED` for a line that carries `Fail` or `Error` in
  place of its numbers, `RES_STATUS_ERROR` with
  `RES_REASON_POOL_NEEDS_CHECK` for one with needs_check, and
  `RES_STATUS_OK` otherwise, with `RES_REASON_DIFFERS` while its metadata
  total is short of its metadata device or it holds a metadata snapshot
  that a converge releases; the details are the raw line in each of these
  cases. A pool that the check of its metadata holds has no status line,
  as it is not loaded: its row reads `RES_STATUS_PROVISIONING` with the
  details "checking the thin pool's metadata" while the check runs or
  waits to run again, and `RES_STATUS_ERROR` with
  `RES_REASON_POOL_META_DAMAGED` once the metadata reads damaged, its
  details the last refusal (CN13, The needs-check mark). A serving pool keeps its row so even while a deferred group
  waits to be grown in (CN13): `PROVISIONING` never marks the serving pool,
  because it would switch auto-grow off.
* `slice_id_to_meta` and `slice_id_to_data`, named by the `CnPoolMetaName`
  and the `CnPoolDataName`: the multi-target `dmsetup table` matches the
  group concat, each target naming its group's device by number (CN13);
  the comparison is against the effective concat (the list's leading run
  of non-deferred groups, CN9, CN13), so a not-yet-grown concat is `OK`,
  not a mismatch. A group whose number cannot be read makes the row of
  its concat `RES_STATUS_ERROR` naming the group (CN12): when no array
  holds a member the group keeps, when two arrays do, and when the md walk
  could not read the group's own array or could not list "/sys/block",
  the last of which fails both concat rows of every slice of md groups.
  Reason: the concat rows take the array the group's row finds, so a
  concat is never built or checked over an array the md walk did not
  match to the group. A converge reads the numbers first, to build the
  concat's table, so its row reads that error whether the concat is
  there or not; a read looks the concat's own device up first, and an
  absent concat is `RES_STATUS_MISSING` there before any number is
  read. When the md walk could not read the group's
  own array or list "/sys/block", the group's own row reads
  `RES_STATUS_ERROR` too (`grp_id_to_md_raid` below), so the health a
  read's rows give does not change by the concat rows; a converge skips
  the slice's pool step for the pass, so a snapshot whose messages that
  pass sends is torn (CN13; CN14, "A torn snapshot is reported"). A deferred slice's
  rows are `RES_STATUS_PROVISIONING` — deferred meaning either of its two
  group lists is non-empty and has no effective group left (CN9), not
  that every group is deferred.
* `grp_id_to_md_raid`, named by the `CnMdDevName` node, for a clone meta
  group the `CnCloneMdDevName` node, or the `CnGrpName`, a row per group of
  every slice and per clone meta group (CN12) alike: `RedundMdRaid1`: the
  array holding a wrapper of a member the group keeps (CN12), read from
  sysfs — "array_state", and for a running array
  "degraded", "sync_action" and "sync_completed", plus each member's
  "state", "slot", "block/dev" and "block/dm/name" — never mdadm
  --detail, which opens a member and can block on a dead one for the
  length of the path's failfast (CN12). A member md has failed is the
  leg row's to report while its leg does not serve, and the verdict's to
  name once the leg can take it back, an open repair's bad leg aside
  (CN12, CN30); the group's row reads
  `OK`, degraded, either way — unless the in-sync guard holds (below),
  when the row reads `ERROR` and the verdict names no member of the
  group. A
  running array (degraded included) ⇒ `OK`
  with the "array_state" as the details, then the word degraded while "degraded"
  is non-zero, then the word of a sync that is running (recovering,
  resyncing, checking, repairing, reshaping; none while "sync_completed"
  reads none) followed by its done and total sectors in parentheses. The
  words follow mdadm's State line, and repairing is ours; the state and
  the sectors are sysfs's. A running array that holds a member the group
  does not keep (CN12), while no member that stays in `leg_list` is in
  sync on a leg whose path the read finds serving — every controller's
  "address" known, a multipath namespace and a path both live and
  optimized — ⇒ `RES_STATUS_ERROR` with the converge's own words, which
  name the member and the array: CN12's in-sync guard, which a read
  applies as a converge does, so that the two report the same row. No
  answering array
  holds a member the group keeps (none matched, or the match stopped
  between the walk and its read) and no array of the walk is unanswered, or an
  "array_state" of clear ⇒ `RES_STATUS_MISSING`; an array that is not
  running (inactive, broken, …) ⇒ `RES_STATUS_ERROR` with the state as
  the details; a foreign member of the matched array, two answering
  arrays holding members the group keeps, a "/sys/block" listing or a read of
  the matched array that did not answer, or no match — or a match that
  stopped since the walk — while another array of the walk did not
  answer (it may be the group's own; the details name it) ⇒
  `RES_STATUS_ERROR`. Beside a match, an array of the walk that did not
  answer is ignored and the row reads the match (CN12: a read of another
  sp's array that did not answer must not turn this row `ERROR`).
  `RedundNone`: `dmsetup table`. A deferred group (CN9) reports
  `RES_STATUS_PROVISIONING` and no mdadm command runs.
* `leg_id_to_leg`, named by the `CnLegName`, a row per leg and per new
  leg of a repair of every group, a clone meta group's included (CN10):
  the wrapper table plus, on the primary, the CN11 prober outcome
  (`RES_STATUS_PENDING` until its prober's first completed
  round, CN11), or, on a standby, the
  transport per desired side, from sysfs,
  plus an "ana_state" of optimized or non-optimized on single-sided legs
  — two-sided legs liveness only (CN11). A provisioning leg (a non-empty
  `side_list`, every side unprovisioned, CN9) reports
  `RES_STATUS_PROVISIONING` and is neither connected, wrapped nor probed.
  A leg whose subsystem's sweep disconnect is still in flight (CN10's
  disconnect registry) reports `RES_STATUS_ERROR` with the converge's own
  details and is not probed. On a standby, a walk or a lookup that did
  not answer (CN10) reads `RES_STATUS_ERROR` naming the read. On the
  primary, a leg with one side and a recopy mark (`Leg.recopy_revision`)
  whose row reads `RES_STATUS_OK` carries `RES_REASON_LEG_PATH_NOT_SOLE`,
  its status and details kept (`markNotSole`), while its side is not known
  to be the only path to it on this node: a controller of its subsystem
  that is not gone, deleting or dead has another address, as one that
  reconnects can take IO again, a controller's address read did not
  answer, no controller of its own reads live and ANA optimized, or the
  lookup did not answer (CN12, The recopy); the
  primary sets it on both channels, a standby, whose paths are not
  optimized by design, never, and no health rule reads it. A forced migration cancel's
  answer waits for the primary's row of the leg to read OK without it
  (`architecture.md`, Migrations, The forced cancel). A leg with no mark
  gets no such lookup: a primary's read does not look up a one-sided leg
  whose row reads OK.
* `side_id_to_path`, keyed by side id and named by the side's transport
  address and service id, joined by a colon: the path rows, one per side
  of each leg whose `side_list` holds two sides — a migration's (CN10) —
  and none for a leg with one side, each saying whether this node holds a
  live controller to that side. Every cntlr reports them, primary and
  standby alike, on both channels, through one function, which reads a
  row in this order: `RES_STATUS_MISSING` "sp_level" with the level's
  reason while the level suppresses legs (CN19), as the leg row does;
  `RES_STATUS_PROVISIONING` "provisioning" while the side is
  unprovisioned, since nothing is exported for it (CN9); `RES_STATUS_ERROR`
  with the leg row's details while a sweep's disconnect of the leg's
  subsystem is in flight (CN10's disconnect registry); otherwise the leg's
  lookup in the walk: `RES_STATUS_OK` when a live controller of the
  subsystem has the side's address, `RES_STATUS_ERROR` when that controller
  is not live, both with the controller's "state" and "ana_state" as the
  details, and `RES_STATUS_MISSING` "no controller" when no controller has
  it. A walk or a lookup that did not answer reads `RES_STATUS_ERROR` naming
  the read, never `MISSING`, and so does a subsystem one of whose
  controllers' "address" read did not answer when no controller has the
  side's address, since that controller may be the side's (CN10). The
  ANA state does not count: while a migration's cutover is pending its
  destination exports inaccessible, and the cutover asks only for a live
  path (`dnv-worker.md` RW18); right after a connect the "ana_state" can
  read empty for a moment, the kernel's scan adding the path device after
  the connect returns. A converge's rows read the lookup its connect step
  made; for a leg whose connect step failed they look the leg up again,
  so they say what the node holds rather than the connect's error. In a
  read they come first in each leg's turn, and the read's other uses of
  the leg — the sides it names with no controller and the wrapper it names
  (CN30), and a standby's leg row — read their lookup, so the leg loop
  looks up a leg at most once: every wanted leg on a standby, and on a
  primary a two-sided leg or one whose row does not read `OK` (CN30). The
  put-back test looks up again the legs it weighs, members whose row reads
  `OK` and their copy sources, and so do the in-sync guard (CN30, CN12)
  and the re-assembly's member test (`legServes`). The names of a
  `RedundNone` group's device, of an absent array and of a forced start
  look up again each leg they weigh — the group's leg while the device is
  missing, maps another table or is read-only, and each member of the
  array — but only where the leg is not provisioning, no sweep is
  disconnecting it and the loop's lookup, where it made one, found a path
  both live and optimized (`readAvailable`; CN12, CN30). The worker's
  cutover reads the primary's row of a migration's destination
  side (`dnv-worker.md` RW18), and no health rule judges these rows
  (`dnv-worker.md` HL2). Reason for the rows' scope: the primary's leg
  row carries its prober's verdict, which goes over the serving path and
  says nothing of the destination, while a row for every side of every
  leg would grow the largest report with the pool's legs; legs with two
  sides are bounded by the migrations (`architecture.md`, Live-state
  reporting).
* `xfer_id_to_dm_linear`, `xfer_id_to_subsystem` and `xfer_id_to_namespace`,
  named by the `CnXferFinalName`, the `XferNqn` and the `XferNqn` with the
  origin namespace index: `dmsetup table` and configfs, per CN17, the
  namespace's "ana_grpid" compared with the group CN17 wants for the
  transfer device's live table — inaccessible while a transfer that should
  serve has an error table there, the desired group otherwise, and the
  inaccessible group while the transfer's subsystem is not safe, as for a
  namespace — on both channels alike: a converge writes the namespace row
  after its ANA loops from a read of the namespace and, for a transfer that
  should serve, of the transfer device's table and, when its device step
  failed, writes the subsystem's row from its list step and a read of its
  port link, and it writes no namespace row where its device step held
  after a list step that failed (`xferRowsNone`), which a read gives; a
  served transfer's device that is not on the linear over the origin (not
  there, or another table; one on that linear is at most resumed or made
  writable, as an ns-dev is) while its subsystem is not safe and a
  strict read does not find its namespace inaccessible or absent, a read
  that does not answer included, reads `RES_STATUS_ERROR` "namespace
  <nqn>/<idx> not moved to inaccessible" on both channels, save where the
  move's write went through and only its read-back failed (CN33); a deferred
  transfer's three rows are `RES_STATUS_PROVISIONING`.
* `clone_id_to_target`, named by the clone's `src_nqn`: the sysfs walk of
  CN10 — the subsystem whose "subsysnqn" is `src_nqn`, each controller's
  "state" and the source namespace's device — not nvme list-subsys; its
  status and its reason are CN18's shared rule's, `OK` with a live
  controller per `src_tr_conf_list` entry and the source namespace there,
  and `RES_STATUS_MISSING` with no subsystem entry or for a fault of the
  source, or, read before any of it, for a stored `src_ns_idx` that names
  no one namespace, when nothing of the source is read (CN18). While a
  sweep's disconnect of `src_nqn` is in flight (CN10's
  disconnect registry) it is `RES_STATUS_ERROR` with the converge's own
  details, whatever the walk shows; otherwise a walk or a lookup that did
  not answer (CN10) makes it `RES_STATUS_ERROR` naming the read, never
  `MISSING`.
* `clone_id_to_dm_clone`, named by the `CnCloneFinalName`:
  `dmsetup info` — the reading's in a read — whose attr flags give the
  suspend bit, then
  `dmsetup status` with the noflush flag of a dm-clone that is there, and
  once more without it when the copy reads whole (`dnagent.md` SH17),
  whose line is the one used, and after a status read
  that failed the fresh `dmsetup info` of CN16 rule 5 and CN18 step 2; its
  status and its reason are CN18's shared rule's, which reads the
  dm-clone's hydration and its metadata mode from the status line, its
  suspend bit from the info, and the clone meta group's and the
  destination raid0's rows of the same read for a dm-clone that is absent. The
  details carry the raw status line whenever it was read, whatever the row's
  status (`architecture.md`, Live-state reporting — hydration progress;
  `DeleteClone`'s hydration check, which `force` skips, reads it).
* A clone reports these two rows and no other: its clone meta group
  reports in `grp_id_to_md_raid` and its legs and its repair's new legs in
  `leg_id_to_leg`, as a slice's group does (CN12), and none of its legs
  has a second side, so none has a path row.

Beside the rows, and no rows themselves, so no health rule reads them
(`dnv-worker.md` HL2), a primary reports for each group whose
`grp_id_to_md_raid` row reads `OK` — a running array of a group its plan
builds, which the in-sync guard does not hold (CN12) — what it reads of
the array, and its repair verdict on the group's repair
(`architecture.md`, Repair, gives what they are for), short of a converge
whose read of the array after its own changes fails (CN12). What it reads
of the array, in `grp_id_to_grp_info` by group id: `whole` while the
array's "degraded" reads zero, which counts a place with no member, a
member md has failed in its place and one it copies onto, and not a member
without a place; `in_sync_leg_id_list`, the ids of the group's `leg_list` legs and of
its repair's new legs whose members md marks in sync and not faulty,
ascending, so that an array that has not changed reads the same and
leaves the check stream nothing to send (`dnagent.md` SH26);
`in_sync_leg_id_to_slot`, md's slot of each of those members, the
"slot" number, one that does not read as a number left out, which the
worker's fence order reads (`dnv-worker.md` RW24); `refusal`, the text of CN12's identity check when it refuses the add of a
`leg_list` member of another identity, naming the first such member, its
identity and the array's, empty when nothing holds an add back, text for
people that the worker logs (`dnv-worker.md` AR14);
`md_check_done_epoch`, the request of the group's md check that this
agent process saw run to its end (CN12, The md check), while the cntlr's request
counts as delivered and carries that request, zero otherwise, which the
worker's schedule ends the request on (`dnv-worker.md` AR16);
`leg_id_to_bad_blocks`, the count of md's bad-block ranges on the member of
each leg that has one or more (CN12, The md check);
`leg_id_to_recopy_revision`, for each leg whose recopy mark this agent
process acted on, the mark's revision, while the request's mark carries it
(CN12, The recopy), which the worker's clear reads (`dnv-worker.md` AR13);
and `forced_start_revision`, the revision of the group's forced-start mark
whose forced start this agent process ran its assembly for (the acted
mark), while the cntlr's request counts as delivered (CN8) and carries a
mark of that revision, zero otherwise, which the worker's clear asks for
(`dnv-worker.md` AR13). The agent keeps the acted mark in memory alone: a
forced start sets it once it runs its assembly, whatever comes of the
runs, since while the mark stands no other step brings the group's array
up on the node, so an array that runs then is that start's, but a start
whose stop between its two runs fails drops it, an entry of an earlier
start of the same mark too, since that start kept the named leg's
bad-block list and is not done (CN12, the forced start); every
converge drops it once the request's mark is gone or carries another
revision, and a restart forgets it. The read and the converge name it
alike. The repair
verdict, in `rep_id_to_repair_info` by `rep_id`: `started`, for an open
repair, when every new leg holds a place — a "slot" number and not faulty
— and md holds nothing on a bad leg; `abort_confirmed`, for a CREATED
repair whose abort flag is in the cntlr's own request, when md holds
nothing on a new leg; `refusal`, the text of CN12's take-back check
when it refuses the add of a new leg taken from a retired leg, naming that
leg, its identity beside the keeper's or its events count, and the leg
that keeps the data, empty when nothing holds the add back;
`held_new_leg_id_list`, the repair's new legs md holds a member on in any
state, ascending, since md has written its superblock onto each, which
the worker records as a taken-back leg's partial mark (`dnv-worker.md`
AR11); and `waits`, why the primary holds the repair back, empty when
nothing does (CN12, Why a repair waits). The reading's refusal and the
verdict's refusal and `waits` are cut to the row text cap of
`architecture.md`, Live-state reporting, as a row's details are. The
refusal is text for people: the worker logs a CREATED repair's verdict
that carries one and moves no stage for it (`dnv-worker.md` AR11), no rule
decides anything on its text, and it is never the group's error (CN12). An
aborted repair has neither verdict nor refusal, though its held list can
name a new leg md still holds until the converge removes it. Any other group gives neither verdict nor
reading: an
absent, stopped or broken array, the guard's `ERROR`, a deferred group, a
`RedundNone` group, a level that builds no group and a standby; save the
abort confirmed with no array of the group there, from the new legs'
superblock reads alone (CN12, The abort), which gives the verdict and no
reading. A read and
a converge take both from the array their group row reads, a converge from
the array as the pass leaves it (CN12), and each refusal from the one
check both make, through one function, so the two channels report the
same fields for the same array, except the refusals and `waits`: a
converge makes a check on a leg, and counts a new leg it could add, once
the leg is available, and a read only once the leg's own row reads `OK`
(CN30), so while that row does not read `OK` a converge reports a refusal
that a read leaves empty, and the two can name different waits.

Each cntlr read that holds its locks logs, at Debug, `cntlr read times`
with `cn_id`, `sp_id`, `cntlr_id`, `obs_age_ms` (the age of the cntlr's
latest observation as the read starts: the time in which no read of it
ran or stored, as a converge mark or a cancel of `dnagent.md` SH30
makes), `lock_wait_ms` (its wait for the CN1 locks), `slot_wait_ms` (the
time its commands waited for an `OsClient` slot, `osclient.md`,
`WithSlotWait`) and `run_ms` (its run once it held its locks, slot waits
included). A read cancelled before it held its locks logs nothing.
Reason: these are what a cntlr's report's age is made of while the node
builds many cntlrs at once.

CN29. Error capture (`architecture.md`, Common agent rules): a failed
command marks that resource `RES_STATUS_ERROR` with the command output in
its details, cut to the row text cap of `architecture.md`, Live-state
reporting, and the converge pass continues with the remaining resources.
Two things qualify that. The details are for people: where the worker must
tell one cause of a row's status from another, the row says so in its reason
(`architecture.md`, Live-state reporting), never in the text. The cn agent
sets ten reasons: CN14's lost thin id, from the command wrapper's typed
error (`dnagent.md`, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`);
CN14's thin id not adopted, from the header read that follows a failed thin
create, whatever its failure (`adoptThinId`); and, from its own pass's
state, CN19's level, from the level the pass's plan reads, CN12's other
identity and undecided identity, on a leg's row, from its pass's identity
check and assembly, CN18's source fault, which marks the clone rows this
node keeps missing because it does not read the clone's source as ready,
from step 1's reading of the source, CN28's differs, on a namespace whose
ANA group differs and on a thin pool short of its metadata device or holding
a metadata snapshot (CN13), CN28's parked, on a parked ns-dev, and CN13's
needs_check and failed pool, from the pool's status line. And a clone's two
rows take their status from CN18's shared rule, from the live state, on a
converge and a read alike, a failed command's output joining their details.
Probes create, change and remove no object of the node — the one file the
CN's read writes itself is the store's probe file (the store row above) —
the metadata-snapshot reserve runs only inside `dumpThinMetadata` (the CN25
bitmap reads and CN14's sweeps of a pool's thin ids — the activation sweep
and the sweep after a failed delete) and `readThinHeaders` (CN14's header
read of a converge), never from `probe.go` — though a status read of a
dm-clone whose copy reads whole makes the kernel commit the clone's
metadata, where every other status read commits nothing (`dnagent.md` SH17).
`RES_STATUS_PROVISIONING` is never produced by this path: it is assigned by
the CN9 gate, not by a failed command; and `RES_STATUS_PENDING` is produced
by the CN11 registry, by the cut after its wait, after a write the kernel
refused or after a failed read of a written connection's "state", and by
a read whose listing shows a stray, each while a stray connection is
still listed and the lockdown file shows no mode in force (CN33), and by
`reportSharedSubsys` for a subsystem of a shared NQN on the cntlr that
built it or that has no namespace under it (CN16, A shared NQN). The
cut's refused write, its failed
"state" read and a read of the lockdown file that does not answer are
failed commands whose row reads `RES_STATUS_PENDING`, with the stray's text and not the command's output,
which only the log record carries (`log.md`, The cut of a removed host). The cut's failed listings and host reads, a
subsystem with no debug directory, and a stray listed while the lockdown
file shows a mode in force read `RES_STATUS_ERROR`. The group row's probe
opens no md member device: it is CN12's sysfs read, so a dead member of an
array that keeps another in-sync member does not turn the row `ERROR` — it
reads `OK`, with degraded once md has failed the member (an IO to it that
errors does, and so does CN12's reconciliation failing it out as an extra or
as a repair's bad leg; until then the dead member does not count in
"degraded"), and the fault is its leg row's, from the CN11 prober's own IO,
until the leg can take the member back beside a copy source, when the
verdict names it (CN30) and the converge puts it back (CN12), unless it is
an open repair's bad leg, which stays out while its repair is open. While
CN12's in-sync guard holds over the array, the row reads `ERROR` instead,
and the member is neither named nor put back (CN28, CN30). md does not fail
the last in-sync member of a mirror (dnv never sets md's fail-last-device
option): an error it charges to that member — a failed superblock or bitmap
write, which array writes bring, is one — marks the array broken instead.
The array then refuses every write for as long as it runs, its "array_state"
reads broken wherever it would read clean, and CN28 reports that as `ERROR`.

Two kinds of thing travel in `agent_reply` rather than in the rows:
protocol failures (the CN8 gates, CN22's), and leftovers — the one
per-resource outcome that cannot ride in a row, carried as
`ReplyCodeLeftover` (`architecture.md`, Teardown by sweep, and Live-state
reporting; CN20, CN30). What of the CN's base state a read names under
the shared port rule (`dnagent.md` SH31) travels in both: the port row
reads `ERROR`, and the verdict names it too. And so does an md member
that a cntlr's converge would fail early for its dead leg, put back or
add on a leg that can take it, or remove for a repair (CN12): its group's row
reads `OK`, and a
read's verdict names the member (CN30), unless CN12's in-sync guard
holds over its array, whose row then reads `ERROR` and whose members the
verdict does not name. A broken or inactive array the converge would
assemble again (CN12, The re-assembly) travels in both too: its group's row reads
`ERROR` with its state, and the verdict names the array. So does an
absent array the converge's assembly would start (CN12): its group's row
reads `RES_STATUS_MISSING`, and the verdict names the array; and a forced
start the converge would carry through (CN12, The forced start): the
group's row reads `RES_STATUS_MISSING`, or `ERROR` with the state of an
array that does not run, and the verdict names the group's forced start;
and so does the stop of an array that does not run, which the forced start
begins with: the group's row reads `ERROR` with the array's state, or
`RES_STATUS_MISSING` while it reads clear, and the verdict names the
group's forced start.

### The read-only verdict

CN30. `CheckCn`, `CheckCntlr`, `GetCnInfo` and `GetCntlrInfo` reply the
code of the object's latest observation (`dnagent.md` SH28), which is the
verdict of what made it. A read's (`dnagent.md` SH29) is the read-only
verdict of its scope: `ReplyCodeLeftover` iff that verdict is not clean.
A converge's — a `Syncup*`'s or the startup reconcile's — is the code
its own reply carries, or would carry where
no reply is sent: that of its own sweep, which removes (CN20, CN21), and
for a cntlr also the rows its build left not as wanted (below). The
read-only verdict is the CN21 sweep with the removals left out: the same
attribution, the same comparison against the same wanted set, and nothing
removed or built (CN23). Details and log record are CN20's. A
CN's read
lists the node with the node-level sweep's enumeration (CN21). A cntlr's
read takes its verdict's dm, md and nvme listings from its reading
(CN28), save CN10's cut test, which reads the group's array in an md walk
of its own (`otherMemberInSync`): the dm devices
and their numbers from its `dmsetup info` listing, a `dmsetup table`
listing that did not answer failing the verdict as well; the arrays from
its md walk, under `ListArrays`' strict rule (CN12); and the connections
from its sysfs walk, failing on any entry whose "subsysnqn" read did not
answer. It lists the nvmet tree in configfs itself and, in cut mode, the
debug directory of each subsystem it reads whose list is safe (CN33), and
reads the namespace node and the number of each clone-source connection it
checks against a live dm-clone (CN21). A partial dm listing counts as an
answer here, where the sweep's `dmsetup ls` keeps its strict rule
(`osclient.md`, RunCommand). Reason: only this cntlr's own converges, the
node's `SyncupCn` and the startup reconcile create or remove this cntlr's
devices, and none of them runs during the read, which holds this
cntlr's object lock and the node read lock (CN1); so a device a partial
listing lacks is another cntlr's or a co-hosted dn agent's, which this
verdict never names. A listing partial for another cause can hide a
leftover of this cntlr from one read.

The node-level verdict of a CN's read also names what of the CN's base
state (CN5) the read's own probe read wrong in a way a `SyncupCn` would
cure: of the node's nvmet port, a missing port directory or ANA group, an
ANA group in a state other than its fixed one, and a transport attribute
that differs while no subsystem is linked to the port, under the rule both
roles share (`dnagent.md` SH31); and, beside the base state, the write
cache loop device while the agent's last look, make or table load of it
failed and the retry wait has
passed (CN15, `wcacheRedrive`). That rule also says how each is
rendered, why a probe that did not answer and a transport attribute that
differs while a subsystem is linked name nothing, and why neither the
`SyncupCn` reply nor the observation a converge stores carries them.

A cntlr's verdict, on a converge and on a read alike, also names each row of
the pass, of a dm device or nvmet object the cntlr's converge builds from
devices of its own node, that is not as the desired state wants it while
every row it is built on reads `RES_STATUS_OK` (`cntlrRowVerdict`;
`dnagent.md` SH31): the concats over their groups' arrays, the thin pools
over their concats, the thin volumes over their pools, the td's dm-error,
the raid0s over their thin volumes, the ns-devs over the device their
backing names, the subsystems, the namespaces over their ns-dev and
subsystem, and a transfer's dm-linear — over its origin's raid0 where the
transfer is served (`xferServed`, CN17), over nothing where its device is an
error table — its subsystem and its namespace over both; and, by tests of
their own (below), the leg wrappers, the `RedundNone` groups' dm-linears and
the dm-clones. It names a row that reads `RES_STATUS_MISSING` with no reason
as "absent", and one that reads `RES_STATUS_ERROR`, or `RES_STATUS_OK` with
`RES_REASON_DIFFERS` (a namespace that serves and whose ANA group differs,
or a thin pool short of its metadata device or holding a metadata snapshot,
CN13), as "differs", a subsystem's whose nvmet connections could not be
read, or that a lockdown the lockdown file shows keeps from being ended
(CN33), among them, and a subsystem's that reads
`RES_STATUS_PENDING`, a stray connection still there (CN33), as
"pending". It names no row the level suppresses, no
`RES_STATUS_PROVISIONING` row, no thin row a converge marks
`RES_REASON_THIN_ID_LOST` or `RES_REASON_THIN_ID_NOT_ADOPTED` (CN14), no
pool row that reads needs_check, failed or damaged metadata
(`RES_REASON_POOL_NEEDS_CHECK`, `RES_REASON_POOL_FAILED`,
`RES_REASON_POOL_META_DAMAGED`, CN13), no subsystem whose link fails because the
node's port is not there ("the port is not there", which the CN's verdict
names), no subsystem of a shared NQN (CN16, A shared NQN), no concat the
agent refuses to shrink, and no row of a transfer
whose origin the request no longer names: no converge of the cntlr cures
those, save a new volume refused because its header read failed: a later
converge reads the headers again and can then build it (CN14), and a read
names that volume absent, so the worker's re-send runs the header read again
every second round at most, not on every round. A read also names, as
"absent", the pool of a slice whose check of its metadata ended without a
pass and may run again, its pause over, and that of a slice whose metadata
reads damaged once its mark reads gone (`nameThinChecksDue`, CN13, The
needs-check mark), a name only a read gives, as the run ends in the
background and the mark goes outside any pass: the converge the re-send
brings runs the check again, or loads the pool. It also names, under
`agent.LeftoverKindMdMember`, the member of a leg the converge would copy
again (`recopyDue`, CN12, The recopy), a name only a read gives, as the
leg's side comes to serve it alone outside any pass, at the old side's
disk node's syncup. Nor does
it name the rows of
a snapshot not yet created while a slice that is not deferred lacks its thin
device, or the read of one does not answer (`snapsLackingADevice`): a
converge then runs CN14's pre-pass, which suspends the origin to make the
missing ids, so a re-send on every round that a create fails would stall the
origin's host IO on every round. A read names the snapshot itself instead,
while the pre-pass would send a message (CN14, `snapshotDue`), a name only a
read gives, so a create that keeps failing brings a converge every second
round at most. A re-send the cntlr gets for another of its rows runs that
pre-pass all the same. For a snapshot whose devices are all there the
pre-pass sends no message and suspends nothing, and its rows are named like
any other's. A converge leaves the cut's error rows unnamed too, a
subsystem whose nvmet connections cannot be read or that a lockdown the
lockdown file shows keeps from being ended (`cutErrorRow`, CN33), a name only a read gives: a
converge would only meet the same fact again, and a re-send on every round
would cancel every read, so no round would count toward the failover the
error row should bring. A concat the agent refuses to shrink reads the refusal on both
channels. A read cannot tell a thin id the pool has lost from a volume not
built yet, and names the volume (Known limits). Reason for the rows it is
built on: a stack over a group whose array does not run waits for that
array, which the names of an absent array to start, of a broken array to
assemble again and of a forced start (below) cover, and the member rules
once it runs; and over a broken layer of its own only that layer is named,
the lowest, whose converge builds the rest. Reason for leaving out the rest
of the legs', groups' and clones' rows, the paths and the arrays: their
state rests on a remote end, and a new syncup does not cure a disk node that
is gone; the rules below name what a converge can do for them. A converge's
own code names these rows from its build, so a step whose command failed or
was cut off by its own deadline (`dnagent.md` SH15), a resume that failed
and an ANA move that failed bring the `SyncupCntlr` again on the next round,
and the read after a converge whose call was cut off names what the converge
left undone.

A leg's wrapper and a `RedundNone` group's dm-linear are named by tests of
their own, which the converge shares, and not by their rows' status, since
those rows also carry what a remote end does — the leg row its prober's or
its transport's verdict (CN11), the group's row the converge's refusal
over a leg that does not serve (CN12) — and read neither the read-only
flag nor, for the wrapper, the head's number. A read names each "absent"
when it is missing and "differs" otherwise, with what differs after it; a
converge names either one when its own create, reload or resume of it
fails, "differs" with the command's error, as its other rows read `ERROR`.
A read names a wrapper while a converge would create, reload or resume it
(`wrapperName`; CN10, The wrapper name): a wanted leg that is not
provisioning, whose subsystem no sweep is disconnecting and whose lookup
answered with every controller's "address" known and a multipath namespace
head, has a wrapper that is missing, is not the leg's whole-size dm-linear
over that head's number, is read-only, or is suspended; the read takes the
lookup the sides with no controller take (below), and the head's number
once for it. A read names a group's dm-linear while a converge would
change it (`linearGroupStep`, CN12): while it is missing, maps another
table or is read-only and its leg serves as the converge would find it
available (`readAvailable`, CN12) — the leg not provisioning, no sweep
disconnecting it, a path both live and optimized, as the member rules
below read it (`legServes`), and the converge's steps up to the wrapper's
taking none — and while it
is suspended on the table it wants and not read-only, whatever its leg.
The converge makes a read-only one writable as it reloads it (CN10, A
read-only device is made writable), so the name is one a converge cures.
The read takes the read-only flag and the numbers as the converge does, so
it names what the converge would change, save where a step only the
converge takes fails first, such as the connect of a side with no
controller, which that side's own name covers (below). A read that did not
answer names neither. A group's dm-linear that is missing, maps another
table or is read-only over a wrapper the converge would change waits for
the wrapper's name, the lowest layer, though the converge that name brings
builds both; one suspended on the table it wants and not read-only is
named whatever its wrapper. Reason: only a converge builds them, and the
worker brings a converge on a code, never on a row, so without the name a
wrapper whose head completed after the converge's wait, or a group a
promotion left unbuilt over a leg that had not flipped yet, reads code
zero; and over a leg a converge cannot use, a name, which a read alone
would give, would bring a `SyncupCntlr` on every second round
(`dnv-worker.md` RW4 step 5) for a converge that changes nothing, so the
name comes with the first read that finds the leg serving.

A clone's dm-clone is named by a test of its own too, which the converge
shares (CN18, The clone names), and not by its row, which reads the
dm-clone's info and status line and no number its table maps, and carries
what the clone's source does. A read names it "absent" when it is missing
and "differs" otherwise, with what differs after it — "table is not the
desired clone target", "suspended" or "hydration not enabled"; a converge
names it when step 3's create, reload or resume, or the enable's message,
fails, "differs" with the command's error. A read names it past CN18's
gate (`cloneDmGate`) — the source ready, the clone meta group's and the
destination raid0's rows `OK`, and the dm-clone's read answered with its
metadata neither read-only nor failed — while the build would act on it
(`cloneDmBuild`): it is missing, suspended, its table is not the one step
3 would load, by its target, its size and its four positional arguments,
or its hydration is off (`cloneDmName`). A read inside the build that did
not answer, of a number step 3 would load among them, names nothing on
either channel. The build reads no read-only flag, so a dm-clone read-only
by the block layer's flag is not named (CN18 step 3). A dm-clone over a
row that is not `OK` waits for that row's own name, or for the group's
rules below, the lowest layer, though the converge that name brings
builds both. A clone meta group whose member reconciliation md refuses on
every converge reads `ERROR` on the converge's row alone, since a read
makes no reconciliation (CN12, CN28), so a read names a dm-clone the build
would change over it, a missing one among them, and each converge that
name brings refuses again, on every second round at most (`dnv-worker.md`
RW4 step 5; Known limits). Reason: only a converge builds the dm-clone,
and without the name a dm-clone left suspended, refused or on an old
source number, or a build a promotion stopped short of its enable, reads
code zero until a new revision; and over a state no converge cures, which
the converge's own reply does not name, a name would bring a `SyncupCntlr`
on every second round (`dnv-worker.md` RW4 step 5) for a converge that
changes nothing.

A cntlr's read-only verdict also names each side its converge would
connect (CN10): each provisioned side of a wanted leg that the leg's
subsystem holds no controller for, as "enumeration failed" with the leg's
subsystem NQN, " at " and the side's address, then "no controller". It
reads them from one lookup of a leg in the read's walk: of every wanted
leg on a standby, and on a primary of a leg with two sides or whose row,
its prober's (CN11), does not read `OK`, since a one-sided leg whose probe
passed has a live path through its one side. A side whose controller goes
after such a probe is named once the leg's next probe has failed. A lookup
that did not answer, or a controller whose address read did not answer,
names none. A standby's leg row reads the same lookup and says so; a
primary's leg row stays its prober's. Reason for a primary's bound: one
with thousands of legs would otherwise read every leg's controllers on
every read. A controller in any state is not named,
since one that is connecting reconnects by itself, and neither is a side
not provisioned, a leg the level suppresses, a leg whose disconnect is in
flight or, on a primary, a side of an md-raid1 group's leg with two sides
whose serving path is down — a down path whose last ANA state was not
inaccessible (CN10, The cut of a migrating leg's path): the converge
connects none of them. The same lookup names, on a primary, each side whose
live path the converge would cut (CN10, The cut of a migrating leg's path),
as "enumeration failed"
with the leg's subsystem NQN, " at " and the side's address, then "path to
cut", so that the worker's re-send brings the converge that cuts it. The
converge's reply carries none of them, as for every condition only a read
names (below).

A cntlr's read-only verdict also names, as "enumeration failed" with "md
check of group" and the group's id, a group whose md check a converge
would start, stop or adopt, while the group's row of the read reads `OK`
(CN12, The md check; `mdCheckDue`), and, as "enumeration failed" with
"snapshot td" and the td's id, a snapshot not yet created whose create
message CN14's pre-pass would send (CN14; `snapshotDue`).

A cntlr's read-only verdict also names each entry of a clone's
`src_tr_conf_list` that CN18 step 1 would connect (CN18, The clone names):
an entry the source's lookup holds no controller for, in any state, as
"enumeration failed" with the source NQN, " at " and the entry's address,
then "no controller", while no sweep's disconnect of the source is in
flight, the lookup answered and every controller's "address" read answered
(`cloneSource.toName`). It reads them from the one lookup of the source the
clone's rows take, for a clone the request builds below
`SP_LEVEL_NO_CLONE` on a primary, whose destination td resolves, that
carries a clone meta group and that is not deferred. The converge's reply
carries none of them. Reason: a source controller the kernel deleted, or
one a sweep's disconnect took while a clone of the source waited for that
disconnect to return (CN18 step 1), comes back only from a converge's
connect, as a leg's side does (above).

A cntlr's read-only verdict also names each md member that its
converge's member reconciliation would fail early (CN12, The early fail):
a `leg_list` member of a wanted group's running array whose leg is dead,
read with the leg's serving as a read reads it (below), while another
member is a copy source read the same way; the converge it brings fails
the member, and once md shows the member faulty the read names it no
more. It also names each md member that its
converge's member reconciliation would put
back or add (CN12): a `leg_list` member of a wanted group's running
array that md has failed and moved out of its slot, or that the array
lacks, on a leg whose leg row reads `OK` (its wrapper there and its last
CN11 probe passed) and whose subsystem has a multipath namespace, every
controller's "address" known and a path both live and optimized, while
another member is a copy source (CN12), its leg read as serving the same
way and its leg row not `ERROR`. It
reads them from the arrays and the leg rows of the read's own probe and,
for each such member whose leg row reads `OK` and for each copy source
it weighs, from a lookup of the leg's subsystem in the read's walk. An open repair's bad leg is not
among the members it would put back or add (CN12), though the early fail
names it as any `leg_list` member, nor is a member the array lacks whose superblock carries
another identity, which CN12's identity check refuses: the read makes that
check as the converge does, so it never names such a member and reports the
same refusal in the group's reading (CN28); a superblock read of that check
that did not answer names the member no more than the refusal does, and the
next read reads again. Beside them it names a repair's members the converge
would change (CN12): a new leg it would add, under the add's conditions
read with the parts of each leg's availability a read can read — the new
leg's own leg row `OK` among them — after the put-back of a new leg md
has failed; a new leg it would remove for an abort; and a bad leg it would
remove once its repair has started in md (CN12). It names no new leg whose
add waits, for its bad leg or for a member that keeps the data, since the
converge it would bring waits again, nor one CN12's take-back check
refuses: the read makes that check as the converge does, reading the
superblocks of the new leg and of the member that keeps the data, so a
refused leg is never named, which would bring a `SyncupCntlr` on every
round for a converge that refuses again, and the read reports in its
repair verdict the same refusal the converge does (CN28), once the new
leg's own leg row reads `OK`, the part of the add's conditions a read tests
in place of the converge's availability. A superblock read of that check that
did not answer names no new leg and reports no refusal; the next read reads
again. It lists each among the leftovers
under a kind of its own (`agent.LeftoverKindMdMember`) by the dm name of
the leg's wrapper; the log record lists it there too. Reason: a converge
must first see the failed member, and neither a drop nor a repair's step
that failed changes the desired state, so no `SyncupCntlr` follows it;
and a retrier of the agent's own beside the verdict would be invisible to
the control plane (below). The
verdict tests the parts of the leg's availability a read can read without
building anything, so no syncup comes to put back or add a member on a
leg whose path is not live and optimized, none in a migration gap, and
one drop costs one `SyncupCntlr`. A repair's removals are named whatever
the leg's path, since md removes a member that holds no place without
any IO to it. A step only the converge takes can still fail, the
connect of a provisioned side that has no controller among them: the leg
is then not available, the member stays out, and the verdict names it
again on every read (Known limits). The `SyncupCntlr` reply does not name
them: its converge has just tried to put them back, and its group row
says how that went. Nor does the observation a converge of the cntlr
stores, so a member still out shows again on the next read. A member md
keeps failing while its leg's probe passes is named again after each
failure (Known limits). It names no member of a group whose row CN12's
in-sync guard turns `ERROR` (CN28). Reason: the converge would leave
that array as it is, so a name would bring a `SyncupCntlr` on every
round for a converge that refuses again; the first read that finds the
guard let go names the group's members again.

A cntlr's read-only verdict also names each broken or inactive array its
converge would assemble again (CN12, The re-assembly), under a kind of its
own (`agent.LeftoverKindMdBroken`) by the array's node: one that reads
broken or inactive,
with no forced-start mark in its group's record and the group's
`operator_in_charge` flag clear, that no device holds open and whose
members' reading is clear, each member's leg read as serving as above.
The read reads each member's superblock for it, as the converge does, so
it names no array whose re-assembly the converge would refuse by what a
read can see,
which would bring a `SyncupCntlr` on every round; a read of the holders
or of a superblock that did not answer names nothing, and the next read
reads again. A step only the converge takes, the connect of a provisioned
side that has no controller, can still fail; the converge then reads the
leg not available and refuses an array the read names, on every read, as
for a member it would put back (Known limits). The group's row stays
`ERROR` with the array's state.
Reason: nothing else brings the converge once the reading turns clear
while the array's legs serve, since a broken array changes no desired
state.

A cntlr's read-only verdict also names each absent array its converge's
assembly would start (CN12), under a kind of its own
(`agent.LeftoverKindMdAbsent`) by the group's row name: a wanted
`RedundMdRaid1` group that is not deferred, whose mark no converge of the
held request acts on — none stands, or the request does not count as
delivered, whose converge, the startup reconcile's, drops the marks and
assembles as with none — and whose array the md walk
finds absent, while CN12's
case selection (`planAssembly`), run over the members the read finds
available as for a group's dm-linear above (`readAvailable`) — each leg
not provisioning, no sweep disconnecting it, its lookup answering, the
converge's steps up to its wrapper's taking none, and a path both live
and optimized — decides a create, or an assembly that mdadm's degraded
gate lets start (CN12, `mdadmStarts`). The read reads each such
member's superblock, and for a create asks whether the name is in use,
as the converge does; a read of either that did not answer names nothing,
and the next read reads again.
So it names nothing for a refusal that lasts: a member not available, two
identities, a group whose array has run with no member that carries a
superblock, a name another array holds, a start mdadm refuses by its
degraded gate, a member whose bad-block list the kernel refuses among
them; the states the gate does not read are in Known limits. A wrapper
the converge would change is the wrapper's own name (above), and no
superblock is read through it; the converge that name brings mends the
wrapper and then starts the array. A step only the converge takes can still
fail, the connect of a provisioned side that has no controller among
them; the converge then reads the leg not available, and its case
selection without that leg can refuse what the read named, on every
second round, as for a member it would put back (Known limits). The
group's row stays `RES_STATUS_MISSING`.
Reason: the worker brings a converge on a code, never on a row, so
without the name a promotion that came before the sides' ANA flips, a lone
survivor whose degraded start mdadm refused until its peer came back, or a
grow's new group whose leg was late reads code zero once its members
serve; and over members a converge cannot use, a name would bring a
`SyncupCntlr` on every second round for a converge that changes nothing.
Under a mark of a request that does not count as delivered the name stands
beside the stored mark's (below), which brings the same re-send; the
`SyncupCntlr` the worker re-sends counts as delivered, so its converge acts
on the mark if the request still carries it, and assembles as without one
if the worker has cleared it.

A cntlr's read-only verdict also names the forced start of each group whose
mark the converge would carry through to its zeroes and its assembly (CN12,
The forced start), rendered as CN20 renders an enumeration that did not
answer, the group named and, after it, that no array of the group runs and
the leg a converge starts it from; the log record lists it among its
failures. That is a wanted `RedundMdRaid1` group that is not deferred, whose
mark stands in a request that counts as delivered (CN8), the only mark a
converge acts on, and no array of which runs; an array of the group that is
there holds no member that is not a leg wrapper of this pool and its holders
listing shows no device above it; and the forced start's checks
(`planForcedStart`), run over the members the read finds available as for an
absent array, hold. Where all of that holds but the checks, and an array of
the group is there, the verdict names, by the same name, the stop the
forced start begins with (CN12 step 1), the array's node after the group,
that it does not run and that a converge stops it; a converge that reads
the array not running stops it before any check, so the read after that
converge finds no array of the group and names nothing until the checks
hold. A read of the holders that did not answer
names nothing, and so does a read of a superblock that did not answer while
no array of the group is there; the next read reads again. So it names
nothing for a member that is no leg of this pool, a device above that holds
the array, or an array that reads running, where the mark waits, and, with
no array of the group there, nothing for a refusal that lasts — a named leg
that is no full member, carries a bad-block list under a mark that does not
pass it, is a new leg of the open repair that carries one under a mark that
does not pass `COPY_TARGET`, or is older than a member the start would zero,
or than the open repair's bad leg while it serves, under a mark that does
not pass that — nor while the named leg or a member the start would
zero is not available, a kept new leg still provisioning among them (the
open repair's bad leg is not waited for, and is compared only when it
serves: CN12 step 3); a process that holds the
array open shows in no holders listing, and a stop it refuses is in Known
limits. Reason: as for the absent array, and a read cannot act on a mark,
while a group whose array does not run changes no desired state. Reason for
the stop's name: md moves a broken array between broken and running states
while it retries a copy whose only source is dead, so the converge a mark
brings can read the array running and leave the mark waiting, and while the
named leg is dead the checks do not hold; the name brings the stop before
that leg is back (CN12 step 1), at the cost of one converge for each read
that finds the array not running until a converge stops it.

A cntlr's read-only verdict also names each forced-start mark of the
request the agent holds while that request does not count as delivered
(CN8), on each group a converge would build that is not
deferred (CN12), rendered as CN20 renders an enumeration that did not
answer, the group named and the cause after it; the log record lists it
among its failures. Reason: a converge of such a request acts on no mark
(CN12), a request the startup reconcile loaded can be at the revision the
worker wants, unless the mark has been cleared since, and a read names
no forced start of such a request (above), nor the absent array where the
plain assembly is refused, the case a mark is for, so without the
name a mark that stands would wait for the next revision. The
`SyncupCntlr` the worker then sends, once its save holds, makes the
request the agent holds count as delivered, and the reads after it name
the mark no more.

No verdict is carried over: each read and each converge that takes one
computes its own, which is kept only as the code of the object's
observation, until the next read or converge stores another; nothing else
remembers it and no pass reads it. That is the whole retry mechanism for a
leftover and it is deliberately the only one: a leftover that has since
gone stops being reported once a later read or converge stores its absence;
one that is still there is named again by the next read, whose
observation's code is then non-zero, and by each converge whose own
removing sweep names it; and on each round that answers from an observation
that names it and is not too old (`dnv-worker.md` HL7), the worker's
"re-sync while the code is non-zero" rule (`dnv-worker.md` RW4) re-issues
the `Syncup*` that sweeps again. A converge's observation carries what its
own removing sweep names and, for a cntlr, the rows of its build the row
rule above names, so what only a read's verdict names — a connection whose
subsystem directory is left with no controller (CN21), a side or a clone
source's entry with no controller the converge would connect, a side whose
live path the converge would cut, a leg wrapper, a `RedundNone` group's
dm-linear or a dm-clone that a converge would create, reload, resume or
finish where the last converge stopped short of that step, an md member to
fail early, put back, add or remove, a broken or inactive array to
assemble again, an absent array to start, a forced start to carry through or its stop to
make, an md check to start, stop or adopt, an uncreated snapshot to
message, a piece of the base state and a stored forced-start mark (all
above) — brings by itself the
`Syncup*` on every second round at most (`dnv-worker.md` RW4 step 5, and
RW5 for the subsystem directory) while the agent accepts it; while the
agent's saves fail, the `Syncup*` is refused and stores no observation, so
each round brings it (`dnagent.md` SH5, SH28). No agent-side loop exists
for leftovers, nor for a build step a converge left undone (CN10, No
converge in the background), because a second retrier for something the
worker already re-drives would be invisible to the control plane. A sweep's
`nvme disconnect` completes off the pass (CN10's disconnect registry),
where the next read or pass finds it gone; one that failed is issued again
by the next pass that still finds the controller. A restart is covered by
the same path: whatever the startup reconcile could not remove is named by
the observation it stores, from which the `Check*` rounds of the object
that owns it answer until a read or converge stores another (CN2). On the
`Get*Info` side the code is carried but read by nobody — the gateway's
inspects pass those replies through and by `gateway.md` AG3 do not apply
the `AgentReply` convention to them — so the operator-visible form of a
leftover is the worker's log and the `Syncup*` reply's details.

**Each scope answers for its own leftovers.** A cn's verdict is the
node-level one — the sps whose pointer has left its list, plus the
unowned objects and the base state above that a `SyncupCn` would build
or rewrite — and a cntlr's is that cntlr's sp alone, apart from the
sp-less clone-source connections below. Neither reports the other's sp
chain, because each drives its own `Syncup*`: reporting a cntlr's chain
leftover on `CheckCn` would re-issue a `SyncupCn` that builds no chain
for that sp at all (CN21: an sp in the pointer list gets none). One kind
of object both verdicts can name: an unowned clone-source connection to
one of our cluster's transfers (CN21). It belongs to no sp at all, so both scopes enumerate it
node-wide (CN21), the cntlr-level L5 set being the same set the
node-level pass uses: our cluster's transfer connections that no stored
cntlr names as a clone's `src_nqn` and no live dm-clone table maps. Such
an NQN is therefore reported by `CheckCn` and by every
`CheckCntlr` of this node until it goes, and re-driven by both
`SyncupCn` and each cntlr's `SyncupCntlr` — one round of work more than
the minimum, and never a round less, which is the safe direction for a
verdict whose only job is to make somebody try again. A clone source
under any other NQN only the node-level verdict names, once CN21 reads it
ours and unowned. A cntlr whose stored
conf the gate refuses has no verdict either — it converged nothing and
enumerated nothing, and naming objects this agent is not allowed to remove
would be a leftover report no `Syncup*` could ever clear; what its read
stores instead is CN23's.

## Known limits

* The cut of a migrating leg's path (CN10) leaves three cases. A
  destination that dies inside the migration's gap, while both paths read
  inaccessible, leaves a down path whose last ANA state is inaccessible,
  so the connect test (`sidesToConnect`) does not keep the source's path
  out: each converge connects the source again, and the converge or the
  path watcher cuts it again, until the destination returns or the
  migration ends. A serving path whose
  controller the kernel deleted, a reconnect refused with do-not-retry,
  beside a live inaccessible path is no down path, so nothing is cut and a
  write waits until a converge's connect gets the serving side back or leg
  repair ends the migration (`dnv-worker.md` AR8), which it does not after
  a cutover whose copy is not whole. And a gap long enough
  for an IO the primary had in flight on the source to time out resets the
  source's controller to "connecting", so the destination's path is cut; as
  in the first case, a source path that last read inaccessible does not
  keep the destination's path out, so each converge connects it again and
  the cut follows, until the source reconnects, the destination's last
  step ends the gap, or the migration ends; md then copies the member
  back.
* Over a slice's pool that reads needs_check, the verdict names no thin row
  (CN13, CN30): a thin volume of a created td that was there and is gone,
  removed by hand say, reads `RES_STATUS_MISSING` and is built again only
  by a converge something else brings — the next revision's or a re-send
  for another row — though dm-thin would open it on the
  read-only pool, or by a failover, which the pool row's own error, the
  cntlr's fault, brings (`dnv-worker.md` HL2), and whose new primary
  checks the metadata and loads the pool, then builds the volume (The
  needs-check mark). Naming such
  rows would re-send the `SyncupCntlr` on every round for a td not yet
  created there, whose `create_thin` the read-only pool refuses each time.
* A slice's pool that an operator's `blockdev --setro` made read-only, by
  the block layer's flag alone, leaves a snapshot not yet created on it
  unnamed (CN14, A read names an uncreated snapshot while the pre-pass
  would message): the read tests the pool device's flag and withholds the
  name, and no read names the pool, whose row does not read the flag
  (CN28), while a converge would reload the pool, clear the flag (CN10, A
  read-only device is made writable) and send the message. The snapshot
  is created by the next converge something else brings — a new
  revision's, or a re-send for another of the cntlr's names. dnv never
  makes a device read-only ([D11]), so only an operator's step makes this
  state, and `blockdev --setrw` by hand ends it: the next read names the
  snapshot.
* A superblock read of a member whose disk node stalls while the leg's
  path stays live and optimized waits without limit (CN12, The superblock
  read; `osclient.md`, ReadBlockDirect): a converge's assembly, forced
  start, take-back check, identity check or re-assembly then holds the
  node read lock and the cntlr's object lock for as long as the stall,
  and a background read whose verdict makes the same checks holds the same
  two locks for as long (CN1), so a stalled read blocks every converge of
  the node as a stalled converge does; the read's cancel (`dnagent.md`
  SH30) cannot end the read either. A read through a path that stops
  serving after the test that found it serving, its export turned
  inaccessible by a fence or a cutover, can wait the same way while a path
  of the leg stays live and none can serve (CN12, Nothing in the agent runs
  mdadm --detail): a converge tests its legs once
  for the whole pass, and a cntlr's read tests each member it would read
  with a lookup of its own just before its group's superblock reads
  (`readAvailable`, CN28), so the window is that group's own reads. CN31's
  inspect takes its member reads out of the locks and ends at its
  deadline, but each read it leaves behind keeps one `OsClient` slot
  until the IO ends, so repeated inspects of a stalled leg each hold one
  more slot.
* A member md keeps failing while its leg's probe passes is put back again
  after every failure: md fails a member with the failfast flag on any read
  error from it outside md's own check (CN12, The md check), so one bad
  sector outside the health block is enough, while the CN11 probe, which
  reads the health block alone, passes, and the leg can take the member
  back, unless CN12's in-sync guard holds over its array. Each failure then
  costs one `SyncupCntlr` and one converge of the cntlr, which holds the
  cntlr's reads off while it runs (CN1), and a resync of what md's bitmap
  marks. Nothing limits how often, since a limit would need the agent to
  remember past attempts (`architecture.md`, Teardown by sweep); it shows
  as the agent's leftover record naming the same member after each failure,
  each followed by the worker's re-sent `SyncupCntlr` (`log.md`,
  Leftovers). It lasts until an md check of the group (CN12, The md check;
  `dnv-worker.md` AR16) reaches the sector before a host read fails the
  member again — a member failure stops the check, and the next starts from
  the array's start — and rewrites the sector from the other member: a
  sector whose rewrite lands is healed, and one whose rewrite fails becomes
  a bad-block range on the member, which the group's reading counts, so leg
  repair then replaces the leg while another leg is clean of ranges. Until
  that check the leg repair does not act on it, since the leg's row reads
  `OK` (`dnv-worker.md` AR8). An operator's repair cannot act on it before
  the check or after it: it refuses a bad leg with no health epoch, the
  waiver for bad-block ranges being the worker's alone (`dnv-worker.md`
  AR8), and points the operator to a migration of the leg's side instead
  or, in a pool stored with a data block over the block's bound, which
  refuses every migration, to a move of the pool's volumes to a new pool
  (`architecture.md`, Repairs; Common validation). In a cluster whose check
  is off it lasts for good.
* A primary leg that has no prober yet — after a restart or a promotion,
  or a new leg — whose step fails, on a pass whose read of the leg's
  wrapper does not answer either, gets no prober (CN11), and no read names
  such a leg: its row reads `PENDING`, which sets no health epoch, and the
  early fail does not count it, until a converge something else brings —
  a new revision, or a re-send for another of the cntlr's names. A leg
  whose prober runs keeps it. It needs two reads that do not answer in one
  pass, the leg's lookup or its head number's and then its wrapper's, as
  on a node whose reads stall.
* The leg probe reports failed or stalled, never slow: the CN11 probe reads
  `ERROR` on an attempt that fails or on one in flight longer than
  `CnLegProbeStallSeconds`, `PENDING` before its first attempt completes,
  and `OK` otherwise, so a leg whose IO completes slowly, inside that
  bound, reads `OK` on every round while md waits on it for every write of
  the group, since a RAID1 write completes only once every member has taken
  it, and no reaction acts: the leg has no health epoch (`dnv-worker.md`
  HL2), so leg repair creates no repair for it (`dnv-worker.md` AR8), and
  an operator's repair refuses a leg with no health epoch. The prober times
  each round and an inspect read shows the last round's times and every
  leg's block counters (CN11, CN23), but no health rule reads them and
  nothing alerts on them; the operator's action is a migration of the leg's
  side (`architecture.md`, Repairs: a healthy leg is moved, not repaired)
  or, in a pool stored with a data block over the block's bound, which
  refuses every migration, a move of the pool's volumes to a new pool
  (`architecture.md`, Common validation; `operations.md`, A pool made
  before the block bound). A standby runs no prober, so its legs show
  counters and no times.
* A member can be named on every read on a leg whose converge fails:
  the verdict tests only the parts of the leg's availability a read can
  read (CN30). A leg with two sides, a migration in flight, whose path
  through one side reads live and optimized while the other provisioned
  side has no controller and refuses a new connect — its controller gone
  after a reconnect refused with DNR, say — has its failed member named
  by every read, and that side too (CN30). Each round that answers from
  such a read then costs one `SyncupCntlr` and one converge, which fails
  the leg at the connect and puts nothing back, on every second round at
  most (`dnv-worker.md` RW4 step 5), until the side connects or leaves the
  leg.
  CN12's in-sync guard meets the same gap: when such a leg
  carries the only member that stays in sync, the converge reads the leg
  not available and refuses to fail the member the group does not keep,
  while a read finds the leg serving, reads the group's row `OK` and names
  a `leg_list` member the array lacks whose leg can take it, so each round
  that answers from such a read brings a converge that refuses again. So
  does a member's copy source on such a leg (CN12): the read counts the
  source and names the member, while the converge, whose leg fails at the
  connect, counts none and adds nothing, or, for the early fail of a member
  whose leg is dead, fails nothing. So does a broken array the read names
  for CN12's re-assembly while one of its members' legs fails at the
  connect: the converge reads that leg not available and leaves the array
  as it is. So do an absent array and a forced start the read names
  (CN30) while a member's leg fails at the connect: the converge's case
  selection or forced start, run without that leg, can refuse or wait
  where the read's went through.
* A leg whose probe rounds hang from the first, with no failed round
  before, never counts as dead (CN11, CN12, The early fail): the round in
  flight past `CnLegProbeStallSeconds` counts once, and a leg needs
  `deadLegRounds` rounds. So the early fail never fails the member of a
  leg whose IO hangs from the start rather than fails, as through a path
  that is live but ANA inaccessible; md does not learn of that leg either,
  until IO to it ends. A failed round followed by one that hangs does make
  the leg dead.
* The dial tests only that an address answers (CN10). A disk node whose
  port answers while its target does not — an nvmet that is stuck — takes
  the `nvme connect` into the kernel, which runs one fabrics connect at a
  time on the machine: the attempt holds its place and that turn until the
  kernel's own timeouts end it, and every other connect of the machine
  waits behind it, the agent's within their places and, outside them, a
  host's and a dn agent's on the same machine. The places count this
  agent's attempts alone, and the dn agent's connect to a migration source
  export dials nothing (`dnagent.md`, Known limits).
* A side whose controller is gone and whose connect keeps failing is named
  on every read (CN30). A side whose disk node dies keeps its controller,
  connecting, since a leg's controller has no controller-loss timeout
  (`dnagent.md` SH20), and is not named, so, past the early fail's name of
  each member md still holds in its place on a leg that turned dead, which
  costs one `SyncupCntlr` and one `mdadm --fail` (CN12, The early fail), and
  past the cut of a migrating leg's live path once its serving side's disk
  node dies, which a read names while another member is in sync and the path
  watcher or the converge that name brings makes with a disconnect (CN10,
  The cut of a migrating leg's path), a dead disk node costs no
  `SyncupCntlr` and no command while the kernel keeps its controller; but
  once the controller is gone — its reconnect refused with DNR, or lost to a
  CN reboot — a side whose disk node is dead or refuses the connect reads
  with no controller, so a round that answers from a read brings one
  `SyncupCntlr` and one converge, every second round at most
  (`dnv-worker.md` RW4 step 5): the converge's failed attempt at the side,
  with the in-pass retries the pass budget allows, or, at a disk node whose
  machine is down, one dial timeout for all its sides together (CN10), and
  the rest of the pass. It lasts until the node answers again, the finish of
  the leg repair (`dnv-worker.md` AR8) retires the leg, or an operator takes
  the leg off the node by a repair or a migration, steps the pool's level to
  `SP_LEVEL_NO_SIDE` or a level past it, where no read names a leg's side
  (CN19, CN30), or deletes the pool (a disk node that still holds a side
  cannot be deleted: `architecture.md`, Disk nodes). The name cannot be left
  out: it is the only way a controller the kernel deleted is connected
  again.
* A killed `--remove` leaves a repair's add half done: an add that runs
  within seconds of the bad leg's side dying can have its `--remove` of
  the bad leg killed at the soft timeout while a superblock write is
  stuck on that member (CN12). The pass reports the group `ERROR` and adds
  no new leg, and the array runs on its other member until the next
  converge: the one the `SyncupCntlr` brings that the worker re-sends once
  a read's verdict names the new leg (CN30). A new leg is not late while
  its group's array runs (CN12), so one that is available while its leg
  row does not read `OK` —
  its probe fails, or has not yet completed — brings no name, and the add
  waits for the next converge that comes: the one the verdict brings once the new leg's row reads `OK`, or
  one for some other reason, such as a revision bump.
* An in-sync guard that holds can move the role: while CN12's in-sync
  guard holds, the group's row reads `ERROR`, on a read as on a converge
  (CN28), which sets the primary's health epoch (`dnv-worker.md` HL2),
  so a guard that holds past the primary-unhealthy threshold lets the
  failover reaction fail the primary over (`dnv-worker.md` AR5). The new
  primary assembles the group from its `leg_list` legs and an open
  repair's new legs (CN12), which leave out the member the guard kept.
* A take-back's events count proves less than it seems within one
  identity: a retired leg that left the array and missed changes the array
  then made, while the array's count passed its own, holds older data and
  no newer, but one that took writes of its own after it left — a leg the
  operator started alone by hand with mdadm, outside dnv — can hold newer
  data with a lower count, and is taken back with no refusal (CN12). A
  forced start gives the array a new identity, so no leg of the old
  history passes the check at all without the repair's force.
* An array created on a kernel of a newer series can be refused by an
  older kernel: from 6.19 on, md records a new array's logical block size
  in bytes of the superblock that earlier kernels read as padding, with no
  feature bit to announce it, and an earlier kernel's check that the
  padding is zero refuses such a superblock, so a failover (`dnv-worker.md`
  AR5) or a cntlr replacement (`dnv-worker.md` AR7) to a controller node on
  the earlier kernel cannot assemble the pool's arrays (CN12) and its
  primary cannot build the pool. Every controller node of a cluster
  therefore runs one kernel series; `introduction.md`, Requirements,
  carries the rule. Read in the kernel's md source, not in the lab.
  `dnv-agent check cn` reports which side of the line a node's md is on, by
  md's parameter of the kernels from 6.19, `check_new_feature`, and warns
  for a kernel without it (`dnagent.md` CM5); it sees one node, so it
  cannot hold the cluster to one series. The
  agent's own superblock read accepts such a superblock, so a cntlr's read
  names the group's absent array (CN30) and each `SyncupCntlr` it brings
  fails the assembly again, one every second round, until the controller
  node runs the series the array was created on.
* A cntlr read's guess of mdadm's assembly (CN12, `mdadmStarts`) reads the
  superblocks, so it parts from mdadm only where a refusal or a start rests
  on what it does not read, or where a node's mdadm keeps another gate than
  the tested one, which the guess models; the md replay of `dnv-agent
  check cn --md-replay` holds the guess to the node's mdadm on a spare
  machine, at the gate's refusals and starts it reaches (`dnagent.md` CM5),
  and the start record names the mdadm a node runs (CN-CM2). Two states
  of the first kind are known. A superblock an
  older kernel series refuses (above) is named, and its name brings a
  `SyncupCntlr` every second round. A replacement member, which only an
  operator's mdadm run makes, is kept by mdadm beside the member of its
  place, and the read, which keeps one member a place, can withhold the
  name of an array mdadm would start; the array then waits for a converge
  something else brings — a revision or a re-send for another name — or
  for the operator, who made the replacement.
* A layer above can keep a forced start from stopping the array: at a
  level that builds thin pools the slice's concat holds a slice's group
  array that does not run open, and at a level that builds clones a
  clone's dm-clone, which serves on or is left as it is over a clone meta
  group that is not ready (CN18), holds that group's array open; so the
  stop the forced start begins with fails on that primary on every pass
  while the mark stands (CN12), until a failover or a cntlr replacement
  (`dnv-worker.md` AR5, AR7) moves the role to a cntlr that holds no array
  of the group, or the level takes the pools, or the clones, away. The
  re-assembly of a broken array meets the same holder (CN12, The
  re-assembly) and leaves such an array as it is, its converge's row naming
  the holders, until the same failover, cntlr replacement or level step.
  The read names neither while the holders listing shows a holder. A
  process that holds the array open shows in no holders listing, and md
  refuses to stop an array that has a personality, as a broken one does,
  while any process holds it open, and an inactive one while a process
  holds it open exclusively; the read then names the forced start, or the
  stop it begins with, or the re-assembly (CN30), and each `SyncupCntlr`
  it brings fails at the stop again, one every second round, until the
  process lets go.
* A mark the primary did not act on stays until the operator withdraws it
  or the array stops: the worker clears only a mark the group's reading
  names as the acted mark (CN28; `dnv-worker.md` AR13), which the agent
  keeps in memory alone, so a mark whose start an agent restart forgot
  stays, so does a mark whose start's stop between its two runs failed,
  which the agent does not name as acted (below), and so does a mark
  written over an array that runs, which the
  gateway lets through when the report it reads shows the group's row
  other than `OK` (`architecture.md`, Repairs, `ForceStartGroup`), as
  while md, retrying a copy whose only source is dead, shows the array
  broken between its reads of write-pending or active, both of which CN12
  counts as running (`cnagent_integtest.md`, Lab facts). While such a mark
  stands the worker creates no repair of the group (`dnv-worker.md` AR8),
  and nothing names it while the array reads running (next); once a read
  reads the array not running, as between md's retries or when they end
  in broken, it names the forced start where its checks pass and the stop
  the start begins with where they do not, and the converge it brings acts
  on the mark when it too reads the array not running; once that converge
  has stopped the array, a named leg older than a member it would zero is
  named by nothing, and a converge refuses it (CN12, CN30).
* A mark over an array that runs waits, and no converge runs for it but
  the one the read's name of the stored mark brings after an agent
  restart, which leaves it waiting (CN8, CN30): a pass that finds the
  array running acts on no mark (CN12), a read names no forced start over
  it (CN30), and the worker clears the mark only from
  a report that shows the start done (`dnv-worker.md` AR13). No report
  shows it while the group's reading names no acted mark (above), while
  the group's row does not read `OK` — as while the in-sync guard holds, a
  member change fails, or the array holds a member that is not a dm device
  (CN12) — or while every leg md holds in sync has a leg row that does not
  read `OK`; the mark then stands until that ends and the clear comes, the
  mark goes another way (`architecture.md`, Repairs, `ForceStartGroup`;
  Repair, Forced start), a read finds the array not running and names the
  forced start, or the cntlr builds the group's array no more (CN12).
  While the CN's store disk refuses writes, the request that clears the
  mark is refused, and the held request counts as delivered no more (CN8),
  so no converge acts on the mark and the reads name it as stored (CN30).
* A copy md ended on bad blocks reads as a full member: when the leg that
  kept the data comes back before its broken array is stopped, md can end
  the copy onto the new leg by recording each region it could not read as
  a bad block on the new leg, and then mark the new leg in sync, its
  superblock showing a place and no copy position (`cnagent_integtest.md`,
  Lab facts). The forced start's superblock read then takes it for a full
  member, and the leg that kept the data carries a bad-block list too, as
  the stop writes one onto it, both with the same change count. The forced
  start refuses a named leg with a list unless the mark passes
  `BAD_BLOCKS`, and passing it drops the list (CN12). That is right for the
  leg that kept the data. While the repair is open the leg md copied onto
  is its new leg, and a named new leg with a list is refused of the kind
  `COPY_TARGET` too (`copyTargetRefusal`), so a mark that names it passes
  both kinds by name. After the repair's finish the leg is a leg of the
  `leg_list` like any other, and so is a leg of the list md re-added
  earlier: when the mark names such a leg and passes the list, the array
  serves the regions md never copied onto it as whatever that leg held
  there, with no error. The leg md copied from holds the
  data, not the new leg it copied onto, and only the operator can tell them
  apart; the override is their choice, which the list's length per member
  in `InspectGrp` shows first. A mark written while the leg that kept the
  data is still dead avoids the case if that leg stays dead until a
  converge has stopped the array: the forced start then stops the broken
  array before that leg is back — a read that finds the array not running
  names that stop until a converge makes it, which can take several check
  rounds while md retries, since a converge that reads the array running
  leaves the mark waiting (CN12 step 1, CN30) — waits for it, and starts
  from it once it is back (CN12, the forced start). The operator's wait for
  no array state before the leg comes back is for this (`operations.md`, A
  group whose in-sync leg died during a copy).
* A stop between the two runs of a forced assembly that fails leaves the
  array running from the named leg under its new identity with the leg's
  bad-block list (CN12, the forced start): the pass ends in the group's
  error and drops the acted mark (CN28), so the worker keeps the mark
  (`dnv-worker.md` AR13), and the next converge, which a read's name of
  the members the array lacks brings (CN30), finds the array running and
  leaves the mark waiting, and its member reconciliation adds the zeroed
  members, onto which md copies the listed regions as bad, as no member in
  sync can be read there; a host's read over such a region fails, though
  the named leg holds its bytes. The way back is the level stepped to the
  one that stops the group arrays and back: the standing mark acts again,
  as no array of the group runs, the stop between its two runs goes
  through, and its second run drops the list. Until then the mark costs
  what any mark over a running array costs (above): leg repair holds the
  group, and a failover acts on it from the named leg on the new primary.
  Four stages of the cn suite start from that state
  (`cnagent_integtest.md`, Cases, repair): the mark kept and the level
  steps, which drop the list; the mark cancelled and the same steps, where
  the plain assembly starts the array from every member with its list and
  the row reads OK, over which the gateway refuses a new mark, as it does
  at the level that stops the group arrays (`architecture.md`, Repairs,
  ForceStartGroup); a new mark given while the row reads ERROR, the one
  state of this sequence in which the gateway takes one, which waits over
  the running array and acts at the step up; and, with the mark cancelled,
  mdadm's own assembly passing force-no-bbl at the level that stops the
  group arrays, then its stop, which drops every member's list, a region md
  never copied onto a member added under the list then read as good
  whatever that member holds there. The operator's steps are
  `operations.md`, A forced start whose stop failed.
* After a forced start, a group whose `leg_list` legs that decide its
  assembly carry two identities stays down at its next assembly (CN12, case
  2): a leg the forced start left as it was, the bad leg of a repair since
  cancelled among them, whose add the identity check refused while the
  array ran, its row reading `RES_REASON_OTHER_IDENTITY`. On every primary
  the group's row reads `ERROR` naming both in each converge's reply and
  `RES_STATUS_MISSING` on a read, and each such leg's row reads
  `RES_REASON_IDENTITY_UNDECIDED` on both channels, since the agent cannot
  tell which identity is current, until the operator acts: a forced start
  from the leg wanted, or a repair whose bad leg is the leg of the identity
  not wanted, which `CreateRepair` takes only with `force_undecided`,
  whatever the leg's health epoch, while the primary's latest report names
  that reason: a report not read, a reply that carries no `CntlrInfo`, as
  from an agent still in its startup pass, or one with no row for the leg
  leaves the record's answer, so a leg with a health epoch is then taken
  with no flag and retired without `keep` (`architecture.md`, Repairs, A
  leg of another identity). Once the wrong leg is repaired away under that
  flag, the array assembles from the other, hosts read its older data and
  write onto it, and going back loses those writes (`operations.md`, A leg
  of another identity that the primary does not add).
* An operator's own empty subsystem on a controller node — one with no
  namespace device, no allowed host and no port link, that no held request
  names — is removed by the node-level sweep once it is older than
  `CnSubsysOrphanGrace`, whatever its model (CN21). The introduction's
  requirements keep such a subsystem off a controller node.
* A clone's bitmap apply takes time that grows with its ranges: its
  create, resume or reload and a build that finds hydration off (CN18 step
  4) and a push of a changed chunk (CN22) apply the whole skip set under
  the cntlr's CN1 locks. The discards run in the agent's own process, one
  open and one ioctl per range with no child process each (`osclient.md`,
  DiscardRanges), but a fragmented source's hundreds of thousands of ranges
  hold the locks for as long as the kernel takes over them, and once the
  ns-devs map the dm-clone (CN18 step 6) they stay paused for as long, so
  the volume's IO waits for the apply (`architecture.md`, Bitmap push
  protocol, The apply pauses the writers). Every apply discards the whole
  fold again, so the pause comes with every push of a changed chunk. A copy
  still in flight when the pause begins holds it for up to the second
  wait's bound, and one that outlasts that bound ends the apply with no
  discard: a pause for nothing, and those regions are copied, until the
  next apply. A cancelled push sends no further range and still waits for
  the one in the kernel. The cntlr's own background read takes its object
  lock too (`dnagent.md` SH11), so it waits out the apply, and the cntlr's
  observation ages with no `SyncupCn` at all; a `SyncupCn` that arrives
  meanwhile waits for the node write lock behind the apply, and no read of
  the node starts until it has run (`dnagent.md` SH10, SH30), so every
  observation of the CN and of its other cntlrs ages as well. Past
  `ObsMaxAgeIntervals` of their intervals the worker counts their rounds as
  missed and sets their health epochs (`dnv-worker.md` HL7), and a
  primary's missed rounds can fail it over (`dnv-worker.md` AR5), so a long
  apply on the primary can fail it over by itself.
* A subsystem whose NQN carries the dnv prefix but decodes to nothing
  stays, with its namespaces, once no held request names it: the sweep
  never attributes such a subsystem unclaimed (CN21; `architecture.md`,
  dm-device kinds), so its namespaces stay enabled on every CN that had
  them, keep their ns-devs open, and that sp's chain stops at the ns-dev
  layer on every pass until an operator removes the subsystem. The
  gateway refuses a subsystem NQN in dnv's namespace (`architecture.md`,
  Common validation), so only a request the gateway did not check, such
  as a hand-written store record or a direct agent call, carries one.
* A transfer whose origin namespace left the request while its thin
  device stayed is named by nothing: the cntlr's verdict leaves out every
  row of a transfer whose origin the request no longer names (CN30), so
  a demotion of its device onto an error table that fails waits, and the
  device stays as it is, until a converge something else brings. The
  gateway refuses to delete or repoint a namespace a transfer names
  (`architecture.md`, Transfers), so only a record written before that
  refusal holds the state.
* A late member is named by nothing while its leg's paths do not serve and
  its controllers stand (CN10, No converge in the background; CN12), but
  for a wrapper a converge would create, reload or resume (CN10, The
  wrapper name), for the live path of a migrating leg whose serving path is
  down, which a read names while another member is in sync and the path
  watcher or the converge cuts (CN10, The cut of a migrating leg's path),
  and for the early fail's one name of a member md still holds in its place
  and does not show faulty (CN12, The early fail), and for the stop a
  forced start that waits for the member begins with, which a read names
  while an array of the group is there, does not run, passes the stop's
  member test and shows no holder, until a converge makes the stop (CN12
  step 1, CN30), so past those it costs no `SyncupCntlr` and no command,
  and nothing in the cn agent ends it either. On members that are
  genuinely dead the worker's leg repair (`dnv-worker.md` AR8) ends it,
  one step per pass of the SP
  (`dnv-worker.md` AR2): for a dead DN, the side-unhealthy threshold, then,
  for each of the SP's `leg_list` legs on that DN, a repair's create, at
  least one pass each. The member stays late with no bound when the leg
  repair creates no repair for it: a `RedundNone` leg (a repair needs an
  md-raid1 group, `architecture.md`, Repairs), a leg with two sides (a
  migration in flight, which a repair refuses as its bad leg; it has no
  available path once the destination's DN is dead, or the source's before
  the destination's path is optimized, `architecture.md`, Migration), a leg
  whose group, a slice's group or a clone meta group alike, has no other
  leg of its `leg_list` free of a health epoch and held in sync in the
  primary's latest report (the healthy-leg test, `dnv-worker.md` AR8), a
  leg of a group whose row in the primary's latest report does not read
  `OK` — its array stopped or broken, or held by the in-sync guard (CN12) —
  since the leg repair creates no repair for such a group (`dnv-worker.md`
  AR8), a leg of a group that has a repair, an open repair's bad leg among
  them while the group's array does not run, since a group has at most one
  repair (`architecture.md`, Repairs), an SP whose reactions are suppressed
  (`dnv-worker.md` AR3), or no DN to place the new leg on. The group then
  runs degraded or stays unbuilt until the DN returns or an operator acts;
  once the leg serves, a read names what a converge would do for it (CN30).
  A side whose controller the kernel deleted costs a converge on every
  second round at most (the item on a side whose controller is gone,
  above).
* A name a converge keeps failing on keeps the cntlr in converges. A row
  both channels name (CN30) — an export step, an ns-dev reload, an ANA move
  or a wrapper create that configfs or dm keeps refusing, a dm-clone create
  the kernel refuses for good, a cut whose stray connection never goes or
  whose write the kernel refuses with no lockdown the lockdown file shows
  (CN33) — brings
  a `SyncupCntlr` on every round
  (`dnv-worker.md` RW4): each cycle is one converge and one interval, the
  cntlr's object lock held for the converge. It is bounded per cntlr: one
  syncup of it in flight at a time, a full interval between two
  (`dnv-worker.md` RW1, RW8), each within its call's deadline; a
  `SyncupCntlr` takes only its own object lock and the node read lock, so
  other cntlrs' reads go on, though they share the node's `OsClient` slots.
  Each re-send cancels the read its round started (`dnagent.md` SH30), so
  no read of the cntlr completes while it lasts, and each round answers
  from the last syncup's observation, which is not new: a primary in that
  state gets no counted round toward its failover (`dnv-worker.md` AR10),
  and the failover on the primary threshold (`dnv-worker.md` AR5) waits for
  missed rounds, for the worker's uncounted stretch of `cntlr_unhealthy`
  (`dnv-worker.md` AR10), or for the operator's disable (`dnv-worker.md`,
  Known limits). A name only a read gives that stands because the converge keeps
  failing where the read's test passes — a clone meta group whose member
  reconciliation md refuses (CN30), a forced start's or a re-assembly's
  stop that a process outside md's holders listing blocks, an absent array
  whose superblock an older kernel series refuses, a member or side of a
  migrating leg whose other side's connect fails, a side whose controller
  is gone and whose connect keeps failing (above), a start or stop of md's
  check that md keeps refusing (CN12, The md check), a snapshot whose
  create message keeps failing (CN14), a thin volume whose thin id the pool
  has lost (below) — brings a converge every second round at most
  (`dnv-worker.md` RW4 step 5), and one read in each cycle completes and
  counts.
* A subsystem that is not safe (CN33) keeps every namespace of it
  inaccessible on that cntlr, save one whose move fails (below), and its own
  row not `OK`. A pending row, or an error of its configfs or port link
  step, is named on both channels and keeps the cntlr's code the leftover
  code on every round, each re-send stepping it again (the entry above); the
  cut's error rows (`cutErrorRow`) are a name only a read gives (CN30), so
  the leftover code comes every second round and one read in each cycle
  completes and counts (below). Its allowed hosts stall on that cntlr
  meanwhile, on a serving primary too. A stray connection that does not go
  after a write the kernel took keeps the row pending: the kernel frees a
  connection's directory only once every request on its queues has
  completed, so this lasts while that host has IO that does not complete, as
  on an ns-dev that stays suspended because its reload keeps failing its
  load (CN16), whose own row reads `ERROR`, or on a leg no path of which can
  serve while one stays live (CN1), and the cut holds on the first converge
  after that IO completes. A pending row sets no health epoch, so nothing
  fails over, and the gateway's status read lists the primary's row with
  its status but starts nothing: the subsystem stays dark on that cntlr
  with no reaction until the connection ends; so does a stray whose write
  the kernel refuses with no lockdown the lockdown file shows. nvmet
  connections that cannot be read, or that a lockdown the lockdown file
  shows keeps from being ended, read `ERROR` instead, a name only a read
  gives (CN30), so the read's rounds count, the error epoch is set and the
  worker fails the primary over where the pool has an enabled standby with
  no health epoch (`dnv-worker.md` HL2, AR5): debugfs unmounted, nvmet
  loaded again from modules without the debug option, which hits every
  subsystem of the node, with a removed host or none, or a lockdown raised
  while the agent runs, read once a stray is listed; a debug directory that
  is not there writes no record of the cut (the `OsClient`'s record of the
  listing is at Debug), and a read's `sweep leftover` record at Info names
  it, with the row's text (`log.md`, Leftovers). The way out follows the
  cause: mount debugfs again, or load an nvmet built with the option again;
  under a lockdown the lockdown file shows, a restart of the agent refuses
  to start, or with `--ignore-host-disconnection` starts it without the cut;
  a lockdown on a node without securityfs, or a stray connection that does
  not go after a write the kernel took, gives the start check no cause, so a
  restart cuts again and the flag changes nothing. For the stray connection,
  the state lasts until that connection ends. For the lockdown, the pending
  row lasts until the connection ends, as by the host's disconnect, or until
  securityfs is mounted at /sys/kernel/security, whose lockdown file then
  shows it: the next converge or read reads the row `ERROR`, and a restart
  refuses to start or, with the flag, starts without the cut, as for a
  lockdown the file shows; or until a reboot without the lockdown. Meanwhile
  the operator's disable of that cntlr moves the pool's primary to an
  enabled standby with no health epoch, where the pool has one
  (`dnv-worker.md` AR5).
* A move to inaccessible of an unsafe subsystem's namespace that fails, or
  whose group does not read back inaccessible, is logged and leaves the
  namespace in its group (CN33). Its device step puts no data under it, the
  device kept where it was or parked; the device's row reads `ERROR` and is
  named only where the step would create the device or load another table on
  it but the park or the read-only wrap, or where CN18's hold keeps the
  ns-dev off the table the rules select, while a device already on what the
  rules select, which the step may resume or make writable, or one the step
  parks or wraps read-only, reads by its own rules and the subsystem's row
  brings the re-send that tries the move again. A serving primary's
  namespace, already over its data, keeps serving it, to a removed host
  still connected too, until a re-send cuts that host or moves the
  namespace. The read-only level's error-writes table still goes over the
  device the ns-dev maps, which takes writes away from every host, the
  removed one included, and moves no data under the namespace. Once that
  level is lowered, the ns-dev step still loads no table on the device but
  the park or that wrap, so it leaves the wrap in place while the subsystem
  is not safe and the move fails: the ns-dev's row reads `ERROR` "not
  moved", and every host keeps failing its writes until a move holds or the
  subsystem is safe.
* A host the desired state takes off a list keeps being served what it was
  being served, on a serving primary, until the converge that steps the
  subsystem's list and cut ends its connection; that converge's ns-dev
  loop and the transfer's device step come after them (CN9, CN33).
* A host whose connect passed nvmet's check of the allowed hosts before the
  list step took it off, and whose connection shows in the subsystem's debug
  directory only after the cut's last listing, is served by that converge:
  nvmet makes the directory after its check, not under one lock with it, so
  the cut's last listing misses it and the cut holds, the subsystem is safe,
  the build's last loops move its namespaces as CN16 and CN17 select,
  optimized included, and the converge's subsystem row reads `OK`, the row a
  CSI detach's wait and an attach's wait read (`csi.md` CSI10), which then
  end with that host still connected (CN33). The host is served until the
  next converge cuts it. After an attach, that is the converge of the
  attach's own write: its list step lets the attach's node in, and its cut,
  right after that step and before its ns-dev loop, ends the host's
  connection, so the two are let in together only for that cut's wait. With
  no later change of the pool, it is the converge of the worker's re-send,
  once the next read lists the connection.
* A transfer whose origin is gone has no list step and counts as safe
  (CN17, CN33), its device demoted onto an error table. Where that demotion
  fails, the device still maps the departed td's raid0 and the transfer
  namespace keeps the group it had, while a host the same request took off
  the transfer is still linked and admitted: that host reads and writes
  the departed volume's data until a pass whose demotion holds.
* The cut's wait is one budget for the pass (`CnStrayCutPassBudget`).
  Once a pass's earlier cuts have spent it, a later subsystem's cut ends
  right after its write, with no listing after it, and a stray connection
  takes about 10 ms to go after its write, so that subsystem reads pending
  and stays dark for the pass, its allowed hosts with it; the next
  converge, which the pending name brings, cuts again with a budget of its
  own.
* The cut writes "fatal" by the connection's directory name (CN33). It
  reads the connection's host again just before each write and writes a
  second time to a pair it already wrote only while that connection's
  state reads neither "fatal" nor nothing — a new connection its host has
  enabled, or a written one its host enabled after the write — so what
  remains is the gap between that read and the write,
  which includes the wait for an `OsClient` slot. A
  stray connection that ends in that gap, on its own or as the end of the
  cut's own earlier write, can leave its cntlid to an allowed host's new
  connection, which the write then ends; that host connects again after
  about 12 s, and its IO waits meanwhile, while the write's log record
  names the stray host, not the host it ended. The agent's reads and
  writes go by path, so none ties the write to the connection the read
  saw.
* A promotion that outruns the sides' ANA flips pauses its hosts until a
  later converge builds the stack: the promotion's own converge reads its legs
  before the sides' ANA flips have reached this CN's sysfs (CN12), so its
  late members keep the stack from being built: no pool is built over an
  md group with no available leg, or one md refuses to start from the
  legs that are, nor over a `RedundNone` group whose leg is late (CN12),
  and the ns-dev cannot be put on the raid0 (CN16 rule 6); it stays on the td's
  `CnErrorName`, the standby table of rule 2. Its namespaces stay
  inaccessible and a host's IO waits, the IO it queued while no path
  served included (CN16), and a transfer of the pool waits the same way
  (CN17). The ns-dev row reads `ERROR`, which sets the health epoch, and
  the namespace row `OK` (CN28). The first converge after those flips have
  reached this CN builds the stack, puts the ns-devs on the raid0 and moves
  the namespaces to optimized (`architecture.md`, Failover): the
  converge of the `SyncupCntlr` the worker re-sends once a read names the
  group's absent array or a `RedundNone` group's dm-linear (CN12, CN30;
  `dnv-worker.md` RW4). So the pause runs past the demotion hold by the
  fence round's wait, when one runs (`dnv-worker.md` RW24), the
  sides-first hold's wait (`dnv-worker.md` RW14), the promotion's own
  converge, the rounds until a read that starts after the flips has run
  and a round answers from it, up to about two `cntlr_interval`s and that
  read, and the converge that round's re-send brings; each converge, and
  the read, grow with the slice count. No worker that drives the pool, as
  in a handoff between owners, means no re-send: the stack waits for the
  next owner's first round (next). An assembly of a RAID1 group that the
  bound of an array build (`MdBuildTimeout`) ends after mdadm has added a
  member and before it has started the array builds no stack in that
  pass: md holds the array inactive with the members added, which the same
  pass stops and a read names (CN12, CN30), so the pause lasts another
  round and converge (`architecture.md`, Known limits, A promotion that
  outruns its sides can leave a group's array inactive).
* The cn agent converges only in a `SyncupCntlr` and in the startup
  reconcile (CN10, No converge in the background), so while no worker
  drives the pool — a handoff between owners (`dnv-worker.md` VW7) — a
  promotion's stack that its own converge left unbuilt, a late member's
  put-back, a forced start or a clone build waits for the next owner's
  first rounds, whose reads name them (CN30), short of an agent restart,
  whose startup reconcile converges each cntlr from the request in its
  file (CN2) and acts on no forced-start mark (CN8).
* A namespace that waits on a cause no read names — a pool that reads
  needs_check or failed, an assembly md refuses as the read's guess of
  mdadm does (CN12), a dm-clone whose metadata is read-only or failed —
  costs no converge while it waits, and waits until an operator acts, a
  new revision brings a converge (CN16, CN30) or, for a start mdadm
  refused while a peer was away, the peer serves again and a read names
  the absent array (CN12, CN30). A cause a read
  names and the converge keeps failing on, such as a thin pool whose
  create keeps failing, a snapshot whose create message keeps failing
  (CN14: one origin suspension every second round at most) or a lost thin
  id, costs re-sends instead (the items on a name
  a converge keeps failing on, above, and on a lost thin id, below).
  A thin pool that cannot be built, a lost thin id
  and an assembly that md refuses for a slice's group leave the td's raid0
  unbuilt, whose row reads `ERROR`, as the ns-dev row of a namespace on
  CN16 rule 6 does too; a dm-clone whose metadata is read-only or failed
  reads `ERROR` on its own `clone_id_to_dm_clone` row (CN18). Each of those
  rows sets the health epoch (`dnv-worker.md` HL2, AR5). An assembly that md refuses for a clone meta group reads `ERROR` on
  the group's own row in the reply of every converge (CN12); a background
  read in between (`dnagent.md` SH29) reads that row `ERROR` too when md
  left the array inactive, but `MISSING` when md left no array (CN28), and
  such a reply, when no other row reads `ERROR`, clears the epoch until the
  next converge's reply sets it again (`dnv-worker.md` HL3). The hosts wait
  with no time limit until the cause goes or an operator ends the wait by
  disabling the cntlr, by a level step or by a delete.
* A clone build that keeps failing reads the same on every report, and
  only some ways of failing set a health epoch: CN16 keeps a clone's td
  parked, and its namespaces inaccessible, while its dm-clone does not
  serve (rule 5). A CN18 step that stopped the build before the dm-clone
  serves is run again by the next converge of the cntlr: the one a name
  brings (CN18, The clone names; CN30), or one that comes for another
  reason (below). What keeps failing
  may leave the dm-clone up with hydration off — a refused enable, a
  `dmsetup create` killed after its ioctl ran — and its row then reads
  `RES_STATUS_ERROR` "hydration not enabled" on every converge and every
  read (CN18's shared rule), so the primary's health epoch stays set —
  what that costs in failovers is `dnv-worker.md`, Known limits — while a
  host waits on the namespace, which stays inaccessible for as long as
  the build keeps failing (CN16). A resume, or a reload whose load fails,
  that keeps failing leaves the dm-clone suspended, and its row reads
  `RES_STATUS_ERROR` "suspended" on both channels, which sets the health
  epoch the same way, and CN16, which reads no suspend bit, parks none of
  its ns-devs for it (CN18). With the
  dm-clone gone between converges
  (a refused create), `clone_id_to_dm_clone` reads `RES_STATUS_MISSING`,
  which sets none, and `ns_id_to_dm_linear` reads `OK` over the park,
  because a dm-clone confirmed absent does not serve (CN16 rule 5,
  `nsDevNow`), so a build that keeps failing that way sets no health
  epoch while a host waits on the namespace; a status read that keeps not
  answering leaves its rows `RES_STATUS_ERROR`; and a source fault reads
  `RES_STATUS_MISSING` in `clone_id_to_target`, which sets no health epoch
  (the item "A fault of a clone's source", below). A
  cntlr's read names the dm-clone while the build would change it (CN18,
  The clone names; CN30), and the worker's re-send re-runs the build on
  that name; nothing else does unless the cntlr is converged for another
  reason (a revision bump, another non-zero reply code, an agent restart).
  A step 3 create, reload or resume, or an enable, that keeps failing is
  named by the converge's own reply too, so it brings a `SyncupCntlr` on
  every round (`dnv-worker.md` RW4), and no read completes in between
  (`dnagent.md` SH30), at the cost the worker's Known limits give for every
  lasting leftover. A clone meta group whose
  member reconciliation md refuses on every converge reads `OK` in a read,
  which makes no reconciliation, so the read names a dm-clone the build
  would change over it, a missing one among them, and the converge of each
  re-send refuses again, on every second round at most (`dnv-worker.md`
  RW4 step 5), until the reconciliation goes through or an operator acts.
* A dm-clone whose metadata is read-only or failed stays so. dm-clone
  leaves read-write mode when an operation on its metadata device — the
  clone meta group — fails, and nothing the agent does takes it back: the
  build leaves it as it is (CN18 step 2), its row reads `RES_STATUS_ERROR`
  naming the mode, which sets the primary's health epoch, and CN16 parks
  its namespaces, whose hosts wait, as over a slice whose array is broken.
  A new primary that assembles the group creates a dm-clone of its own
  over the metadata the group holds (CN18 step 3), so the role's move at
  the primary's threshold is what brings the clone back once its group
  can be assembled; one whose group cannot be assembled anywhere reads
  `MISSING` and waits until enough of its legs are back for a cntlr to
  assemble it or an operator force-starts it from a leg that holds a full
  copy (CN18; `architecture.md`, Known limits), since a repair adds its
  new leg only to a running array (CN12)
  and leg repair creates no repair for a group whose array does not run
  (`dnv-worker.md` AR8). A dm-clone whose copy
  is whole writes no metadata, so a group whose legs all fail under it
  leaves it in read-write mode and serving; the fault is then the group's
  and the legs' rows' alone.
* A fault of a clone's source does not itself move the role: a source with
  no live controller at one of its endpoints, or with no namespace, reads
  `clone_id_to_target` `RES_STATUS_MISSING` on every converge and every read
  alike (CN18's shared rule), as a source with no subsystem entry does, and
  a missing row sets no health epoch, so the row neither fails the primary
  over nor replaces it; it carries the source-fault reason, save the "no
  namespace" a converge writes when its own connect leaves the namespace
  head still to come (CN18), so it keeps no new primary settling past that
  converge either (`dnv-worker.md` HL2). The copy waits until the source
  answers, and a host's read of a block not yet copied waits for the source
  or fails. A fault in the primary's own path to the source reads the same,
  though a new primary would not meet it: the operator can move the role by
  disabling the primary cntlr (`dnv-worker.md` AR5), and the new primary
  creates the dm-clone over the clone meta group's metadata (CN18 step 3). An
  endpoint with no controller at all, which step 1 then fails to connect,
  is named by every read while no disconnect of the source is in flight and
  every controller's address read answers (CN18, The clone names; CN30), so
  each round that answers from a read brings a `SyncupCntlr`, every second
  round at most (`dnv-worker.md` RW4 step 5), and one converge whose try of
  that endpoint fails after the pass's connect budget or, at an endpoint
  whose machine is down, after one dial timeout, which outlasts the budget
  (CN10); where another endpoint's live controller serves the source, the
  try comes at the end of the converge, and the clone builds and serves
  meanwhile, its target row naming the endpoint. It lasts until the source
  answers a connect, as a source that comes back does, the clone leaves the
  request, or an operator steps the pool's level to `SP_LEVEL_NO_CLONE` or
  above, where no read names a clone's source (CN30). An operator who
  disables the cntlr ends it on that cntlr, but where a standby can take the
  role, the failover the disable brings (`dnv-worker.md` AR5) hands the same
  clone to the new primary, whose own reads name the same endpoint unless
  its own path to the source works. A source with no namespace while every
  endpoint has a controller, live or not, is named by nothing and costs no
  converge; nor does a source whose namespace is there and every endpoint
  has a controller, which passes step 1. A clone that has hydrated in full
  serves on through its dm-clone, its namespace optimized, since serving
  follows the dm-clone's own status and not the rows (CN16 rule 5); that
  rests on a dm-clone keeping hydration enabled once it has hydrated in
  full, and one that turned it off would read `RES_STATUS_ERROR` on every
  finished clone and park its namespaces. A dm-clone up with hydration off,
  by contrast, reads `RES_STATUS_ERROR` (above); where the read's gates
  pass, a read names it and the converge the worker's re-send brings enables
  hydration (CN18, The clone names; CN30), and where nothing names it, it
  moves the role at the primary's threshold, and the new primary creates the
  dm-clone over the clone meta group's metadata and finishes the build
  (CN18; `dnv-worker.md`, Known limits). The clone goes out of service when
  its dm-clone must be built again while a fault at the source lasts and
  that build fails step 1 (CN18). A clone whose copy the current primary has
  reported whole is latched by the worker's next pass that reads the report
  and passes the pass's gates (`dnv-worker.md` CLD13), and then leaves the
  request; what is left is a copy no such pass read whole — the role moved
  or the CN rebooted before it, or a gate held it — whose new build needs
  the source again. A role move, a CN reboot, which takes the dm-clone and
  the source's controllers together, and a level that suppresses the clone,
  raised and lowered again (CN19), each need that build; it fails on a CN
  where the source does not pass step 1 (CN18), as with no live controller
  at any endpoint while one has none, and on any CN while the source has
  no namespace. CN16 rule 5 then parks every ns-dev
  of the destination td on its `CnErrorName`, and a host waits on the
  namespace, which stays inaccessible, until the source comes back or the
  clone is deleted with `force`. Without `force` the delete is refused: its
  hydration check reads the primary's `clone_id_to_dm_clone`, which carries
  no status line (`architecture.md`, Clones).
* A controller delete whose target vanishes mid-delete waits out the
  kernel's admin timeout: when a disk node removes a side's export while
  this CN's `nvme disconnect` of the leg is mid-delete — the two ends of
  a leg removal, or of a pool drain, are separate RPCs to separate agents
  — the kernel cannot enter error recovery on the DELETING controller, so
  its shutdown command waits out the admin timeout, and the disconnect
  with it, in an uninterruptible write that no signal of `dnagent.md` SH15 ends. The
  sweep issues the disconnect off its locks (CN10's disconnect registry),
  so the stall holds none of the CN1 locks and does not hold the worker's
  `SyncupCntlr` past its deadline; the connection reads as a leftover
  until the kernel lets go, and the child keeps one of the node's
  `DefaultOsClientLimit` `OsClient` slots for the whole wait
  (`osclient.md`, RunCommand). The leftover still costs reads: the
  controller being deleted stays listed with its state, so each later
  converge whose removing sweep covers the connection names it again
  (CN10), the observation that converge stores carries the code, and the
  worker re-sends the `Syncup*` on every round that answers from it
  (`dnv-worker.md` RW4); each re-send cancels the read its round has just
  started, if that read still runs, save while the store's latest save
  failed, when a re-send cancels no read (`dnagent.md` SH30). So, while
  the agent's saves succeed, a cntlr whose own converge names the
  connection has its observation renewed by those converges, and by a
  read only when the read ends before the re-send arrives; while they
  fail, a re-sent `SyncupCntlr` is refused before any converge
  (`dnagent.md` SH5) and cancels no read, so the cntlr's reads renew it.
  The pool drain keeps its cross-role race —
  it deletes an sp's cntlrs and then its slices and waits on no agent
  (`dnv-worker.md` SPD13) — so a `SyncupCn` that drops the cntlr from its
  pointer list sets the leg disconnects going in the background and is
  answered at once with `ReplyCodeLeftover` while the disk nodes take the
  exports away; a stalled disconnect then runs the admin timeout out, and
  one still in flight when the agent exits is not waited for
  (`dnagent.md` SH27), so only the leftover every later reply named
  records it. Each `SyncupCn` re-sent for that leftover keeps no cntlr's
  read from ending (`dnagent.md` SH30). A drain that
  catches many deletes in the kernel at once holds at most `disconnectConcurrency` of those slots (CN10), and the
  rest of its disconnects wait for one: their connections stay leftovers,
  and a converge that wants one of them back waits as well, about an
  admin timeout for every `disconnectConcurrency` stuck deletes ahead of
  it. Two disconnects still run inline and can meet the same wait under
  their locks: the build's dead-path `nvme disconnect --device` of a
  migration's departed side (CN10) — the source after `FinishMigration`,
  the destination after `CancelMigration` — whose disk node tears that
  side's export down on the same change, and the dn sweep's disconnect of
  a migration-source connection (`dnagent.md` DN6), whose source disk
  node drops the migration export on the same change. One end of each
  pair is a disk node's `SyncupDn`, which the sides-first hold does not
  order (`dnv-worker.md` RW14). Neither is moved off its locks, and the
  second can cost a `SyncupSide` its worker deadline. The converge's cut
  of a migrating leg's live path (CN10) runs inline under its locks too,
  though its target keeps its export; the path watcher makes the same cut
  with no lock.
* A clone source judged unused can be adopted before its disconnect is
  registered: a cntlr-level L5 reads the stored requests and the live
  dm-clone tables, probes the source, and only then sets its disconnect
  going (CN10). Another cntlr of the same CN converges beside it under
  its own object lock. That cntlr's request can be stored after the
  read, and its CN18 step 1 can pass the registry check before the
  disconnect is registered; it then adopts the still-connected source and
  builds its dm-clone on it, and the disconnect deletes the source
  underneath. Reads of regions not yet hydrated then fail until a later
  converge of that cntlr connects the source afresh and reloads the
  table. The window runs from that read to the registration.
* A clone source in the dnv namespace that is no transfer stays connected
  once its clone has gone, on every controller node whose build connected
  it before CN8's gate held a clone's `src_nqn` to `IsCloneSrcNqn`: the
  node-level pass never judges as a clone source, by its controllers' host
  NQN, a connection in the dnv namespace that is no transfer (CN21,
  `hostNqnJudged`; one whose NQN reads as a leg of this controller node is
  its pool's chain's, judged as a leg), and from then on the gate refuses
  every request that carries such a source, the stored one at startup and
  in a read too. Only a request stored before the gateway held
  `CreateClone` to the rule, or written by hand, carries one; an operator
  disconnects the source.
* A connection made by hand with this controller node's host NQN to a
  subsystem that is not dnv's, which no held request names, is taken by the
  node-level sweep for a clone source of ours whose clone has gone (CN21),
  and its controllers of that host NQN are disconnected. dnv writes no
  host NQN file of the machine's own, so only a person who copies the
  cn's host NQN makes one.
* A machine that is also a host pays for the node-level clone source
  judgment in every node pass, the node's reads included (CN21): each
  connection whose NQN is in no dnv namespace, or is a transfer of another
  cluster, and that no held request names — every connection of the
  machine's own host stack among them — costs a listing of its entry and a
  "hostnqn" read per controller. The reads are in the agent's own process
  and start no process. A controller node that is no host holds such a
  connection only while a clone source of another kind outlives its clone,
  until the pass that removes it; a co-hosted dn agent's migration
  connections cost nothing, as their NQNs are dnv's.
* A converge that connects many legs, such as a standby's first build,
  walks "/sys/class/nvme-subsystem" again after each connect step (CN10),
  so it makes a number of reads that grows with the square of their count.
  Reason: the kernel may give the subsystem a connect makes the number of
  an entry freed since the walk (CN10); the reads are listings and file
  reads in the agent's own process, which start no process, and only a
  converge that connects many connections makes them.
* P0's release of suspended devices (CN21) follows the live dm tables and
  ends at an md array, whose members it does not read, so a leg wrapper
  (`CnLegName`) that a failed reload left suspended under a raid1 group is
  not resumed there. md's write to that member waits in it, the flushing
  suspend of the park of an ns-dev above waits for that write until the
  soft timeout, the park fails, and the chain stops before L1. A leg the
  request still wants has its wrapper resumed by its build
  (`dmStepResume`); an unwanted one, as in the node-level chain of a pool
  that left, is resumed by nothing, so the same stop comes back on every
  pass until an operator resumes the wrapper.
* A thin `delete` message that fails after its volume's removal is
  re-driven only once, by the sweep of that pool's ids its own pass runs
  under a request that counts as delivered (CN8, CN14), and nothing of it
  is remembered. When that sweep fails too, no pass aims at the id again (a
  pass whose request does not count as delivered sends no delete: CN21
  L7): only the next sweep of
  that pool's ids that gets through deletes it — the sweep after a later
  failed delete in that pool, or an activation sweep, which the pool
  device's creation alone arms — and until then its blocks stay allocated,
  for the life of the pool device on this primary if no such sweep comes.
* A thin volume whose table read did not answer leaks its thin id until a
  later sweep of that pool's ids: the removal of an unwanted thin volume
  reads its live table for its pool and `dev_id` before it removes the
  volume and sends the pool the delete message (CN14), and a read that
  fails is taken as a device already gone, so the volume is removed and no
  message is sent. A `dmsetup table` the soft timeout kills, or the
  `OsClient` semaphore refuses, fails the same way while the device is
  still there, and so does a delete whose pool `dmsetup info` did not
  answer. The id's blocks stay allocated in the pool, and nothing records
  the skip: the next sweep of that pool's ids that gets through is the one
  after a later delete in that pool that fails under a request that counts
  as delivered, or an activation sweep, which the pool device's creation
  alone arms, as after a reboot or a failover, run on the first converge
  whose request counts as delivered (CN8, CN14). No data is lost; pool
  space is, until then.
* A base state that cannot be built is re-sent on each round that
  answers from a read: a read of the CN that reads absent a piece of its
  base state that a `SyncupCn` would build, or an ANA group in a state
  other than its fixed one on a port whose transport attributes match,
  or a transport attribute that differs while no subsystem is linked,
  names it in its verdict (`dnagent.md` SH31), so while a port `mkdir`,
  "ana_state" or transport attribute write keeps being refused, the worker
  re-sends the
  `SyncupCn` on each such round and each attempt is logged — the agent's
  leftover record of each read names what the read read, and each refused
  command or write is logged as it fails — as for a disk node whose disk
  identity stays unconfirmed. The converge's own observation does not
  name the piece (`dnagent.md` SH31), so the round after each re-send the agent
  accepts answers without it and starts the read that names it again:
  the piece brings a re-send at most every second round (`dnv-worker.md`
  RW4), and on each round while the agent's saves fail (CN30). A port
  transport attribute that differs while a subsystem is linked is not
  re-driven (`dnagent.md` SH31): nvmet refuses its write then.
  Each re-sent `SyncupCn` holds the node write lock (CN1), for its
  converge and its removing node-level sweep when the agent accepts it,
  so a cntlr converge or read that comes after it waits it out, once for each re-send; it keeps
  no cntlr's read from ending (`dnagent.md` SH30).
* A thin volume whose thin id the pool has lost is named by every read of
  the cntlr: the read reads it absent and cannot tell a lost id from a
  volume not built yet, which the converge would build (CN30). The converge
  then meets the lost id again, marks its row `RES_REASON_THIN_ID_LOST` and
  names nothing for it, so the worker sends the `SyncupCntlr` on every
  second round for as long as the id stays lost, which only an operator ends
  (`dnv-worker.md` HL2). A new volume whose thin id the converge does not
  adopt (CN14) costs the same: the read reads it absent and names it, and
  each re-send's converge runs the slice's header read again, up to eight
  bounded commands and one bounded file read per such slice (CN14), for as
  long as the id holds data or its header read fails; a failing read is not
  left out of the read's name, since the agent keeps no memory of a
  converge's failure.
* A torn snapshot's mark is kept across an agent restart and a role move,
  and lost in three cases. CN14 saves it in the local store right after the
  pre-pass run that saw it, so an agent restart keeps it, and every cntlr
  reports a mark it holds in any role until a request lists the td `torn`,
  so a demoted primary, or one whose node comes back after the new
  primary's created flip, reports it and the worker records it
  (`dnv-worker.md` RW19). It is lost when the cntlr that saw the tear never
  reports again — its node never comes back, its local store is lost, or
  its pointer leaves the CN's list first — and when the agent dies between
  the run's last message, once every slice's pool holds the id, and the
  save: a primary whose run then finds every slice's id made sees no tear.
  A death earlier in the run leaves a slice to make, and the run that makes
  it marks the tear again. A save that fails keeps the mark in memory and
  logs, so an agent restart before the worker records it, and before
  another write of the file, loses it too. A lost mark leaves the snapshot
  reading `torn` false (`architecture.md`, Known limits).
* While the CN's store disk refuses writes, the agent keeps the last
  requests it accepted for the CN and its cntlrs: every `SyncupCn` and
  `SyncupCntlr` the gates admit is refused until a save holds (`dnagent.md`
  SH5), so a cntlr here is neither promoted nor demoted, a td new to
  `td_list` gets no thin volume, and a cntlr whose pointer leaves the CN's
  list keeps its devices (`dnagent.md`, Known limits). The worker reads an
  enabled primary here unhealthy, and fails it over, once the agent refuses
  a `SyncupCntlr` newer than the request it holds, for as long as the
  primary's rounds answer from the held one; a refused re-send of the held
  revision, such as one a leftover's sweep or a read's name brings, makes
  none of its rounds unhealthy. The worker passes over a standby here
  while its own refused `SyncupCntlr` marks it, from the refusal until a
  round answers, accepted, at the revision its child drives, or a round is
  missed, and where every healthy, enabled standby is so marked it moves no
  role at all (`dnv-worker.md` HL9, AR5, AR7); a new cntlr this node could
  not save into its list answers unknown object, which the worker passes
  over too and judges unhealthy past its bound (`dnv-worker.md` RW5, AR5). A standby here that holds
  its driven revision and whose rounds answer code zero is sent no
  `SyncupCntlr` (`dnv-worker.md` RW4), so it carries no mark, and the store
  row marks the node, not the cntlr (`dnv-worker.md` HL1): the worker can
  elect it; its promotion is then refused for the failed save, HL9 reads
  its rounds unhealthy, and AR5 fails the role over again once a settling
  primary's threshold has run out (`dnv-worker.md` HL2, HL9, AR5). The
  failed-over primary, whose demotion is refused too, serves on until the
  fence. The agent converges only in a `SyncupCntlr` whose save holds and
  in the startup reconcile (CN10, No converge in the background), so every
  re-send a read's name brings is refused too, and whatever a converge
  would cure waits for the whole fault: a late member's put-back, an absent
  array to start, a forced start, a clone build, a leg's wrapper; short of
  an agent restart, whose startup reconcile converges each cntlr from the
  request in its file with no new save (CN2), and acts on no forced-start
  mark (CN8). A refused `SyncupCntlr` newer than the held request makes the
  held request count as delivered no more (CN8), so until a `SyncupCntlr`
  of that cntlr is saved, no converge acts on a forced-start mark the held
  request carries, and the cntlr's reads name the mark (CN12, CN30). A mark
  whose clear (`dnv-worker.md` AR13) or withdrawal (`architecture.md`,
  Repairs, `ForceStartGroup`) is refused is thus not acted on until then.
  The cost: a mark that still stands waits too — one a refused newer
  request keeps, and, after an agent restart in that time, each mark of the
  request the startup reconcile loaded (CN2), since the `SyncupCntlr` the
  worker sends again for it (CN30) is refused as well — so a group whose
  array does not run stays down until a save holds. Neither of CN14's
  thin-id sweeps, nor CN21 L7's discard and delete of a thin id, runs from
  the held request either. So a pending activation sweep waits, and after
  an agent restart in that time the startup reconcile keeps each thin
  volume its request does not list, with its thin id, naming it as a
  leftover, until a save holds (CN14). A request refused at the held
  revision changes nothing: the held request keeps counting as delivered,
  or not counting (CN8). But a request at the held revision whose save
  holds makes the held request count again (CN8), so a mark whose clear or
  withdrawal was refused can still be acted on. During an ownership change
  of the pool (`dnv-worker.md` VW7) the old owner can still want the held
  revision after the new owner's request that drops the mark was refused,
  and it sends that revision again, since the cntlr's reads name the mark.
  Once the store disk takes writes again, the old owner's request can be
  saved before the new owner's, which that owner sends again each round
  (`dnv-worker.md` RW5). Its converge, and that of each re-send of it, then
  act on the mark until the new owner's request is saved: one that reads
  the group's array not running can start the array from the marked leg and
  zero the other members the forced start keeps, one of which may hold
  newer data (CN12). The case needs an ownership change, a store disk that
  takes writes again inside it, and a group whose array does not run. The
  revision gate admits the old owner's request because it measures against
  the request the agent accepted last (CN8, `dnagent.md` SH8): a refused
  request never becomes the desired state (`dnagent.md` SH5), and the agent
  keeps no revision of it.
