# dnv-worker.md — `dnv-worker`: vote, shard and revision workers

This document owns the `dnv-worker` binary and the two libraries it is the
first consumer of: package `etcdutil`, the one door to etcd (EU1 to EU7);
package `model`, the etcd data model as Go together with the internal
mutations the gateway's handlers share (MD1 to MD9); the `cmd/dnv-worker`
command (CM1 to CM7); the vote worker (VW1 to VW11); the shard worker (SW1 to
SW6); the revision worker with its dn, cn and sp role files (RW1 to RW24),
the fence round of a pool's term among them; health bookkeeping (HL1 to
HL10); the clone bitmap pushes (BM1 to BM6); the automatic reactions (AR1 to
AR10) with the stage moves of repairs and migrations (AR11), the
forced-start and lineage-confirmation clears (AR13), the marks a primary's
report proves (AR15), the scrub schedule (AR16), the record of a repair that
waits (AR17) and the record of the legs the lineage rule holds (AR18); the
sp drain (SPD1 to SPD16) and the clone drain (CLD1 to CLD15); the worker's
log records; and the intent of the worker integration suite. It leans on
`architecture.md` for the object model, the etcd data model, allocation,
common validation, the agent contracts, the cross-component procedures
(failover and its fence round, the planned handover, migration and repair
by the mirror's replace, the scrub, teardown by sweep, the levels) and the
decisions [D8], [D10], [D15], [D17], [D18] and [D20] to [D27]; on `log.md`
and `grpc.md` for the logging, trace-id and interceptor rules; on
`architecture.md`, Agent services and agent behavior, for the agent side
of every RPC the worker issues, and on `dnagent.md` and `cnagent.md` for
how each role serves it; on
`gateway.md` for the public RPCs whose transaction bodies `model` carries;
and on `layout.md` for package placement and the dependency rules.

## Scope and placement

`dnv-worker` is the control-plane process that converges the data plane to
the desired state in etcd (`architecture.md`, System overview): it watches
the revision keys, shards the work by shard code, drives agents through the
unary `SyncupDn`/`SyncupSide`/`SyncupCn`/`SyncupCntlr` and `PushCloneBitmap`
calls, watches them through the `Check*` streams, maintains the health
fields and capacity keys, hands every side of a pool the pool's fence and
relays the sides' confirmations to the primary, sets the marks the agents'
reports prove (`DnConf.formatted`, `Side.provisioned`, `Group.created`,
`Slice.store_created`, `Leg.uuid`, `ThinDevice.created`, `Clone.parented`),
moves the stages of repairs and migrations and the phases of a planned
handover, schedules the scrub, and performs the automatic reactions. It
never serves gRPC, never calls `Get*Info`, and never talks to hosts.

A process carries one to three **roles**, `dn`, `cn` and `sp`
(`WorkerRoleDn`, `WorkerRoleCn`, `WorkerRoleSp`); each role is voted, sharded
and driven independently. Three layers per role, one process:

```
dnv-worker process  (every role by default; one seed per incarnation)
└── vote worker (VW) — registers the seed under every role prefix, observes the
    registries, commits membership after the grace window, computes ownership
    ├── role dn: owned shards ──▶ shard worker per shard (SW): watches the shard's dn rev prefix
    │       └── revision worker per DN (RW13): one goroutine, one CheckDn stream,
    │           SyncupDn on every revision, DnConf.err_epoch + DnCapacity (HL1), formatted
    ├── role cn: … the shard's cn rev prefix ──▶ per CN: CheckCn / SyncupCn (the cn role)
    └── role sp: … the shard's sp rev prefix ──▶ per SP (RW14): snapshot + fan-out coordinator
            ├── per side:  goroutine, CheckSide stream, SyncupSide with the pool's fence
            ├── per cntlr: goroutine, CheckCntlr stream, SyncupCntlr with the relayed
            │              confirmations, PushCloneBitmap (BM)
            └── fence round (RW24), marks, sp health (HL2), reactions (AR)
```

The packages this document owns — `etcdutil`, `model`, `worker` and
`cmd/dnv-worker` — are placed by `layout.md`, Directory tree, and what each
may import is `layout.md`, Dependency rules.

Out of scope here: the gateway (request validation, the public RPCs, and
every agent call it makes, `gateway.md`, Agent calls: the `Get*Info` info
reads, the `Get*Size` calls, `GetThinDeviceBm`, and the cn's `InspectGrp`
and `GetCnStore`), `dnv-cdc`, `dnvctl`. Where the worker performs an
"internal" variant of a gateway mutation (Automatic reactions), the STM
body lives in `model` and the gateway adds only validation and reply
mapping on top (MD8).

## Constants and schema

### Constants this document owns

The worker's constants are one region of the constant block in
`common/constants.go`, which is authoritative for their comments: `DefaultVoteWorkerInterval`, the seconds between two refreshes of a
worker's registry key (VW2), a registration not refreshed for twice that long
being dead (VW3); `DefaultVoteWorkerGraceTime` and
`DefaultVoteWorkerLeaveGraceTime`, the seconds an observed join and an
observed leave must hold before they are committed into the effective
membership (VW5); `DefaultWorkerSyncupTimeout` and `DefaultWorkerPushTimeout`,
the per-call deadlines of the worker's agent RPCs (RW5, BM3);
`DemotionHoldTimeout`, the bound of the demotion hold, in which a fan-out
that demotes a primary holds its sides and its other cntlrs for the demoted
cntlr to report its demotion applied (RW22); `HandoverReleaseTimeout`, the
bound of a demotion hold in which a demoted cntlr's plan carries a release
in HOLD, the old primary of a planned handover reporting its release ended
(RW22); `FenceRoundIntervals`, in
`cntlr_interval`s, the bound of the fence round that hands every side of a
pool the fence of its new term (RW24), and of the wait for a primary to
report its term served before a planned handover moves its role (AR5);
`AgentsUnreachedIntervals`, after which a worker whose rounds no agent
answers holds its reactions, in `cntlr_interval`s (AR3), and
`AgentsUnreachedSeconds`, after which one with a live peer fences itself
(VW8 (e));
`HeartbeatPutTimeout`, the bound of one try of a heartbeat put (VW2);
`DefaultEtcdDialTimeout` and `DefaultEtcdOpTimeout`, the dial timeout the
etcd client is given, which bounds nothing (EU5), and its budget per plain
operation and per whole transaction, every retry included (EU1, EU5); `DefaultEtcdKeepaliveTime` and
`DefaultEtcdKeepaliveTimeout`, how long a connection of the etcd client
carries no read before the client pings it and how long the client waits for
the answer before it closes the connection (EU1); `DefaultEtcdWatchSilence`,
how long a watch may hear nothing from etcd, neither an event nor a progress
notification, before the etcd client ends it with an error (EU3);
`EtcdMaxTxnOps`, the `--max-txn-ops` requirement on every etcd serving dnv,
a constant the block holds for the gateway
(`gateway.md`, Constants this document owns) because the transaction it
is sized by is `CreateStoragePool` at its widest shape, while the sp drain's
group batch (SPD13) and repair batch (SPD15), the created flip's
transaction (RW19), the cntlr replacement's (MD6, AR7) — bounded save
for the pools that clone from the pool's transfers, four compares each,
which nothing caps, so that past about 410 such pools etcd refuses it
(`architecture.md`, Known limits) — and the
transactions of the lowering of future health epochs and of the slots' leg
uuids, `LowerRecordsPerTxn` records each (MD6), are other bounded
transactions of this document's past etcd's default cap that it has to
cover, and the sp drain's migration batch (SPD16), whose count is the
cardinality limit `MaxMigrCntPerSp` (`architecture.md`, Cardinality
limits), and the clone drain's batch and final transaction (CLD11) are
checked against it but fit etcd's default cap;
`EtcdMaxRequestBytes`, the `--max-request-bytes` requirement on every etcd
serving dnv and the etcd client's send limit (EU1), sized by the write of
the flag that marks a group's mirror created (AR15) over every slice of a
pool at the widest shape — `MaxSliceCntPerSp` slices, each with its
metadata group and `MaxMaxDataGroups` data groups of `MaxLegCntPerGrp`
legs, every repeated field at its bound, every string at its bound of
`architecture.md`, Common validation, every id at its widest — since the
write puts each slice it touches once, in one transaction; the provisioned
flip (RW18), which writes every slice in one transaction too, carries as
much; both are above etcd's default and above the request size etcd
recommends, which etcd notes when it starts, and a unit test commits each
against a real etcd started with it;
`MaxFlipCreatedPerTxn`, the most candidates one created-flip transaction
carries (RW19); and the three role names `WorkerRoleDn`, `WorkerRoleCn` and
`WorkerRoleSp`. Two constants of this document's sit outside that region,
after the scrub and start hold defaults: `ScrubRequestBound`, how long a
scrub request may stand before the pass ends it unfinished (AR16); and
`ObsMaxAgeIntervals`, how many of an object's intervals the observation a
round's reply answers from may be old before the round is a missed one
(HL7). The start hold's default and bound, `DefaultStartHoldSeconds` and
`MaxStartHoldSeconds`, are bounds of a cluster setting
(`architecture.md`, Common validation) that HL8 reads, and the scrub's,
`DefaultScrubDays` and `MaxScrubDays`, bounds of the one AR16 reads.

Derived, never a constant: the **dead threshold** is twice the configured vote
interval; the **round timeout** is the object kind's health-check interval
(RW8). `DefaultHealthCheckInterval` is the worker's own fallback cadence — the
retry of a missing or unusable cluster conf (RW9) and the sp coordinator's
tick when one is unusable (AR1). `roundPeriod` keeps a zero guard on the same
constant, but only as a backstop against a hot loop: RW9's gate refuses a zero
interval before any round can read one, so no round period is ever computed
from a substituted value. The four reaction thresholds, whose defaults are
`DefaultPrimaryUnhealthy`, `DefaultCntlrUnhealthy`, `DefaultSideUnhealthy` and
`DefaultLegUnhealthy`, are resolved from `SpConf.event_threshold` when a pass
reads them (AR4). `DefaultDnExtSize`, `DefaultPoolLowWatermarkPct` and the
pool's other defaults — the store's, the stripe's, the mirror's and the
lease's — are read on no worker code path at all: the gateway resolves
them at write time (`architecture.md`, Common validation), and the worker
uses what is stored or refuses it (RW9, RW14, AR1).

### Schema this document owns

Five members of the schema are this document's. `WorkerReg`, the value of a
registration key (`architecture.md`, Key table), holds the writer's unix
seconds at the put in `epoch`; the field is informational, because liveness
is judged by the observer's own clock since the put it last saw (VW3, VW4),
never by comparing the epoch with local time. `Cntlr.settling` is the flag
HL2 clears and AR5 reads: true from the moment a cntlr becomes primary,
takes a new term as the primary or, still primary, is re-enabled, until the
worker first observes it clean in that role with its stack built and
serving its term (HL2), or a failover demotes it; AR5 holds a settling
primary to `cntlr_unhealthy` instead of `primary_unhealthy` when that is
the longer. A record that lacks the field decodes false, settled, and is
judged by `primary_unhealthy` as any settled primary is.
`Cntlr.primary_epoch` is when the cntlr was last asked to start serving as
the primary, which HL10 bounds a term not served by; the worker's alone,
which the cntlr's request leaves out; a record that lacks it decodes zero,
no bound.
`Cntlr.release_phase` is the stage of a planned handover on the cntlr that
hands its primary role over, the worker's alone, which the cntlr's request
leaves out: `HandOver` (MD6) writes the first phase, RW22 moves it on from
the reports, or ends it when the old cntlr stops answering, and the
request's `release` derives from it (`model.ReleaseModeOf`; RW22). It is
stored so that a worker that takes the pool's shard over mid-handover
resumes from it ([D25]). A record that
lacks the field decodes NONE: no handover under way. `Group.scrub` (`ScrubSchedule`) is
AR16's schedule of the group's scrub: the time of its next scrub, the
standing request the primary reads, the time the worker ended the last
request the primary ran to its end (`done_epoch`), and the time it ended a
request that stood the bound (`bound_epoch`), set by such an end, cleared
by an end the primary names done and kept by a withdrawal, which the sp
worker alone writes; a record that lacks it reads as a group never
scheduled, one that lacks `done_epoch` as a group with no scrub ended so,
and one that lacks `bound_epoch` as a group whose last request did not end
at the bound (AR16). Nothing else in the schema is this document's: the
fields the worker writes from the agents' reports — `DnConf.formatted`,
`Side.provisioned`, `Group.created`, `Group.forced_term`,
`Slice.store_created`, `Leg.uuid`, `ThinDevice.created`,
`Repair.rep_stage` and `Migration.state` — and
`Cntlr.demoted_revision`, `replaced_revision` and `replaced_cntlr_id`,
which RW22's demotion hold reads and RW22 and RW24 clear, are
`architecture.md`'s (Terminology and object model), as is
`Clone.parented`, which CLD15 writes from the primary's report
(`architecture.md`, Clones); this document owns the rules of the writes
(RW13, RW18, RW19, AR11, AR13, AR15, CLD15, RW22).
The generated code is
regenerated and committed with the schema (`layout.md`, Protobuf
generation).

## Package `etcdutil`

`log.md`, Record obligations by subsystem, fixes the logging obligations of
every etcd access and forbids direct `clientv3` calls elsewhere;
`layout.md`, Directory tree, places the package. The worker is its first
consumer; the gateway (`gateway.md` GW2) and `dnv-cdc` (`cdc.md`, The etcd
watcher) use it too, within what is specified here.

EU1. **Client.** `New` wraps one etcd v3 client built from the endpoints and
the dial timeout it is given. No dnv gRPC interceptor is attached to it
(`grpc.md`, Placement — etcd logging is done by these helpers, not by
message interceptors). Its send limit is `EtcdMaxRequestBytes` (Constants
this document owns): the client's own default is below the largest
transactions dnv commits, and the client refuses a larger request before
etcd sees it. Its receive limit stays the client's own default, since a set
one would cap every range reply too, which no dnv constant sizes. It pings
a connection that has carried no read for `DefaultEtcdKeepaliveTime` while a
request or a watch is open on it, and closes the connection when the ping
goes unanswered for `DefaultEtcdKeepaliveTimeout`, so that an etcd member
that died without a TCP reset drops out of the connections the client
spreads its requests over within those two times once a request or a watch
is open on its connection, instead of when the kernel gives up
retransmitting; the keepalive time is no
shorter than the etcd server's default minimum ping interval, so etcd needs
no flag for it. `Close` releases it. A failure to reach any endpoint at
construction is **not** fatal to the caller by itself: the client retries in
the background; the worker's vote layer stays fenced until its first
successful put (VW8).

EU2. **Typed plain operations.** All take a ctx, log the record of their kind
at the log level and in the shape `log.md`, Record obligations by subsystem,
specifies for etcd, and (un)marshal binary protobuf. `Get` is the point
read, leaving its message untouched when the key is not found, and logs
`etcd get`. `Put` writes and logs `etcd put`. `Delete` deletes, an absent
key being no error, and logs `etcd delete`. `Range` scans a prefix in key
order and returns one `KV` per key — the key, its value and `ModRev`, the
key's mod revision, which VW3's rescan compares — together with the store
revision that served the scan, logging `etcd range` with the prefix and
the count and never dumping the values. `RangeDesc` scans in **descending**
key order and stops at a limit (a limit of zero or less meaning none): the
capacity keys embed the free extent count in `FreeSpaceFmt`, so descending
key order is largest-free-first, which is the MD5 allocator's walk.
`RangeKeys` is the keys-only scan, returning one `KeyRev` per key — the key
and its mod revision, which BM5 memoizes. `RangeKeysAtRev` is `RangeKeys`
pinned to one store revision, for MD3's bitmap-index scans, which must be
served at the revision of the SP snapshot; a revision the store has
compacted away is an error, never silently served from a newer one.
`RangeAtRev` is `Range` pinned to one store revision the same way, a
compacted revision being an error as well, for MD3's ranges of a pool's
thin devices and repairs: it returns each key with its value and logs the
one `etcd range` record, each value being logged as its caller decodes it.
`Decode` unmarshals one scanned value and logs it as an `etcd get` with
`found` true, so at the debug log level every value a caller actually reads
is logged individually, as `log.md`, etcd, requires; at Info only a value
that did not decode is.

EU3. **Typed watch.** `WatchTyped` opens one prefix watch starting at the
revision it is given, with a constructor for the prefix's message type.
Every event is delivered as an `Event` carrying its type (put or delete),
the key, the decoded message for a put, and the event's revision — for a
put the key's mod revision, which VW3 compares with a scan's `ModRev`; for a
delete the revision of the deletion — in order, and logged as
`etcd watch event` with the key, the type and, for puts, the decoded value.
The etcd client reconnects transparently; a watch cancelled by the server as
compacted is reported once on the error channel and both channels close —
the caller rescans (SW4, VW3), which `IsCompacted` lets it recognize without
importing the etcd rpc types itself. When the ctx ends both channels close
without an error. There is no untyped watch: every dnv prefix holds one
message type.

The watch asks etcd for progress notifications, and a watch that hears
nothing from etcd, neither an event nor a notification, for
`DefaultEtcdWatchSilence` ends the same way, with an error that names the
silence: etcd can stop serving one watch while its connection lives, and
nothing else would notice. The open counts toward the silence and never
blocks the caller, because an open hangs on a dead connection. The
threshold must exceed twice etcd's notification interval with that
interval's jitter, since etcd skips the first notification after an event,
and the deployment bounds that interval to fit (`architecture.md`,
Components: invocation reference). Every caller rescans on any watch error
(SW4, VW3, RW21; `cdc.md` WV4), and the record of its restart carries the
error. etcd sends no notification to a watch whose
start revision lies past the store's revision until the store reaches it,
and every dnv watch starts at its scan's revision plus one: a worker's
registration puts move the store, but a cdc restarts its watch at each full
read (`cdc.md` WV7), long before the threshold, each time with a rescan
that installs nothing when it finds nothing changed.

Every watch of a process rides one gRPC stream of the etcd client, because
no caller puts outgoing gRPC metadata on the contexts it watches with, and
the client keeps one stream per distinct set of that metadata. A dead
connection, a member cut off from the leader or a stalled stream therefore
stops the events of a worker's registry watches and of the revision watches
of its shards together, and the registry echo check (VW8 (b)) stands for
the latter: when it fences the worker, every shard worker stops, and a
shard is driven again only from a fresh scan (SW2), by the worker's next
incarnation or by a peer. The `ClusterConf` watch (RW21) loses its events
with them too, but it belongs to the process rather than to an
incarnation, so no fence restarts it (Known limits). A context with
outgoing metadata would get a stream of its own, which the echo check
would not cover.

EU4. **STM.** Two runners over the etcd client's STM with
serializable-snapshot isolation: `RunSTM`, read/write, which the etcd client
retries on conflict until the ctx ends or the transaction's EU5 budget is
exhausted — in the ordinary case the earlier of the two, a worker's ctx
living as long as the worker does; and `Snapshot`, read-only, whose reads
are all served at one store revision and whose commit is a no-op. It serves
a multi-key load that has no use for the revision itself, such as the
gateway's. Every multi-key load in the worker goes through `SnapshotRev`
instead, or, for the part of MD3's load that follows its ranges,
`SnapshotAtRev`: MD3's and AR1's because they need the revision, and the
dn role's read of a `DnConf` with its `DnRev` (RW13) and the sp worker's
read of the cntlrs of the pools a pool's requests derive from (RW16)
because `SnapshotRev`
serves a later read linearizable at the pinned revision, while `Snapshot`
serves it from whichever member the client picks, which may not have
applied that revision yet. A read of `RunSTM` or `Snapshot` after the first
that reaches such a member is answered "required revision is a future
revision", which ends the client's STM; both runners then run the whole
transaction again after a short random pause, within the
same EU5 budget, since the member catches up within moments, and fail only
when the lag outlasts the budget. So the callback of either runner may run
more than once and must be a pure function of what it reads, as the
conflict retry already asks of `RunSTM`'s; an error the callback returns
itself is never retried, whatever it wraps.

A third runner, `SnapshotRev`, is `Snapshot` that also **reports** the store
revision that served its reads: the client's STM pins that revision at
its first read but keeps it private, and MD3 needs exactly that number to
run its scans (`RangeAtRev`, `RangeKeysAtRev`) and its node reads at the
snapshot's own revision, so `SnapshotRev` pins it itself — first read
linearizable, every later read at that revision — instead of going through
the client's STM constructor. Its callback runs exactly once, a read-only
load having no write set to conflict on, and a put or delete inside it is
a programming error that fails the load.

A fourth runner, `SnapshotAtRev`, is `SnapshotRev` served at a revision the
caller already holds: every read, the first one included, is served at that
revision, a revision below one is refused before the callback runs, a
compacted one is an error, and the callback runs once. MD3 reads its node
records with it after its ranges, so a load split around a scan the STM
cannot perform reads one store state in all its parts.

`STM` is the typed view: `Get` (reporting whether the key exists), `Put`,
`Del` and `Rev`. Each call but `Rev`, which reads no value, logs the record
of its kind (`etcd get`, `etcd put`, `etcd delete`); a retried transaction
logs twice, which `log.md`, etcd, accepts. A callback that returns an
`ErrPrecondition` (MD7) aborts the transaction **without** commit and
without retry, and `RunSTM` returns that error unchanged. Any callback error
ends the attempt before the commit txn is issued; what marks one a
deliberate, non-fatal abort that must reach the caller as it is, is that it
wraps the sentinel `ErrNoCommit` — which is what `ErrPrecondition`'s
`Unwrap` returns, so `etcdutil` states the contract without importing
`model` (`layout.md`, Dependency rules).

EU5. **Timeouts.** Every plain operation runs under `DefaultEtcdOpTimeout`
(`--etcd-op-timeout` is deliberately not a flag); a shorter caller ctx wins.
A transaction is budgeted as a **whole**, every EU4 conflict retry included,
and not per attempt: the client's STM owns its retry loop and fixes its
abort ctx at construction, so `etcdutil` has no way to express a per-attempt
deadline, and re-running the transaction under a fresh budget would not
terminate while etcd is unreachable — a budget expiry caused by contention
is indistinguishable from one caused by a dead etcd. Under sustained
contention on one key a transaction can therefore exhaust the budget across
its attempts and fail while the caller's ctx is still alive; for the worker
that is benign, its retry cadence being its own round (RW12) and every
mutation re-validating its preconditions on the next pass (MD7, AR2), and a
caller with no round of its own is left to decide what to do with the
failure (EU6). A read-only load is budgeted the same way, as one operation
rather than one per key read. `New` uses `DefaultEtcdDialTimeout` unless the
caller passes another value. The programs pass none and take no flag for
it: the client dials without waiting, and dnv sets none of the options
that would make it wait, so a dial timeout bounds nothing.

EU6. **Errors.** Connection, timeout and (de)serialization errors are
returned wrapped, never retried inside the helpers (the STM conflict retry
of EU4 is the client's, not ours); a future-revision answer (EU4) is the
one error the helpers retry themselves. The caller decides — the worker always
retries on its own cadence (the next heartbeat, the next round, the next
pass) and never crashes on an etcd error.

EU7. **Tests.** The package's tests run against a real etcd binary, the one
`ETCD_BIN` names or else the one on the PATH, started on a free localhost
port with a temporary data directory; there is no dependency on the etcd
*server* module. With no binary, or an `ETCD_BIN` that names no file, the
package's test binary exits with failure before any test runs — naming the
`ETCD_BIN` it cannot use, or, with no binary, saying where one comes from —
because a run that skipped the etcd-backed tests would report success while
testing nothing. The `test` target of the `Makefile` passes an `ETCD_BIN`
that is not empty on to the tests unchecked, so a test binary refuses one
that names no file as above; with `ETCD_BIN` empty or unset it hands the
tests the etcd on the PATH, else the one in `integtest/bin/cache`, where
the `fetch-etcd` target fetches the etcd release the integration suites
pin, and with neither it fails before any test runs and names the
`fetch-etcd` target. That fetch, which the suites that start an etcd run
too, holds a lock on the cache from its first look at it to its last check,
so fetches started at once take turns and one that follows a fetch that
succeeded downloads nothing; it moves the release into place only once the
release is whole, and the `test` target, like the fetch, takes a cached
release only when both of its binaries are there, so it never takes a binary
from a release the fetch would replace. The same contract serves the
etcd-backed tests of `model` (MD9), the worker, the gateway, the cdc
(`cdc.md`, Integration test plan) and the planting library.

## Package `model`

The etcd data model of `architecture.md`, etcd data model, as Go, shared by
the worker, the gateway and `dnv-cdc`. `model` imports `common`, `pb` and
`etcdutil`; it never dials an agent, never sleeps, and logs nothing of its
own beyond the `etcdutil` records its reads and writes produce. The package
exists so that the worker's internal mutations and the gateway's public RPCs
run the same transaction bodies (MD8).

MD1. **Files.** `keys.go` (key formats, parsers, `ClusterId`), `stm.go` (the
SP snapshot loader), `capacity.go` (the conf resolvers and validators of
`architecture.md`, Common validation, and the capacity keys), `geometry.go`
(the slice geometry of a pool's stored `BdevConf`, `model.SliceGeometryOf`,
built from the pure sizes `common` holds for the CSI plugin too), `space.go`
(the space answers of the gateway's two space reads: `model.ClusterSpaceOf`,
its capacity read's, computed from node records as the allocator places
pools, `architecture.md`, Clusters, GetClusterCapacity; and
`model.PoolSpaceOf`, its per-pool read's, computed from the pool's records
and its primary's typed store fields, `architecture.md`, Storage pools,
InspectStoragePool), `alloc.go` (the allocator of `architecture.md`,
Finding DN candidates, and `architecture.md`, Finding CN candidates),
`ops.go` (MD6's health epochs, flips, role moves and grow, and the grow
rules AR6's pass and the gateway's status read share, `model.DataCovered`
and `model.GrowExtCnt` among them), `created.go` (MD6's writes of the marks
a report proves: a group's mirror and a slice's store created, a leg's
slot uuid, a disk node's store formatted), `repair.go` (MD6's repair ops,
`architecture.md`, Repairs, and AR17's text, `model.RepairWaitReason`),
`migration.go` (MD6's migration ops, `architecture.md`, Migrations),
`forcedstart.go` (MD6's forced-start ops, `architecture.md`, Repairs),
`lineage.go` (MD6's writes of a person's wipe confirmations, AR13),
`scrub.go` (MD6's write of the scrub schedule, AR16), `futureepoch.go`
(MD6's lowering of a health epoch later than the reader's clock, AR4),
`withdrawgrow.go` (MD6's withdrawal of a stuck grow, AR6), `legreach.go`
(the legs and the groups a cntlr's report lists unreached,
`model.UnreachedLegs` and `model.UnreachedGroups`, which AR5's election and
the gateway's status read share), `drain.go` (MD6's sp-drain ops, The sp
drain), `clonedrain.go` (MD6's clone-drain ops, The clone drain). Unit
tests are colocated.

MD2. **Keys.** One function per key of `architecture.md`, Key table, one per
prefix a component scans or watches, and a parser for every key whose fields
a component reads back out of it (the rev, registry, capacity, bitmap-chunk
and cdc keys); the list-range and `ClusterConf` keys carry one name after
their prefix and are decoded by a prefix trim at the caller (`pageNames` in
`gateway/common.go`, `clusterConfName` in `worker/clusterconf.go`), not by a
`model` parser. The families: `ClusterConfKey` and `ClusterConfPrefix`; the
three globals (`DnGlobalKey` and its siblings); the rev keys per shard,
`DnRevKey`, `DnRevPrefix` and `ParseDnRevKey` — likewise for `Cn*` and
`Sp*`; `DnRevKindPrefix` and `CnRevKindPrefix`, every shard's node rev keys
at once, which only the gateway's status read ranges, keys only
(`gateway.md` GW20); `DnConfKey` and `CnConfKey` with `DnConfPrefix` and
`CnConfPrefix`, the gateway's `ListDiskNodes` and `ListControllerNodes` page
ranges (`gateway.md` GW10), its `GetClusterCapacity` ranges and its status
read's (`gateway.md` GW20), scanned by no worker; `DnCapacityKey`,
`DnCapacityPrefix` and `ParseDnCapacityKey` — MD5's scan reads the candidate
out of the key itself — and `CnCapacityKey`, `CnCapacityPrefix` and
`ParseCnCapacityKey`; `CdcEntryKey`, `CdcEntryPrefix` and
`ParseCdcEntryKey`, a prefix and parser pair no worker uses: `dnv-cdc`
scans and watches the prefix and decodes the keys off it (`cdc.md`, The
etcd watcher); `SpConfKey`, `SpNameKey` and `SpConfPrefix`, the
`ListStoragePools` page range (`gateway.md` GW10), the status read's
(`gateway.md` GW20), the keys-only range `AdvanceClusterIds` walks to visit
every pool (`gateway.md` GW19), and the range by which `CreateSubsystem`
and `model.SharedNqnCnAddrs` (MD5) find the pools that share an NQN, the
one scan of it a worker makes, for AR7's pick; `CntlrKey` and `SliceKey`;
`ThinDeviceKey` and `SubsystemKey`; `ThinDevicePrefix`, a pool's thin
devices, which MD3's load and the gateway's restore check range
(`architecture.md`, Controller nodes, CheckControllerNodeRestore);
`CloneKey`; `ClonePrefix`, the clone records of every pool of a cluster,
which the gateway's transfer and cntlr calls and the worker's derivation
of a transfer's clone-source hosts range, outside any transaction (RW16);
`CloneBitmapKey` — the seven-field key, BOTH indexes rendered with
`BmIdxFmt` —,
`CloneBitmapPrefix` and `ParseCloneBmKey`; `TransferKey`; `MigrationKey`;
`RepairKey` with `RepairPrefix`, the prefix MD3's load ranges;
`WorkerRegKey`, `WorkerRegPrefix` and `ParseWorkerRegKey`; and
`WorkerRegistryPrefix`, the whole registry, every role at once, which only
the gateway's `ListWorkers` and its status read range (`gateway.md`, Worker
registry; `gateway.md` GW20).

`ClusterId` is the derivation of `architecture.md`, cluster_id derivation,
verbatim. Formats are exactly those of `architecture.md`, Key grammar:
`IdKeyFmt` for every id, `ShardCodeFmt`, `FreeSpaceFmt`, `BinIdxFmt`,
`BmIdxFmt`; a key is the fields joined by one space, and a prefix always ends
in one space.

A clone's has-data bitmap is NOT one value per source slice: it is a set of
chunks addressed by the PAIR `(src_slice_idx, bm_idx)`, one bit per cluster
of the source slice. Chunk (*s*, *b*) holds the bytes of source slice *s*'s
bitmap from *b* times `CloneBmChunkBytes` on, at most `CloneBmChunkBytes` of
them, with *s* below the clone's `src_slice_cnt` (itself at most
`MaxSliceCntPerSp`) and *b* below `MaxCloneBmCnt` — the chunks **per source
slice** that constant bounds. A chunk's position is fixed by *b* alone, so
chunks are order-independent and gap-tolerant: an absent chunk, and a short
chunk's missing tail, read as *holding data* — the safe direction, the
cluster being copied rather than skipped. `ParseCloneBmKey` takes the
seven-field `clone_bitmap` key alone, and a key of another length under the
clone prefix is malformed: it parses as not ok and is skipped by MD3's
loader.

MD3. **SP snapshot.** `LoadSp` reads everything the sp role fans out or
reacts on, at **one** store revision, into an `SpState`. One `SnapshotRev`
(EU4) reads the `SpConf` and every sub-object it lists under a key of its
own but the thin devices and the repairs, and fixes that revision; one range
of each of the two prefixes `ThinDevicePrefix` and `RepairPrefix`
(`RangeAtRev`, EU2) then reads the thin devices and the repairs at it,
since a pool holds a thin device per volume and up to one repair per group,
too many for a point read each within the snapshot's one budget (EU5): with
a point read per volume, a load of a pool of the most volumes
(`MaxTdCntPerSp`) costs a round trip per volume, which passes the budget
once one read takes that budget over that count, while the range costs one
(`TestMeasurePoolLoad`, run by hand, times the range's load and one point
read); and a snapshot pinned to the same revision (`SnapshotAtRev`, EU4)
reads the node records after them, because the new legs of the repairs and
the migrations name nodes too. The fields: `Rev`, the store revision of the
snapshot; `SpRevision`, the SP's `SpRev` revision in that snapshot, zero
when the key is absent; `Conf`; `Cntlrs` by cntlr id from `cntlr_id_list`;
`Slices` by slice id from `slice_id_list`; `Tds` in `td_name_list` order,
with `TdNames` naming each entry; `Subsystems` by nqn; `Clones`, `Xfers` and
`Migrs` by name; `Repairs` by name from `repair_name_list`, keeping only the
keys the list names, since no writer leaves another under the prefix and
nothing could reach one; `CloneBmIdx`, the clone chunk addresses present
(keys only) with their mod revisions, one `BmChunk` per chunk carrying its
slice index, its index and its `ModRev`; `DnByAddr`, the `DnConf` of every
side's `addr_port` of the SP, read in this order: the slices' sides, the
sides of the repairs' new legs in `repair_name_list` order and the sides of
the migrations' new legs in `migr_name_list` order; and `CnByAddr`, the
`CnConf` of every cntlr's. A missing `SpConf` returns `ErrNotFound` (the SP
is being deleted; the rev key's delete follows). A key the load looks for
and does not find is reported in `Missing`, in the order the load reads it —
the sub-objects the `SpConf` lists that it reads by point reads, then its
thin devices and repairs, which it ranges, then the node records — and the
load still succeeds. The caller decides: on a live SP a missing record that
a list of the `SpConf` names stops the sp role's fan-out and the rest of its
pass after the gates until it is back (RW14, AR1); past a node record,
which no list names, and past any record of a latched SP the fan-out drives
what it can, RW14 leaving idle the children the snapshot cannot resolve and
logging the keys, and a latched SP's drain judges the keys it needs itself
(SPD12). The gateway's status read loads with `LoadSp` too, and lists each
`Missing` key and an absent rev key as a lost record (`gateway.md` GW20).
`SpRevision` is the revision the loaded state belongs to, for RW14's
revision guard; the rev key is not a listed sub-object, so an absent one is
no `Missing` entry. `LoadSpWithoutNodes` is the same load without the node
records, the reaction pass's (AR1): it leaves `DnByAddr` and `CnByAddr`
empty and reports no node key in `Missing`, and `LoadNodesAt` reads them
into that state later, in a snapshot pinned to the same `Rev`. Clone bitmap
**values** are never loaded here — pushes read one chunk at a time (BM3).
Clone bitmap indexes come from a keys-only scan (`RangeKeysAtRev`, EU2)
performed **outside** the STM at the same store revision: the STM cannot
range, and the pin is what keeps the reads consistent — the set of indexes
is not append-only, since the clone drain deletes chunk keys, nor is the set
of repairs, so every scan is served at the snapshot's own revision and never
at a newer one. The loader parses each key with `ParseCloneBmKey` (MD2), and
a key it rejects is skipped silently, so one stray key of another shape
never fails a whole SP load.

MD4. **Capacity keys** (`architecture.md`, Capacity index keys, and
`architecture.md`, DN bins). `DnBinIdx` maps a free extent count to its bin
under the cluster's `DnBinConf`, reporting not ok below the smallest bin;
`DnAllocatable` and `CnAllocatable` implement the presence rule verbatim
(a disk node's store formatted, pointer-list cap, `err_epoch` set,
`disabled`, free floor), so a disk node has no capacity key, and no side is
placed on it, before its agent has reported its store (`DnConf.formatted`,
RW13). `MaintainDnCapacity` takes the `addr_port` as a parameter — a
capacity key embeds it and `DnConf`, which is keyed by it, does not carry it
— and deletes the key implied by the old record (if the old record is
allocatable) and puts the key implied by the new one (if allocatable; the
value, `DnCapacityValue`, holds the location alone); `MaintainCnCapacity`
likewise, with `CnCapacityValue`. Both are idempotent and are called by
every op that changes an input of the rule, inside that op's STM, and the
cluster's stored `DnBinConf` that `MaintainDnCapacity` reads is gated
before the op's first write, by the op or by its caller (`architecture.md`,
Common validation): a key embeds the bin of its write, so another ladder
would name a key nothing wrote and leave the live one behind. The old record
is the record as read in the same STM, which is what makes the delete
target exact.

MD5. **Allocator** (`architecture.md`, Finding DN candidates, and
`architecture.md`, Finding CN candidates, verbatim). `FindDnCandidates` scans
for a DN able to hold the requested extents, honouring the black and white
lists; its `excludeLocs` seeds the taken locations, so the caller's own
failure domains are excluded before the walk starts. `FindDnCandidatesAntiAffine` is
the two-tier rule of `architecture.md`, Per-operation allocation: tier 1
with the exclusion; tier 2 rescans without it when tier 1 yields fewer than
the required count — the DNs the caller must actually place, never the
oversampled candidate count — and its candidates are merged **behind** tier
1's, so a distinct-domain DN tier 1 found is never dropped; it reports
whether tier 2 ran. `FindCnCandidates` scans for a CN outside the SP's own
CN endpoints, its `excludeLocs` working as for DNs, and its two-tier twin
`FindCnCandidatesAntiAffine` runs tier 2 when tier 1 finds no CN at all
(every cntlr pick places one) and relaxes the location exclusion only,
never the SP's endpoints, the black list or the white list. A `Cand`
carries the endpoint, the location, the free extents and the bin index;
`PickRandom` picks from a candidate list. The scans are plain descending
`Range`s **outside** any STM. `SharedNqnCnAddrs` lists the CNs of the
cntlrs of every other pool of the cluster that holds a subsystem of one of
the pool's NQNs, which a cntlr pick black-lists (`architecture.md`, Finding
CN candidates): one range of the cluster's pool records and a point read
of each such pool's cntlrs, outside any STM too. Because the picked node's
free count is part of its capacity key, every op of MD6 re-validates a pick
by getting the exact capacity key the scan saw: gone means an
`ErrPrecondition` with `ReasonCandidateChanged`, on which the caller
rescans and retries the scan and the STM as one unit (the candidate unit of
`architecture.md`, Storage pools) — save that `GrowSlice` and
`ReplaceCntlr` keep a stale pick's own refusal: a record that is gone, a
node not allocatable or one short of extents answers with that refusal's
reason: on `GrowSlice` the gateway's `FAILED_PRECONDITION` with no new scan
(`gateway.md` GW7) or, from the worker's auto-grow, a `reaction skipped`
record carrying the op's own reason (AR2, AR6), and on `ReplaceCntlr` such
a record (AR2, AR7); only the new leg of `CreateRepair` and
`CreateMigration` turns those three into `candidate changed`.
`ReplaceCntlr` fails with the same reason when the plan the scan ran
against has moved: a surviving cntlr of the SP sits on a CN outside the SP
endpoints it is handed (MD6). `CreateRepair` and `CreateMigration` fail
with it when the group holds a DN outside the group DNs they are handed
(`NewLegPick`), and when the pick has gone stale in any other way since the
scan — its record deleted, the DN not allocatable, or short of extents
(MD6).

MD6. **Internal mutations.** Each is **one** `RunSTM` (`FlipCreated`: one
per `MaxFlipCreatedPerTxn` tds, RW19; `SetLegUuids` and
`LowerFutureErrEpochs`: one per `LowerRecordsPerTxn` records), re-validates
every precondition it lists (MD7), and bumps exactly the revisions the
equivalent RPC bumps (`architecture.md`, `service Gateway` — RPC
specifications, and `architecture.md`, Workers); `WithdrawGrow`, which the
gateway's `WithdrawGrow` runs as `WithdrawGrowAsked`, with no store data
space, bumps the SP's and those of every node it touches, as `GrowSlice`
does. `now` is the caller's unix seconds; thresholds are resolved inside
from `SpConf.event_threshold` with the defaults of `architecture.md`, Common
validation. The shard and the sp id address the `SpRev` key; the sp name
the `SpConf`. The ops a gateway call runs are shared mutations this worker
runs too: `GrowSlice` (AR6); `WithdrawGrow` (AR6), which the gateway runs
as `WithdrawGrowAsked`; the repair ops `CreateRepair`, `FinishRepair`,
`CancelRepair` and `SetRepairAbort`, which it runs on its own repairs
(AR8); `FinishMigration` and `CancelMigration`, which it runs to end the
migration of a group whose leg it repairs and to delete an ABORTED
migration (AR8); and `LatchClone`, the latch `DeleteClone` stages, which
this worker's `LatchCopiedClone` stages in a transaction of its own
(CLD13) — a body staged into its caller's transaction, not an op, so it
takes no expected revision, the gateway checking the token itself
(`gateway.md` GW6); save `ForceStartGroup`, `ConfirmLegWipe`,
`SetGrpOperatorInCharge`, `ForceCancelMigration` and `CreateMigration`, the
bodies of the gateway's `ForceStartGroup`, `ConfirmLegWipe`,
`UpdateGroupOperatorInCharge`, forced `CancelMigration` and
`CreateMigration`, which this worker never runs: its pass clears the mark
and the confirmations the first two write (`ClearForcedStart`,
`ClearLineageOks`, AR13), reads the flag the third writes (AR8), never
forces a cancel (AR8) and starts no migration. The ops a gateway call runs
take an expected revision: when non-zero the STM re-checks `SpRev.revision`
against it first, after the cluster conf's check in the ops that take one
(`ErrPrecondition` with `ReasonStaleRevision` on mismatch); zero skips the
check — the caller's opt-out, which `gateway.md` GW6 defines for the public
RPCs; this worker's own calls pass zero. The four ops that mint ids —
`GrowSlice`, `ReplaceCntlr`, `CreateRepair` and `CreateMigration` — take
them through `TakeSpIds` and require the pool's `next_id` to have every id
they take left (`ReasonNoIdLeft` otherwise; `architecture.md`, Globals: id
allocation + shard buckets).

A repair's and a migration's new leg lives in its record, a full `Leg` with
its one side, until the finish puts it in the group's `leg_list`, so its
health epochs and its side's provisioned flag have writes of their own —
`SetRepairLegErrEpoch`, `SetRepairSideErrEpoch` and `FlipRepairProvisioned`;
`SetMigrationLegErrEpoch`, `SetMigrationSideErrEpoch` and
`FlipMigrationProvisioned` — and no slice-keyed op walks a repair or a
migration. Each takes the record's name and its id (`rep_id`, `migr_id`),
which proves the record is the one whose leg the caller observed: a record
finished or cancelled and created again under the name is another one. A
repair's and a migration's group is always a slice's, named by the repair's
`slice_id` and `grp_id` or by the slice group that holds the migration's
moved side (`src_side_id`); a group holds at most one repair or one
migration, so its legs change one at a time (`architecture.md`, [D22]).
The sp worker writes the health
epochs of the new legs and their sides through those twins (HL2) and runs
RW18's flip of their sides through the two flips.

Each op names the check of the pool it makes. The **reaction checks** are
the SP existing with its id, not `deleting`, and its `sp_level` below
`SP_LEVEL_NO_STORE`, where reactions stop (AR3): `Failover`, `HandOver`,
`RepromotePrimary`, `GrowSlice`, `WithdrawGrow` and `ReplaceCntlr` make
them. The **any-level checks** are the SP existing with its id and not
`deleting`, at any `sp_level`, so that an operator can finish, abort,
cancel, force-start and confirm at the levels where reactions stop, and the
pass's steps that only follow the primary's report run there: the repair,
migration, forced-start, lineage, scrub, mark and release-phase ops make
them, `CreateRepair` and `CreateMigration` adding a level gate of their
own; the sp drain deletes a deleting pool's repairs (SPD15) and migrations
(SPD16) itself. The
epoch writes of a new leg and its side take an SP that exists with its id,
at any level and while it is deleting, as the other epoch writes read their
record whatever its pool's state. A repair or a migration the pool lists
whose key is missing is refused ("repair record missing", "migration record
missing") by every op that reaches it through the pool's list, a lost
invariant key (`architecture.md`, Key table), never `ReasonRepairNotFound`
or `ReasonMigrationNotFound`, which name an object the pool does not list;
the flips, which read the record's key alone, skip it as gone.

* `SetDnErrEpoch` and `SetCnErrEpoch` require the record to exist and to
  name the `dn_id` or `cn_id` the caller gives, a record of another node at
  the address being refused as an absent one is. With a
  non-zero epoch they set it only when the stored value is zero (the threshold
  clock never restarts); with a zero epoch they clear it. They run
  `MaintainDnCapacity` or `MaintainCnCapacity` over the old and new records.
  **No rev bump** (`architecture.md`, Revision keys and the sync fan-out). No
  write when unchanged.
* `SetCntlrErrEpoch` requires the record to exist and applies the same
  set-or-clear rule on the `Cntlr`; a non-zero epoch older than the
  record's `primary_epoch` is set as the `primary_epoch`, so an epoch it
  sets never predates the record's `primary_epoch` at that write (HL10). A
  stored one can be older than the record's `primary_epoch` all the same:
  a re-enable or a level's return writes a new `primary_epoch` and keeps
  an `err_epoch` of another time than the old one (HL10), and AR4 lowers
  an `err_epoch` later than its clock but no `primary_epoch`. When its
  settle argument is set and the
  epoch is zero, it also clears `settling` in the same STM (HL2) — a settle
  with a non-zero epoch clears nothing; no bump; no write when unchanged. A
  write that moves the cntlr into or out of the discovery listing
  (`architecture.md`, [D18]) — the `err_epoch` of an enabled standby set or
  cleared — also rewrites the SP's `CdcEntry` records in the same STM. The op
  finds the SP by its id, through its `SpName` record to a `SpConf` that must
  still carry that id; an SP whose records are gone, or whose name another SP
  holds, has none to rewrite, and the cntlr is written alone. This rewrite,
  and those of `Failover`, `HandOver` and `ReplaceCntlr`, sets every entry's
  `nvme_tr_conf_list` by the listing rule from the cntlrs the STM reads, its
  own writes included, and puts only an entry whose list changes. A
  `Subsystem` of `nqn_list` that is missing fails the op, because the
  entry's key needs its `ss_id` and an op never writes half of what it owes;
  a missing `CdcEntry` is skipped, where the gateway's writers rebuild it
  (`architecture.md`, [D18]).
* `SetLegErrEpoch` and `SetSideErrEpoch` require the slice to exist and the
  leg or side to be found in any group's `leg_list`; the same rule on the
  embedded record; they rewrite the `Slice`; no bump.
* `SetRepairLegErrEpoch` and `SetRepairSideErrEpoch` take the repair's name
  and `rep_id` and a new leg's or its side's id;
  `SetMigrationLegErrEpoch` and `SetMigrationSideErrEpoch` the migration's
  name and `migr_id` and its new leg's or its side's id. Each requires the
  SP to exist with its id, at any level and while it is deleting; the record
  listed, its key present and carrying that id ("repair id changed";
  `ReasonMigrationGone` for a migration); and the leg or side in it ("leg
  not found", "side not found"). The same set-or-clear rule; they rewrite
  the `Repair` or the `Migration`; no bump; no write when unchanged.
* `LowerFutureErrEpochs` takes the reader's clock and a list of
  `EpochRecordRef`s, each a cntlr, a slice, a repair or a migration, and
  writes the clock over every health epoch later than it in those records:
  a cntlr's, a slice's legs and sides, a repair's or a migration's new legs
  and their sides (AR4). It runs one STM per `LowerRecordsPerTxn` records,
  in the list's order, so the widest pool's cntlrs and slices commit in
  the first, its repairs and migrations following in the list's order, and
  reads each epoch again in its STM, so
  an epoch cleared or lowered since the caller's load stays, and a zero is
  never set; a record that is gone is skipped. It is the one write that
  replaces a stored non-zero epoch with another. It returns how many it
  lowered, on an error those the STMs before it lowered; no bump, no level
  check.
* `FlipProvisioned` takes a list of `SideRef`s and requires the slice to
  exist: every listed side still `provisioned` false is set true; `SpRev` is
  bumped once iff it writes any. It returns the sides actually flipped and
  the revision its bump wrote, so the `flip applied` record can name each,
  at that revision (RW18; Log records). Its one STM, when it flips a side in
  each of `MaxSliceCntPerSp` widest slices, carries as much as the request
  that sizes `EtcdMaxRequestBytes` (Constants this document owns).
* `FlipRepairProvisioned` takes one `RepairSideRef` — the repair's name and
  `rep_id`, the new leg's id and the side's id — and `FlipMigrationProvisioned`
  one `MigrationSideRef`, its migration twin, and each makes the any-level
  checks. Each skips, and fails nothing, a record that is gone or carries
  another id, a leg or a side the record does not hold, and a side already
  `provisioned`; otherwise it sets the side `provisioned`, bumps `SpRev`
  once and returns that it flipped and the revision its bump wrote. One
  side per call: a repair and a migration are records of their own, so a
  flip over every one of a pool would be as wide as the pool's groups.
* `FlipCreated` takes a list of `TdRef`s (name and td id) and commits them
  `MaxFlipCreatedPerTxn` at a time in list order, one STM each (RW19): it
  skips a candidate whose key is absent, whose `td_id` differs, or that is
  already `created`; sets `created` on the rest; each STM bumps once iff it
  wrote, since a snapshot volume's namespace is attached only once its
  record says created and every cntlr's request carries the flag; it
  returns the tds actually flipped, as above — on an error, those of the
  STMs that committed before the failing one, which the sp worker does not
  log (RW19).
* `MarkGroupsCreated` takes a list of `GrpRef`s (a slice and a group id) and
  `MarkStoresCreated` a list of slice ids, and no expected revision: each
  flag only records that the primary created the group's mirror or the
  slice's store, which no later write of the pool makes false, and the
  primary starts, never creates, the mirror of a group that carries it, and
  loads, never creates, the store of a slice that carries it. Each makes the
  any-level checks, skips, and fails nothing, a slice or a group that is
  gone, sets `created` or `store_created` where it is not set, bumps `SpRev`
  once when it set any, so the fan-out hands every cntlr the flag, and
  returns how many it set and the revision its bump wrote, writing nothing
  when it set none (AR15). Its one STM reads and writes each slice once, so
  `MarkGroupsCreated` flagging a group in each of `MaxSliceCntPerSp` widest
  slices is the request that sizes `EtcdMaxRequestBytes` (Constants this
  document owns).
* `SetLegUuids` takes a list of `LegUuid` edits, each a `LegRef` — a group's
  leg by its slice, or a repair's or a migration's new leg by the record's
  name, exactly one of the three — and the uuid the primary's mirror gave
  the leg's slot, and no expected revision. It makes the any-level checks,
  and commits the edits' records `LowerRecordsPerTxn` to an STM, in the
  order the edits first name them, each STM that wrote a uuid bumping
  `SpRev` once, so every cntlr's request carries the uuid by which an agent
  finds a slot whose leg bdev is gone. It skips, and fails nothing, a record
  or a leg that is gone, a ref that names no record or more than one, and a
  leg that already holds the uuid; it returns how many it wrote and the
  revision the last bump wrote — on an error, the STMs before the failing
  one staying committed.
* `SetDnFormatted` takes the DN's address and `dn_id` and the cluster conf,
  and requires the cluster conf valid, checked first, and the record to
  exist and name that `dn_id` ("dn not found"). It sets `formatted`, which
  nothing clears, runs `MaintainDnCapacity` over the old and new records, so
  the DN's capacity key appears in the same transaction, and bumps the DN's
  `DnRev`, since its `SyncupDn` carries the flag: once it is set the agent
  never creates a store over a disk whose store does not load. A flag
  already set writes nothing (RW13).
* `Failover` requires the reaction checks; the old and the new cntlr to
  differ ("old and new cntlr are the same": a primary that stays takes a new
  term through `RepromotePrimary`); the old cntlr `primary`; and, unless the
  old cntlr is `disabled` (a disabled primary is the AR5 trigger on its
  own, `architecture.md`, Cntlrs, and waits out no threshold), its
  `err_epoch` set ("old cntlr is healthy and enabled") and `now` minus that
  epoch at least the threshold — `cntlr_unhealthy` when the old cntlr is
  `settling` and `cntlr_unhealthy` exceeds `primary_unhealthy`, else
  `primary_unhealthy` — "primary_unhealthy not reached" resp.
  "cntlr_unhealthy not reached for a settling primary" (AR5); the new cntlr
  is not `primary`, not `disabled`, has `err_epoch` zero **and** has the
  smallest `cntlr_id` among all such cntlrs but the ones the caller passes
  over (`FailoverPassingOver`; `Failover` passes over none): the worker
  hands it the standbys whose agents refuse their own `SyncupCntlr` (AR5,
  HL9), those whose latest answer is unknown object (AR5, RW5), those whose
  report says their sweep left a stack of the cntlr (AR5), those that reach
  no leg of some group while another candidate stands and those that reach
  fewer legs than the candidate (AR5), and those on a controller node whose
  record carries a health epoch while a candidate on a node with none
  stands (AR5); no STM sees why any of those is passed over, but for the
  node's health epoch, which the STM could read and takes on the worker's
  word as the rest. It flips both `primary` booleans; the revision its own
  bump writes becomes the new cntlr's `primary_revision`, the pool's new
  term, and the old cntlr's `demoted_revision`, whose `primary_revision`
  goes to zero (RW22); it writes its `now` as the new cntlr's
  `primary_epoch` and clears the old one's (HL10); it sets the new cntlr's
  `settling` and clears the old one's (HL2), clears both cntlrs'
  `replaced_revision` and `replaced_cntlr_id` (RW22), and sets both cntlrs'
  `release_phase` NONE — a takeover sends the old primary no release, and a
  standby elected in the middle of its own handover leaves it; it
  rewrites the SP's `CdcEntry` records as
  `SetCntlrErrEpoch` does — which takes an enabled old primary with an
  `err_epoch` out of them, until its next clean round lists it again as a
  standby (HL2), while a disabled one left them with its disable — and
  bumps `SpRev` (`architecture.md`, Automatic reactions). The own verdict
  AR10 asks for is not re-checked: no STM sees it (AR5).
* `HandOver` takes the old primary, the new cntlr, `now` and the standbys
  passed over, and is `Failover`'s transaction without its threshold: the reaction
  checks, the two cntlrs differing, the old cntlr `primary`, `disabled`
  ("old cntlr is not disabled": the trigger's disable is checked again in
  the transaction, as `Failover` checks its trigger, so a primary an
  operator enabled again since the caller's pass keeps the role) and with a
  zero `err_epoch` ("old cntlr is unhealthy": an unhealthy primary is taken
  over, never handed over), the new one elected and promoted as `Failover`
  elects and promotes it; the old cntlr's `release_phase` becomes
  `RELEASE_PHASE_HOLD_SENT`, so its request carries release HOLD and it
  releases its stack while its listener stays optimized (RW22). The rest of
  the trigger, the old primary's report carrying its term served, is the
  caller's, read from its own pass, which no STM sees (AR5).
* `RepromotePrimary` takes the primary, `now` and the standbys passed over
  (AR5's, and under AR5's second refusal the candidate it holds the role
  from), and requires the reaction checks; the cntlr to exist, be `primary` and
  not be `disabled`; AR5's unhealthy trigger at `now`, by `Failover`'s
  threshold rule; and no failover candidate, passing over the cntlrs it is
  handed as `FailoverPassingOver` does ("failover candidate exists"). The
  revision its own bump writes becomes the cntlr's `primary_revision`, a new
  term under which its agent builds afresh, since an agent never serves an
  old term again, and `now` its `primary_epoch` (HL10); the cntlr is marked
  `settling` and its `err_epoch` is cleared, so that the new term is judged
  afresh and AR5 does not
  re-promote it on every pass while its agent builds; `SpRev` is bumped
  once, and the discovery records stay as they are, the cntlr staying the
  listed primary. It returns the new term (AR5).
* `SetReleasePhase` takes a cntlr, the phase the caller read and the one it
  writes: one step on, in RW22's order, or back to NONE from any phase,
  RW22's end of a handover whose old primary does not answer; any other
  step is refused ("not a handover step"), as is a move of a primary to any
  phase but NONE. It makes the any-level checks, since the reports move a
  handover under way on whatever the level (RW22's end of one whose old
  primary does not answer runs only where reactions run, AR3), and is a
  compare and set: a cntlr that is gone, or whose stored phase is not the
  one read, is skipped. It bumps `SpRev` only when the release the cntlr's
  request carries changes
  (`model.ReleaseModeOf`), and returns whether it wrote and the revision its
  bump wrote (RW22).
* `ClearCntlrDemotion` takes a cntlr id and a revision, and clears the
  cntlr's `demoted_revision` only while the record still carries that
  revision there, and its `replaced_revision` with its `replaced_cntlr_id`
  only while `replaced_revision` carries it, with no expected revision and
  no bump of any revision, since no agent reads the fields; a cntlr that is
  gone is no error (RW22).
* `GrowSlice` takes the slice, the store's data space the primary reported
  for it (`model.StoreDataBytes`), the cluster conf, the picked legs and the
  time `now`, and requires the expected revision as in the preamble; the
  reaction checks; the SP's `bdev_conf` and the cluster conf both valid
  (`architecture.md`, Common validation — the two checks sit at the top of
  the STM, ahead of its first put, so a refusal aborts with
  `ErrPrecondition` and commits nothing); the slice listed and present; AR6's
  pending rule re-applied in-STM against the data space handed in, a grow
  being refused while the store does not count the slice's newest data group
  (`GrowPending`, `ReasonGrowPending`; the gateway passes the largest value,
  since a user-driven grow is not so gated, `architecture.md`, GrowSlice);
  the slice below the
  pool's `max_data_groups` data groups (`GrpListFull`, `ReasonGrpListFull`);
  the newest data group, when it is a grown one, with no leg whose sides
  are all still not provisioned (`GroupNotReady`, `ReasonGrowNotReady`); a
  first data group to size the grow by (`ReasonNoDataGroup`); one pick per
  leg of the pool's mirror (`PoolLegCnt`), on distinct DNs, every picked DN
  allocatable, with at least the new group's `ext_cnt` free and its
  capacity key unchanged; every cntlr's CN with at least that `ext_cnt`
  free (`ReasonCnBudgetShort`). A slice grows data groups only: its
  metadata group is fixed at its creation. The new group takes the slice's
  first data group's `ext_cnt` and `data_size`, the sizes the slice's store
  grows by (`architecture.md`, GrowSlice); ids come from
  `TakeSpIds`, the group's and a leg and a side per pick; the new `Group`
  carries `now` as its `grow_epoch` and one `Leg` plus `Side` per pick
  (`leg_idx` from zero, `provisioned` false, `addr_port`, `dn_id` and
  `nvme_tr_conf` from the DN); DN bookkeeping (`side_ptr_list`,
  `free_ext_cnt`, capacity, a `DnRev` bump each); CN budgets
  (`free_ext_cnt`, capacity, a `CnRev` bump each); the `Slice` and the
  `SpConf`; a `SpRev` bump.
* `WithdrawGrow` takes the slice, the group's id, the store's data space and
  the cluster conf, and requires an expected revision checked as the
  preamble's ops check theirs, which the worker passes as zero; the reaction
  checks; the SP's `bdev_conf` and the cluster conf both valid; the slice
  listed and present; the group the newest data group of the slice, with an
  older one before it ("no grown group" otherwise; "not the newest group");
  the store not counting the group (`GrowUncounted`, "grow not pending"), a
  check `WithdrawGrowAsked`, the operator's version, which takes no store
  data space, leaves out, since the next two already prove it; the group
  not `created` ("group created") and a leg whose sides are all not
  `provisioned` ("no leg provisioning"), so that no mirror has been built
  from it, the primary building a mirror only from provisioned sides; and
  the group to carry no repair (`ReasonGrpHasRepair`), no migration
  (`ReasonGrpHasMigration`), no forced-start mark and no
  `operator_in_charge` (`ReasonGrpOperatorInCharge`). It pops the group off
  the tail of the data list, gives every side back to its DN through the DN
  ledger (`side_ptr_list`, `free_ext_cnt`, capacity, a `DnRev` bump each),
  gives the CN of every current cntlr the group's share of its charge back
  (`free_ext_cnt`, capacity, a `CnRev` bump each; a cntlr created or
  replaced after the grow carries a charge of the whole footprint, the group
  included, and a cntlr or CN record that is gone is skipped), puts the
  `Slice` and bumps `SpRev`. The gateway's `WithdrawGrow` runs it as
  `WithdrawGrowAsked` (`architecture.md`, WithdrawGrow).
* `ReplaceCntlr` takes the old cntlr, the picked CN, the SP's CN endpoints
  the scan ran against, whether the new cntlr is primary and `now`, and
  requires the reaction checks; the old cntlr's `err_epoch` set and `now`
  minus it at least `cntlr_unhealthy`, the old cntlr not `disabled`, and
  its `release_phase` NONE ("old cntlr hands its role over": the old
  primary of a planned handover under way, RW22); if the old cntlr is `primary`: the new one
  requested primary and no failover candidate existing, by `Failover`'s
  election with the standbys the caller passes over left out
  (`ReplaceCntlrPassingOver`; `ReplaceCntlr` passes over none, AR7); every
  cntlr of the SP but the old one on a CN among the handed endpoints, the
  plan the pick's scan ran against (else `ReasonCandidateChanged`, MD5: a
  cntlr committed after the caller's snapshot, whose CN and domain the scan
  could not exclude; only a gain is checked, and ahead of "cn already hosts
  a cntlr"); the picked CN allocatable with free extents at least the SP
  footprint (the sum of `ext_cnt` over all groups of its slices), not
  hosting a cntlr of this SP, its capacity key unchanged. It deletes the old
  `Cntlr` (its CN, if the record still exists: pointer out, footprint back,
  capacity, `CnRev`); creates the new `Cntlr` with the old one's
  `cntlid_slot`, `primary` as requested, `disabled` false, `settling` equal
  to `primary` (HL2) and, when primary, its own bump's revision as its
  `primary_revision`, the pool's new term, `now` as its `primary_epoch`
  (HL10), and, when the old cntlr is the
  primary, that revision as its `replaced_revision` and the old cntlr's id
  as its `replaced_cntlr_id` (RW22), its `cntlr_id` the next id (new CN:
  pointer in, footprint out, capacity, `CnRev`); rewrites the SP's
  `CdcEntry` records as `SetCntlrErrEpoch` does, which drops the old cntlr
  and lists the new one; the `SpConf`; one `SpRev` bump for both halves.
  The pool's cntlr set changes, from which other pools' requests derive
  (RW16), so the same STM bumps the `SpRev` of each pool of the cluster a
  clone of this pool copies from, whose transfers admit its cntlrs as
  clone-source hosts, and of each pool the caller names as holding a clone
  of one of this pool's transfers, found by a scan of the cluster's clone
  records (`ClonePrefix`), as no STM can range. A clone charges no CN. Its
  STM is past etcd's default transaction cap at the ceilings (Constants this
  document owns). Nor is AR10's own verdict re-checked here (AR7).
* `CreateRepair` takes the repair's name, the group's slice and id, the bad
  leg, the new leg's pick (`NewLegPick`: a DN and the group's DNs its scan
  ran against) and the cluster conf, and requires the cluster conf
  valid, checked first; the expected revision as in the preamble; the
  any-level checks and the name's level gate (`CreateRepairLevelGate`; a
  name with the reserved prefix, the worker's repair, is refused from
  `SP_LEVEL_NO_STORE` up, where reactions stop; an operator's from
  `SP_LEVEL_NO_MIRROR` up, where no mirror is built for the new leg to
  join; `architecture.md`, Repairs); the name in neither
  `repair_name_list` nor a key (`ReasonRepairExists`); the slice to hold
  the group; for a name with the reserved prefix, the group's
  `operator_in_charge` flag clear (`ReasonGrpOperatorInCharge`), an
  operator's name never refused for it; the group with no repair
  (`ReasonGrpHasRepair`) and no migration (`ReasonGrpHasMigration`); the
  bad leg in `leg_list` with exactly one side ("bad leg has no single
  side") and its `err_epoch` set ("bad leg is healthy: use a migration").
  The new leg checks the plan before the pick: a DN of the group outside
  the handed DNs is `ReasonCandidateChanged` (MD5), a gain since the
  caller's snapshot that its scan could not exclude, checked ahead of the
  address-based "dn already in the group", which then fires only for a pick
  inside the caller's own plan; and the pick is re-validated with
  `checkDnPick`'s `vanishedIsChanged`, a DN deleted, not allocatable or
  short of extents since the scan being `ReasonCandidateChanged` too.
  It takes three ids through `TakeSpIds` — the `rep_id`, the leg id and the
  side id, in that order —, gives the `Leg` the next unused `leg_idx` of
  the group and an unprovisioned `Side` carrying its DN's `dn_id` and
  listener, and charges the DN the group's `ext_cnt` (`side_ptr_list`,
  `free_ext_cnt`, capacity, `DnRev`). It writes the `Repair`,
  `REP_STAGE_CREATED` with its flag clear; the slice with the group's
  `rep_name`; the `SpConf` with the name listed; a `SpRev` bump; and returns
  the `rep_id` and the new leg's id. No CN.
* `FinishRepair` takes the name, the `rep_id` its caller read and the
  cluster conf, and requires the cluster conf valid (`architecture.md`,
  Common validation, checked first, so a refusal writes nothing); the
  expected revision; the any-level checks; the repair listed and its key
  present; the stored `rep_id` the one given, `repair id changed`
  otherwise, ahead of the stage, since the caller's proof is of that record
  and a repair cancelled and made again under the name is another;
  `REP_STAGE_STARTED`, any other stage refused with its name; its slice
  holding its group, the group naming the repair; one bad leg, in
  `leg_list` with one side, and one new leg. The caller has read the
  replace whole in the primary's latest report, at or past the pool's
  revision (`RepairInfo.whole`: the new leg healthy and the bad leg gone
  from the mirror), which no STM sees: the gateway and the worker finish
  only then (AR8). The new leg takes the bad leg's position in `leg_list` and its
  `leg_idx`, and keeps its own leg id, side, uuid and `err_epoch`. The bad
  leg's side goes back to its DN through the DN ledger (the group's
  `ext_cnt`, pointer out, capacity, `DnRev`), and the bad leg's marks leave
  the group with it: a forced-start mark that names it, and every lineage
  confirmation of it; a mark that names the new leg stays, the leg keeping
  its id in its new place. The `Repair` key and its list entry go, the
  group's `rep_name` is cleared, and `SpRev` is bumped; it returns the
  `rep_id`.
* `CancelRepair` takes the name and the cluster conf, and requires the
  cluster conf valid, checked first; the expected revision; the any-level
  checks; the repair listed and its key present; `REP_STAGE_ABORTED`, any
  other stage refused with its name — the primary has confirmed that the
  running mirror holds the new leg in no slot, so taking it away changes
  nothing the mirror holds; its slice holding its group, the group naming
  the repair. The new leg's side goes back to its DN through the DN ledger
  (the group's `ext_cnt`, pointer out, capacity, `DnRev`), and the new
  leg's marks leave the group with it. The `Repair` key and its list entry
  go, the group's `rep_name` is cleared, and `SpRev` is bumped; it returns
  the `rep_id`.
* `SetRepairAbort`, the body of `TryToAbortRepair`, takes the name and
  requires the expected revision; the any-level checks; the repair listed
  and its key present; `REP_STAGE_CREATED` or `REP_STAGE_STARTED`, an
  ABORTED repair refused with its stage; and, for a flag not yet set, its
  slice holding its group and the group's forced-start mark naming no new
  leg of the repair, since the abort takes that leg out of the group and
  the mark could never act (`architecture.md`, Repairs). It sets
  `try_to_abort` and bumps `SpRev`, so the primary fails the new leg while
  it fills, a new leg the replace has already made healthy staying and the
  repair then ending whole, and returns the `rep_id`; a flag already set is
  answered with no write and no bump.
* `SetRepairStage` takes the name, the `rep_id` the primary's verdict named
  and the stage to move to, and no expected revision: the worker converges
  on what the store holds. It requires the any-level checks; the repair
  listed and its key present; that `rep_id` ("repair id changed": a repair
  finished or cancelled and created again under the name is another
  repair); a move from `REP_STAGE_CREATED` to `REP_STAGE_STARTED`, or from
  CREATED or STARTED to `REP_STAGE_ABORTED` with the stored flag set
  ("abort flag not set"), a move from any other stage refused with its name
  and any other stage being "not a stage move". It writes the `Repair` and
  bumps `SpRev`, since every cntlr's request carries the record (AR11).
* `CancelAndCreateRepair` runs `CancelRepair`'s checks and writes and then
  `CreateRepair`'s, over the state the cancel left, in one STM with no
  expected revision, each raising `SpRev`; a refusal of either commits
  neither (AR8's drive step).
* `SetGrpOperatorInCharge`, the body of `UpdateGroupOperatorInCharge`, takes
  the group's slice and id and the flag's value, and requires the expected
  revision; the any-level checks; the slice holding the group. It sets the
  group's `operator_in_charge` to the value, writes the slice and bumps
  `SpRev`, as the call's spec says (`architecture.md`, Repairs); a group
  whose flag already holds the value is answered with no write.
* `CreateMigration` takes the migration's name, the moved leg's side, the
  new leg's pick (`NewLegPick`) and the cluster conf, and requires the
  cluster conf valid, checked first; the expected revision; the any-level
  checks and an `sp_level` below `SP_LEVEL_NO_MIRROR` ("sp level builds no
  mirror": the primary's mirror runs the replace, so a migration created
  there would stay COPYING and its cancel never reach ABORTED); the name in
  neither `migr_name_list` nor a key (`ReasonMigrationExists`); fewer than
  `MaxMigrCntPerSp` migrations in the pool (`ReasonMigrationCeiling`); the
  side the one side of a leg of a slice group ("side not found", "leg has
  no single side"); and the group with no repair (`ReasonGrpHasRepair`) and
  no migration (`ReasonGrpHasMigration`). The new leg is placed as
  `CreateRepair` places its own, the plan and the pick checked the same
  way, with three ids — the `migr_id`, the leg id and the side id. It writes
  the `Migration`, `MIGR_STATE_COPYING` with its flag clear, holding the
  new leg and both side ids; the `SpConf` with the name listed; the DN's
  bookkeeping; a `SpRev` bump, since every cntlr's request carries the
  migration and the primary replaces the old leg with the new one once its
  side is provisioned; and returns the `migr_id` and the new leg's id
  (`architecture.md`, Migrations).
* `FinishMigration` takes the name, the `migr_id` the caller read (zero for
  any) and the cluster conf, and requires the cluster conf valid, checked
  first; the expected revision; the any-level checks; the migration listed,
  its key present and carrying that id (`ReasonMigrationGone`); and
  `MIGR_STATE_WHOLE` (`ReasonMigrationNotWhole`): the sp worker writes WHOLE
  only from a report of the running mirror holding the new leg healthy and
  the old leg in no slot, so a finish never frees a copy the mirror still
  needs. The new leg takes the old leg's place in `leg_list` and its
  `leg_idx`; the old leg's side goes back to its DN through the DN ledger
  and its marks leave the group with it; the `Migration` key and its name in
  `migr_name_list` go; the slice and the `SpConf` are written and `SpRev` is
  bumped (AR8).
* `CancelMigration` takes the same and makes the same checks to the record;
  a WHOLE migration is refused (`ReasonMigrationWhole`: its old leg has left
  the mirror, and only the finish ends it). On an ABORTED one it ends the
  migration: the new leg's side goes back to its DN through the DN ledger,
  the new leg's marks leave the group, the `Migration` key and its name go,
  `SpRev` is bumped, and it reports that it deleted the record — the
  gateway's `CancelMigration` and the worker's pass make the same write. On
  a COPYING one it sets `try_to_abort` and bumps `SpRev`, so the primary
  fails the new leg while it fills; a flag already set is answered with no
  write, and a flag not yet set is refused while the group's forced-start
  mark names the new leg, as `SetRepairAbort` refuses it (AR8).
* `ForceCancelMigration` takes the name, the `migr_id` the caller read and
  the cluster conf, and requires the cluster conf valid, checked first; the
  expected revision, which the gateway sets to its planning read's
  whatever the token; the any-level checks; the migration listed, its key
  present and carrying that id. A WHOLE migration is refused
  (`ReasonMigrationWhole`), and a COPYING one while the group's
  forced-start mark names the new leg, with the unforced cancel's reason.
  It ends a COPYING migration, its flag set or not, and an ABORTED one, as
  `CancelMigration` ends an ABORTED one, with no word from the mirror:
  the operator's forced cancel of a migration whose group's mirror does
  not run, which the gateway proves from the primary's report
  (`gateway.md`, Migrations). This worker never runs it (AR8).
* `SetMigrationState` takes the name, the `migr_id` the worker read and the
  state, and no expected revision. It requires the any-level checks; the
  migration listed, its key present and carrying that id; `MIGR_STATE_COPYING`,
  another state refused with its name, so a report moves a migration once;
  and a move to `MIGR_STATE_WHOLE`, or to `MIGR_STATE_ABORTED` with the
  stored flag set ("abort flag not set"), any other being "not a state
  move". It writes the `Migration` and bumps `SpRev`, every cntlr's request
  carrying the record (AR11).
* `ForceStartGroup`, the body of the gateway's call of that name, takes the
  group's slice and id, the named leg, the further legs, the cancel flag,
  the kinds of refusal the start passes (`ForcedStartOverride`) and the
  caller's clock, and requires the expected revision; the any-level checks; the slice holding
  the group. A write further requires an `sp_level` below
  `SP_LEVEL_NO_MIRROR` ("sp level builds no mirror"); the pool's primary
  (`ReasonNoPrimary`), not `disabled` (`ReasonPrimaryDisabled`: AR5 moves
  the role off a disabled primary with no threshold wait, a healthy one by
  a planned handover once its term is served, to a term past the mark's, at
  which the mark never acts); and legs the mark may name (`ReasonLegNotNamable`):
  each a leg of the group's `leg_list`, the new leg of the group's repair
  while it is CREATED or STARTED, whatever its abort flag says, or the new
  leg of its migration while it is not ABORTED, each once, at most
  `MaxLegCntPerGrp` in all, and never the bad leg of the group's STARTED
  repair nor the leg its WHOLE migration moved, which the finish frees; a
  new leg among them needs the override `FORCED_START_OVERRIDE_COPY_TARGET`
  (`ReasonCopyTarget`). The checks that read the agents' reports — the
  legs' superblocks and every running mirror of the group — are the
  gateway's planning read's, which no STM sees. A write sets the group's
  `forced_start` to the named leg, the further legs, the kinds as given in
  its `override_list`, and the revision its own `SpRev` bump writes,
  replacing a mark that stands, and in the same transaction promotes the
  primary again under that revision: its `primary_revision` becomes it, the
  pool's new term, its `primary_epoch` the caller's clock (HL10), it is
  marked `settling` and its `err_epoch` is cleared, as `RepromotePrimary`
  clears it, so that an epoch the broken group stamped before the start
  does not let AR5 fail the primary over before its agent acts on the mark.
  It also carries every other standing mark of the pool, in every slice, to
  that revision, nothing else of a carried mark changing, since the primary
  acts on a mark only at the term it names; a carried mark whose legs no
  longer pass the checks above refuses the whole call
  (`ReasonCarriedMark`). It returns the revision and the carried groups. A
  cancel clears the mark, bumps `SpRev` and returns zero, promotes nothing,
  carries nothing, and runs at every level; a group with no mark is
  answered with no write and no bump.
* `ClearForcedStart` takes a `ForcedStartRef` — the group's slice and id,
  the leg and the revision of the mark the caller judged, zero for none, and
  the term at which the primary reports it force-started the group
  (`ActedTerm`) — and no expected revision: the worker converges on what
  the store holds. It makes the any-level checks. It skips, and fails
  nothing, a slice or a group that is gone. It clears the mark when it is
  the one the ref names, its leg and revision, and its revision is the
  acted term; a mark that is gone or names another leg or revision,
  replaced or withdrawn since, is skipped. It raises the group's
  `forced_term` to the acted term when that is larger, and never lowers it.
  A write bumps `SpRev` once, so the fan-out hands every cntlr the group as
  written, and it returns that it cleared and the revision its bump wrote,
  zero for no write (AR13).
* `ConfirmLegWipe`, the body of the gateway's call of that name, takes the
  group's slice and id, the leg and the forced record its superblock
  carries (the forced term and generation), and requires the expected
  revision; the any-level checks; the slice holding the group; a forced
  record ("no forced record": its term not zero); and a leg of the group
  ("leg not in the group"): a leg of its `leg_list` or the new leg of its
  open repair or migration, so the legs `ForceStartGroup` takes and the two
  it leaves to a finish as well. It puts the confirmation — the leg, the
  forced term and generation, and the revision its own `SpRev` bump writes —
  on the group's `lineage_ok_list`, where a group carries one confirmation
  per leg: one of another forced record replaces the leg's earlier one,
  since a leg's superblock carries one forced record and a confirmation of
  any other is never acted on, and the same confirmation already there is
  answered with its revision and no write. It returns the revision. The
  gateway writes it only after it has read the hold in the primary's
  report.
* `ClearLineageOks` takes a list of `LineageOkRef`s — each a group's
  `GrpRef`, a leg, a forced record and the confirmation's revision — and no
  expected revision. It makes the any-level checks, skips, and fails
  nothing, a slice, a group or a confirmation that is gone, drops every
  confirmation the refs name, bumps `SpRev` once when it dropped any, and
  returns how many it dropped and the revision its bump wrote (AR13).
* `UpdateScrubs` takes a list of `ScrubEdit`s, each a group's `GrpRef`, the
  scrub schedule the caller read and the one it writes, and no expected
  revision: each edit is a compare and set. It makes the any-level checks.
  It skips, and fails nothing, a slice or a group that is gone, an edit
  whose group does not hold the schedule read, and an edit that asks for
  a scrub while a group of the SP's slices carries a request, the edits
  before it in the call applied: one scrub at a time per pool, whatever two
  owners read. It writes each other edit's schedule, bumps `SpRev` once
  when it applied any, since the primary reads the request, and returns how
  many it applied and the revision its bump wrote, writing nothing when it
  applied none (AR16).
* `LatchCopiedClone` takes the clone's name and `clone_id` and no expected
  revision: the caller's proof, the primary's report reading the clone
  detached, is about that id, which no other clone ever carries. It refuses
  an SP that is gone, whose id changed or that is `deleting`, and a `Clone`
  that is gone or whose `clone_id` changed; it writes and bumps nothing for
  a `Clone` already `deleting`; otherwise it stages `LatchClone` — every
  namespace of the pool on the clone's `dst_td_id` resumed, as one
  `Subsystem` put per subsystem that changes, a listed subsystem whose key
  is gone refused ("subsystem record missing"), the `Clone` put with
  `deleting` true, one `SpRev` bump, a revision key that is gone refused
  ("sp rev not found") — and returns that it latched and the revision its
  bump wrote (CLD13).
* `SetCloneParented` takes the clone's name and `clone_id` and no expected
  revision, for `LatchCopiedClone`'s reason: the caller's proof, the
  primary's report reading the clone `parented`, is about that id. It
  refuses as `LatchCopiedClone` refuses; it writes and bumps nothing for a
  `Clone` already `parented` or `deleting`; otherwise it puts the `Clone`
  with `parented` true and bumps `SpRev` once, a revision key that is gone
  refused ("sp rev not found"), and returns that it wrote and the revision
  its bump wrote (CLD15).
* `DrainSpCntlrs` requires the drain checks of SPD2 (`SpConf` exists, `sp_id`
  unchanged, `deleting` true — `sp_level` is deliberately not consulted),
  every listed `Slice` key to exist, since it sums the footprint from the
  slices first ("slice N not found" otherwise, N its id), and every listed
  `Cntlr` key to exist ("cntlr N not found"). It deletes every `Cntlr`; per
  DISTINCT CN the SP footprint back, pointer out, capacity, one `CnRev` bump
  (a CN whose record is gone is skipped, as in `ReplaceCntlr`); the `SpConf`
  with an empty `cntlr_id_list`; a `SpRev` bump; it returns the count
  removed. An already-empty list is a no-op that writes and bumps nothing.
* `DrainSpRepairs` takes a batch of repair names and the cluster conf, and
  requires the cluster conf valid, checked first; the drain checks;
  `cntlr_id_list` empty ("cntlrs not drained"); at most `MaxDelRepPerTxn`
  names ("batch too large"); every listed name's key present ("repair
  record missing"); all of one slice ("batch spans two slices"), which must
  hold each group. A name the pool does not list, or one named twice, is
  skipped. It reads the slice once, gives every new leg's side back as
  `DrainSpSlice` gives a popped group's, by its group's `ext_cnt`, clears
  each group's `rep_name`, deletes each `Repair` key with its
  `repair_name_list` entry, bumps `SpRev`, and returns the count removed; a
  batch left empty writes and bumps nothing. `SpDrainRepairBatch` derives
  the batch from a snapshot: the repairs, in `repair_name_list` order, of
  the slice of the first listed one, at most `MaxDelRepPerTxn`; a first
  listed one the snapshot does not hold is a batch of its own, which the op
  refuses (SPD15).
* `DrainSpMigrations` takes the cluster conf and requires the cluster conf
  valid, checked first; the drain checks; `cntlr_id_list` empty ("cntlrs
  not drained"). It takes the first `MaxMigrCntPerSp` names of
  `migr_name_list`, in list order, in any state, and requires every one's
  key present ("migration record missing") and its moved side in a group
  of the pool ("migration's old leg is in no group"), which it finds by a
  walk of the slices. It gives every new leg's side back by its group's
  `ext_cnt` through the DN ledger, deletes each `Migration` key with its
  `migr_name_list` entry, writes no slice, bumps `SpRev`, and returns the
  count removed; an empty list writes and bumps nothing (SPD16).
* `DrainSpSlice` takes the slice and the cluster conf and requires the
  cluster conf valid, checked first (`architecture.md`, Common validation,
  for `MaintainDnCapacity`'s ladder); the drain checks; `cntlr_id_list`,
  `repair_name_list` and `migr_name_list` empty ("cntlrs not drained",
  "repairs not drained", "migrations not drained") — a repair's or a
  migration's new side goes back by its group's `ext_cnt`, which the pop
  takes away (SPD15, SPD16); the slice key to exist. It pops up to
  `MaxDelGrpPerTxn` groups from the TAIL of `data_grp_list`, then of
  `meta_grp_list`; per DISTINCT DN every popped side's group `ext_cnt` back,
  pointer out, capacity, one `DnRev` bump (a DN whose record is gone is
  skipped); if both lists are empty after the pop it deletes the `Slice` key
  AND removes the id from `slice_id_list` in the same STM, else puts the
  shrunken `Slice`; a `SpRev` bump; it returns the count removed and whether
  the slice is done. A slice id the pool does not list is a no-op.
* `FinishSpDelete` requires the drain checks; `cntlr_id_list`,
  `repair_name_list`, `migr_name_list` and `slice_id_list` all empty
  ("cntlrs remain", "repairs remain", "migrations remain", "slices
  remain"); `SpRev` and `SpGlobal` to exist. It
  deletes `SpConf`, `SpName` and `SpRev` and decrements the shard's entry of
  `SpGlobal.shard_bucket`. It is the one write of the storage pool drain
  that does not bump `SpRev` — it deletes the key, which is the shard
  worker's stop signal (SW3); the health epoch writers,
  `ClearCntlrDemotion` and `DrainCloneBm` bump none either (their entries).
* `DrainCloneBm` takes the clone and a list of chunks and requires the clone
  drain checks of CLD2 (`SpConf` exists and is not itself deleting, `sp_id`
  unchanged, `Clone` exists, `clone_id` unchanged, `deleting` true) and at
  most `MaxDelBmPerTxn` chunks. It deletes each named `CloneBitmap` key —
  nothing else, and nothing the caller did not name; the `Clone` record is NOT
  rewritten, and `SpRev` is neither read nor bumped (CLD8). Its return is the
  SIZE of the batch handed to it, never a count of the keys still there — a
  delete is an idempotent pop, so the loser of an accepted two-owner overlap
  reports a full batch and removes nothing. An empty batch is a no-op that
  writes nothing.
* `FinishCloneDelete` takes the clone's name and `clone_id` and requires the
  clone drain checks. It deletes the `Clone` key AND removes the name from
  `clone_name_list` in the same STM, and bumps `SpRev` (the SP outlives the
  clone, so this one bumps) and the `SpRev` of the clone's source pool when
  that pool is of this cluster, whose cntlrs' requests then stop admitting
  this pool's clone-source hosts on the transfer (RW16). It reads and
  writes no node record: a clone holds no side and charges no node.

MD7. **`ErrPrecondition`.** A struct carrying the op and the reason;
returned from inside the STM callback, it aborts without commit (EU4). An
op never writes partially (`FlipCreated`, `SetLegUuids` and
`LowerFutureErrEpochs` are the exceptions: their STMs each commit whole,
and an error in one leaves those before it committed),
never sleeps, and never retries a precondition failure — the caller logs
the refusal with its reason (Log records) and re-evaluates on its next
pass.

MD8. **Gateway reuse.** This rule describes the gateway and names no decision
of this document: the public RPCs of `architecture.md`, `service Gateway` —
RPC specifications, are the same STM bodies plus request validation
(`architecture.md`, Common validation), the public preconditions
(`gateway.md`, Handlers by resource group) and reply mapping; the gateway
adds those on top of `model` rather than duplicating the bodies.

MD9. **Tests.** `model`'s unit tests are colocated; the etcd-backed ones —
the allocator's walks and every MD6 op's transaction — run against the real
etcd binary of EU7, and without one the package's tests fail as EU7 says.

## `cmd/dnv-worker`

CM1. **Flags.** One cobra root command, no subcommands; every flag but the
`--version` every program answers (`architecture.md`, Components:
invocation reference) is also a config key and an environment variable
under the prefix `DNV_WORKER_`. The
flags name the etcd endpoints (required), the roles this process carries
(every role by default, each registered and driven independently, VW10), the
three vote timers — the vote interval (VW2), a join's grace and a leave's
grace (VW5) — the log level (`log.md` R6) and
an optional viper config file; `cmd/dnv-worker` holds their names and
defaults. The vote timers exist as
flags so the worker suite can run membership cases in seconds; production
runs the defaults.

CM2. **Binding.** As `cmd/dnv-agent` binds (`dnagent.md`, `cmd/dnv-agent` —
cobra + viper): the flags bound through viper, the environment prefix, a
dash-to-underscore key replacer, automatic environment lookup, `--config`
read when set; required values are checked after binding so a file or the
environment satisfies them.

CM3. **Validation.** `--etcd-endpoints` non-empty; `--roles` a non-empty,
duplicate-free subset of the three roles; `--vote-interval` and
`--vote-grace-time` positive; `--vote-grace-time` SHOULD exceed twice
`--vote-interval` (a warning is logged otherwise — a join's grace window
not longer than the dead threshold is legal but pointless);
`--vote-leave-grace-time` MUST exceed `--vote-interval` plus
`DefaultEtcdOpTimeout`, the start being refused otherwise; `--log-level`
one of `log.md` R6's three words. The leave grace
is a safety bound. A worker cut off from etcd fences itself (VW8 (a)) no
later than one dead threshold, one vote interval and the etcd budget of one
put after the start of its last tick whose puts all succeeded. Its peers
commit it dead one dead threshold plus one leave grace after the last of
its puts they saw, which landed no earlier than that start. So a leave
grace longer than one vote interval plus that budget has the fence come
first: a peer takes the shards of a worker that has stopped starting work
on them, while its calls in flight may still finish, the overlap VW7
accepts.

CM4. **Startup.** Install the default JSON logger (`common`'s `init`), set
the `--log-level`, mint a startup trace id, watch SIGUSR1 and SIGUSR2 under
it until the process ends (`log.md` R13), build the `etcdutil` client
(EU1), then call
`worker.Run` with the client and a `Config` carrying the endpoints, the
roles and the three vote timers (the endpoints feed the `worker starting` record's
`endpoints` attribute). `Run` starts the `ClusterConf` cache (RW21) and the
vote worker and blocks until the ctx ends. Startup never fails because etcd
is unreachable: the vote layer stays fenced (VW8) and retries every
interval, logging each failure. Only configuration errors make the process
exit non-zero at start.

CM5. **Shutdown.** SIGINT and SIGTERM cancel the ctx; `Run` then leaves the
fleet in the order a fence leaves it, and for the same reasons (VW8), but
mints no new seed and does not rejoin: it stops the heartbeat loop and
joins it; tells every shard worker to stop, gracefully and in parallel (SW5
then RW11 — an in-flight `Syncup*` or `Push*` is allowed to finish),
without waiting for them; **deletes its own registrations** (best effort,
one `Delete` per role under `DefaultEtcdOpTimeout`, so peers start their
grace windows at once rather than after the dead threshold); joins the shard
workers, which can take up to `DefaultWorkerSyncupTimeout` plus
`DefaultWorkerPushTimeout`, since a child stops its loop first and its
bitmap pusher after it, and a push that starts near the end of the first
wait runs its own course (RW11); closes the cache
watch and the client; returns nil. A second signal during that window exits
immediately with status 1. Both ways out share this one order. A last
`Syncup*` or `Push*` can still finish after the deletes, possibly after a
peer has taken its shard: the overlap an ownership change accepts (VW7).

CM6. **Logging.** JSON on stderr, at `--log-level`, Info by default, which
SIGUSR1 and SIGUSR2 change while the process runs (`log.md`, R2, R6 and
R13).
The `worker starting` record carries `version`, the build version
(`common.BuildVersion`), `roles`, `seed`, `endpoints`, `vote_interval`,
`grace_time` and `leave_grace_time`; `worker stopping` carries `seed`. Every
round, syncup, push, flip and reaction runs under a trace id minted per RW10,
so the seed prefix in an agent's `trace_id` attributes the request to this
process. The parts of an incarnation that outlive one unit of work hold an
id of that shape for their life (RW10), so the worker's own records carry
the seed prefix too, all but those written under CM4's startup trace id,
such as the process's start and stop records, the `ClusterConf` cache's
(RW21) and those of CM5's deletes.

CM7. **Wiring.** The worker binary links the etcd client; `dnv-agent` and
`dnvctl` link none (`layout.md`, Dependency rules).

## The vote worker — `worker/vote.go`

One vote worker per process. It owns the seed, the heartbeat loop, one
registry watch per configured role (VW3, VW10), the per-registration state
machines, the effective membership of every role, the ownership
computation, and the lifecycle of the shard workers. Its terms: a
**registration** is the key `WorkerRegKey` names for one role and one seed,
refreshed every vote interval (VW2); the **observed state** of a
registration is *live* or *dead*, as judged by one observer (VW3); the
**effective membership** of a role is the set of registrations an observer
has *committed* after a full grace window (VW5), and ownership is computed
from it, never from the raw observed set (VW11). Membership rests on
heartbeat registrations and no etcd lease (`architecture.md`, [D17]): a
worker re-puts its registration every vote interval, and a registration not
refreshed for the dead threshold is dead.

### Identity

VW1. The **seed** is a v4 uuid: random bytes from `crypto/rand` with the
version and variant bits set, rendered canonically in lower-case hex — no new
dependency (the repo already shapes uuids by hand in `common.NvmeHostId`). A
seed identifies one **incarnation** of the vote layer: a process start, and
every rejoin after a fence (VW8), mints a new one; nothing is persisted. All
roles of one process share the incarnation's seed.

### Registration and heartbeat

VW2. For every configured role the worker keeps `WorkerRegKey` of the role
and its seed refreshed: the value is a `WorkerReg` carrying the current
unix seconds as `epoch`, re-put every `--vote-interval` from a ticker, each
put under `HeartbeatPutTimeout`, and when it fails sent again at once,
stamped again, a second time always and a third while that try would end
within one vote interval of the first's start; the etcd client's balancer
sends each call to the next member, so a try usually reaches another
member, but its counter is shared by every call of the client, so a later
try can come back to the same one.
The puts of one tick, one per role, start together, and the tick's puts end
with the slowest. The **first** put of every role happens before the worker
observes anything (VW3), so its own registration is part of its first scan
or its first watch events. A failed put is logged by the `etcd put` record,
and a role whose tries all fail is tried again at the next tick. Reason: a
member that hangs, its machine gone with no TCP reset or its process
stopped, holds a call for `DefaultEtcdOpTimeout` (EU5) until the
client's keepalive closes its connection (EU1), and at the default vote
timers a tick whose put waited that out and a next that failed at the
keepalive's close would together pass VW8 (a)'s limit; with the put's own limit and the
tries a tick costs a few seconds, and no worker fences (the three-member
mode's etcd_defaults, Integration test plan). The
loop records `lastOkPut`: the start of the last tick whose puts **all**
succeeded, one per role, the first puts at start included (VW8 (a)).

### Observation

VW3. Per role: one `Range` of `WorkerRegPrefix`, then a `WatchTyped` from
the scan's revision plus one, decoding `WorkerReg`. For every registration
key the observer keeps `lastSeen` — the monotonic time of the last put it
observed (the scan time for a put it learned of from a scan) — the key's
mod revision as last observed (a put event's revision, a scan's `ModRev`,
EU2 and EU3), and the observed state, live or dead:

* a key found by a scan: `lastSeen` becomes now and the key is observed
  live — an **appear** transition if it was not already observed live —
  unless the observer already saw the key at the mod revision the scan
  reports: then nothing was put since, and the scan changes nothing
  (below);
* a put event: `lastSeen` becomes now; if the key was observed dead it is
  now live (appear or reappear);
* a delete event: observed dead (disappear) at once;
* a deadline at `lastSeen` plus the dead threshold, re-armed by every put:
  when it fires with no put in between, observed dead (disappear).

The worker's own keys are tracked exactly like everyone else's. After a
compaction or any watch error the role rescans: keys present that the
observer does not track, or whose mod revision moved since it last saw
them, get `lastSeen` now (a key already observed live has no transition);
keys present at the mod revision already seen are left as they are — live
with their deadline still running, or dead — because nothing expires a
registration (VW6): a scan finds a dead worker's key as surely as a live
one's, and a rescan that counted it as a put would re-arm the deadline of
every dead peer, so a watch that keeps failing faster than the dead
threshold would keep them alive for good; keys that were live but are
absent from the rescan transition to dead; the watch restarts from the
rescan's revision plus one. A scan that fails, the first or a rescan, is
tried again one `--vote-interval` later — never a hot loop — and the role's
watch restarts only from a scan that succeeded, since its revision is where
the watch resumes.

VW4. The stored `epoch` is **never** compared with local time. Liveness
depends only on the observer's own monotonic clock and the events it saw; the
epoch is informational, what `workerctl list-workers` and operators read
(`architecture.md`, [D17]). Clock agreement across workers (NTP) is an
operational assumption, not a correctness dependency: the vote worker reads
only its own clock, and a skew between workers shifts, by at most its size,
the moment a reaction measured from an `err_epoch` another worker stamped
fires.

### Grace and effective membership

VW5. Per registration the observer also keeps the effective state, member or
nonmember (initially nonmember), and at most one **pending** grace timer with
a target state. On every observed transition of a key: cancel the key's
pending timer; let the target be member if the key is now observed live, else
nonmember; start a new timer with that target, of `--vote-grace-time` for a
member target and of `--vote-leave-grace-time`, the shorter by default, for
a nonmember one — on **every** transition, even when the target already
equals the key's effective state. A leave waits the shorter grace because
the shards of a dead worker are driven by no one until it is committed,
while a join moves shards away from workers that drive them. Every observed transition of one registration — appear, disappear,
reappear — therefore starts that registration's own timer, and the change is
committed only if it still holds when the timer fires: a flapping worker never
becomes effective and never blocks others. The always-arm rule is what VW7's
never-became-effective disappear case relies on: a worker that appears and
dies inside its own grace window must still get a commit, because the commit's
VW6 garbage collection is the only thing that ever removes a dead key
(`architecture.md`, [D17]: no lease) — a guard that skipped a timer whose
target already matched would leak that key and its tracking entry forever.
When a timer fires, its target is **committed** (VW6); a commit whose target
already equals the committed state changes no membership, logs nothing and
recomputes no ownership — it is a no-op apart from the VW6 collection. A
registration that flaps faster than the grace each of its transitions
arms therefore still never
changes anybody's effective membership, and never delays the commit of any
other registration. One commit is never a collection: a nonmember target for
the observer's **own** still-heartbeating key takes VW8 (d)'s fence exit
instead of deleting a live worker's registration.

VW6. **Commit** of a key and a target: set the key's effective state to the
target; log `membership committed`; if the target is nonmember: issue a
best-effort `Delete` of the key — the garbage collection of a dead
registration, performed by every observer that commits it (idempotent),
and the only thing that ever removes a key whose owner died, since without
a lease nothing else would expire it — and drop the key's tracking entry (a
later put creates a fresh entry with an appear transition). Then recompute
ownership for the role (VW9).

VW7. **Startup.** The effective membership of every role starts **empty**,
and every key found by the first scan — the worker's own included — enters
through an appear transition at scan time. The rule is symmetric: a worker
applies the same grace to its own registration. Consequently a fresh worker
drives nothing for its first grace window, even when it is the only worker;
the fleet's old and new owners of a shard switch within seconds of each
other (they all started the same timer for the same key at about the same
time); and a key found by the scan whose owner is already dead never
becomes effective — its disappear at the scan time plus the dead threshold
cancels the pending appear and starts a disappear timer whose commit is a
no-op except for the VW6 garbage collection. The residual overlap and gap
of an ownership change are accepted: every `Syncup*` is idempotent under
the agents' revision gate, every etcd reaction is STM-guarded (AR2), and
an `err_epoch` the
overlap leaves stale is corrected by the owner's first verdict after it
next loads the record — within a pass and a round for a side, a leg or a
cntlr, within a `nodeRecordMaxAge` and a round for a DN or a CN (HL3) —
while no threshold reaction fires on it before the owner has judged the
object unhealthy itself (AR10).

### Self-fence and rejoin

VW8. A worker MUST **fence** itself when any of these holds, checked on
every heartbeat tick and on every own-key watch event:

* (a) now minus `lastOkPut` has reached the dead threshold plus one vote
  interval — its heartbeat has not fully reached etcd for that long, as
  when the puts of two ticks in a row failed, and its peers observe it
  dead, or are about to, in each role whose puts did not land. This also
  covers a process that was stopped (SIGSTOP, a VM pause): the monotonic
  clock advances meanwhile, and a tick checks (a) before it records its
  own put, so the tick the process resumes with fences although its put
  lands. A tick's check runs when its puts end and measures from the start
  of the last tick whose puts all succeeded: a put a peer saw landed no
  earlier than its tick's start, and a tick's puts all start together
  (VW2), so the measure is never shorter than the widest gap a peer can
  see in any role's key, and a slow tick costs the time of its slowest put,
  not the sum of its puts. The measure still spans two ticks, so writes
  that succeed slowly can fence a worker no peer saw dead (Known limits).
  A single tick whose puts fail does not fence a worker whose puts
  return, and are echoed, within the vote interval, and whose observers'
  grace windows, its own included, outlast the dead and live flap they then
  see (VW3, VW5): the next tick finds `lastOkPut` the dead threshold old.
  Fencing on one failed tick would leave the worker's shards undriven for
  about a leave grace over a short etcd outage, such as a leader election,
  or for about a join grace when the outage fails one tick on every worker
  and so fences them all at once. The cost: a worker cut off from etcd fences up to one interval later
  while its puts fail promptly, and possibly later still while they hang,
  and the time between its self-fence and its peers' commit of it shrinks
  by as much (CM3). Its `reason` is `heartbeat_stalled`.
* (b) in some role, its own put is not echoed by that role's watch: the
  dead threshold plus one vote interval has passed since the latest put
  event for its own key of that role that the role's watch delivered, or
  since the incarnation started while it has delivered none, while puts
  report success — that watch is broken and its view of the role's peers is
  stale. The time of the last echo is kept per role, because each role has
  its own watch (VW10) and an echo on one says nothing of another's. It
  waits as long as (a) because a missed put is also a missed echo: on the
  very tick (a) rides out, checks that run before that tick's own echo
  arrives find the last echo about the dead threshold old, so a wait of only
  the dead threshold could fence there. Its `reason` is `watch_stalled`.
* (c) a delete event for its own key that this process did not issue — a
  peer committed it dead (VW6). Its `reason` is `key_deleted`.
* (d) its own observer commits its own registration nonmember (VW5, VW6):
  in some role this observer has observed its own key dead (VW3) — no put
  of it seen for the dead threshold, or the key absent from a rescan — and
  the disappear has then held for the leave grace; by the first path that
  is one dead threshold plus one leave grace after the last own put this
  observer saw. The commit takes the fence exit instead of the collection,
  because the key's owner is alive and still heartbeating (VW5). Its
  `reason` names the cause where the signals of (a) and (b) can tell it,
  judged against the dead threshold — by which this observer found its own
  key dead — rather than against the threshold of (a) and (b), which
  neither may have reached yet: a fence a failed seed mint deferred keeps
  its own reason; else `heartbeat_stalled` when `lastOkPut` is the dead
  threshold old; else `watch_stalled` when the last own echo of that role
  is; else `key_deleted`, the fallback when neither signal is stale — the
  key gone from the registry without this process deleting it, (c)'s fact
  learned from a rescan rather than from a delete event. After a stop
  longer than the threshold of (a), the fence is logged `heartbeat_stalled`
  whichever check the loop reaches first — (a) on the tick, (a) ahead of (c)
  on the own-key delete a peer may have issued meanwhile, or (d) through a
  grace timer armed before the stop — because (d) too judges the stalled
  heartbeat first.
* (e) it reaches etcd but no agent, while another worker is a live member:
  the rounds it has asked agents, in any role, have gone unanswered by
  every agent for `AgentsUnreachedSeconds`, or for twice the longest round
  interval of its loops that wait for no answer if that is longer (such a
  loop, between its rounds, idle or in a `Syncup*`, can hear nothing from
  its agent that long with no cut), with
  no answer of a round or a `Syncup*` between, while one of its loops
  still waits for an answer; and
  in every role it is an effective member of, and in one at least, another
  effective member's registration is live. The worker's record of agent
  reach keeps a slot per loop, from the loop's start to its end: a round
  makes its loop wait from before its stream is opened, since a loop cut
  off from its agent fails there, and an answer, of any code, of a round or
  a `Syncup*`, ends the wait. A loop that idles waits for nothing, and so
  does one that has ended, as when the worker's objects are gone or a stop
  cancelled its last round, and so does one whose `Syncup*` runs, since an
  agent can take long to answer one; the unanswered time starts again at a
  round asked while no loop waits. A peer whose key is deleted, as by
  its own fence, is no live peer while its leave's grace runs, so of
  workers all cut off one at least keeps its pools, unless two judge in the
  same tick; a role with no live peer keeps the worker from fencing, since
  the fence gives every role up and that role would go undriven. The rule
  is read on each heartbeat tick and own-key watch event, so the fence
  comes `AgentsUnreachedSeconds` to a tick after the first round asked
  since the last answer. Its `reason` is `agents_unreached`. The peers then drive its
  pools, which reach the agents; a worker alone does not fence for it, and
  AR3 holds its reactions instead. The new incarnation does not register at
  once: it sits out one fence threshold first, doubled at each such fence
  in a row up to eight times it, the count reset once an incarnation hears
  an agent, so a lasting cut costs a rejoin and a fence per sit-out at
  most. No probe of the agents comes before the rejoin; each incarnation's
  reactions wait, by AR3, and its unhealthy verdicts, by HL3, until it
  hears one.

Fencing means: mint a new seed (VW1) — first, because the `worker fenced`
record names it and a fence that cannot mint one tears nothing down (below);
log `worker fenced` (`reason`, `old_seed`, `new_seed`); stop
the heartbeat loop and join it, so no put of the old seed lands after its
delete; start the graceful stop of every shard worker of every role, in
parallel (SW5), and go on without waiting for it — every shard worker is
told at once, also in a role that is still waiting for the stop of a shard
it no longer owns (VW9); best-effort `Delete` the old registrations (they
may already be gone). Deleting before the drain is joined lets the peers
observe a delete that lands as a disappear and start their grace windows at
once, rather than when the drain ends — which can take
`DefaultWorkerSyncupTimeout` plus `DefaultWorkerPushTimeout` (RW11, CM5) —
or the dead threshold passes,
whichever comes first; a last syncup can then finish after a peer took its
shard, the accepted overlap of an ownership change (VW7). The drain is
started before the deletes because a delete that cannot land — a VW8 (a)
fence is usually cut off from etcd — takes up to `DefaultEtcdOpTimeout` per
role, and shard workers not yet told to stop would go on driving rounds and
`Syncup*` calls behind it. Then join the drain; discard every tracking
entry, timer and effective set; and restart VW2 to VW7 from scratch under
the new seed; VW7 applies to the new incarnation: nothing is driven until
one full grace window after the new seed's first successful put. There is
no "resume with the old seed" path — a worker that lost etcd for the dead
threshold plus one vote interval is a new worker, exactly like a restart;
one code path serves every "the fleet gave up on me" case. A fence whose
new seed cannot be minted (VW1) tears nothing down and is instead
**remembered** and retried on every following heartbeat tick, ahead of the
checks above: (a) and (b) are conditions that would fire again by
themselves, but (c) and (d) are events — a delete, a commit — already
consumed, so a fence dropped there would be lost for good.

### Tickets and ownership

VW9. For a role, a shard of the bucket (`ShardBucketSize` shards) and an
effective member, the **ticket** is the sha256 of the member's seed, the
role and the shard code (rendered with `ShardCodeFmt`), joined by dashes;
the effective member whose ticket is largest under a bytewise comparison
owns the shard (a tie is a sha256 collision; it is broken by the larger
seed string and is never expected). Ownership is recomputed on every commit
that changed the effective set; the worker owns the shards whose owner is
itself, and diffs that set against its running shard workers: newly owned,
start one (SW1) and log `shard owned`; no longer owned, stop it gracefully
(SW5) and log `shard released`. A shard's owner changes only when the owner
leaves or a new member outranks it, so a membership change among n members
moves about one n-th of the shards and never reshuffles the rest. On each
heartbeat tick, while its own registration of a role is an effective member,
the worker logs `role under two workers` at Warn when that role has fewer
than two effective members, once each time the count falls below two: no
other worker would drive the role's shards if this one stopped. The tick,
not the commit, judges the count, so the commits of one grace window, which
fire one by one, are judged together.

VW10. **Roles are independent**: each role has its own registry prefix,
watch, last own echo (VW8 (b)), tracking entries, timers, effective set,
shard workers and log records, and ownership of a role considers only the
registrations under that role's prefix. Fencing (VW8) is process-wide
because the seed is.

VW11. An empty effective membership owns nothing. The worker never drives a
shard from the raw observed set.

## The shard worker — `worker/shard.go`

SW1. One shard worker per owned role and shard, started and stopped only by
the vote worker (VW9). Its prefix is `DnRevPrefix`, `CnRevPrefix` or
`SpRevPrefix` of the shard; its message type `DnRev`, `CnRev` or `SpRev`.

SW2. **Start.** A `Range` of the prefix yields the revision; every key is
decoded (`Decode`) and parsed (`ParseDnRevKey` and its siblings; a
malformed key or value is logged at Warn, `rev key malformed` or `rev value
malformed`, and skipped, since its object goes undriven until an operator
mends the record, `log.md` R6); one revision worker per
cluster id and object id is started with the initial desired state — the
value's revision and handle (RW3); then a `WatchTyped` from that revision
plus one.

SW3. **Events.** A put for an existing key updates its revision worker's
desired state (RW3 coalescing; a put that changes neither `revision` nor
the handle is a no-op); a put for a new key starts a revision worker; a
delete forgets it and stops it gracefully (RW11) on a goroutine of its own,
without waiting: the stop waits out the worker's in-flight unary call,
which can take `DefaultWorkerSyncupTimeout`, plus `DefaultWorkerPushTimeout`
for an sp worker whose child has a push in flight (CM5), and the shard's
other keys are
not held behind it. A worker started for the same key before that stop has
returned drives nothing until it has (RW1). Each start and stop logs
`revision worker started` / `revision worker stopped`; a worker waiting
for its predecessor logs its start when the wait ends, and one stopped
during the wait logs neither.

SW4. **Compaction and watch errors.** Rescan the prefix: start workers for
keys not known; update known ones whose revision or handle differ; stop
workers whose key is absent from the scan, without waiting, as a delete
does (SW3), while a known key that is present with a value that is
malformed keeps its worker, its desired state unchanged (SW2); restart the
watch from the new revision plus one. A failing
rescan is retried every `--vote-interval` — never a hot loop.

SW5. **Graceful stop.** Cancel the watch, stop every revision worker in
parallel (RW11), join them and every stop SW3 or SW4 left running. The vote
worker logs `shard released` after the join, so a shard shows as released
only when nothing is driving it any more.

SW6. **Multi-cluster.** Keys of every cluster share the shard prefix; the
`cluster_id` comes from the key, and the `ClusterConf` cache (RW21)
supplies that cluster's configuration. A revision worker whose
`cluster_id` is not in the cache idles (RW9); it never guesses defaults for
an unknown cluster.

## The revision worker — `worker/revision.go` and the role files

A revision worker runs per rev key (a cluster id and an object id): it
pushes revisions to the agent(s) and health-checks them; for the sp role it
is a coordinator with one child goroutine per side and per cntlr of the SP
(RW14). An **object** is a DN, a CN, a side or a cntlr — the unit
of one `Check*` stream and one goroutine; a **round** is one `Check*`
request and reply exchange on an object's stream; the **handle** is the
mutable part of a rev value, `addr_port` for a node and `sp_name` for an SP
(`architecture.md`, Revision keys and the sync fan-out).

### The per-object loop

RW1. **One goroutine per object** — one per DN (dn role), per CN (cn role),
per side and per cntlr of an SP (sp role). The goroutine alone
owns the object's `Check*` stream, its `Syncup*` calls and the loop's own
state, which is what makes the "one `Syncup*` at a time per object" of
`architecture.md`, Common agent rules, and the "one stream per object" of
`architecture.md`, Check streams, hold by construction. A parent does not
wait for the stop of a child it replaces (RW11), so a worker started for an
object whose previous worker is still stopping drives nothing until that
stop has returned: a restart never puts two loops on one object. Three
deliberate carve-outs share the object: the `PushCloneBitmap` calls run on
the pusher's own goroutines (BM3 — one in flight per clone, concurrently
with this loop); `lastInfo` is published by the stream's pump goroutine
under a mutex so the sp coordinator can snapshot it (AR1); and the sp
coordinator's pass, under a mutex of each side and cntlr child's health
monitor, reads the count of the monitor's own writes before its load and
offers the child its record's `err_epoch` after it, which only the child's
own goroutine folds into the memo, before its next verdict (HL3).

RW2. **State**: the desired revision plus the inputs the request is built
from, the stream, `lastInfo` (the last `*Info` received, on a dn loop with
the revision of the reply that carried it, RW13), the health state (Health
bookkeeping), the latest observation time seen for the object with the
endpoint it was seen at (RW23), the observation time of the latest
`Syncup*` reply, kept for the late record's leave until the next round is
judged or a round fails (HL7), the agent's answer time on the first round
after a pause in the loop's rounds, kept until the next pause (HL7),
the agent's start series (HL8) — whether a start runs, the series' first
start, kept until the loop judges a round, and whether the round before
ended a start — the agent start time the loop's rounds last carried
(HL8), the time a side's or a cntlr's rounds first answered unknown object
with no other answer of a round since (RW5), and the round timer. No
round's outcome is kept as WORK STILL OWED:
no last-acknowledged revision decides a re-sync, and no "re-sync wanted"
flag records a failure. RW4 step 5 recomputes the re-sync condition from
the reply in hand — its own `revision` against the desired revision, its
own `agent_reply.code` — so a worker just handed the shard decides its
re-syncs exactly as one that has driven the object for an hour, and no
failure can be forgotten by a flag something cleared. The one send a loop
keeps owed comes from its parent, never from a reply: a cntlr child whose
request the coordinator changed at the revision its agent already holds —
the leg confirmations RW24 relays and the clones' paths and transfers'
hosts RW16 derives — keeps that send **due** until an accepted `Syncup*`
reply to the newest request, and a primary's new child that relays a
confirmation owes one send whatever revision its agent holds, which a
round showing every relayed leg attached at the revision ends unsent
(RW24). Reason: those fields change at an equal revision, so the revision
the agent holds cannot show that it holds them, and a send of such a
change that failed would otherwise wait for the next bump. Eight things
the loop's replies leave do outlive them, and none is such a record:
`lastInfo`, because a `show_info` false reply omits an unchanged `*Info`,
and a dn's and a cn's health is evaluated on the latest known one (HL5),
with a side's and a cntlr's stream info, which a round that leaves its
info out repeats and is judged by; the health state, a cache of the
record: the last health verdict WRITTEN, re-seeded from the record by the
loads HL3 names — which is exactly what HL3's transitions-only rule has to
compare the next health verdict against — the time a DN's or a CN's
monitor last read or wrote the record, which paces HL3's re-read, and a
cntlr's settle memo included (HL2: the record's `settling` as the last
plan loaded it, cleared by the write that clears it in etcd); the latest
observation time seen, because a run of rounds in a row counts a round
only on an observation later than every one seen (RW23); the answer time
of the first round after a pause, because an observation's age counts
from no earlier than that round and one that ended before it gives no
verdict, no round having asked the agent to read during the pause (HL7);
the latest `Syncup*` reply's observation time, because the round right
after that reply, when it answers from that observation, is late by the
loop's own wait when that `Syncup*` ended a round (RW4 step 5, RW6), which
the late record leaves out (HL7); the start series, because the first
round the agent answers otherwise after a start is the first after a
pause, the series' hold is measured from its first start, and the round
after the one that ends a start ends the hold (HL8); the agent start
time last carried, because a different one is the agent's restart, which
a DN's or a CN's loop logs (HL8); and the time a side's or a cntlr's
rounds first answered unknown object, because RW5's bound is counted from
it.
BM5's memo survives rounds too, but it belongs to the pusher. AR10's memo
of the health verdicts the rounds reach belongs to the sp coordinator: it
holds health verdicts — the objects the coordinator last judged unhealthy,
each cntlr's run of unhealthy verdicts from rounds and what begins and
ends its uncounted stretch, the cntlrs and sides HL8 holds, the cntlrs
whose agent refuses a `SyncupCntlr` (HL9), the cntlrs whose latest answer
was unknown object (RW5), the standbys whose latest report says their
sweep left a stack, those whose last two reports list every leg of a
group unreached and each standby's count of the legs both list (AR5), the
primaries HL10 judges for a term not served and the cntlrs whose latest
round got no answer (RW22) — and no work owed. A cntlr child keeps the
refused revision itself (HL9), the legs its last report listed unreached
(AR5) and its run of reports of a term not served (HL10): each decides a
health verdict or a candidate, never a re-sync, which RW4 step 5 still
computes from the reply in hand. A dn loop's count compare (RW13) keeps a
cache of the record as well — its free and total extents and its
`formatted` flag with the `DnRev` revision read with them, replaced by
every read of the record that answers — and two memos of its compares
that owe nothing: its run of disagreeing compares, and whether that run
was logged. The memos of what was LOGGED — RW9's two — never record what
is owed, and neither does a side or cntlr child's memo of what it
REPORTED: the last revision it handed RW14's sides-first hold or RW22's
demotion hold as applied, for a side the last fence of its pool it handed
RW24's round and relay and whether its latest check round got an answer,
and for a cntlr the last handover fields it handed RW22, so a standing
reply does not report them every round.

RW3. **Coalescing.** Desired changes arrive from the parent (shard worker
or SP coordinator) over a channel of capacity one that is overwritten, so
the loop only ever sees the latest revision — every request carries the
complete state, intermediate revisions need not be sent (`architecture.md`,
Common agent rules). A desired state equal to the one the loop holds does
nothing, inside a round too: the round waiting for its reply goes on, so a
parent that hands every child its unchanged state on a tick never abandons
the rounds that would find a frozen agent unreachable. A cntlr child's
desired state also carries the count of the coordinator's re-sends (RW16):
a new count is a desired change at an equal revision, which syncs the
object at once (RW6).

RW4. **Round**, every interval (RW9):
1. no stream: open one over the cached connection (RW7); a failure to open
   counts as a broken stream;
2. send the `Check*` request carrying the ids, `revision` (the desired
   revision), `show_info` false and the round's `trace_id` (RW10);
3. wait for the reply at most one interval (RW8);
4. no reply, a stream error, or a reply whose observation is too old, which
   is a missed round in every way and issues no `Syncup*` whatever its code
   and revision (HL7): close the stream; health "unreachable" (HL1, HL2) —
   except for a round abandoned under RW6, and for a round the graceful
   stop of RW11 cut short, each of which drops its stream the same way but
   carries no health verdict: a cancelled stop ctx is not a sick agent, and
   the verdict would start the threshold clock of Automatic reactions on a
   healthy object. A reply of `ReplyCodeStarting` is judged by HL8 instead:
   within the start hold it gives no verdict, issues no `Syncup*` and keeps
   the stream, and past it, which HL8 says includes a hold of zero, a
   start it cannot measure and a start after a data-plane restart, it is a
   missed round as above. A side's or a
   cntlr's round answered `ReplyCodeUnknownObject` is no verdict until such
   answers have lasted their bound (RW5); past it, it is a missed round for
   the object's health (HL2) that closes the stream and still issues the
   `Syncup*` of step 5, as the object becomes known only once its node's
   syncup lists it;
5. any other reply: process its `*Info` if present (Health bookkeeping; sp:
   RW18, RW19, RW22, RW24), which for a round that answers from an
   observation no round asked for is only to keep it as the latest known
   info (HL7); then if `agent_reply.code` is non-zero, **or** the reply's
   `revision` differs from the desired revision, **or** a cntlr child's
   send is due (RW2), issue the `Syncup*` (RW5) — this is also how the
   first sync after a shard handoff, a worker restart or an agent restart
   happens, with no recovery step of its own, and how a leftover is
   re-driven: a round's code and revision are those of the observation it
   answers from (`dnagent.md` SH28), which the converges and the background
   reads of the object store, each with its own verdict on the node
   (`dnagent.md` SH29), so for as long as the node still holds something
   the desired state does not want, a round whose observation names it
   issues the `Syncup*` that sweeps again, and a round answering from a
   clean observation at the desired revision issues none — no backoff
   (RW12), no flag, the code is the state; a cn agent's read names what a
   converge sent now advances and never a wait that is still blocked
   (`cnagent.md` CN63). A converge's observation carries
   the code of the converge's own reply, so a condition only a read's
   verdict names is paused by a converge's clean observation rather than
   ended: the round after it issues nothing and starts a read, whose
   verdict names it again, and while the condition lasts and the agent
   accepts the re-sends, they fall to every other round at most. A re-send
   the agent refuses for a failed save stores no observation (`dnagent.md`
   SH5, SH28), so it pauses nothing;
6. re-arm the timer.

RW5. **Syncup.** Build the request from the current inputs (RW13 to RW16),
send under `DefaultWorkerSyncupTimeout` with a trace id (RW10). An ACCEPTED
reply — code zero, or `ReplyCodeLeftover` below — has its `*Info` processed
(Health bookkeeping), its `bm_info_list` diffed (Bitmap pushes) and its sp
flips and reports run (RW18, RW19, RW22, RW24); one to the newest request
of a cntlr child whose send is due ends that send (RW2). A REJECTED one
(`ReplyCodeStaleRevision`, `ReplyCodeStaleTerm`,
`ReplyCodeUnknownObject`, `ReplyCodeInvalidConf`, `ReplyCodeSaveFailed`,
`ReplyCodeStarting`, and any other non-zero code — below) is logged as
`syncup rejected` (`code`, `details`) and left to the next round: starting
means the agent's startup reconcile still runs and it applied nothing
(`dnagent.md` SH33), and the rounds send no `Syncup*` while it answers so
within the start hold (HL8);
unknown object means the parent syncup has not landed yet — an sp worker's
`SyncupSide` reaching the DN before the dn worker's `SyncupDn` listed the
side, say, which is normal since the roles are independent (VW10), for a
while: a side's or a cntlr's rounds answered unknown object for their
bound — the cluster's start hold, never less than `ObsMaxAgeIntervals`
intervals — by the worker's clock from the first such answer of a round
with no other answer of a round between, save a round too old (HL7),
which leaves the count as it is, and no pause of the loop (a move, an
idle, a refused conf) between, are missed rounds from then on (HL2),
logged `check round failed` with that cause, while the re-sync goes on,
so the object becomes known as soon as its node's syncup lands. A node
that never takes that syncup, as one whose local store refuses writes,
so gives the object a health epoch, and AR5 elects no standby whose latest
answer was unknown object. The count lives in the loop: a worker restart,
a handoff or a new child starts it again. A node's own loop never judges
an unknown object answer, since its own syncup makes it known (Known
limits). Stale revision means the agent holds a revision newer than this
worker's, which an overlap of two owners (VW7) causes for a while — for
longer when the lagging owner's revision watch has stopped being served —
and which only an etcd restore causes for good (`architecture.md`, etcd
backup and restore); stale term means the cn agent holds a newer term of
the cntlr than the request carries, for the same causes, since an agent
never serves an older term again (`architecture.md`, Failover); both are
logged at Error. Invalid conf means the agent found a value the control
plane cannot have written — a proto3 zero where `architecture.md`, Common
validation, requires a concrete value, an NQN a request carries that
breaks the gateway's NQN rule (`agent.ValidateCntlrNqns`), or a side's
fence whose term is zero or whose host NQN does not decode as the cntlr
host NQN of its pool at its term (`agent.ValidateSideFence`) — and
converged nothing. `SyncupDn`, `SyncupSide` and `SyncupCntlr` can return
it, and the same values are formed or checked on this side first —
`extent_size` by RW9's gate, the SP's `bdev_conf` by RW14's, the host NQNs
by the name formats of `common` — so a request this worker sends should
never provoke it: from a live agent, a `ReplyCodeInvalidConf` means the
agent's copy of those rules and `model`'s have drifted apart (`dnagent.md`,
Shared mechanism — package `agent`). A failed save (`ReplyCodeSaveFailed`)
means the agent could not save the request to its local store and so
refused it (`dnagent.md` SH5): the request did not become the agent's
desired state and nothing was converged, and the reply carries the
revision the agent still holds for the object, zero when it holds none.
The agent answers the object's rounds from what it still holds
(`dnagent.md` SH28), so a request at a revision the agent does not hold,
or for an object it does not hold, is re-issued by each round (RW4 step 5)
until a save succeeds, and one at the held revision by each round that
answers a non-zero code. The main cause is a local store on a full or
read-only disk, an operator event; a save that the agent's soft timeout
cut off is another (`dnagent.md` SH4). It is logged at Error: a rejection
neither sets nor clears a health epoch (HL1, HL2), so this record is where
the worker's log shows the fault, once for each refused `Syncup*`; the
node's local store row (`local_store_info`) shows the disk's refusal as
the node's health epoch (HL1), and a primary whose `SyncupCntlr` of a
revision newer than the one its agent holds is refused, for a failed save
or an invalid conf, reads unhealthy on its later rounds while they answer
from the older one (HL9); a refused re-send of the held revision makes
none of its rounds unhealthy.

`ReplyCodeLeftover` is the one non-zero code that is **not** a rejection:
the request was applied — the desired state is stored and the converge
built what it could — and the node still holds objects the desired state
does not want, or a listing of what it holds did not answer, which proves
nothing either way, or a condition the agent reports the same way so that
its `Syncup*` is re-sent (`architecture.md`, Teardown by sweep). It is
logged as `syncup leftover` (`log.md`, Leftovers) beside the ordinary
`syncup result`. A leftover is normal while a removal the sweep started is
still under way — a leg's or a clone source's controller the cn agent
detaches, or a host whose controllers a disk node waits to see gone — so
that pass's `Syncup*` reply carries the code, and the first round
answering from an observation that no longer finds it, with nothing else
left, answers code zero and ends the re-sync.
A background read only computes the observation's code and removes nothing
(`dnagent.md` SH29), and the agent registers nothing for a leftover: its
background waiters finish only the removals a converge started. So the
sweep a leftover brings back is the one in the re-sync RW4 step 5 issues
on that code, and a leftover that re-sync still finds is logged every
round, which is what makes one that lasts visible in the log; what names a
condition only a read's verdict gives is the agent's own `sweep leftover`
record of each read's verdict (`log.md`, Leftovers).

The rejection handling does not enumerate the codes: only
`ReplyCodeStaleRevision`, `ReplyCodeStaleTerm` and `ReplyCodeSaveFailed`
raise the record to Error, every other value — including one this worker
does not know — is Info, and an unknown code counts as a rejection,
because a reply this worker cannot interpret carries no verdict it may act
on. Nothing that arms a re-send is remembered either way (RW2) — a cntlr
child keeps only the revision an invalid conf or a failed save refused,
for HL9's verdict: the re-send is not armed here, it comes from the NEXT
round's own reply, which repeats the same code or the same revision
mismatch until the agent's answer changes. An agent that stores a non-zero
outcome must therefore report it on `Check*` too, or the `Syncup*` that
would clear it is never issued. A gRPC error is logged and left to the
next round, a due send of a cntlr child staying due (RW2). A desired
change that arrives while a syncup is in flight is applied when it
returns.

RW6. **Immediate syncup.** A desired change from the parent triggers a
`Syncup*` at once, without waiting for the round. A change that arrives
while a round waits for its reply (RW4 step 3) is applied there and then,
because that reply may be a whole interval away (RW9): the round is
**abandoned** — its reply would answer the request built from the
superseded revision — and its stream is dropped with it: RW4 step 4 never
reuses a stream across a round that ended without a reply, and an abandoned
round is such a round. An abandoned round carries **no** health verdict:
nothing was observed about the agent, the round was only overtaken. Its
stream is dropped **before** the change's `Syncup*` is sent. Reason: the
drop is for the sake of the round's reply, which would answer the request
built from the superseded revision and must never be read as a later
round's answer, and no lock rides on it: the round holds none the
`Syncup*` needs, because the agent answers it from its latest observation
and takes no lock for it (`dnagent.md` SH25), and the `Syncup*` cancels
the object's background read itself before it waits for its locks, or,
when a gate refuses it as it arrives or while the agent's latest save
stands failed, leaves that read running (`dnagent.md` SH30). The next
round opens a fresh stream, which the agent answers with the complete
`*Info` again (`architecture.md`, Check streams). The sp coordinator is the
one parent that hands a change on late, and on purpose: its cntlr children
receive a fan-out once every side child RW14's sides-first hold waits for
has reported it applied, and at the latest one `cntlr_interval` after the
sides were handed it; a fan-out that demotes a primary reaches the demoted
cntlr at once, the sides only when RW22's demotion hold ends, and the
other cntlrs only after RW24's fence round and RW14's hold; a fan-out of a
fence the sides were not handed before reaches the cntlrs only after
RW24's round and RW14's hold. From each hand-over on, this rule applies
unchanged, and a re-send the coordinator hands a cntlr child at an equal
revision (RW16, RW24) is a desired change like any other.

RW7. **Connections.** A process-wide cache from `addr_port` to one client
connection (`grpc.NewClient` with insecure transport credentials, both
client interceptors, the message limit, and the keepalive with its connect
bound — `grpc.md`, Wiring), reference-counted by the objects using an
endpoint and closed when the last one stops. The keepalive is what bounds a
call to an agent that stops answering with no reset, its machine gone or
its process frozen (SIGSTOP, a paused VM): a syncup holds its
object's loop (RW1), so without it a syncup to such an agent would hold
the object's rounds for the whole syncup timeout, and a change that came
every such period would delay the object's health result, and with it a
failover, with no end. Every stream and unary call to one agent multiplexes over that
connection. A stream is opened lazily on the first round and after every
failure, and closed with `CloseSend` plus ctx cancellation on stop (RW11).

RW8. **Round timeout** is the object kind's interval: a reply arriving
later is a missed reply (`architecture.md`, Check streams). A reply in time
is a missed round too when HL7 finds the observation it answers from too
old. The timer is re-armed *after* each round, so a slow round never
queues a burst of catch-up rounds.

RW9. **Inputs from the cache** (RW21), every one used **as stored**:
`dn_interval`, `cn_interval`, `side_interval` and `cntlr_interval` (already
inside the bounds `MinHealthCheckInterval` and `MaxHealthCheckInterval` set
— `CreateCluster` resolved and clamped them at write time,
`architecture.md`, Common validation), `extent_size`, `qos_ratio`,
`dn_bin_conf`. One more is read, but not as stored: `start_hold_conf`,
which HL8 and RW5's unknown-object bound read through
`model.ResolveStartHoldSeconds`; a record without the message reads as
`DefaultStartHoldSeconds`, and a zero is no hold. The intervals,
`extent_size` and `qos_ratio` are read from the process-wide cache every
round, never captured once. A cluster absent from the cache makes the loop
**idle**: no stream, no syncup, one `cluster conf missing` record, a retry
every `DefaultHealthCheckInterval`.

A cluster whose entry fails `model.ValidateClusterConf` makes the loop
**refuse** it: the same quiesced state (stream dropped, RW7 connection
reference released) on the same retry cadence, but with its own
`invalid stored conf` record at Error (Log records), so that the
`cluster conf missing` grep keeps meaning "not in the cache" and nothing
else. The gate sits in `revWorker.run` ahead of the round, so one rule
covers all four object kinds — dn, cn, sp side and sp cntlr — and the
refusal reaches nothing: no stream is opened, no `Syncup*` is sent, no
`err_epoch` is written, no STM runs. A desired change that arrives
meanwhile is still recorded (RW3) but not sent; the first round after the
conf is repaired syncs it. The record is memoized on the error string, so a
steady bad conf costs one record and a conf that changes from one invalid
value to another still reports.

RW10. **Trace ids.** Every round, syncup, fan-out, push, flip and reaction
runs under `common.WithTraceId` with an id made of a prefix of the seed, a
dash and `common.NewTraceId`'s output. The interceptors carry it to the
agent (`grpc.md` T1), whose log then names the worker that sent each
request — the worker suite's "one owner per shard" evidence. A `Check*`
stream's metadata is sent once, at open, under the round that opened it, so
every round also puts its own id in the request's `trace_id` (RW4 step 2),
under which the agent runs the round (`grpc.md` T3), and the background
read the round starts (`dnagent.md` SH29). The `Syncup*` a round issues
(RW4 step 5) runs under that round's id, while an immediate syncup (RW6)
gets an id of its own; the `syncup result` record of a round's re-send also
names the trace id of the observation the round answered from
(`dnagent.md` SH28). Reason: the agent logs a verdict that was not clean
under the id of the read that reached it, so that record joins the
verdict to the re-send it brought, and the re-send's id joins the worker's
record to the converge, which is how a leftover that only a verdict names
is followed to its re-send (`log.md`, Leftovers); the call itself keeps
the worker's own id, the owner's mark in the agent's log.

The parts of an incarnation that outlive one unit of work hold an id of the
same shape for their whole life, minted when each starts: the vote worker's
incarnation (VW1), each role's shard workers, which share one, each
per-object loop, each sp coordinator and each pusher (BM3). Every unit of
work under them still mints its own. A record such a part writes outside a
unit of work carries its id: one id groups every heartbeat, registry scan
and watch, membership and fence record of an incarnation; one per role the
`shard owned` and `shard released` records and the shard workers' scans,
watches and malformed keys; one per loop or coordinator its start and stop
records, and a loop's idle records and its refusals of a cluster's stored
conf as well. Only CM4's startup trace id goes without the seed: the
`ClusterConf` cache (RW21) runs under it across every rejoin after a
self-fence (VW8) and would carry a stale prefix. Reason: a Go case with
several workers tells each worker's records apart by these ids, and an
operator pulls one incarnation's records by its prefix.

RW11. **Graceful stop.** On ctx cancellation the loop finishes an in-flight
unary call (its own deadline bounds the wait; the stop ctx is not the RPC
ctx), logs its `syncup result` and judges its reply no further — no health
verdict and no report, as a failed round reports nothing on the way out,
though the bitmap compare of a cntlr's syncup still runs on the reply and
can start a push that the stop then waits for (Known limits, Undriven
windows) — then `CloseSend`s and cancels the stream, releases the
connection and logs `revision worker stopped`. A loop cancelled while it
still waits for its predecessor (RW1) has done nothing yet: it returns once
its predecessor has stopped, and logs neither `revision worker started` nor
`revision worker stopped` (SW3). A parent that goes on running — the shard
worker on a delete or a rescan (SW3, SW4), the sp coordinator on its child
diff (RW14) — runs such a stop on a goroutine of its own and does not wait
for it, so no other object it drives waits out that call, save the cntlr
half of an sp fan-out that restarted a side the sides-first hold waits for
(RW14): the hold waits for that side's report, which its new child can send
only once the old child's stop has returned (RW1), so those cntlrs can wait
out the call up to the hold's one-`cntlr_interval` bound. A parent that
stops joins its children, those stops included, with a wait group (SW5).

RW12. **No backoff anywhere.** The round is the retry cadence for
everything the loop could not finish — an unreachable agent, a rejected
syncup, a leftover reply, a cntlr's send that is due (RW2), a health write
that did not commit, a `DnConf.formatted` write that did not commit
(RW13), a missing cluster conf. A failed PUSH of a clone chunk is the one
thing NOT on that list, and not because it waits longer: it arms nothing at
all (BM6), so no round retries it. It is re-planned only when a `Syncup*`
of the cntlr issued for some other reason is accepted, from the agent's
own acknowledged set (BM2).

RW23. **New observations.** Each loop keeps the latest observation time it
has seen for its object in a round's reply or a `Syncup*` reply
(`dnagent.md` SH28), and a round's reply whose observation time is later
than that answers from a new observation. Of the rounds whose reply comes
in time from an observation that is not too old, only one on a new
observation that a round asked for (HL7) adds to a run of rounds in a row:
a cntlr's run of unhealthy verdicts (AR10) and a DN's run of disagreeing
count compares (RW13). A round whose observation is too old counts in each
run as a missed round does (HL7): it adds to a cntlr's run every time and
does nothing to a DN's. A `Syncup*` reply's observation is seen but never
adds to a run. A round that answers from an observation no round asked for
is seen too, and neither adds to a run nor ends one, since it gives no
verdict and makes no compare (HL7). What ends
a run is that run's own rule: only an agreeing compare ends a DN's run, and
only a round on a new observation that a round asked for makes a compare
(RW13), while any clean
health verdict ends a cntlr's run, that of a round on an observation already seen
or of a `Syncup*` reply included, and so does a round whose agent answers
that it is starting within the start hold (AR10, HL8); past the hold
such a round counts as a missed round does. The time seen is forgotten when
the object moves to another endpoint (RW13), and a loop starts with none.
It is forgotten too, with the first round after a pause (HL7), when a
round's reply carries another agent start than the loop's rounds last
carried (HL8): the restarted agent stamps from its node's clock again,
which may have stepped back behind both, and kept they would read every
new observation as not new and as asked for by no round until that clock
passed them; the agent's start is a pause in the rounds.
A child restarted at the same endpoint never counts in its cntlr's run
(AR10) what a look its predecessor saw reported: its loop's start is a
pause (HL7), and the new loop starts only once the old one has stopped,
its call in flight finished (RW1, RW11), so every observation the old
loop saw ended before the new loop's first round and gives that loop no
verdict until it is too old, when a round on it counts as a missed round
does, by its age and not by its rows (HL7; Known limits). Reason: while a
converge holds an object's reads off, several rounds carry one
observation, and counting each of them would act on one look.

### dn role — `worker/dnrole.go`

RW13. Inputs: `cluster_id` and `dn_id` from the key, `addr_port` and
`revision` from the value. Per syncup the loop reads the cluster conf from
the cache and, at one store revision (EU4), the `DnConf` at `DnConfKey` of
the cluster and endpoint together with the `DnRev` of the DN that record
names, so that the record comes with the revision it belongs to (a missing
`DnConf`, or one that names another `dn_id`, that of another node created
at the address after this one's delete: log `dn conf missing`, skip, retry
next round; a read that fails fails the syncup, whose `syncup result` names
the read's error, and the next round retries); it sends a
`SyncupDnRequest` carrying `cluster_id`, `dn_id`, the revision,
`side_pointer_list` from the record's `side_ptr_list`, `extent_size` from
the cluster's `dn_bin_conf` — the cluster size of the node's store —,
`formatted` from the record, and `nvme_tr_conf`, the listener the record
gives the node, which the cntlrs connect to and which the agent's own
listener must match. Rounds send a
`CheckDnRequest` carrying `cluster_id`, `dn_id`, the revision, `show_info`
and `trace_id`. Health per HL1, judged against a cache of the record's
`err_epoch` that the syncup's read re-seeds and that the health monitor
re-reads itself, with the same read, before a verdict once
`nodeRecordMaxAge` has passed without its reading or writing the record
(HL3). A put whose only change is `addr_port` re-syncs the node at its new
endpoint: the loop drops its stream and connection reference and continues
at the new address; no delete ever reaches the agent (`architecture.md`,
dn / cn roles, [D10]).

**The formatted flag.** An accepted reply (code zero or
`ReplyCodeLeftover`, RW5) that a judged round or a `Syncup*` brings, whose
latest known `DnInfo` (HL5) shows the node's store row (`lvstore_info`)
`RES_STATUS_OK`, from a node whose record the loop last read without
`formatted`, sets `DnConf.formatted` (MD6's `SetDnFormatted`), which gives
the node its capacity key in the same transaction (MD4; `architecture.md`,
Capacity index keys) and bumps its `DnRev`, so the node's next request
carries the flag. A write that commits is logged `dn formatted`; one that
finds the flag set writes nothing and logs nothing; one that fails is
logged `dn formatted write failed`, and the next such reply tries again.
The loop's cache of the record takes the flag on a success, so a standing
reply writes once. Reason: no side is placed on a node before it reports
its store, and from then on the node's agent never creates a store over
one that does not load: a store that does not load on a formatted node is
an error row, never a reason to format the disk again (`architecture.md`,
Disk nodes).

A round's accepted reply that answers from a new observation (RW23) that a
round asked for (HL7) is also a **count compare** when three things hold:
the last read of the record — a syncup's, or HL3's re-read — found this
DN's record with its `DnRev`; the disk counts in the latest known `DnInfo`
(HL5; `DnInfo.disk_counts`, the node's store in extents, which the agent
sends only beside an OK `lvstore_info` row) are present; and the revision
of the reply that carried those counts — that of the observation they
belong to (`dnagent.md` SH28) —, the round reply's own and the `DnRev`
revision read with the record are one. A compare sets the counts' free
extents beside the record's `free_ext_cnt`. At one revision a DN has one
side pointer list and one free count: every change of its free count also
changes that list and bumps its `DnRev` (`architecture.md`, Per-operation
allocation). An agreeing compare ends the run of disagreeing ones, and the
second disagreeing compare in a row logs `dn free count disagrees` (Log
records), once until a compare agrees. Nothing else extends or ends the
run: not a `SyncupDn`'s reply, a rejected round, a missed one, a round
that answers from an observation already seen or from one no round asked
for (HL7), nor a round whose counts are absent or whose revisions differ.
Two in a row, because one compare can disagree with no fault: while two
owners overlap (VW7), the other owner's `SyncupDn` can hand the agent the
revision of this loop's record with a side pointer list read after it,
until either owner's watch delivers the newer revision; and only rounds
on new observations count,
so that the two compares rest on two different looks at the node and lie
at least a round apart. Nothing is written for a disagreement, neither the
agent's count nor an `err_epoch` (HL1). Reason: the record's count and the
node's store are kept by different programs, and nothing else compares
them; the dn role writes the record only on a health change (HL3) and the
formatted flag above, so storing the agent's count would need a new kind
of write.

### cn role — `worker/cnrole.go`

The mirror image, without RW13's count compare and formatted flag: the
`CnConf` at `CnConfKey`, read alone with a plain `Get` (missing, or naming
another `cn_id`: log `cn conf missing`, skip, retry), a `SyncupCnRequest`
carrying `cluster_id`, `cn_id`, the revision, `cntlr_pointer_list` from
the record's `cntlr_ptr_list` and `qos_ratio` from the `ClusterConf`, a
`CheckCnRequest`, and health per HL1.

### sp role — `worker/sprole.go`

RW14. The SP revision worker is a **coordinator**. On every desired change
(an `SpRev` put: `revision` plus `sp_name`) it loads the SP with
`model.LoadSp` (MD3) — a loaded `SpConf` whose `sp_id` is not the
coordinator's reads as the SP gone, in the fan-out as in the reaction
pass's load, since the name was deleted and created again for another
pool, whose state sent under this pool's revision would make the agents
refuse the new pool's own requests (`dnagent.md` SH8) — reads the other
pools' records its cntlr requests derive from (RW16), resolves the
`dn_id` of every side of the SP (through `DnByAddr` by the side's
`addr_port`) and every cntlr's `cn_id`, builds every `SyncupSideRequest`
and every `SyncupCntlrRequest` once (RW15, RW16), keeping with each side's
plan the side's `err_epoch` as that same load read it, for the sides-first
hold (below), and diffs its **children**: one per side — the sp id, leg id
and side id — and one per cntlr. The sides of the SP are those of its
slices' groups and, after them, the side of every repair's new leg, in
`repair_name_list` order, and of every migration's new leg, in
`migr_name_list` order (`architecture.md`, Repair): a repair or a
migration whose group the load does not find gets no request for its new
leg's side, since the request takes the group's `ext_cnt`, and the
coordinator logs the record it skips, `sp group missing`. Each side's plan
names the record that owns the side — its slice, its repair by name and
`rep_id`, or its migration by name and `migr_id` — which its health writes
take (HL2). New: start; gone: stop (RW11), without waiting for the stop; a
child whose endpoint changed is restarted at the new one, the new child
driving nothing until the old one has stopped (RW1); so is a side child
whose side moved to another record: a finish moves a new leg into its
group with its leg id and side id (`architecture.md`, Repair), so the diff
compares the record that owns each side, and the restarted child's fresh
monitor writes to the record the new plan names; every remaining child
receives its new request as a desired change (RW6). A child whose
**request** changed while the `SpRev` revision did not is restarted too: a
health write to a `Cntlr`, a `Slice`, a `Repair` or a `Migration`, records
the cntlr requests carry, changes those requests and moves no revision
(HL3), so a re-resolution tick that rebuilds the requests restarts the
cntlr children concerned. The restart only refreshes the request the child
sends on its next syncup; it delivers nothing to an agent already at that
revision, save the one send a primary's new child owes its relay (RW24),
since a round sends a syncup only on a non-zero code, a different revision
or a due send (RW4). A cntlr request whose derived fields alone
changed is no reason to restart: it is sent again at its revision instead
(RW16). That is the fan-out: unordered within each kind, sides before
cntlrs (below), a demoted cntlr before both (RW22), and the cntlrs after
RW24's fence round when the fan-out carries a fence the sides were not
handed before. `ErrNotFound` from `LoadSp` means the SP is being deleted:
log `sp deleting`, keep the children until the `SpRev` delete arrives (the
agents tear down through the pointer lists). An endpoint without a
`DnConf` or `CnConf` leaves that child **idle**: the fan-out builds no
request for it, so the diff treats it as gone — a running child is stopped
(RW11) and none is started — and logs `sp child unresolved`. While the
last fan-out left anything unresolved — such an endpoint, or a latched
SP's cntlr whose record is missing (below) — the coordinator re-resolves
every `cntlr_interval`, and the fan-out that resolves one starts a new
child for it — a cntlr's with the sides-first release below — which drives
nothing until an old one's stop, if still running, has returned (RW1). An
unresolved cntlr leaves its own child alone idle: the side requests carry
the pool's fence, which the primary's record gives without its node's id
(RW15), and no cntlr request names a peer's node. An SP with no cntlr, as
the sp drain's first step leaves it, sends no side request at all: its
side children stay idle and the fan-out logs `sp sides idle` (SPD7). The
primary's leg rows are still placed on the record that holds each leg, its
slice, its repair or its migration (HL2).

**Sides first.** The side half of the diff is applied at once, unless a
demotion hold keeps it back (RW22). The cntlr half — every running cntlr
child's new request, and every cntlr child to start — is HELD until every
side the hold waits for has reported the fan-out's revision (or a newer
one) applied, or until one `cntlr_interval` has passed since the hold
began — when the sides were handed the fan-out, or when the fence round
before it ended (RW24) — whichever comes first. The hold waits for a set
of sides: the running side children whose `Side` record carried no
`err_epoch` in the load the set is taken from; the side of a repair's or a
migration's new leg is waited for, since the primary connects it. A hold
takes the set from its fan-out's load when it begins, and from a bump's
load when the bump — a fan-out of a newer revision — replaces the held
plans (below); nothing else changes it. A re-fan at the held revision,
such as a re-resolution tick's, keeps the set and adds none of the side
children it starts; a side child of the set that the diff stops is not
waited for, and one the diff restarts is. Until a bump takes the set
again, a side that turns unhealthy during the wait stays in it, so one
whose agent stops answering can hold the cntlrs for the whole interval,
and one whose epoch clears meanwhile is not added. A side the load found
unhealthy is left out because the hold only narrows a race (below):
waiting for a side that does not answer — on a dead disk node, such as the
side of a repair's bad leg there (AR8) — would make every change of the
pool wait the whole interval and let a failover fire inside the wait. A
side left idle (above) is not waited for either, and a hold that waits for
no side lets the cntlrs go at once. A side child the diff restarts — at a
new endpoint, on a changed request, or when its side moved to another
record — reports nothing until the old child's stop has returned (RW1; the
cost is below). A cntlr child the diff stops is stopped at once, beside
the sides', and one it restarts is started with the release. A side child
reports each accepted reply (RW5) whose revision is newer than the last
one it reported, and, whenever it changes, the fence of the side's pool
its reply's own report gives (HL5, RW24); a `CheckSide` reply counts as
much as a `SyncupSide` one, because a side whose agent already holds the
revision is sent no `Syncup*` at all (RW4 step 5). A round that answers
from an observation no round asked for reports nothing (HL7), so a new
side child whose first round brings no `Syncup*` — its agent already
holding the revision, after a handoff or a worker restart, or when the
diff restarts the child — reports from its second round at the earliest
(the cost is below). The hold lives on the coordinator's loop, released by
those reports or by a timer on the same loop, and never blocks it:
reports, ticks and the next desired change are served while it waits, and
every child keeps its rounds. A fan-out that finds a hold pending replaces
what is held — a bump takes the sides to wait for afresh, from its own
load — and keeps the deadline, so a stream of bumps cannot hold the cntlrs
past one interval, and the superseded requests are never sent (RW3); one
that demotes a primary ends the hold instead, and its demotion hold keeps
the newest plans (RW22). A release by the timer logs `sp sides unsynced`
(Log records). Nothing of the hold is persisted: a new owner, or a
restarted worker, holds its own first fan-out the same way, after the
fence round that fan-out runs (RW24). While a hold is pending, the
coordinator judges every leg row by the held plan (HL2). The order narrows
a race and is no correctness dependency: a primary's converge of a request
that names a new leg — a grow's, a repair's, a migration's — finds the
leg's export standing on its disk node, rather than failing the leg's
attach and waiting for the round that re-sends the request (RW4). What
keeps an old primary off the legs is the disk nodes' fence and the relay
of its confirmations (RW24), never an order of the fan-out.

**What the hold costs.** No demotion RW22 finds is held by it: the
demotion hold hands a failover's or a handover's demotion to the old
primary, and gives the controller node of a primary that a replacement
deleted the wait to tear its stack down, before the sides take the new
fence, and RW24's fence round then holds the promotion for the fence's
confirmations. A failover whose old primary does not answer — every
failover of one that cannot be reached, since the worker judges no
reachability — holds its sides and its promotion for the whole demotion
hold, then its promotion for the fence round, up to `FenceRoundIntervals`
`cntlr_interval`s while a side that answers its rounds has not confirmed,
and then for the sides-first hold, up to one `cntlr_interval`; a
replacement of the primary that RW22 finds holds its sides and its new
primary for the whole demotion hold, since the deleted cntlr reports
nothing. Only an accepted reply reports, so a side the hold waits for
whose agent does not accept the fan-out's revision costs that fan-out up
to one `cntlr_interval` of cntlr latency and an `sp sides unsynced`
record, a failover's promotion included, and RW9 lets that interval be as
long as `MaxHealthCheckInterval` allows. A side on a dead disk node costs
that only in a hold that waits for it: one whose fan-out loaded the pool
before the side's child had stamped its `err_epoch` (HL2), or one during
which the disk node dies. A disable of the primary hands its role over
inside such a hold whenever AR5 has a candidate, the handover's demotion
hold ending that sides-first hold (RW22). Every hold that takes its set
from a load made once the epoch is stamped — its fan-out's when it begins,
a bump's that replaces its plans, or, when it begins as a fence round
ends, that of the newest plans the round kept (RW24) — leaves the side
out, and a repair's bad leg keeps its side's epoch until the repair's
finish frees that side, so a bad leg costs no such hold. RW24's fence
round is the exception: it waits for a side whatever its epoch, save one
whose latest check round got no answer, so a side that does not confirm
while its agent answers its check rounds costs a failover, a handover, or
any fan-out of a new fence, the round's bound; a dead disk node's side
costs it until its child's check round gets no answer, at most the
syncup's own deadline when its syncup of the round is in flight, and no
longer than that bound. The price of leaving a side out is the narrowing
itself: a side the load found unhealthy that answers after all is not
waited for, and the race above stays open for it. The cost is also paid
in normal operation: a new side — of a new SP, a grow, a repair's or a
migration's new leg — whose first `CheckSide` and `SyncupSide` reach its
disk node before the dn role's `SyncupDn` has introduced its pointer is
refused (`ReplyCodeUnknownObject`; normal per RW5) and tries again at its
next round, one `side_interval` after its first round ended, which falls
after the hold's deadline when the two intervals are equal, as they are by
default. It is paid as well, in part or in whole, when the diff restarts a
side whose old child is still inside a `Syncup*`: the new child sends and
reports nothing until that call has ended and the old child has stopped
(RW1, RW11), which can be up to `DefaultWorkerSyncupTimeout` later — past
the hold's deadline at the default `cntlr_interval`. And it is paid at the
first fan-out of a new owner or a restarted worker, and at a fan-out that
restarts a side, for each side the hold waits for whose new child's first
round brings no `Syncup*`, its agent already holding the fan-out's
revision: that round answers from an observation no round asked for and
reports nothing (HL7), and the child's next round comes one
`side_interval` after the first ended, after the hold's deadline when the
two intervals are equal. Such a hold runs to its timer and logs
`sp sides unsynced`, and the cntlr requests it holds, and the cntlr
children it starts, go about one `cntlr_interval` after the sides. At a
coordinator's first fan-out that wait falls inside the fence round, which
waits for the same second rounds to report the sides' fences (RW24), and
the sides-first hold after it adds no wait once its bound, which runs from
the fan-out, has passed.

Between the load and the plan the fan-out validates the SP's stored
`bdev_conf` with `model.ValidateBdevConf` (`architecture.md`, Common
validation): the pool's geometry and timers travel verbatim inside
`bdev_conf` to the cn agent, so this is the one place the worker can
refuse to hand that agent a geometry nobody chose. A refusal emits one
`invalid stored conf` record (Log records, once per distinct error) and
builds no request, starts no child and updates no running one —
`buildPlan` and the child diff are simply not reached. It arms the same
fan-out retry a failed `LoadSp` arms, because the tick re-enters the
fan-out only when a retry is armed and the child diff — the other thing
that arms one, through the idle count — was not reached. What it
deliberately does **not** do is stop the children already running: they
keep driving the plan built from the last good conf, because a conf that
cannot be read is not a reason to stop serving IO. The read of the other
pools' records the cntlr requests derive from (RW16) comes after it, and
one that fails builds nothing either: it logs `sp links read failed` and
arms the same retry, since a request built without them would take the
clone-source hosts off the transfers' subsystems and the source paths off
the clones.

Ahead of those two the fan-out of a live SP checks that every record a
list of the `SpConf` names was found (MD3): a cntlr, a slice, a thin
device, a subsystem, a clone, a transfer, a migration or a repair whose
key is missing refuses the plan in exactly the same way, one
`invalid stored conf` record naming the keys, the retry armed, the
running children kept on their last plan. The agents read the lists a
request carries as complete and converge on a missing entry by tearing its
resources down, so a request built without a lost thin device would have
the primary delete that volume's lvols from every slice store for good.
The pool waits for an operator to put the record back (Known limits). A
missing node record is not refused: the endpoint rule above leaves idle
the children it cannot resolve, and the fan-out names the keys it drives
past in `sp sub-object missing`. Nor is a latched SP's missing record: its
lists hold no volume, since `DeleteStoragePool` refuses an SP that still
has one (`architecture.md`, Storage pools), its teardown is what the drain
asks for, and the drain judges for itself the keys it needs (SPD12), so
its fan-out drives what it can.

A load whose `SpRevision` (MD3) is ahead of the revision the coordinator
was delivered builds nothing either — no request, and no child started,
stopped or updated — and arms no retry, because the newer revision's own
delivery is a desired change, which re-enters the fan-out. A load runs
ahead whenever it follows a bump that has not been delivered yet: a tick's
fan-out (the idle re-resolution, or a retry the fan-out armed) between a
bump's commit and its delivery, say, or a new owner's first fan-out from
its parent's older value. Every request is labelled with the delivered
revision (RW15, RW16), so the plan built then would pair that label with a
newer role: a promotion labelled with the revision its agent applied as a
standby restarts the child (its request changed, its revision did not), the
agent answers the first Check at that revision with a clean standby shape,
RW4 step 5 finds nothing to re-sync, and HL2 would settle the promoted
cntlr on that reply.

RW22. **Demotion hold.** A fan-out **demotes** a cntlr in four cases: the
cntlr's running child was last handed a primary plan and the fan-out's
plan makes it a standby, which only a failover or a planned handover does
in production (AR5); the fan-out's plan makes it a standby and its record
names a demotion (`demoted_revision`, which `model.Failover` and
`model.HandOver` write in their own transaction, MD6) that its child has
not reported applied, or that no child of the coordinator's could report,
unless the demotion hold already waits for it at that revision or a newer
one, or holds its record at that revision or a newer one in the marks a
fence round keeps and a hold that ends a round takes over (below); the
cntlr's running child was last handed a primary plan and the `SpConf` no
longer lists it, in an SP that is not being drained, as after a cntlr
replacement of the primary (AR7), which deleted it; and, where no child of
the coordinator's was handed that deleted primary's plan, in an SP that is
not being drained, the cntlr a primary's record names as the primary its
replacement deleted (`replaced_cntlr_id`, with the replacement's revision
in `replaced_revision`, which `model.ReplaceCntlr` writes in the
replacement's own transaction, MD6), demoted at that revision, unless the
demotion hold already waits for it at that revision or a newer one, or
holds the primary's mark at that revision or a newer one in the marks. A
primary the conf still lists but the fan-out leaves idle (RW14), and one
the sp drain deletes (SPD8), are no demotion. Such a fan-out runs a
demotion hold ahead of everything else: the demoted cntlr is handed its
plan at once (RW6), and the side half and every other cntlr's request are
held until each demoted cntlr has applied its demotion, or until the
hold's bound has passed, whichever comes first. The bound is
`HandoverReleaseTimeout` when a cntlr the hold waits for is handed a
standby's plan that carries `release: HOLD`, the old primary of a planned
handover, and `DemotionHoldTimeout` otherwise, a takeover's. Reason: the old
primary of a planned handover runs its whole release inside the
`SyncupCntlr` of its HOLD — its gates suspended, its stores unloaded clean,
its mirrors stopped in order, its legs detached — while its gates hold the
hosts' IO for `MaxGateSuspendMs` from the HOLD; a bound cut at the
takeover's would start the fence round partway through a release that
takes longer, and the new primary would start unclean, with a lease wait
and a compare of every region that holds data. `HandoverReleaseTimeout`
stays below the gates' deadline and not below `DemotionHoldTimeout`, and
the rest of the gates' deadline is for the fence round and the promotion.
A release that outlasts it meets the fence round, and the new primary
starts unclean. A cntlr child
reports as a side child does (RW14): each accepted reply (RW5), a
`CheckCntlr` one as much as a `SyncupCntlr` one, whose revision is newer
than the last one it reported; and, from a reply at the revision of the
plan it drives, the planned handover's fields whenever they change — the
term of the request in HOLD whose release has ended (`CntlrInfo.released`),
the term it serves (`term_served`), and whether every gate it shows, of a
namespace or of a transfer, has no base. A demoted cntlr has applied its
demotion once it has reported the demotion's revision, or a newer one,
and, when the plan it was handed carries `release: HOLD`, once it has
reported its release ended at the term that plan carries, the pool's new
term. The term is the revision of the transaction that moved the role,
which a later revision may follow before the fan-out, so the release is
never compared with the fan-out's revision. A reply with
`ReplyCodeLeftover` is accepted, so a demotion whose converge left
something not as wanted ends the wait as one with code zero does. Reason:
the old primary has taken the demotion's request, and the disk nodes'
fence keeps it off the legs whatever it still holds (RW24), so no leg has
two writers; and the hold is bounded in time anyway. Then the sides are
handed the fan-out under RW24's fence round when the hold's plans carry a
fence, and the other cntlrs follow under the sides-first hold, which takes
the sides it waits for (RW14) from the side plans of the newest fan-out
the hold and the round kept, and whose bound of one `cntlr_interval` runs
from the round's end, or from the demotion hold's end when no round runs.
The demotion hold waits for the demoted cntlrs alone, so it holds the
other cntlrs even when every side is idle. Like the sides-first hold, it
lives on the coordinator's loop and never blocks it, and a demotion hold
its timer ends logs `sp demotion unsynced` with the cntlrs that had not
applied their demotion (Log records).

The worker judges no reachability; one wait serves both cases. The
demotion hold lets a reachable old primary apply its demotion before any
side takes the new fence and cuts it off its legs (`architecture.md`,
Failover): in a takeover it ends its stack as a deposed primary, its
listener inaccessible and its gates with no base, whose IO fails with a
path status, so hosts retry it on another path rather than read an error;
in a planned handover its release in HOLD keeps its listener optimized
while its gates queue the hosts' IO and stops its mirrors in order, so
that the new primary starts them clean; and its report ends the demotion
hold early. One that cannot be reached never reports, and the wait is
sized so that a host that follows the discovery log drops its path,
withdrawn from the records, before the fence (`architecture.md`, [D18],
and `architecture.md`, Host view): nvme-stas collects discovery log
changes for 1.5 s before it disconnects a path. A node of the Kubernetes
driver drops it only once it holds a path to a listed cntlr that shows the
volume's namespace (`csi.md` CSI15), which the wait does not bound.

A fan-out during the demotion hold replaces what is held and keeps the
deadline, and a demoted cntlr is handed its newest plan at once. A further
demotion joins the demotion hold and re-arms its timer, with the bound the
joined hold reads — `HandoverReleaseTimeout` while a cntlr it waits for,
or the new one, is handed a plan in HOLD — so that every demoted agent has
the whole wait. A demotion that joins a planned handover's hold, as a
takeover of its new primary does, so re-arms the whole
`HandoverReleaseTimeout` from the join, and that hold, and the fence round
after it, can outlast the old primary's gates' `MaxGateSuspendMs` from the
HOLD when a cntlr it waits for does not report; those gates then fail
their queued IO with a path status, which the hosts retry on the new
primary (RW24). A demoted cntlr that a newer plan makes
the primary again leaves the demotion hold and is held like any other
cntlr, and a demotion hold left with no cntlr to wait for ends. One the
newer plan does not name — a cntlr replacement deleted it, or the fan-out
left it idle (RW14) — stays in the demotion hold, because its agent may
still export its namespaces optimized: the diff has stopped its child, so
nothing reports for it, and the demotion hold waits out its timer unless a
later plan names that cntlr again. A demotion found while the sides-first
hold or a fence round is pending ends it: its timer stops, the demotion
hold keeps the newest plans, and the fence round and the sides-first hold
begin again when the demotion hold ends.

The record's demotion is what a coordinator with no running child of the
old primary demotes it by: one that has just started, after a restart or a
handoff — as when the failover's owner lost the shard before its demotion
hold ended, or when the other owner of an overlap (VW7) decided the
failover before this one's first hold started its cntlr children. The
failover's transaction writes it, so every coordinator from then on finds
it, one that starts during the fence round that follows the hold (RW24)
among them; the demoted cntlr is handed its standby plan at once, a new
child started for it, and the hold waits for that child's report as for
any other, and the coordinator then runs its own fence round of the
pool's fence. The demotion hold's end clears `demoted_revision` on each
demoted cntlr whose record named it, where no fence round follows the
hold, and the fence round's end clears it where one does
(`model.ClearCntlrDemotion`), so the record names the demotion until the
sides have taken the new fence; a fan-out during the round takes a
record's demotion that the round still holds for no new demotion. The
clear runs only while the record still carries the revision the hold
read, in a write that bumps no revision, since no agent reads the field:
the cntlr's request leaves it out (RW16), so the clear changes no request.
A clear that fails is logged `sp demotion clear failed` and the record
keeps the field, so a later fan-out that finds no report of the cntlr at
that revision runs the hold again, which costs one more wait. A failover
that makes a cntlr the primary again clears its field in the same
transaction.

A cntlr replacement of the primary deletes the old cntlr, whose child the
diff stops (RW14), so nothing reports for it and its demotion hold runs to
its timer, holding the sides and the new primary. Reason: the old
controller node's teardown of its stack, which the cn role's own syncup
brings, then usually comes before the sides take the new fence, so hosts
on the old path see their IO wait for the new path instead of failing on
the fence. A replacement of a standby is no demotion and keeps RW14's
order, unless it comes during a demotion hold, which holds it like any
other fan-out (above). A coordinator that has just started after a
replacement of the primary, with no child of the deleted cntlr, demotes
that cntlr by the new primary's mark, and its demotion hold, for which
nothing reports, runs to its timer; the demotion hold's end, or its fence
round's, clears the mark as it clears a record's demotion, only while the
record still carries the revision, in a write that bumps no revision, and
keeps it while the round runs, so a coordinator that starts then still
finds it. The demotion hold is no correctness dependency: at its end the
sides go whether the old primary reported or not.

**The handover's phases.** A planned handover (AR5; `architecture.md`,
Failover) moves the old primary's `release_phase` on from the reports,
on the record of the plan the coordinator last decided for it, through
`model.SetReleasePhase`, a compare and set from the phase the record holds,
or from the one this coordinator last wrote until a plan shows it, or shows
the cntlr with no handover (no plan, the primary's, or phase NONE; a plan of
another phase is one loaded before the write, and keeps it):
`RELEASE_PHASE_HOLD_SENT`, which `model.HandOver` writes with the
demotion, to `RELEASE_PHASE_RELEASED` once the old cntlr reports its
release ended at its request's term (above); `RELEASE_PHASE_RELEASED` to
`RELEASE_PHASE_FLIP_DUE` once the primary, in a report at the revision of
the plan its child drives, says it serves that same term
(`CntlrInfo.term_served`: its lease wait over or skipped and its listener
optimized); and `RELEASE_PHASE_FLIP_DUE` to `RELEASE_PHASE_NONE` once a
report of the old cntlr answering a request that carries `release: FLIP`
shows every gate it holds with no base. The request's `release` follows
the phase: HOLD for HOLD_SENT and RELEASED, FLIP for FLIP_DUE, none
otherwise (RW16); a write that changes it bumps `SpRev`, one that does not
bumps nothing. A phase another owner moved first is skipped, never
refused. A write that commits is logged `sp release phase moved`, one that
fails `sp release phase write failed`, and a later report tries again.

**The end of a handover whose old primary does not answer.** One step
moves a phase back to NONE before the old cntlr's report ends it, a step
of the pass where reactions run, after AR3's suppression and AR4's write
of the clocks (AR1): a cntlr of the pass's snapshot that is not the
primary and whose `release_phase` is not NONE has it written NONE, from
whichever phase it holds, through `model.SetReleasePhase`, once the
primary's latest report (AR1) carries `term_served` at the primary's
`primary_revision` — the role has moved and the new primary serves its
term — and the old cntlr has been unhealthy for `cntlr_unhealthy`, by its
record's `err_epoch`, with this coordinator's own latest verdict on it
unhealthy (AR10) and its latest round unanswered: no reply in time, a
broken stream, an observation too old (HL7), an unknown object past its
hold, or a starting answer past the start hold or after its node's data
plane restarted, which HL8 counts as missed rounds, with no answer of a
round or of a `Syncup*` since, a starting one within the hold included. It
is the health bookkeeping AR7 gives up on a cntlr by, and no timer of its
own. At a level where reactions stop, and while AR3 holds them for a
worker that reaches no agent, the end waits until they run again. An old
cntlr that answers keeps its phase, though it never releases: its reports
alone move the handover on. A starting answer past the hold or after a
data plane restart is no answer here, as it is none for the cntlr's health
(HL8). The write is logged `sp handover ended unanswered` at Warn, one
that fails `sp release phase write failed`, which a later pass tries
again; the coordinator's report-driven moves then go from NONE until a
plan shows it, so a late report of the old cntlr writes nothing. It is no
reaction and not the pass's one action (AR2). The old primary, if it
answers again, is a standby: its request carries no release, so its agent
tears down whatever it still holds as deposed and takes a standby's shape,
its gates failing what they queued and its listener inaccessible
(`architecture.md`, Failover); one cut off before its HOLD reached it
tears its stack down by its own fence watch meanwhile, and the disk nodes'
fence, which the fence round handed the new term, keeps it off the legs
whatever it holds. `DeleteCntlr` takes the old cntlr from then on
(`gateway.md`), and its controller node can be deleted once it hosts no
cntlr. Reason: the phase is stored on the old cntlr's record in the
transactions that move it, so a worker that takes the pool's shard over
mid-handover resumes from it and sends the same release again, never none
([D25]); a handover whose old primary stopped answering has nothing left
to hold, the new primary serving, while its phase would keep the old
cntlr's record, and its controller node, for as long as the node stays
dead; an agent that starts past its hold is judged as one that does not
answer, and one whose `dnv_tgt` restarted holds nothing of the stack to
release; and the end decides by this coordinator's missed rounds, which a
worker cut off from every agent misses for every cntlr alike.

RW24. **Fence round.** A fan-out whose fence (RW15) the coordinator has
not handed the sides before is handed to them in a **fence round**: at the
end of RW22's demotion hold, when the hold's plans carry a fence; at a
fan-out of a new fence with no demotion — a re-promotion of the primary
under a new term, a forced start, the first primary of a pool; and at the
coordinator's own first fan-out, which knows nothing the sides confirmed,
as after a worker restart or a handoff. Every side of the fan-out is
handed its request at once, all of them carrying the fence — no side goes
before another — and every cntlr plan is held until every side of the
round has reported its pool's fence confirmed at the round's term and host
(`SideInfo.fence`: `confirmed`, with the same `term` and `host_nqn`), or
until `FenceRoundIntervals` `cntlr_interval`s after the round began,
whichever comes first. The round waits for every side whatever its
`err_epoch`: a leg whose side does not confirm is not attached by the
promotion, so a side that answers is worth the wait. Two kinds of side
are not waited for: one whose child the diff has stopped since, and one
whose latest check round got no answer, which no fence reaches either. A side's
child marks it when a check round fails — no reply within the round's
bound, a broken stream, an observation too old, a starting answer past the
start hold (HL7, HL8), or an unknown object answer past its bound (RW5) —
clears the mark at the next reply it judges, of a round or of a `Syncup*`,
that does not answer unknown object, and at a starting answer within the
hold, whose node may still admit the old primary, and reports each change.
A side that goes quiet during the round stops being waited for once its
child's check round fails; while the side's syncup of the round is in
flight its child runs no check round, so the round waits for it until that
syncup's deadline or the round's bound. A fan-out during the round
replaces the held cntlr plans and hands its sides at once; one of another
fence begins the round again for that fence, with a bound of its own; one
of a newer revision takes the sides the round waits for afresh, from its
own load, as RW14's hold does; a re-fan at the held revision keeps them
and the round's deadline. A demotion found during the round ends it and
begins a demotion hold, which takes over the records the round held and
whose end runs a new round; a round so ended logs nothing.

Every other end of a round, by its reports or by its bound, logs
`sp fence round ended` (Log records) with the round's wait, the count of
sides it waited for that had not confirmed and the count of sides it did
not wait for because their latest check round got no answer, clears the
`demoted_revision` of each demoted cntlr whose record the round held
(RW22), and begins RW14's sides-first hold, which takes its set from the
side plans of the round's newest fan-out (RW14) less every side of the
round that has not confirmed, one the round did not wait for included, its
bound of one `cntlr_interval` running from that moment. After
a round a fan-out began with no demotion hold before it, the sides-first
hold is the one of that fan-out: it waits for a side whose check rounds
got no answer, as the hold of a fan-out with no round does, and its bound
runs from the fan-out, so it releases the cntlrs at once when that bound
has passed.

Reason: the disk nodes, not an order, keep an old primary off the legs,
and the new primary attaches only the legs whose confirmation its request
carries (below), so a leg it attaches takes no write of an old primary
(`architecture.md`, [D27]). So the sides are fenced in one parallel round, and the round only waits for
their confirmations, so that the promotion's request carries as many as
the answering sides give: a leg whose side confirms after the round's end
waits for the relay of that later report. The round costs a failover
the syncup round trip of the slowest side it waits for,
`FenceRoundIntervals` `cntlr_interval`s at most. In a planned handover the
round begins when the old primary reports its release ended, or
`HandoverReleaseTimeout` after the HOLD, or after the last demotion that
joins its hold, at most (RW22), and the old
primary's gates hold the hosts' IO up to `MaxGateSuspendMs` from the HOLD:
a round that then runs to its bound can outlast what is left of that
deadline, and the gates then fail their queued IO with a path status, which
the hosts retry on the new primary — a takeover's pause, with no loss.

**The relay.** The coordinator keeps the latest fence each side reported
for its pool, across a restart of the side's child; it drops a side's
when the side has left the pool: one the plan neither drives nor names as
the side of a leg of the primary's request. A side the plan holds as a
leg's but cannot drive — its disk node unresolved, say — keeps the fence
it last reported, since a disk node never takes back a confirmation unless
a request at a higher term reaches it, which only a fan-out sends. The
primary's request carries `leg_id_to_fence`: for each leg it names — of
its groups, and the new legs of its repairs and migrations — whose side
last reported its pool's fence confirmed at the request's term and at the
primary's host NQN of that term, that fence; nothing older and nothing
for a leg whose side reported another. A drain of reports that adds or
drops a confirmation changes the primary's request at its revision: a held
request takes it, and a handed one is sent again at its revision (RW16),
logged `sp fence relayed` with the legs it now names. A primary's new
child — a worker restart, a handoff, the diff's restart — whose request
relays a confirmation sends that request once, whatever revision its agent
holds, unless its first round shows the agent at the driven revision with
every relayed leg's `leg_id_to_leg` row `RES_STATUS_OK`: the cn agent
attaches only a leg its request confirms at the term, so that agent holds
every confirmation the relay names, and a send would change nothing. A
relayed leg not attached keeps the send due. Reason: the agent may hold
the revision with fewer confirmations, as after a restart of the worker
between a side's confirmation and its relay, and the revision alone cannot
tell (`architecture.md`, [D24]).

RW15. **Side request.** A `SyncupSideRequest` carrying `cluster_id`,
`dn_id`, the `side_pointer` (sp id, leg id, side id), `revision` (the
`SpRev` revision) and a `side_conf` with `ext_cnt` from the group,
`sp_level` from the `SpConf`, `provisioned` from the side, `grp_id`, the
group of the side's leg, and `fence`, the pool's fence: the pool's term,
the `primary_revision` of the cntlr with `primary` set, and that cntlr's
host NQN of the term (`architecture.md`, Naming), absent while the pool
has no primary (an SP with NO cntlr gets no side request at all, its side
children staying idle — SPD7). The side of a repair's new leg takes its
group's `ext_cnt` and `grp_id`, and the side of a migration's new leg
those of the group whose leg holds the migration's source side; each is
sent `provisioned` from its side, as a leg's side is. Every side of the
pool carries the same fence in every fan-out, not only in a failover: a
disk node keeps one fence record per pool, the highest term among the
held sides of the pool on the node applies to all of them, and a side
added to a node — a grow's, a repair's, a migration's — takes the fence
from its ordinary request (`architecture.md`, Failover). Everything is
sent as stored and copied, so the request shares no sub-message of the
loaded state with another child's: every child marshals its own request
on its own goroutine.

RW16. **Cntlr request.** A `SyncupCntlrRequest` carrying `cluster_id`,
`cn_id`, the `cntlr_pointer` (sp id, cntlr id), the revision, `bdev_conf`
from the `SpConf`, `sp_level`, `cntlr` (the `Cntlr` record, its
`demoted_revision`, `replaced_revision`, `replaced_cntlr_id` and
`release_phase` left out: RW22's fields are the worker's alone, and their
writes that change no release bump no revision; its `primary_epoch` is
left out too, HL10's, which no agent reads), `id_to_slice` keyed by
the slice id rendered with `IdKeyFmt` — the key the cn agent reads — with
every slice of `slice_id_list` whose record loaded, its groups, legs and
sides embedded, a group with its forced-start mark, its lineage
confirmations and its scrub schedule, `td_list`, `nqn_to_subsystem`,
`clone_list`, `xfer_list`, `name_to_repair` and `name_to_migration`, every
repair and every migration of the SP by its name, at every stage
(`architecture.md`, Repair), `term`, the pool's term (RW15; zero while the
pool has no primary), sent to every cntlr, standbys included, since an
agent refuses a request whose term is below its own (RW5), and `release`,
from the record's `release_phase` (RW22). The primary's request also
carries `leg_id_to_fence`, the confirmations RW24 relays. Every cntlr of
the SP receives the full state (`architecture.md`, sp role) — a clone
whose `deleting` is set included, flagged, while the SP holds its
destination thin device or the load lacks a thin device `td_name_list`
names, and in no chunk push of the primary (CLD5); less a deleting clone
whose destination the SP does not hold, and less a repair or a
migration whose group the load does not find, which no group of the
request names. The clones the request carries are a function of the
pool's records at the load's revision alone, never of a report, so the
requests of one revision are equal and a fan-out at an equal revision
restarts no child for them (RW14).

Two more maps come from other pools' records, read at each fan-out after
the load and outside its revision (RW14): `xfer_id_to_clone_hosts`, for
each transfer of the SP, the clone-source host NQN (`architecture.md`,
Naming) of every cntlr of each pool of the cluster that clones from it,
which the transfer's subsystem admits beside its `allowed_hosts`, every
clone record counted, deleting or not; and `clone_id_to_src_paths`, for
each clone the request carries whose source is a transfer of a pool of
this cluster, the listeners of that pool's current cntlrs, and for any
other source the clone's own `src_tr_conf_list`: a deleting clone keeps
its hosts and its paths for as long as its record stands, so its primary
can detach its volume from the source (CLD14). Nothing of them
is frozen when a clone or a transfer is made: a cntlr created or deleted
in either pool reaches the other pool's requests. Every transaction that
changes them bumps this pool's revision too, but the read is not the load,
so a request may show a change at an equal revision. A cntlr request whose
**derived** fields alone changed at its revision — those two maps, or the
relayed confirmations of RW24 — does not restart its child: the child is
handed it with a new re-send count (RW3), which syncs it at once, and
keeps the send due until an accepted `Syncup*` reply to it (RW2); the
agent saves and applies a request of an equal revision again.

RW17. **Rounds** send a `CheckSideRequest` or a `CheckCntlrRequest` that
names the object by its pointer and node, carries the driven revision,
`show_info` false (RW4) and the round's own `trace_id`.

RW18. **Provisioned flip.** On an ACCEPTED `SyncupSide` or `CheckSide`
reply (code zero or `ReplyCodeLeftover` — the gate RW19 defers to, HL1 the
reason) for a side whose driven request carried `provisioned` false
(`provisioned` moves only from false to true, so the request being driven
and the last one the agent acknowledged cannot disagree here) and whose
own report (HL5) says the side's lvol `ready` — it stands with the size
the request gives —, the child reports the side to the coordinator, which
runs `model.FlipProvisioned` for the side of a slice's group (several
sides reported within one drain of reports share one STM), then
`model.FlipRepairProvisioned` for the side of a repair's new leg and
`model.FlipMigrationProvisioned` for the side of a migration's new leg,
one STM per side, in that order, all before the created flip's. Each STM
that wrote logs one `flip applied` record per side it wrote, with the
revision its own STM committed; a side another owner flipped first, or
whose repair or migration ended meanwhile, is skipped by the op (MD6) and
gets no record. The bump re-fans the SP (RW14), and the re-synced side
carries `provisioned` true, and from then on its disk node exports it
(`architecture.md`, Side provisioning protocol). Nothing is remembered
across a handoff: the new owner's first round that gets a reply carries
the full `*Info`, as the first reply on every stream does (a missed round
drops its stream), and that info becomes the latest known one. That round
answers from an observation no round asked for and flips nothing (HL7);
the first later reply that HL7 lets give a verdict — a `Syncup*` reply the
round brings, or the first round that answers from an observation made
after it — flips whatever is still false.

RW19. **Created flip.** Every `SyncupCntlrReply` and `CheckCntlrReply`
with an accepted code (RW18: code zero or `ReplyCodeLeftover`) is scanned,
by its own report (HL5): a td of the loaded state with `created` false is
a candidate when `cntlr_info.td_id_to_volume` holds its `td_id`, that
entry's `slice_id_to_lvol` key set equals the SP's slice ids exactly —
`slice_id_list`, not the slices whose records loaded, so a slice whose key
is missing, whose lvol no cntlr builds, never lets a td flip with that
slice unaccounted for — and every row is `RES_STATUS_OK`. The reply's
revision is not compared with anything: a volume's lvols are facts of the
slice stores, and identity is guarded inside the STM. A standby holds no
store and completes nothing. Candidates go to `model.FlipCreated` (MD6),
which skips one whose key is gone, whose `td_id` differs or that is
created already; a drain whose replies complete no td makes no created
flip and no etcd traffic. A snapshot volume's namespace is attached only
once its record says created (`architecture.md`, Thin devices), so the
flag rides to every cntlr and the write raises `SpRev`. The call commits
`MaxFlipCreatedPerTxn` candidates at a time, in list order, one STM each,
and each STM that wrote bumps `SpRev` once: the coordinator folds every td
one drain of its reports completed into one call, a set only
`MaxTdCntPerSp` bounds, and one STM over all of it would exceed
`EtcdMaxTxnOps` long before that bound and be refused on every round. One
such STM compares every key it read and every key it wrote — a get of each
candidate's td key, a put of each one it flips, and `SpRev`'s read and put
— so it costs at most two compares per candidate plus two, which
`MaxFlipCreatedPerTxn` keeps within `EtcdMaxTxnOps`. When a call fails at
its second STM or a later one, the coordinator logs that failure and no
`flip applied` record (Log records), not even for the tds the earlier STMs
committed: those stay `created` in etcd, and the refs `model.FlipCreated`
returns with the error go unlogged.

RW20. Health of sides and cntlrs per HL2; pushes per Bitmap pushes; the
reaction pass runs on the coordinator's own ticker (AR1).

### `ClusterConf` cache — `worker/clusterconf.go`

RW21. One per process: a `Range` of `ClusterConfPrefix`, then a
`WatchTyped` from that revision plus one, decoding `ClusterConf`. Entries
are keyed by `ClusterId` of the name and the creation epoch — the name is
the key suffix, the epoch is in the value — and a delete removes the entry.
Readers receive an immutable snapshot of the entry **exactly as etcd holds
it**: the cache resolves nothing, because `CreateCluster` made every
defaultable member concrete when it wrote the key (`architecture.md`,
Common validation), so a zero read back here is corruption or foreign data,
not an omission, save in `scrub_conf` and `start_hold_conf`: the zero of
either turns its setting off, the scrub or the start hold, and a record
that lacks the message reads as no scrub, or as `DefaultStartHoldSeconds`,
which RW9's reader resolves. Each reader validates the snapshot with
`model.ValidateClusterConf` and **refuses** rather than guessing a
geometry the rest of the cluster may not agree with; the cache validates
nothing itself, because its readers refuse differently — idle the loop
(RW9), keep the tick cadence and skip the pass (AR1), fail the DN health
write (HL1) or the formatted write (RW13), which the next reply tries
again — and a validating get would either hide that or log it once per
reader. An invalid conf is deliberately still **cached**: dropping it
would make a cluster whose conf went bad indistinguishable from a deleted
one and send the operator chasing a phantom deletion that never happened.
A value that does not decode is the exception: it ends the watch, and the
rescan skips its key and replaces the whole map, so the last good entry
goes with it — the cache keys an entry by the `cluster_id` built from the
value's `creation_epoch`, which such a value does not give — and the
cluster's loops idle as on a deleted cluster, logging
`cluster conf missing` (RW9), while `etcdutil`'s own record of the decode
names the key and the error. A cluster **absent** from the cache is the
separate RW9 and SW6 idle path, with a record of its own. Watch errors and
compaction are handled like SW4.

## Health bookkeeping — `worker/health.go`

HL1. **Nodes (dn/cn roles).** Evaluated per round and per syncup reply on
the node's own stream; written through `model.SetDnErrEpoch` and
`SetCnErrEpoch`, which maintain the capacity key in the same STM (MD4;
`architecture.md`, Capacity index keys) and refuse, as for no record, a
record at the address that names another node's id; the monitor's load of
the record reads such a record as missing too. The effect of each reply or
missed round on `DnConf.err_epoch` or `CnConf.err_epoch`:

* the stream cannot be opened, breaks, or no reply arrives within the round
  timeout, or a reply answers from an observation HL7 finds too old, or
  says the agent is starting past the start hold or after a data-plane
  restart (HL8): set to now if zero; the in-memory info is marked
  `RES_STATUS_UNKNOWN` (what the worker records itself while the stream is
  dead, `architecture.md`, Live-state reporting — never written to etcd);
* any `RES_STATUS_ERROR` row in `DnInfo` (`disk_info`, `listener_info`,
  `local_store_info`, `lvstore_info`) or `CnInfo` (`listener_info`,
  `local_store_info`), save on a round that answers from an observation no
  round asked for (below): set to now if zero. A node's error row marks
  the node alone: a node with an epoch has no capacity key (MD4), so it
  gets no new side or cntlr; a failover's election passes over a standby on
  a CN with one while a candidate on a node with none stands (AR5; Known
  limits) — the failover of a primary on a node whose local store refuses
  writes starts from that cntlr's own verdict once its `SyncupCntlr` is
  refused (HL9); and a DN's epoch alone withdraws no stuck grow, though it
  completes AR6's condition for a side unhealthy on that node for a reason
  of its own (AR6);
* a clean round — a reply in time from an observation that is not too old
  and that a round asked for (HL7), an accepted code (zero or
  `ReplyCodeLeftover`), no `ERROR` row in the latest known info: cleared to
  zero;
* a round that answers from an observation no round asked for (HL7):
  neither set nor clear, whatever its code and rows; it still triggers the
  re-sync of RW4 step 5 when its code or revision calls for one;
* `RES_STATUS_PROVISIONING`, `PENDING` and `MISSING` never set it
  (`architecture.md`, Live-state reporting); none is an `ERROR` row, so a
  reply that carries them and no `ERROR` row is the clean round above and
  clears it. Legs are the exception: HL2's `Leg.err_epoch` clears on a
  healthy slot of the primary's mirror alone, so no row status but `ERROR`
  moves it;
* a rejection code (stale revision, stale term, unknown object, invalid
  conf, a failed save, or one this worker does not know): neither set nor
  clear; on a round it triggers a re-sync (RW4 step 5), and a `Syncup*`
  reply's is left to the next round (RW5);
* the starting code on a round within the start hold: neither set nor
  clear, and no re-sync (HL8); a `Syncup*` reply's is a rejection, as
  above;
* `agent_reply.code` equal to `ReplyCodeLeftover`: evaluated exactly as code
  zero — the rows above set it, clear it or do neither — and the re-sync of
  RW4 step 5 still runs. The request WAS applied, so the `*Info` is a full
  probe of every WANTED object; a leftover is by definition an object nothing
  wants, so it has no row of its own to be judged by. Reading the code as a
  rejection would freeze health — and the pushes of Bitmap pushes, and the
  RW18 and RW19 flips — for as long as one leftover survived.

The disk counts a `DnInfo` carries beside its rows (`disk_counts`, the
node's store in extents, and the store's typed fields, both sent only
beside an OK `lvstore_info` row) are no row: whatever they say, they
neither set nor clear `DnConf.err_epoch`, and the marking of a dead
stream's info drops them rather than marking them, so RW13's count compare
waits for counts a live stream reports.

The **DN** write needs a usable `ClusterConf` and re-reads it from the cache
per write rather than capturing it: MD4 derives the capacity key's bin
index from `dn_bin_conf`, so a conf that is missing from the cache, or that
fails `model.ValidateClusterConf`, fails the write and leaves it to the
next round (RW12). It re-validates rather than trusting RW9's gate because
it is not COVERED by one: that gate checked the conf the round was built
from, while this write is the health monitor's, issued against a conf
re-read from the cache after the gate ran — one the watch goroutine may
have replaced in between. It is not the only worker STM write that takes a
`ClusterConf` — the dn role's `SetDnFormatted` (RW13), the sp role's
`GrowSlice` and `WithdrawGrow` (AR6), leg repair's `CreateRepair`,
`FinishRepair`, `CancelRepair` and `CancelAndCreateRepair` (AR8), a
migration's `FinishMigration` and `CancelMigration`, and the sp drain's
`DrainSpRepairs`, `DrainSpMigrations` and `DrainSpSlice` take one too (MD6,
HL6) — but each of those checks the
cluster's conf at the top of its own STM, and the sp role's sit behind
AR1's cluster-conf gate besides. Guessing a ladder here would
leave the real capacity key undeleted, and the bin scan of
`architecture.md`, Finding DN candidates, would go on offering it as an
allocation candidate for a DN HL1 has just flagged unhealthy — a DN whose
`err_epoch` is set implies no key at all (MD4), so nothing is written in
its place. The **CN** write needs no conf at all: CN capacity keys carry no
bin index (`architecture.md`, Finding CN candidates).

HL2. **SP objects (sp role).** Written through `SetCntlrErrEpoch`,
`SetLegErrEpoch` and `SetSideErrEpoch`; for a repair's new leg and its
side, whose record is the repair's until the finish, through
`SetRepairLegErrEpoch` and `SetRepairSideErrEpoch`, the repair named by its
name and proved by its `rep_id`; and for a migration's new leg and its
side, whose record is the migration's until the finish, through
`SetMigrationLegErrEpoch` and `SetMigrationSideErrEpoch`, the migration
named by its name and proved by its `migr_id` (MD6; `architecture.md`,
Repair). Each monitor writes to the record that owns its object as the
plan that started it named it (RW14): a side child whose side moved to
another record is restarted with a fresh monitor, and the coordinator
drops a leg monitor whose leg's record changed, so the leg's next row
starts a fresh one. The rules are the same for every kind of record:

* `Cntlr.err_epoch` is set to now (if zero) when its `CheckCntlr` stream
  cannot be opened, breaks or misses a round — a round whose observation
  HL7 finds too old, a starting round past the start hold or after a
  data-plane restart (HL8), and a round answered unknown object once such
  answers have lasted RW5's bound (the start hold, never less than
  `ObsMaxAgeIntervals` intervals), included — or any `RES_STATUS_ERROR`
  row of its `CntlrInfo` **other than** `leg_id_to_leg` reads so — of
  `ss_id_to_subsystem`, `ns_id_to_namespace`, `ns_id_to_gate`,
  `grp_id_to_mirror`, `slice_id_to_concat`, `slice_id_to_store`,
  `xfer_id_to_subsystem`, `xfer_id_to_namespace`, `xfer_id_to_gate`,
  `clone_id_to_source`, and each volume's `slice_id_to_lvol` and
  `stripe_info` — or a round of a primary answers from a revision older
  than the driven one, whose `SyncupCntlr` its agent refused (HL9); it is
  cleared when its next round is clean (HL1). A primary whose node's data
  plane restarted under its term reports its rows `ERROR` with
  `RES_REASON_DATA_PLANE_RESTARTED`, and one whose lease of its term is
  lost its mirror rows `ERROR` with `RES_REASON_LEASE_LOST`, until a request
  of a higher term comes: they are the cntlr's own rows, so the primary
  fails over, or takes a new term when the pool has no other candidate
  (AR5). The write keeps the
  SP's discovery records to the listing rule of `architecture.md`, [D18],
  in the same transaction (MD6): an enabled standby leaves them when its
  epoch is set and returns when it is cleared, while an enabled primary
  stays. A clean reply of a cntlr its child drives as a standby, at a
  revision below the one the child drives, neither sets nor clears: the
  agent of an old primary that resumes may still hold the primary shape at
  the old revision, and clearing its epoch would list it again before it
  has applied its demotion. The `Syncup*` of the driven revision, which RW4
  step 5 or RW6 sends next, brings the verdict. **Settle**:
  `Cntlr.settling` is cleared when the record is settling and a clean
  round is a reply of the cntlr as the **primary** at the revision its
  child drives — the child's plan says `primary` (the cn agent reads no
  `disabled` flag: a disabled primary serves until a planned handover or a
  takeover demotes it, AR5), and the reply's `revision` equals the plan's,
  and the reply shows the stack built (`primaryShapeBuilt`): its
  `term_served` is the request's term, and no row of the maps this row is
  judged by, the mirror rows aside, reads `PROVISIONING` or `PENDING` with
  any reason but `RES_REASON_SOURCE_FAULT`, or `MISSING` with neither
  `RES_REASON_SP_LEVEL` nor `RES_REASON_SOURCE_FAULT` as its reason — a row
  with `RES_REASON_SOURCE_FAULT` reads built whatever its status; the
  settle reads the reason, never the details; with the `err_epoch` clear in
  one write, or in a write of its own when `err_epoch` is already zero.
* `Leg.err_epoch` is set to now (if zero) when the **primary** cntlr's
  report of the leg reads it failed: its `leg_id_to_leg` row, the leg's
  controller to its side's leg subsystem, `RES_STATUS_ERROR`; or, while
  the group's mirror runs (`grp_id_to_mirror_info`, state
  `MIRROR_STATE_RUNNING`), the leg's slot `MIRROR_SLOT_STATE_OUT`, `FAILING`
  or `REMOVED`, a member of the group's `leg_list` the running mirror
  holds in no slot, or the new leg of a STARTED repair the running mirror
  holds in no slot: such a leg has held a slot, so a slot gone is the
  mirror dropping it, as when its disk node dies during the copy, and the
  epoch lets `leg_unhealthy` bound the repair's wait while the leg's side
  stays healthy (AR8, The drive step). A member in no slot includes the
  leg a WHOLE migration moved, which the replace took out of the mirror:
  its epoch makes it a repair candidate after `leg_unhealthy`, whose repair
  finishes the migration first (AR8, A group with a migration), and the
  status read says why it is set. It is cleared when the running
  mirror holds the leg in a `MIRROR_SLOT_STATE_HEALTHY` slot, and nothing
  else moves it: a slot that fills, a mirror that does not run or is not
  reported, and any other repair's or a migration's new leg in no slot yet
  neither set nor clear it, and a leg row that reads `PROVISIONING` or
  `PENDING` — a leg the request does not confirm yet, a leg the lineage
  rule holds (`RES_REASON_LINEAGE_HELD`) — sets nothing by itself: its
  slot judges it while the mirror runs. So a leg the mirror adds back keeps
  the epoch of its failure through its catch-up or compare, and AR8 holds
  its create while the slot fills (AR8, The create). A
  just-promoted primary reports its legs in no running mirror while its
  mirrors start: clearing on that would wipe a dead leg's `err_epoch` at
  every promotion and restart AR8's `leg_unhealthy` clock. The rows count
  only from a reply at the revision of the plan the cntlr's child drives,
  the test the settle makes: a promoted cntlr's reply at the revision
  before still describes a standby. A standby holds no leg and reports no
  leg row, and a disabled primary's rows count as any primary's. So while
  the primary's agent stays behind that revision, as while it refuses the
  plan's `SyncupCntlr` (RW5), no leg row of it counts: a leg that dies
  meanwhile gets no epoch, so leg repair (AR8) waits until the primary
  applies the revision or, when it refuses it with an invalid conf or a
  failed save, HL9 fails it over.
* `Side.err_epoch` is set to now (if zero) when its `CheckSide` stream
  cannot be opened, breaks or misses a round — a round whose observation
  HL7 finds too old, a starting round past the start hold or after a
  data-plane restart (HL8), and a round answered unknown object once such
  answers have lasted RW5's bound, included — or its `side_info` row (the
  side's lvol) or its `export_info` row (its leg subsystem, with the
  namespace, the listener and the admitted host) reads `RES_STATUS_ERROR`;
  it is cleared when its next round is clean. The pool's fence the reply
  carries (`SideInfo.fence`) adds no verdict of its own: a fence the disk
  node refuses — a term lower than the one it holds, or its term with
  another host — is an error of the side's export, which the fence's host
  is admitted to; and a fence not confirmed yet is the node's wait for the
  old host's controllers to go, a step under way that RW24's round bounds,
  after which the primary attaches no unconfirmed leg and the leg's own row
  judges it. A sides-first hold whose fan-out loads the epoch set does not
  wait for the side (RW14).

The typed fields a `CntlrInfo` carries beside its rows — the mirrors'
readings, the stores' fields, the gates' and the clones' states, the
verdicts on repairs (`rep_id_to_repair_info`), the held legs,
`term_served`, `released`, a standby's `stack_left` and unreached legs, and
the groups' forced-start terms (`grp_id_to_forced_term`) — are no rows: they
set and clear none of the three, save the mirror slots the leg row reads
above; the marking of a dead stream's info drops the readings, the terms,
the held legs and the unreached legs, so one the node did not give again
decides nothing;
and the pass and the coordinator read them as fields (RW22, AR5, AR6,
AR8, AR11, AR13, AR16).

`PROVISIONING`, `PENDING`, `MISSING` and a rejection code never set any of
the three, but a side's or a cntlr's rounds answered unknown object past
their bound, which are missed rounds (RW5) — HL9 judges the rounds after a
primary's refusal, not the refusing reply. `PENDING` is a row's "not yet"
(`architecture.md`, Live-state reporting): a fence whose old controllers
are not gone yet, a host removal whose controllers are not gone yet, a
mirror start that waits for its legs, a lease wait, a held leg, a snapshot
take that waits for its barrier; the agent hands a poll that outlives its
call to a background waiter and reports the result in a later round. The
worker reads it as "not yet", never as a failure, so the row counts
toward no failover, and whether a round sends the `Syncup*` again follows
the reply's code and revision and a cntlr child's send due alone (RW4). A
round that answers from an observation no round asked for sets and clears none
of the three, whatever its rows (HL7). `ReplyCodeLeftover` is not a
rejection: its rows are evaluated exactly as a code-zero reply's — here,
and in the RW18 and RW19 reports the same replies carry — for HL1's
reason. The **primary** of the `Leg.err_epoch` row is the cntlr that the
plan the coordinator last decided makes primary: the held plan while a
hold keeps one for the cntlr (RW14, RW22), else the one its child was
handed — for a demoted cntlr the standby plan, handed at once (RW22). A
demoted primary's agent may hold the primary shape until it applies its
demotion, possibly over legs the sides have already fenced, so its rows
describe that fence, not the legs: the rows it built as the primary and
that are read after the hand-over are dropped — they neither set nor clear
a `Leg.err_epoch`.

**Row classes.** The `ERROR` rows a cntlr is judged by — every map of rows
but `leg_id_to_leg` — are of two classes, which read the rows' reasons,
never their details: a control-plane decision does not parse a sentence
meant for people. A **shared-state** row is of three kinds. It belongs to
the stack of a td whose volume lvol, in some slice, reads `ERROR` with the
reason `RES_REASON_VOLUME_LOST` while the td's record says it is created
(the slice's store does not list a created volume's lvol: its data is gone
from that slice), or with `RES_REASON_VOLUME_NOT_ADOPTED`, created or not
(the lvol's name holds something that is not an empty plain lvol, which
the agent does not adopt), or with `RES_REASON_VOLUME_DEGRADED` (the lvol
lists degraded, an esnap clone that opened without its source or another
lvol listed degraded, while no clone of the request that the agent does
not hold detached names the volume, `cnagent.md` CN14). Or it is a clone's source
row that reads `ERROR` with `RES_REASON_CLONE_REFUSED`: the primary starts
no copy into a destination that holds data, or from a source whose size is
not the volume's (`cnagent.md` CN14, CN18), which every primary reads
alike from the same stores and the same source. Or it is the store row of
a slice that reads
`ERROR` with `RES_REASON_STORE_LOAD_FAILED` — a store that is not valid:
the base of a slice the record says is created holds no valid store, or a
store of another name, and the agent never creates a store over it —, a
volume lvol row of that slice, or a row of the stack of a td whose lvol row
in that slice does not read `OK`. A load refused for another cause, or one
that did not answer, is a store row `ERROR` with no reason, which the
agent's verdict names: the cntlr's own error, which a re-sent request tries
again and AR5 may move the role for (`cnagent.md` CN13). A td's stack is
its own rows — its lvol rows and its stripe — and every row of an object that
exists for it alone: the gate and the namespace of each of its namespaces,
the three rows of a transfer out of one of them, the source row of a clone
onto it. The stores live on the SP's legs, so whichever cntlr holds the
primary role reads the same rows, and no failover or replacement brings
the volume or the store back: an operator does (`architecture.md`, Known
limits). Every other `ERROR` row is the cntlr's **own**, the rows of a
data-plane restart among them. Both classes set `Cntlr.err_epoch` as the
rules above say — the row stays visible and the epoch set — and the class
steers AR5 and AR7 alone: a report whose `ERROR` rows are all shared-state
is no failover trigger, nor a replacement one for a primary with no
failover candidate. A cause every node meets that no reason names gives
rows of the cntlr's own, and only AR5's and AR7's second refusals bound
what those cost: AR5's keeps the role from moving back and forth over
them, and AR7's, once a primary with no failover candidate has been
replaced over them, keeps its replacement, which reads the same rows, from
being replaced in turn (Known limits).

**The settle.** `Cntlr.settling` is set by the op that makes the cntlr the
primary or gives the primary a new term (`Failover`, `HandOver`,
`RepromotePrimary`, `ForceStartGroup`, a primary `ReplaceCntlr`, MD6; the
gateway's `CreateStoragePool` for the SP's first primary, and its
`UpdateCntlrEnabled` when it re-enables a cntlr that is still primary) and
cleared by `SetCntlrErrEpoch` with a zero epoch and the settle argument on
the settle condition above, or by a `Failover` or `HandOver` that demotes
the cntlr before it settles (MD6) — the flag describes a primary, and a
standby's would steer nothing. The revision gate is load-bearing: when the
promotion's `SyncupCntlr` never reached the agent (a transport failure
before the agent stored the request), the next Check round's reply carries
the previous revision and describes the **standby** shape — clean, and
meaningless for the promotion (RW4 step 5 re-syncs it). One the agent
applied but whose reply was lost leaves the agent at the driven revision,
and a Check reply that answers from an observation made at that revision
(`dnagent.md` SH28) reports the primary shape. Rounds and syncups run on
the child's one goroutine (RW1), and a revision carries one set of roles: a
role change is agent-visible desired state, which bumps `SpRev`
(`architecture.md`, Revision keys and the sync fan-out), and RW14 builds no
plan from a state newer than the revision it labels the plan with (an etcd
restore, which can hand a revision number out twice, aside). So an accepted
reply at the driven revision from a cntlr that is primary is a report of
the primary shape, a disabled primary's included. Nor does a reply whose
stack is not built yet settle (`primaryShapeBuilt`): a term not yet served
— the cntlr reports `term_served` for the request's term only once its
lease wait is over or skipped and its listener is optimized for its
attached namespaces — or a `PROVISIONING` or `PENDING` row with no
source-fault reason, or a `MISSING` one with neither the level's reason nor
the source-fault reason, in a map the settle reads, is clean and no proof
of the build that follows, and
settling on it would leave that build to `primary_unhealthy`. Two kinds of
row are left out of that test, each for one reason. Mirror rows: a grow's
new group reads `PENDING` there while its sides are made, beside a
serving store, and a group a start could not run leaves the store over it
short of what it needs, which the store's row shows. Rows that wait on
nothing in progress: a row the `sp_level` suppresses reads `MISSING` with
the level's reason and holds nothing, so a primary does not wait for a
layer its level suppresses; and every row the cn agent writes because a
clone's source is not ready carries the source-fault reason, whatever its
status (`cnagent.md` CN18): the clone's source row (`MISSING`), the
clone's lvol rows (`PENDING`), its volume's stripe row (`MISSING`), the
gate rows of the namespaces and of the transfers over that volume
(`PENDING`), and the lvol, stripe and gate rows (`PENDING`) of a snapshot
volume whose take waits for that clone's detach. What they lack waits on
that source, which is not a build in progress, so a primary whose stack is
otherwise built settles, and is judged by `primary_unhealthy`, however
long the wait lasts; the reason names nothing in a verdict and sets no
epoch. A row that waits for anything else carries no such reason and
holds the settle. A primary of an SP still in its first build therefore stays
settling, judged by the longer threshold, until the build reports its
stack built and clean; one that has not served its term for
`cntlr_unhealthy` since its `primary_epoch` is judged unhealthy (HL10). That settle is final — `UpdateStoragePoolLevel`
re-arms nothing — so the build that follows a lowered level is judged by
`primary_unhealthy`, as any settled primary's is. The child keeps a memo of
the flag, seeded from the record in every plan it takes (RW14's plan copies
it), so the settle is normally written once and logged as `cntlr settled`
(Log records): a plan loaded after the settle write clears the memo; one
loaded before it costs one redundant write that changes nothing and one
extra `cntlr settled` record; a failed write keeps the memo and is retried
on the next reply (RW12). The flag steers AR5 alone — and `Failover`,
which re-validates AR5 in its STM, and HL10's verdict, which reads the
child's memo — and is re-read from etcd on every pass:
health bookkeeping of the same kind as `err_epoch`, not a memo of a failed
step.

HL3. **Transitions only.** A record is written when the observed health
changes (healthy to unhealthy sets the epoch once — while the record stays
set, the threshold clock of Automatic reactions never restarts, save that a
reaction pass that reads an epoch later than its own clock writes its
clock over it (AR4); unhealthy to healthy clears it). The op re-reads the record inside its STM, so two
owners observing the same transition write once. Health never bumps a
revision (`architecture.md`, Revision keys and the sync fan-out). What a
health verdict is compared with is a cache of the record, not only a memory
of the monitor's own writes, and these loads re-seed it: the sp
coordinator's reaction pass, every `cntlr_interval` (AR1), hands each side
and cntlr child its record's `err_epoch`, a cntlr child its record's
`primary_epoch` in the same offer (HL10), which the child folds in before
it judges its next reply or missed round, and re-seeds the leg monitors it
keeps itself — the legs and sides of the SP's slices, and the new legs of
its repairs and of its migrations with their sides, alike; the dn and cn
roles re-seed from the `DnConf` or
`CnConf` every syncup reads (RW13), and since a node whose revision stays put and
whose agent answers code zero never syncs, a dn or cn monitor also
re-reads the record itself before a verdict once `nodeRecordMaxAge` has
passed without its reading or writing it — one read per `nodeRecordMaxAge`
for a node that neither syncs nor changes health, a DN's taking its `DnRev`
with it (RW13), and one at each verdict while that read fails. A monitor
that has written nothing yet — a child just started, a new owner after a
handoff — starts empty and writes its first verdict whatever the record
holds. So a record that says unhealthy
while the health verdict is clean is a transition and clears, and one that
says healthy while the health verdict is not sets a new epoch: an `err_epoch`
another observer wrote or cleared — the other owner of an overlap (VW7), a
partitioned observer (Known limits) — is corrected at the owner's first
verdict after its next load, a reply that neither sets nor clears being no
verdict (HL1, HL2): within a pass and a round for a side, a leg or a cntlr,
and within a `nodeRecordMaxAge` and a round for a DN or a CN. No threshold
reaction fires on such an epoch before the owner's own verdict reads the
object unhealthy (AR10), and its clock then runs from the stamp the record
already holds (AR4). While two owners disagree,
each puts the record back to its own view after each of its loads, so the
threshold clock of an object one of them sees unhealthy restarts after each
of the other's clears, and a threshold longer than a pass and a round —
every default but `primary_unhealthy` (AR4) — is not reached meanwhile. A
load that may predate a side's or cntlr's own latest write is not folded
in: the pass reads the child's count of its own writes before it loads,
and the child drops an offer whose count has moved since. Folded in, such
an offer would hand back the state the write replaced, so a next verdict
reversing the write would write nothing and one repeating it would write
again. The next pass offers again. HL2's settle is the one write that can
be issued with no health transition behind it — a standby that was clean,
is promoted and reports clean at once has no edge to write on; when a
transition is due, the settle rides in that same write (HL2) — and it too
is written once per memo, the op re-reading the record so that a second
owner's settle writes nothing.

An unhealthy verdict is not written while one of the worker's loops waits
for an answer and the worker has heard no agent since its incarnation
started (AR3's record of agent reach): the monitor writes nothing and its
memo of the record keeps what it held, so the verdict is written at the
first one after an agent answers; a clean verdict is written as ever. The
coordinator's memo of its own verdicts (AR10) is told the verdict all the
same, and AR3 holds every reaction meanwhile.
Reason: such missed rounds are of the worker's own path, as when it starts
or rejoins cut off from the agents (VW8 (e)), and a health epoch on every
object it drives would take every standby out of the cdc's answer and every
node out of the allocator's offers until another owner clears them.

HL4. A `Syncup*` reply's `*Info` is processed exactly like a `Check*`
reply's (the secondary signal, `architecture.md`, Check streams), but for
a cntlr's run of unhealthy health verdicts, to which only rounds add
(AR10), and for its observation, which the loop sees but which never adds
to a run (RW23) and is never judged by its age (HL7). A `Syncup*`
gRPC failure is not by itself a health failure — an unreachable agent
breaks the stream too, and a syncup to an agent that stopped answering,
its machine gone or its process frozen (SIGSTOP, a paused VM), ends within the keepalive's bound
(RW7); that closes the object's stream
too, so the next round opens a new one, which fails within about the
connect bound and gives the health result.

HL5. `show_info` false streams carry an `*Info` only when something
changed. A side's and a cntlr's reply is judged by its own report: the
info it carried, or, for a round's reply that leaves it out as unchanged,
the info its stream last carried, which the agent says it still holds;
never by the latest known info, which may hold this worker's own
`Syncup*` rows that a later read replaced at the agent — one another
worker's round started, as for a few seconds at a change of owner (VW7),
or one of the agent's own. The health verdict, a side's readiness for
RW18's flip and its pool's fence for RW24's round and relay, the leg rows a
primary's reply reports (HL2), the completed volumes (RW19), the settle
(HL2), the handover's fields (RW22), HL10's verdict and AR5's marks of a
standby's left stack and of its unreached legs all read it; a `Syncup*`
reply with no report, a refused one or an
unknown object's, leaves AR5's mark of a left stack as it is, while a
round's reply always counts as a report, of the info its stream last
carried, and AR5's unknown-object mark follows the answer of every reply
the cntlr's child judges (RW5), a `Syncup*` reply's included: a round's
starting answer, a round too old and one no round asked for leave it as it
is. The coordinator's snapshot of a cntlr's info (AR1) and the dn role's
formatted flag and count compare (RW13) still read the latest known info.
A round's reply with neither info nor error is a clean round when the
observation it answers from is not too old and is one a round asked for
(HL7), and its own report holds no `ERROR` row (HL1); with no report at all
it is clean. A dn's and a cn's node records are still judged by the latest
known info, a `Syncup*`'s included (Known limits).

HL6. **No cross-role health writes.** The sp role's health bookkeeping —
this section's `err_epoch` writers — never touches `DnConf` or `CnConf`
(it writes `Cntlr`, `Leg` and `Side` — a `Leg` and its `Side` inside their
`Slice`, `Repair` or `Migration` — and the `CdcEntry` keys a cntlr write
rewrites (HL2), nothing else), and the dn/cn roles never touch SP records.
(The sp role's *reactions* do rewrite `DnConf` and `CnConf` through the
model ops — `GrowSlice` charges the DNs of its new legs and every cntlr's
CN, and `WithdrawGrow` credits them back (AR6); leg repair's
`CreateRepair` charges the DN of its new leg, its `CancelRepair` gives that
side back and its `FinishRepair` the bad leg's (AR8); a migration's
`FinishMigration` gives the old leg's side back and its `CancelMigration`
the new leg's; `ReplaceCntlr` rewrites two `CnConf`s — and so does the sp
drain, whose D1 credits every cntlr CN and whose repair, migration and D2
batches credit every DN they touch (`model/drain.go`) — but that is allocation
bookkeeping, not health; and the dn role's formatted flag (RW13) is no
health write either.) An unreachable DN is therefore marked on `DnConf` by
its dn-role owner and on the `Side` records of its sides by each sp-role
owner, independently.

HL7. **The observation's age.** An agent answers a round from its latest
observation of the object (`dnagent.md` SH28). The worker takes its age as
the agent's answer time less the observation's time, both from the reply's
stamp and both by the node's clock, so no clock difference between the
worker's host and the node enters a verdict. It counts the age from no
earlier than the first round after a pause in its rounds of the object,
and from that round alone for a reply that carries no observation time,
and keeps the agent's answer time on that round until the next pause
(RW2). A pause is the loop's start, an idle or a refused conf (RW9), a
move to another endpoint (RW13), an agent's start (HL8), from the
starting answer that begins it through the starting answers and missed
rounds that follow, within the start hold or past it, or an agent's
restart that a round's reply shows by another agent start than the loop's
rounds last carried, answering or not that it is starting (RW23); its
first round is the first that the agent answers in time
without refusing the object as unknown or answering that it is starting. A gap
between two rounds of a running loop is no pause: a round that waited out
a long `Syncup*` behind a converge that holds the object's reads off finds
the observation as old as it is. A round whose observation ended before
the agent answered that first round, or that has none, answers from an
observation no round asked for. Until the observation is too old, such
a round gives no health verdict, settles nothing (HL2), makes no count
compare (RW13), counts in no run and reports nothing to the sp
coordinator: no flip, no leg row (RW18, RW19, HL2), no fence and no
revision for RW14's or RW22's hold or RW24's round. Its `*Info`, when it
carries one, still becomes the latest
known info (HL5), and it still brings the re-sync of RW4 step 5, whose
`Syncup*` reply is processed as any other (HL4). The first round that
answers from an observation that ended after that answer — normally the
next round, which answers from the read the first round started — is
judged as any other (Known limits). A round answered with
`ReplyCodeUnknownObject` is not judged by its age: the agent holds no
state of the object and so no observation of it, and the re-sync of RW4
step 5 that this reply brings is what makes the object known. Nor is a
round answered with `ReplyCodeStarting`, which carries no observation and
which HL8 judges by the agent's start time. A round
whose observation's age, so counted, exceeds `ObsMaxAgeIntervals` of the
object's intervals, or whose reply carries no answer time to count it by —
an observation too old — is a missed round in every way (RW4 step 4): the
worker logs `check round failed` with the cause, drops the stream, and
gives the "unreachable" verdict of HL1 and HL2 — the rows read
`RES_STATUS_UNKNOWN`, the health epoch is set until the next clean round,
and a side is marked unanswered for RW24's round — which adds to a cntlr's
run on every such round (AR10); it issues no `Syncup*` on that reply. A
round whose observation's age, so counted, exceeds one interval, or whose
reply carries no answer time, is logged as `late observation` (Log
records), too old or not, save the first round after a `Syncup*` reply
when it answers from that reply's observation and that observation is not
too old. After
the re-send a round issues (RW4 step 5), and after an immediate syncup
that abandons a round (RW6), the loop waits a whole interval from the
reply (RW4 step 6), and as a rule no read of the object ends meanwhile:
only a round starts one (`dnagent.md` SH29), and the syncup cancelled the
read the round before it had started, if one still ran (`dnagent.md`
SH30). So that round is late by the loop's own wait. A syncup cancels no
read when a gate refuses it as it arrives, and whenever it arrives while
the agent's latest save stands failed (`dnagent.md` SH30). Such a syncup
of an object the agent holds waits for the read the round before it had
started, so that read normally ends before the syncup's reply, and ends
in the loop's wait when the syncup took the locks before it. When the
agent refuses such a syncup, at a gate or for a failed save, the reply
carries no observation (`dnagent.md` SH28), so the leave above, which is
only for a round that answers from the reply's own observation, does not
cover the next round: that round answers from the read, and when the
read ended before the reply, its age exceeds the loop's own wait and it
is logged as `late observation`. After an immediate syncup sent
between rounds, the round timer, armed after the round before (RW8),
keeps running, so the next round comes less than an interval after the
reply and is seldom late at all. A converge in flight that the
stamp reports is not unhealthy by itself, and a `Syncup*` reply's
observation is never judged by its age. Reason: a converge, a store
load's among them, can hold an object's reads off for seconds at the
largest pools, which a bound of several intervals lets pass where a round's
one-interval wait would not; a node whose reads hang is found later than
that wait alone would find it, by about the bound less one of the object's
intervals; and a hang can sit in a read as well as in a converge. The age
counts from the first round after a pause because only a round starts a
read (`dnagent.md` SH29): while no round asks — the worker restarts, fences
itself (VW8), takes over the shard or idles — or no read may run — the
agent starts (`dnagent.md` SH33) — every observation ages with
no fault of the agent's, and judged from its own time the first round
after the pause would set the health epoch of every object. An
observation that ended before that first round tells of the object as it
was while no round asked, so no verdict rests on what it reports.
The stream drops because the agent leaves an unchanged info out on a kept
stream, which the unknown marking would then read as clean.

HL8. **An agent that starts.** A round whose agent answers
`ReplyCodeStarting` (`dnagent.md` SH33) is judged by how long the agent has
been starting, by the node's clock. A starting answer that carries a start
time begins a **start** of the agent, and the starting answers and missed
rounds that follow extend it, whatever start each later answer carries,
until the first round the agent answers otherwise ends it. The starts from
the first one since the loop began, since a move, an idle or a refused conf
of the loop, or since the last round the loop **judged** — one whose reply
reaches its health judgement, answering in time from an observation that is
not too old and ended no earlier than the first round after the pause
(HL7), or refusing the object as unknown — up to the next round it judges
make one **start series**, measured from its first start. So an agent that
dies in its startup pass and starts again, its rounds missed while it is
down, stays in one series, and so does one that ends each pass and dies
before a round is judged. A starting round is measured by its answer time
less the series' first start. Below the cluster's **start hold**
(`ClusterConf.start_hold_conf`, `model.ResolveStartHoldSeconds`; a stored
conf without it reads `DefaultStartHoldSeconds`), the round gives no
verdict on the object, sends no `Syncup*`, which the agent would refuse,
and keeps its stream, and a cntlr or a side is **held**: a cntlr's run of
unhealthy rounds ends (AR10), AR5's threshold trigger fails no held cntlr
over and AR7 replaces none, and a held side counts on no side clock of AR6
or AR8. Past the hold — at or past it, with a hold of zero, which
turns the hold off, with no start time or no answer time to measure by, or
with an answer before the series' first start, as when the node's clock
stepped back — the round is a missed round, as one with no reply is (`check
round failed`, its error naming the hold), and a series that runs goes on.
The first round the agent answers otherwise ends the start, within the hold
or past it, and with it the pause (HL7): the startup reconcile held every
read off, so the observations the agent answers from are the reconcile's,
and the first round after the pause gives no verdict; the read it starts
brings the next round's, which closes the series when the loop judges it. A
hold ends at the round after the one that ends the start, whatever verdict
that round gives, unless the agent answers it starting again, so it
outlasts the start by one round; it ends sooner at any verdict on its
object, a round's, a missed round's or a `Syncup*` reply's, and at a move
to another endpoint (RW13), an idle or a refused conf (RW9) of its loop,
which also forget the series. AR10's memo keeps a hold across a restart of
the child that drives the object, until the new child's first verdict on it
or the end of a start the new child sees. A starting reply keeps the health
epoch that the missed rounds before the agent's gRPC listener opened may
have set: a restart does not clear a fault, and the first clean round does.
The loop of a DN or a CN logs the starting answer that begins a series,
each round that ends a start, and a round whose reply carries another agent
start time than the loop's rounds last carried, starting or not, as the
agent's restart; a move forgets the start time last carried. An sp child
logs none of them, so a controller node's restart makes one record of each,
not one per cntlr (Log records). Reason: a restart of a controller node's
agent converges every cntlr before it can read any, at many pools for
longer than the primary threshold, and failing every primary over for it
moves hosts to another controller node for no fault of the data path; the
hold bounds that, by the node's clock, across a worker restart or a
handoff, since every round's reply carries the agent's start time
(`dnagent.md` SH33). A series is measured from its first start, and stays
open past the end of a start until a round is judged, so that an agent that
never comes to serve — its startup pass runs on, or dies and starts again,
or ends each time and the agent dies before a round is judged — is judged
past the hold as one that does not answer; a series lives in its loop, so
each new loop during such a run — a worker restart, a handoff, a restarted
child — and each idle or refused conf (RW9) can hold it up to one more
start hold (Known limits).

No start hold covers an agent whose node's data plane restarted: a
starting reply whose stamp carries `ObsStamp.data_plane_restarted` — the
node's `dnv_tgt` of the agent's role started since the agent's local store
last saved its instance (`architecture.md`, Live-state reporting) — is a
missed round within the hold as past it, for every object, a DN, a CN, a
side or a cntlr (`check round failed`, its error naming the data-plane
restart, or the hold past it), so its health epoch is set and a cntlr's
run of unhealthy rounds grows. Reason: a data-plane restart takes the
node's whole data plane down, so the hold that keeps a restarted agent's
serving stack in place has nothing to keep while the hosts' IO waits: a
primary on such a controller node fails over at the usual time, or, when
its pool has no
other candidate, takes a new term on the same cntlr (AR5), since an agent
never serves an old term again; a disk node needs no start hold and no new
term: once its exports and fences stand, the primaries attach its legs
again when its listener answers their agents' dial (`cnagent.md` CN10), by
the worker's re-sent request of the same revision (RW12).

HL9. **A primary that refuses its syncups.** When the agent refuses a
`SyncupCntlr` with `ReplyCodeInvalidConf` or `ReplyCodeSaveFailed` — the
agent knows the cntlr and will not apply the request — the cntlr child
marks the revision that `SyncupCntlr` carried, the one it sent, and AR10's
memo marks the cntlr refusing. The mark ends at a `Syncup*` reply that
accepts, and at a round that answers, accepted, at the revision the child
drives or a later one: the agent holds what it once refused though no
accepting reply came back, as after a syncup cut by its deadline, a lost
reply or a stopped child. A missed round ends it too: a cntlr that does not
answer is unhealthy on its own account, and whether it still refuses is
learnt again from the `Syncup*` its next answered round re-sends. While the
mark names the revision the child drives and the plan makes the cntlr the
primary, each round that the agent answers, accepted, from an observation
of an older revision is unhealthy (`res_name` `SyncupCntlr refused`), so
its `err_epoch` is set and AR5 fails it over at the primary threshold, the
settling primary's rule included, as for any unhealthy primary. While any
mark stands, the cntlr is no failover candidate: AR5's election passes
over it, and so do the failover's and the replacement's own writes, to
which the pass hands it (AR5, AR7). The stale revision, stale term,
unknown and starting refusals, and every code this worker does not know,
change nothing here: a stale revision or term says this worker is behind
the agent, an unknown object or a starting answer says the agent is behind
or not ready, and an unknown code carries no verdict this worker may act
on; RW4, RW5 and HL8 handle them. Reason: a primary that never applies its
syncups never applies a change of the pool either — a repair's new leg it
never adds, a volume it never creates, a confirmation it never attaches —
while it answers its rounds clean from what it last applied; and a cntlr
whose agent refuses its own syncups would refuse the promotion's too, so a
failover onto it would leave the pool's changes waiting on the new
primary, and a refusal every cntlr shares, such as a conf every agent
finds invalid, would move the role from one refuser to the next every
threshold.

HL10. **A primary that does not serve its term** (`termNotServed`).
`Cntlr.primary_epoch` holds, in Unix seconds, when the cntlr was last asked
to start serving as the primary: written with the transaction's clock by
the pool's create for its first primary, a failover's and a planned
handover's promotion, a new term of the same primary, a forced start, a
replacement created as the primary (MD6), the re-enable of a primary that
sets it settling, and a level's return from `SP_LEVEL_NO_STORE` or above to
a level below it, which writes the primary's record in its own
transaction; a cntlr that leaves the role keeps none, and zero means no
bound. The request leaves it out. A reply qualifies when it is accepted,
carries a report, and answers the revision of a plan that makes the cntlr
the primary; the cntlr is settling (HL2's memo); the record carries a
`primary_epoch`, the request a term and a level below `SP_LEVEL_NO_STORE`;
the report's `term_served` is not the term; and the `primary_epoch` is at
least `cntlr_unhealthy` old by the child's clock. A qualifying `Syncup*`
reply, or a round that answers from an observation new to the loop (RW23),
adds one to the child's run; an accepted reply at the plan's revision that
does not qualify ends it; any other reply leaves it. Two in a row judge the
cntlr unhealthy whatever its rows say: with no `ERROR` row and no refusal
of HL9, the verdict's `res_name` is `term not served` and the epoch written
is the `primary_epoch`, not the time of the observation. A report that
carries the term served clears the verdict and, with no `ERROR` row, the
epoch. No verdict comes while the agent answers that it is starting (HL8,
a starting reply being no accepted one), at a level of `SP_LEVEL_NO_STORE`
or above, for a primary that is not settling, or for a record whose
`primary_epoch` is zero; a reply not accepted or not at the plan's
revision adds none and leaves a standing one as it is. The bound is
counted from the record, so a worker restart or a shard handoff keeps it;
the run of two is the child's and starts again with it. It reads the clock
of the gateway or the worker whose transaction wrote the `primary_epoch`
against the child's, and
nothing lowers a `primary_epoch` later than the child's clock as AR4
lowers a health epoch, so the bound assumes the clocks agree (Known
limits). The run is the bound of one `primary_epoch`: a
plan that carries another starts it again, and while the record the
latest reaction pass offered the child (HL3) holds another `primary_epoch`
than the plan, no reply qualifies and no verdict dated at the plan's is
written. A forced start, a new term of the same primary, a re-enable or a
level's return writes a new one while the child still drives the old plan,
behind the new term's fence round (RW24) or the sides' barrier (RW14), or
before the agent answers the new plan's `Syncup*`; the forced start and the
new term clear the `err_epoch`, and the re-enable and the level's return
clear an `err_epoch` equal to the `primary_epoch` they replace, the verdict
of that one's term not served, which stands with the role while nothing
moves it (a disabled primary, a primary with no candidate): a verdict dated
at the old plan's epoch would let AR5 move the role, or AR7 replace the
cntlr, at the next pass, before the agent acts on the new term. An
`err_epoch` of another time is a verdict the child keeps or clears by its
own replies. `SetCntlrErrEpoch` sets no epoch older than
the record's `primary_epoch` for the same reason (MD6), which covers a
transaction that lands after the pass's load. Three reasons shape the
rule. The epoch's value:
AR5 holds a settling primary for `cntlr_unhealthy` counted from its
`err_epoch`, so an epoch of the observation would move the role at twice
the threshold, where the documents promise once; a primary with no
candidate meets AR7 at the same bound, and the readers of `err_epoch` take
an old one as they take any. The run: the verdict stands for AR5's run of
counted rounds (AR10), as a primary that waits on a failing attach is
re-sent its request every round and none of its rounds counts. The memo's
row: the same-error rule compares `ERROR` rows and presumes nothing from a
report with none, which a primary that waits is, so the verdict is one row
of the rows it compares (AR5), labelled `term_served`, and a fault every
cntlr shares stays within that rule's bound instead of moving the role
every `cntlr_unhealthy`. A pool whose `cntlr_unhealthy` is set below the
time a start needs — the lease wait of an unclean start, a long store load
— can lose a primary that is only slow (Known limits).

## Bitmap pushes — `worker/bmpush.go`

The worker side of `architecture.md`, Bitmap push protocol, restated as
rules of the sp coordinator's cntlr children: the has-data bitmaps of the
pool's clones reach the data plane only through the unary
`PushCloneBitmap` RPC, never through a `Syncup*`.

BM1. **Sources.** For the cntlr that is **primary**: the `CloneBitmap`
chunks of every clone of the SP that is not deleting (CLD5), each
addressed by the pair `(src_slice_idx, bm_idx)` (MD2): the source slice
the chunk describes and the chunk's place in that slice's bitmap. Chunk
addresses come from the snapshot's keys-only scan (`CloneBmIdx`, MD3);
chunk **values** are read one at a time (`Get`) when pushed, at the key the
address names.

BM2. **Diff.** After every accepted `SyncupCntlr` reply on the primary:
per `bm_info_list` entry (its `res_id` the `clone_id`), the missing set is
`CloneBmIdx` of the clone minus the entry's `chunk_id_list`. Both are
compared by the WHOLE pair, so one `bm_idx` acknowledged on one source
slice says nothing about the same `bm_idx` on another. A clone absent from
the list, and every pair a listed `chunk_id_list` omits, has everything
missing; a pair the agent lists is held back unless BM5 says otherwise.

BM3. **One in flight per clone, ascending address,** each a
`PushCloneBitmapRequest` that addresses one chunk of the clone's bitmap
and carries its bytes, under `DefaultWorkerPushTimeout`; the next part is
sent only after a code-zero reply. The order is ascending
`(src_slice_idx, bm_idx)` **lexicographic**, so that two source slices
sharing a `bm_idx` are two ordered chunks and not one; a chunk is
self-positioned by its pair, so the order is deterministic and nothing
more. Different clones push independently and MAY run concurrently toward
one agent (`architecture.md`, Bitmap push protocol); within one clone the
child sequences them: a plan made for a clone while one of its plans runs
waits until that one ends, and replaces any plan already waiting, so the
pushes of one clone never overlap and the plan that waits is always the
newest (`bmPusher.submit`).

**The request carries no revision**, and no agent gates one on a revision.
A chunk is position-addressed data keyed by a `clone_id` that is never
reused (`architecture.md`, Globals: id allocation + shard buckets),
applying it advances no stored revision, and an agent that does not hold
the clone refuses the push BY NAME (`ReplyCodeUnknownObject`, BM6) rather
than by comparing revisions. A push planned from a report the desired
state has since superseded is therefore either still correct or refused by
name; gating it on a revision would only ever discard work that was about
to be redone anyway.

BM4. **Targets.** Clone chunks go only to the CN hosting the **primary**
cntlr, which runs the clones' hydrators; a standby's `bm_info_list` is
ignored. After a failover the new primary's syncup reply reports an empty
or partial set and the pushes follow it there.

BM5. **Grown chunks (`architecture.md`, [D8]).** The child memoizes, per
`clone_id`, `src_slice_idx` and `bm_idx`, the etcd mod revision of the
chunk it last pushed (`CloneBmIdx` carries it, MD3); a chunk whose mod
revision advanced is re-pushed even though the agent acknowledges its
address. `AppendCloneBitmap` grows a chunk in place, at the pair that
already addresses it, so the memo must key on the whole pair: judged by
`bm_idx` alone it would compare one source slice's growth against another
slice's revision and drop a chunk the agent never received. The memo is
in-memory, kept by the child's pusher (RW2), and lost whenever the child is
restarted on the same worker — an endpoint change or a request changed at
one revision (RW14) — as on a handoff: a chunk the agent has acknowledged
can then grow in etcd and stay shorter at the agent, which
`architecture.md`, [D8], accepts.

BM6. **Failure.** A push that fails — a gRPC error or timeout, a chunk
whose value can no longer be read from etcd, or a non-zero
`agent_reply.code` (`ReplyCodeUnknownObject`: the introducing `Syncup*`
has not been applied yet, or the address is out of range for the clone;
`ReplyCodeStarting`: the agent's startup reconcile still runs,
`dnagent.md` SH33; or the agent could not save the chunk) — is logged as
`bitmap push failed` (Log records) and **ends that plan**: the remaining
parts are not sent, nothing is re-armed and no flag is raised anywhere.
The next accepted `SyncupCntlr` reply for the cntlr re-plans the diff
(BM2) from the agent's OWN acknowledged set. Reason: a plan rebuilt from a
remembered failure would be a plan built from the worker's memory instead
of from the agent's state, and the parts after a failed one meet the same
agent, which the next reply describes.

There is no push-specific timer and no push-driven re-sync. When the
refusal was the agent's own, its `Check*` reply says so too — the same
rejection code, or a stored revision behind the desired one — and RW4 step
5 issues the `Syncup*` whose accepted reply re-plans within the round. A
starting refusal is the exception: no round sends a `Syncup*` while the
agent answers that it is starting (HL8), and the first round after the
start answers from the startup reconcile's observation; unless that
observation's code or revision calls for a re-sync, the chunk then waits
as one that failed on the wire does. When the push failed on the wire, or
the agent could not save the chunk, while the agent is at the desired
revision, no re-sync is due and the chunk waits for the next accepted
`Syncup*` from any cause — a revision bump, a leftover, a re-send of the
cntlr's derived fields (RW16); a handoff sends none, since a new child
starts with a round, which sends a syncup only on a code, a revision or a
send due (RW4) — and so do the parts of a plan that a worker's failure cut
short. The agent names what it holds in every accepted reply (BM2), so
the next accepted `Syncup*` re-plans every chunk it lacks; what a chunk
the agent lacks means for the clone's copy meanwhile is
`architecture.md`, Bitmap push protocol's.

## Automatic reactions — `worker/reaction.go`

The automation of `architecture.md`, Automatic reactions, as the sp
coordinator's **pass**: one evaluation of the automatic reactions for one
SP. Everything here is the worker's job; agents only report. There are
four reactions — failover, auto-grow, cntlr replacement, leg repair — and
none starts a migration: a migration is a repair of a healthy leg by the
same replace (`architecture.md`, Migrations), and one that could move a
readable but sick side, as in a pool of one-leg mirrors, is left to the
operator's `CreateMigration` (Known limits),
so `side_unhealthy` and `leg_unhealthy` are instead the two triggers of one
leg-repair procedure (AR8), the one automatic answer — the shorter wait
when the DN itself looks dead, the longer one when only the primary's leg
is bad. Failover covers a primary's takeover, its planned handover and its
new term after it lost its term to a data-plane restart or a lost lease
(AR5). Beside the reactions the pass
runs the steps of the procedures Repair and Migration of `architecture.md`
that are the worker's: the stage moves of repairs and migrations (AR11) and
the clear of a forced-start mark and of the lineage confirmations (AR13),
which are no reactions; nor are its marks of what the primary's report
proves, a group's mirror and a slice's store created and the slots' leg
UUIDs (AR15), its scrub schedule (AR16), its records of a repair that waits
(AR17) and of the legs the lineage rule holds (AR18), its timing of a grow
and its record of a store whose metadata pages run low (AR6), its record
of a clone's start (CLD15), its latch of a clone the primary reports
detached from its source (CLD13), nor its end of a planned handover whose
old primary does not answer (RW22).

### Pass, priority, suppression

AR1. **Cadence and inputs.** The coordinator runs one pass per SP every
`cntlr_interval` (its own ticker), the first one a random part of one
interval after the coordinator starts, so that the pools a worker takes
over together are not loaded in step. A pass starts with a fresh load of
the SP, MD3's load without the node records (`LoadSpWithoutNodes`):
`SpConf`, every `Cntlr` and every `Slice` of the SP — the records the
reactions read, and the ones this worker itself writes the `err_epoch`s
into — and the sub-objects `SpConf` lists (AR5's and AR7's
row classes attribute rows through its tds, subsystems, transfers and
clones, AR6 sums its tds' sizes, and AR8, AR11 and AR17 read its repairs
and migrations), plus the in-memory latest `CntlrInfo` of the **primary**
cntlr (the stores' typed fields AR6 and AR15 read, the mirrors' readings
AR8, AR13, AR15 and AR16 read, the verdicts on repairs AR11 and AR17 read,
the held legs AR8 and AR18 read, the term served AR5's planned handover
reads, the rows AR5 and AR7 judge, and the clones' typed states CLD13 and
CLD15 read)
with the revision of the observation it reports (`architecture.md`,
Live-state reporting), `now` (unix seconds), the records kept from an
earlier pass that a pass decides by — the coordinator's records of the last
failover it applied (AR5's second refusal) and of the last replacement of a
primary it applied (AR7's second refusal), its uncounted stretches (AR10)
and the start of a planned handover's wait (AR5) — and a copy of AR10's memo
of the coordinator's own verdicts. An idle pass reads no node record; a
step that is about to allocate or needs a node's record reads them, once a
pass, at the revision of the pass's load (`LoadNodesAt`): AR5's test of the
candidates' nodes once a failover's thresholds and candidate tests have
passed with more than one candidate, AR6's CN budget check, its withdrawal
once a side qualifies, and AR7's and AR8's locations. AR7 also reads, after
the load and at the current revision, the CNs of the other pools that share
an NQN with the SP (`model.SharedNqnCnAddrs`), which every pool record and
the sharing pools' cntlr records give, and its op reads the pools that hold
a clone of one of the SP's transfers (AR7). A failed read is that step's
failed reaction, which ends the pass (AR2). The snapshot re-seeds the SP's
health memos first, ahead of every gate below (HL3); it seeds nothing into
AR10's memo, because a stored epoch is no verdict of this coordinator's.
The primary is the one the snapshot names, and its info is taken only once
its child has been handed the primary plan. While a hold keeps a promotion
from the child (RW22's demotion hold, RW24's fence round, then RW14's
sides-first hold), the child's info is still a standby's report, which
holds no leg and no mirror, so the pass has none: AR6 grows and times
nothing, AR8 creates no repair and asks for no abort on a bad leg that
reads healthy again, AR11 moves no stage, AR13 clears nothing, AR15 sets no
mark, AR16 ends no done scrub, AR17 and AR18 log nothing, CLD15 records
no clone's start and CLD13 latches no clone, as when the primary has not
reported yet. From the hand-over
until the reply to the promotion, the info is still that standby report
(Known limits, Reaction inputs are one pass old), which holds no mirror reading, so
AR8's gate holds the create (`mirror_absent`) until the reply reports the
group's mirror running; and once the failover has committed, the old
primary's last report, whose mirrors may still read running, is never the
one read.

**Both** stored confs are validated before the reactions are evaluated —
the cluster's with `model.ValidateClusterConf`, the SP's `bdev_conf` with
`model.ValidateBdevConf` (`architecture.md`, Common validation). Both,
because this pass takes its own fresh snapshot of the SP rather than
reusing the fan-out's: AR6 reads `low_water_mark_pct` and `max_data_groups`
straight off it, while the DN scans of AR6 and AR8 walk the bin ladder and
every allocating reaction takes its oversampling batch from `alloc_conf`.
Between the two sits the gate on the SP's records: a record a list of the
`SpConf` names whose key is missing refuses the pass as it refuses RW14's
fan-out (MD3). The pass must not commit a reaction the fan-out cannot
deliver, and the fan-out builds no request for an SP it refuses: a
failover, say, would take the old primary out of the discovery records at
its commit, while the new one's promotion waits on the refused fan-out. A
failure of any gate refuses the pass with one `invalid stored conf` record
(Log records, once per distinct error) and no reaction runs: no candidate
scan, no reaction `model` op, no `reaction applied` and no `reaction
skipped`. Neither drain sits behind every gate: the clone drain's steps
(CLD7) run first of all, ahead of the cluster-conf lookup and of every
validation, and a latched SP's drain step (SPD6) runs behind the
cluster-conf gate — its repair, migration and D2 batches maintain DN
capacity keys off the ladder — but ahead of the SP's own two: the drain
judges the records it needs itself (SPD12), and a refusal of the SP's
geometry still lets that SP drain. The ticker keeps running — the pass cadence falls back to
`DefaultHealthCheckInterval` on an unusable conf and logs nothing of its
own, because a coordinator that stopped ticking would stop retrying the
fan-out and the pass forever, and those two are where the refusal is
already recorded. A cluster missing from the cache stops the pass the same
way, silently — after the clone drain's steps, which read no cluster conf
(CLD7), and before an sp drain step, which reads it behind the pass's gate:
its children log `cluster conf missing` for the idle period (RW9).

The steps of a live SP's pass run in this order: the re-seed of the health
memos (HL3), the clone drain's steps of the clones due (CLD7, CLD14), the
three gates, AR11's stage
moves of repairs and then of migrations, AR18's record of the legs the
lineage rule holds, AR17's record of repairs that wait, AR6's timing of a
grow and its record of a store whose metadata pages run low, AR15's marks,
the created flags and then the leg UUIDs, AR13's forced-start clear and
lineage clear, CLD15's record of a clone's start and CLD13's latch of a
detached clone at every `sp_level`,
AR3's suppression, AR4's write of the clocks, RW22's end of a handover
whose old primary does not answer, AR16's scrub schedule, and the
reactions in AR2's priority. A latched SP runs its drain step behind
the cluster-conf gate and none of the steps that follow the gates (SPD6);
it holds no clone to latch, its `clone_name_list` being empty.

AR2. **One action per SP per pass** — "action" meaning a *reaction*
throughout this rule — evaluated in this priority; the first applicable one
runs and the pass ends:
1. primary failover, its planned handover and its re-promotion (AR5)
2. auto-grow (AR6)
3. cntlr replacement (AR7)
4. leg repair (AR8)

Every action is a `model` op that re-validates its preconditions inside its
STM (MD6, MD7); success logs `reaction applied` and the resulting `SpRev`
bump re-fans the SP (RW14), so the next pass sees the new state. Failover's
actions are a takeover, a planned handover and a new term of the primary
itself (AR5); auto-grow's are a grow and the withdrawal of a stuck grow
(AR6); and leg repair's are the finish, the cancel and the try-to-abort of
a worker's repair, the create of one, the finish and the cancel of a
migration of a group a bad leg is in, and the delete of an aborted
migration (AR8); the cancel joined to the next create (AR8's drive step) is
one action in one transaction, which logs `reaction applied` twice, for
the cancel and for the create. The invariant is **at most one applied
action per SP per pass**; the clone drain's steps, AR11's stage moves,
AR13's clears, AR15's marks, AR16's schedule, AR17's and AR18's records,
AR6's timing and its record of metadata pages, CLD15's record of a
clone's start, CLD13's latch of a detached clone, AR4's write of the
clocks and RW22's end of a
handover whose old primary does not answer are not actions in this sense
and commit alongside one — a pass
over a live SP can bump `SpRev` once per deleting clone whose final STM it
commits (CLD9, CLD12), a batch bumping nothing (CLD8), once per stage
move, once for each of AR15's writes, once per forced-start clear, once for
the lineage clear, once per clone whose start it records, once per clone
it latches, once per handover it ends,
once for the schedule's write, and once more for its reaction, twice for
the cancel joined to the next create (MD6). A `reaction skipped` that
means "not applicable here, keep looking" does not end the pass. The pass continues
past: AR5's no-failover-candidate (AR7's sole-primary variant is defined as
"AR5 found none" and would otherwise be unreachable); AR5's `shared_state`
and `same_error`, the first of which can hold for as long as the error
does — an operator's intervention, for a lost volume or a store that does
not load — and the second for `cntlr_unhealthy`, save after a failover that
hold's bound released, whose hold has no end (AR5) — and its
`candidate_refuses`, for as long as the standbys' refusals do (HL9), a
no-candidate case as well; AR6's `grow_pending`, `data_covered`,
`grp_list_full`, `no_data_group` and the CN budget's `cn free_ext_cnt too
low` when the pass's own check finds them, ahead of any scan and any
transaction, and its scan that finds fewer DNs with room than the group has
legs (each can hold indefinitely — a grow the primary has not built, the
pool's `max_data_groups`, a full cluster — and must not disable AR7 and AR8
for the duration); AR7's `shared_state`, `same_error` and
`candidate_refuses`, which can hold as long as AR5's, AR7's `same_error`
with no bound, and move the scan to the next cntlr, and its scan that finds
no CN, which moves the pass on to AR8; AR8's refusal of a drive step by its
op, which holds that repair's group and moves the walk to the next repair,
and its cancel's wait on `mirror_stale` (`repair_cancel`), which does the
same; AR8's refusal of the end of a group's migration by its op, which
holds that group alone and moves the scan on; and AR8's
`grp_operator_in_charge`, whether the pass's own check or the create's op
finds it, `grp_forced_start`, `lineage_held`, `migration_moves_leg`,
`migration_aborting`, the waits of a WHOLE migration's finish
(`migration_report_stale`, `migration_mirror_not_running`,
`migration_not_whole_now`), its gate on the group's mirror (`mirror_error`,
`mirror_missing`, `mirror_unknown`, `mirror_provisioning`,
`mirror_pending`, `mirror_absent`, `mirror_not_running` and
`mirror_stale`), `leg_filling`, `no_healthy_leg`, `grp_has_repair` and a
create's scan that finds no DN, which move the scan to the next candidate
leg — a group whose `operator_in_charge` flag is set waits until the
operator clears it;
a group with a forced-start mark waits until the mark goes in one of the
ways AR8 names; a leg the lineage rule holds waits for a person's
confirmation of its wipe; a group whose migration moves the bad leg itself
waits for that migration, one whose migration is aborting for the abort,
and one whose WHOLE migration the primary's report does not prove whole
for a report that does; a group whose mirror does not run, or runs in a report older than
the snapshot, waits until the primary's report of the snapshot's revision
reads it running; a leg the mirror fills waits for its fill to end; a
group whose other legs of its `leg_list` are unhealthy
or not healthy in its mirror waits until one of them reads healthy again;
a group with a repair waits until its finish or its cancel, an operator's
repair until the operator acts; and a group whose create finds no DN with
room waits for one, a later group of the pass still scanned unless an
empty scan of the same pass already shows its scan empty: the later scan
would ask for no less room and black-list every disk node the empty scan
black-listed. An empty scan ends nothing because a full cluster can last as
long as any of the holds above, and the reactions after it must go on
meanwhile; a refusal from inside a transaction ends the pass, the
refusals this rule lets hold one group or one leg, or lets the cancel run
alone, excepted, because it means the store has overtaken the pass's
snapshot. Everything else ends the pass: AR5's wait for the primary's
served term (`term_not_served`, a planned handover under way); AR8's
`no_redundancy`, a property of the whole pool; every `ErrPrecondition`
but a drive step's — the joined cancel and create's among them, save that
a refusal of its create other than a changed candidate lets the cancel run
alone in the same pass (AR8) —, the create's `grp_operator_in_charge` and
the end of a group's migration's; every allocator scan that fails; every
failed read of the node records (AR1); and every transient op failure —
`GrowSlice`'s refusal from inside its transaction among them, though it
carries the `grow_pending`, `grp_list_full` or `cn free_ext_cnt too low` of
the pass's own check (its record names the op, Log records): that check
found the grow possible on the pass's snapshot, so the store changed after
the snapshot was read — the slice gained a group, by another owner's grow
(VW7) or an operator's `GrowSlice`, or a CN of the SP lost budget to a
charge for any pool on it — and the pass applies nothing more from a
snapshot the store has overtaken; the next pass reads afresh, and its own
check then finds the grow pending, the list full or the CN short and goes
on. Two owners overlapping on one SP (VW7) cannot apply an action twice —
the second STM fails its precondition, except a try-to-abort's: a second
create of a worker's repair finds the group's repair and is refused with
`grp_has_repair`, or with `repair exists`, which the op checks first, when
both owners built the same name in the same second (AR8); a second finish
or cancel finds the repair or the migration gone or past its stage; and a
second try-to-abort finds the flag set, which `SetRepairAbort` answers as
done with no write, so it changes nothing (MD6).

AR3. **Suppression.** No reaction runs for an SP with `sp_level` at or
above `SP_LEVEL_NO_STORE` (the disaster-recovery levels of
`architecture.md`, SpLevel, the levels where reactions stop), and neither
do AR4's write of the clocks, RW22's end of a handover whose old primary
does not answer, which decides by those clocks and this coordinator's
missed rounds, and AR16's scrub schedule, which needs the mirrors running;
RW22's moves of a handover's phase from its cntlrs' reports run at every
level, outside the pass; AR11's stage moves run at every level, since a
move only follows the primary's report and an operator may need to finish
a repair there, and so do AR13's clears, AR15's marks, AR17's and AR18's
records, AR6's timing and its record of metadata pages, CLD15's record of
a clone's start and CLD13's latch, since each only follows the primary's
report too, and the operator
force-starts a group at the levels where reactions stop. Leg repair's
drive step is a reaction, so the operator drives the worker's repairs
there with the gateway's calls (AR8). An SP with `deleting` true is not
suppressed here: it runs at most one DRAIN step per pass and no reaction
at all, at ANY `sp_level`, because a doomed SP must drain whatever level
an operator left it at — "at most", because the AR1 gates that sit ahead
of the branch still apply: a pass whose load (AR1) failed, or whose
cluster conf is missing or unusable, runs no step at all (the SP's own
records and `bdev_conf` gates sit *behind* it, deliberately — SPD6). A
**disabled** cntlr is never a candidate, replaced or repaired — but a
disabled *primary* is itself the AR5 failover trigger (`architecture.md`,
Cntlrs): a planned handover while it is healthy, a takeover otherwise.
Disabling is the operator's hands-off signal: `model.ReplaceCntlr` runs
without `DeleteCntlr`'s not-primary and disabled preconditions
(`architecture.md`, Automatic reactions), which means it does not demand
that the cntlr it deletes be disabled; it refuses a disabled one, so it
never replaces disabled cntlrs.

No reaction runs, either, while the worker reaches no agent: while one of
its loops waits for an answer, its rounds, in any role, have gone
unanswered by every agent for `AgentsUnreachedIntervals` of the cluster's
`cntlr_interval`, or it has heard no agent since its incarnation started
(the worker's record of agent reach, as VW8 (e) words it). The bound is
not stretched by long intervals, as the fence's is: a hold costs only
time. An answer that ends a silence of the worker's rounds two of the
answering loop's intervals long or longer starts a recovery, and the hold
stands for the bound and `agentReconnectWait` after it, the longest gRPC's
reconnect backoff waits (`GrpcReconnectMaxDelay`, `grpc.md`, Wiring, and
gRPC's jitter of a fifth around it): each agent's connection comes back on
its own backoff, and until it does, the cntlrs on it read unhealthy by the
cut's missed rounds while the first to come back read healthy, so a
failover would move a role that serves. No healthy worker is silent for
two rounds, since its loops answer each one. The pass logs `reaction
suppressed` with the reason `agents_unreached` once per change of reason;
a deleting SP's drain step runs as above, and RW22's end of a handover
whose old primary does not answer waits with the reactions. Reason: the
verdicts of a worker cut off from the agents are its own missed rounds,
and a stored health epoch can be an earlier owner's, so a failover or a
cntlr replacement would move roles that serve; with a live peer VW8 (e)
also gives its pools up.

AR4. **Thresholds.** `now` minus `err_epoch` at least the threshold, which
is the SP's `event_threshold` field of that kind, a zero meaning its
default (`DefaultPrimaryUnhealthy`, `DefaultCntlrUnhealthy`,
`DefaultSideUnhealthy`, `DefaultLegUnhealthy`; `architecture.md`, Common
validation). That `leg_unhealthy` exceeds `side_unhealthy`, and that
`primary_unhealthy` covers at least two of its cluster's `cntlr_interval`,
are gateway validation rules (`architecture.md`, Common validation); the
worker is correct either way. The second alone does not keep one missed
round from failing a primary over, so AR5's threshold trigger also needs
AR10's run; what that run does not cover is in Known limits.

An epoch later than `now` reaches no threshold. A pass that reads such an
epoch in its pool, where reactions run (past AR3's gate), writes its own
clock over every one before its reactions (MD6's `LowerFutureErrEpochs`),
read as the write starts, so an epoch its own monitor wrote since the pass
began is not set back, and logs it at Warn. The epochs are a cntlr's, the
legs' and sides' of the slices' groups, and the new legs' and their sides'
of the repairs and the migrations; a node record's epoch is left, since
every reader reads it as set or not. Reason: an epoch is the clock of the
machine whose transaction set it, the worker's, or for HL10's verdict and
for the floor MD6 puts under a cntlr's epoch that of the gateway or the
worker that wrote the `primary_epoch` (Known limits), and one a machine with
a faster clock wrote, or one
written before this worker's clock stepped back, would hold every threshold
that counts from it until this clock caught up, so a pool could stay on a
primary that does not serve for as long as the clocks differ. Counted from
the reader's clock, the threshold waits its own length at most from the
first pass that reads the epoch. A worker with a faster clock that reads an
epoch a slower one wrote counts from the earlier time instead, by up to the
difference; time sync on every machine keeps it small (`operations.md`,
Prepare a node).

AR10. **Own verdict.** A threshold reaction — AR5's takeover on its
threshold and its re-promotion, AR6's withdrawal of a stuck grow, AR7's
replacement, AR8's create on either of its clocks, AR8's try-to-abort on a
clock and RW22's end of a handover whose old primary does not answer —
fires only for an object whose latest health verdict by this coordinator
is unhealthy; the clock still runs from the stored `err_epoch` (AR4), and
AR5's `disabled` trigger needs no verdict. AR8's case 1 needs the leg's
verdict, and its case 2 the leg's and that of the side whose clock fires;
AR8's try-to-abort on a new leg's clock needs the verdict on that leg or
on the side whose clock fires, and on another leg its triggers' verdicts.
A side's clock — AR6's, AR8's case 2's and the new leg's — also needs the
side not held by HL8, which a round that finds its disk node's agent
starting within the start hold begins. AR5's threshold trigger needs more
than the latest verdict: the primary's last two verdicts from check rounds
— a round with no reply in time, whose observation is too old (HL7) or
whose agent answers that it is starting past the start hold, or after its
node's data plane restarted, which HL8 never holds, or a reply with an
`ERROR` row, or one HL9 reads unhealthy, that answers from an observation
new to the loop of the cntlr's child (RW23) and that a round asked for
(HL7) — must both be unhealthy, with no clean answer, of a round or of a
`Syncup*`, and no round whose agent answers that it is starting within the
start hold and that HL8 holds, since the earlier of them (HL8); a
`Syncup*` reply with an `ERROR` row neither starts that run nor adds to
it, and neither does a round that answers from an observation already seen
and not too old (RW23), nor one that answers from an observation no round
asked for and not too old, which gives no verdict at all (HL7). The
trigger has a second way: this coordinator's reaction pass has read the
primary's latest verdict unhealthy, with an accepted `Syncup*` reply with
an `ERROR` row and no counted round of it and no clean verdict of either
kind between, for `cntlr_unhealthy` — its **uncounted stretch**, which the
pass begins at the first pass that reads it so, by the coordinator's
clock, and keeps in memory, the memo counting every counted round and
every clean verdict so that one between two passes ends it; the next such
reply after the break begins a new one. Only such a reply begins it: a
missed round is a counted round, and a refused reply gives no verdict
(HL1), so a missed round followed by refusals is a run of one. A stretch
also needs `failoverRun` passes after its first, so that a pool whose
`cntlr_unhealthy` is short still takes as many looks as the run; a start
of the agent (HL8) ends it, as the verdicts before it are the old
process's. The trigger has a third way, HL10's verdict of a term not
served, which needs two qualifying reports past its bound and so stands
for the run itself: a primary whose attach of a leg keeps failing is sent
its request every round, so none of its rounds counts, and the stretch
would add a second `cntlr_unhealthy` to the bound HL10 promises. No other
verdict reads this way. A primary whose converge keeps failing one part of its stack is
such a primary: each round answers from the observation of the converge
the previous round's re-sent `Syncup*` ran, which its loop has seen
(RW23), so no round counts, while the `Syncup*` replies keep its latest
verdict unhealthy. A starting round within the hold also holds the cntlr
from AR5's threshold trigger and from AR7 until HL8's hold ends. A round
counts by its own report: the info its reply carried or, when the reply
leaves it out as unchanged, the info its stream last carried, never a
`Syncup*`'s info that the latest known state holds since (HL5). The
coordinator keeps a memo of the verdicts its own monitors reach on its
cntlrs, legs and sides (HL2), the new legs of its repairs and migrations
and their sides included, which the memo keeps while the pass's snapshot
lists them: an unhealthy verdict puts the object in, a clean one takes it
out, and a reply that neither sets nor clears changes nothing; for a cntlr
it also counts the run of unhealthy verdicts from rounds, which a clean
answer or a starting round within the hold ends and which outlives the
cntlr's child (RW23 says what a restarted child adds to it), and it marks
the cntlrs and the sides HL8 holds, the cntlrs whose agent refuses a
`SyncupCntlr` (HL9), the cntlrs whose latest answer was unknown object
(RW5, AR5), and the standbys whose latest report, of a round or of a
`Syncup*`, says that their sweep left a stack (`CntlrInfo.stack_left`,
AR5), which each report of the cntlr's child sets or clears and a report
while the plan is a primary's clears; the enabled standbys whose last two
reports at their plan's revision both list every leg of the same group
unreached (`CntlrInfo.unreached_leg_id_list`, AR5), which a report clears
when the legs it and the one before it both list cover no group, and the
count of those legs, a child's first report leaving the mark and the count
as they were unless it lists no group at all, which clears the mark, both
dropped by any report while the plan is a primary's or a disabled cntlr's;
the primaries HL10 judges for a term not served; and the cntlrs whose
latest round got no answer, a starting answer past the start hold or after
a data plane restart among them (HL8), which every reply the cntlr's child
judges, of a round or of a `Syncup*`, and a starting answer within the
hold clear (RW22). A
standby's report for that mark and that count is a round's answer from an
observation new to the loop of the cntlr's child (RW23), a read of the
agent's, which dials each address again rather than reuse a result the
cntlr's last pass got (`cnagent.md` CN60); a `Syncup*` reply, whose converge
reuses the agent's last dial result, a round that answers from an
observation already seen, which repeats one, a reply that is not accepted
and one that answers another revision change neither, so that a dial that
met a listener's restart is not counted twice through them, and two
reports that each miss another group mark nothing. A verdict counts
whether or not its monitor writes, so one that finds the record set
already — re-seeded from another observer's epoch, say (HL3) — counts
though it is no transition. The memo lives with the coordinator from its
start to its stop, which is the coordinator's tenure of the SP: a restart
or a handoff begins with an empty one, and the snapshot seeds nothing into
it (AR1). AR8's try-to-abort on a bad leg that reads healthy again reads
its epoch as stored, needing none, and so does AR8's healthy-leg test,
neither of which is a threshold. A reaction this rule holds back logs
nothing, as one whose threshold has not run out logs nothing, and no
`model` op can re-check the rule, since no STM sees the memo. The reasons:
an epoch an earlier owner left, or another observer wrote (VW7, HL3),
fires nothing before this coordinator has judged the object itself, and
one rule for every threshold reaction is simpler than an exception for
one. The run is the failover's alone because its threshold is the one
counted in check rounds: epochs are whole seconds and the next verdict can
come late, so one missed round could otherwise reach it. A `Syncup*` reply
is left out of the run because the converge of a grow or of a promotion
that waits for a leg or for its lease reports its rows `PENDING` or
`ERROR` though the next primary would wait the same. The second way
measures from this coordinator's own reads and not from the stored
`err_epoch`, which can be an earlier owner's: a fresh coordinator's one
missed round on an old epoch fires nothing, and its stretch begins at its
own first pass that reads the verdict, so a worker restart or a handoff
starts the wait again. It also counts `Syncup*` replies, which the run
leaves out: a converge of a grow, or of a promotion, that keeps failing
longer than `cntlr_unhealthy` moves the role, as a primary that cannot
build for that long should. The cost: after a restart or a handoff a
reaction waits for this coordinator's first verdict on its object. A
missed round gives one at once; otherwise it comes from a `Syncup*` reply
that the first answered round brings, or from the first round that answers
from an observation made after that round, normally the second (HL7). A
failover on its threshold waits for the second counted round (RW23), and a
repair of a leg whose primary's rounds give it no verdict waits for that
primary's next converge (Known limits).

### Failover

AR5. When the primary cntlr is `disabled`, or has `err_epoch` set, `now`
minus it at least `primary_unhealthy` — `cntlr_unhealthy`, when that is the
longer, while it is **settling** (HL2) — and this coordinator's own
verdicts on it unhealthy for two of its counted rounds in a row, or for its
uncounted stretch of `cntlr_unhealthy`, or its own latest verdict on it
HL10's of a term not served (AR10), and HL8 does not hold it:
the candidates are the cntlrs with `primary` false, `disabled` false and
`err_epoch` zero whose agent does not refuse its own `SyncupCntlr` (HL9),
whose latest answer, of a round or of a `Syncup*`, is not unknown object
(RW5: its node does not know it, so a promotion could build nothing), and
whose latest report does not say that its sweep left a stack of the cntlr
(`CntlrInfo.stack_left`), since a promotion would serve nothing until the
removal goes through, and which moves no health epoch. Of those, a standby
the memo marks for reaching no leg of some group (AR10: two reports in a
row, each a round's answer from an observation new to the loop, that both
list every leg of the same group in `CntlrInfo.unreached_leg_id_list`, the
legs whose listener its agent's dial did not reach, `cnagent.md` CN60) is
passed over while a candidate without the mark stands; where every
candidate is marked, as when a disk node of a pool with one leg a group is
down, none is passed over for it. The tests run in this order: the refusal,
unknown object, the left stack, the mark. Then, of the cntlrs those tests
leave, those on a controller node whose record carries no health epoch,
whatever row set it (HL1), where at least one such candidate stands; each
candidate on a node with one is then passed over and logged `standby passed
over for its node's health epoch` at Warn with the candidate when that set
changes (`electByNodes`; the pass reads the node records for it only when it
is about to fail over with more than one candidate, AR1, and a cntlr whose
node record is missing counts as on a well node; a lone candidate is taken,
and where every candidate is on such a node the count below elects among all
of them). Last, of the candidates left, the one whose last two reports list
the fewest unreached legs (the legs both of them list, AR10), the smallest
`cntlr_id` between equals, is elected, and each that lists more is passed
over, logged `standby passed over for unreached legs` at Warn with the
counts and the candidate when that set changes, and `no standby passed over
for unreached legs` at Info when it empties; every pass logs that set, while
the primary still serves, and the node test logs it again when it changes
it. A pass whose count gives again the set an earlier node test replaced
logs it as it ends, unless it comes to the node test too, so the set is
held back only while that test goes on replacing it; an applied failover or
handover forgets the set logged, so the next election logs its own. A
standby marked for reaching no leg is logged `standby reaches no leg`
at Warn, with the groups, when its set of such groups changes, and `standby
reaches its legs again` at Info when it empties. No health rule reads what
a standby reaches: the dial is the agent's, of the listeners of the legs its
request carries, and a standby attaches no leg before its promotion
(`architecture.md`, Standby cntlr), which attaches only the legs whose sides
confirmed the new term's fence (RW24). The mirror refuses a start while the
newest superblock among the legs given calls a missing leg healthy, so a
standby that reaches fewer legs than another may start nothing. None means
`reaction skipped` (`no candidate`, naming the standbys passed over) and the
pass continues (AR2), save the re-promotion below; else, unless one of the
three refusals below holds it, the first two only an enabled primary,
`model.FailoverPassingOver` of the old primary and the candidate, handed the
standbys passed over for their refusal, their unknown object, their mark,
their stack, their node's health epoch or their count of unreached legs, so
the election it re-validates inside its STM passes over them as well (MD6)
— or, for a disabled primary that is healthy, the planned handover below.
`model.HandOver`, `model.RepromotePrimary` and `model.ReplaceCntlrPassingOver`
are handed the same list. The first
refusal is judged ahead of the candidate, and where there is none it logs
in place of `no candidate`; the third is judged where HL9 leaves no
candidate, at least one cntlr being eligible but for its refusal, in place
of `no candidate` too; and the second only where there is a candidate.
This is the failover trigger of `architecture.md`, Failover; the
data-plane choreography is the agents'. The `disabled` trigger waits out no
threshold, needs no verdict and is not held by HL8: disabling is explicit
operator intent. The cn agent reads no `disabled` flag, so a disabled
primary serves until the handover's release or a takeover demotes it
(`architecture.md`, Cntlrs). The candidate-skip bookkeeping is unchanged by
that trigger, so it is deliberately **not** edge-triggered: a `disabled`
primary with no eligible candidate re-emits `reaction skipped` / `no
candidate` once per pass, for as long as it takes an operator to enable a
standby or add a cntlr.

**The planned handover.** A disabled primary that is healthy — no
`err_epoch`, no unhealthy verdict of this coordinator's, no start HL8
holds — hands its role to the candidate rather than having it taken
(`architecture.md`, Failover, Planned handover), so that it keeps its
hosts' IO queued on its own path while the role moves. The pass first
waits until the primary's latest report carries its term served
(`CntlrInfo.term_served` equal to its `primary_revision`): a term served
stops its mirrors in order at the release, while a term not served only
deletes them, so a takeover of an unserved term loses no orderly stop.
While it waits, each pass logs `reaction skipped` (kind `handover`,
`term_not_served`, with the term) and ends (AR2), for
`FenceRoundIntervals` `cntlr_interval`s from the first pass that waited;
past that bound the pass takes the primary over as any failover, with no
release in HOLD or FLIP, and a takeover that then fails or is refused is
tried again at the next pass with no second wait: the wait begins anew
only once the role has moved, the primary has been enabled again, or for
another primary. Once the term is
served, `model.HandOver` (MD6) commits the failover's transaction with the
old primary's `release_phase` set to `RELEASE_PHASE_HOLD_SENT`, so its
request carries `release: HOLD`; it is handed the standbys passed over, as
the takeover's op is, and logs `reaction applied` (kind `handover`, with
the old term); the op refuses an old primary whose record carries an
`err_epoch` by then, which the next pass takes over, and one an operator
enabled again by then, which keeps the role; a refusal is logged `reaction
skipped` with the op (AR2), ends the pass with no takeover, and leaves no
wait behind. RW22 runs the rest:
the demotion hold that ends on the old primary's release, the release
phases, the `release: FLIP` once the new primary serves, and the end of a
handover whose old primary stops answering (RW22, RW24). The disable is
the one way the role leaves a healthy primary: the gateway has no other
move of the role, a controller node's `disabled` flag is a scheduling flag
that moves no cntlr (`architecture.md`, Controller nodes), and AR7
replaces only a cntlr unhealthy for `cntlr_unhealthy`, so its replacement
of a primary is a takeover. A replacement of a healthy primary is the
operator's, by hand: a new cntlr, the disable, whose handover moves the
role, and `DeleteCntlr` once the old cntlr's phase is NONE again, which
keeps its record, the phase with it, for the whole handover
(`architecture.md`, Planned handover). Reason: `architecture.md`, [D25].

**The re-promotion.** An enabled primary past its threshold with no
candidate, no standby refusing and the first refusal not holding it,
whose latest report, of an observation at or past its term
(its `primary_revision`), says the cntlr lost that term, is given a new
term on the same cntlr instead of the no-candidate skip. The report says so
with a row of any map with `RES_REASON_DATA_PLANE_RESTARTED`, its node's
data plane having restarted under the term, or with
`RES_REASON_LEASE_LOST`, the lease of the term lost and the term deposed on
its node — save a mirror row whose typed reading
(`CntlrInfo.grp_id_to_mirror_info`) runs at another term, a mirror of an
older term whose teardown is not done. `model.RepromotePrimary` (MD6) keeps
the cntlr the primary and writes a new `primary_revision`, which every
cntlr's request then carries as the pool's term, and RW24's fence round
fences every side to the primary's host NQN of that term. It logs
`reaction applied` (kind `repromote`, with the old and the new term), and
is the pass's one action whatever its outcome. Reason: the cntlr holds
nothing it can serve of the term it lost and never serves that term again,
while a request of a higher term makes it build its stack anew
(`architecture.md`, A data-plane restart, and Failover, The fence watch);
with no other cntlr to take the role, a new term on the same cntlr is the
only way the pool serves again, and `model.Failover` refuses a failover
onto the cntlr that holds the role.

A settling primary — one that has not yet reported its stack built and
serving its term as primary since it acquired the role (HL2) — is held to
`cntlr_unhealthy`, the threshold the worker already gives a cntlr before
giving up on it. The hold lasts until that report: the promotion's, after
its lease wait, or, for a new SP, the end of its first build (HL2's settle
paragraph); a primary that never makes it is failed over at the same
threshold AR7 would replace the cntlr at, unless one of the refusals below
holds it: a primary that reports no `ERROR` row while it waits gets its
`err_epoch` from HL10's verdict of a term not served, dated at its
promotion, so the role moves at about the promotion plus
`cntlr_unhealthy`. The hold applies only where `cntlr_unhealthy` is the longer, as
it is at the defaults: nothing orders the two thresholds (AR4), and an SP
stored with a shorter `cntlr_unhealthy` would otherwise have its settling
primaries failed over sooner than its settled ones. Without the hold, a
promotion whose start waits for its legs and its lease would read
`PENDING` or `ERROR` at its first replies and be failed back
`primary_unhealthy` later, on every pass. `model.Failover` re-validates the
same selection inside its STM (MD6, MD7). The settling hold leaves the
`disabled` trigger and the candidate rule as they are — `failoverEligible`
never reads `settling`. A settling primary with no candidate reaches the
no-candidate skip only at the longer of the two thresholds, and AR7's
sole-primary variant, which waits `cntlr_unhealthy` either way, replaces it
unless one of AR7's refusals holds it (AR7); the replacement is created
settling in turn.

A primary unhealthy past its threshold is not failed over where a failover
cannot help, or is presumed not to (the second refusal compares rows, not
causes, and the third reads the standbys' refusals, not their causes) — its
`err_epoch` stays set, and every pass logs why and goes on (AR2), as AR8
does for what only an operator can repair; a primary with no candidate is
replaced by AR7's sole-primary variant at `cntlr_unhealthy`, except over a
report the first refusal holds; for the replacement AR7 last made, over
only the rows of the primary it replaced; and where the primary's agent
refuses its syncups as every healthy, enabled standby's does (AR7, Known
limits):

* **Shared state.** Every `ERROR` row of its latest report that HL2 judges
  it by (every map of rows but `leg_id_to_leg`) is of HL2's shared-state
  class: `reaction skipped` (`shared_state`, with the primary's `cntlr_id`
  and the smallest `slice_id` whose store row carries
  `RES_REASON_STORE_LOAD_FAILED`, or with none, the smallest `td_id` whose
  volume lvol is lost, not adopted or degraded, or with none, the smallest
  `clone_id` whose source row reads the clone refused), judged ahead
  of the candidate, so a primary with none logs this rather than `no
  candidate`; nor does AR7 replace such a primary once it is due for
  replacement (AR7). The stores live on the pool's legs, so the next
  primary would read the same rows: failing over would move the host paths
  and nothing else, and the promoted cntlr, never settling, would lose the
  role again at `cntlr_unhealthy` — to the peer whose standby report had
  cleared its `err_epoch` — once per window, for as long as the volume
  stayed lost, not adopted or degraded, the clone refused, or the store
  did not load.
* **The same error.** The failover this coordinator last applied took the
  role from the candidate, the primary's `err_epoch` was set less than
  `cntlr_unhealthy` after that failover, and every `ERROR` row of the
  primary's latest report that HL2 judges it by — the same map and key, and
  the same td for a volume's row — is one the candidate's report read
  `ERROR` on when it lost the role: `reaction skipped` (`same_error`, with
  `old_cntlr_id` and `new_cntlr_id`). The rule presumes the error followed
  the role rather than being the primary's own — it compares rows, not
  causes (Known limits) — and handing the role back would move it again
  over the same error, once per `cntlr_unhealthy` while the primary never
  settles and sooner once it has. A report with any other `ERROR` row is
  taken for a fault of the primary's own, and the role moves as for any;
  that failover records the report's rows in turn. So an error the classes
  do not name — a cause every cntlr meets that no reason names (HL2) —
  does not send the role back to the cntlr it last left while the
  new primary fails no row the old one did not until the hold ends (below):
  in an SP of two cntlrs it moves the role once, and back once, and in a
  larger one it can first move it on to a cntlr that has not held it. An
  `err_epoch` set later is a new error, judged as any, and a report with no
  `ERROR` row — a primary read unreachable, whose rows the worker marks
  `UNKNOWN` — is refused nothing. A primary HL10 judges for a term not
  served reports no `ERROR` row of its own; the rows the rule compares carry
  one row more for that verdict, labelled `term_served`, in the record and
  in the primary's report alike, so that a fault every cntlr shares moves
  the role at most three times in a pool of two cntlrs, the bound below,
  and not every `cntlr_unhealthy` for ever. The hold ends once it has stood for
  `cntlr_unhealthy`, counted by the coordinator's clock from the first pass
  at which it held for the failover it records: the role then moves as for
  any, back to the old primary when it is the candidate, and that failover
  records its own rows with a hold that has no end. So a fault of the new
  primary's own keeps the pool on it for one `cntlr_unhealthy` past the
  pass that would otherwise fail it over, and a fault both share moves the
  role back once, not every `cntlr_unhealthy`. A primary the hold keeps
  that lost its term on its node, as the no-candidate case reads it (a row
  with `RES_REASON_LEASE_LOST` at its term, or with
  `RES_REASON_DATA_PLANE_RESTARTED`), takes a new term in place instead
  (`repromote`), the candidate the hold refuses among the standbys it
  passes over, which `RepromotePrimary`'s candidate test would otherwise
  elect ("failover candidate exists"): it serves nothing until a higher
  term whichever cntlr holds the role, so a fault both share, once it
  ends, leaves the pool served. AR7's twin for a replacement of the primary has no such bound.
* **The candidates refuse.** Every cntlr with `primary` false, `disabled`
  false and `err_epoch` zero has an agent that refuses its own
  `SyncupCntlr` with an invalid conf or a failed save (HL9), a latest
  answer of unknown object (RW5), or a report that says its sweep left a
  stack, and at least one refuses, so none is a candidate: `reaction
  skipped` (`candidate_refuses`, with `old_cntlr_id` and, as
  `new_cntlr_id`, the smallest refusing one). Where none refuses, the pass
  logs `no candidate`. A refusing cntlr would refuse the promotion's syncup
  as well, so the role stays where it is, and the pass goes on (AR2) to
  AR7, whose sole-primary variant reads the primary as one with no
  candidate and replaces it once it has been unhealthy for
  `cntlr_unhealthy`, the replacement's own candidate test passing over the
  same standbys — unless the primary's own agent refuses its `SyncupCntlr`
  too, which AR7 holds as well (AR7). A refusal every cntlr shares would
  otherwise move the role from one refuser to the next every threshold.

The first two refusals hold no `disabled` primary: that trigger is the
operator's. The third holds one too, as no cntlr is left that would take
the role; AR7 replaces no disabled cntlr (AR3), so such a primary keeps the
role and serves, every pass logging `candidate_refuses`. The disable takes
it out of the pool's discovery records at once ([D18]), so only a host
that does not follow the discovery log keeps its path (`architecture.md`,
Host view). The hold lasts until a refusal ends, or until an operator
enables the primary again, enables a standby with no `err_epoch` whose
agent does not refuse, or adds a cntlr: a pass that finds such a standby or
the new cntlr with no refusal mark, no unknown mark and no left-stack mark
elects it. The first two read a report and the third the memo of a refusal
(AR10), none of which an STM sees, so `model.Failover` does not re-validate
them, nor AR10's verdict, which no STM sees either; it takes the standbys
the pass passes over for a refusal, an unknown object, a left stack, the
mark, a node's health epoch or a count of unreached legs on the worker's
word, and re-validates the election among the rest. The second rests on
the coordinator's record of the last failover it applied, one of the
records of its own a pass decides by (AR7's second refusal rests on the
last replacement's): why the role moved is kept in no etcd record. A
coordinator without it — restarted, handed the shard, or the other owner
of an overlap (VW7) — can fail over once more once its own verdicts read
the primary unhealthy for two of its counted rounds in a row, or for its
uncounted stretch (AR10), which records it again.

### Auto-grow

AR6. Per slice, from the primary's store row of the slice
(`slice_id_to_store`), which MUST read `RES_STATUS_OK`, with the store's
typed fields (`slice_id_to_store_info`) present and a data cluster count
above zero (an `ERROR`, `PROVISIONING` or absent store is never grown). The
fields give the store's data clusters in all and free, and its cluster
size. With the mark `store_conf.low_water_mark_pct` **as stored** (a mark
above a hundred percent switches auto-grow off, the one value that is a
meaning rather than a default; a zero never reaches here —
`CreateStoragePool` resolved it at write time and AR1's gate refuses one
that did, `architecture.md`, Common validation), a **grow** runs when the
data clusters in use, the total less the free, reach the mark's percentage
of the total: an internal `GrowSlice` that appends a data group with
`ext_cnt` the slice's first data group's (grow by the original allocation
unit) — unless the slice's data already covers its volumes: the data sizes
of all its data groups, the newest included, reach the sum over the pool's
thin devices of p × (1 + s), where p is the thin device's size divided by
the slice count and rounded up to whole store clusters, and s is one for a
snapshot volume (a non-zero `origin_td_id` on its own record, never a
lookup of its origin, which may be deleted) and zero otherwise. Then the
grow is skipped with `data_covered`, so no grow starts once the slice's
data covers its volumes, though the last grow can pass the need by up to
one group, since a grow adds a whole group. A snapshot volume counts
twice: its own lvol and one hidden snapshot of its tree in each slice
(`cnagent.md` CN47). The lvols of one tree in a slice's store share one
size and each holds clusters of its own worth at most p, and the collection
keeps a hidden snapshot with fewer than two clones only for a listed
snapshot volume, whose doubled share covers it (`cnagent.md` CN48). So a
tree of L thin devices, of which at most one has no origin, holds at most
(2L − 1) × p, which is what the sum gives it while that volume lives, and
less than the 2L × p it gives once that volume is deleted: the sum is an
upper bound of the need, and the pool may grow further than strictly
needed, never less. The bound is that of a collected store, with
two limits: from a volume's delete until the converge that deletes its
lvol and merges its hidden snapshot, the store still holds their
clusters, which the sum no longer counts (the sweep's delete and the
collection run in that one converge, and a merge takes no new cluster);
and a store the cn agent calls suspect collects nothing until the agent
loads it again (`cnagent.md` CN48). A thin device the state lists but
lacks would make the need undercount, and the gate on the SP's records
refuses such a pass before any reaction (AR1, MD3). A store's metadata
region never grows (`architecture.md`, GrowSlice): no reaction adds
metadata pages.

**Pending rule (stateless).** A grow is *pending* while the store does not
count the slice's newest data group: its reported data space, the total
data clusters times the cluster size (`model.StoreDataBytes`), is no larger
than the sum of `data_size` over all data groups but the newest
(`model.GrowUncounted`); a slice with one data group has nothing pending,
so its first grow is never held back by its own group. While pending, no
grow of that slice starts — the rule is reconstructed from etcd and the
store's fields on every pass as a memo built from facts, so a worker
restart or a handoff cannot issue a second grow; a grow the primary has
not built yet stays pending the same way, because the store's size has not
moved. Candidates: `FindDnCandidatesAntiAffine` with the group's `ext_cnt`,
a candidate count of the leg count times `dn_batch_size`, the leg count as
the required count, an empty black list and no excluded locations
(`architecture.md`, Per-operation allocation, leaves the grow on the plain
scan, so tier 2 never runs), where the leg count is the pool's mirror leg
count (`model.PoolLegCnt`), picked randomly with the growing black list so
the legs land on distinct DNs; fewer candidates than legs means `reaction
skipped` (`no candidate`), and the pass goes on (AR2), sparing the scan of
a later grow of the pass that asks for no less room. Ahead of the scan the
pass checks the CN budget by the rule `GrowSlice` applies in its
transaction (`model.CnBudgetShort`): the CN of every cntlr of the SP
reserves the new group's extents, so a CN whose record, read for the check
at the revision of the pass's load (AR1), shows free extents below its
charge makes the grow impossible however many DNs have room, and logs
`reaction skipped` (`cn free_ext_cnt too low`, naming the CN) with no scan;
a CN missing from that read counts as short, as the transaction refuses it.
A slice whose data list already holds the pool's `max_data_groups` groups
— the most its store was created to grow to (`architecture.md`, GrowSlice)
— grows again
only once the withdrawal of a stuck grow (below) has taken its newest group
back: until then a breach that is neither pending nor covered — the covered
test comes first and logs `data_covered` — logs `reaction skipped`
(`grp_list_full`) without a scan and the pass goes on (AR2); `GrowSlice`'s
in-STM refusal carries the same reason, both through `model.GrpListFull`,
and ends the pass, as its in-STM `grow_pending` does (AR2). A slice with no
data group to size a grow by logs `no_data_group` the same way.

**The status read mirrors these checks.** The pending rule, the covered
rule (`model.DataCovered`), the group's size with its refusals
(`model.GrowExtCnt`: `grp_list_full` and `no_data_group`) and the CN budget
are `model`'s, and the gateway's status read applies them in the pass's
order — pending, covered, the group's size, the CN budget, then the plain
scan — to list a grow the pass cannot run, under the same reasons
(`architecture.md`, Clusters). A change to this order, or to the scan,
changes the read's too.

**The withdrawal of a stuck grow.** The store never counts a new group
while a leg of it holds a side that is not provisioned, and such a side
does not provision while its disk node is dead, or live with an error row
of its own, such as its store's, beside a side unhealthy for its own
reason: no cntlr builds the group, the store never counts it, and the grow
stays pending for good. Neither leg repair nor an operator's repair can
replace a side of such a leg, since both need the leg's health epoch,
which a leg no mirror holds never gets (HL2). The pass withdraws a grow
when three things hold. The grow: the store does not count its group (the
pending rule's sums), and the primary's report is of an observation made
at the snapshot's revision or later. The group: it is the newest data
group, not the slice's first, with no repair, migration, forced-start mark
or operator in charge, and not created (AR15: no mirror of it ever ran).
The side: one of the group's sides is not `provisioned`, has been
unhealthy for `side_unhealthy` with this coordinator's own unhealthy
verdict on it (AR10) and no start HL8 holds, and sits on a disk node whose
record, read at the revision of the pass's load (AR1) only once such a side
qualifies, carries a health epoch. The pass then runs `WithdrawGrow` (MD6)
as its one action, with the store's data space the primary reported, and
logs it as `grow_withdraw`. The op takes the group off the tail of its
list, whichever grow added it, and gives its extents back to the disk nodes
and the CNs; the group never held data, since no mirror of it was ever
created. The next pass that finds the store past its mark grows again, the
grow then not pending, unless the pool's `max_data_groups` refuses it; the
disk node, whose health epoch the trigger required, has no capacity key
while that epoch stands, so it is offered for no new side. A disk node can
also come back first: when it does so before a pass finds both its side
unhealthy past the threshold and the node itself unhealthy, it makes the
side, and the grow completes by itself (`architecture.md`, GrowSlice). The
trigger is part of auto-grow, so it runs only while the store is past its
mark.

**The time a grow takes.** Every pass that reads the primary's store
fields, at every `sp_level`, times the grows: the first pass that reads a
store past its mark notes the time and the total data clusters it read,
and a later pass that reads a larger total logs `grow done` with the
slice, the kind (`grow_data`), the two totals and the seconds between the
two passes, the time from the first sight of the breach to the store the
primary reports grown, which spans the worker's grow, the CN's convergence
and the primary's next report. The pass that reads the larger total is the
first to read the store at it, so when it reads the store past its mark
there it notes the time and that total as the first sight of the new
breach, whether it logged the note before or dropped it: the next grow,
which may start in that same pass, as under a fill, is timed from it. A
note is dropped with nothing logged when a pass reads the store under its
mark at the same total, the slice gone or the automation off. A breach
that the coordinator's first reading of the stores already finds is never
timed, since it began before that reading: its note carries no time and is
dropped with nothing logged once the store grows. The notes live in the
coordinator's memory: a restart of it, or of its worker, or a move of the
shard loses them, and logs nothing for those grows. The step changes
nothing.

**Metadata pages.** Every pass that reads the primary's store fields, at
every `sp_level`, logs `store metadata pages low` at Warn, naming the
slices whose store's metadata pages in use reach `MdPagesWarnPct` of its
pages, the primary and its report's revision, once per change of that set
of slices; a set that empties logs nothing. The step changes nothing, and
the gateway's status read lists such a store too (`architecture.md`,
Clusters). Reason: a store's metadata region is fixed at its creation, so
no grow cures it, and its volumes and snapshots cannot outgrow it; the
record is for the operator, whose way out is a pool of a larger metadata
ratio.

### Cntlr replacement

AR7. When a cntlr has `err_epoch` set, `now` minus it at least
`cntlr_unhealthy`, this coordinator's own latest verdict on it unhealthy
(AR10), HL8 not holding it, `disabled` false, and either `primary` false
or it is the primary and **no failover candidate exists** (AR5 found none —
the sole-cntlr SP, every other cntlr unhealthy or disabled, or every
healthy, enabled one refusing its syncups, HL9, answering unknown object,
RW5, or reporting a left stack, `CntlrInfo.stack_left`): the candidates are
`FindCnCandidatesAntiAffine` with the SP footprint (the sum of `ext_cnt`
over all groups of its slices), a candidate count of `cn_batch_size`, a
black list of the old cntlr's `addr_port` and of the CNs of the cntlrs of
every other pool of the cluster that holds a subsystem of an NQN the pool
holds, read after the load at the current revision (`sharedNqnCnAddrs`,
`model.SharedNqnCnAddrs`; AR1; `architecture.md`, Finding CN candidates),
the SP's other cntlrs' endpoints as the SP's CN endpoints and those CNs'
locations excluded — the locations out of the node records the pass reads
at the revision of its load (AR1, MD3; a CN missing from them contributes
none), the old cntlr adding none of its own because it is the one leaving,
so its domain is excluded only when a survivor shares it (unlike AR8's
create, whose new leg also avoids the failing leg's domain: excluding the
old cntlr's domain here would empty tier 1 in a two-domain cluster the SP's
cntlrs already span, and the tier-2 rescan could then put the replacement
in a survivor's domain), and the tier 2 of `architecture.md`, Per-operation
allocation, rescanning without them when tier 1 finds no CN; pick one; an
internal `ReplaceCntlr` of the old cntlr, the pick, those endpoints and the
old cntlr's `primary` as the new one's — `primary` true and `settling` true
only in the sole-primary variant, `disabled` false, `err_epoch` zero (HL2:
a primary replacement is created settling, as a promoted primary is, and
AR5 judges it by the settling threshold until it reports its stack built
and serving its term as primary, and HL10 bounds it from its own
`primary_epoch`). A primary that never serves its term, with no candidate,
is replaced at the same bound as AR5 would move its role, its `err_epoch`
being HL10's, dated at its promotion: once, as AR7's second refusal holds
a replacement that does not serve either (its rows carry HL10's
`term_served` row, AR5). The op is handed the standbys AR5 passes
over for their refusal, their unknown object, their mark, their left
stack, their node's health epoch or their count of unreached legs as well
(`ReplaceCntlrPassingOver`), so its test for a
failover candidate passes over them as AR5's election does (MD6); and the
pools that hold a clone of one of the SP's transfers, which the op's caller
reads by one range over the cluster's clone records just before the op,
since no transaction can range: those clones take the SP's cntlrs as their
source paths, so the op bumps those pools' revisions in its own
transaction (RW16). The old CN is black-listed even when the node itself is
healthy: its cntlr is what failed. None means `reaction skipped` (`no
candidate`), and the pass goes on to AR8 (AR2) without trying the next due
cntlr, whose scan would pass over the same CNs, those of the SP's cntlrs.
The op is handed the endpoints the scan was, and its STM refuses the pick
as `candidate changed` (MD5, MD6) when the SP holds a cntlr on a CN outside
it — one the gateway's `CreateCntlr` committed after the pass's snapshot,
whose CN and domain the scan could not exclude: `reaction skipped`
(`candidate changed`), and the next pass plans from a snapshot that holds
it. The scan passes over the old primary of a planned handover under way,
whose `release_phase` is not none, which the op refuses too, until the
handover has ended (RW22), its record holding the phase another worker
resumes from. A healthy cntlr is never replaced, so a replacement of the
primary is a takeover, with no release in HOLD or FLIP: the role leaves a
healthy primary only by its disable's planned handover (AR5).
The fan-out of a replacement of the primary runs RW22's demotion hold for
the deleted cntlr before it tells the sides, when the coordinator has a
running child of that cntlr last handed the primary plan, and otherwise by
the mark the replacement leaves on the new primary's record (RW22).

The new CN takes no clone's share: a clone holds no side and charges no
node, so the scan and the op count the footprint alone (MD6).

The sole-primary variant takes three refusals, the twins of AR5's. All are
judged once AR7's trigger holds, whether or not AR5's threshold has run
out, the third first; the first two on the report AR5 judges, the info the
pass holds for the primary (AR1, HL5), and the third on AR10's memo of
refusals (HL9). Each skip moves the scan to the next cntlr, so a standby
due for replacement is still replaced, and with none the pass goes on
(AR2). A standby's report is not read here, and carries no volume's row,
a standby building no store, so its `ERROR` rows are its own.

* **Shared state.** A primary whose latest report has `ERROR` rows of HL2's
  shared-state class alone is not replaced — `reaction skipped`
  (`shared_state`, with its `old_cntlr_id` and the `slice_id`, `td_id` or
  `clone_id` AR5's record names). The replacement would read the same rows from the
  same stores. A background read's observation carries the rows' reasons
  as a converge's does, so the refusal reads the held report alike
  whichever observation it answers from. A primary whose rows a dead
  stream has marked `UNKNOWN` (HL1), or whose child holds no report yet, is
  not held by this refusal (Known limits).
* **The same error.** When the pass replaces a primary, the coordinator
  records the replacement the op created, the pass's `now` and the `ERROR`
  rows of the replaced primary's latest report, each named and compared as
  AR5's second refusal names and compares a row (map, key, and td for a
  volume's row). The primary is not replaced while it is that replacement,
  its `err_epoch` was set less than `cntlr_unhealthy` after that
  replacement, and every `ERROR` row of its latest report is one of those
  rows: `reaction skipped` (`same_error`, with its `old_cntlr_id`; the
  kind, `replace_cntlr`, tells the record from AR5's). The rule presumes
  the error followed the replacement, as AR5's presumes it followed the
  role: a cause every cntlr meets that no reason names (HL2) is not held by
  the first refusal, and the replacement, which reads the same rows, would
  otherwise be replaced in turn once per `cntlr_unhealthy` for as long as
  the cause lasted — in an SP of one cntlr, each time moving its whole
  stack to another CN. It
  compares rows, not causes: a replacement whose own fault fails only rows
  the old primary failed on is held as well. A replacement whose report
  has any other `ERROR` row, or none — one read unreachable has its rows
  `UNKNOWN` — or whose `err_epoch` was set later, is judged as any primary,
  and replacing it records its rows in turn. Replacing a primary over a
  report with no `ERROR` row records none, a record that holds nothing, so
  the cntlr it puts in is judged as any primary as well. Only a primary's
  replacement is recorded, and only the primary is judged: a standby's
  replacement leaves the record as it is, and a replacement that has lost
  the role since is judged as any standby. The record is the coordinator's
  memory, as AR5's is: a coordinator restarted, handed the shard, or the
  other owner of an overlap (VW7) has none, and can replace the replacement
  once more once its own verdict reads it unhealthy (AR10), which records
  it again — with no row when the pass holds no report of it yet, as when
  that verdict is a missed round of a child that has never had a reply, so
  that the one after it is not held either.
* **The cntlrs all refuse.** The primary's own agent refuses its
  `SyncupCntlr` (HL9), and every healthy, enabled standby's refuses its
  own, answers unknown object (RW5) or reports a left stack, at least one
  refusing, which left AR5 no candidate: `reaction skipped`
  (`candidate_refuses`, with `old_cntlr_id` and, as `new_cntlr_id`, the
  smallest refusing standby; the kind, `replace_cntlr`, tells the record
  from AR5's). A refusal every cntlr shares moves no role. The rule
  presumes the refusal is the request's, as with a conf every agent finds
  invalid, which the replacement would refuse as well and so never build,
  while the primary still serves what it last applied. It reads the
  refusals, not their causes: a failed save comes from the refusing node's
  own local store (RW5), so where the primary's node and every such
  standby's node fail their saves, a replacement on a CN whose store takes
  writes would build, and the role stays all the same until a refusal ends
  (Known limits). A primary whose own agent refuses nothing is replaced as
  any, whatever made it unhealthy, though every standby refuses; and a
  primary whose agent stops answering has its mark ended by its missed
  rounds (HL9), so it is replaced as a dead primary with no candidate.

Like AR5's refusals these read a report or the memo, which no STM sees, so
`model.ReplaceCntlr` does not re-validate them, nor AR10's verdict.

### Leg repair

AR8. **Triggers.** A leg in the `leg_list` of a slice's group, of its
metadata group or a data group, needs repair when either

* **Case 1** — `Leg.err_epoch` is set, `now` minus it is at least
  `leg_unhealthy`, and this coordinator's own latest verdict on the leg is
  unhealthy (AR10): the primary reports the leg failed — its controller
  row `ERROR`, or its slot out, failing or removed, or no slot of the
  group's running mirror holding it (HL2) — for the long threshold,
  possibly a CN to DN connectivity problem, hence the longer wait; or
* **Case 2** — `Leg.err_epoch` is set (any duration) **and** its side has
  `Side.err_epoch` set with `now` minus it at least `side_unhealthy`, no
  start HL8 holds on the side, and this coordinator's own latest verdicts
  on the leg and on that side both unhealthy (AR10): the side reports an
  error or the worker cannot talk to its DN, so the DN itself is probably
  dead, hence the shorter wait. A side the worker cannot reach while the
  primary still holds the leg healthy triggers nothing.

A repair's or a migration's new leg is no leg of its group before its
finish, so neither is a candidate. Several legs that need repair: the
smallest `leg_id` first, over every group of the SP's slices.

**The worker's repair.** Leg repair replaces such a leg by a worker's
repair (`architecture.md`, Repair): a repair whose name carries the
reserved prefix, built from the pool id, the group id and the pass's `now`
(`common.WorkerRepName`). The worker creates it with a fresh new leg
(`CreateRepair`), and its drive step finishes it, cancels it, alone or
joined to the group's next create, or tries to abort it (`FinishRepair`,
`CancelRepair`, `CancelAndCreateRepair`, `SetRepairAbort`), each op with no
revision token (MD6); the stage moves between are AR11's, as for every
repair, and the worker drives no operator's repair (AR9). The primary
replaces the bad leg by the new leg in the group's mirror, the copy running
through the primary (`architecture.md`, Repair). Each pass's leg repair
runs the drive step first and the create after it. A finish, a cancel, a
cancel joined to the next create, a try-to-abort, a create, the end of a
group's migration and the delete of an aborted migration are each the
pass's one action (AR2), and none runs at a level that suppresses
reactions (AR3); there the operator drives the worker's repairs with the
gateway's calls, which take a name with the reserved prefix
(`architecture.md`, Repair). Within leg repair, the group's
`operator_in_charge` flag holds the create and the end of a group's
migration (The create, and A group with a migration, below): the drive step
reads no `operator_in_charge` flag, so while an operator takes the group
over the worker still finishes, cancels and tries to abort its own repair
of it (`architecture.md`, Repairs).

**The drive step.** The pass walks the repairs whose name carries the
reserved prefix, in `repair_name_list` order. It passes over a repair
whose stage this pass moved (AR11), whose record in the snapshot still
holds the stage it left. For each other repair:

* **STARTED**: the pass finishes it (`FinishRepair`, with the cluster's
  stored conf and the `rep_id` of the snapshot's record), whatever its
  abort flag says, once the current primary's latest report, of an
  observation made at the snapshot's revision or later, shows its replace
  whole (`rep_id_to_repair_info`'s `whole`: the new leg healthy in the
  group's mirror and the bad leg gone from it). The finish puts the new leg
  in the bad leg's place and gives the bad leg's side back to its disk
  node: the new leg then holds every write, and the bad leg holds nothing
  the group needs. The revision test is the one AR11's moves to ABORTED
  make: a report of an older observation may describe the mirror from
  before the pool's last change, and the finish frees a side on its word.
  A STARTED repair not shown whole, its abort flag clear, is tried to abort
  (`SetRepairAbort`, trigger `new_leg_unhealthy`, naming the new leg) when
  the pass holds a current reading of the group's running mirror (the gate
  on the group's mirror, below), that mirror holds the new leg in no slot
  or in one that reads OUT, FAILING or REMOVED, and the new leg is due on
  the clocks the try-to-abort of a CREATED repair reads (below). Reason:
  the mirror drops a new leg whose disk node dies during the copy and keeps
  the bad leg in place, and the verdict then says neither started nor
  whole; a new leg the mirror dropped cannot be copied onto, and nothing
  else ends the repair, so the group would stay a leg short until an
  operator acted. A new leg whose slot fills or is healthy is never asked
  about, whatever its epoch, so a leg a new primary adds back and fills
  again is left to its copy. Any other STARTED repair waits for its copy.
* **ABORTED**: the pass cancels it (`CancelRepair`, with the cluster's
  stored conf), which gives its fresh new leg's side back to its DN. When a
  new leg of the repair is due on the clocks the try-to-abort reads (the
  next case), and the bad leg still needs a repair by the triggers above,
  while no condition of the create (below, 2 to 8) holds, the healthy-leg
  test among them, the pass plans the group's next repair with those new
  legs' disk nodes added to the scan's black list, and runs the cancel and
  that create in one transaction (`CancelAndCreateRepair`), logging
  `reaction applied` for each: the cancel's names the nodes it avoided, the
  create's carries what a create's does. Another leg of the group that
  needs a repair too holds no such create while a leg beside the bad one is
  healthy by the healthy-leg test (A healthy leg, below), which reads the
  primary's latest report whatever its revision, as the try-to-abort's
  third trigger does (the next case); with none healthy there, that other
  leg leaves the cancel alone at once, before any condition of the create
  is read, the gate's included. Reason: the failed new leg's disk
  node is named only in the record the cancel deletes, so a create in a
  later pass would draw from the same scan and could pick it again, after
  each cancel for as long as it passes its check rounds; joining the two
  uses the fact in the transaction that deletes it, and keeps no memory of
  the failure. This create comes ahead of a leg with a smaller `leg_id` in
  another group, since the fact is there only in this pass and the group
  held a repair already. When the first condition of the create that holds
  is the gate's `mirror_stale` — the primary's report older than the
  snapshot, as it is right after the stage move's `SpRev` bump — and no
  other leg of the group has left the cancel alone before the gate, the pass
  logs `reaction skipped` (`repair_cancel`, `mirror_stale`) and the repair
  waits for the primary's next report, since a cancel alone would drop the
  fact; the wait lasts as long as the create's own would, so a primary that
  keeps refusing syncups, as one whose local store fails does, keeps the
  repair and its new leg's extents until the primary reports at the
  snapshot's revision, or until the refusal makes it unhealthy (HL9) and AR5
  fails it over or, with no failover candidate, AR7 replaces it, which it
  does not while every healthy, enabled standby refuses too (AR7). A failed
  read of the node records (AR1) or a scan that fails logs the create's
  failure and ends the pass, the repair left to the next one. A changed
  candidate refuses the joined transaction as any refusal of this step does:
  it holds that repair's group, the walk goes on, and the next pass plans
  the joined cancel and create again. Any other refusal of the joined create
  is logged, and the cancel runs alone in the same pass, since the refused
  transaction committed nothing. A scan that finds no other disk node, or
  any other condition that holds, leaves the cancel alone, and the next
  pass's create may pick the same node again.
* **CREATED, its abort flag clear**: the pass tries to abort it
  (`SetRepairAbort`) on the first of three triggers, in this order: its bad
  leg reads healthy again, its `err_epoch` clear, with no clock and no
  verdict, in a pass whose primary's report reads the group's mirror
  running at the snapshot's revision (the gate on the group's mirror,
  below); its new leg's `err_epoch` is at least `leg_unhealthy` old, or the
  `err_epoch` of the new leg's side is at least `side_unhealthy` old, each
  with this coordinator's own unhealthy verdict on that leg or that side
  (AR10); or another leg of the group's `leg_list` needs repair by the
  triggers above and no leg of the `leg_list` outside the repair's bad legs
  is healthy by the healthy-leg test (A healthy leg, below). The record
  names the trigger and its leg. A repair whose flag is set waits for the
  primary's verdict and AR11's stage move.

After the repairs, the drive step deletes the first ABORTED migration of
`migr_name_list` that this pass did not move — an operator's or one leg
repair cancelled (below) — through `CancelMigration` on it, which deletes
the record and gives its new leg's side back, since the mirror holds the
new leg in no slot (AR11); its record is `reaction applied` (kind
`migration_cancel`), and it is the pass's one action as the other steps
are.

The first step that commits ends the pass (AR2). A refusal of the op
(`ErrPrecondition`, MD7) holds that repair's group only: it is logged and
the walk goes on to the next repair, and then to the create; any other
failure of the op ends the pass, since its transaction may have committed.
A repair that reaches STARTED with its flag set is finished like any other
once whole (`architecture.md`, Repair), and a new repair may follow,
through the create, for a leg that goes bad later.

Reasons: a bad leg that reads healthy again — the mirror holds it healthy
in its slot, which clears its `err_epoch` (HL2) — needs no repair, and the
copy onto the new leg would only cost time. The clocks keep the abort off
a fresh new leg: a new leg's controller can read `ERROR` for a moment while
its side's export is made, with its `err_epoch` set at once — RW14's
sides-first hold makes that less likely, never impossible — and the abort
flag is never cleared, so an abort read off that window would turn every
worker's repair into a loop of create, abort and cancel. The side clock
needs no `err_epoch` on the new leg, unlike case 2, because a new leg whose
side is not provisioned is not attached, so only its side's health shows a
DN that dies while it makes the side; the primary confirms the abort once
its mirror holds the new leg in no slot, and the cancel gives the side
back. The mirror copies onto the new leg from the group's other legs, so
the repair is called off for another leg that needs repair only when its
copy has no source: no leg outside its bad legs is healthy. While a healthy
leg stands, as in a group of three legs that loses two, a second bad leg
waits for a repair of its own (`grp_has_repair`), made from that healthy
leg in a pass after this repair's finish, so each repair names one bad leg
and every repair runs to its end; calling the first one off for the second
bad leg would only make it again in a later pass, a loop of create, abort
and cancel that never gives the group a leg back. The finish waits for the
replace to be whole because a finish puts the new leg in the bad leg's
place: a new leg the mirror still fills holds part of the group's data, and
a group left on it alone would lose the rest.

**The create.** For each leg that needs repair, the smallest `leg_id`
first, the conditions run in this order, a failing one logged as `reaction
skipped` with its reason:

1. the pool's mirrors have more than one leg (`model.PoolLegCnt`):
   `no_redundancy` otherwise, which ends the pass, since the leg count is
   pool-wide and no later candidate differs; a group of one leg has no
   other copy to rebuild a new leg from, and an operator moves its data;
2. the group's `operator_in_charge` flag is clear (`architecture.md`,
   Repairs): `grp_operator_in_charge` otherwise, since an operator has
   taken the group's repair over from the worker. The hold lasts until the
   operator clears the flag, and comes before the forced-start hold, so
   that the record names the flag when both stand: the flag is the
   operator's own and lasts longer than a mark. `CreateRepair` checks the
   flag again (MD6), so a create from a snapshot older than the flag is
   refused with the same reason, logged with the op's name, and that
   refusal holds the group only, as the hold does, the one refusal of the
   create that does not end the pass;
3. the group carries no forced-start mark (`architecture.md`, Repair):
   `grp_forced_start` otherwise, naming the leg the mark names
   (`forced_leg_id`), since the operator is acting on the group. The hold
   lasts until the mark goes: the worker clears it from the primary's
   report (AR13), the operator withdraws it, or a finish of the group's
   repair or migration withdraws a mark that names the leg it takes out of
   the group (MD6), the worker's own drive step's among them, since the
   drive step reads no mark. The hold comes before the
   gate, which already holds the group while its mirror does not run, so
   that the record names the operator's hold whatever the row reads. The
   mark of the pass's snapshot holds the create in the pass that clears
   it, and the next pass reads the group without it. The hold is the
   pass's alone, as the gate is, since no STM of the create reads the
   mark: a create from a snapshot older than the mark, or an operator's
   `CreateRepair`, is not held;
4. the leg is not one the primary's latest report names held by the
   lineage rule (`CntlrInfo.held_leg_list`; AR18): `lineage_held`
   otherwise. Such a leg's superblock carries a forced start's record, and
   only a person's confirmation of its wipe lets it back (the gateway's
   `ConfirmLegWipe`): a repair would replace a leg that may hold the only
   copy of what the forced start left out, so the worker never repairs it;
5. the group has no migration, a migration whose source side is a side of
   one of the group's legs: otherwise the migration is ended first (A
   group with a migration, below), or the leg waits for it;
6. the gate on the group's mirror (below), the `mirror_` reasons
   otherwise;
7. the leg's slot in the group's running mirror does not fill, by the
   report the gate found current: `leg_filling` otherwise. A leg the mirror
   adds back after it returned keeps the `err_epoch` of its failure through
   its catch-up or compare (HL2), so its clocks run on while it fills, and
   a repair then would copy the whole group onto a fresh leg for a leg about
   to be healthy, a wave of them for a disk node that held many legs. The
   hold ends with the fill: a healthy slot clears the epoch, and a fill that
   fails leaves the slot out, which the create meets as any other; the
   cancel joined to a create plans no create for such a leg (The drive
   step, above);
8. the healthy-leg test (below), `no_healthy_leg` otherwise;
9. the group has no repair, an operator's or the worker's own:
   `grp_has_repair` otherwise, naming the repair, since a group's legs
   change one at a time (`architecture.md`, [D22]) and its repair keeps the
   worker from creating
   another for the group until its finish or its cancel; the drive step
   moves the worker's own on, while an operator's waits for the operator
   (Known limits);
10. the pool is not being deleted: a latched pool runs its drain and no
    reaction (SPD6), so this one needs no test of the pass's own.

Conditions 2 to 9 are each one leg's or one group's, read in the pass's
snapshot or the primary's report before any scan, and each holds that leg or
that group only: the scan goes on to the next candidate leg (AR2). Each can
hold for a long time — the `operator_in_charge` flag until the operator
clears it, a forced-start mark until the mark goes, a held leg until a
person confirms its wipe, a migration until its copy is whole, a mirror that
does not run until its legs come back or an operator acts, a leg that fills
until its fill ends, a group with no healthy leg until one answers again, an
operator's repair until the operator acts — and ending the pass on one would
leave every other group of the SP
degraded on one leg as long, where a further failure loses data. The drive
step reads no mark: the worker's own repair of a group with a mark moves on
as any other does, save that `SetRepairAbort` refuses its try-to-abort while
the mark names its new leg (MD6), a refusal that holds that group only, the
next pass trying again while the trigger holds.

**A group with a migration.** A leg that needs repair in a group a
migration moves a leg of gets that migration ended in its safe direction
before any repair, after condition 1, the operator's two holds and the
lineage hold (conditions 2 to 4), and none of the others: a group's legs
change one at a time (`architecture.md`, [D22]), and `CreateRepair` refuses
a group with a migration (MD6). A migration the primary's mirror made whole (WHOLE, AR11) is
finished (`FinishMigration`), which gives the moved leg's side back, since
the new leg then holds every write, once the current primary's latest
report proves it again (`migrationWholeNow`), as the gateway's finish does
(`gateway.md`, Migrations): with no report, one of an observation older
than the snapshot's revision, one with no row of the group's mirror or
a row that reads `RES_STATUS_UNKNOWN`, or one whose row comes with no
mirror reading of the group and reads neither `RES_STATUS_MISSING` nor
`RES_STATUS_PENDING`, the finish waits
(`migration_report_stale`): a dead stream's report counts as none, since
its marking (HL1) keeps the revision and drops the readings, and the last
reading the node gave may show the mirror running on the moved leg, as
the gateway's finish is refused by a primary that does not answer; the
agent writes `RES_STATUS_OK` only beside a mirror it lists and reads, so
an OK row with no reading is the last row a read copies when its mirror
listing does not answer (`cnagent.md` CN30), behind which the mirror may run on
the moved leg, and an ERROR row with none is that listing's failure or a
failed step's, which the agent's reply code reports and the gateway's
finish refuses;
with the group's mirror listed and not running it waits
(`migration_mirror_not_running`); with the mirror running and not holding
the new leg healthy and the moved leg in no slot it waits
(`migration_not_whole_now`); with no mirror reading of the group and a
row that says no mirror is there (`RES_STATUS_MISSING`: none listed, or the
pool's level keeps none; `RES_STATUS_PENDING`: a start that waits), or a
mirror stopped or being deleted, the stored state decides. Each wait logs `reaction skipped`
under the finish's kind (`migration_finish`) with its reason and holds this
group only. Reason: the record trails the mirror, and a forced start from
the moved leg after the state became WHOLE runs the mirror on the leg the
finish frees. A WHOLE migration's moved leg is in no slot of the running
mirror, so its health epoch is set (HL2) and, after `leg_unhealthy`, the
leg is a candidate of its own, whose repair ends the operator's migration
by this finish: on purpose, since the moved leg holds nothing the group
needs once the new leg holds every write. A migration that copies (COPYING) is
cancelled (`CancelMigration`), which sets its abort flag: the primary
drops the new leg while it still fills, which AR11 reads as ABORTED, or
keeps it once the replace has made it healthy, which ends the migration
WHOLE instead; the drive step then deletes an ABORTED one (above). Two
COPYING migrations are left to run: one that moves the bad leg itself,
whose new leg takes the bad leg's place as a repair's would (`reaction
skipped`, `repair_create`, `migration_moves_leg`), and one whose abort flag
is set already, whose abort is under way (`migration_aborting`). Each end
logs `reaction applied` (`migration_finish`, `migration_cancel`) naming the
migration, and is the pass's one action (AR2); a refusal of its op holds
this group alone, and the scan goes on, while any other failure ends the
pass, its transaction maybe committed. The next pass finds the group with
no migration and repairs the leg as any other. Reason: the copy of a
migration's new leg reads the group's legs through the primary, so a
migration that copies while a leg of its group is bad copies from fewer
legs than it was planned on, and the group's one change of legs is better
spent on the repair; a whole copy is finished rather than thrown away, and
the cancel loses nothing, the group's other legs holding the data the
copy reads. Every cancel of this worker's, here and in the drive step's
delete of an ABORTED migration, is the unforced `CancelMigration`: the
worker never forces a cancel (`ForceCancelMigration`), which frees a new
leg with no word from the mirror and is an operator's call alone
(`architecture.md`, Migrations).

The create then runs `FindDnCandidatesAntiAffine` with the group's
`ext_cnt`, a candidate count of `dn_batch_size`, a required count of one
and a black list of the DNs of the group's legs; tier 1 also excludes their
locations, taken from the node records the pass reads at the revision of
its load (AR1, MD3), a DN missing from them contributing none, and a
tier-2 rescan without the location exclusion runs when tier 1 offers none
of the **one** DN this step places, never when it merely falls short of
the candidate count (`architecture.md`, Per-operation allocation), so a
cluster with one failure domain still repairs. It picks one and hands
`CreateRepair` the name, the group's slice, the bad leg, the pick and the
black list as the plan the pick was scanned against; the op refuses the
pick as `candidate changed` when the group holds a DN outside the plan — a
new leg that joined after the pass's snapshot — or when the pick has gone
stale since the scan (MD6), and the next pass plans from a snapshot that
holds what changed, as AR7's does. An empty scan logs `no candidate` and
holds that group only, as conditions 2 to 9 hold theirs: another group,
whose legs sit on other DNs, may place its new leg where this one cannot.
A later group of the pass whose scan would ask for no less room and
black-list every DN an empty scan black-listed is skipped with the same
record and no scan, which spares the scans of groups that wait on the same
disk nodes. Every refusal of the op but `grp_operator_in_charge`
(condition 2), every failed scan, and every failed read of the node records
(AR1), ends the pass (AR2). The new leg is always fresh. Its side
provisions (`architecture.md`, Side provisioning protocol), RW18 flips it
in the repair, the side confirms the pool's fence (RW24), whose
confirmation the primary's request then carries, and the primary attaches
the new leg and replaces the bad leg with it in the group's mirror
(`architecture.md`, Repair).

**The gate on the group's mirror.** The create runs only while the group's
mirror row (`grp_id_to_mirror`) in the current primary's latest report
reads `RES_STATUS_OK` and its reading (`grp_id_to_mirror_info`) says the
mirror runs, whole or degraded, in a report of an observation made at the
snapshot's `SpRev` revision or later (`architecture.md`, Live-state
reporting). On any status but `OK` the reason names the row's status —
`mirror_error`, `mirror_missing`, `mirror_unknown`, `mirror_provisioning`
or `mirror_pending`, and `mirror_absent` for a report without the row —
an `OK` row of a mirror that does not run holds with `mirror_not_running`,
and an `OK` row in an older report with `mirror_stale`. Reasons: a repair
made over a mirror that does not run would sit CREATED, since the primary
replaces a leg only in a running mirror, and would race its own
try-to-abort when the bad leg returns; no status but `OK` with a running
reading says that the mirror runs. The report is the current primary's:
the pass reads a cntlr's report only while that cntlr's child drives the
primary plan, and from a failover's hand-over until the reply to the
promotion that report is the standby's last, which holds no mirror (AR1),
so the old primary's last running mirror never opens the gate. The
revision test: every create, finish and cancel bumps `SpRev` (AR2), and a
report of an older observation describes the mirror from before that
change, so its slots, which the healthy-leg test reads, may place legs
where the group has changed since — a finish puts the new leg in the bad
leg's place. The agent can make such a report after the bump: while the
bump's syncup waits for the cntlr's lock, a converge of the old plan can
hold it, as an earlier `SyncupCntlr`'s does (`dnagent.md` SH30). No record
keeps the revision of a group's own last change, so after any bump every
group waits for the primary's report of an observation made at that
revision, which the syncup of the bump's fan-out brings (RW14). The gate
is the pass's alone, since no STM sees a report: `CreateRepair` does not
re-check it, and an operator's `CreateRepair` is not held by it.

**A healthy leg.** Leg repair creates a repair for a group only while
another leg of its `leg_list` has no `err_epoch` and the current primary's
latest report holds it in a `MIRROR_SLOT_STATE_HEALTHY` slot of the
group's running mirror (`architecture.md`, Repair) — the healthy-leg test.
A report that holds no reading of the group's running mirror — none at
all, a standby's last report, read from a promotion's hand-over until its
reply (AR1), or one of a mirror that does not run — holds no leg healthy,
so the group waits for one that does. Reason: a leg with an `err_epoch`
may hold the only copy of what was written on the group, and once every
leg of its `leg_list` carries one, a repair would start replacing the last
legs that may still hold it with a fresh leg holding none of it, and its
copy would read a dead leg. The slot half is there because a leg with no
`err_epoch` can still be filling — a leg the mirror adds back after it
returned, whose copy has not ended — and repairing the only healthy leg
while such a copy runs loses the group at the next failover. The
`err_epoch` half stays because the primary's controller row of a leg can
read `ERROR` before its next reading of the mirror shows the slot out
(HL2). The rule is the pass's alone: `CreateRepair` does not re-check it,
and an operator's create is not held by it.

AR9. **The worker never**: deletes a td, a subsystem or a transfer, or a
clone that is not `deleting`, save its own latch of a clone the primary
reports detached (CLD13), which begins that clone's drain; deletes a
migration, save leg repair's end of a group's migration and its delete of
an aborted one (AR8) and the sp drain's migration batch (SPD16); forces
the cancel of a migration; removes or replaces a leg of a pool of one-leg
mirrors, save the withdrawal of a stuck grow (AR6), whose group no mirror
was ever created from; acts on a suppressed SP; starts a migration;
creates, finishes, cancels or tries to abort an operator's repair
(`architecture.md`, Repair); or runs two reactions in one pass. The
repairs it does create, finish, cancel and try to abort are its own (AR8).
Every automatic action re-homes redundancy or roles, grows a pool,
withdraws a grow that waits on a disk node that carries a health epoch,
giving back what its group took, or ends a group's migration in the
direction that loses nothing (`architecture.md`, Automatic reactions; AR6,
AR8). It does delete the
implicit children — cntlrs, repairs, migrations, slices, groups, legs,
sides — of an SP a `DeleteStoragePool` has LATCHED, which is the sp drain
and not a reaction (the empty lists that let it be latched mean it holds no
td, subsystem, clone or transfer), and it does delete a `Clone` a
`DeleteClone`, or its own latch of a detached clone (CLD13), has LATCHED —
its chunk keys in batches, then the record together with its
`clone_name_list` entry — which is the clone drain and not a reaction
(CLD8, CLD9). And it deletes a grown group no mirror was ever created
from, its sides going back to their DNs, which is auto-grow's withdrawal of
a stuck grow (AR6): the group holds no data, and nothing else ends its
grow while its disk node stays dead. Both drains finish a deletion that a
latch began, and the clone's latch is the one the gateway's unforced
`DeleteClone` would make: a clone whose volume needs its source no more.
Leg repair's end of a group's migration frees nothing the mirror still
holds: a finish of a whole migration, which deletes the record at once,
gives back the moved leg's side, which the new leg replaced in the mirror,
and a cancel of one that copies sets its abort flag, after which the drive
step deletes the ABORTED record and gives back its new leg's side, which
the mirror then holds in no slot (AR8, AR11). The
finish of the worker's own repair gives back the bad leg's side only once
the replace is whole, the new leg healthy in the mirror and the bad leg
gone from it; and its cancel gives back only its fresh new leg's side,
which the mirror then holds in no slot, since the primary confirms an abort
only so (`architecture.md`, Repair).

### Repairs

The worker's part of `architecture.md`, Repair and Migration, beside the
fan-out's (RW14 to RW18), the health bookkeeping's (HL2, HL3) and leg
repair's, which creates, finishes, cancels and tries to abort the worker's
own repairs and ends a group's migration (AR8): the steps of the pass that
follow the primary's report of every repair and every migration, an
operator's and the worker's own — their stage moves (AR11), the clear of an
operator's forced-start mark and of the lineage confirmations (AR13), the
marks of what the report proves (AR15), the scrub schedule (AR16) and the
records of a repair that waits (AR17) and of the legs the lineage rule
holds (AR18). None is a reaction, so none is the pass's one action (AR2);
the worker creates, finishes, cancels and tries to abort no operator's
repair (AR9), and writes no forced-start mark and no lineage confirmation.

AR11. **Stage moves.** For a live SP, after the pass's gates and before
AR3's suppression — so at every `sp_level` — the pass walks the SP's
repairs in `repair_name_list` order and moves each one, not ABORTED yet,
whose `rep_id` keys a verdict in the current primary's latest report
(`rep_id_to_repair_info`, the report AR1 takes, which gives a verdict only
while the group's mirror runs): a CREATED one to STARTED through
`model.SetRepairStage` when the verdict says started — the new leg holds a
slot of the mirror, filling or healthy — whatever the repair's abort flag
says; and a CREATED or STARTED one to ABORTED when the verdict does not say
started, the snapshot's record carries the abort flag and the report is of
an observation made at the snapshot's revision or later, so that it
answers a request that carries the flag. The op is handed the `rep_id` the
verdict was keyed by and checks the stage, that `rep_id` and the flag again
in its STM (MD6). Reason: the primary may add the new leg in the round the
flag was set, so the flag alone cannot tell which side of that race the
repair is on, and the verdict can; the primary drops a new leg that still
fills on the flag, and keeps one the replace has made healthy, whose repair
then ends whole (AR8's finish). A verdict under another `rep_id` — one of a
repair finished or cancelled and created again under its name — matches no
repair and moves nothing, and neither does a verdict that says neither, a
repair ABORTED already, or a primary that has reported none. A verdict on a
CREATED repair that says neither, giving the new leg no slot, and carries
the primary's refusal of its add (`architecture.md`, Repair) moves nothing
too, and logs `repair stage skipped` with the reason `add_refused`
and the refusal's text, on every pass while it stands; every other verdict
that says neither logs nothing, as the primary may not have added the new
leg yet. The repair then waits in CREATED with no row in error, and the
record tells the operator why, so that they abort and cancel it. Each move
logs `repair stage moved`, naming the repair, the stage, the primary and
the revision of its report; each op that refuses or fails logs `repair
stage skipped` with its reason, the op's own for a refusal (MD7), and the
next pass judges again. A move's `SpRev` bump re-fans the SP, so every
cntlr is handed the new stage (RW14, RW16), and AR8's drive step leaves a
repair this pass moved to the next pass, which reads its new stage. A
latched SP moves no stage: its drain deletes its repairs (SPD6, SPD15).

Right after, the pass walks the SP's migrations in `migr_name_list` order
and moves each COPYING one whose group's mirror the same report shows
running, through `model.SetMigrationState` (MD6): to WHOLE when a slot of
the mirror holds the migration's new leg `MIRROR_SLOT_STATE_HEALTHY` and no
slot holds the leg it moves; to ABORTED when no slot holds its new leg, its
abort flag is set and the report is of an observation made at the
snapshot's revision or later, so that it answers a request that carries the
flag. Reason: the record trails the mirror, so the mirror alone tells a
completed replace from an abort, and a cancel that races a completed
replace ends the migration WHOLE (`architecture.md`, Migration). Each move
logs `migration state moved`, naming the migration, the state, the primary
and the revision of its report, and raises `SpRev`; an op that refuses or
fails logs `migration state kept` with its reason, and the next pass judges
again. AR8's delete of an ABORTED migration leaves one this pass moved to
the next pass. The operator's `FinishMigration` is refused until the
migration is WHOLE (`architecture.md`, Migrations).

AR13. **Forced-start clear and lineage clear.** For a live SP, right after
AR15's marks and before AR3's suppression — so at every `sp_level` — the
pass walks the SP's groups, the slices' in `slice_id_list` order, meta
groups before data groups, and writes what the current primary's latest
report (the report AR1 takes) proves of each group's forced start, read
from the report's `grp_id_to_forced_term`: by group, the largest term at
which the primary's node force-started the group's mirror with success, as
its made file records it (`cnagent.md` CN59, CN60). It clears each
forced-start mark (`architecture.md`, Repair) that the report shows done:
the report is of an observation made at the mark's revision or later, and
it names the mark's revision as the group's forced term, which is the term
the mark was written for or carried to (`ForceStartGroup` gives the pool's
primary a new term and carries the pool's other standing marks to it, MD6).
The test reads the agent's record of the start, not the mirror: the record
exists only once the mirror answered the forced start, and stays whatever
the mirror does since, a restart with no force, a stop or a delete. The
revision is the mark's, not the snapshot's that AR8's gate reads: the mark
carries the revision its own write committed, so a report from before the
write never clears it, and a later bump of the pool does not hold the clear
back once a report from after the write shows the start. It also records
the group's forced term: a term the report names above the group's
`forced_term` and not above the snapshot's revision raises it, with the
clear or alone, a mark withdrawn after its start acted included; nothing
lowers it. The primary refuses an ordinary start of the group whose newest
superblock is of an older term (`cnagent.md` CN12), which keeps a start
from the legs the forced start left out. The op,
`model.ClearForcedStart`, is handed the group's slice and id, the mark's
leg and revision when it is done (zero otherwise) and the reported term,
and clears only the mark they name, skipping a group that is gone and a
mark replaced or withdrawn since the snapshot (MD6); it takes no revision
token and raises `SpRev`, so the fan-out hands every cntlr the group as
written. A group the report proves nothing new of logs nothing, and neither
does a primary that has reported none, nor a mark the op skips, which the
next pass reads as it then stands; an op that refuses or fails logs
`forced start kept` with its reason, the op's own for a refusal (MD7), and
the next pass judges again. A clear logs `forced start cleared`, and a
raised term `forced term recorded`, naming the group, the leg, the mark's
revision, the reported term, the primary, the revision of its report and
the revision the op's own STM committed. Reasons: a mark that stands holds
the group's repairs and scrubs (AR8, AR16), and the next forced start of
the pool would carry it to its term and start the mirror again from its
legs, which may be stale by then; and the term is written by the worker
from the report, not by the gateway's write of the mark, since that write
proves no start: a mark can be refused, withdrawn or left behind the term,
and a floor written then would name a term no superblock carries, so that
every later ordinary start of the group would wait for ever. A mark the
primary never acted on stays until the operator withdraws it or the next
forced start of the pool carries it to its term: while it stands leg
repair holds the group (AR8), and the cn agent persists one attempt per
group and term, so the same term never runs it twice once a call may have
written (`architecture.md`, Repair). A mark whose start ran on a node that
left the primary role before one report of it was read stays too, behind
the term, until it is carried or withdrawn, and the group gets no forced
term from it (Known limits). The clear is no reaction and not the pass's
one action (AR2); leg repair's create, which reads the mark in the pass's
snapshot, still holds the group in that pass (AR8). A latched SP clears no
mark: its drain deletes its groups.

Right after it, over the same groups in the same order, the pass drops each
lineage confirmation of a group (`Group.lineage_ok_list`: a person's
confirmation, written by the gateway's `ConfirmLegWipe`, that a leg the
lineage rule holds may be wiped and added again) that has done its part,
once the current primary has reported an observation at or past the
confirmation's revision: that report shows its leg in a
`MIRROR_SLOT_STATE_FILLING` or `MIRROR_SLOT_STATE_HEALTHY` slot of the
group's running mirror — the leg was wiped and added back — or the leg is
no leg of the group any more: neither a leg of its `leg_list` nor the new
leg of its repair or its migration while that is not aborted, the legs
`ConfirmLegWipe` takes (MD6).
A confirmation of a repair's or a migration's new leg so waits, as a
member's does, for a report that shows the leg in such a slot, and goes
with an abort, which takes the new leg out of the group. All
of them go in one write, `model.ClearLineageOks` (MD6), which raises
`SpRev` and logs `lineage confirmations cleared` with the count and the
revision its STM committed; a write that fails logs `lineage confirmations
kept` with its reason, and the next pass tries again. Reason: a stale
confirmation is harmless, as a forced-start record is unique, so the clear
only keeps the record short. The clear is no reaction and not the pass's
one action (AR2).

AR15. **The marks the primary's report proves.** For a live SP, right
after AR6's timing of a grow and its record of metadata pages, and before
AR3's suppression — so at every `sp_level` — the pass sets two flags, each
in one write that raises `SpRev` once: `Group.created` on every group of
its slices, in `slice_id_list` order, meta groups before data groups, that
does not carry it and whose mirror the current primary's latest report
shows running (`model.MarkGroupsCreated`); and `Slice.store_created` on
every slice that does not carry it and whose store row reads
`RES_STATUS_OK` with its typed fields (`model.MarkStoresCreated`). Each
write logs `groups created` or `stores created` with the groups or the
slices, the primary, the revision of its report, how many it set and the
revision the op's STM committed; a write that fails logs `groups created
kept` or `stores created kept` with its reason, and the next pass tries
again. A ref the op finds gone is skipped. Reasons: a mirror runs, and a
store reports its fields, only once it was created, and a group or slice id
is never used again, so a report of any revision proves it; and the flags
ride to every cntlr in the slice's record, so neither is made again over
data (`architecture.md`, [D21]). A record that does not carry a flag
reads false, and no other write sets it. The groups' write can touch every
slice of a pool in one transaction, the widest etcd request the worker
makes (Constants this document owns).

Right after, the pass writes the UUID the primary's running mirrors give
each leg's slot (`grp_id_to_mirror_info`'s slots) into the leg's record
(`Leg.uuid`), for every leg of the pool's groups and every new leg of its
repairs and migrations whose record holds another, in STMs of at most
`LowerRecordsPerTxn` records each (`model.SetLegUuids`, MD6), each STM
that writes raising `SpRev` once, so every request carries it. Reason: the
primary finds by it a slot whose leg bdev is gone, and a new primary or a
restarted agent has it only from the record. The call logs `leg uuids set`
with the count and the revision its last STM committed, or `leg uuids
kept` with its reason, the STMs before a failed one staying committed, and
the next pass tries again.

None of these writes is a reaction or the pass's one action (AR2); like
every bump, theirs hold the gates that ask for a report of an observation at
the snapshot's revision — AR6's withdrawal of a stuck grow, AR8's gate on
the group's mirror, AR11's move to ABORTED — until the primary reports at
the new one.

AR16. **The scrub schedule.** For a live SP whose mirrors have more than
one leg, in a cluster whose `scrub_conf.interval_days` is not zero, right
after AR4's write of the clocks and RW22's end of a handover whose old
primary does not answer — so only where reactions run (AR3), since a scrub
needs the mirrors running — the pass edits the scrub schedule
(`Group.scrub`) of the groups of its slices, in `slice_id_list` order, meta
groups before data groups, in one `model.UpdateScrubs`, which raises
`SpRev` once when it applies an edit; every edit keeps the group's
`done_epoch` but the end of a done request, and its `bound_epoch` but an
end, which sets or clears it:

1. a group whose request (`request_epoch`) the current primary's reading
   names done — the running mirror's scrub `done_epoch` equal to the
   request — or whose request has stood `ScrubRequestBound` or longer, has
   the request ended and its next time (`next_epoch`) set one interval
   ahead of now, save a request that ends at the bound while no scrub
   suits the group (step 3's test), whose group's time is set to now,
   unless the group's last end at the bound was such an end (its time and
   its `bound_epoch` equal), which waits the interval; the end of a done
   request records now as the group's `done_epoch` and clears its
   `bound_epoch`, while the end of a request that stood the bound records
   now as its `bound_epoch`; any other group whose request stands while it
   does not suit a scrub by its record (step 3's first test) has the
   request withdrawn and its time kept, so it is asked for again once it
   suits;
2. a group never scheduled — no `next_epoch` and no request — gets its
   first time: half an interval ahead of now plus a share of one interval
   drawn from the group's id, so a new pool's groups spread over half an
   interval to one and a half, and a worker that takes the pool over draws
   the same;
3. while no request stands in the pool after step 1, the group whose time
   is the earliest of those at or before now that a scrub suits is asked
   for one: its request is now, its time kept. A scrub suits a group with
   more than one leg, no repair, no migration, no forced-start mark and no
   operator-in-charge flag (its record), whose mirror row in the primary's
   latest report reads `RES_STATUS_OK`, its mirror running with every leg
   of its `leg_list` in a healthy slot. A group whose last request ended at
   the bound, its scrub not having reached its end, waits for its time as
   any other: one interval when a scrub still suited the group as the
   request ended; when none did, its time is that end (step 1), so it is
   asked for once a scrub suits it, no request stands and no group due
   earlier waits; once only, as a second such end in a row waits the
   interval. Reason: a scrub that did not end in `ScrubRequestBound` does
   not end sooner for being asked again at once, and a group asked again
   ahead of its time would take the pool's one request pass after pass, the
   other groups getting a scrub only in the one pass between. A request
   that ends at the bound while no scrub suits the group is not taken for
   such a scrub: the pass reads no mirror a scrub could be asked on — a
   degraded mirror, a row other than `RES_STATUS_OK`, as an unreachable
   primary's (HL7), or no report of the primary — so the request says
   little of how long the group's scrub takes, and the group takes its
   turn by its time all the same.

Each edit carries the schedule the snapshot read, and the op applies it
only while the group still holds it, and a new request only while no group
of the SP's slices carries one, the call's other edits applied; so two
owners of the SP (VW7) never both end a scrub, and never have two requests
standing (MD6). A write that applies an edit logs `scrubs scheduled` with
the groups the pass planned to end or withdraw a request of, to stamp and
to ask for, the primary, the revision of its report, how many edits the op
applied and the revision its STM committed; a write that fails logs `scrubs
kept` with its reason, and the next pass tries again. In the same step, for
any pool where reactions run, the pass logs `scrub mismatches` at Warn for
each group whose running mirror's reading counts regions whose legs a scrub
found to differ (`mismatches`), with the regions the reading lists, the
primary and its report's revision, once per change of that count; a count
back at zero logs nothing. The count is no health verdict and names no
damage by itself, as it includes regions whose legs differ only in space
the store never wrote (`architecture.md`, The scrub), so the pass sets no
health epoch and starts no reaction from it. Reasons: the scrub compares a
group's legs and reports what differs, and repairs nothing
(`architecture.md`, The scrub), so the record and the status read are how
the operator learns of a mismatch; one scrub at a time per SP bounds the
load, since a scrub reads every leg of a group through the primary; a group
in a repair, a migration or a forced start is in the middle of another
copy. The bound ends a request the primary never reports done, so one group
cannot stop the schedule of its SP. The write is no reaction and not the
pass's one action (AR2); like every bump, its `SpRev` bump holds the gates
that ask for a report at the snapshot's revision until the primary reports
at the new one.

AR17. **Repair waits.** For a live SP, right after AR18 and before AR3's
suppression — so at every `sp_level` — the pass logs `repair waits` for
each repair of `repair_name_list`, an operator's or the worker's own, at
any stage, that the pass did not move (AR11), when the current primary's
latest report says why it holds the repair back, naming the repair, its
stage, the text as `waits`, the primary and the revision of its report. The
text is nothing while the repair's verdict says started; else the
verdict's refusal of the new leg's add when it carries one; else, while
the report holds no verdict for the repair, which the primary gives only
while the group's mirror runs, the group's mirror row when it reads other
than `RES_STATUS_OK`, with its status and details. The text is
`model.RepairWaitReason`'s, which the gateway's status read lists for the
repair too (`architecture.md`, Clusters). The record is written once per
change of the repair's `rep_id`, its stage or the text: the coordinator
keeps the last record per repair name in memory, through passes that find
no text and passes with no report of the primary, which log nothing, so a
text that alternates with none is logged once; it drops the record of a
repair the pass moved or the snapshot does not hold. The memory decides
nothing and lives with the coordinator, so a restart or a handoff logs each
wait once more. Reason: a repair that waits changes nothing in etcd, so
without the record the operator cannot tell why it does not move, and a
record per pass would fill the log through a long wait. Nothing moves, and
no op runs; the record is no reaction and not the pass's one action (AR2).

AR18. **Legs held by lineage.** For a live SP, right after AR11's stage
moves and before AR3's suppression — so at every `sp_level` — the pass logs
`legs held by lineage` at Warn, one record per leg, for the legs the
current primary's latest report names held by the lineage rule
(`CntlrInfo.held_leg_list`: a leg whose superblock carries a forced start's
record that no confirmation of its group names), each with its group, the
forced record's term and generation, the primary and the revision of its
report, once per change of the set of held legs; a set that empties logs
nothing. The coordinator keeps the last set in memory, so a restart or a
handoff logs a standing set once more. Nothing moves, and no op runs.
Reason: the group runs without the leg while it is held and no reaction
cures it, since leg repair never repairs a held leg (AR8), so the record is
how the operator reads that a confirmation of the leg's wipe (the
gateway's `ConfirmLegWipe`) is wanted, or that the leg is to be left as it
is (`architecture.md`, Repair). The record is no reaction and not the
pass's one action (AR2).

### The sp drain

`DeleteStoragePool` does not tear an SP down. It LATCHES it — `deleting`
true plus one `BumpSpRev`, nothing else (`architecture.md`, Storage pools;
`gateway.md`, Storage pools and GrowSlice) — and the sp coordinator takes
it apart in steps whose size is a constant. A one-shot teardown is
unbounded in the DN dimension, and `GrowSlice` lets a slice's data list
grow to its pool's `max_data_groups` (`architecture.md`, GrowSlice), so no
single transaction could ever be proven legal.

SPD1. **The widest group shape is a named constant.** `MaxLegCntPerGrp`,
the most legs a group of a pool has (`architecture.md`, Cardinality
limits), is CITED by the validations of a pool's leg count and by every
transaction budget a group's legs widen — the SPD14 tripwires and
`CreateStoragePool`'s (`gateway.md`, Constants this document owns) — so
widening the shape fails a test instead of a deployment.

SPD2. **Load and refuse, never skip.** Each drain op loads the `SpConf`
inside its OWN STM and returns an `ErrPrecondition` — never a silent skip —
when the `SpConf` is missing, the `sp_id` changed, or `deleting` is false.
It is the inverse of `loadSpConfForOp`'s "sp deleting" refusal: normal ops
require the flag CLEAR, drain ops require it SET, and both share the
load-and-refuse structure. A reconcile loop that reads absence as
permission is how the wrong thing gets destroyed: an `SpConf` that is gone,
or whose `sp_id` moved because the name was deleted and re-created,
describes a DIFFERENT storage pool. (`sp_level` is deliberately not among
the three: SPD6.)

SPD3. **The repeat delete is a no-op.** `DeleteStoragePool` latches the pool
as `gateway.md`, Storage pools and GrowSlice, describes, a repeat delete
writing and bumping nothing; the drain starts from that latch.

SPD4. **The check and the latch are atomic.** The emptiness check and the
`deleting` put share one STM, and once latched the SP refuses every other
mutator, as `gateway.md`, Storage pools and GrowSlice, describes — so no new
child can appear after the check, ever.

SPD5. **The latch is one-way.** No code path in any component writes
`deleting` false on an existing SP — there is no undelete (`gateway.md`,
Storage pools and GrowSlice) — which is what makes SPD8's derivation total:
a latched SP has exactly one future.

SPD6. **Entry and cadence.** AR3 splits: a pass over an SP with `deleting`
true runs at most ONE drain step and no reaction, and none of the steps that
follow the pass's gates — no stage move (AR11), no clear (AR13), no mark
(AR15), no scrub schedule (AR16), no record of a repair that waits (AR17)
or of a held leg (AR18), no timing of a grow (AR6) — regardless of
`sp_level` suppression — "at most", because the gates ahead of the branch
still apply: a pass whose load (AR1) failed, or whose cluster conf is
missing or unusable, runs nothing at all and retries on the next tick. (The
SP's OWN gates, its records and its `bdev_conf` (AR1), are deliberately NOT
among them: the drain reads no geometry and judges the lost keys it needs
itself (SPD12), and gating it there would make an SP whose stored geometry
cannot be read permanently undeletable, the latch being one-way.) The FIRST
step comes from the ordinary `cntlr_interval` pass — the latch's `SpRev`
bump reaches the coordinator as a desired change, which drives the
fan-out, not the pass. After that a committed step ends in `BumpSpRev`
(except the last), and once its call succeeds the step itself, not that
bump, wakes the coordinator for the next step at once, so the drain is its
own tick. That wake-up loads the SP afresh and runs the drain step alone,
behind the same gates as the pass's drain branch: a failed load, or a
cluster conf missing or unusable, runs nothing and leaves the drain to the
next pass. It evaluates no reaction and re-seeds no health memo, because a
drain step calls no agent (SPD13) and both stay the `cntlr_interval` pass's
(AR1, HL3). A step that removed nothing does not wake it, and is picked up
by the next pass instead. A FAILED step whose transaction did not commit
changes nothing, bumps nothing and is retried on the next tick, forever
(RW12, no backoff): there is no terminal-failure state, because a delete
that gave up would only strand garbage. A step whose call fails after etcd
applied its transaction logs `sp drain failed` all the same, posts no
wake-up and is not retried as such: the next tick derives its step from the
freshly loaded `SpConf` (SPD8), which already holds the commit, and after
the last step there is no next tick (SPD12). Progress is already visible
through `GetStoragePool` — `deleting` true and a shrinking inventory — so
no status field and no progress key is added.

SPD7. **Fan-out tolerance.** The drain's first step leaves an SP with NO
cntlr, a shape `CreateStoragePool` can never produce. `buildCntlrPlans`
yields an empty plan set for it, and the fan-out hands no side a request:
every side child stays IDLE (RW14: stopped, none started, and no
re-resolution armed, since nothing is unresolved) with an `sp sides idle`
record whose reason is "no cntlr". No cntlr will ever attach a side of
such a pool, and a request with no fence, which RW15 sends while a pool has
no primary, would only keep each side exported for nothing. (An SP that
merely has no PRIMARY among cntlrs that do exist keeps RW15's documented
behaviour.) The sides are removed by each DN agent's own sweep as the
batches empty the DN pointer lists, not through these children.

SPD8. **Step selection.** The step's phase comes from the freshly loaded
`SpConf` ALONE, and the first match wins:

1. `cntlr_id_list` non-empty: **D1** `DrainSpCntlrs`;
2. else `repair_name_list` non-empty: one repair batch, `DrainSpRepairs`
   on `SpDrainRepairBatch` of the same load (SPD15);
3. else `migr_name_list` non-empty: one migration batch,
   `DrainSpMigrations` (SPD16);
4. else `slice_id_list` non-empty: **D2** `DrainSpSlice` on the LOWEST
   listed slice id;
5. else **D3** `FinishSpDelete`.

A latched SP may hold migrations: `DeleteStoragePool` latches a pool
whatever its `migr_name_list` holds, and the migration batch deletes them
(SPD16). Nothing is remembered between steps and
there is no progress key — it would be a second copy of the truth that can
disagree with the first — so crash, restart and shard handoff all resume
through this same derivation. The accepted transient two-owner overlap
(VW7) is safe for the usual reason: both owners run the same guarded op
against whatever remains, the loser's STM fails its compares, and a step is
an idempotent "pop what is still there".

SPD9. **D1 — cntlrs first.** Every cntlr in one transaction, BEFORE any
slice work, deliberately inverting the naive slices-first order: the
primary stacks the WHOLE SP on its CN, every cntlr's CN reserves the SP's
size, and the coordinator keeps syncing during the drain, so slices-first
would pull groups out from under the primary's concats on every batch,
their rows reading error while the DN export teardown goes on beneath
them, for stacks nothing will ever use. Cntlrs-first tears the primary's stack down exactly once through
the pointer diff and frees every CN's capacity at once; the remainder is
pure DN accounting. It skips `DeleteCntlr`'s
disabled-first and non-primary preconditions, which exist to protect host
IO and discovery: a latched SP has an empty `nqn_list`, hence no
subsystems, no `CdcEntry` keys and no host paths.

SPD15. **The repair batches.** A pool's repairs go before its slices: a
side is given back by its group's `ext_cnt`, which D2's pop takes away. They
go in batches, `DrainSpRepairs` (MD6), of at most `MaxDelRepPerTxn` repairs
of ONE slice, the one that holds their groups, taken in `repair_name_list`
order from the slice of the first listed one (`SpDrainRepairBatch`,
exported so that every caller derives one batch the same way). One slice
per batch, so that a batch reads and writes one slice record, as a D2
batch touches one slice (SPD10). A batch gives back the side of every new
leg, since the pool is going away, clears its group's link to the repair,
deletes the key with its entry in the pool's list in the same transaction,
and bumps `SpRev`. The order is a precondition, as D2 makes D1's one: a
repair batch refuses while cntlrs remain, D2 while repairs remain, and D3
while any list it guards holds an entry (SPD12). A name the pool no
longer lists is skipped, as for D2's slice, since another owner's batch
removed it.

SPD16. **The migration batch.** A latched pool's migrations go after its
repairs and before its slices, every one in ONE batch,
`DrainSpMigrations` (MD6): the first `MaxMigrCntPerSp` names of
`migr_name_list`, which is every one, since no pool lists more. A
migration goes in any state, COPYING, WHOLE or ABORTED: the pool is going
away, and a migration whose group's mirror cannot run never becomes WHOLE
or ABORTED, so a delete that waited for either would strand the pool. The
batch gives back the side of every migration's new leg by its group's
`ext_cnt`, which it finds by a walk of the slices for the moved side, and
deletes the key with its entry in the pool's list in the same transaction,
bumping `SpRev`. It writes no slice: no group field names a migration, and
a mark of the new leg goes with its group in D2, as the old leg's side
does, so every side of a pool with a WHOLE migration is released exactly
once. The order is a precondition, as for SPD15: the batch refuses while
cntlrs remain, so no cntlr's request ever shows a group whose migration
vanished; D2 refuses while migrations remain, since a new side goes back
by its group's `ext_cnt`, which the pop takes away; and D3 refuses while
one remains (SPD12). An empty list is nothing to do, so a step from a
snapshot one step behind writes nothing. The new side leaves its disk node
through that node's sweep, as a drained repair's does (SPD13).

SPD10. **D2 — one slice batch.** Up to `MaxDelGrpPerTxn` groups of ONE
slice, popped from the TAIL of `data_grp_list` first and then, if budget
remains, from the tail of `meta_grp_list`. A batch MUST NOT touch a second
slice even when the first has fewer groups left than the budget.
Tail-popping is not a detail: a group's position in its list is its place
in the slice's concat, so no surviving group is ever renumbered.

SPD11. **D2's slice-final half**, the same batch as SPD10's and never a
step of its own. The batch that empties a slice deletes the `Slice` key AND
its `slice_id_list` entry in the same transaction — there is no "empty
slice" intermediate state. A dangling id would not break `model.LoadSp`,
which reports the missing key in `Missing` and succeeds (MD3), but it would
stop the drain's next slice step, D2, with `slice not found` (SPD10; a lost
sub-object key wedges the drain, below) and fail the gateway's
`GetStoragePool` with `ABORTED`, and every load would report it.

SPD12. **D3 — the final keys.** `SpConf`, `SpName`, `SpRev` and `gateway.md`
GW12's deletion half on `SpGlobal`, guarded on the cntlr, repair, migration
and slice lists all being empty so an owner one step behind cannot skip to
the end.
It is the one drain STM that does NOT bump `SpRev`: it deletes the key,
which is already the shard worker's stop signal, so the drain terminates
itself in the transaction that finishes the job. The step runs under a
context that the coordinator's stop does not cancel, bounded by
`etcdutil`'s own budget (EU5): the stop its own delete brings (SW3) can come
before the commit's reply has reached the step, and a stop lets a call in
flight finish (RW11), so that stop never turns a committed step into an
`sp drain failed`. The step's time limit or a lost connection still can end
the call after etcd applied the commit; the record then says `sp drain
failed` for a pool whose keys are gone, and the step is not run again,
since its own delete has stopped the pool's coordinator (SW3), so no `sp
drained` follows (SPD6). After the commit the name is reusable.

**A lost sub-object key wedges the drain, deliberately.** D1 refuses when a
listed `Cntlr` key is absent, and when a listed `Slice` key is, since it
sums the pool's footprint from every slice before it reads a cntlr; D2 when
a listed `Slice` key is, which it reaches only once the pool has no cntlr
left; the SPD15 batches when a listed `Repair` key is, or the slice it
names, or its group there; and the SPD16 batch when a listed `Migration`
key is, or a listed `Slice` key its walk reaches, or no group holds its
moved side; each is the record that says which node reserved what, so
without it the release cannot be made exact, and a drain that carried on
would under-credit a node silently and for ever. The opposite call is made
for a missing `DnConf` or `CnConf`: those are the RECEIVING ledger, there
is nothing left to credit, and skipping keeps the SP deletable
(`releaseCn`'s stance). The cost of the refusal is that such an SP stays
latched — the latch is one-way (SPD5) and nothing else removes the keys —
so the drain names the missing key on every tick in `sp drain failed` —
the first step's refusal names the lost cntlr's or slice's id in its
reason (`cntlr N not found`, `slice N not found`), and a later step's names
the lost record's kind, the record carrying `slice_id` where the step
drains a slice — and an operator restores it by hand — a raw etcd put of
the `Cntlr`, `Slice`, `Repair` or `Migration` record — to let it finish.
That is a louder and more recoverable state than a silent ledger drift,
which is why it is the direction chosen.

SPD13. **Asynchrony.** No drain STM waits on, calls or verifies any agent.
Etcd emptiness MAY outrun physical teardown — an agent that is down keeps
its stale stacks until its next syncup. What makes that safe is that each
agent derives what to REMOVE by enumerating what its node actually holds
and subtracting what the desired state wants (`architecture.md`, Teardown
by sweep): an SP whose keys this drain deleted leaves the pointer lists,
and the next `SyncupCn` or `SyncupDn` sweeps its objects away by name, with
no plan, no list and no memory of the drain needed at either end — a
removal that does not succeed is reported as `ReplyCodeLeftover` and
retried on every round (RW4 step 5) instead of being forgotten. This is
the system's existing convergence contract, not new risk.

**Budget consistency.** Partial teardown is a real, observable state, and
what a single transaction would protect is not atomicity but AGREEMENT: DN
and CN budgets must never disagree with the keys that describe them. Every
batch releases budget in the SAME transaction that shrinks the describing
key, so at every commit boundary the keys and the budgets agree exactly.

**Transaction budget.** etcd caps a transaction at the largest of its
compare, success and failure counts, and `etcdutil`'s serializable-snapshot
STM compares every key it READ *and* every key it WROTE, so the compare
count is what binds. Per D2 batch the compares are a constant few for the
SP's own keys plus a constant few per distinct DN the batch touches, and
that DN count is bounded by `MaxDelGrpPerTxn` groups of at most
`MaxLegCntPerGrp` legs each: D2 runs only once the pool's repairs are gone
(SPD15), so a popped group gives back the sides of its legs alone, one side
per leg. An SPD15 batch costs a constant few for the SP's own keys and its
slice, plus, per repair, its key read and deleted and its one side's DN, at
most `MaxDelRepPerTxn` of them: a repair has one new leg of one side. The
SPD16 batch costs a constant few for the SP's own keys, every slice read
once at most by the walk that finds the moved sides, plus, per migration,
its key read and deleted and its one side's DN, at most `MaxMigrCntPerSp`
of them. D1, D3 and the latch are trivially legal. SPD14 is the tripwire
pair that keeps it so. The D2 batch is one of the bounded transactions
above etcd's default cap — the SPD15 batch and the created flip's
transaction (RW19) are others, and so is the cntlr replacement's (MD6) save
for the pools that clone from the pool's transfers, four compares each,
which nothing caps (`architecture.md`, Known limits), while the SPD16 batch
fits that cap — and not the one `EtcdMaxTxnOps` is sized by: that is
`CreateStoragePool`'s widest shape (`gateway.md`, Constants this document
owns).

SPD14. **Tripwires.** The budget of SPD13 is kept legal by a pair of tests:
an arithmetic assertion over the NAMED constants, and a maximum-shape batch
committed against a real etcd started with `--max-txn-ops` at
`EtcdMaxTxnOps`, for D2, for the SPD15 batch and for the SPD16 batch, so
a widening of `MaxDelGrpPerTxn`, `MaxLegCntPerGrp`, `MaxDelRepPerTxn`,
`MaxMigrCntPerSp` or `MaxSliceCntPerSp` that would overrun the budget fails
a test instead of a deployment (SPD1).

### The clone drain

The clone drain is the sp drain's sibling. `DeleteClone` does not sweep a
clone's bitmap chunks. It LATCHES the clone — `deleting` true, the
destination namespaces resumed, one `BumpSpRev` (`architecture.md`, Clones;
`gateway.md`, Clones) — as the sp coordinator latches it itself once the
primary's report shows the clone detached from its source (CLD13); the
latched clone stays in the cntlrs' requests until its record goes or its
volume is deleted (CLD5), and once the primary reports its volume detached
from the source, or once that volume is deleted (CLD14), the sp
coordinator removes the chunk keys in batches of a constant size and then
the clone itself. A sweep of the whole rectangle of chunk keys in one
transaction would grow with the slice and chunk ceilings, which can still
grow; a batch is a constant number of ops whatever they become. A clone
holds no side and charges no node, so no step of its drain touches a disk
node's or a controller node's record.

CLD1. **Live-clone gate.** The gateway refuses every mutation of a deleting
clone but `DeleteClone` itself, as `gateway.md`, Clones, describes; CLD9's
emptiness guard rests on the append half of that gate, since after the latch
no chunk key can ever appear again.

CLD2. **Load and refuse, never skip.** Each drain op loads the `SpConf` and
the `Clone` inside its OWN STM and returns an `ErrPrecondition` when the SP
is missing, its `sp_id` changed, the SP is itself `deleting`, the `Clone`
is missing, its `clone_id` changed, or the `Clone`'s `deleting` is false.
It is SPD2's shape verbatim and inverted the same way: normal clone RPCs
(CLD1) require the flag CLEAR, drain ops require it SET. The SP-deleting
arm cannot fire — `DeleteStoragePool` needs an empty `clone_name_list` and
a draining clone keeps its name there — and is guarded anyway, so the two
drains can never run on one SP at once.

CLD3. **The repeat delete is a no-op, checked in PHASE 1.** `DeleteClone` on
a clone whose `deleting` is already true writes nothing, bumps nothing and
calls no agent, the check sitting ahead of the hydration check because a
clone latched with force reports no detach until the primary has detached
its volume, and its record goes soon after (CLD14), as `gateway.md`,
Clones, describes.

CLD4. **The latch, and what it does not remove.** `DeleteClone` latches the
clone — the destination namespaces resumed, `deleting` true written into
the `Clone` record, whose key the latch rewrites and does not delete, one
`SpRev` bump, and no chunk key and no `clone_name_list` entry touched — as
`gateway.md`, Clones, describes, through `model.LatchClone`, the body
CLD13's latch stages too; the drain starts from that latch, and the
surviving name is what CLD9 removes last (SPD11, the sp drain's slice-final
rule, applying verbatim). A forced delete of a clone whose copy is not
whole has the primary detach the destination's volume from the source
without the final check: the volume keeps the clusters copied and reads
zeros in the others (`architecture.md`, Clones; `cnagent.md` CN52).

CLD6. **The latch is one-way** — SPD5 scoped to a clone: no code path in any
component writes `deleting` false on an existing `Clone`, so the latch of
`gateway.md`, Clones, is a point of no return across restarts of every
component, and CLD9's emptiness argument, CLD1 and CLD3 all rest on a flag
that never clears.

CLD5. **The request carries the latch; the primary detaches.** From the
first post-latch fan-out a deleting clone stays in every cntlr's
`clone_list` with its `deleting` set, at every `sp_level`, for as long as
the pool holds its destination thin device or a load lacks a thin device
`td_name_list` names (RW16), and it is in no chunk-push plan of the
primary (BM4 targets). The primary's cn agent stops its hydration, detaches
its volume from the source with no final check, drops its views and its
clone-source controller and reports it `detached` (`cnagent.md` CN52); its
chunk files go once the final STM takes the clone out of the request, when
a converge forgets the clones its request no longer names (CLD9;
`cnagent.md` CN52). A deleting clone whose destination the pool does not
hold is out of every request at once, and the sweep removes the volume
and the clone's objects with it. Level suppression is distinct: it keeps a
clone in every cntlr's request and only stops what the level does not
build (`architecture.md`, SpLevel). No syncup sent after the latch has
reached the primary's child submits a push of the clone; the latch
reaches it when the RW14 sides-first hold the latch's fan-out lands in
releases the cntlrs. Until then that child drives the pre-latch plan,
whose clones still carry the clone's chunks, and a `SyncupCntlr` reply can
submit a push from it (a leftover reply re-syncs every round, RW4 step 5)
— one still running when the latch arrives among them, since a syncup
reads its plan before the call and keeps it for the reply — while a pass,
or the drain's wake-up (CLD7), may already run CLD8 batches once the
primary has reported the detach (CLD14); a push already submitted also
runs on after the hand-over. Such a push can find a chunk key a batch
deleted and end with `bitmap push failed` (BM6), which is harmless: the
clone is going away.

CLD7. **Cadence and step selection.** The drain runs ALONGSIDE the normal
reaction pass, not instead of it — this is the deliberate deviation from
SPD6, whose latched SP runs only drain steps: here the SP is healthy and
its other children must keep converging. Each pass runs at most one step
per deleting clone, bounded by `MaxCloneCntPerSp`, in `clone_name_list`
order, and only for a deleting clone the primary reports detached or
whose thin device the pool does not hold (CLD14); the steps run ahead of
EVERY gate of the pass — the cluster-conf cache lookup,
`ValidateClusterConf`, the SP's own records and `bdev_conf` gates (AR1)
and AR3's suppression — because none of them applies. A batch
whose call succeeds also wakes the coordinator at once (CLD12), and that
wake-up runs these steps alone: it loads the SP afresh and runs at most one
step per deleting clone, in the same order and with no gate in front of
them, and it evaluates no reaction and re-seeds no health memo, because a
batch calls no agent (CLD10) and a pass would evaluate every reaction again
for each batch; the reactions and the health memos keep their
`cntlr_interval` pass (AR1, HL3). A doomed clone drains at any `sp_level`;
the drain reads no geometry, and neither its batches nor its final step
read a cluster conf; and a gate that could stop it would strand a latched
clone permanently, the latch being one-way. The derivation, from the
snapshot of the pass or of the wake-up's load alone: surviving chunk keys
in the state's `CloneBmIdx` mean one batch on the LOWEST `MaxDelBmPerTxn`
of them in `(src_slice_idx, bm_idx)` order; none means the final STM. No
other state is consulted — not the `Clone` record, not the rectangle, not a
progress key — so crash, restart and handoff all resume through it.
Ascending order is free to choose (chunk keys are independent and
self-positioning, unlike the sp drain's tail-pop) and is picked for
determinism.

CLD8. **The batch.** Deletes ONLY keys named by the caller's keys-only
snapshot scan, at most `MaxDelBmPerTxn` of them, each delete an idempotent
pop; refuses a larger batch, so a caller that handed over its whole scan
could not silently rebuild the unbounded sweep. It MUST NOT rewrite the
`Clone` record, and it neither reads nor bumps `SpRev`. No bump, because
no request carries a clone's chunks and the latch took the clone out of
the primary's chunk pushes (CLD5): a bump would re-send the SP's whole
desired state to every side and cntlr for deletes no agent reads. No
read, because CLD2's load of the `SpConf` already refuses an SP that is
gone, the sp drain's final step deleting the `SpConf` and the `SpRev` in
one transaction (SPD12). A batch whose call succeeds wakes the drain for
its next step itself, not through a bump (CLD7, CLD12). Physical effect:
none. The CN drops its local chunk files once the final STM takes the
clone out of its request (CLD5), agents never read etcd, and a push of the
clone that reads a chunk key a batch deleted ends there, harmlessly
(CLD5).

CLD9. **The final STM.** Delete the `Clone` key, put the `SpConf` with the
name removed from `clone_name_list`, `BumpSpRev` — the two removals
together and never separately — and, when the clone copies from a transfer
of another pool of the cluster, bump that source pool's `SpRev` too
(`model.FinishCloneDelete`, MD6): the source pool's requests derive each
transfer's clone-source hosts from the clones of every pool that copies
from it (RW16), so the bump is how its coordinator learns that the
transfer admits this pool's cntlrs no more. No node record is touched: a
clone holds no side and charges no node. It is invoked only when the
derivation's scan found zero surviving chunk keys, and that emptiness is
stable even though an STM cannot range: after the latch commits no chunk
key can ever appear again (CLD1 refuses an append inside an STM that reads
the `Clone`, and an append that read the `Clone` BEFORE the latch fails its
compare because the latch rewrote that key), and batches only delete.
Unlike the sp drain's D3 this BUMPS `SpRev`: the SP outlives the clone, so
the bump is every mutator's normal epilogue rather than a stop-signal
deletion.

CLD10. **Asynchrony and retry.** No drain STM calls or verifies any
agent: the steps wait for the primary's report of the detach (CLD14),
which the coordinator holds from its own children, and the STMs then run
on etcd alone; etcd emptiness MAY outrun the removal of the clone's chunk
files, and a CN that is down keeps its stale objects until its next
syncup, which removes them because the clone is out of the request and not
because anything recorded that it should be. A failed step whose
transaction did not commit changes nothing, bumps nothing and is run again
by the next pass or wake-up that runs the drain (CLD7), forever and with no
backoff (RW12), as for the sp drain (SPD6). A step whose call fails after
etcd applied its transaction logs `clone drain failed` all the same, posts
no wake-up and is not retried as such: the next step is derived afresh
(CLD7) from chunk keys that hold none of the batch's, and a final STM that
committed took the clone's name out of `clone_name_list`, so no step runs
for that clone again and no `clone drained` follows. `GetClone` shows
exactly two states of a deleting clone — `deleting` true, then
`NOT_FOUND` — accepted deliberately, since even a maximum-shape drain is a
handful of sub-second transactions once its steps are due (CLD14): its
batches and the final STM (CLD12). The wait for the detach before them
shows in the clone's row of the gateway's status read (`architecture.md`,
Clusters), not in `GetClone`.

CLD12. **Termination and the revision contract.** The latch and the final
STM each end in `BumpSpRev` with their own op tag; a batch bumps nothing
(CLD8), and neither does a repeat delete or a step whose transaction did
not commit; outside the drain, CLD15's record of the clone's start bumps
once more in a clone's life. The drain's start rests on the primary's
report of the detach or on the delete of the clone's volume (CLD14); from
there termination is structural: no committed batch can ever ADD a
chunk key (CLD1 closed the only writer), the set is finite, the final STM
removes the clone, and a pass or a wake-up that finds no deleting clone
due runs no drain step, so the drain commits and bumps nothing (that
pass's own reactions are unaffected, CLD7) — under one owner, one bump of
the pool for the latch and one for the final STM per deleted clone,
whatever its batch count. Note the shrink is a property of the SET, not of
each batch: the loser of an accepted two-owner overlap commits a batch of
keys the winner already popped, so ITS batch shrinks nothing — and still
terminates, because its next step re-scans, sees the winner's deletes and
moves on.
That is also why every batch whose call succeeds wakes the drain (CLD7)
whatever it removed, where the sp drain wakes only on progress (SPD6): that
guard would be dead code here, a batch reporting the size it was handed,
never a count of keys it found. The two bumps invalidate a client's stale
`gateway.md` GW6 token exactly as `ReplaceCntlr` does: correct, and not
new; a batch leaves a token as valid as it found it.

CLD11. **Transaction budget, and its tripwire pair.** The drain is
ledger-free, so one line per step. etcd caps a transaction at the largest
of its compare, success and failure counts, and `etcdutil`'s
serializable-snapshot STM compares every key it READ *and* every key it
WROTE, so a batch costs `MaxDelBmPerTxn` compares plus a constant few for
the `SpConf` and the `Clone` — the bound, and independent of every ceiling
constant. The final STM is a constant few: the `SpConf`, the `Clone` and
the pool's revision key, and the source pool's records its bump reads and
writes. A tripwire asserts each from the named constants, and a
maximum-shape drain of every chunk key a clone can hold is committed
against a real etcd, as SPD14 does for the sp drain. The latch is strictly
smaller than a sweep of the whole rectangle in one transaction, whether the
gateway or CLD13 stages it. A batch and the final STM also fit etcd's
DEFAULT cap, which asks no deployment change: the requirement is
`EtcdMaxTxnOps` for the transactions that do NOT fit it, such as
`CreateStoragePool`'s maximum shape, which is what that number is sized by
(`gateway.md`, Constants this document owns), and the sp drain's D2 and
repair batches (SPD13, SPD15).

CLD13. **The worker latches a clone the primary reports detached.** For a
live SP, right after CLD15's record of a clone's start and before AR3's
suppression — so at every `sp_level` — the pass walks the SP's clones in
`clone_name_list` order and latches each one that is not `deleting` and
whose typed state in the current primary's latest report
(`clone_id_to_clone_info`, the report AR1 takes) says it is detached from
its source (`detached`: every slice's lvol of the clone needs the source no
more), the proof the gateway's unforced `DeleteClone` asks
(`architecture.md`, Clones). Every clone is
latched so, with no flag. The op, `model.LatchCopiedClone`, loads the
`SpConf` and the `Clone`, refuses as CLD2 refuses a pool gone, changed or
`deleting` and a clone gone or carrying another `clone_id`, writes nothing
for a clone already `deleting` — the gateway's latch or another owner's
came first — and otherwise stages `model.LatchClone`, the latch
`DeleteClone` stages (CLD4): the destination's namespaces resumed,
`deleting` set, one `SpRev` bump. The report's revision is not checked: a
detach is never undone and a `clone_id` is never used again, so a report
that shows the clone of that id detached proves it at any later time, and
the op checks the id again. A primary that has reported nothing, and a
clone not shown detached, latch nothing and log nothing; a deleting clone
is the drain's (CLD7), whose first step comes on the next pass, the latch
posting no wake-up, and whose wait for the detach (CLD14) is over at once:
the report that latched it shows the detach. A latch logs `clone latched`,
naming the clone, the primary and the revision of its report, with the
revision its own STM committed; an op that refuses or fails logs `clone
latch skipped` with its reason, the op's own for a refusal (MD7), and the
next pass judges again; an op that finds the clone already `deleting` logs
nothing. No latch is the pass's one action (AR2). Reasons: a detached
clone's volume needs its source no more, while a clone record that stayed
would keep the source's transfer and its admission of the pool's cntlrs for
nothing; the resume rides the latch as CLD4's does, since the clone record
is the only record of why the destination's namespaces were suspended, and
a clone gone with them still suspended would leave them so with nothing to
say why; and the step only follows the primary's report, as AR11 and AR13
do.

CLD14. **A deleting clone's drain waits for its detach.** A step of a
deleting clone's drain (CLD7) runs only when the clone is out of the
requests — the pool does not hold its destination thin device, on a load
that holds every thin device `td_name_list` names (RW16) — or when the
pool's current primary, as the load of the pass or of the wake-up names
it, has a latest report (the one AR1 takes) whose `clone_id_to_clone_info`
reads the clone `detached`: its volume reads the source no more.
Otherwise the clone's record, its chunk keys and its name stay, and so do
the source's paths and the transfer's admission, which the record alone
keeps in the requests (RW16), and `DeleteTransfer`'s refusal
(`gateway.md`, Transfers). The report's revision is not compared, for
CLD13's reason. The wait holds at every `sp_level` and ahead of every gate
of the pass, as the drain does (CLD7). The primary detaches at every level
that keeps the stores (`cnagent.md` CN19), so at `SP_LEVEL_NO_STORE` and
above, with no primary or with no report, the clone waits for as long as
that lasts, and so does one whose volume opened without its source
(`cnagent.md` CN52); `DeleteThinDevice` of the clone's destination, which
the gateway accepts for a deleting clone (`architecture.md`, Thin devices),
ends the wait. A clone that waits gets no step in that pass or wake-up and
logs `clone drain waits` with its `clone_name`, `clone_id` and `reason` —
`no_report` for no primary, or a primary whose child has reported nothing
or still drives the standby plan, and `not_detached` for a report that
does not show the detach — once per change of its reason, as AR3's record,
through a memo of the coordinator that keeps the last reason of each clone
that waits, and only of the clones that wait. Reason: the clone
record is the one thing that keeps the source's paths and the transfer's
admission in the requests, so a drain that removed it before the detach
would leave the volume an esnap clone of a source no request names, whose
lvols a new primary opens without their source and which then serves
nothing.

CLD15. **The worker records a clone's start.** For a live SP, right before
CLD13's latch — so at every `sp_level` — the pass walks the SP's clones in
`clone_name_list` order, and for each one that is neither `deleting` nor
`parented` and whose typed state in the current primary's latest report
reads `parented` (every slice's lvol of the destination an esnap clone of
the clone's source) it runs `model.SetCloneParented`, which refuses as
CLD13's op refuses, writes nothing for a clone already `parented` or
`deleting`, and otherwise sets the clone's `parented`, one `SpRev` bump.
The flag is never cleared. The report's revision is not compared: the
fact is of that clone id, and nothing undoes it before a detach, which
needs the flag. A write logs `clone parented`, naming the clone, the
primary and the revision of its report, with the revision its own STM
committed; an op that refuses or fails logs `clone parented skipped` with
its reason, the op's own for a refusal (MD7), and the next pass judges
again; an op that finds the clone `parented` or `deleting` already logs
nothing. It is not the pass's one action (AR2). Reason: the primary sets
a parent only for a clone whose request carries neither the flag nor
`deleting`, and detaches only one whose request carries either
(`cnagent.md` CN14, CN52), so a slice whose lvol lists no external
snapshot is a detached one under `parented` and one never parented without
it, which no listing of the node tells apart and which a new primary or a
restarted agent decides from its request alone (`cnagent.md` CN18).

## Log records

The worker's records are JSON records under the rules of `log.md`, R1 to R13,
carrying a trace id: the one RW10 gives the unit of work that wrote the
record; or else the one RW10 gives the part of the incarnation that wrote
it for that part's life, so that one id groups, for example, every
heartbeat and registry scan record of an incarnation; or else, on a record
written outside every unit of work and every such part, CM4's startup trace
id, the one id with no seed prefix (CM6). Record names (the `msg` strings) are
normative — the worker suite parses them; what each record carries is the
code's. Two families are `log.md`'s and are not restated here:
the records `etcdutil` emits for every etcd read, write, range and watch event
(`log.md`, etcd), and the `syncup leftover` record RW5 emits (`log.md`,
Leftovers). The records of the client interceptors are `grpc.md`'s (L1 to
L6); an agent's log mirrors each as its server-side record under the same
`trace_id`, which on a `Check*` stream is the id the stream was opened under,
for every round, while a round's own id is the `trace_id` inside its request
(`grpc.md` T3).

**Lifecycle and membership.** `worker starting` and `worker stopping` mark
the process's start and its graceful stop (CM4, CM5, CM6);
`worker registered` the first successful put of a role (VW2);
`membership observed` every observed transition and `membership committed`
every commit that changes the effective membership (VW3, VW6);
`role under two workers`, at Warn, a role this worker serves with fewer than
two effective members (VW9); `shard owned`
and `shard released` the ownership diff, the owner being the logging worker
itself and a release logged after the join (VW9, SW5); `worker fenced`, at
Warn, the fence, its `reason` naming the cause as VW8 lists them and the
record naming the old and the new seed (VW8): the worker joins again alone,
after a sit-out for `agents_unreached`, but a fence means its heartbeat,
its watch or its registration failed, or it reached no agent, and its
shards went undriven for a while, which an operator must know of
(`log.md` R6); `worker reg watch restarting` a registry
watch that ended on an error or a compaction and is reopened with a rescan
(VW3, EU3).

**Revision workers.** `revision worker started` and
`revision worker stopped` mark the life of a per-object loop (SW3, RW11);
`rev watch restarting` a shard's revision watch that ended on an error or a
compaction and is reopened with a rescan (SW4);
`cluster conf watch restarting` the same for the process's one `ClusterConf`
watch (RW21); `cluster conf missing` the idle of a loop whose cluster is
absent from the cache, once per idle period (RW9); `invalid stored conf`, at
Error, a stored conf one of the conf gates refused, a record an SP's list
names but etcd lacks among them — a revision
worker's (RW9), the sp fan-out's (RW14) or the pass's (AR1), whose
cluster-conf gate a latched SP's drain wake-up applies too (SPD6) — once
per distinct error and never once per round; `syncup result` every
`Syncup*` reply or failure (RW5, RW10), and `syncup rejected` a rejecting
code, at Error for a stale revision, a stale term and a failed save (RW5);
`late observation` a round HL7
judges whose observation's age, counted from no earlier than the first
round after a pause, exceeds one interval, or whose reply carries no
answer time, too old or not, but for the leave HL7 gives the round right
after a `Syncup*` reply (HL7), the record telling a round whose reply
carries no observation from one that answers from an observation, at Debug
while the round is not stale, as a passing round's messages are, and at
Info once it is (`log.md` R6);
`agent starting` the starting answer of a DN's or a CN's loop that
begins a start series, within the start hold or past it, with the
agent's start time; `agent started` each round that ends a start, with
the time from the agent start its reply carries to its answer, by the
node's clock; and `agent restarted` a round whose reply carries another
agent start time than the loop's rounds last carried, with both; none of
the three on an sp child (HL8);
`dn free count disagrees`, at Error, the second compare in a row, each on
a round's new observation, that found a disk node's own free count other
than its record's, once until a compare agrees (RW13, RW23); `dn formatted`
a committed write of a disk node's formatted flag, and `dn formatted write
failed` one that did not commit, which the next report tries again (RW13).

**Health and the sp role.** `health changed` every HL1 or HL2 transition,
HL9's included, an `error_row` whose `res_name` is `SyncupCntlr refused`,
and HL10's, an `error_row` whose `res_name` is `term not served` and whose
`err_epoch` is the cntlr's `primary_epoch`, not the time of the observation,
judged against the memo HL3 re-seeds from the record — the correction of an
epoch another observer wrote or cleared included —, a clean one with the
reason `initial` while its monitor has written nothing yet and `recovered`
otherwise: every worker start, every rejoin after a self-fence (VW8) and
every shard handoff gives the objects concerned new monitors, whose first
clean verdict on a healthy object is no recovery, and HL3 writes it
whatever the record holds, so an `initial` can also clear an epoch another
observer or an earlier owner left;
`cntlr settled` the write of HL2's settle: at most once per acquisition of
the primary role, the re-enable of a primary counting as one and none when
the cntlr is demoted before it settles, plus a repeat for a plan loaded
before the write landed (HL2) or for a second owner in an overlap (VW7);
`health write failed`, at Error, a health write that did not commit, whose
transition or settle the next round tries again (RW12);
`flip applied` a committed provisioned flip, the repair flip's and the
migration flip's included, or a committed created flip, with its kind
(`provisioned`, `created`), naming the new `SpRev` — for a provisioned flip
the revision its own transaction wrote, never a later one, so a reply to
the first request that carries the change is never older than the record
(RW18, RW19); `sp flip failed` a flip whose STM did not commit, which a
later report tries again (RW18, RW19);
`sp links read failed` a failed read of the other pools' records that the
cntlr requests derive the clones' source paths and the transfers' hosts
from, which the coordinator retries on its own ticker (RW14, RW16);
`sp sides unsynced` the release of RW14's sides-first hold by its timer, one
record per hold and never per round, and expected in normal operation too:
for a new side whose first `SyncupSide` its disk node refused, at a hold
that waits for a side on a disk node that died too recently for its epoch
to be in the hold's load, or during the hold, at a hold whose fan-out
restarted a side while its old child was inside a `Syncup*` that outlasts
the hold (RW1, RW14), and at a hold that waits for a side whose child a new
owner's or a restarted worker's first fan-out starts, or a fan-out
restarts, and whose first round brings no `Syncup*`, its agent already
holding the revision, and so reports nothing (RW14, HL7); `sp demotion
unsynced` the end of RW22's demotion hold by its timer, one record per
demotion hold and never per round, and expected at every takeover whose old
primary does not report its demotion applied within the wait — always for
an old primary on a dead CN, or one cut off from the worker — at a planned
handover whose old primary does not report its release ended within
`HandoverReleaseTimeout`, and at a replacement of the primary, whose
deleted cntlr reports nothing (RW22); `sp
demotion clear failed` a clear of a demoted cntlr's `demoted_revision`, or
of a replacement's mark, at the end of that hold, or of the fence round
after it, that failed, with its error (RW22); `sp release phase moved` a
committed write of a planned handover's `release_phase`, and `sp release
phase write failed` one that did not commit, which a later report tries
again, or a later pass for the end of a handover whose old primary does
not answer (RW22); `sp handover ended unanswered`, at Warn, that end, its
phase written NONE once the new primary serves, naming the old cntlr, the
phase it left, the term, the new primary, the old cntlr's health epoch and
the revision its write committed (RW22); `sp fence round ended` the end of
RW24's fence round by its reports or its bound, one record per such end, with the round's term, the
count of the sides it waited for that had not confirmed, zero when the
reports ended it, the count of the sides it did not wait for as their
latest check round got no answer (`unanswered_cnt`), and the wait in
milliseconds, the round's cost in the failover's pause; a round a demotion
ends logs none (RW24); `sp fence relayed` a change of the confirmations the
primary's request relays, with the legs it names after it, the request sent
again at its revision (RW24); `standby passed over for its node's health
epoch` at Warn the standbys the failover's election passes over for their
controller node's health epoch, with the candidate (`cntlr_ids`,
`cand_cntlr_id`), once per change of that set and again after each applied
failover or handover (AR5); `standby reaches no leg` at Warn a standby two
of whose reports in a row both reach no leg of the same group, with those
groups (`cntlr_id`, `grp_ids`), once per change of that set, and `standby reaches
its legs again` at Info its end (AR5); `standby passed over for unreached
legs` at Warn the standbys the election passes over for more unreached legs
than its candidate's, with their counts and the candidate's (`cntlr_ids`,
`unreached_leg_cnts`, `new_cntlr_id`, `new_unreached_leg_cnt`), once per
change of that set and again after each applied failover or handover, and
`no standby passed over for unreached legs` at Info its end, naming the
standbys it held (AR5).

**Bitmap pushes.** `bitmap pushed` every push that got a reply, with the
agent's code (BM3); `bitmap push failed` a push that got none — the chunk
unreadable or gone, or the call failed — or, beside the `bitmap pushed` of a
non-zero code, the agent's own explanation of it (BM6). The failure record is
non-normative — it names no decision — and exists because a push with no
reply has no code to report and must not be logged as a `bitmap pushed` with
an invented zero.

**Reactions and drains.** `reaction suppressed` an SP whose passes take no
reaction, once per change of its reason, `sp_level` or `agents_unreached`
(AR3); `reaction applied` a reaction whose op call succeeded and `reaction
skipped` a reaction the pass does not take, with its reason (AR2; for AR8's
gate, the status of the group's mirror row it read, a mirror that does not
run, or a report older than the snapshot), at Warn when the reason holds
until an operator acts and at Info otherwise (`warnSkipReasons`; `log.md`
R6) — no failover can happen (`no candidate` and AR5's three refusals),
nothing is left to allocate or the pool cannot grow (`grp_list_full`, a CN
budget too short, no id left), a group with no copy or no other healthy leg
has a bad leg, or a leg the lineage rule holds is due (AR8, AR9), or the
primary refuses a repair's new leg (AR11) — and with the op's name as `op`
when a `model` op refused it (`ErrPrecondition`, MD7): one reason can come
from the pass's own check or from the op, and only the op's refusal always
ends the pass, save a refusal of AR8's drive step, the joined cancel and
create's included, which holds that repair's group alone — but a refusal of
that create other than a changed candidate lets the cancel run alone —, the
create's refusal under the group's `operator_in_charge` flag, which holds
that group alone, and a refusal of the end of a group's migration, which
holds that group alone (AR2, AR8); each record names its reaction's kind,
failover's being three, a takeover (`failover`), a planned handover
(`handover`) and a new term of the primary (`repromote`) (AR5), auto-grow's
two, a grow (`grow_data`) and the withdrawal of a stuck grow
(`grow_withdraw`) (AR6), the replacement's one (`replace_cntlr`, AR7), and
leg repair's six, its create, the three steps of its drive step and the
finish and the cancel of a migration (`migration_finish`,
`migration_cancel`, the cancel's kind also naming the delete of an aborted
one) (AR8), and the record of a try-to-abort also names its trigger, and
that of a cancel joined to the next create the disk nodes its scan avoided
(`avoided_addr_ports`); an op call that failed otherwise is also logged
`reaction skipped`, with its error, and its transaction may still have
committed, which the next pass reads from the stored state;
`repair waits` a repair the primary holds back, with its stage and the
text as `waits`, once per change of its `rep_id`, its stage or the text
(AR17); `legs held by lineage`, at Warn, one record per leg the primary
reports held by the lineage rule, with its group and the forced record's
term and generation, once per change of the set (AR18); `grow done` a grow
timed from the first pass that read its store past the mark to the pass
that read the store larger, with the slice, the kind, the two totals and
the seconds (AR6); `store metadata pages low`, at Warn, the slices whose
store's metadata pages in use reach the warning share, once per change of
that set (AR6);
`repair stage moved` a stage move whose call succeeded and `repair stage
skipped` a move AR11 finds due and does not make, with its reason, the
op's name as `op` when the op refused it, or its error, and a CREATED
repair's verdict that carries the primary's refusal of its new leg's add,
with `add_refused` and the refusal's text as `refusal`, at Warn, since the
repair waits for the operator, and the other reasons at Info (AR11);
`migration state moved` a migration's state move whose call succeeded and
`migration state kept` one whose call failed, with its reason (AR11);
`forced start cleared` a clear of a forced-start mark whose call wrote,
with the revision its own STM committed, `forced term recorded` a raise of
a group's forced term whose call wrote, with the group and the term, and
`forced start kept` a write AR13 finds due and does not make, with its
reason, the op's name as `op` when the op refused it, or its error (AR13); `lineage confirmations
cleared` and `lineage confirmations kept`, the same two for the clear of
the lineage confirmations, with their count (AR13);
`future health epochs lowered`, at Warn, a write of the pass's clock over
the pool's health epochs later than it, with how many records the pass
found, the largest step in seconds, how many epochs the write lowered and
the clock, and `future health epochs kept` such a write whose call failed,
with its error and how many epochs its transactions before the failed one
lowered (AR4);
`groups created` and `stores created` a write of a group's or a slice's
created flag whose call wrote, naming the groups or the slices, the primary
and its report's revision, with how many it set and the revision its own
STM committed, and `groups created kept` and `stores created kept` a write
whose call failed, with its error, or with its reason and `op` when the op
refused it; `leg uuids set` and `leg uuids kept` the same two for the
slots' leg UUIDs, naming how many legs the write edits in place of the
groups, the write a call of STMs of at most `LowerRecordsPerTxn` records
each: `leg uuids set` carries the revision its last STM committed, and
the STMs before the one a `leg uuids kept` reports failed stay committed
(AR15); `scrubs scheduled` a write of the scrub schedule
whose call wrote, naming the groups the pass planned to end or withdraw a
request of, to stamp and to ask for, the primary and its report's
revision, with how many edits the op applied and the revision its own STM
committed, `scrubs kept` a write whose call failed, with its error, or with
its reason and `op` when the op refused it, and `scrub mismatches`, at
Warn, a group whose scrub found regions whose legs differ, with their count
and the regions, once per change of the count (AR16); `clone parented` a
write of a clone's `parented` whose call wrote, naming the clone, the
primary and its report's revision, with the revision its own STM
committed, and `clone parented skipped` a write CLD15 finds due and does
not make, with its reason, the op's name as `op` when the op refused it, or
its error (CLD15); `clone latched` a
latch of a clone the primary reports detached whose call wrote, naming the
clone, the primary and its report's revision, with the revision its own STM
committed, and `clone latch skipped` a latch CLD13 finds due and does not
make, with its reason, the op's name as `op` when the op refused it, or its
error (CLD13) — none of these steps is a reaction, so none logs a reaction
record;
`sp drain step` every D1, repair, migration and D2 step whose call
succeeded (SPD8), each with its own phase — the migration batch's is
`migrations`, with the names it is handed and the count it deletes
(SPD16) — and `sp drained` a D3 whose call succeeded, the
step that ends the drain (SPD12), so no step record carries a final phase;
`sp drain failed` a drain step of any phase whose call failed, with its
phase, retried on the next tick with no terminal-failure state when its
transaction did not commit (SPD6);
`clone drain waits` a deleting clone whose drain waits for the primary's
detach, with its `reason`, `no_report` or `not_detached`, once per change
of its reason (CLD14);
`clone drain step` every batch whose call succeeded and `clone drained` a
final STM whose call succeeded (CLD8, CLD9, CLD10), so no step record
carries a final step; `clone drain failed` a clone-drain step whose call
failed, run again with no terminal-failure state when its transaction did
not commit (CLD10). The two step records are non-normative — they name no
decision — but the worker suite counts them: they are the only records that
show a multi-batch drain advancing.

## Integration test plan

**What the suite proves.** `integtest/worker_test.sh` proves a real
`dnv-worker` fleet — the real `worker`, `model` and `etcdutil` packages over a
real etcd of one member, or of three in the three-member mode (below) —
against fake dn and cn agents. The agents are fake because the data plane
is proven by the agents' own tests and the data plane's suites
(`dataplane.md`, Tests of the contract); what this suite proves is
everything between etcd and the agent's gRPC surface: membership and
ownership, revision propagation, health bookkeeping, the flips, the fence
round, the reactions, the steps of the pass that follow the primary's
report, the two drains and handoff — the happy paths plus the failures each
case names; the failures it does not run are listed under Rules exercised
and left to the unit tests. Its three-member mode (below) proves what a
member's stop, a compaction and a store at its quota do to a worker fleet;
etcd's quorum loss is out of scope. It runs on one server as a plain user,
because nothing it exercises needs root: real etcd, several real workers,
fake agents driven by a behavior file, etcd driven by a fake-gateway CLI,
and assertions over the JSON logs. A fake primary reports every group's
mirror running, every slice's store loaded and a UUID for every leg's slot,
so a pool's first passes over it set the groups' and the slices' created
flags and the legs' UUIDs, each write one `SpRev` bump (AR15): a case that
holds `SpRev` still across its steps waits for those marks on every group,
slice and leg of its pool before it reads its baseline, and the Go tests
that run whole workers count a cluster converged only once every group and
every slice carries its created flag.

**What the Go cases prove.** Most of the worker package's Go tests drive its
layers directly, over an in-memory store on a fake clock or over the package's
shared etcd of EU7. The whole-worker cases run whole workers — the real
`worker`, `model` and `etcdutil` packages, from the vote layer down to the
syncups and the reactions — inside the test process, on the real clock, since
simulated time cannot run beside a real etcd. Each whole-worker case starts an
etcd of its own from the binary EU7 finds: the registrations, the revision
prefixes and the cluster confs a worker watches are keys of no one cluster, so
whole workers on a shared etcd would drive one another's objects, and a
private etcd lets the cases run in parallel. The agents are fake agents of
`integtest/agentfake`, served in the process and reached through the dial the
connection cache takes (RW7), and the cluster is planted through
`integtest/plant` with the placement the case chooses; the paragraphs on the
fake agent and on the driver below say what each does. A worker starts through
an unexported entry beside `Run` that takes the clock, the dial, the five
fixed timeouts — the per-call deadlines of a `Syncup*` and of a push (RW5,
BM3), the two bounds of the demotion hold, a takeover's and a planned
handover's (RW22), and the bound of each CM5 delete — and the wait before
a coordinator's first pass (AR1). `Run` hands it the production ones —
`DefaultWorkerSyncupTimeout`, `DefaultWorkerPushTimeout`,
`DemotionHoldTimeout`, `HandoverReleaseTimeout` and `DefaultEtcdOpTimeout` —
and a case short ones, the handover's bound longer than the takeover's,
with the health-check intervals, the event thresholds and the vote timers
shortened too, so that a call no fake answers costs a case seconds, not a
minute; both hand it AR1's random wait. The `etcdutil` client
bounds each of its own operations as EU5 says whatever the entry is handed. A
whole-worker case stops a worker in CM5's order, or crashes it: the worker's
agent connections and etcd client are cut before its context ends, so a call
it has in flight ends at once, its registrations stay, and its peers find it
dead by the dead threshold (VW3), as they find a killed process. A restart is
a new incarnation under a new seed (VW1). A worker's records reach its case by
the seed prefix of their trace id (RW10) or by the seed they name as their
own. Each whole-worker case asserts on what etcd holds, on what each fake
received and on those records, so a case proves a whole path, from a planted
desired state to the agents' syncups and the worker's own writes, at the
moments the fakes' levers choose. The fake records each round's own trace id
(RW4 step 2), under which the round's syncup and verdict are logged (RW10),
so a case tells what a round caused from what a syncup did. A handoff case
crashes the worker that owns a pool while a lever holds a step of a
failover, a planned handover or a leg repair open, so that the peer that
takes the pool's shard, handed nothing, must finish that step from etcd and
its own rounds alone. A case can also act from inside one of a worker's
records, in the call that logs it, so that a change lands between two steps
of that call, such as a scan and its commit. A whole-worker case that holds
one dimension at its maximum of `architecture.md`, Cardinality limits,
asserts the state the worker leaves in etcd and in the fakes, never how
long it takes.

The start hold, a data-plane restart and the refused syncups are proved by
Go cases alone. A unit case of a disk node's loop proves a start as a pause:
a starting round gives no verdict and begins a start series, logged once;
the first round answered otherwise ends the start, is logged, and judges no
observation of the startup pass however old; a series past the hold, a hold
of zero and a node's clock stepped back make the starting rounds missed
ones; and another agent start than the one the rounds last carried is
logged as a restart (HL7, HL8). Whole-worker cases over a cluster planted
with a start hold of their own prove that an agent that answers starting
for less than the hold keeps its primary and one past it is failed over,
that a restart whose missed rounds have filled the failover's run and set
the health epoch before the agent answers starting keeps its cntlrs past
both thresholds with the epoch standing, and that an agent that dies in
each startup pass and starts again, or ends each pass and dies before a
round is judged, is failed over once the hold has passed from its first
start (HL8); and that a primary whose node's data plane restarted is given
no hold — it is failed over, or, with no other candidate, given a new term
on the same cntlr (HL8, AR5). Unit cases of AR10's memo prove that a side
whose disk node's agent starts counts on no side clock until a round
judges it again, and a whole-worker case at the default hold that a
repair's new leg whose disk node starts is not given up while the start
lasts (HL8). A unit case of a cntlr child proves that a refusal marks the
revision the child sent and that a round at the driven revision ends the
mark, and unit cases of `model` that the failover and the replacement
writes pass over the standbys the worker hands them; whole-worker cases
prove that a primary whose agent refuses its syncups is failed over, that a
standby whose agent refuses its own is no candidate, so a primary failing
on its threshold keeps the role, logged as `candidate_refuses`, until the
standby's refusal ends, that a primary is replaced at `cntlr_unhealthy`
when its one standby refuses its syncups, and when its agent refuses its
own and its one standby is unhealthy, and that no role moves when the
primary's agent and its one standby's both refuse (HL9, AR5, AR7). Unit
cases of the coordinator prove the fence round — every side handed the
fence at once, its end by the sides' confirmations or by its bound, the
relay of a later confirmation to the primary, a round at a term change
with no demotion — and the planned handover — its release phases in their
order, a demotion hold that ends on the old primary's release at the new
term, or at `HandoverReleaseTimeout` when the release does not come, also
when a takeover joins it, while a takeover's alone ends at
`DemotionHoldTimeout`, its resume from each stored phase after a stop of
the coordinator,
and its end once the new primary serves while the old primary's rounds go
unanswered for `cntlr_unhealthy`, and no earlier (RW22, RW24); whole-worker
cases prove that a disabled primary hands its role over, HOLD then FLIP,
while a disable of its controller node moves no role and replaces no
cntlr (AR5, AR7), that a primary with no candidate whose report reads its
lease lost is given a new term on the same cntlr, with no failover and no
replacement, and settles under it once its lease holds (AR5), that a
handover whose old primary's controller node stops answering ends at NONE
once the new primary serves, the old cntlr
sent its standby request with no release once it answers again (RW22),
that a migration moves a leg by the primary's replace, to WHOLE and the
operator's finish, through a cancel before its copy, and across a failover with its new leg's confirmation
relayed (AR8, AR11, RW24), and that a transfer's clone-source hosts, one
per cntlr of the pool that clones from it and of no term, stay unchanged
across that pool's failover, while the clone's paths name the source
pool's cntlrs (RW16).

**The fault schedule.** One whole-worker case draws its faults from a
seed, and runs only on demand: when the environment variable
`DNV_FAULT_SEED` names its seeds, so `make test` skips it. On a cluster of
two pools under three workers, each step draws one action and acts on what
the state offers: a worker crashed, stopped or started again; a fault of
the kinds a real agent gives set or cleared on a fake, an agent stopped and
started again on its files among them; a cntlr disabled or enabled; a
pool's level moved between levels where reactions run and one where they
stop (AR3); an operator's repair created — on a group that holds one too,
which the op must refuse —, aborted, finished or cancelled, or its copy
made whole on the primary; a migration created, its new side slow to be
ready or not, cancelled or finished. It reads every write etcd applies, in
order, from one watch, and fails at the step in which a write broke one of
four rules that hold at every instant: no revision goes back; a set health
epoch changes only by a clear (HL3), the stale epoch of an overlap (VW7)
being a clear and a set again; a group has one repair at most
(`architecture.md`, Repairs); and the legs of a group sit on different disk
nodes, a repair's new leg on none of its group's (`architecture.md`,
Per-operation allocation). A unit case feeds the same check planted writes
and requires a report of each rule's break. At the end it clears every
fault, brings every worker, agent and cntlr back, ends every repair and
every migration, and requires both pools to converge and stay so for two
rounds of every object. Each seed counts, by kind, the steps that found a
target and those whose act took effect, and a run of twenty seeds or more
fails on a kind none of its steps took effect for. The seed fixes what each
step draws, not the targets the state then offers, the timing of the real
clock or AR1's random first wait, so the case logs the seed and every step
it took, and a person reads each failure.

**Topology.** The developer machine drives one Linux server over ssh, as a
plain user with no sudo. The server runs one etcd on localhost, three in
the three-member mode (below), configured with the request caps every etcd
serving dnv must have (its transaction-op cap at `EtcdMaxTxnOps` and its
request-size cap at `EtcdMaxRequestBytes`, which the suite reads from the
driver it has just built instead of copying the numbers), several workers
carrying every role, fake disk and controller nodes listening on the
address the suite binds its processes to, so that every stored `addr_port`
looks like a production one and the worker dials a real interface, and
`workerctl`, run on the server against etcd. The address the processes bind
and register at is an option of the suite, apart from the ssh destination,
so that a server reached through an ssh alias still binds an address it
holds. The vote timers are shortened through the CM1 flags, so every
membership change completes in seconds. Every case of the default run but
the failover and hold cases shortens its intervals, and the thresholds it
means to reach, through its cluster's and pool's stored conf, so every
reaction completes in seconds. The failover case keeps the shipped default
intervals and thresholds instead, since it proves the timing those defaults
give; its cntlr, side and leg thresholds are long enough that only
failovers move a role in it. The hold case shortens every interval but
`cntlr_interval`, the bound of the sides-first hold (RW14), which it
lengthens so that a hold that runs to its bound and one its sides end lie
seconds apart in the fakes' records, which carry the server's clock; its
thresholds are long enough that nothing reacts on health. Every worker runs
at `--log-level debug` and every fake logs at Debug (`grpc.md`, Drivers and
fakes), so the logs hold the rounds' messages and the etcd reads the cases
read. The driver reads every worker and fake log over ssh and asserts on
it; a fake's gRPC records carry each request's trace id, whose seed prefix
names the worker that sent it (RW10).

**On the lane.** The runner's lane configuration runs the suite in both of
its etcd modes with the lane as its server and the control-plane role's
loopback address as the address it binds and registers at (`layout.md`,
Directory tree, The runner). The suite takes nothing of the lane mode: it
starts no SPDK program, needs no root and takes no lane lock, as the runner
runs one suite at a time; its processes carry no suite mark, and its cleanup
finds them as the Cleanup paragraph below says.

**Cases.** Each case of the default run runs in its own cluster after a
restart of the worker fleet that also deletes every dnv key from etcd, resets
every fake and truncates every log, so that neither membership state nor an
earlier case's objects leak into it: an earlier case's cluster left in etcd
would stay driven and write into this case's logs, and a fake still holding an
earlier case's revision, term or fence would refuse this case's first syncup
as stale, the revision gate being per object and not per cluster. Every disk
node a case plants is formatted, as a disk node must be before an
allocation charges it.

* smoke — one worker alone converges a new SP: the fan-out, whose requests
  carry the group layout `workerctl geometry` gives for the pool's mirrors
  and stores, the rounds, both flips and clean health;
* revision — a bump and a moved endpoint reach the agent, a deleted
  revision key stops its worker, and a rejected reply is left to the next
  round;
* health — the health fields and the capacity keys follow what the agents
  report and whether they answer, for the nodes and for the three sp
  records;
* bitmap — a rejected `SyncupSide` is re-driven by its check round's reply
  (RW4 step 5);
* reaction — every automatic reaction fires on its trigger and holds on its
  guard, and a settling primary is held to `cntlr_unhealthy`; a settling
  primary that reports the rows of a wait on a clone's source (the source
  row missing, the clone's lvol row and the gate row over its volume
  pending) stays settling while one of them carries no reason and settles
  once each carries the source-fault reason; a store past its mark by its
  typed fields grows a data group,
  and no second grow starts while the store does not count the newest
  group (AR6); a store whose metadata pages in use reach the warning share
  logs `store metadata pages low` and grows nothing (AR6); leg repair's
  repair of a leg due on case 1 is created with a fresh new leg, the wait
  the primary reports for it logged once over several passes, moved to
  STARTED by the primary's verdict and finished once the primary's mirror
  holds its new leg healthy and the bad leg gone, which frees the bad
  leg's side, and one due on case 2 is tried to abort once its bad leg
  reads healthy again before the copy starts, confirmed by the primary's
  mirror holding the new leg in no slot, moved to ABORTED and cancelled;
  and a pool whose grow finds one DN with room, where its two legs need
  two, has the grow skipped with no candidate before and after leg repair
  creates, on that DN, the repair of a leg due on case 1: the pass goes on
  past the short scan (AR2);
* repair — an operator's repair, driven through the model operations the
  gateway runs: its new leg's side is driven, made ready and flipped
  provisioned in the repair and the repair carried to every cntlr; leg
  repair skips its group on every pass; the primary's verdict started moves
  it to STARTED and the operator's finish, once the replace is whole,
  frees its bad leg's side; a second repair is aborted, its abort
  confirmed, moved to ABORTED and cancelled, giving its new side back; the
  mark of an operator's forced start rides to every cntlr and is cleared
  once a report of an observation at or after its revision names the
  mark's revision as the group's forced term (`grp_id_to_forced_term`,
  which the fake primary reports once its reading shows the group's mirror
  running, started with force), the clear recording that term as the
  group's `forced_term`; while a mark stands, it holds leg repair's create
  of its group's due leg ahead of the gate on its mirror, and once the
  mark is cleared, the clear handing every cntlr the group without the
  mark, leg repair's create runs in a later pass; at a level where
  reactions stop a mark is cleared too, though not while the primary's
  reports are of an observation older than the mark, nor while its report
  of the mark's revision names no such term; a group's
  `operator_in_charge` flag is set while reactions stop and cleared later,
  each write raising the pool's revision once: while it stands leg repair
  holds the group's due leg on every pass, ahead of the group's repair, and
  creates no repair, while the drive step still tries to abort the worker's
  own repair of the group once its bad leg reads healthy again and cancels
  it once the primary confirms; once the flag is cleared the worker's
  repair of the leg is created; and the scrub schedule stamps every group
  of the pool, asks for a due one, reads it done from the fake primary's
  mirror and ends it, its mismatches logged once per count (AR16);
* failover — failovers at the shipped default timers: a standby that stops
  answering leaves the discovery records and returns once it answers again,
  each time in its health write's own transaction, with no revision bump and
  no reaction; an unhealthy primary with no failover candidate stays in the
  records; a primary that answers neither its rounds nor its syncups is
  handed its demotion first, the sides get the new term's fence one
  `DemotionHoldTimeout` later, all at once, and the other cntlrs only once
  the sides have confirmed it, the promotion carrying their confirmations,
  the failover's own transaction takes the old primary out of the records,
  and its first clean round as a standby puts it back; a disabled primary
  that serves its term hands its role over, its release in HOLD ending the
  demotion hold at once, and is handed its release in FLIP once the new
  primary serves; one missed round followed by an answer, prompt or late, or
  by refused replies, fails no primary over, while a primary that misses
  every round fails over once its threshold has run out; and a failover on
  its threshold waits for the coordinator's own verdicts, two of its rounds
  in a row, so after a handoff a stale epoch fires nothing before the new
  owner's own, and a verdict counts whether or not it writes;
* hold — the sides the sides-first hold waits for: a side with no health
  epoch that never answers its syncup holds the cntlrs for the whole
  interval, while one whose epoch the fan-out's load holds is not waited
  for and the cntlrs follow the healthy side's answer; a bump inside a hold
  takes the sides again from its own load; and after a planned handover's
  demotion hold and fence round the wait leaves out a side that the load of
  the plans those holds kept found unhealthy;
* drain — the sp drain takes an SP apart in bounded steps and restores every
  ledger, a pool latched with a migration that copies included, whose
  migration one batch deletes with its new leg's side given back to a
  third disk node (SPD16); the clone drain removes a clone's chunks in batches that bump no
  `SpRev`, so the pool's revision moves once for the latch and once for the
  last step (CLD12), and reaches the CN as the clone's removal from the
  request; a clone the fake primary reports detached is latched by the
  worker (CLD13) and drained in turn; both drains resume from etcd alone
  after a restart of the fleet, under its first worker before the other two
  rejoin, and a clone latched with the fleet stopped waits there, its
  key kept and `clone drain waits` logged with `not_detached`, until the
  fake primary reports it detached (CLD14);
* vote — every shard has exactly one owner through a join, a crash, a
  graceful stop and a self-fence, and every request names its sender;
* handoff — a killed owner's shards are re-driven at the same revision with
  no handover state, and a flip in the middle of a handoff applies exactly
  once.

**The three-member etcd mode.** With `--etcd-members 3` the suite starts
three etcd members on the server's loopback instead of one, each at the
request caps above and at a backend quota small enough for a case to fill,
gives every program the three endpoints, and runs five cases of its own,
none of the cases above, each after the fleet restart. Each case asserts
the outcome its item gives for the shipped etcd at the suite's vote
timers, but for etcd_leader and etcd_defaults, whose fleets run at timers
of their own:

* etcd_leader — the leader stopped for 3 seconds, timed on the server,
  while the case's fleet runs at the shortest whole vote interval whose
  dead threshold exceeds `DefaultEtcdOpTimeout`, read from the build, with
  grace times that keep CM3's rules: another member is elected, and no
  worker fences, as `architecture.md`, Running without the control plane,
  says of a heartbeat that lands again over a leader election. A stop
  under one vote interval fails at most one tick of a worker, and that
  tick's puts end within the timeout (EU5), so it stays under VW8 (a)'s
  limit. At the suite's own vote interval two slow ticks in a row can
  reach that limit, as at any short `--vote-interval` (Known limits, One
  etcd member that stops answering can fence every worker at a short vote
  interval); the case's interval, sized by `DefaultEtcdOpTimeout`, is an
  upper bound, since a heartbeat put ends within its own shorter bound
  (VW2);
* etcd_follower — the member that serves the most watch streams, made a
  follower first, stopped for 30 seconds at the suite's vote interval, its
  raft term unchanged over the stop: a heartbeat put the stopped member
  holds ends at its own bound and goes once more (VW2), but at this
  interval two slow ticks in a row can still reach VW8 (a)'s limit, and a
  watch it served stays quiet until the client's keepalive closes the
  connection, which can reach VW8 (b)'s; which workers fence, and for
  what, depends on the streams the member served, so the case logs the
  fences by reason and per worker, asserts that a heartbeat put met the
  stopped member, and asserts the way back: with the member back, every
  worker drives its shards again. The fences such a stop brings are for a
  stalled heartbeat;
* etcd_defaults — the same stop, for 60 seconds, two fence thresholds,
  with the fleet at the worker's default vote timers read from the build:
  no worker fences, every worker keeps its seed, and a heartbeat put met
  the stopped member and was tried again (Known limits);
* etcd_compact — a compaction to the store's head ends no watch, since
  etcd ends a watch as compacted only when the revision it serves that
  watch from lies under the compaction, and it serves every running watch
  at the head; a restart of the member that serves the most watch streams,
  its leadership moved to another member first, then makes the client
  resume each of those watches from the revision after the last event it
  heard, which for a quiet shard's watch and the cluster conf watch lies
  under the compaction, so those end compacted and log their restart as
  such (SW4, RW21), and no worker fences over the restart of a follower,
  which is shorter than the dead threshold plus one vote interval, where a
  kill of the leader can fence every worker, as a long stop of the leader
  does;
* etcd_nospace — the store filled to its quota by the history of one key
  outside the dnv prefix, as a store that nothing compacts grows: etcd
  refuses the filler's put for its quota and raises its NOSPACE alarm, and
  a get and a delete of another key outside the prefix still land; every
  worker fences, for its heartbeat, and fences again once the dead
  threshold plus one vote interval has passed once more, and an `etcd put`
  record of a worker names the quota; a compaction to the store's head
  that returns once the member that answers has removed the old values, a
  defragmentation of every member after it and the disarm of the alarm,
  the recovery the operations doc gives, bring every worker back with no
  other step, and none fences after.

The cdc runs in none of them (`cdc.md`, Integration test plan). The mode
stages neither a quorum loss nor a backup and restore: a quorum loss is an
etcd outage, which the end-to-end suite's cutoff case stages by stopping
its one member, and a restore is an operator's procedure over every
program (`architecture.md`, etcd backup and restore), not a fault the
worker's etcd client meets.

**Rules exercised.** The vote and handoff cases exercise VW1 to VW7 and VW9
to VW11, the vote case VW8 (a), and every case's fleet restart VW7, RW11
and CM5; the three-member mode VW8 (a) over a member's stop and a full
store, and the compacted end of a quiet shard's watch and of the cluster
conf watch after a resume, the restart records of SW4 and RW21; SW1 to SW3
and SW5 are exercised by the smoke, revision and handoff cases, and of SW6
only the `cluster_id` read from a key of the one cluster each case makes,
no case holding a second or an unknown cluster (below); RW1 to RW12 by the
smoke, revision and health cases, RW10 by the attribution of the vote and
handoff cases; RW13 to RW21 (save RW13's count compare, below) by the smoke
case's request builders and its formatted flags, the revision case's moved
endpoint and the reaction case's grow confs, and RW14 to RW16's sides and
requests of a repair and RW18's repair flip by the repair and reaction
cases; RW22, its demotion hold ended once by the demoted cntlr's report,
once by its timer and once by a planned handover's release, with the
handover's release phases, RW24's fence round and the sides-first hold of
RW14 behind it, by the failover case; RW14's choice of the sides its hold
waits for, at a hold's start, at a bump and after a demotion hold, by the
hold case; HL1 to HL6 (save HL1's rule for the disk counts, below) by the
health case and HL2's settle by the reaction case; the rewrite of the
discovery records by the listing rule (`architecture.md`, [D18]) in a
cntlr's health write (HL2) and in a takeover on its threshold and a
handover (MD6) by the failover case, which finds each in its writer's own
transaction, and in a cntlr replacement (MD6) by the reaction case; AR1 to
AR9, AR11 on the worker's repairs and AR17's record of a wait the fake
primary reports, once over several passes, by the reaction case, save the
parts below; AR8's skip of a group with an operator's repair, its hold on a
group with a forced-start mark and its hold on a group whose
`operator_in_charge` flag is set, the drive step's try-to-abort and cancel
running under the flag, AR11 on an operator's repairs, AR13's forced-start
clear and the forced term it records, its clear at a level where reactions
stop included, and AR16's stamp,
request and end of a scrub the fake primary reads done at once, by the
repair case; AR15's created flags by every case that plants a pool; AR10
on the failover's threshold trigger, with AR5 at the default primary
threshold (`architecture.md`, Common validation), by the failover case;
SPD6 to SPD13, SPD16, CLD5, CLD7 to CLD12, CLD13 and CLD14 (save what
the drain's wake-up leaves out and SPD8's repair phase, below) by the drain
case, whose
`workerctl` latches only stand in for the gateway's SPD3, SPD4, CLD1, CLD3
and CLD4; MD2 to MD6, EU1 to EU6 and CM1 to CM6 by every case, every launch
and the driver, save the parts below; and the log records by every
assertion. Left to the unit tests and the worker package's Go cases:
CLD15, since no fake reports a clone `parented` unless a case sets the
lever, which none does; BM1
to BM6, the clones' has-data pushes, which no suite case stages, the bitmap
case keeping the re-drive of a rejected syncup alone; AR5's test of the
candidates' controller nodes (`electByNodes`) and its record, since no
suite case sets a node's health epoch under a failover with more than one
candidate; AR5's re-promotion after a data-plane restart or a lost lease,
its handover's wait past its bound and a handover resumed by a new owner;
RW22's end of a handover whose old primary stops answering; AR6's
withdrawal of a stuck grow (`WithdrawGrow`, MD6) and its check of the CNs'
budgets before a grow; AR16's end of a request past its bound and its
pass over a group a scrub does not suit; AR2's
pass-on of a leg repair create's scan that finds no DN and the pass's memo
of empty scans; EU4's and EU6's run again on a future revision, which no
suite's etcd answers, no case reading from a member that lags behind the
read; AR8's end of a group's migration and its delete of an aborted one,
AR11's migration state moves, AR8's hold of a leg the lineage rule holds
with AR18's record of it, AR13's lineage clear, and AR8's cancel joined to
the next create (`CancelAndCreateRepair`); RW22's demotion read from a
cntlr's record, or from a replacement's mark, by a coordinator with no
running child of it, the clear of either at the hold's end, and the hold at
a replacement of the primary, which the reaction case's replacement of its
sole primary runs and no assertion reads; RW24's round ended by its bound
and its relay of a confirmation that comes after the round, since no suite
case holds a side's fence; AR1's read of the node records only by a step
that needs them and its first pass's random offset; AR6's timing of a grow,
which no assertion reads; RW14's reading of a pool of another id as gone;
RW13's and HL1's reading of a node record of another id as missing; RW3's
unchanged desired state inside a round; RW11's reply that arrives after the
stop; VW8 (b), (c) and (d), because a broken watch with live puts cannot be
induced from outside the process: a stop of the member that serves the most
watch streams fences every worker for its heartbeat, and none of the
workers whose streams it served for a quiet watch, as the three-member
mode's follower case shows; SW4's and RW21's rescan after a compaction, its
diff and the watch opened again from the new revision, since the mode's
shards and conf prefix are empty when the watches end, so a rescan finds
nothing to change; that the drain's wake-up runs no reaction and re-seeds
no health memo (SPD6, CLD7), because a pass with no reaction due and no
epoch to correct leaves no record, so no case can tell the wake-up from a
pass; RW13's count compare and HL1's rule for the disk counts, since no
suite case sets `disk_counts`, the one lever by which a fake reports a disk
node's counts, the end-to-end suite holding real disk nodes to the compare
(`e2e_integtest.md`, The cases); RW23's count of new observations only and
HL7's late rounds and rounds whose observation is too old, since no suite
case sets `obs_age_ms` or `obs_none`, the levers by which a fake answers
from an old observation or from none; AR5's and AR7's refusals (HL2's row
classes, and the rows of the last failover or primary replacement), since
the reaction case only keeps clear of AR5's second refusal and fails its
sole primary on a row of its own; a bump or a cntlr replacement during
RW22's demotion hold, HL2's rule that a standby's clean reply below the
revision its child drives is no verdict, AR10 holding back a cntlr
replacement or a leg repair, and RW14's hold still waiting, with no bump,
for a side that turns unhealthy during the wait and keeping its sides at a
re-fan of the held revision, all of which no suite case stages; the
`candidate changed` refusal of AR8's create — a group that gained a DN
after the pass's snapshot, or a stale pick — with the next pass's retry,
and its `grp_operator_in_charge` refusal of a create from a snapshot older
than the flag, with the scan going on, since no suite case writes the flag
between a pass's snapshot and its create; AR8's order across the pool;
AR8's healthy-leg test and its gate on the group's mirror, since no suite
case leaves a group with no healthy leg or has a group's mirror read
anything but running while a leg of the group is due for repair, but behind
a forced-start mark, whose hold AR8 checks first; AR8's try-to-abort on the
clocks of a new leg or of another leg of the group and the drive step's
refusals, since no suite case fails a new leg or a second leg of a group
under repair; the drive step's finish of a worker's repair under the
`operator_in_charge` flag, since no suite case starts a worker's repair
while the flag stands; of AR11, a stale verdict under another `rep_id` and
the record of a refused add; of AR13, its walk order, a mark on a repair's
new leg, a mark the op skips, refuses or fails to clear, and a primary that
has reported none, since the repair case clears one slice's group's marks,
each on a leg of its `leg_list`, from a primary that reports throughout;
HL2's epoch writes into a `Repair` or a `Migration`, since no suite case
fails a new leg or its side; the restart of a side child whose side moves
to another record (RW14, HL2), which the repair case's finish causes and
none of its assertions reads; the tripwires of SPD1 and SPD14 and the
guards of SPD2; SPD8's repair phase and SPD15's batches, since no suite
case drains a pool that holds a repair; the guards of CLD2 and the gateway
halves of CLD1 and CLD3, the gateway suite owning the clone latch; the
guards no reaction case stages — auto-grow's `data_covered` and
`grp_list_full` (AR6) and cntlr replacement's `candidate changed` (AR7),
while auto-grow's `no_data_group` is reached by no test of the worker, only
by `model`'s of `GrowExtCnt`, since every slice is created with a data
group; and SW6's idle on a cluster the cache
does not hold, since no suite case holds a second or an unknown cluster.
The suite never produces `invalid stored conf`, because its driver resolves
every conf it writes, and the conf gates are unit-tested instead. These
records no suite case stages: `worker reg watch restarting`, since no suite
case ends a registry watch on an error or a compaction, the three-member
mode's restart of a member resuming each registry watch from a revision its
own heartbeats keep past the compaction; `sp drain failed` and `clone drain
failed`, which the drain case asserts at zero after every drain; `sp flip
failed`, `dn formatted write failed`, `sp release phase write failed`,
`groups created kept`, `stores created kept`, `leg uuids kept`, `scrubs
kept`, `forced start kept` and `clone latch skipped`, since every write of
theirs a suite case stages commits; `clone parented` and `clone parented
skipped`, since no suite case sets the `parented` lever; `cluster conf missing`, which every
suite case avoids by writing its cluster conf before any rev key and no
suite case asserts either way; `syncup leftover`, which no fake produces on
its own, since no fake computes a sweep verdict, and no suite case forces
that code or sets `leftover_rounds`; `bitmap push failed`, since no suite
case forces the code under which a fake refuses a push; `agent starting`
and `agent started`, since a fake answers starting only under its
`Starting` lever, which only a Go call sets (HL8); `late observation`,
since no suite case sets `obs_age_ms` or `obs_none`; `dn free count
disagrees`, since no suite case sets `disk_counts`; `sp demotion clear
failed`, since no suite case fails an etcd write while a demotion hold
ends: the three-member mode's full store refuses every put, but that mode
plants no pool, so no failover and no demotion hold runs there; `sp links
read failed`, since no suite case fails a read of the cluster's other
pools; `sp group missing`, since no suite case plants a repair whose group
is missing; `migration state moved` and `migration state kept`, since the one suite
case that plants a migration, the drain case, sets no lever on it, and
the fake primary reports a joining leg filling until a lever says
otherwise; and `legs held by lineage` and `lineage
confirmations cleared` and `lineage confirmations kept`, since no suite
case has a fake report a held leg or confirms a wipe. `repair stage
skipped` is staged by no case either, every stage move the repair and
reaction cases stage committing and no fake refusing an add.

Out of scope: real agents, and real hosts, whose drop of a path the discovery
records withdraw is the e2e suite's to show (`e2e_integtest.md`, The cases);
more than one server; etcd quorum loss and restore, for the reasons the
three-member mode gives, and compaction races beyond the compacted end of
a watch after a resume; clock-skew injection, clock agreement across workers
being no correctness dependency (VW4); TLS and authentication, the fabric
being trusted (`architecture.md`, Known limits); and failures of the legs of
a pool of one-leg mirrors, save the withdrawal of a stuck grow (AR6), which
is left to the unit tests. Two things the clone drain's design asks for no
suite does: a host IO probe of a clone's destination namespace right after
the latch, which needs a real host and a real CN — so CLD4's resume is
asserted at the etcd level only, and only by the gateway suite; and a proof
that the coordinator makes no agent call during a drain (CLD10).

**What a pass means.** Exit status zero means every case's assertions held,
each against the state of its own cluster, in a run that stops at the first
failure with a non-zero status. A wait on an event is a bounded poll on a
condition; a fixed sleep is used only where a window must elapse — a grace
window, a rate measured over a window, a "nothing must happen for this long"
negative; every counting helper, and every read a negative rests on, fails on
a failed read instead of answering zero, because a failed read taken for zero
would pass every negative built on it. A crash fails the run: as each case
ends, and in the restart of the worker fleet before each case, right before it
truncates the logs, the suite reads every log under its work directory, and a
line that starts as Go's report of a crash starts, `panic: ` or
`fatal error: `, fails the run with the log and the line, while a record that
holds those words inside a field never matches; the preflight proves the read
on a sample log it plants on the server. A crash while the cleanup at the end
of a passing run stops a program is not read, as that cleanup removes the
logs with the programs.

**Cleanup.** Cleanup runs at the start of every run and at its end only on
success: a failing run leaves etcd's data, every log and every behavior file
in place and prints its diagnostics — the crash lines of every log, the
failing stage and its trace id, the registrations, the ownership table, the
tail of every log and the dnv keys — so the debris is what the developer
reads; a cleanup-only run does the cleanup alone. A run that SIGTERM, SIGINT
or SIGHUP stops before its exit handler exits non-zero and logs no PASS; the
handler's removals are best effort, as a signal while they run, a dead
terminal or tee or a full disk can end them early; after a stopped or failed
run, run the suite's `--cleanup-only`, as the runner does after a failed run
(`e2e_integtest.md` E2E6). Cleanup signals every process the suite started
by its recorded pid, continuing every stopped process first, a worker or, in
the three-member mode, an etcd member, so that it acts on its termination,
with a pattern kill of the programs under the work directory as a safety
net, and removes the suite's work directory and the crash scan's sample
folder in `/var/tmp` by its name; nothing else outside that directory is
touched but for a process a stale pid file names, as a pid is signalled with
no check that it still runs the suite's program, and the suite leaves no
packages and no users behind.

**The driver, `workerctl`.** `workerctl` is the etcd driver that plays the
gateway: it writes through `model` as a gateway's STM would, resolves the
cluster conf and the pool `bdev_conf` it writes — because the worker refuses
a conf nobody made concrete (RW9, RW14, AR1) — and never dials an agent.
It is a front over the planting library `integtest/plant` (`layout.md`,
Directory tree), whose calls the Go cases make directly, so what this
paragraph says of a `workerctl` write holds of the library call behind it.
Its `put-*` writes leave what the gateway's transaction would leave — the
charges on the disk nodes and controller nodes with their capacity keys and
revision bumps, `SpGlobal`, the primary's `settling` and term (its
`primary_revision`) and the `CdcEntry` records — with the caller's placement
and without the gateway's validation, so a case plants the state a gateway
would have left where it says: among those charges, `put-clone` charges no
node, as a clone holds no side, and `put-migr` charges its destination DN
the extents of its new leg's side, as the gateway's create does; a charge
refuses a disk node that is not formatted, as an allocation does, so a case
plants its disk nodes with `put-dn --formatted`, or formats one with
`set-formatted`. `put-sp` sizes a slice's metadata group from the pool's
geometry when the case gives it none, as `workerctl geometry` prints it. Of
the `set-*` writes only `set-epoch` and `set-scrub-days` write one record
and nothing else; `set-operator-in-charge` writes the group's record and
bumps the pool's revision under its op's checks (below); `set-scrub` writes
a group's scrub schedule through the op AR16 runs, which bumps it too;
`set-scrub-days` rewrites the cluster's stored scrub interval, which a
gateway writes only at the cluster's create, keeping the cluster's id and
bumping nothing; `set-cntlr` moves a pool's role as a failover does — a
standby made primary takes `settling` and its term at the write's revision,
and the pool's other primary is demoted in the same write — so a planted
pool never has two primaries or a primary with no term; `set-grp-created`,
`set-store-created` and `set-migr-state` run the ops the pass runs (AR11,
AR15), and `set-formatted` the op the dn role runs, which bumps the node's
revision (RW13); and every other `set-*` bumps the pool's revision too,
save `set-free`, which maintains the capacity key. `put-cluster` stores the
scrub off; a case that wants it turns it on with `set-scrub-days`.
`set-epoch` is raw: it plants one `err_epoch`, on a cntlr, or on a leg or a
side of a slice or of a migration's new leg, and touches neither a revision
nor a `CdcEntry` nor a `settling` flag, so a case can stage the epoch an
earlier owner or another observer would have left (AR10). The operator's
calls are not raw, and all but `abort-repair`, `force-start`,
`confirm-leg-wipe` and `set-operator-in-charge` bypass the library:
`create-repair`, `finish-repair`, `cancel-repair` and `abort-repair` run the
model operations the gateway's repair handlers run, `force-start` the one
the gateway's `ForceStartGroup` runs, which writes a group's forced-start
mark, giving the pool's primary a new term, or withdraws it with its cancel
flag, and prints the revision the mark carries, `confirm-leg-wipe` the one
the gateway's `ConfirmLegWipe` runs, which writes a lineage confirmation on
a group, and `set-operator-in-charge` the one the gateway's
`UpdateGroupOperatorInCharge` runs, which sets or clears a group's
`operator_in_charge` flag and prints the pool's revision after it; all of
them run with no revision token, and `list-repairs` reads the pool's
repairs as one load does (MD3). `set-repair-stage` is the stage move AR11
makes, which the gateway suite plays with no worker. It refuses a word left
after a subcommand's flags, but the kind word of the commands that take one
(`get-rev dn`, `set-epoch cntlr`), since Go's flag package would read
`--clear false` as `--clear` and leave the flags after the word unread: a
boolean flag is written `--flag` or `--flag=false`.

**The fake agent, `fakeagent`.** The fake agent is one library,
`integtest/agentfake`, whose levers are set in two ways, so that it cannot
drift from itself: through the program `fakeagent`, which the worker and
gateway suites run and which takes its levers from a behavior file per fake,
re-read whenever it changes; and through Go calls, by which a Go test serves
a fleet of fake agents inside its own process over in-memory connections,
one listener per address and port, reached through a dial that takes the
place of the worker's own (RW7). It serves the generated `DiskNodeAgent` and
`ControllerNodeAgent` services. In `fakeagent` it serves them with the real
server interceptors, so its log records every message the worker sent under
the caller's trace id — the suite's evidence of what was sent, when, and by
which worker. The whole-worker cases serve their fleets without those
interceptors, and so without that log, each fake still reading a unary
call's trace id from the call's metadata; every fake keeps, per object, the
requests it received and the streams it served, the evidence those cases
read instead. Their wait for convergence compares etcd with the request a
fake keeps for each object, the last one it saved, and not with the last
one it received, which it records as it arrives, before it accepts, holds
or refuses it. It keeps one disk node object and one controller node
object, keys a side or a cntlr by its pointer alone, and reads no call's
cluster id or node id but `GetCnStore`'s (below), where an agent keys every
object by its cluster and node, so a fake answers about the node it holds
whatever node a call names. It applies the agents' revision gate per object
and their ordering rule — a side or cntlr its node's last syncup does not
list is an unknown object, which the worker's independent roles must
survive (RW5) — and refuses as unknown every round and info read of a disk
node, a controller node, a side or a cntlr for which it holds no stored
request and no stored revision, as an agent holds an object only once it
holds a request for it, so that a side or cntlr its node's syncup lists
stays unknown to them until its own syncup is applied, which that gate
admits; under a forced code other than the unknown object's, a round or an
info read of an object it holds that answers from a new observation answers
that code with the stored revision and the `*Info`, while `obs_none`, a
repeat under `obs_age_ms` and a round under `read_leftover` answer ahead of
the forced code, each as its lever says. A controller node refuses a
`SyncupCntlr` whose term is below the term it holds for the cntlr, the
highest non-zero term of a request it applied, with `ReplyCodeStaleTerm`,
as the cn agent never serves an old term again; a term of zero passes. It
refuses a bitmap push for a clone its object's last request does not name,
and derives every `*Info` row and typed field from the last accepted
request, as the agents build their objects at once. A side reports its lvol
row, its `ready` mark while that row reads `OK`, the pool's fence on the
node and its leg subsystem's export row: `PROVISIONING` before the side's
provisioned flip, `MISSING` with `RES_REASON_SP_LEVEL` at `SP_LEVEL_NO_SIDE`
and above, `PENDING` while the pool's fence is unconfirmed, `ERROR` while
the side's last request carried a fence the pool's record refused, `OK`
otherwise. The disk node keeps one fence record per pool, `{term, host,
confirmed}`, as the dn agent persists it: a fence of a higher term replaces
it unconfirmed, the same term and host leave it, a lower term or another
host at the same term is refused and changes nothing; the record is
confirmed once no side of the pool holds it (`fence_hold`) and stays so
until a higher term replaces it, and it goes with the pool's last side on
the node. A cntlr whose request makes it the primary — a disabled primary
included, as the cn agent reads no `disabled` flag — reports, as far as the
pool's level keeps each layer — a row the level suppresses reads `MISSING`
with `RES_REASON_SP_LEVEL` and carries no typed field —: a leg row per leg
of every group and per new leg of every repair and migration, attached and
`OK` only when its side is provisioned and the request carries its
confirmation at the request's term and the cntlr's host NQN of that term,
`PENDING` while its hold is set or the lineage rule holds it
(`RES_REASON_LINEAGE_HELD`); a mirror row and reading per group, running at
the term while a member leg is in it, each member healthy or out with its
failure reason, a repair's or a migration's new leg filling until a slot
lever makes it healthy, which ends the replace, and the abort flag taking a
filling new leg out; a concat and a store row per slice with the store's
typed fields, up while the metadata mirror, every created data group's
mirror and one data mirror run; an lvol row per volume and slice and a
stripe row; a source row and a typed reading per clone; a verdict per
repair read off its group's slots; and `term_served` at the request's term
once every mirror the level keeps runs. A standby holds no leg and no
mirror: its gates have no base, or queue in a planned handover's HOLD, when
it reports the request's term released. A `data_plane_restarted` lever on
the cn plays a restart of its `dnv_tgt`: a cntlr whose request makes it the
primary at a term the restart took then reports the standby shape and the
lost stack's rows but its legs, every row `ERROR` and
`RES_REASON_DATA_PLANE_RESTARTED`, until a request of a higher term comes,
while a standby, which builds no stack, is never lost; each cntlr's rounds
then answer `ReplyCodeLeftover` until a syncup of it is accepted, as the cn
agent's reads name what the restart took (`cnagent.md` CN63);
and the node reports a new data plane instance; the terms, fences, lost
terms and instances are kept with the requests, so a restarted fake keeps
them. `InspectGrp` answers from the same reading: the group's mirror,
absent when none is there; one member per leg and joining leg, read while
attached, its superblock the group's array UUID, the leg's UUID, the term
at generation 1 and the group's member table; and, with a leg, the forced
start's dry run, refused while the
mirror runs on the primary or a given leg is unread, listing `COPY_TARGET`
for a given joining leg and `OLDER_LEG` for a left-out leg of a newer
superblock. `GetThinDeviceBm` answers the window's bitmap of a volume whose
namespaces are parked and drained and into which no clone of the request
copies (its `clones` lever says `detached`), no cluster holding data, as
the cn agent's `volumeQuiet` refuses the rest (`cnagent.md` CN26). A
primary's reading parks a namespace by the cn agent's pass rule
(`cnagent.md` CN41): a clone with auto-resume that is not deleting unparks
its destination once its record says `parented`, or, while the stores
stand, once its `clones` lever does, which stands for the node's listing of
the copy's start; `GetCnStore`'s parked list takes the records alone
(`nsParked`). A cn fake
answers `GetCnStore`, which the gateway suite's restore check reads, as the
cn agent does: its node's last accepted request and a summary of each
cntlr request that request's pointer list names, an unknown object for any
other cluster or node, its node's `reply_code` and `Starting` levers
setting the code. It keeps what it accepted, in memory or in a state file,
so that a killed and restarted fake replies like a restarted agent; a Go
test stops a fake, which ends every call and stream it serves as a killed
agent's end, so that no call in flight at the stop applies anything after
it, and starts it again with what it kept or with nothing, as an agent
restarts on its local files or on empty ones, under a new agent start. It
stamps every reply as an agent does (`dnagent.md` SH28), every stamp
carrying an agent start time (`dnagent.md` SH33) — the fake's creation or
its latest start again after a stop, unless a `Starting` lever names a
later one, or the start the latest `Starting` lever set gave (below), set
alone or with a whole behavior, which stays its start once the lever is
cleared, as one process has one start: a round or an info read about an
object it knows, and a `Syncup*` it does not refuse, answers from a new
observation, made as it answers and under the call's trace id — the round's
own for a round — so that, unless a lever says otherwise, no round answers
from an observation that is late, too old or already seen; a round or an
info read that refuses its object as unknown carries no revision, no
`*Info` and no observation (`dnagent.md` SH25); a `Syncup*` it refuses — a
stale revision or term, an object its node's last syncup does not list, or
a refusing code the `reply_code` or `syncup_code` lever forces — carries its
code and the stored revision alone, none for an unknown object, with no
`*Info`, no bitmap info and no stamp, as an agent's refusal at a gate or of
a failed save carries none of them (`dnagent.md` SH28), the `Starting`
lever's refusal (below) aside; and a `Syncup*` that saved its request
carries the save time, with its observation after it, while one whose code
a lever forces saves nothing, so a forced `ReplyCodeLeftover` carries an
observation and no save time.

Further levers, each set on one object, shape what a round, an info read
or a `Syncup*` answers. Of them, `hang` holds an object's `Check*` rounds
while it is set, `hang_rounds` holds only as many of the next rounds as it
counts, so that a case misses exactly the rounds it means to whatever its
own polls cost, `delay_rounds_ms` answers every round late, and
`hang_syncup` leaves the object's `Syncup*` unanswered while it is set, as
a stopped cn agent leaves its demotion (RW22), or as a side whose agent
answers its rounds but never its syncup holds a sides-first hold to its
bound (RW14), or as a primary whose rounds still answer from before a write
it has not applied keeps a forced-start mark from its clear (AR13); a call
`hang` or `hang_syncup` holds ends as soon as its lever is cleared or its
caller gives up, and a round `hang_rounds` holds only when its caller gives
up. The cntlr levers shape a primary's report: `mirrors` by `grp_id`
(state, `clean_start`, `forced`, `lease_lost`, `scrub_done`,
`scrub_mismatches`, `scrub_mismatch_regions`, and `slots` by `leg_id`:
state, `absent`, `fill_done`, `fill_total`, `fail_reason`,
`missed_regions`, `missed_unknown`), `stores` by `slice_id`
(`used_clusters`, `used_md_pages`, `total_md_pages`), `clones` by
`clone_id` (`hydrated`, `total`, `detached`, `degraded`, `parented`),
`repairs` by name
(`refusal`, a refused new leg holding no slot), `held_legs` (each until a
confirmation of the group's lineage list names its record), `term_served`,
`released`, `stack_left`, `unreached_legs` (the legs a cntlr whose request
does not make it the primary lists in `unreached_leg_id_list`), `inspect`
by `grp_id` (`refusal`,
`refusal_list`, `members` by `leg_id`) and `thin_bms` by `td_id`
(`allocated`, `refusal`). A primary whose reading shows a group's mirror
running and started with force, by the group's mark at the request's term
or by the `forced` lever, keeps that term in its state file, as the cn
agent's made file keeps a forced start that acted, and reports the largest
per group in `grp_id_to_forced_term`; a `forced` false or a `state` other
than running records none, so a mark stands there (AR13). The side levers
are `ready` and `fence_hold`; the
node lever `data_plane_restarted`; and `disk_counts` on the disk node, sent
only beside an `OK` `lvstore_info` row with the store's typed fields. A
lever's row overrides a derived one, its reason included. Two levers shape
the observation a round or an info read answers from, the one HL7 judges
by its age: `obs_age_ms` answers from an observation that ended a given
time before the answer, or, while the last observation the fake gave is
newer, repeats that one whole, its rows, code and revision with its time,
as an agent whose reads stall answers; and `obs_none` answers as an agent
that holds the object and no observation of it yet, with code zero,
revision zero, no `*Info` and no observation time (`dnagent.md` SH28). A
`Syncup*` still answers from its converge's new observation under either.
`syncup_revision` makes an accepted `Syncup*` reply carry another revision
than the request's, and the fake stores the request as it would without
the lever. An agent answers an accepted request with that request's
revision (`architecture.md`, Live-state reporting). What the lever plays is
a reply read against a plan newer than the request, one the pool
coordinator handed the child while the call was in flight (RW14): a
cntlr's loop reads the reply against that plan itself (HL2), and the
sides-first hold and the demotion hold read the revision a side's or a
demoted cntlr's loop reports applied (RW14, RW22). A disk node's or a
controller node's loop compares only a round's revision with the desired
one (RW4 step 5), so there the lever changes nothing but the revision a dn
loop keeps with the `DnInfo` a `SyncupDn` reply carried (RW2), which holds
the count compare off (RW13) until a round's reply carries a `DnInfo`
again. A value above the request's revision plays nothing an agent
produces: on a side or a cntlr it can release the sides-first hold (RW14)
or the demotion hold (RW22) early. `syncup_code` forces a code on the
object's `Syncup*` replies alone and applies nothing, while its rounds and
info reads answer from what it last applied, as an agent whose gate or save
refuses a request does (HL9). `Starting`, which only a Go call sets,
answers every round and info read of the object with `ReplyCodeStarting`,
no observation and the lever's time as the agent's start, a round and an
info read alike ahead of its check of an unknown object, as an agent whose
startup reconcile still runs answers them (`dnagent.md` SH33; HL8); it
refuses every `Syncup*` of the object with that code ahead of every other
gate, with only the code and a stamp of the answer time and that start,
and every push of it with that code unless a forced code answers first; and
a cntlr's `GetThinDeviceBm` and `InspectGrp` fail with gRPC's Unavailable
while it is set on that cntlr or on its CN. `leftover_rounds` is a leftover
that clears: the fake applies and saves the request, unlike under a forced
code, answers `ReplyCodeLeftover` (RW5) on the syncups and info reads
meanwhile and on as many rounds as it counts, and then answers code zero.
`read_leftover` is a leftover only reads name: while it is set, the
object's rounds answer as an agent's rounds do (`dnagent.md` SH29, SH30),
each from the latest observation and each starting a read the next round
answers from, and a syncup the fake accepts cancels that read; a read
answers `ReplyCodeLeftover` for as many re-sends as it counts, each
accepted syncup that applies its request spending one and answering code
zero, and `read_rows` override the rows of a read that names it. It is
refused beside `obs_age_ms`, `obs_none` and `leftover_rounds`. A behavior's
default entry takes a status and details, which every object's rows read
under the object's own, and refuses every other lever, since each acts on
one object. The fake computes no sweep verdict and no disk counts of its
own: a leftover and the counts come only from those levers, which no suite
case sets, so no suite case runs RW13's count compare.

**The fake against the real agents.** Two Go tests, one in each role's
package, drive a real agent on its package's model of the node and a fake
agent through the same syncups and rounds, with no lever set, and fail when
the two answer a syncup with another code or revision, or when a round of
each, once the real agent's rows have settled, carries a row the other lacks
or a row with another status or reason — unless the fake's table of allowed
differences (`agentfake.RealDiffs`) names it: the row, the exact status and
reason of the row each agent reports, the states of the object's request it
holds in, and the rule by which a worker test on the fake stays true despite
it — and on an entry of its role that it never meets, so the table holds
what the fake does. The table is empty (`TestRealDiffsIsEmpty` pins it): the
fake answers what the agents answer. A field that is no row, such as a
mirror reading's slots, is not compared. A leftover the agent answers is
sent to it again until it answers clean, as the worker sends it (RW5). The
tests bind the fake to the real agents' rows and codes for the steps they
play alone: a difference in a step neither plays, or in what the levers
produce, is not caught.

## Known limits

* **A failover can choose a standby on a node with a health epoch, where no
  candidate on a node with no health epoch stands.** AR5's election passes
  over a standby on a controller node with a health epoch only while a
  candidate on a node with no health epoch stands: a lone candidate is
  taken, and where every candidate is on such a node the count of
  unreached legs elects among them, the smallest id between equals. Any row
  of the node sets its health epoch (HL1), a missed round
  among them, so a short fault of the nodes of every standby can send the
  failover to one whose node cannot serve, and the pool serves nothing
  until the role moves again at `cntlr_unhealthy`. The node's epoch keeps
  new cntlrs off it (HL1) and the status read lists it; nothing moves the
  cntlrs already there. What a standby reaches is read from its agent's TCP
  dial of each leg's listener (`cnagent.md` CN60): the dial proves that the
  listener answers, not that the disk node admits the standby's host NQN,
  fences to it or exports the leg, so a standby that reaches every listener
  can still be refused a leg, and its promotion attaches only the legs the
  fence round confirmed (RW24). A read whose dial of an address still
  runs past the read's wait answers the address's last failure again
  (`cnagent.md` CN10), as on a node cut off from more disk nodes than its
  agent dials at once, so two reports can carry one dial there. The marks
  and the counts are the
  coordinator's memory (AR10): after a restart or a handoff they are empty
  for the two reports they need, and a failover in that window elects by id
  among the standbys its other tests leave. A standby so elected that cannot
  start a group whose newest superblock calls a leg it does not reach
  healthy leaves the group, the groups after it in the slice and so the
  pool's term waiting, pending, until it reaches the leg confirmed or an
  operator forces the start (`architecture.md`, Known limits); HL10 judges
  it unhealthy at `cntlr_unhealthy` after its promotion, and AR5 moves the
  role then.
* **A forced start cannot bring back a primary deposed at a level where
  reactions stop.** When a group's last healthy leg fails under its running
  mirror, the primary loses the pool's lease and is deposed: its teardown
  takes its legs and it builds nothing more under its term (`cnagent.md`
  CN34). From `SP_LEVEL_NO_STORE` up no reaction gives the pool a new term
  (AR3), and `ForceStartGroup`'s loss guard reads the named leg's
  superblock on the primary (`cnagent.md` CN31), which no longer holds the
  leg, so the forced start is refused each time. The group stays down
  until the operator steps the pool's level below `SP_LEVEL_NO_STORE`,
  where AR5 re-promotes the primary under a new term and the mirror starts
  from the returned leg without force, its newest superblock naming that
  leg alone. The forced start serves a primary that holds its legs and
  whose mirror will not start, the form the end-to-end case `react` runs;
  the deposed form is not run.
* **A forced start whose primary leaves the role before one report of it
  leaves no forced term and keeps its mark.** AR13 reads the start from the
  primary's report of its made file, which is the node's own: when the role
  moves to another node after the forced start acted and before a report of
  it was read, no later primary reports the term, so the mark stays behind
  the pool's term until the next forced start of the pool carries it or the
  operator withdraws it, and the group's `forced_term` is not raised by it.
  A later ordinary start of the group from the legs that forced start left
  out is then refused by no floor (`architecture.md`, Repair).
* **An agent that is alive but slow holds its object's rounds.** A syncup
  holds its object's loop (RW1) until the agent answers or the syncup
  timeout ends it. The keepalive ends it early only when the agent stops
  answering the keepalive's ping, its machine gone or its process frozen
  (SIGSTOP, a paused VM) (RW7); an agent that answers the keepalive but is
  slow to answer the syncup, such as one whose converge waits on a long
  call of its data plane, holds its object's rounds, and so its health
  result, for up to the syncup timeout, and a change that arrives every
  such period delays them with no end. The other way round, a machine too
  loaded to answer a ping within the keepalive's timeout loses every call
  open on its connection: a syncup is sent again as RW4 says, once a later
  round asks for it, and a bitmap push ends its plan as any failed push
  does (BM6).

* **One etcd member that stops answering can fence every worker at a
  short vote interval.** A member frozen, or whose machine is gone with no
  TCP reset, holds every call the client sends it until the keepalive
  closes the connection (EU1). A heartbeat put it holds ends at
  `HeartbeatPutTimeout` and goes again, usually to another member (VW2),
  so a tick that meets it costs about one `HeartbeatPutTimeout`, and at
  the default vote timers no worker fences, though the member that serves
  the most watch streams stops for two fence thresholds (etcd_defaults).
  At a short `--vote-interval`, ticks that meet the member in a row can
  still reach VW8 (a)'s limit, and a watch the member served stays quiet
  until the keepalive closes it, which can reach VW8 (b)'s: at the worker
  suite's own interval such a stop fences workers for a stalled heartbeat
  (etcd_follower). Every other call the
  member holds, a pass's load or a reaction's write, waits out
  `DefaultEtcdOpTimeout` (EU5) and is tried again by the next pass.

* **Slow heartbeat writes can fence a worker its peers saw alive.** VW8
  (a) measures from the start of the last good tick's puts to the end of
  the current tick's, which spans two ticks, while a peer that watches the
  keys sees the gap between two landings. With the default timers this
  cannot happen, since a tick's puts end within the vote interval (the
  tries of VW2) and two ticks fit inside the limit; with a
  `--vote-interval` short enough that the two tries every put gets can
  outlast the interval, and puts that land but take most of them, tick
  after tick, can reach the limit, and the worker fences and rejoins
  though none of its keys was seen dead. The other way round, an etcd
  whose every write takes longer than `HeartbeatPutTimeout` fails every
  try, though such a write lands within `DefaultEtcdOpTimeout`, so such an
  etcd fences every worker once the fence threshold has passed. The
  measure is never shorter than the widest gap a peer can see (VW8 (a));
  how the fence falls against the peers' commit of it dead is CM3's.

* **A node record can still be judged by rows a later read replaced.**
  HL5 judges a side's and a cntlr's reply by its own report, but a dn's
  and a cn's loop judge the node by the latest known info, so while two
  workers drive a node's shard, for a few seconds at a change of owner
  (VW7), a round that leaves its info out as unchanged can be judged by
  this worker's own `Syncup*` rows that a read the other owner's round
  started replaced at the agent, and the node can get a health epoch,
  which stays until a later reply carries the node's info again.

* **A worker cut off from the agents gives its pools up only beside a
  live peer, and takes them back while the cut lasts.** A worker alone
  never fences for it: AR3 holds its reactions, and its rounds go on
  failing, so its pools stay undriven until the cut ends; one cut off
  while it ran sets health epochs on what it drives at its first missed
  rounds, one started cut off sets none (HL3). Beside a peer, each
  incarnation that rejoins after its sit-out (VW8 (e)) is given its share
  of the shards again with no probe of the agents first, holds them with
  no reaction and no unhealthy write for `AgentsUnreachedSeconds` to a
  heartbeat tick, and fences again: the sit-outs double from the fence
  threshold to eight times it (VW8 (e)), and each return leaves those
  pools undriven for about `AgentsUnreachedSeconds` plus the leave's grace
  window and the ownership changes' gaps (VW7). When every worker is cut
  off, one at least keeps the pools, its reactions held, but two that
  judge in the same tick both fence; and when a returning worker's join
  commits, the one that kept the pools has a live peer again and fences
  too, so the pools move between them and go undriven for a leave's grace
  window at each move. Once the network is back, a worker that sits out
  drives again only after the rest of its sit-out and a join's grace
  window. A peer counts in every role: where the roles are split, as a
  worker of the sp and dn roles beside one of the dn role alone, the first
  never fences for it and keeps its pools held. A worker that hears any
  agent is not unreached: one that reaches some agents but not others
  drives every pool, and its reactions follow the missed rounds of the
  agents it does not reach. The other way round, a worker whose every
  object sits on a node whose agent is down, its own path being fine, is
  unreached as well, and beside a peer its shards go away and come back at
  each return. A loop that waits for no answer stretches the fence's bound
  to twice its interval, so a worker whose agents answer at long intervals
  fences later; the hold's bound is not stretched, so a worker whose only
  answering loops have intervals longer than the hold's bound, its other
  agents being down, has its reactions held between their answers. And an
  event threshold set below AR3's hold, `AgentsUnreachedIntervals` of the
  cluster's `cntlr_interval`, can be reached first: in the first stretch
  of a cut a worker can then replace a cntlr it cannot reach. At the
  defaults the hold comes long before the shortest threshold that needs no
  healthy standby, `cntlr_unhealthy`; a failover needs a standby the
  cut-off worker reads healthy, which it has none of once its rounds to
  them have missed.

* **A stuck grow waits while another hold stands on it.** Auto-grow
  withdraws a grown group whose side is not provisioned and unhealthy on a
  disk node that carries a health epoch (AR6) only while no repair,
  migration, forced-start mark or operator in charge acts on the group and
  no mirror of it was created, only once the side's health epoch is
  `side_unhealthy` old with the coordinator's own unhealthy verdict on it
  and its disk node carries a health epoch of its own, only on a primary's
  report of the snapshot's revision or later, and only while the store is
  past its mark, which a `low_water_mark_pct` above 100 never is: until
  then no grow runs on the slice, held by the pending rule, and the group
  keeps its extents on the disk nodes and its share of every CN's budget.
  A side whose disk node passes its own rounds, one that makes the side
  very slowly or fails it there, is never withdrawn by the worker, and its
  grow waits for the side; the status read lists such a grow once it has
  waited longer than `side_unhealthy`, and an operator's `WithdrawGrow`
  takes it back (`architecture.md`, WithdrawGrow). The gateway refuses an
  operator's `GrowSlice` over a grown group that is not ready
  (`architecture.md`, GrowSlice), and `GrowSlice` refuses it again in its
  STM, so no later group buries the stuck one.

* **A pool with a lost record waits for an operator.** When a record that a
  list of a live pool names is missing from etcd, the sp role sends the
  pool no new request and its pass runs nothing after its gates — no
  reaction, failover included, no stage move, no clear and no mark — until
  an operator puts the record back (RW14, AR1; `operations.md`, Restore one
  record from a backup). The running children keep their last request and
  their rounds, but a worker that starts or takes the pool over meanwhile
  starts none, so the pool then has no check round and no health record
  either. Removing the name from the list instead is no way out: the next
  request then lacks the record, and for a thin device the primary deletes
  its volume. Normal writes change a list and its record in one
  transaction and a restore brings back one whole copy, so only a hand
  edit of etcd or a program's bug reaches this. The refusal is the safe
  side: the agents read the lists as complete, and a request without a lost
  thin device would delete its data for good. A clone record of any pool
  of the cluster that does not decode, or a range of the cluster's clone
  records that fails, stops more: the fan-out of every pool that has a
  transfer reads every clone record of the cluster to find the pools that
  clone from its transfers (RW16, `xferClones`), and while that read fails
  it builds no request, a failover's included, logs `sp links read failed`
  and retries on its ticker. AR7's replacement makes the same read for
  every pool, with a transfer or not (`modelReactionOps.replaceCntlr`), so
  while it fails no dead cntlr of any pool of the cluster is replaced: each
  pass logs `reaction skipped` (kind `replace_cntlr`) with the read's error
  and `model.ReplaceCntlrPassingOver` does not run. A record that does not
  decode cannot be told from a clone of one of the pool's transfers, and a
  request built without it would take that clone's hosts off the transfer;
  the gateway's `readClusterClones` refuses for the same reason, so its
  `CreateCntlr` and `DeleteCntlr` of a pool with a transfer and its
  `DeleteTransfer` answer `ABORTED` meanwhile (`gateway.md` GW21). A range
  that fails passes at a later try; a record that does not decode lasts
  until an operator puts it back.
* **A partitioned observer is tolerated, not repaired.** An observer whose
  watch of a role is broken while its puts succeed is caught by VW8 (b) only
  if that watch stops echoing its own puts too; a watch that delivers its
  own echoes but drops a peer's is not distinguishable from that peer
  dying. The wrong commit deletes the peer's key; the peer sees it
  (VW8 (c)), fences and rejoins as a fresh identity. The observer and the
  peer both drive the shards that commit gives the observer until the
  fence has stopped the peer's shard workers, which waits for their calls
  in flight (CM5); and while the observer has not committed the fresh
  identity (VW5), the observer and that identity both drive the shards the
  identity comes to own. This is harmless to agents (idempotent syncups),
  but not prevented. In etcd every reaction is STM-guarded, but a health
  epoch is a reaction input, and one the other driver left stale is
  corrected by the owner's first verdict after it next loads the record
  (HL3): within a pass and a round for a side, a leg or a cntlr, no
  threshold reaction firing on it before the owner's own verdict reads the
  object unhealthy (AR10), and within a `nodeRecordMaxAge` and a round for
  a DN or a CN, a stamped node being out of allocation meanwhile (MD4).
* **A watch that etcd stops serving is found late.** A shard's revision
  watch that etcd stops serving while the registry watch of its role goes
  on is not caught by VW8 (b). No fence restarts the `ClusterConf` watch
  (RW21), not even one VW8 (b) made for the fault that stopped its events
  (EU3). Such a watch finds the fault itself only after
  `DefaultEtcdWatchSilence` (EU3), unless a restart, or for a revision
  watch a fence or a shard release, ends it first, and until then what it
  follows stays frozen on that worker, with no record. A watch that goes on
  hearing progress notifications while it loses events is not found at
  all.
* **Overlap and gap at every ownership change** (VW7): a few seconds of
  double driving or of no driving per shard per change; a change is
  delayed, never skipped.
* **Undriven windows**: a fresh worker's first grace window; twice the vote
  interval plus the leave grace after a crash; the leave grace after a
  graceful stop or after a fence — both of which delete their
  registrations without waiting for their drain (CM5, VW8), so the window
  does not wait out the drain's in-flight calls; and, on a worker that
  keeps running, the wait for the shard workers it released, which holds
  the next owned set it is sent back until they have stopped — up to
  `DefaultWorkerSyncupTimeout`, plus `DefaultWorkerPushTimeout` when a
  bitmap push follows the in-flight syncup (CM5) — so a shard owned only by
  that next set has no shard worker meanwhile. Revision keys are durable,
  so nothing is lost: convergence is delayed, not skipped.
* **After a pause, the first verdict waits a round.** Only rounds start
  background reads (`dnagent.md` SH29), so while no round drives an
  object — an undriven window, the gap of an ownership change (VW7), an
  idle (RW9) — or the agent starts and runs no read (HL8), its observation
  ages, unless a converge of the agent's own stores one, as its startup
  reconcile does (`dnagent.md` SH28). The first round after the pause
  answers from that observation and gives no verdict on it (HL7): it
  re-syncs when its reply says so, but sets and clears no health epoch,
  counts in no run and reports nothing to the sp coordinator. Unless a
  round misses, the object's first verdict, flip and report to a hold come
  from a `Syncup*` reply that round brings or from the first round that
  answers from an observation made after it, normally the next, which is
  also the first round to count in a run. So a stored epoch that the
  object has outgrown stays until that verdict, and at the default
  intervals a new owner's first sides-first hold runs to its timer when
  the sides' agents already hold its revision (RW14). The pause alone
  turns rounds into missed ones only when no observation of the object
  ends within HL7's bound after that first round; a gap between two rounds
  of a running loop stays judged by the observation's own age (HL7).
* **A node clock that steps back hides an observation's age for up to the
  step.** The agent keeps each object's observation times strictly
  increasing (`dnagent.md` SH28), and the worker reads an observation's
  age, and the first round after a pause that it counts that age from, by
  the node's clock (HL7). After the node's clock steps back, an
  observation stored before the step reads younger by up to the step, and
  every one the agent stores after it carries a time ahead of that clock
  until the clock catches up, so its age reads zero meanwhile: a node
  whose reads hang in that time is taken for unreachable up to the step
  later. A cntlr child restarted at the same endpoint just after such a
  step can also count again a look its predecessor counted, since an
  observation made before the step can read as ending after the new
  loop's first round (RW23). When the agent restarts after such a step,
  the loop forgets the newest observation it saw and the first round after
  a pause (RW23), so the restarted agent's reports read as new from the
  round after the restart on, the restart being a pause.
* **A worker whose clock runs ahead of another's counts that one's health
  epochs early.** A pass lowers an epoch later than its own clock (AR4),
  but an epoch a worker with a slower clock wrote reads older than it is,
  by the difference, so a threshold that counts from it, as after a
  handoff, is reached that much early. Time sync on every machine keeps
  the difference small (`operations.md`, Prepare a node).
* **A `primary_epoch` later than the worker's clock holds HL10's bound
  until that clock catches up.** The epoch is the clock of the gateway or
  the worker whose transaction asked the cntlr to serve, and no pass lowers
  it as AR4 lowers a health epoch: the child's plan carries the record's
  value, and HL10 judges nothing while the record and the plan disagree.
  A primary that does not serve its term is so judged late by the
  difference, and the role moves that much later; one a slower clock wrote
  is judged that much early. `SetCntlrErrEpoch` raises an epoch to such a
  `primary_epoch` (MD6), and AR4 lowers it in the next pass. Time sync on
  every machine keeps the difference small (`operations.md`, Prepare a
  node).
* **The grown-chunk memo of BM5** (`architecture.md`, [D8]) lives as long
  as its child: a handoff, and any restart of the child on the same worker
  (RW14), can leave a shorter chunk at the agent (cost: extra copying,
  never correctness).
* **A slice whose data list holds its pool's `max_data_groups` groups grows
  no more** (AR6): every pass that finds the store's data clusters in use
  at or above `low_water_mark_pct`, with no grow pending and the slice's
  data not covering its volumes, logs `reaction skipped` (`grp_list_full`)
  and goes on (AR2); a covered slice logs `data_covered` instead. The
  bound is the one the slice's store was created for, whose metadata
  region does not grow; only the withdrawal of a stuck newest group frees
  a place, and the next grow fills it again, so the pool can run out of
  data space (`architecture.md`, Automatic reactions; `architecture.md`,
  Known limits).
* **A store whose metadata pages run low is only reported.** No reaction
  adds metadata pages to a slice's store (AR6): the pass logs `store
  metadata pages low` and the status read lists the store, and its volumes
  and snapshots cannot outgrow the region, whatever the store's data
  space.
* **An operator's open repair keeps the worker from repairing its group.**
  The worker drives no operator's repair (AR9), and a group's legs change
  one at a time, so a group with an operator's repair gets no repair of
  the worker's until the operator finishes or cancels it, whatever its
  legs do; a pass that finds a leg of the group due for repair, past the
  gate on the group's mirror and the healthy-leg test, logs the wait
  (`grp_has_repair`, AR8). The wait holds that group only; the scan
  repairs the others (AR2). The group's `operator_in_charge` flag holds
  the worker's create the same way, without a repair of the operator's and
  without a level raise: while it stands the worker creates no repair of
  the group, whatever its legs do, and a pass that finds a leg of the group
  due for repair, past the conditions AR8 checks before the flag, logs the
  hold (`grp_operator_in_charge`, AR8); the worker never writes the flag
  (MD6; `architecture.md`, Repairs).
* **A leg the lineage rule holds keeps its group a leg short until a
  person acts.** The primary leaves out of the group's mirror a leg whose
  superblock carries a forced start's record that no confirmation names,
  and reports it held (`architecture.md`, Repair); the worker never
  repairs it (AR8, `lineage_held`) and only logs it (AR18), so the group
  runs on its other legs, with one copy fewer, until a person confirms the
  leg's wipe (`ConfirmLegWipe`), which lets the primary wipe it and add it
  back, or moves its data. A leg held because the primary cannot read its
  superblock carries no record, so no confirmation releases it: it waits
  until its superblock reads again or an operator's repair or migration
  moves the group off it (`architecture.md`, Known limits).
* **A new leg the primary never reports keeps its repair CREATED while the
  role cannot move.** AR8's try-to-abort reads the new leg's health epoch
  and its side's, and the worker stamps the leg's only from the primary's
  report of it (HL2), so a new leg whose side is provisioned and healthy
  while the primary reports nothing of it, as when the primary never
  applies the syncup that carries the repair, never asks for an abort. A
  primary whose agent refuses that syncup with an invalid conf or a failed
  save reads unhealthy and is failed over at its threshold (HL9), and the
  new primary reports the new leg; the wait stays where the role cannot
  move that way: with no enabled standby with no `err_epoch`, where AR7
  replaces the primary only at `cntlr_unhealthy`, and with only standbys
  whose agents refuse their syncups too, where neither AR5 nor AR7 moves
  the role, AR7 presuming that a refusal every cntlr shares is the
  request's (AR5, AR7), until the refusals end. Where the cause is failed
  saves on the local stores of the primary's node and of every such
  standby's node, a replacement on a CN whose store takes writes would
  build, and the wait lasts all the same. Meanwhile the repair stays
  CREATED, and keeps the worker from creating another repair for its
  group, until the primary reports the new leg holding a slot or confirms
  an abort. An abort, whether the operator asks for it or one of AR8's
  other triggers does, ends the wait only once the primary applies a
  syncup that carries the abort flag and its mirror holds the new leg in no
  slot, since only the primary's verdict moves the stage (AR11). The wait
  holds that group only (AR2). A give-up on a clock would not end it: the
  primary reports a row of every new leg of every repair its request
  carries, so a new leg has no row only while the primary has not applied
  the syncup that carries the repair, and the abort flag reaches the
  primary only in a later syncup that carries the repair too; and it would
  abort a repair that a slow primary still carries out.
* **A DN that stays healthy but cannot serve a new leg can still get the
  group's next worker's repair.** AR8 joins the cancel of a repair whose
  new leg is due to the next create, which black-lists that leg's DN; when
  that create cannot be made then — a scan that finds no other DN, a
  condition of the create other than a stale report, or a refusal of the
  create other than a changed candidate — the cancel runs alone, and the
  next pass's create, whose black list holds the DNs of the group's own
  legs alone, can pick the same DN again, about once per `side_unhealthy`
  or `leg_unhealthy`, until an operator disables it or it recovers. A DN
  that failed the repair before the one just cancelled is named in no
  record, so two failing DNs can take turns. The worker remembers no DN
  a repair failed on: a pass decides by nothing from earlier passes but
  what AR1 names. The cycle holds that group only (AR2).
* **A group whose mirror does not run, or that has no healthy leg, is never
  repaired on its own.** AR8's gate creates no repair for a group whose
  mirror the primary's latest report does not read running, and leg repair
  leaves alone a group none of whose other `leg_list` legs is free of an
  `err_epoch` and healthy in the primary's latest reading of its running
  mirror (AR8), which a group whose mirror does not run never has. Such a
  group keeps its legs until enough of them come back for the primary to
  start its mirror or for a leg to read healthy, or until an operator acts
  — a forced start from a named leg (`architecture.md`, Repair), whose mark
  the worker clears once the primary reports the forced start at the mark's
  revision (`grp_id_to_forced_term`, AR13), and while which it holds leg
  repair off the group (AR8); the
  worker never writes a mark of its own.
* **A group whose only healthy leg dies while the mirror copies onto a
  repair's new leg waits for an operator.** The finish waits for the
  replace to be whole (AR8), so the new leg never takes the bad leg's place
  half copied; but a group whose last healthy leg dies during the copy has
  no healthy leg left, the new leg holding part of the data and the bad
  leg an older copy, so no repair follows (AR8) and the repair waits in
  STARTED: the group stays as it is until its legs return or an operator
  force-starts it (`architecture.md`, Repair).
* **A copy that never ends, or never starts, keeps its repair, or its
  migration, open.** The drive step finishes a STARTED repair only once
  the primary's report shows its replace whole, and tries to abort a
  STARTED one only once the mirror has dropped its new leg (AR8); a
  migration is the operator's, and the worker ends one only before it
  repairs a leg of its group other than the leg the migration moves (AR8).
  No clock bounds a copy, so a replace that never ends, its new
  leg filling with no end, as when the mirror's request for the data bitmap
  is never answered (`cnagent.md`, Known limits), keeps the repair STARTED,
  and with it every other repair of its group off (AR8), or the migration
  COPYING, until an operator cancels the migration, with force when the
  group's mirror does not run (`architecture.md`, Migrations), or aborts
  and cancels the repair. A leg the mirror adds back whose catch-up or compare never
  ends keeps AR8's create for the leg held (`leg_filling`, The create) as
  long, its slot filling with no end and its group a copy short, until the
  fill ends or an operator moves the group off the leg. A new leg the primary's wipe guard keeps out
  (`cnagent.md` CN43) waits before its copy starts: in no slot and
  pending, it gets no `err_epoch` (HL2), so while its side stays healthy no
  clock of AR8's try-to-abort runs, and its repair stays CREATED, each pass
  logging `add_refused` (AR11), or its migration COPYING, until a pass of
  the primary lets the leg through, AR8 ends it on another trigger (the bad
  leg healthy again, another leg needing repair with no healthy leg left),
  or the operator steps in as above. A clock would also end copies that
  are only long.
* **The gate reads the primary's last report.** A leg that dies between two
  reports of the primary reads healthy in the gate and in the healthy-leg
  test until a report shows its controller row in error or its slot out,
  which the mirror's leg deadline and its probe of an idle leg bring within
  seconds (`dataplane/mirror/design/DESIGN.md`). A pass in that window can
  create a repair for another leg of the group, due for repair, whose copy
  then reads the dying leg: the mirror fails that leg, never the last
  healthy one, and the replace waits as the item above says. Legs that die
  together reach a repair threshold only long after that window, since the
  shortest, `side_unhealthy`, is far longer than it at the defaults, but no
  validation rule keeps a threshold above it.
* **A primary that never settles is failed over or replaced no earlier than
  `cntlr_unhealthy`**, unless it is disabled (AR5, HL2) — nor failed over
  before `primary_unhealthy`, AR5 taking the longer of the two. A primary
  that never reports its stack built and serving its term — a new primary
  that is itself dead, a build that keeps it unhealthy longer than that, a
  start that waits for a leg the fence round left unconfirmed or for a
  store that does not load, or a lease wait that does not end (HL2) —
  keeps the SP on it that long once it is unhealthy, where a settled
  primary is judged by `primary_unhealthy` alone; one that only waits, with
  no `ERROR` row, is judged unhealthy at `cntlr_unhealthy` after its
  promotion (HL10), so the role moves then. An old primary that recovered
  meanwhile gets the role back only then, and not while the new primary
  fails only on rows it failed on (AR5's same error). A pool whose
  `cntlr_unhealthy` is set below the time a start needs — the lease wait of
  an unclean start, a long store load — loses a primary that is only slow,
  at the bound, and the role can move up to three times in a pool of two
  cntlrs before AR5's same error holds it.
* **A planned handover whose old primary answers but never reports its
  release, or the end of its FLIP, does not end.** RW22 moves a
  handover's phase on from the old cntlr's reports, and ends it early only
  once that cntlr's rounds go unanswered: an old primary that keeps
  answering, healthy or not, but never reports its release ended at the
  pool's term keeps `RELEASE_PHASE_HOLD_SENT`, so its request carries HOLD
  and never FLIP, and one that never reports every gate with no base in a
  report answering its FLIP request keeps `RELEASE_PHASE_FLIP_DUE`; either
  way `DeleteCntlr` refuses it. The role moves all the same: the demotion
  hold runs to its bound, the fence round fences the old cntlr off the
  legs, and the new primary serves. The way out is the release, or the
  FLIP's end, reported, or the old primary's agent stopped, whose
  unanswered rounds end the handover (RW22). That end runs only where
  reactions run (AR3): at an `sp_level` at or above `SP_LEVEL_NO_STORE`,
  and while the worker reaches no agent, a handover whose old primary does
  not answer waits too, its old cntlr's record and controller node with
  it, until the level is stepped back below it or the worker reaches its
  agents again.
* **A planned handover whose old primary releases slowly waits the lease
  and compares the legs.** RW22's demotion hold waits for the old
  primary's release in HOLD for `HandoverReleaseTimeout` at most; then the
  fence round (RW24) fences it off the legs and the new primary gets its
  request all the same. The new primary skips its lease wait only when
  every leg is confirmed and every mirror of the pool starts clean
  (`cnagent.md` CN50), as a mirror does only after an orderly stop. The
  release unloads every store and stops every mirror in order (`cnagent.md`
  CN55), so one that outlasts the hold, as with many slices, is cut off
  partway: the new primary waits one lease plus the margin, the stores the
  release did not unload load dirty, reading every metadata page, and the
  mirrors it did not stop compare every region that holds data before
  their first read there (`architecture.md`, Known limits). A side that
  does not confirm within the round costs the lease wait as well. The
  hosts' IO waits for all of it, up to the old gates' `MaxGateSuspendMs`
  from the HOLD, past which those gates fail it with a path status and the
  hosts retry it on the new primary (RW24); the old cntlr's
  `release_phase` stays `RELEASE_PHASE_HOLD_SENT` until it reports its
  release ended. An old primary that dies inside its release costs the
  whole `HandoverReleaseTimeout` before the fence round, and a demotion
  that joins the hold, as a takeover of the new primary does, re-arms the
  whole `HandoverReleaseTimeout` from the join (RW22), so that hold and the
  fence round after it can outlast the old gates' `MaxGateSuspendMs`, past
  which those gates fail the queued IO with a path status (RW24). No lane
  case runs a release that outlasts the hold.
* **A failover during a replacement's demotion hold drops the
  replacement's mark.** A replacement of the primary writes its revision
  and the deleted primary's id into the new primary's record
  (`replaced_revision`, `replaced_cntlr_id`), so a coordinator that starts
  during its demotion hold, with no child of the deleted primary, still
  holds the sides for the whole `DemotionHoldTimeout` (RW22). A failover of
  that new primary clears the mark in its own transaction (MD6) and gives
  the cntlr it demotes a demotion of its own. A coordinator that starts
  after that failover finds only that demotion, whose hold ends once the
  demoted cntlr reports it applied, so the deleted primary's controller
  node may not have torn its stack down before the sides take the new
  fence, and its hosts' IO on that path fails on the fence rather than
  wait. A coordinator that runs through the failover keeps the deleted
  cntlr in its hold (RW22), and safety rests on no hold.
* **A cntlr replacement can miss a clone made during it.** The
  replacement's op (`modelReactionOps.replaceCntlr`) finds the pools that
  clone from the pool's transfers by one range of the cluster's clone
  records (`xferClones`), outside its transaction and with no revision
  guard, and `model.ReplaceCntlrPassingOver` bumps those pools (MD6, AR7);
  the gateway's `CreateCntlr` and `DeleteCntlr` guard the same range with
  the pool's revision (`cntlrLinkPlan`, `gateway.md` GW21). A clone of one
  of the pool's transfers created in another pool between the range and
  the write is not bumped, so that pool's requests keep the replaced cntlr
  as the clone's source path, and lack the replacement, until the pool's
  next revision, and a replacement of the primary leaves the copy waiting
  that long. Closing it would carry the pool's revision from the range
  into the op as an expected revision, which no other call of this worker
  passes (MD6). A known issue.
* **A planned handover of a primary that never serves its term is a
  takeover.** AR5 starts a handover only once the disabled primary reports
  its term served, and past `FenceRoundIntervals` `cntlr_interval`s of
  waiting it takes the primary over instead, with no release in HOLD or
  FLIP: its hosts' IO then fails on a path error and is retried on the new
  path, where a handover would have queued it, and the old primary tears
  its stack down by its own fence watch or when it learns its demotion
  (`architecture.md`, Failover). Each pass of the wait ends there (AR2), so
  the other reactions of the pool wait with it.
* **Two missed rounds in a row fail over a primary that is only busy.** A
  failover on its threshold needs two unhealthy verdicts in a row from the
  primary's rounds (AR10), so one missed or slow round, or one whose
  observation is too old, followed by a clean answer fails no primary
  over, however late that answer comes, and neither does a `Syncup*` reply
  that lists a converge still waiting. A round waits for no lock of the
  cntlr, since the agent answers it from its latest observation
  (`dnagent.md` SH25), but no read of the cntlr starts while a converge of
  it, or a syncup of its node that marks the node, is in flight
  (`dnagent.md` SH29, SH30). A converge that holds the cntlr's reads off
  long enough for the cntlr's latest observation to grow older than HL7's
  bound, or a read that takes that long on a loaded node, makes its rounds
  answer from an observation too old, and the worker judges no
  reachability: two such rounds in a row are two missed rounds all the
  same, and fail over a primary that still serves its hosts once its
  threshold has run out.
* **A startup longer than the start hold fails over the node's primaries.**
  An agent answers every round starting until its whole startup reconcile
  ends, and the reconcile converges every object of the node one after
  another (`dnagent.md` SH33). Past the cluster's start hold, counted from
  the first start of the start series, each such round is a missed round
  (HL8), so every primary with a failover candidate on a controller node
  whose reconcile outlasts the hold is failed over once its threshold has
  run out and two such rounds in a row have filled its run (AR5, AR10), and
  its cntlrs are replaced as AR7 says once the hold has passed and
  `cntlr_unhealthy` has run out from their health epochs, which the rounds
  missed while the agent was stopped may have set before it started. The
  hold is fixed when the cluster is created (`architecture.md`, Clusters),
  so a cluster whose controller nodes hold more pools than its hold covers
  needs a longer one at its create. A start series lives in its loop
  (HL8): a worker restart, a handoff, a restarted child, an idle or a
  refused conf begins a new one at the agent's latest start, so an agent
  that dies in its startup pass and starts again, or ends each pass and
  dies before a round is judged, is held up to one more start hold for each
  of them. A start after the node's data plane restarted is held not at
  all (HL8), so its primaries fail over at the usual time.
* **A restart of a controller node's `dnv_tgt` costs each of its primaries
  a new term** (HL8, AR5). A cntlr whose node's `dnv_tgt` restarted under
  its term reports its rows with `RES_REASON_DATA_PLANE_RESTARTED` and
  builds nothing under that term (`cnagent.md` CN39); the worker gives the
  node no start hold, and the pool serves again only under a new term, by
  a failover to a candidate or, with none, the re-promotion of the same
  cntlr. So every such restart, a planned one too unless each primary is
  handed over first, costs the pool the detection, the fence round and the
  new primary's lease wait (`dataplane.md`, Known limits), and while no
  worker drives the pool it stays down.
* **An object its node never came to know waits for its bound, and a node
  that does not know itself is not judged** (RW5). A side's or a cntlr's
  rounds answered unknown object give no verdict for the cluster's start
  hold, never less than `ObsMaxAgeIntervals` intervals, so a cntlr whose
  node never takes the syncup that lists it gets its health epoch only
  then; the count lives in the object's loop, so a worker restart, a
  handoff or a new child starts it again. A dn or cn loop never judges the
  answer: a node's own syncup makes it known, and a node whose store
  refuses that save — a new node, or one restarted on empty files —
  answers unknown object with no verdict and no end, its record keeping no
  health epoch.
* **While a leftover keeps every round re-sending, a round's own report
  counts in a run only when a converge of the agent's own made it, unless
  the agent's saves fail.** While the agent's saves succeed, each such round
  answers from the object's latest observation: the one the `Syncup*`
  before it stored, unless a converge the agent ran of its own stored a
  later one between that reply and the round. The loop saw the
  `Syncup*`'s observation on that reply, so a round that answers from it
  answers from no new one (RW23), and the `Syncup*` the round issues
  cancels the read the round starts (`dnagent.md` SH30), so no round
  answers from a read while those saves succeed. A primary's failover on
  its two-round run therefore waits until the leftover clears unless its
  rounds miss, answer from an observation too old or answer from reads
  while the agent's saves fail, and otherwise comes by its uncounted
  stretch of `cntlr_unhealthy` (AR10); and a DN's count compare (RW13)
  waits until the leftover clears the same way. A `Syncup*` reply's
  observation counts for nothing in the run because a converge's rows can
  read unhealthy while it waits (AR10); the case needs a leftover that
  lasts and an unhealthy primary at once. A row of the primary's own build
  that its converge keeps failing to cure is such a leftover, since the
  converge's reply and the read both name it — a call its data plane keeps
  refusing — so while the refusal lasts the primary's failover waits for
  missed rounds, for its uncounted stretch to reach `cntlr_unhealthy`, or
  for the operator's disable (AR5, AR10): its hosts wait that long, where
  the primary's threshold alone would have moved the role sooner. A
  condition only a read names, which the converge keeps failing on, brings
  a re-send on every other round at most (RW4 step 5), so one read in each
  cycle ends and its report counts. A leftover of a disk node or a
  controller node keeps no read of its sides or cntlrs from ending
  (`dnagent.md` SH30). A re-send the agent refuses for a failed save stores
  no observation (`dnagent.md` SH5), and while the agent's latest save
  stands failed a syncup cancels no read (`dnagent.md` SH30), so while the
  agent's saves fail the rounds of its objects can answer from reads, and
  those reports count.
* **The holds delay the cntlr requests, and at a failover or a replacement
  of the primary the sides too** (RW14, RW22, RW24): a side the sides-first
  hold waits for that does not report delays every cntlr request of its
  SP's fan-out but a demotion by up to one `cntlr_interval`, which RW9 lets
  be as long as `MaxHealthCheckInterval`, a failover's promotion included;
  a takeover whose old primary does not report its demotion applied holds
  its sides and its promotion for the whole `DemotionHoldTimeout` first,
  and a planned handover whose old primary does not report its release
  ended holds them for the whole `HandoverReleaseTimeout` first; either
  holds its promotion for RW24's fence round after that, up to
  `FenceRoundIntervals` more `cntlr_interval`s while a side that answers
  its rounds has not confirmed; and a replacement of the primary that RW22
  finds holds its sides and its new primary for the whole
  `DemotionHoldTimeout`, since the deleted cntlr reports nothing (RW22).
  What each hold costs, and the sides it leaves out, is RW14's. A
  failed-over primary is fenced before it has applied its demotion only
  when it does not apply it within that wait; hosts that follow the
  discovery log have dropped the path of one that cannot be reached by the
  end of the whole wait (RW22), a stale discovery view aside
  (`architecture.md`, Known limits), and one whose agent applies its
  demotion late answers host IO on its path with errors from the fence
  until it has applied it (`architecture.md`, Known limits). The leg
  removal race between a CN's detach and the disk node's removal of the
  side's export is narrowed, not closed, because the removal rides the dn
  role's `SyncupDn`, which the hold does not wait for; and the sp drain's
  twin of that race, which no hold orders because the drain waits on no
  agent (SPD13), is kept by decision.
* **A leg whose side confirms after the fence round starts missing from
  the promotion** (RW24). The round waits for every side whose latest check
  round got an answer, up to `FenceRoundIntervals` `cntlr_interval`s; a side
  that confirms later, or one whose check round went unanswered, is not
  waited for, and the promotion's request carries no confirmation of its
  leg, so the new primary does not attach it. The group starts without the
  leg only when its newest superblock does not call the leg healthy: it then
  runs a copy short until the relay of the side's later report re-sends the
  request (RW24), and the leg comes back by a copy. Otherwise the group, the
  groups after it in the slice and so the pool's term wait, pending, until
  that relay or an operator's forced start (`architecture.md`, Known
  limits), and no path serves the pool's hosts meanwhile; AR5 holds the new
  primary as settling for `cntlr_unhealthy` (HL2), and HL10 judges it
  unhealthy at `cntlr_unhealthy` after its promotion, its term not served,
  so AR5 moves the role then, to a candidate the election does not pass
  over, or AR7 replaces the cntlr where none stands. A disk node that cannot
  fence, or is so loaded that it misses its
  check rounds, costs every failover of its pools that bound while it stays
  so, and a wait for its confirmation where its leg is healthy in the newest
  superblock. The round never weakens the fence: an unconfirmed leg is never
  attached, so it takes no write of the new primary while the old one may
  still reach it (`architecture.md`, Failover).
* **A bad leg that its group's migration moves waits for that migration.**
  AR8 ends a group's migration before it repairs a leg of the group, but a
  COPYING migration that moves the bad leg itself is left to run
  (`migration_moves_leg`), its new leg taking the bad leg's place once the
  replace is whole; while its copy does not end — its new leg's disk node
  slow or failing — the bad leg stays the group's and the group runs a copy
  short, until the copy ends or an operator cancels the migration, after
  which the next pass repairs the leg as any other: the worker cancels no
  migration that moves the bad leg itself. A migration whose abort flag is
  set holds
  the group the same way until the primary drops its new leg
  (`migration_aborting`), and so does a WHOLE migration whose finish the
  primary's report does not prove (`migration_not_whole_now`, AR8) until an
  operator acts on the group's mirror.
* **A whole migration's old leg reads unhealthy, and the worker finishes
  the migration after `leg_unhealthy`.** Once the replace is whole the
  moved leg is in no slot of the running mirror while it stays in the
  group's `leg_list` until the finish, so HL2 sets its health epoch though
  its side and its disk node are well, and the status read lists it
  unhealthy; once `leg_unhealthy` has passed it is a repair candidate of
  its own, and AR8 finishes the operator's migration ahead of that repair.
  The end is the one the operator would make; the health record and the
  finish of an operator's object come with no one's choice.
* **A re-promotion can follow rows the worker itself marked unknown.**
  AR5's re-promotion of a pool's only cntlr (`repromoteDue`) reads the
  reasons of the primary's latest report (`termLost`), and a missed round
  marks the rows `RES_STATUS_UNKNOWN` and keeps their reasons (HL2): a
  cntlr that reported a restarted data plane or a lost lease and then
  stopped answering is promoted again under a new term, which reaches no
  one, and the promotion clears its health epoch, so AR7's replacement of
  it starts `cntlr_unhealthy` again from its next missed round.
* **A fault every cntlr meets that no reason names costs a failover or a
  replacement, and the second refusals that bound them are a memory.** A
  lost volume is no such fault, nor a volume's lvol the cn agent does not
  adopt, nor a created slice's store that does not load: the agent reads
  that lvol or store `ERROR` with its reason in a converge's report and in
  a background read's alike (`cnagent.md` CN13, CN14), so the volume's
  stack, or the store and the rows over it, is of HL2's shared-state class
  in every report of the primary — a lost lvol's once the td's record says
  it is created — and, while the primary fails on no row of its own, AR5's
  and AR7's first refusals keep the role and the primary where they are,
  its `err_epoch` set, every pass logging why, until an operator acts
  (`architecture.md`, Known limits); a primary whose rows a dead stream
  has marked `UNKNOWN` (HL1), or whose child, new after a restart or a
  handoff, holds no report yet, is not held by them (AR5, AR7). A fault
  that no reason names gives rows of the cntlr's own (HL2), so a primary
  failing on it is failed over, and the second refusal then keeps the role
  from going back to it while the new primary fails only on rows it failed
  on, until that hold has stood for `cntlr_unhealthy`, and then the role
  goes back once, whose failover holds with no end (AR5) — in an SP of two
  cntlrs, two failovers in all, and one more each time a new primary also
  fails a row of its own; in a larger one the role can first move on to a
  cntlr that has not held it.
  That refusal rests on the coordinator's record of the last failover it
  applied: a coordinator after a restart or a shard handoff, or the other
  owner of an overlap (VW7), has none, and once its own verdicts read the
  primary unhealthy for two of its counted rounds in a row, or for its
  uncounted stretch (AR10), it can fail over once more before it has. It
  compares rows, not causes: a new primary whose own fault fails only rows
  the old primary failed on is held as well, for `cntlr_unhealthy` from the
  hold's first pass, or with no end after a failover that bound released
  (AR5), or until an operator moves the role, every pass logging why.
  AR7's sole-primary variant takes the twins of both refusals, judged on
  the same report (AR7), and its second bounds the replacements: once a
  primary of an SP with no failover candidate has been replaced at
  `cntlr_unhealthy` over such a fault, by a cntlr that reads the same rows,
  that replacement is not replaced while it fails only on rows the primary
  it replaced failed on, from an error set within `cntlr_unhealthy` of that
  replacement — one replacement, rather than one per `cntlr_unhealthy` for
  as long as the fault lasts, each moving the whole stack of an SP
  with one cntlr to another CN; one more each time a replacement also
  fails a row of its own. That refusal rests on the coordinator's record of
  the last replacement of a primary it applied, as AR5's second rests on
  its record of the last failover: a coordinator after a restart or a shard
  handoff, or the other owner of an overlap, has none, and once its own
  verdict reads the replacement unhealthy it can replace it once more
  before it has. Neither record holds anything when the reaction it
  records was taken over a report with no `ERROR` row — a primary read
  unreachable, whose rows a dead stream has marked `UNKNOWN` (HL1), or
  whose child, new after a restart or a handoff, has had no reply at all,
  its verdict being a missed round (AR10) — so the reaction after such a
  one is not held either: a replacement read unreachable costs two
  replacements more, a restart or a handoff can cost two where it costs
  one, and after a failover over such a report the role can be handed back
  once more. So the replacements such a fault costs are bounded to one per
  coordinator that drives the SP, those exceptions aside. It compares rows,
  not causes: a replacement whose own fault fails only rows the old
  primary failed on is held as well, for as long as that fault lasts, every
  pass logging why.
* **A pool of one-leg mirrors has no automatic repair**: leg repair skips it
  (`no_redundancy`, AR8), since a group of one leg has no other copy to
  rebuild a new leg from, and the migration that could move a readable but
  sick side is an operator's tool (`CreateMigration`), not a reaction
  (Automatic reactions).
* **Reaction inputs are one pass old**: `err_epoch`s are read fresh each
  pass, but the stores' fields, the mirrors' readings, the rows AR5's and
  AR7's refusals read, the held legs, the terms served and the verdicts on
  repairs come from the primary's last Check reply, at most one interval
  old, which answers from an observation HL7 lets be up to its bound
  older. A reaction is late by at most that much; never wrong where the op
  re-validates, which it does not for what only a report holds, since no
  STM sees one: AR8's gate on the create and its healthy-leg test, which
  `CreateRepair` takes on the worker's word (MD6); AR5's and AR7's
  refusals, their row classes and the rows of the last failover or primary
  replacement, which `model.Failover` and `model.ReplaceCntlr` do not read
  again; AR5's reading of the served term before a handover; and AR6's
  reading of the store's use, which `model.GrowSlice` checks only against a
  pending grow — so a stale reading there can bring a failover, a handover,
  a replacement, a grow or a repair that a fresh one would refuse, or
  refuse one that a fresh one would allow (AR5, AR6, AR7, AR8): a row that
  turned since that observation is read as it was, though neither the gate
  nor the finish of a repair reads an observation older than the
  snapshot's revision (AR8). AR8's finish of a repair whose replace the
  report shows whole is only delayed by a report stale in time (HL7): that
  report is at or past the snapshot's revision and `FinishRepair` pins the
  `rep_id` (MD6), so it can only show less of the copy than a fresh one
  would. Steps that act on a report that no op reads again are only
  delayed by a stale one: AR8's finish of a WHOLE migration, since a
  replace shown whole has put every write on the new leg; AR11's moves,
  which `SetRepairStage` and
  `SetMigrationState` re-check against the stage, the id and the flag
  (MD6); AR15's marks, which a report of any revision proves; and AR16's
  end of a scrub request, on the primary's reading that names it done,
  since a reading names done only the request its scrub ran for. AR16's
  end of a request at its bound reads the group's mirror the same way, for
  the time it gives the group: a stale reading leaves a group an interval's
  wait where a fresh one would have it due again at once, or has it asked
  for once more where a fresh one would have it wait. A promotion adds no
  further case: from the moment RW14's release hands a failover's
  promotion to the new primary's child until that primary's reply to it,
  its last reply is still its standby's report, which holds no leg and no
  mirror, so AR8's gate holds the create for that window, the promotion's
  own round trip (AR1); and the pass reads no info at all while a hold
  keeps the promotion from the child (AR1). Nor does it hold for an
  `err_epoch` another driver stamped: AR10 holds a reaction until this
  coordinator's own verdict reads the object unhealthy, and a failover on
  its threshold until its verdicts on two of the primary's counted rounds
  in a row do, but the clock then runs from that stamp, which is the very
  record the op re-validates against (the partitioned-observer limit
  above, HL3). Nor is HL7's bound kept just after a pause in the primary's
  rounds: the first round after it answers from an observation of any age,
  to which HL7 gives no verdict but which becomes the latest known info
  (HL5), so until a later round answers from an observation made after
  that round, normally one interval later, the pass reads the stores and
  the mirrors from that older observation, and AR6, which waits for no
  verdict, can act on that use.
* **A disk node's own free count is compared, never reconciled** (RW13): a
  disagreement that two compares in a row see is logged, once until a
  compare agrees, and nothing corrects the record or the disk node's
  store; an operator sets `dnvctl dn inspect`, the agent's counts, beside
  `dnvctl dn get`, the record's (`operations.md`, Read a node's state). A
  disk node whose agent never reports its counts beside an `OK` store row
  is never compared, and no record says that the compare is not running.
* **Log volume**: at `--log-level debug` every round logs a client send and
  receive record pair per object (`grpc.md`, L1, L6), every pass and every
  re-read its etcd reads, and every heartbeat an `etcd put`; with thousands
  of objects this is the dominant log stream of the control plane, as it is
  for the agents. At the default log level a round that passes logs no
  message and the reads log nothing (`log.md` R9), so the heartbeat's `etcd
  put` and the records below are what an idle worker logs; a busy pool's
  log is still led by its `Syncup*` calls, whose request and reply stay at
  Info. A DN or CN that neither syncs nor changes health adds HL3's re-read
  of its record per `nodeRecordMaxAge` — an `etcd get`, at Debug, and for a
  DN a second one of its `DnRev` (RW13) — and that re-read again at each
  verdict while it fails. The worker's own per-object records are mostly
  event-driven: health transitions (`health changed`, the `unreachable`
  reason included — the `RES_STATUS_UNKNOWN` marking itself is in-memory
  and logs nothing, HL1), a `syncup result` per `Syncup*`, and a cntlr's
  `cntlr settled`, about once per acquisition of the primary role. Among
  those that recur every round for as long as their cause lasts: an
  unreachable object's `check stream open failed`, `check stream send
  failed` or `check round failed` (the revision loop's own records, which
  the Log records above do not list and on which no suite asserts:
  `integtest/round_counts.sh` counts them from a run's copied logs, and the
  e2e suite's many-pools case, the one stage that runs it, reads them from
  the worker's log to log the rounds of its build); the `syncup result` of
  each `Syncup*` that RW4 step 5 re-issues, paired with a `syncup leftover`
  or a `syncup rejected` while its reply still carries the leftover or the
  rejection (RW5; a leftover only a background read's verdict still names
  is paired with neither) — a stale revision after an etcd restore repeats
  its `syncup rejected` at Error every round until the revision in etcd
  reaches the agent's, and a failed save repeats its own at Error on each
  round that re-sends the refused request (RW5); a `dn conf missing` or
  `cn conf missing` while the node's `DnConf` or `CnConf` is absent or
  names another node (RW13); a `late observation` while an object's
  observations stay older than an interval (HL7), at Debug while the round
  passes and at Info once it is stale, which as a rule comes once per round
  beside each `syncup rejected` of an object the agent holds, a stale
  revision's and a failed save's among them, since a refused reply carries
  no observation (HL7); and a `health write failed` while a health write
  keeps failing (RW12). The sp coordinator's pass adds its own, at Warn for
  a reason that holds until an operator acts (Log records), in these
  amounts: failover's once per pool — AR5's `reaction skipped` with `no
  candidate`, say, for as long as a primary due for failover has no
  eligible candidate, or `shared_state`, `same_error` or
  `candidate_refuses` for as long as the error or the refusal that holds
  one lasts, AR5's `same_error` until its hold has stood for
  `cntlr_unhealthy` unless its failover was itself released by that bound,
  or `term_not_served` while a planned handover waits —, cntlr
  replacement's once per cntlr — AR7's `shared_state`, `same_error` or
  `candidate_refuses` once the primary it holds is due for replacement,
  beside AR5's, or alone while a `primary_unhealthy` longer than
  `cntlr_unhealthy` has not yet run out —, auto-grow's once per slice
  (AR6), leg repair's once per candidate leg (AR8), so a dead DN adds one
  record per affected leg per pass, and a refused add's `repair stage
  skipped` once per repair (AR11).
* **A reaction pass reads the pool from etcd every interval.** The pass
  starts with a fresh snapshot of the SP (AR1), which
  `model.LoadSpWithoutNodes` reads by point reads of the `SpConf`, its
  revision key and every cntlr, slice, subsystem, transfer, clone and
  migration it lists, one range each for its thin devices and its repairs
  (MD3), and a keys-only scan per clone for its bitmap chunks — so a
  handful of reads for a pool of two cntlrs and two slices and a few dozen
  at the cntlr and slice ceilings, plus one for each subsystem, transfer
  and migration and two for each clone, each point read and each record
  decoded from a range logged as an `etcd get`, and each range, the
  keys-only scans included, as an `etcd range` (`log.md`, etcd), once per
  `cntlr_interval` per pool; the records of the nodes its legs and cntlrs
  sit on are read only by a pass with a step that needs them (AR1), and
  each coordinator's first pass waits a random part of one interval, so the
  pools of one worker are not read in step. The cost is steady, and nearly
  every pass acts on nothing. A cluster with no room adds the scans: every
  pass scans the capacity index once for each grow that is due, and once,
  or twice when the scan's second tier runs, for a cntlr replacement that
  is due and for each group whose leg repair waits for a DN, a later scan
  the same pass's empty one shows empty excepted (AR2).
