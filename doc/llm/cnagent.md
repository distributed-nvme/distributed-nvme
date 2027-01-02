# cnagent.md — the cn role of `dnv-agent`

This document owns the cn role of `dnv-agent`: package `cnagent`, which
serves `ControllerNodeAgent` and builds each cntlr's stack in the node's
CN-role `dnv_tgt`, the cn-only flags of `cmd/dnv-agent` and the role's test
hooks. The mechanism both roles share — bootstrap and lifecycle, the local
store and its row, the revision and conf gates, the lock hierarchy,
`ResInfo` tracking, the bound on the agent's own OS calls, the clone
bitmap-chunk store, the check-stream rules, the observations and the check
of the node's `dnv_tgt` (`dnagent.md`, Shared mechanism — package `agent`)
— and the `cmd/dnv-agent` command, its node check, gather and test build
included (`dnagent.md`, `cmd/dnv-agent` — cobra + viper), are
`dnagent.md`'s and are not restated here. This document leans on
`dataplane.md` for the contract with `dnv_tgt` (the process model, the
client and its error classes, the checks at connect, the names of the
objects the agent makes and their attribution, the failover timers), on
`schema.proto` for the service and its messages, and on `architecture.md`
for the controller node's stacks (Controller node, common; Primary cntlr;
Standby cntlr), the common agent rules, live-state reporting, teardown by
sweep and the procedures the agent takes part in (Failover; A data-plane
restart).

## Scope and placement

Package `cnagent`, at `agent/cnagent/`, is the cn role: `CnAgentServer`
serves `ControllerNodeAgent` for one controller node, the contract of
`architecture.md`, `service ControllerNodeAgent`. In the node's CN-role
`dnv_tgt` it builds, per cntlr, the stack of `architecture.md`, Primary
cntlr, or the host side of Standby cntlr, and it sweeps what no held request
wants. What it may import is `layout.md`'s (Dependency rules); agents never
talk to etcd. Every call to `dnv_tgt` runs
on the agent's `rootCtx` under the trace id of the call that asked for it
(`passCtx`), never on a gRPC call's context, so a call the worker cancels
never cuts a sequence of calls in half (`architecture.md`, Common agent
rules, Error capture). The client of `dnv_tgt` carries concurrent calls:
cntlrs of different pools converge at once (CN1), within the converges'
share of its connections (CN64).

### Files

`agent.go` holds the options, the server and its state, the startup pass,
the view of the node's `dnv_tgt`, and the loops of the fence watch, the
store test and the data plane; `server.go` the RPC handlers, the check
streams, the observations and the background reads; `intake.go` the
syncups' gates and intake, the names a request wants, the prompt set and
the sweep's grace; `files.go` the local store files; `probe.go` one pass's
reading of `dnv_tgt`; `converge.go` the pass and its order, the waits and
their waiters, and the background tasks; `rows.go` the rows, the typed
fields and the reading of the node at a pass's end; `redrive.go` the
re-drive rule (CN63); `reach.go` the dial memo of the disk nodes'
listeners (CN10); `deposed.go` the term
step, the deposed teardown and the fence watch; `hostside.go` and
`gates.go` the host side, the park and the gates; `gatewatch.go` the gate
watch (CN65); `nospace.go` the hold on no-space (CN66); `legs.go` and
`mirrors.go` the legs and the mirrors; `store.go` the concat, the slice
store, the re-stack and the data bitmaps; `volumes.go` and `snapshots.go`
the volumes, stripes and snapshots; `clones.go` the clones and the
transfers; `serve.go` the serving; `release.go` the standby and the
release; `levels.go` the levels; `sweep.go` the sweep; `rpcs.go` the other
RPCs; `testhooks.go`, `testhooks_dnvtest.go` and `testhooks_product.go` the
test hooks (CN61, CN62). The file list is a guide; package boundaries are
binding.

## `cmd/dnv-agent cn`

CN-CM1. The `dnagent.md` CM2 flags gain two cn-only flags. `--capacity`:
the capacity budget in bytes this CN is willing to host, which `GetCnSize`
answers (CN3); zero means "use the control-plane default" (`DefaultCnCap`,
the largest budget), so the flag is optional. It is a string flag held to a
plain decimal number (`capacityFromViper`, `dnagent.md` CM3).
`--leg-src-addr` (config key `leg-src-addr`, environment variable
DNV_AGENT_LEG_SRC_ADDR, as `dnagent.md` CM3 binds every flag), empty
by default: the leg source address, the source address of the node's
connections to the legs' disk nodes and to clone sources (CN10,
CN18) and of its agent's dials. Empty, every attach names no source
address and a dial binds none, and the machine's routing table picks
the address. The setting gives the connections their source address
and does not choose the interface: the routing table still picks it.
`--tgt-socket`, which both roles take, defaults to the socket the CN-role
unit gives its process (`DefaultTgtSocket`; `dataplane.md` DP6). The test
build adds `--test-hold-dir` (CN62). `addCnFlags` adds them, and `dnv-agent
check cn` takes every flag of `cn`. The dn does not take them.

CN-CM2. `runCn` is the cn's start (`dnagent.md` CM4): the values every role
requires, the log level, then the role's options (`cnOptionsFromViper`):
the local store, `--capacity`, the host-facing listener of the four
transport flags, a client of the node's `dnv_tgt` over `--tgt-socket` with
`TgtConns` connections (CN64), the
leg source address (`LegSrcAddr`), and in the test build the hooks
(`cnTestHooks`). `ValidateOptions` refuses, before anything starts or
touches the node, an empty socket, a transport other than TCP
(`NvmeTrTypeTcp`), an address family other than ipv4 or ipv6, a listener
with no address or no port, and a leg source address that is no IPv4 or
IPv6 literal or is the unspecified address. The process's `OsClient` gets
the leg source address as its dial source (`SetDialSource`; `osclient.md`,
DialTcp), so the agent's dials leave from it too. The agent does not test
at its start that the machine holds the address, so that an interface that
comes up late does not end the agent; an address it does not hold fails
every attach and every dial, which the legs' rows name, and the
node check names the cause (`dnagent.md` CM5). Nothing reads
the address to decide anything: no row, verdict, fence record,
worker rule or etcd record carries it. The shared lifecycle then
runs the server with its prepare step, its startup pass (CN2), the
registration of its service and the join of its background work
(`WaitBackground`, CN36).

## The cn role — package `cnagent`

### Locks and background work

CN1. **Lock mapping** (`dnagent.md` SH10 to SH13). The startup pass and a
`SyncupCn` take the node write lock, but a newer `SyncupCn` that only adds
cntlrs (`addsCntlrsOnly`: it keeps every pointer, adds one or more and
carries the same `qos_ratio`), which takes the node read lock and the CN's
own object lock, so that two of one CN run one at a time and none waits for
the converges in flight. `SyncupCntlr`, `PushCloneBitmap`, a cntlr's
background read, a waiter's commit (CN36), the fence watch of a cntlr
(CN34), `GetThinDeviceBm` and the locked half of `InspectGrp` take the
node read lock and the cntlr's object lock; a CN's background read the node
read lock alone. `GetCnSize`, `GetCnStore`, the info reads, the check
rounds and the counters of `GetCntlrInfo` (CN23) take none, and neither do
the hydrators, the data-bitmap responders and the scrub watches, which make
calls to `dnv_tgt` only, a hydrator's reset of a silent source aside
(CN53). Cntlrs of different pools converge at once under
the node read lock, the startup pass `startupWidth` at a time; within one
pass the slices of a pool build at once, `passWidth` at a time, unless a
slice is stacked again in place (CN45). The fence watch takes a cntlr's
object lock only when it is free. A cntlr a round stopped keeps its lock
until its teardown ends, in a task of its own that holds that lock and a
read hold of the node lock, both taken by the round and handed over, the
read hold with `TryRLock`, which never waits, or in the round when no task
can take it; the task never takes the node lock itself, so that it never
waits behind a node writer, and a node writer waits for it (CN34). The
server's own maps are guarded by a leaf mutex never held across a call. Two
node-scoped locks are held across calls, inside a pass's locks, around what
passes of different pools would otherwise race on: `cloneSrcMu`, which a
store's load holds shared, so that the loads of a pool's slices still run at
once, and a clone-source controller's detach holds alone from its fresh look
for an lvol that reads the controller's namespace bdev to its detach call
(`cloneSrcDetach`, CN52), taking it only when it is free (`TryLock`): a
detach never waits for a load, and so never holds the node's later loads
behind it, as a writer that waits on a `sync.RWMutex` would, and while a
load runs the detach is not sent and a later pass sends it; and
`selfPathMu`, which a namespace change holds
from its look for the paths of this process's controllers into the
subsystem to the change, and the attach of a clone source's path to the
agent's own listener holds around its call (CN16). A holder of `selfPathMu`
may take `cloneSrcMu`, never the other way round, and no other lock is taken
under either.

CN36. **Waits of a pass, and their waiters** (`architecture.md`, Common
agent rules, Waits inside a converge). Every poll of one pass — an object's
wait to leave a listing, a gate's transition, a host removal's wait for its
controllers — stops at what is left of `common.InCallPollBound`, counted
from the pass's first poll (`pollLeft`), so that the polls of one pass
together never reach the worker's deadline of the call; a fence watch pass's
wait between its cntlr's stop and its teardown (CN34) moves that start on by
as long (`resumePolls`), so that it counts only the pass's own time. A poll
so stopped
leaves its object as it is: its step reports it not done, and a waiter or
the verdict asks for the rest. Two waits go on in a background waiter
(`spawnWaiter`), at most one per key: a host removal's, per subsystem and
host, up to `common.BackgroundPollBound` from its begin (CN33), and the
lease wait, per cntlr, keyed by its term and its end (CN50). When its wait
ends the waiter takes the node read lock and the cntlr's object lock, makes
a pass of its own, and settles (`commitWait`): it writes its result only
while the held request and the persisted state are those it began under; a
`dnv_tgt` that did not answer, or that the agent refuses, makes the lease
waiter try again, and a lost or deposed cntlr (CN39, CN34) ends a waiter.
Every background task of a cntlr — its waiters, responders, hydrators and
scrub watches — is named under the cntlr (`bgTasks`): a dropped cntlr's
tasks are cancelled under the node write lock and not waited for, since a
waiter may wait for that lock. The fence watch's teardown task of a cntlr
(CN34) is named apart and holds the node read lock, so it never runs while
a cntlr is dropped. The process's end cancels every task and joins them
all with the background reads (`WaitBackground`).

CN64. **A converge's share of the connections** (`convergeCtx`,
`TgtConns`; `dataplane.md` DP10, DP11). The agent's client of its
`dnv_tgt` has `TgtConns` connections, twice `passWidth`. The calls of every
converge, a cntlr's, the CN's and the startup pass's, run on a context
marked bulk (`convergeCtx`, `tgt.WithBulk`), and the converges of the node
together hold at most the client's bulk share, half of its connections,
which is what one step of a pass makes at once. A call that is not a
converge's runs on a context not marked and is never kept waiting by
converges alone: a background read, a waiter's poll and its commit
(CN36), a data-bitmap responder, a hydrator, a scrub watch, the fence
watch's rounds and its teardown tasks (CN34), the read-only node pass of a
`SyncupCn` that only adds cntlrs, and the calls of `GetThinDeviceBm`,
`InspectGrp` and the counters of `GetCntlrInfo`. A converge's call waits
first for its place in the share, then for its connection, never holding a
connection while it waits for its place, and both waits last only as long
as the converge's context, the process's (Scope and placement); a call
whose wait for its place that context ends fails with an error that names
the share. Reason: one slow pool, its stores loading or
its legs attaching to a disk node silent to new connections, each call
bounded by its own timeout only, would otherwise hold every connection,
and the reads of the node's other cntlrs, whose observations the worker
counts missed once they are late, and the fence watch would wait behind
it.

### Startup and the node's `dnv_tgt`

CN2. **The startup pass** (`Reconcile`; `dnagent.md` SH1, SH33). `Prepare`
begins the starting state. The pass lists the local store and waits until
every term and made file loads (CN37), then for a `dnv_tgt` the agent
accepts (CN38), looking again every `tgtRetryInterval`; meanwhile every
reply says the agent is starting and names what it waits for
(`startingReply`). It compares the process's instance with the one
`StoreFileTgtCn` holds (`agent.SeeInstance`), and then, under the node write
lock, loads every CN file, every cntlr file its CN's held request names, the
term and made files and the clone chunks of the held cntlrs (`loadStore`),
and removes the probe files. A cntlr file whose CN file did not load, or
whose CN's request does not name it, is neither loaded nor deleted: its
revision is the cntlr's revision floor, which the cntlr's next `SyncupCntlr`
must reach (CN8), until a request of it is accepted. The pass then converges
every CN, then every cntlr, each cntlr's confirmations timed from that
moment (CN40), and stores every observation. It saves the instance only when
every converge of the pass ran completely: the probe and every listing
answered, the process is accepted, no cntlr is lost and the conf gate
refuses no stored request (CN8; `keepInstance`);
otherwise the first complete converge after the start saves it
(`convergedUnder`). It then ends the start and starts the fence watch (CN34),
the data-plane loop (CN38) and the store test loop, which writes at the probe
path of the first CN the agent holds, and tests nothing while it holds none
(`dnagent.md` SH35).
Every grace starts with the process and its prompt set is empty, so the
pass's sweeps remove nothing (CN21). Only a listing of the local store that
fails is fatal (`dnagent.md` SH3).

CN37. **The safety files block the start.** A term file is a cntlr's term
gate (CN35) and a made file the record of what the node created of a pool
(CN59), the forced-start attempts among it: a start without one of them
could serve a lower term, start a group by force a second time or create an
object twice. So a term or made file that does not load is never skipped,
unlike a request file: the start stays starting, its replies naming the
file, and lists and loads again every `tgtRetryInterval` until every such
file loads or is gone (`waitSafetyFiles`); a person mends or removes the
file.

CN38. **The `dnv_tgt` the agent trusts** (`dataplane.md` DP18, DP19;
`dnagent.md` SH36). The agent judges its node's process with
`agent.CheckDataPlane`: its API version, its instance, its build
(`agent.BuildRefusal`: the product agent refuses the test build) and the
CN role's requirements (`DataPlaneCn`; `checkDataPlane`): at its start it waits for a process it accepts (CN2),
and each refusal is logged once per change. Every pass reads
`dnv_tgt_get_info` first, with its listings (CN28), and judges the instance
it reads (`seeInstance`): another instance, or a process the agent refused
before, is checked again. An accepted new instance is a restart of the data
plane: every later stamp says so (`Startup.MarkRestarted`), and the
instance is saved after the next complete converge (CN2). A process the
agent refuses, or one the check could not judge, keeps the refusal, and for
as long as it does, at the start or at any time after it, the agent answers
every call as one that starts (`starting`; `dnagent.md` SH33), the details
naming the refusal, with its start time unchanged, and a round starts no
background read. A converge or a read that meets such a process builds and
removes nothing: a syncup answers `ReplyCodeStarting` with the reason and
stores no observation, the request it saved staying the desired state
(`refusedReply`); a read stores nothing; a pass of the fence watch or of a
waiter does nothing. While the agent refuses a process, the data-plane loop
(`startDataPlaneLoop`) judges it again every `tgtRetryInterval`
(`judgeDataPlane`), and calls nothing while the process is accepted; each
refusal is logged once, and so is a process accepted again. A pass whose
`dnv_tgt_get_info` does not answer is not judged: it builds nothing, its
condition naming it.

CN39. **A cntlr lost with its data plane** (`architecture.md`, A data-plane
restart). A request that makes the cntlr the primary at a term its term
file holds under another `dnv_tgt` instance finds the stack of that term
gone with its process: the cntlr is lost (`pass.lost`). It keeps the
standby shape (CN54) and builds nothing; it reports the rows of its host
side and of the lost stack's mirrors, concats, stores, volumes and clones'
sources (no leg row: a leg's row is the leg's health, `dnv-worker.md` HL2),
every one `RES_STATUS_ERROR` with `RES_REASON_DATA_PLANE_RESTARTED`, so that
a pool with no host-facing subsystem shows the loss too, and its info
carries no typed field, so its pool fails over (`dnv-worker.md` AR5); its
term file stays as it is, and its converges are not complete (CN2). A
request at a higher term ends it: the term step enters that term under the
current instance (CN35). A standby builds no stack under any term, so it is
never lost: its next pass makes its host side again.

### `GetCnSize`

CN3. `GetCnSize` answers `--capacity` as it is, zero meaning "no budget of
its own" (the control plane takes `DefaultCnCap`), and the machine's host
name, read at every call (`dnagent.md` SH34). It takes no lock, touches no
`dnv_tgt` and cannot fail, so it answers while the agent starts too.

### `SyncupCn`

CN4. **The gate.** A `SyncupCn` is gated by its revision against the held
request of the CN (`dnagent.md` SH8); there is no other gate. It marks and
cancels as `markNodeSyncup` says (`dnagent.md` SH30): a request newer than
the held one, or of a CN the agent does not hold, marks the node and
cancels every read of the agent; a re-send at the held revision, or one that
only adds cntlrs, cancels the CN's own read alone; a stale one marks and
cancels nothing; and while the store's latest save failed an admitted one
marks the CN and cancels nothing.

CN7. **Persist first, then drop, then sweep.** The request is saved
(`dnagent.md` SH5) before it becomes the CN's desired state; a save that
fails refuses it (`ReplyCodeSaveFailed`). Each held cntlr whose pointer the
new list does not name is then dropped (`dropRemovedCntlrs`; `dnagent.md`
SH7): the names its request wants go to the prompt set (CN21), its
background tasks are cancelled (CN36), its request and chunk files go, and
its state and lock entry are dropped; its term file stays until nothing of
its pool is left on the node (CN21). Then the CN converges (CN5). A newer
request that only adds cntlrs (CN1) is saved and held, and its rows are
read with the node sweep judging only, since it removes nothing.

CN5. **The CN's converge.** The CN's converge, and its background read,
check the process (CN38), run the node sweep (CN21; judging only in a read)
and report the CN's rows (`architecture.md`, Live-state reporting):
`listener_info`, an error unless the node's `dnv_tgt` has a transport of
the agent's `--tr-type` (`nvmf_get_transports`), `local_store_info`
(`dnagent.md` SH35) and the accepted process's `data_plane`. The host-facing
listener itself is added per subsystem by the cntlrs (CN16). A CN's read
also writes the store's probe file while the store refuses writes.

CN6. **QoS is accepted, persisted and not applied.** `qos_ratio` is saved
with the request and programs nothing, and no row reports it
(`architecture.md`, Controller node, common).

### `SyncupCntlr`

CN8. **The gates**, in order (`cntlrGates`): the CN's held request must list
the cntlr's pointer (`ReplyCodeUnknownObject`; a `SyncupCn` introduces it
first); the revision must not be below the held one, or for a cntlr the
agent does not hold below its revision floor (CN2; `ReplyCodeStaleRevision`);
the term must not be below the cntlr's term file, which the agent holds
whether or not it holds the cntlr's request (`ReplyCodeStaleTerm`): an agent
never serves an older term again; and the conf must be one the worker
writes (`validateCntlrConf`: `agent.ValidateBdevConf` and
`agent.ValidateCntlrNqns`; `ReplyCodeInvalidConf`, logged as an invalid
stored conf; `architecture.md`, Common agent rules, Conf gate). The gates
write nothing. For a cntlr the agent does not hold they run under the node
read lock alone, so a refused request leaves no lock entry
(`dnagent.md`, Concurrency — `locks.go`), and they run again under the
object lock. `markSyncup` marks the cntlr and cancels its read before any
lock, but for a request the gates refuse against the held one, which marks
nothing, and while the store's latest save failed, when it cancels nothing
(`dnagent.md` SH30). A stored request the conf gate refuses, which only a
file written by hand or by an agent of other rules carries, converges and
sweeps nothing of its cntlr; every converge and read of it logs an invalid
stored conf and reports an empty `CntlrInfo`, no row and a clean sweep, so
its check rounds answer OK and nothing asks for a re-send (Known limits).

CN40. **The intake.** The admitted request is saved (`dnagent.md` SH5)
before it becomes the cntlr's desired state, then held, and its revision
floor ends. The names the held request wanted and the new one does not
(`wantedNames`, by role and level) go to the prompt set (CN21). Its receipt
is the agent's monotonic time when the call arrived, and its confirmations
are timed by it (`noteConfirmations`): for each leg the request confirms at
its term for this cntlr's host NQN of that term (CN10), the receipt of the
first request at that term that carried the confirmation; a request at a
higher term starts the times again. A request at the held revision is saved
and applied again: the worker sends one when a side's report changes the
confirmations or a transfer's derived parts (`architecture.md`, `service
ControllerNodeAgent`). The converge then runs (CN9), and its observation is
stored before the reply (CN20).

CN9. **The pass and its steps.** A converge of one cntlr is one pass: one
probe of the node (CN28), the held request, the term file, and the pass's
steps, each step's output feeding the steps above it. The steps carry the
numbers by which the rules of this document and the role's code cite them;
a primary's pass runs them in this order:

* step 2, the probe (CN28), as the pass begins;
* steps 1 and 3, the term step (CN35): the term gate again, then the old
  stack's teardown or the release in HOLD, and the term file;
* step 4, the host side (CN16) and the transfers' side (CN17), each
  namespace's gate made with no base (CN49): every ready namespace's ANA
  group inaccessible while the level keeps no optimized listener or the term
  is not served, else the parked ones', and, at a level that keeps no gate
  base, every ready gate released;
* step 5, the relayed fence, and step 6, the leg controllers (CN10);
* step 6b, the clones' sources (CN18);
* steps 7 to 10 of each slice: step 7, its mirrors (CN12), with 7a the
  forced start (CN42), 7b the leg step (CN43) and 7c the fill rate and the
  scrub (CN44); step 8, the concat, and step 9, the store (CN13, CN45);
  step 10, the data bitmaps (CN46);
* step 11, the volumes and stripes (CN14, CN15), and step 11b, the
  snapshots (CN47);
* the park (CN41), which has no number;
* step 12, the gates' bases and modes (CN49) and the transfers' gates
  (CN17), and step 12b, the clones' hydration and detach, a clone latched
  for deletion's forced detach included (CN52);
* step 13, the serving (CN50), and step 14, its ANA step (CN51); then the
  end of the pass's re-stacks (CN45);
* step 15, the cntlr's sweep (CN21), then the pass's deferred actions.

A pass whose `dnv_tgt_get_info` did not answer, or whose process the agent
refuses (CN38), builds and removes nothing, step 15 included. A lost cntlr
(CN39) takes the standby shape (CN54) with no term step. Otherwise, when the
term step lets the build run, a primary whose term is not deposed (CN34)
runs steps 4 to 14, until a step finds the lease of the term lost on the
node, which deposes the term there (CN34), and any other cntlr takes the
standby shape. Every pass
but the first kind ends with step 15, a lost cntlr's and one whose term step
builds nothing included. A layer the level does not keep ends the build there
(CN19), and the sweep removes what is above it. A background read, a
waiter's commit and the fence watch each make a pass of their own, with its
own probe and rows.

CN28. **The probe.** A pass reads the node once as it begins (`NewProbe`):
`dnv_tgt_get_info` and the listings of every object kind the agent makes
(bdevs, NVMe controllers, mirrors, concats, stores, gates, subsystems,
stripes and member views), at once, and, as a step asks, the lvols of a
store and the listeners of a subsystem. A step that changes an object reads
it again or notes what its call answered, so the probe follows the pass. A
listing that did not answer is never read as empty: a lookup in it answers
"not known", a step writes an error row naming it and builds nothing over
it, and a sweep removes nothing in that pass (`dataplane.md` DP16), but
for a gate step 4 removed before the listing was read (CN21). At the
pass's end a converge reads every listing again (`Refresh`), and the
reading (`readRows`) writes, from the node as the pass leaves it, every row
no step wrote and every typed field (CN60), so a converge and a read report
alike: a step writes only the conditions it finds — an error, a wait, a
difference — and the reasons its decisions establish.

CN29. **Error capture** (`architecture.md`, Common agent rules, Error
capture). A call that fails marks its object's row `RES_STATUS_ERROR`, or
`RES_STATUS_PENDING` where it waits on something else, with what failed,
and the pass goes on with what does not depend on it; the steps above a
failed one in its slice wait for the next pass. An answer that did not come
is never read as a refusal or an absence: the object is read again, and a
call that did not answer and applied all the same is taken as applied
(`dataplane.md` DP14). A condition of the whole cntlr — the term, the old
stack, the lease wait, the release, the process — has no row of its own
and shows on each host-facing and transfer subsystem row whose own status is
not as bad (`rowSink.Pool`).

### The term

CN35. **The term of a primary's stack** (`termStep`; `architecture.md`,
Failover, new_primary step 1). A cntlr's stack is built under one term, the
pool's term its request carries, and its term file (CN59) records that
term, the `dnv_tgt` instance under which the agent entered it, and whether
it is served. The step, before anything is built:

* refuses a term below the term file's again (an error condition, nothing
  built);
* lists the pool's objects on the node (`poolObjects`); a listing that did
  not answer builds nothing and does not raise the term, since whether an
  old stack stands is not known;
* under a request in HOLD, runs the release of the served term's stack
  (CN55) in place of the teardown below;
* otherwise tears down an old stack by the deposed teardown (CN57): any
  stack object on a standby, but a clone source's controller a teardown
  keeps for another pool's reader (CN55); on a primary, a stack with no
  term file, built under a lower term, or whose mirrors run at another
  term, are frozen or do not hold their lease, and a gate that follows the lease of a lower term
  and still has its base (a HOLD that saw no FLIP), so that no host IO
  passes before the new term is served; a primary whose mirror at the
  request's term has lost its lease, or whose gate follows the lease of that
  term and reads it lost, is deposed first (CN34). A teardown that is not
  done builds nothing, and its condition and verdict ask for the next pass;
* writes the term file at the request's term, under the pass's instance,
  served false, when it holds a lower term or none; a save that fails builds
  nothing under the term.

Only then does the build run, so nothing built under a lower term is ever
served again, and the new term is written only once what the older one
built is gone or released.

### The host side

CN16. **The host side** (step 4; `hostSide`; `architecture.md`, Primary
cntlr, Host-facing subsystems). For each subsystem of the request:

* a subsystem (`nvmf_create_subsystem`) with the request's serial, or the
  serial of its id when it carries none (`NvmeSerial`), the request's
  model, or `NvmeModel`, at most `common.MaxNsCntPerSs` namespaces, ANA
  reporting, no host but those it is given, and the controller ids of the
  cntlr's slot (`common.CntlidRange`). A listed subsystem of another model,
  or one open to any host, is foreign: an error row, never touched. One
  whose serial or controller ids differ is deleted and made again, logged
  with the cause, but not while a gate of it holds IO, which leaves its row
  pending;
* first, an nsid the request gives to another namespace than the one whose
  gate holds it is freed when that gate is one the sweep removes by its
  rules (`freeReusedIndexes`, CN21): a gate of this pool that no held
  request wants (`droppedGate`), past its grace or in the prompt set,
  while every listing the pass has read so far answered; so a request that
  drops one namespace and gives its index to another builds the new one in
  the same pass;
* per namespace, a gate (CN49) with no base, then the namespace over it
  (`nvmf_subsystem_add_ns`): its nsid and its ANA group the namespace's
  index, its uuid and nguid the record's. A namespace of that nsid over
  a dropped namespace's gate that did not go (its release waits, or its
  grace runs) leaves the new namespace's row pending, a wait of CN63, and
  the gate a leftover of the verdict; one over any other bdev, or of
  another identity, is an error row, never changed;
* the agent's listener (`nvmf_subsystem_add_listener`) with every ANA group
  inaccessible: only the ANA steps move a group (CN51);
* the allowed hosts: a missing one added at once
  (`nvmf_subsystem_add_host`), an extra one removed as CN33 says.

A host-facing NQN that the held requests of several cntlrs of the node name
is built by one of them alone (`nqnOwner`: the one whose subsystem's serial
the existing subsystem carries, else the first by pool and cntlr); every
other builds nothing under it, and the reading gives each its subsystem row
with `RES_REASON_SHARED_NQN` (`architecture.md`, Live-state reporting), and
every other its namespace and gate rows as errors with that reason, since
they are not built. The namespaces whose gate and namespace stand are the
pass's ready ones. The namespaces come before the listener and the hosts:
the target reports a volatile write cache for a subsystem with no
namespace, and works its report out again from the namespaces' bdevs only
while no controller is connected, so a host let in first would keep
reading a write cache on that path (`architecture.md`, The write cache).

A namespace of a subsystem is added (`nvmf_subsystem_add_ns`) or removed
(`nvmf_subsystem_remove_ns`) only while no controller of this process reads
the subsystem through the agent's own listener (`nsChange`). A namespace
change makes the target send each controller of the subsystem a
namespace-change notice, and SPDK's host answers it with a Get Log Page that
it waits for by polling its admin queue on the reactor, up to its admin
timeout of 30 s, as does the path that reads no changed-namespace list: a
host of this process waits there for its own target, which runs on that
reactor and never answers, so the node does nothing for that time and loses
the lease of every term it serves (`dataplane/docs/upstream/`, draft 26,
which names the code of SPDK v26.09). A path counts only
while it can be connected (`selfPathsOpen`, on the subsystem read afresh):
the subsystem has the agent's listener, and admits the path's host or lists
a controller of it; a path into a subsystem with no such listener, as a
transfer subsystem made again has until its namespace stands, or of a host
off the list with no controller left, is no reader, since the target
refuses its connect, and the listener and the hosts come only after the
namespaces in the pass of the subsystem's cntlr. Before the change each
path that counts is detached and the change waits until the controllers'
listing shows none and the subsystem lists no controller of their hosts
(`dropSelfPaths`, the record "cn self paths detached before a namespace
change"); a controller whose every path is one of them is detached whole
only when it is a clone source of the pass's own pool and nothing of the
node reads its namespace bdev (CN52). A clone source of another pool is not
detached whole, since that pool's pass may open an esnap clone over its
bdev between the look and the detach, and any other controller is never
touched; such a controller is looked for before any detach. While a
controller holds an add — one of those, a clone source of the pool whose
bdev something reads, or one whose detach found `cloneSrcMu` held (CN1) —
the add waits, a pending row and a wait of CN63 that a read finds cleared
once its probe shows no controller that holds it (`selfPathsHeld`), since
nothing need bring this pool a request when that controller goes, as when
another pool's pass detaches its clone source (a store load leaves no trace
in a listing, so a read names the add the load held at once). A call of the
look or of the detach that did not answer or did not end (a listing, a
path's detach, the wait for the paths to go stopped at its bound, CN36)
leaves a failed step's pending row (CN30), which every verdict names until
a converge adds the namespace. A removal that waits leaves its gate a
leftover of the verdict. The look, the detach and the change hold the
node's `selfPathMu`, which the attach of a clone source's path to the
agent's own listener takes too (`cloneAttach`, CN1), so that no such path
comes back in between. Only a clone source's controller can read a subsystem of this
process: a leg's controller reads a disk node's `dnv_tgt`, another process,
and a clone's source is a transfer (CN17) or any other subsystem at the
clone's own paths (`architecture.md`, Common validation), which is a
host-facing subsystem of this node only when an operator names one as the
source and admits a clone-source host to it, and then the rule above holds
it too. A transfer subsystem is read so whenever its source pool has a cntlr on
the node of the cloning pool's primary; it gets its listener and its hosts
only once its one namespace stands, so that no controller, of this node or
another, is connected when that namespace is added, its namespace never
goes alone, and the subsystem goes whole (CN17). A subsystem's delete raises
no such notice: SPDK disconnects every controller of a subsystem before it
drops its namespaces. An ANA change raises another notice, which bdev_nvme
answers by reading the ANA log page itself, without waiting (the same draft
names the code of both).

CN33. **A host taken off a list** (`ensureHosts`; `architecture.md`,
Primary cntlr). A host the request no longer allows is removed only once
every gate of the subsystem's namespaces is idle — no queue, no transition,
and a gate that holds IO only in mode fail_all (`gateIdle`) — since the
target ends a removed host's controllers only once the IO on their queue
pairs has ended (`dataplane/mirror/design/CONTRACTS.md`), and IO a gate
holds ends only with its hold; until then the row is pending, naming the
gates. The removal (`nvmf_subsystem_remove_host`, its
wait `common.RemoveHostTimeoutMs`) takes the host off the list and its
controllers with it: an answer that the controllers outlived the wait means
the host is off the list, and the agent polls its controllers until none is
left; any other refusal leaves the list unknown, and it is read again. The
poll runs in the call (CN36) and then in the waiter of the subsystem and
host, up to `common.BackgroundPollBound` from the pass's first removal; the
subsystem's row reads pending while that waiter runs, and the waiter logs
the removal once the controllers are gone. A waiter that reaches its bound
logs that the host's controllers remain, the record "cn host's controllers
remain", and ends: the host is off the list, so no later pass finds a host
to remove, the row reads as the list does, and nothing watches those
controllers again (Known limits). Transfer subsystems remove their hosts the
same way, on the same clock of the pass.

CN41. **The park** (`parkGates`; `architecture.md`, Namespace suspend
semantics). A namespace is parked while the pass keeps it effectively
suspended (`parkedNs`): its suspended flag, or a transfer with auto-suspend
naming it, unless a clone with auto-resume fills its volume. A clone fills
it once its copy started, by its record (`parented`) or on the node (every
slice's lvol an esnap clone of its source, as `CloneInfo.parented` reports
it, CN60), and while the pass does not refuse it (CN14): a clone not
started yet keeps the park, since the primary may still refuse it and its
volume serves only what it holds until its lvols read the source, and a
refused clone fills nothing (`cloneUnparks`). A clone latched for deletion,
which the request carries until its record goes (CN52), unparks nothing,
its latch having cleared the destination's suspended flags. A converge
decides the park after the host side and again once the volumes stand, so
that a clone the volumes step refuses parks its destination in that pass
and one whose lvols it gives their source unparks it; a read decides on
its own listings. `GetCnStore`'s parked list (CN32), the gateway's restore
check and the agent fake's `GetCnStore` take the records alone
(`nsParked`): every clone with auto-resume that is not latched fills its
volume there, `parented` unread. A start seen on the node that is not
recorded yet, and a refusal, are the destination's own listings, which no
record carries; so the pass's park only ever parks more than that rule, and
the held list and the restored state are compared by the same rule. The
agent fake's readings park by the pass's rule, its clones lever's
`parented` standing for the node's esnap listing (`dnv-worker.md`,
Integration test plan). The fence watch round's
screen takes the records alone too, and its locked pass the pass's park
(CN65, test f). On a
primary, before the gate step, each parked ready namespace's ANA group goes
inaccessible first, so that the target fails new IO, then its gate fails
every IO with ANA Inaccessible (mode fail_all), then the gate drains what is
in flight: a suspend of `parkDrainMs` whose action resumes, then a resume. A
drained gate's namespace is recorded at the request's revision, which the
reading reports as `parked_drained` (CN60); a gate with no base, or
suspended, has nothing in flight and counts as drained once in fail_all, and
one drained under an earlier request and in fail_all since is recorded at
the new revision with no drain. A mode fail_all that a hold's deadline set
is no park: the agent sets its own. A drain that does not end is a
pending row, and the next pass drains again; an unparked namespace's record
is dropped, so that a later park drains again.

### The legs and the mirrors

CN10. **The legs: the relayed fence and the leg controllers** (steps 5 and
6; `architecture.md`, Failover, new_primary steps 3 and 4). The fence step
makes no call: a leg is confirmed iff the request carries its fence
confirmation at the request's term for this cntlr's host NQN of that term
(`legConfirmedByReq`; `leg_id_to_fence`, relayed by the worker from the
sides' reports). A leg whose side is not provisioned reads
`RES_STATUS_PROVISIONING` and one not confirmed reads pending; neither is
attached. A confirmed leg gets a controller (`bdev_nvme_attach_controller`,
`LegCtrlrName`) to its leg subsystem at its side's listener, under the host
NQN of the term, with the options `legCtrlrLossTimeoutSec`,
`legReconnectDelaySec` and `legFastIoFailTimeoutSec`: a lost path is
reconnected until the loss timeout gives its controller up, and its IO
fails at once meanwhile, as the process's initiator retries no IO
(`dataplane.md` DP7), so that the mirror's leg deadline judges the leg; the
legs attach `passWidth` at a time, within the converges' share of the
connections (CN64). Each attach also carries its own Fabrics
Connect bound, the pool's leg deadline (`connectTimeoutUs`), which ends a
Connect of the admin queue or of an IO queue pair that the target does not
answer, at the attach and at every reconnect. Reason: SPDK's own default
differs between its debug build, which bounds no Connect, and its other
builds, and with no bound a Connect that is never answered keeps a reset
from ending; a pool's leg deadline is fixed at its create, so a kept
controller needs no new value. An attach is made from the leg source
address (CN-CM1) when the agent has one of the leg's address family
(`hostaddrFor`, which compares the transport's `adr_fam` in either letter
case), else it names no source address: SPDK parses the source address in
the destination's family, so an address of the other family would fail the
attach. This rule and CN18 own the per-attach options of the leg and
clone-source controllers. A controller already listed is kept once its
namespace bdev is listed, whether or not the request confirms its leg
again: its host NQN carries the term, which no other cntlr or term
carries, and a confirmation holds for its term. It is kept whatever source
address it reports and whatever bound it carries: the leg source address
applies to the attaches the agent makes, and no pass detaches a controller
for its source address. A listed controller to another subsystem or of
another host is an error row, left alone. An attach that did not answer is
read again, and a controller listed after it is kept.

A controller bdev_nvme gave up (the loss timeout, which also ends a
reconnect that hangs) is attached again by a converge alone, so a cntlr's
read tests whether one would succeed. In a read of a primary that is not
deposed, a member or a joining leg whose side is provisioned, that the
request confirms, that the lineage rule does not hold, whose last row is not
a failed attach's and that has no controller gets one TCP dial of its side's
listener (`legDials`): its row reads missing with what the dial answered
(`legGone`), and when the listener answers the read names the leg under the
re-drive rule (CN63), so that the worker sends the same request again and
its converge attaches the leg and its leg step puts it back in its mirror
with no change of the pool; while the listener does not answer, or no dial
ended, nothing is named. A leaving leg, which its record's abort takes out
of the mirror, and a held leg are never dialled; a failed attach keeps its
row, which CN30 names each round. One read dials each distinct address
once, the addresses in parallel, each dial bounded by
`common.LegDialTimeoutMs` and the read's wait for its dials by
`legDialWait`. The agent keeps one memo of the dials for the node (`reach`,
`reachResult`), which a standby's reads and converges share (CN60): at most
`legDialWidth` dials at once, one per address at a time; a read reuses a
result no older than `legDialFresh`, a standby's read none its cntlr's last
pass got (CN60), a converge any result the memo holds, dialling only an
address it holds none for; an address whose
dial still runs past the wait answers its last failure no older than
`legDialStale`, so that a node cut off from more disk nodes than it dials at
once reports every one in every read; a dial runs on the process's ctx, so
that a read a syncup cancels spoils no result another read waits for. A
dial leaves from the leg source address when the agent has one (the
OsClient's dial source), so it tests the path the legs use. It proves only
that the listener answers TCP (Known limits) and decides no attach and no
fence: only a confirmed leg is attached, by a converge, under the host NQN
of the term.

CN12. **The mirrors: started before created** (step 7; `bringUp`;
`architecture.md`, "Make sure all groups are available"). Each slice's
groups are brought up in order, the metadata group's first, each mirror
`MirrorName` with the array UUID `GrpUuid`, the pool's lease group and term,
the legs' deadline and the fill cap; a group whose mirror does not run stops
the groups after it in that pass. A listed mirror of another array UUID is
an error row, never touched; one that does not run at the request's term is
pending. A mirror that runs at the term and that neither the record nor the
made file calls created is entered in the made file before anything is
built on it. A mirror that does not run is:

* started by force when the request asks for it at its term (CN42);
* else started (`dnv_mirror_start`) when the group's record or the made file
  says the group is created;
* else, its attached legs' superblocks read (`dnv_mirror_read_superblock`,
  the valid slot with the larger key), started when one carries the group's
  array — unless they show a create that never completed (every member
  attached and read, every superblock of the array at the first generation
  without the orderly-stop mark, and a member that carries none or another
  array's), which is created again; a read that fails, does not answer or
  finds a newer version counts as one of the array: the group waits,
  pending, neither started nor created. A slot whose read failed may hold
  the leg's newest superblock: the leg counts as one of the array when its
  other slot holds one, and as a read that failed otherwise, never as a leg
  with no superblock, and a create is never made again over it;
* else, with every member attached, created (`dnv_mirror_create`, wipe),
  which overwrites whatever superblock a leg holds, this array's own
  among them: the tests of this rule, not the create, keep it off an array
  that lives; the made file records
  the create once it answers, and nothing is built on the mirror or
  reported before that save holds.

Every create, also one made again, first zeroes the start of the mirror's
data area on every leg, where the slice store puts its super block, and
only then writes its superblocks (`dataplane.md` DP7). A create made again loses nothing: the mirror
registers its bdev only once every leg carries its first superblock, so a
member that carries none means nothing was ever built on the mirror. A
create that fails, its zeroing among them, is an error row, and the next
pass decides again.

Every start, ordinary or forced, carries the group's array UUID, so that a
given leg of another array is named whatever the other legs carry. An
ordinary start also carries the group's forced-start term as its floor: the
larger of the request's `Group.forced_term` and the term the made file holds
as acted for the group (CN42); a start whose newest superblock is older is
refused and the mirror row is pending with `RES_REASON_BELOW_FORCED_TERM`:
it waits for a leg the last forced start kept.

A start is given every attached leg of the group, its members and its
joining and leaving legs, so that the superblocks judge each (`leftOutBy`):
a refusal that names a given leg as unreadable or with a superblock slot not
read, as removed from the array, or as of another array starts again
without that leg, whatever its role; a joining or leaving leg is also left
out for the mirror's other refusals that name it with `EINVAL`. A member
named for two legs of one leg UUID or an inconsistent geometry is not left
out: the mirror never writes such a state, and of two legs of one UUID it
cannot tell the true one. No leg the refusal does not name is left out, the
calls of a pass are at most the legs given, and a pass keeps no memory of
the legs it left out: each pass gives every attached leg again. A member
left out is a pending row, a joining or leaving leg an ok row, each naming
the verdict, and the start logs the legs it left out (`start_left_out`).
This is safe for every set of legs given, by the mirror's start rule and
the anchor rule (the comment at `startMirror` holds the argument); the one
lineage the anchor rule does not join is a forced start's, which the floor
closes. A start that misses a healthy leg, or that is left with no leg,
waits, pending, naming the legs left out and why; it is an error row once
every leg of the group is attached and legs were left out (nothing can
still arrive, and the worker may move the role). Any other refusal is an
error row that names the legs left out before it. A left-out leg is then
the leg step's (CN43): the old leg
of a completed replace is left alone, a member the mirror removed or that
carries no superblock is added again, a member of another array is an
error row and nothing is written to it. The legs given to the start that
answered, or to a create, at the term are kept for the serving (CN50). A start or create that did not answer
and runs at the term all the same is taken as made. Each running mirror then
gets its leg step (CN43), its fill rate and its scrub (CN44), in this pass,
the one that started it included; a mirror the pass started gets its leg
step last, once the slice's concat, store and token 0 (CN46) have gone as
far as they go, its status read again first, so that a fill the step starts
(an add, a replace, a compare re-add) is answered from the loaded store
rather than with every region.

CN42. **The forced start** (step 7a; `forcedStart`; `architecture.md`,
Repairs, Forced start). A group whose forced-start mark names the request's
term, and whose attempt the made file does not hold for that group and
term, is started by force (`dnv_mirror_start` with force and the group's
array UUID, no floor) from the leg the mark names and the further legs it
gives, every one attached, else the group waits with no attempt recorded. A
given leg the mirror refuses as removed from the array or as of another
array is left out, and the start made again with the rest, while more than
one leg is given (`forcedLegs`, the loop the dry run uses too, CN31), each
such leg a pending row that says whether the start without it ran; a
forced start has no start rule behind it, so a leg it cannot read is never
left out: that refuses the start. The attempt is saved in the made file
before the first call. A refusal the mirror marks as having written nothing
drops it, and the next converge at that term tries again; a refusal without
that mark, a call that did not answer, a crash or a restart keeps it, so
that no second attempt is made for the same group and term once one may
have written; once it is held, the group follows CN12 again. A forced start
that ran, or a mirror found running started with force at the mark's term
while its attempt is held, is recorded as acted in the made file before
anything is built on it: the primary reports it (CN60) and an ordinary
start of the group takes its term as a floor (CN12). A forced start never
creates.

CN43. **The leg step** (step 7b; `planLegs`, `legStep`; `architecture.md`,
Repair, Migration). Each running mirror's slots are matched to the request's
legs — by the leg's namespace bdev, else by its slot UUID (`Leg.uuid`) — and
each leg's role read from the records: a member of the group's leg list; a
joining leg, the new leg of the group's repair or of a migration of one of
its legs, in place of the leg it replaces; a leaving leg, such a new leg
while its record asks for the abort. The decisions, issued joining legs
first, then members, then leaving legs, then the slots no leg names:

* a member healthy or filling is left; failing or removed, it waits; one in
  no slot, or out, that is attached and reachable is re-added
  (`dnv_mirror_readd_leg`), else it waits; a member being replaced is the
  joining leg's;
* a joining leg in no slot whose old leg is healthy is put in its place by
  the mirror's replace (`dnv_mirror_replace_leg`, wipe, no deadline, as
  `replaceDeadlineS` asks, so that the mirror never drops a new leg whose
  copy goes on and no pass starts that copy again, however long it takes;
  a copy that stops ends by the mirror's leg rules, which drop a new leg
  that fails, or by the cancel or abort that makes it a leaving leg);
  whose old leg is out, it is added (`dnv_mirror_add_leg`, wipe) while the
  mirror uses fewer slots than `maxMirrorLegs`, the old leg removed (`dnv_mirror_remove_leg`) once the
  new one is healthy, and at `maxMirrorLegs` the old leg is removed first
  and the add left to the next pass; whose old leg is in no slot, it is
  added while a slot is free, an error otherwise; whose old leg is failing
  or removed, it waits. A joining leg filling is left, healthy has its old
  leg removed while that holds a slot, and out and reachable is re-added;
* a leaving leg filling is failed (`dnv_mirror_fail_leg`), out is removed,
  healthy stays — the copy completed, and its record ends whole — and in no
  slot is done;
* a slot no leg names that holds a leg of this pool is removed when out and
  failed when filling; a slot no leg names that is out, carries a UUID and
  has no bdev — the slot of a member that left the request with its bdev
  gone, as a start sets it from a superblock that holds the leg out after a
  forced cancel of a migration (`architecture.md`, Migration) — is removed
  by that UUID, which the mirror resolves first, once every member of the
  group in the request holds a slot or carries its recorded UUID; any
  other is left and logged. Only members count for that test: a member
  whose bdev is not attached and whose UUID is not yet in the record (the
  record gets it a pass after the first report) cannot be told from such a
  slot, while a joining leg with no slot must not hold the removal back,
  since in a group of three legs the stray slot is what keeps that leg from
  getting one. Two legs of the request can still lose their out slot to
  this rule, each at the cost of one more copy: a joining leg with no UUID
  in the record yet, whose add then starts again with wipe; and a leg,
  member or joining, that the agent itself removed and added again with
  wipe, whose slot the mirror gave a new UUID that the record and the
  request carry only a worker pass later, when its bdev goes inside that
  window. Removing an out slot loses
  nothing: an out leg is no source of any read.

A fill the mirror stopped because no healthy leg could be read in a region
(the status's `fill_stop`, which names the leg that was filled) is not
started again at once: the agent keeps, per leg, the stops it saw (told
apart by the mirror's instance and the stop's count) and the time before
which no re-add, add or replace of the leg is made, `fillBackoffBase` after
the first stop, doubled after each further one, at most `fillBackoffCap`.
While the wait lasts the leg's row is pending and names the region, the leg
that could not be read and when the next attempt is due, and a read names
nothing for it; once it has passed a read names the leg step again. The
wait holds only for the instance that stopped: a mirror started again tries
at once. The memory is the process's alone (Known limits): a stop found for
a leg the agent started no fill of since it began is taken as seen, with no
wait. The count of stops starts again once the leg's slot is healthy, the
last stop staying seen, and the memory is dropped once the group no longer
names the leg. No region is skipped: a fill still ends at the first region
it cannot read.

A re-add that did not answer, or that the mirror refuses as busy, is tried
again by the next pass, and one it refuses as done, the leg healthy or
filling already, counts as done. One refused because the leg holds no usable
superblock, was removed from the mirror or is no member of it is removed and
added again with wipe; one refused for a superblock of another array or
geometry, for a superblock of a newer version than the mirror reads
(`readdUnread`), or because a superblock slot could not be read writes
nothing and is an error row; one refused because another
lineage wrote the leg is judged as below. A removal that did not answer, or
that the mirror refuses as busy, waits, pending; one refused because the leg
is the mirror's last healthy one is an error row, and the agent never
removes that leg. `dataplane.md` DP15 says which of these answers are read
from the message's text.

A joining leg is never wiped while its superblock cannot be read (a slot
not read included) or carries the array's superblock naming itself a
healthy member, a copy an earlier
primary completed (`wipeGuard`): it waits, its row pending with why, which
a repair's verdict says too (CN60). Such a superblock older than the
running mirror (by
term, then generation), whose leg holds no slot of the mirror and is not the
joining leg's (the slot UUID the record holds for it), is a leftover of a
leg the array dropped, removed while it could not be reached, at the head of
a new side on extents that leg's side held (a disk node zeroes nothing,
`dnagent.md` DN36): it guards nothing (`staleSuperblock`). A re-add the
mirror refuses because another lineage wrote the leg reads the leg's
superblock (`lineageHold`): a forced-start record that no lineage
confirmation of the group names (leg, forced term and generation) holds the
leg, as does a superblock that cannot be read (a slot not read included),
which holds it with no record; a held leg is left alone, its row pending with
`RES_REASON_LINEAGE_HELD`, logged once per hold and reported in
`held_leg_list`; otherwise the leg is removed and added again with wipe, the
add left to the next pass when the mirror has not freed the slot. A hold is
forgotten once the leg's re-add or remove-and-add runs, its slot is healthy
or filling, or the group no longer names it. A refused add, replace, re-add
or remove that leaves an error row, a joining leg that finds no slot free,
or the wipe guard, is the refusal the agent keeps for the leg's record,
which a repair's verdict reports (CN60). In the test build a leg whose
hold is set is attached and left alone, pending.

CN44. **The fill rate and the scrub** (step 7c). The pool's fill cap
(`fill_rate_mib_s`, zero for none) is set on each running mirror whose
status differs (`dnv_mirror_set_options`); a refusal is logged, never a
row, and the next pass sets it again. A group whose scrub request epoch
(`scrub.request_epoch`) differs from the one the agent saw end has its
scrub started (`dnv_mirror_scrub`) unless one runs — after token 0 is given
again from the store's used clusters (CN46), since the bitmap of the
mirror's start misses what the store allocated since — and a background
watch of the cntlr reads the mirror until the scrub ends, then records the
request's epoch as the scrub's `done_epoch` (CN60). A scrub refused as busy
is watched. A restart forgets what ended: the next pass watches a scrub that
still runs, or starts another.

### The slices

CN13. **The concat and the slice store** (steps 8 and 9; `architecture.md`,
Primary cntlr, Per slice). The concat (`ConcatName`) lays the slice's
running mirrors end to end, the metadata mirror member 0, with the alignment
of the pool's store cluster and mirror region: made (`dnv_concat_create`)
over the metadata mirror and at least one data mirror, or appended to
(`dnv_concat_append`) by the running mirrors it does not hold; it waits,
pending, for every mirror of a slice whose store is not created, since a
new store spans every group, and for the mirrors a created store spans,
and one whose members are not a prefix of the slice's mirrors is an error
row. The store (`SliceStoreName`) is never made over what may be one:

* a store the node lists on the concat under the slice's name is adopted,
  whatever the record says, and entered in the made file when neither the
  record nor the made file calls it created; one of that name on another
  bdev is an error row;
* else the concat is loaded (`bdev_lvol_load_lvstore`, timed by
  `common.StoreLoadTimeout` of the store's metadata pages), and a store of
  the slice's name that loads is adopted;
* a store of another name on the concat, loaded or listed, is not the
  slice's: on a slice never created it is unloaded without writing
  (abandon), then the store is created; on a created slice it is an error
  with `RES_REASON_STORE_LOAD_FAILED`;
* a load that answers EILSEQ, "no valid store", which a damaged super block,
  a super block whose layout cannot be used or a mask of used pages,
  clusters or blob ids that does not fit it also gives, or a store whose
  create never completed, is followed by a create only on a slice that
  neither the record (`Slice.store_created`) nor the made file calls created
  (`bdev_lvol_create_lvstore`: the pool's cluster, `ClearMethodNone`, the
  metadata region of member 0, `max_growable_size`), which writes zeros
  over the metadata region alone; the made file records it before anything
  is built on it or reported;
* on a created slice a load is never followed by a create. A load refused
  with EILSEQ (the blobstore's super block not valid, a mask of used pages,
  clusters or blob ids that does not fit it, its metadata that does not
  replay, or a store whose create never completed), ENXIO (a blobstore of
  another type) or EINVAL (the store's super blob with a uuid that is not
  valid or no valid name, or an lvol with no valid name) says the base
  holds no valid store (`storeInvalid`): an error with
  `RES_REASON_STORE_LOAD_FAILED`, which the verdict does not name. Any other
  refusal (EBUSY, a load or create in progress on the base, as a second load
  after one the client gave up on meets; EEXIST, ENOMEM, ENODEV, EIO and the
  rest) proves no store that is not valid: an error without the reason of a
  step whose call failed (`rowRef.Failed`), as a load that did not answer
  is, so the verdict names it and the worker sends the request again; it is
  the cntlr's own error (`dnv-worker.md` HL2). On a slice not created, a
  refusal other than EILSEQ is such an error too.

On a slice never created whose metadata mirror the pass created, the first
load reads zeros where the store's super block goes (the create zeroes the
start of the mirror's data area, CN12), so it answers EILSEQ whatever the
legs held before, and the store is created in that pass with no unload.

Then the store must be listed with its metadata region the size of concat
member 0, and it grows (`bdev_lvol_grow_lvstore`) to a concat that grew,
within `max_growable_size`: past it the slice stops; a refused grow is the
store's error row, the store serving at its old size; a grow that leaves
fewer data clusters than the concat gives is pending. The reading gives the
store's row and typed fields (CN60). `unloadStore` unloads clean or
abandoned, retried on EBUSY and ENOMEM `storeUnloadTries` times; a store
not found counts as gone, and EIO as unloaded without its clean state.

CN45. **The re-stack in place** (`restack`). A slice whose concat lost a
member (closed or removed, or whose mirror the node does not list), or one
of whose clone lvols opened degraded while its source is back (a load is
what opens it), is stacked again in place in the same pass: the pool's
gates that pass or hold IO are suspended (`storeRestackDeadlineMs`, action
resume), the stripes over the store deleted, the clones' hydrators stopped,
the store unloaded clean and the concat deleted, and the steps after build
the slice again. While any slice of the pass is stacked again the slices
build one after the other. A re-stack is logged; one whose store does not
come back has the gates it suspended released and their ANA groups set
inaccessible at the pass's end (`restackEnd`), and the concat's row asks for
a takeover. One whose store comes back needs nothing more: its gates resume
at the gate step, or at their deadline.

CN46. **The data bitmaps** (step 10; `architecture.md`, "Make sure all
groups are available"). Each mirror the slice started in the pass gets token
0 (`dnv_mirror_set_data_regions`, in pieces of `BitmapPieceBytes`): the
regions that hold a used cluster of the store
(`bdev_lvol_get_lvstore_used_clusters`, every page), mapped through the
concat's layout, and every region of the metadata mirror. A responder per
running mirror (`storeResponder`), a background task of the cntlr started
as the mirrors' step ends, reads its mirror every `storeResponderPoll` and
answers each data-bitmap request it has not answered, under the mirror's
instance, with the regions read after the request and the request's token.
A superset is always safe for the resync and a fill, which copy or compare
more and lose nothing; a scrub over a superset can count never-written
space as mismatches (`architecture.md`, The scrub). So whatever cannot be
read — no concat, no store, a member off the region grid — is answered
with every region, and a token 0 that fails or is refused is logged and leaves that mirror's resync
over every region, never an error row, which would fail the pool over for a
slower resync. A responder ends with its mirror, when a teardown stops it,
or with its cntlr.

### The volumes

CN14. **The volumes** (step 11; `volumes`; `architecture.md`, Primary
cntlr). A volume is a thin lvol (`VolumeLvolName`) in each slice's store, of
the volume's size split evenly over the slices in whole MiB. Its lvol in a
slice is never made over what may exist:

* one the request (`ThinDevice.created`) or the made file calls created
  must be listed, else its row is an error with `RES_REASON_VOLUME_LOST` and
  it is never made again; one that lists degraded (an esnap clone opened
  without its source: degraded or with no bdev; another lvol: listed
  degraded) is never present: while a clone of the request that the agent
  does not hold detached names its volume it waits, pending with
  `RES_REASON_SOURCE_FAULT` (`pass.srcWait`), for its source and a load of
  the store (CN45), and otherwise it is an error with
  `RES_REASON_VOLUME_DEGRADED` (`volDegradedRow`): it has no bdev, SPDK
  does not detach it, and only the volume's delete ends it. Either way the
  volume gets no base and its gates no attach, and a read writes the same
  row;
* one not created that is listed is adopted only when it is what this
  agent's create leaves — an empty thin lvol of the volume's size, no clone,
  snapshot or esnap clone (`volAdopt`) — and entered in the made file;
  anything else is an error with `RES_REASON_VOLUME_NOT_ADOPTED`, nothing of
  it deleted;
* only an absent one is created (`bdev_lvol_create`, thin), and the made
  file notes it before anything is built on it or reported; a create that
  did not answer is read again by the next pass, which adopts what it
  left.

A clone's lvol not yet created is an esnap clone of its source
(`bdev_lvol_clone_bdev`; CN18), and one listed is adopted when it is an
esnap clone. A clone's created lvol, the volume made before its clone
(`CreateClone` names a thin device that exists), is given the source as its
parent (`bdev_lvol_set_parent_bdev`; `volCloneParent`) while it is a thin
lvol with no parent that holds no cluster: it keeps its UUID, so its gates'
base stays, and serves the source's data at once. A parent is set, and an
esnap clone made, only for a clone whose copy has not started — its record
carries neither `Clone.parented` nor `deleting` — and that the agent does
not hold detached, and only in a pass that found every slice's store up and
its lvols listed (a slice's lvol waits, pending, "for every slice's store")
and no slice refusing. Such a clone is refused (`cloneRefusal`,
`pass.cloneRefused`) when every slice's store is up and its lvols list and,
in any slice, its volume's lvol is listed, is no esnap clone, and holds a
cluster, is a clone of a snapshot, is a snapshot or is not thin; or,
whatever the stores, when its source has another size (CN18): its source
row reads `RES_STATUS_ERROR` with `RES_REASON_CLONE_REFUSED` and says why
(`destination holds data: ...`), no lvol of the volume gets a parent, no
hydrator starts, its `CloneInfo` shows neither `parented` nor `detached`,
and the volume is built as a volume with no clone, which serves what it
holds unless the pass parks its namespaces (their suspended flag, a
transfer with auto-suspend): a refused clone's auto-resume unparks nothing
(CN41). The refusal is decided again in every
pass from the listings alone, so a converge and a read write the same row:
it holds while a slice's lvol that is no esnap clone holds a cluster, is a
clone of a snapshot, is a snapshot or is not thin, or while the source's or
a view's size differs (CN18). A refused clone is ended by its forced delete
(`DeleteClone` with force); a destination whose every cluster was freed
again (a whole-cluster discard of a plain thin lvol frees its clusters) is
no longer refused, and the next pass that reads every store starts its
copy. The parent sets of a
pass run under the suspend of every gate that reads the volume
(`volParentBarrier`, as the detach's: `cloneDetachDeadlineMs`, action
resume; the gates resumed once every slice's lvol is built), so that no
host write lands on a slice's lvol between the read that finds it empty and
its parent set: set over a cluster a host wrote, the parent would leave the
cluster's other blocks zeros where the source has data, and nothing after
it tells. Under the suspend every slice's store is read again and the
refusal decided again; right before each parent set the gates must still
be suspended and the lvol is read again. An lvol that a write reached
meanwhile gets no parent and the next pass refuses the clone, the slices
parented before it left esnap clones for the forced delete to detach; a
gate that passes IO again stops the parent sets before the slice, and a
suspend that fails sets none. Each such wait is a pending row that the
verdict names (`rowRef.FailedPending`), so that the worker sends the next
converge. A clone whose copy started never gets a
parent again: a slice's lvol with no external snapshot is a detached slice,
empty or not, adopted as such when the volume is not created yet, and an
lvol of it not listed is lost (`RES_REASON_VOLUME_LOST`). A clone latched
for deletion makes no esnap clone: its listed lvol that is no esnap clone is
adopted only as `volAdopt` adopts, or as a detached slice when its copy
started, and its absent lvol is created plain. A clone's lvol that waits on
its source not ready (not attached, its bdev not there, or opened degraded)
is pending with `RES_REASON_SOURCE_FAULT` (`volSourceWait`); when every lvol
that keeps a volume's base waits so, the rows built over the base say the
same (CN18), and over several slices a stripe the node does not list reads
`RES_STATUS_MISSING` with the reason; a stripe the node lists (the volume
made before its clone) reads as the listing gives it, as when the base
waits on anything else. A volume's base, which its gates attach to, is its
lvol at one slice and its stripe over several (CN15); a snapshot volume's
base comes only once it is created (CN47).

CN15. **The stripe** (`volStripe`). Over several slices a volume is a stripe
(`StripeName`, UUID `StripeUuid`) over its lvols in slice-index order, with
the pool's stripe unit: made (`dnv_stripe_create`) when absent, and adopted
only when it is online with the request's members, unit and size, every
member present. A stripe in another state is pending (it is going away);
any other difference is an error row and nothing is deleted: the converge
does not heal a stripe. The stripe holds nothing on disk, so every primary
makes it again at its bring-up with the same name and UUID.
`deleteStripe` deletes one only once no gate holds it (EBUSY: pending).

CN47. **The snapshots** (step 11b; `snapshots`; `architecture.md`, Thin
devices). A snapshot volume of an origin is, per slice, a hidden read-only
lvol (`SnapshotLvolName`) and a thin clone of it, the volume's lvol; once
taken, the origin's lvol is a clone of the hidden one too. The step
classifies each snapshot volume of the request from its created flag, what
each slice's store lists and the made file's note of a take:

* created, its lvol in every slice: its base, for the gate step;
* created, its lvol missing somewhere: `RES_REASON_VOLUME_LOST`, never made
  again;
* not created, noted taken under the request's term, its lvol in every
  slice: adopted, its rows OK;
* not created, with any piece: torn — every piece deleted, then taken
  again: over several slices its stripe first, then in each slice the
  volume's lvol, then the hidden lvol, whose one clone, the origin's lvol,
  takes its clusters back with no copy; a delete refused as busy waits for
  a later pass, a hidden lvol that has more than one clone is an error row
  and the volume stays torn, and any other failure is an error row, which
  makes the store suspect unless the delete wrote nothing (CN48); a delete
  left to a later pass holds the take off for `snapRetry`, as a failed try
  does;
* not created, with no piece: taken.

A take waits, pending and with no call, until its origin is in the request
and created, the origin's lvol stands in every slice, is no esnap clone (a
clone still hydrating: the take waits for its detach) and its chain ends in
no external snapshot, every store has the free metadata pages a take needs
(`snapMdPagesNeeded`), no store is suspect (CN48), no failed try is within
`snapRetry`, and every gate of the origin on the node is active, has no base,
or is suspended with nothing that resumes it but this agent
(`snapTakeBlockers`); a read of the origin that fails or does not answer
makes the take's rows a failed step's (CN30), and a wait that can clear is
named under the re-drive rule once a read sees it cleared (CN63). The take
is a barrier: every active gate of the origin on the
node — its namespaces' and any other whose base is the origin's lvol or
stripe, a transfer's or a dropped namespace's — suspends with
`snapDeadlineMs` and the action resume, held meanwhile in the cntlr's
barrier set, which the gate step does not resume; then each slice's
origin lvol is snapshotted (`bdev_lvol_snapshot`) inside the window, no
slice once the window has come within `snapWindowGuardMs` of the
suspend's deadline (half the deadline when that is shorter), the
gates are checked to have stayed suspended by that one suspend, they are
resumed, each hidden lvol is cloned as the volume's lvol
(`bdev_lvol_clone`), and the take is noted in the made file under the term
before the rows say the volume is there. Anything that goes wrong in the
window calls the take off: the gates resumed, what it made deleted, no new
try for `snapRetry`. A snapshot volume's base is added only once the
request says it is created: the take's rows say it is there, the worker
records it created, and only then is its namespace attached, so that no host
writes a snapshot volume another primary may still find torn and delete.
Below the store levels no take runs, and the uncreated snapshot volumes'
rows read suppressed (CN19).

CN48. **A suspect store and the hidden snapshots.** A store is suspect once
an lvol snapshot, clone or delete of the snapshot step fails with anything
but a refusal that writes nothing: no snapshot, clone or lvol delete runs on
it, the sweep's included, until the agent loads it again (`storeSuspect`),
so that a failed metadata operation does not spread. The collection of
hidden snapshots (`snapGcStore`) deletes, to a fixed point, every hidden
lvol with at most one clone — with none its clusters are freed, with one the
clone takes them — but the hidden lvol of a snapshot volume not yet created
(the take or the torn rule owns it) and of a created volume whose own lvol
is missing (it may be the only copy). It runs in step 11b of each converge
that finds every slice's store up, after the torn deletes and before the
takes, and again after the sweep deleted a volume's lvol.

### The gates and the serving

CN49. **The gates** (step 4 for their making, step 12 for their bases;
`architecture.md`, Primary cntlr). A namespace's gate (`GateName`, its UUID
the namespace's) is made (`dnv_gate_create`) with no base, holding an IO
that fails below it for the pool's `hold_ms` before it fails it with ANA
Inaccessible, a queue of `gateQueueLimit`, and on a primary the pool's lease
group and term; a listed gate of another UUID, size or block size is an
error row, never touched, and a primary's gate whose lease differs is set to
the term's (`dnv_gate_set_lease`). A gate whose UUID another bdev of the
node carries is not made, since SPDK registers no second bdev of one UUID
(`uuidHolder`: the bdev listing's names and aliases, a holder read again
before it counts, and the UUID read again after a create that answers
EEXIST): its row is a failed step's error that names that bdev ("another
bdev of this node carries the uuid"), the verdict names it, and a later
pass makes the gate once that bdev is gone. When that bdev is the gate of
a namespace the request dropped (`droppedGate`, CN16), whose identity the
request gives to the new namespace, the row is pending instead
(`uuidHeld`), a wait of CN63: the sweep removes the dropped gate, a
leftover of the verdict while it stays. A lease the gate reads lost ends
the build there: the gate fails IO, and the pass deposes the term and tears
the stack down, its rows those of a pass at a deposed term, which drop the
error row the step wrote for the gate (CN34, `deposeInBuild`). At
the gate step each ready gate is attached to its volume's base: attached
when it has none (`dnv_gate_attach`), resumed when suspended (onto the base
when its closed base is another) or held on that base (`dnv_gate_resume`),
unless it is in this agent's snapshot barrier (CN47). Several gates may
stand on one volume's base, one per namespace of the td: a read-write gate
takes a claim on its base that only other gates share
(`dataplane/gate/design/DESIGN.md`), so each attaches and serves, and a suspend, a park, a release or a
delete of one leaves the others serving; the snapshot barrier (CN47) and
a clone's detach suspend every gate over the volume; then its mode is set
by the level (`gateModeOf`: pass, or fail_writes at the read-only levels) or
fail_all when parked, and a mode a hold's deadline set is set again. The
resume of a held gate and the mode set again go through one helper,
`gateEndHoldSent`, which the gate step calls through `gateEndHold` and the
gate watch calls itself (CN65): the hold resumed, the gate listed again, and
the mode set when it is not the wanted one or a hold's deadline set it. Before it, each gate gets its hold on no-space as
CN66 says; a gate held on no-space that waits for room keeps its hold. A
gate active or held on another base, its namespace repointed at another td
(`architecture.md`, Subsystems, namespaces: UpdateNamespaceDev), is
repointed (`repointGate`): suspended with the action resume
(`gateRepointDeadlineMs`), which drains the IO in flight on the old base and
queues new IO, then resumed onto its volume's base, which replays the queue
there, so the host sees a pause; a refused suspend or resume is an error
row, and the next pass tries again (the gate's deadline reopens the old base
meanwhile). One in a transition waits. A volume with no base yet leaves its
gate pending, a transfer's gate too, with `RES_REASON_SOURCE_FAULT` when
that base waits on a clone's source not ready (CN18). The unparked
namespaces whose gate ends active on its base, on
a primary under the term's lease not lost, are the pass's attached ones.
`releaseGate` releases a gate's base: mode fail_all, which fails what it
queued with ANA Inaccessible, then a suspend whose action fails the queue at
its deadline (`releaseDeadlineMs` unless its caller gives one), so the gate
ends with no base; a gate suspended with the action resume is resumed in
fail_all first, since its deadline would reopen its base, and one whose
closed base is gone counts as released.

CN66. **The hold on no-space** (`nospace.go`; `dataplane.md` DP23). A gate
whose option `hold_on_no_space` is on holds its namespace's IO when its base
answers no-space (Capacity Exceeded, or an AIO -ENOSPC), for the pool's
`hold_ms`, and at that deadline fails the queue with Capacity Exceeded,
leaving its mode as it was; with the option off no-space passes up at once.
The agent decides the option per pool (`noSpaceHold`), from the request and
the stores as a probe lists them, for each slice S with its store:

* growing(S): the store is listed and does not count S's newest data group
  yet (`common.GrowUncounted`): a grow of S is under way;
* growable(S): the pool's `low_water_mark_pct` is 100 or less, S holds fewer
  than `max_data_groups` data groups, and its groups hold less than what the
  pool's volumes and their snapshots' hidden copies can use in a slice, the
  need of the worker's covered rule (`dnv-worker.md` AR6), from the same
  function (`common.SliceDataNeed`) and the same snapshot volumes, those
  whose own `origin_td_id` is set: the worker grows S at its mark;
* room(S): the store is listed, has a free cluster, and a free metadata page
  (or reports none);
* stuck(S): the store is listed, and has no free metadata page (no grow adds
  one), or has no free cluster while S is neither growing nor growable.

The option is wanted on for a primary at `SP_LEVEL_READWRITE` with a slice,
some slice of which can grow (growing or growable) and none of which is
stuck; the stores' listing unanswered decides nothing. One decision serves
the whole pool: a volume has an lvol in every slice, and the gate cannot
tell which slice answered. The gate step (`noSpaceStep`, before the barrier
test) sets the option as wanted on every unparked namespace's gate, off on
a parked one; a gate held on no-space while the option is wanted and some
store has no room waits: its row OK ("waits for room in every slice's
store"), not attached, its group left as it is, so that a new primary's
settle does not wait on a full store. Any other gate held on no-space is
resumed as any held gate, the pass that grows the store resuming it in the
same pass. The gate watch (CN65) resumes a gate held on no-space once every
store has room, and, when the rule does not want the option, switches it off
first and resumes the gate at once, so that a write that needs space in a
stuck store fails with Capacity Exceeded and the later ones fail at once;
only a converge switches the option on. A transfer's gate never gets it.

CN50. **The serving** (step 13; `serve`; `architecture.md`, Failover,
new_primary step 5). A primary serves its term once the old primary can no
longer write. Until the term is served, each pass with every slice's store
up takes one of two ways:

* **the skip** (`skipEvidence`): the lease wait is skipped when every leg of
  the pool (members, joining and leaving legs) is confirmed at the term in
  the request being converged, and every mirror of the pool runs at the
  term, read anew, with a clean start and not forced; the term file is then
  written served, and the ANA step runs;
* **the wait** otherwise: one lease plus the pool's margin (`leaseWait`)
  from the agent's own monotonic receipt of the request that completed the
  confirmations, at the term, of every leg given to a start or create at the
  term, or, when the agent does not know them (a restart forgets them), of
  the legs in the healthy slots of the mirrors running at the term
  (`leaseUntil`). No time taken on another node is ever compared with a
  local clock. The call does not wait: it answers at once with a pending
  condition naming the wait's end, and the lease waiter (CN36,
  `spawnLeaseWaiter`), keyed by the term and that end, settles at the end:
  only while the cntlr is still the primary at the term, the term file
  holds the term unserved under the instance, every mirror of the pool runs
  at the term as read then (`stackServes`) and the wait the current
  confirmations ask for is over, it writes the term file served and runs
  the ANA step. A change of role, term or term file, or confirmations that
  no longer tell the wait, end it without writing; a read that did not
  answer, a stack not back at the term, a wait not over yet or a save that
  failed are tried again every `leaseRetry`, up to `common.InCallPollBound`
  past the end. A waiter of another term or end is cancelled when a new one
  starts.

No leg given to a start, or a given leg not confirmed at the term, leaves
the term unserved and the condition pending with why. A primary at its term
whose stores and mirrors serve the term, whose term is not served and whose
request tells the skip or the wait, but with no lease waiter running, fails
its verdict (`leaseWaitDue`), so that the worker sends the request again and
its converge serves or waits: a waiter that gave up never leaves a term its
stack could serve unserved with a clean verdict.

CN51. **The ANA step** (step 14; `optimize`). Once the term file says the
request's term served under the pass's instance, every pass sets the
listener's ANA group optimized (`nvmf_subsystem_listener_set_ana_state`) for
each attached, unparked namespace, and, with them, each transfer's group
whose gate is active on its base in fail_writes under the term's lease
(`optimizeTransfers`); the step's timeline record (`ana_optimized`) names
every group it moved, the transfers' too. A pass that ran no gate step, as a
waiter's commit, takes the namespaces whose gate the node lists active on a
base in a mode that passes IO, following the term's lease not lost
(`attachedOnNode`).
Every other group stays inaccessible: on a primary whose term is not served
or whose level keeps no optimized listener, for a parked namespace, on a
lost or deposed primary, and on a standby but one in HOLD, which keeps its
listener as the release left it (CN55). A move that fails is the namespace's
row: an error when the state wanted is optimized, OK with
`RES_REASON_DIFFERS` otherwise. The reading names in the verdict a group the
pass keeps optimized that is not, and one it keeps inaccessible that is
optimized (CN30); only the cntlr that builds the subsystem judges its
groups.

### Clones and transfers

CN17. **Transfers** (`transferSide`, `transferGates`; `architecture.md`,
Transfers). On every cntlr of the source pool a transfer is a transfer
subsystem (`XferNqn`, serial the transfer id) with one namespace, nsid 1,
of the transfer's own identity (`XferNsIdentity`), over a transfer gate
(`XferGateName`, UUID `XferGateUuid`) made in fail_writes, the agent's
listener with the group inaccessible, and as hosts the transfer's allowed
hosts and the clone-source host NQNs the worker derives
(`xfer_id_to_clone_hosts`); each is made and judged as the host side's
(CN16), the listener and the hosts only once the namespace stands. A primary's transfer gate follows the term's lease; at the gate step
it is attached read-only to the origin's volume base, in fail_writes set
before the attach, resumed when suspended or held but in this agent's
barrier; one on another base is an error row, never touched; a level that
keeps no base releases its base. Its group is inaccessible on a standby
(kept as a release in HOLD left it) and on a primary whose term is not
served or whose level keeps no optimized listener, and the ANA step
optimizes it (CN51). A transfer that no held request wants goes whole, in
the sweep's gate step (CN21): its gate released, then, once it is idle and
the subsystem's own grace has passed or a syncup dropped it, the subsystem
deleted (`removeNamespacesOf`, `deleteSubsystem`), then the gate deleted;
its namespace is never removed alone, and a held request that still wants
the subsystem keeps the gate, a leftover. So no clone-source controller that
reads it, of this node or another, gets a namespace-change notice (CN16):
its path fails and reconnects by itself, and its namespace bdev stays
(`cloneSrcCtrlrLossSec`, CN18).

CN18. **Clone sources** (step 6b; `cloneSources`; `architecture.md`,
Clones). On a primary at a level that keeps stores, each clone that needs a
source (`cloneNeedsNoSource`), one latched for deletion as any other,
gets, before any mirror starts and any store loads — so that a store loaded
mid-clone opens its clone lvols with their source — its source controller
(`CloneSrcCtrlrName`, `bdev_nvme_attach_controller` in multipath mode, the
options `cloneSrcCtrlrLossSec`, `cloneSrcReconnectSec` and
`cloneSrcFastIoFailSec`, under this cntlr's clone-source host NQN
`CloneSrcHostNqn`, never the term's), with one path per address the request
names (`clone_id_to_src_paths`). Every path's attach carries the Fabrics
Connect bound of the pool's leg deadline (`connectTimeoutUs`) and is made
from the leg source address when the agent has one of the path's address
family (`hostaddrFor`), for the reasons of CN10; a listed path is kept
whatever source address it reports. The source is the controller's namespace
the clone's `src_ns_idx` names (`CloneSrcBdevName`); while the source lists
no such namespace the source is not ready. A path the request no longer
names is detached once a named one is attached (`dropCloneSrcPaths`), never
the last. A controller node reads a source subsystem for one clone at a
time (Known limits): while the node lists another clone-source controller,
of any pool, with a path to the clone's source subsystem, and the clone's
own controller holds no source bdev, the clone attaches nothing and its
source row is a source fault, below, that names that reader
(`cloneSrcWait`, `cloneSrcReader`); its own controller listed with no
source bdev beside such a reader is detached, since it reads nothing and
would not get the bdev once the reader goes. Over several slices each slice
gets a member view
(`CloneViewName`, `dnv_stripe_view_create`, UUID `ViewUuid`), member
`slice_idx` of a stripe over the source with the pool's slice count and
unit, read-only, which the slice's clone lvol keeps as its external
snapshot; a controller or a view of the name over another source or geometry
is an error row, never touched. A clone whose copy has not started (its
record carries neither `parented` nor `deleting`) is refused (CN14's
refusal, a text that begins `source size differs`) when its source's bdev is
listed with a size other than its volume's, or, over several slices, a
member view is not the size of the volume's lvol in a slice: no view is
made for a source of another size, and no lvol gets the source; a clone
whose copy started is never refused for it. A source of the volume's size
splits into whole clusters per slice, since a volume's size is a multiple
of the slice count times the larger of the stripe unit and the cluster. The
source controller and the views of a refused clone stay wanted until the
clone leaves the request. Each clone's typed state (CN60) is kept by the
clones' steps; a clone whose record carries `parented` or `deleting` and
whose every slice's lvol lists no external snapshot, as after a restart,
gets no source and is held detached only once CN52's calls answered; an
lvol with no parent under a clone whose copy has not started is a
destination never parented, which CN14 parents or refuses. A clone latched
for deletion whose volume the request does not name gets no row and no
source, and the sweep removes its source and views (`wantedNames`). While
the source is not ready the
clone's source row reads `RES_STATUS_MISSING` with
`RES_REASON_SOURCE_FAULT`, and so does every row that waits on that source
(`pass.srcWait`): the clone's lvol rows (CN14), its volume's stripe row
while the node does not list the stripe, the gate rows over that volume
(CN49, CN17) and the rows of a snapshot volume whose take waits for the
clone's detach (CN47), each with the status and the details of its wait; a
row that waits for anything else carries no such reason. A take's rows
carry it when the pass reads the clone's source as not ready
(`cloneSourceUnready`): the origin's base waits on it, step 6b wrote the
source row as a source fault, or the clone's hydrator backs off (CN52). A
take whose converge read the source as ready leaves a wait that a read
finds cleared once the clone's hydrator backs off (CN63), so that the
converge it brings writes the take's rows with the reason. A take whose
rows carry the reason while the origin's base does not wait on the source
leaves a wait that a read finds cleared once the hydrator does not back off
and the node lists the source controller and the source bdev
(`waitSnapSourceBack`, CN63), so that the converge it brings writes the
take's rows with no reason. The reason names nothing in the verdict: it
tells the worker's
settle that the wait is on the source, not a build in progress
(`dnv-worker.md` HL2). A first attach can be refused because the
source pool's primary has not yet admitted the clone-source host the clone's
create gave the transfer; a controller that exists reconnects by itself,
but one never made is made by a converge alone, so while the request names
a path and the node lists no source controller, or no source bdev, of a
clone that needs a source, the verdict names the clone (CN30) and the
worker sends the converge again. A clone with no controller of its own that
waits for another clone of the node is a wait still blocked, named by
nothing (CN63), until the node lists no other reader of its source.

CN52. **Hydration, the final check and the detach** (step 12b; `clones`;
`architecture.md`, Clones, Clone metadata durability). At a level that keeps
the hydrators, each clone whose volume has a base has a hydrator
(`cloneHydrator`), a background task of the cntlr that takes no lock: the
converge gives it its jobs — per slice, the has-data clusters its lvol must
map, from the clone's chunks (CN22) through the source's and this pool's
geometries: every cluster but those whose every source cluster has its bit
set, so a cluster no chunk covers counts as has-data, the safe way — its
source bdev and paths and its pace (`HydrateConf`). It reads each lvol's
allocated clusters before every call and copies what is not mapped, a
batch per call (`bdev_lvol_hydrate`, bounded by `hydrateCallTimeout`), a
pause apart, backing off `hydrateBackoff` after a call that failed or had
no answer, and sending no call while one of the lvol still runs in
`dnv_tgt`, whether it or an earlier hydrator sent it (CN53). The clone's
source row reads OK with the copy's progress while its calls go through,
and `RES_STATUS_MISSING` with `RES_REASON_SOURCE_FAULT` while it backs
off. Once it finds nothing left, the detach needs the
record of the clone's start: a clone whose request does not carry
`Clone.parented` reports `CloneInfo.parented` (CN60) and waits, its source
row saying so, with no verdict entry, since the worker's write of the
record brings the next request. Then the converge stops the hydrator and
runs the final check: every slice's lvol read whole and, for each that
still lists an external snapshot, every has-data cluster mapped and the
lvol not degraded (`cloneFinalCheck`; the detach trusts its caller, and an
early one loses data silently; a slice detached already is not checked,
as a host's discard since its detach may have unmapped a cluster of it).
Then, under a suspend of every gate that reads the clone's lvols
(`cloneGatesReading`; `cloneDetachDeadlineMs`, action resume), each slice's
lvol that still lists an external snapshot is detached from its source
(`bdev_lvol_detach_parent_bdev`, naming the parent it expects), and the
gates resumed; a gate whose suspend reached its deadline stops the detach
before the next slice. A slice that lists no
external snapshot — a detach cut short, or one whose metadata writes failed
and left it detached in memory alone — gets one call with no parent,
outside the suspend, unless its detach answered in this process
(`cntlrState.detachOk`): the call writes a blob such a detach left dirty and
writes nothing to a clean one; a slice that is a clone of a snapshot needs
none, since the snapshot's take wrote its metadata, nor does a thick lvol,
which no detach left (an esnap clone is thin) and which the blobstore
refuses: each counts as answered. The clone is held
detached (`CloneInfo.detached`, its views and source dropped) only once, in
this agent process, a detach call of every slice's lvol answered without
error; a restart sends each call once more. A detach that answers an error
leaves the clone not detached, its views and source in place, and its
source row naming the slice and the error: busy or no answer is pending,
any other an error; it fails the converge's verdict, and each read's until
the next converge (a wait of CN63, `waitCloneDetach`, since the hydrator,
stopped before the detach, names the clone in no read), so that the worker
sends the converge that starts the hydrator again, and the converge after a
round of it found nothing left sends the call again. A hydrated clone whose record
carries `parented` and that is not detached yet fails a read's verdict too
(`cloneVerdict`), so that the worker sends the converge that detaches it.
Once detached, the clone's views, then its source controller, go (the
timeline event `clone_detached`); a controller whose namespace bdev another
lvol or view of the node still reads stays, with no detach call, for the
sweep (CN21). Every detach of a clone source's controller decides on a bdev
listing it reads itself, holding the node's `cloneSrcMu` alone until the
detach call answers (`cloneSrcDetach`, CN1), so that an lvol another pool's
store load opened over that bdev while the pass ran counts, and no load
whose call is still in flight opens one in between (a load the client gave
up on runs on in `dnv_tgt` with no hold: Known limits). The detach takes
that lock only when it is free: while a store load of the node runs (or
another detach looks), it sends nothing and its controller stays as for a
reader, for a later pass or the sweep, and a teardown counts it not ended
(CN55). A level that keeps no hydrator stops them,
each after its call in flight; a clone the request does not name loses
its hydrator, its typed state, its detaches answered and its chunk files.

A clone latched for deletion (`Clone.deleting`, `DeleteClone` with force)
stays in the request until its record goes (`dnv-worker.md`, The clone
drain), and the primary detaches it at every level that keeps the stores,
NO_CLONE included (`cloneForced`): its hydrator stopped (after its call in
flight; after it no hydrate call probes its source), then each slice's
lvol detached from its source under the same suspend and with the same
calls, but with no final check: the volume keeps the clusters copied and
reads zeros in the others, as the API promises. A slice whose store is not
up, or whose lvols do not list, makes the forced detach wait on the store
(the store's rows say why); a slice whose volume's lvol is not listed needs
no detach, and the clone is held detached without it; a slice whose lvol is
degraded waits for its source and the store's load (CN45), since SPDK
refuses to detach it, its source row `RES_STATUS_MISSING` with
`RES_REASON_SOURCE_FAULT` saying the forced detach waits. A read of its
lvols that answers busy (a hydrate call that runs on in `dnv_tgt` past its
client's deadline) or a gate's suspend that reaches its timeout (a read in
flight to the source) resets this node's
connections to every path of the source (`cloneResetSource`, CN53's reset;
the timeline event `source_reset` with `why` `forced_detach`), so that the
call or the read in flight fails, and the next converge detaches. Then, as
after a normal detach, the clone is held detached, its views and source go,
and the event `clone_detached` says `forced`; the worker drains its record
once the primary reports it detached. Such a clone's rows say "forced
detach" and its typed state keeps the hydrated count its hydrator last
read.

CN53. **A silent source** (`resetSourceConns`). SPDK's initiator acts on no
missed keep-alive and a clone source sets no command timeout, so the
hydrate calls are the probe of the source's paths. A call with no answer
within `hydrateCallTimeout` may still run in `dnv_tgt`, which holds the
lvol's operation lock meanwhile and answers the reading of its allocated
clusters busy: the hydrator takes that answer for a hydrate call of the
lvol that still runs, sends no call while it does, and judges the source
not by the lvol's clusters but by the source bdev's count of completed
reads (`sourceReads`, `bdev_get_iostat`), sampled right before each call
(`stillRuns`, each look `hydrateBackoff` apart). A source bdev that
completed a read since the last sample is slow: a new sample, the timeline
event `source_slow`, no reset. One that completed no read for a whole
`hydrateCallTimeout` while the call runs is silent: the agent resets this
node's connections to every path of the source — each established TCP
socket of its `dnv_tgt` (by the pid `dnv_tgt_get_info` answers) to the
path's address and port, aborted one at a time with `ss` (`ss -K`, through
the `OsClient`) — so that the IO in flight fails and the controller
reconnects (the timeline event `source_reset`), and the window starts
again. A call the hydrator did not send (an earlier hydrator's or an
earlier agent process's) gets a whole window from the hydrator's first
sample; counters lower than the sample (a source bdev made again) start
the window too. A host's read of the clone through the same source bdev
counts as well, rightly: the source answers. A call that ended without an
answer in time (the read of the lvol answers), a read that fails
otherwise and source counters that do not answer reset nothing.
Meanwhile the hydrator backs off and the clone's source row reads
`RES_STATUS_MISSING` with `RES_REASON_SOURCE_FAULT`, its text saying that
a hydrate call still runs and, at the look that judges the source, whether
it is slow or silent. A socket still
established after the abort is an error of the reset, which is logged with
the hydrator's timeline event. The reset is node-local: the agent runs as
root beside its `dnv_tgt`.

### The standby, the release and the deposed primary

CN54. **The standby shape** (`standby`; `architecture.md`, Standby cntlr).
A standby, and a lost (CN39) or deposed (CN34) primary, stops the cntlr's
hydrators and builds the host side and the transfers' side with gates that
have no base and no lease; a lease already on a gate stays. Then, by the
request's release, which a lost or deposed primary reads as none: with none,
every gate of the pool that has a base or holds IO is released
(`releaseBases`), which fails what it queued with the path status, then
every ready namespace's ANA group is set inaccessible; in HOLD, once the
release has ended (CN55), the held shape stays — the listener optimized and
the gates queueing — until FLIP or each gate's deadline; FLIP is CN56. A
standby holds no stack: its term step tears down any (CN35), and its sweep
removes what its level does not keep (CN21). It attaches no leg, but each of
its reads dials the listeners of its request's legs, so that its report says
what it would reach as the primary (CN60).

CN55. **The release in HOLD** (`releaseHold`; `architecture.md`, Failover,
Planned handover). A request that makes the cntlr a standby with release
HOLD arrives at the new, higher term, so the term step runs the HOLD
sequence on the stack of the term the term file names, before it writes the
new term. With nothing to release — no stack object and no gate with a base
— the new term is written at once; a clone source's controller the
teardown keeps, below, is no stack object here. A stack whose mirrors do
not serve the term file's term (another term, frozen, the lease not held),
or with no term file, gets the deposed teardown instead (CN57): nothing of
it can stop in order. Otherwise, in order (`holdTeardown`): the hydrators stopped; every
gate holding its host's IO (`holdGate`): a suspend that queues new IO,
drains what is in flight and closes the base, with the gate's longest
deadline (`common.MaxGateSuspendMs`) and the action that fails the queue
with ANA Inaccessible at it, its mode unchanged and the listener left
optimized; a gate suspended with the action resume (a barrier, a re-stack)
is resumed first, one whose closed base is gone holds already, and a
deadline that passes before the drain ends has failed the queue already;
then the stack below the gates
(`teardownStack`): stripes deleted, stores unloaded clean, the clones'
views and sources torn down, concats deleted, mirrors stopped in order when
the term is served under this instance and deleted otherwise (CN58), leg
controllers detached, responders stopped. A clone source's controller that
another pool's member view or lvol of the node reads (`cloneSrcKept`, then
the detach's own look, CN52: a one-slice clone of the same source opens its
lvol over this controller's bdev, Known limits) gets no detach call, which
would wait on that lvol's hold, and counts as ended; the sweep detaches it once nothing reads it
(CN21). One whose readers did not list, or whose detach found the node's
`cloneSrcMu` held (CN52), is not ended, and a later pass ends it. The deposed teardown (CN57) ends it the same way. A gate that does
not hold stops the sequence, since a clean unload under a gate that still
passes IO would fail the host's IO; so does a stripe that stays. Until the sequence is done
nothing is built, the condition reads pending, the verdict asks for the
next pass, and `released` stays unreported; once it is done the new term is
written, which the reading reports as `released` at the new term (CN60).
The sweep keeps the stack's kinds while the release has not ended (CN21).

CN56. **The flip, and the end of a release.** Under FLIP, the listener goes
inaccessible for every ready namespace first, then every gate of the pool
with a base or IO is released (`releaseGate`): its mode fail_all fails what
it queued with the path status at once, so the hosts retry on the new
primary's path, which serves already; a host that still holds this path
sees no moment with every path inaccessible. A gate whose HOLD suspend
closed its base ends with no base
only at that suspend's deadline (`common.MaxGateSuspendMs` from the HOLD),
having failed every IO since the flip, so the handover's end, which the
worker reads from every gate with no base, waits for it. A standby request
with no release at the same term after a HOLD or a FLIP — the worker ends a
handover whose old primary stopped answering that way — takes the standby
shape with none (CN54): the gates fail what they queued with the path
status and end with no base, and the listener is inaccessible.

CN57. **The deposed teardown** (`deposedTeardown`; `architecture.md`,
Failover, old_primary). The teardown of a stack the node may no longer
serve writes nothing to a leg: the hydrators stopped; every (lease group,
term) pair of the pool's mirrors frozen (`dnv_mirror_freeze`), so that every
gate that follows it fails IO from the next one on, whatever the agent does
next, a freeze that fails being a failure of the verdict; the listener
inaccessible for every namespace of the request; every gate released
(CN49); then the stack below the gates with the stores abandoned and the
mirrors deleted (`teardownStack`). A stripe a gate still holds stays, and
the teardown is not done; the abandoned unloads go on, since they write
nothing. The term file then says the term not served, its term and instance
kept, so that a lower term stays refused and nothing of it stops in order
(`unserve`). A standby, and a deposed primary, then keep the standby shape
(CN54); a primary at a higher term builds its stack. The fence watch runs
the teardown in two parts, up to the gates released (`deposedStop`) and
the rest (`deposedEnd`), the first for every primary its round deposes
before the second for any (CN34); every other caller runs both one after
the other (`deposedTeardown`).

CN34. **The fence watch** (`fenceRound`, `fenceTeardownTask`, `fenceStop`,
`fenceEnd`; `architecture.md`, Failover, The fence watch). Every
`CnFenceCheckInterval` the agent screens each cntlr whose held request
makes it the primary, under the node read lock and on one probe of the
node, and runs the gate watch (CN65) on a primary whose lease the screen
shows held: a pool none of whose mirrors runs at the held request's term
frozen or with its lease not held (`leaseLostAt`) is passed over by the
fence watch; in one round a cntlr gets the fence watch's stop or the gate
watch, never both. The round then runs in two phases over the cntlrs the
screen names, in key order. The first stops every deposed primary: the
watch takes each cntlr's object lock only when it is free (a converge that
holds it reads the mirrors itself) and judges the cntlr again on a pass of
its own, its probe read under that lock, since a converge may have rebuilt
its stack under a higher term with the same names. When a
mirror at the request's term is frozen or does not hold its lease, the lease
of that term is lost on this node for good: the watch marks the term deposed
on the node, whatever the worker says, and runs the first part of the
deposed teardown (CN57): the hydrators stopped, the pool's mirrors frozen,
the listener inaccessible, the gates released. A cntlr it leaves alone has
its lock released at once. The second phase hands each stopped cntlr to a
background task of its own (`bgFenceTeardown` and the cntlr's key), which
ends the deposed teardown — the stack below the gates, whose leg detaches
last seconds each when the disk node does not answer, then the term file
saying the term not served — and makes the pass's rows and verdict the
cntlr's observation, with the condition `RES_REASON_LEASE_LOST`. So no
pool's freeze waits for another pool's teardown, and a round never waits
for a teardown: the next round starts on time and stops a pool whose lease
was lost after the last round's screen while that round's teardowns go on.
At most `fenceTeardownWidth` teardowns run at once, a quarter of the
agent's connections to `dnv_tgt` (`TgtConns`), half of what the converges'
share leaves (CN64), and a task waits for its place holding its locks. A
teardown is no converge's, so it never waits behind the converges' share.
Its steps make their calls one at a time, the slow ones among them (a
detach whose disk node does not answer holds its connection for seconds);
only its probe's listings, which are short, go at once. So, however many
pools the node serves and however busy the converges, the teardowns leave
connections free for the rounds' screens and stops and the node's reads.
One wait stays, which no round can avoid: a node writer (`SyncupCn`)
waits for the read holds of the teardown tasks that run, and a round that
comes while it waits waits behind it, since a writer that waits makes every
new read lock wait; that round starts once those teardowns and the writer
have ended. A
stopped cntlr's lock is held until its own teardown ends, so that no
converge of it comes between its stop and its teardown, which works on the
objects its pass listed under the lock; a later round passes the cntlr
over meanwhile. The task holds that lock, which the round took, and a read
hold of the node lock of its own, which the round takes for it beside its
own with `TryRLock`, and releases both when the teardown ends: a Go mutex
is not tied to the goroutine that locked it, so the round locks and the
task unlocks. The task never takes the node lock itself, since a converge of
the cntlr holds the node read lock and waits for the object lock the task
holds, and a node writer waiting behind that converge makes every new read
lock wait, the task's included. `TryRLock` never waits: when it fails,
since a node writer waits, or when the task cannot start, as at the
agent's end, the round ends that teardown itself, with no place among the
tasks', and releases the lock then, and the cntlrs after it in the round
wait for it. The bound of a pass's polls leaves out the wait between its
cntlr's stop and its teardown, a task's wait for its place included
(CN36). The round never waits for a cntlr's lock. A task runs on the
agent's `rootCtx` with the round's trace id, so the agent's end cancels
it. A teardown the agent's end cuts short, in a task or in a round, tears
down no stack more and leaves no lock held, a task cut short while it
waits for its place tears down nothing, and a round whose ctx ends hands
no teardown on and runs none; what a stopped cntlr keeps of its stack is
old stack to its next converge (CN35), and its term file says the term
served until then. A controller node cut off from the worker gets no call,
so this loop is the only actor there. A
converge marks the term deposed too, from what the node shows, since
`dnv_tgt` keeps a lost lease's flag for the life of its process: the term
step, when a mirror at the request's term is frozen or does not hold its
lease, or a gate follows the lease of that term and reads it lost
(`termLeaseLost`, CN35); and a primary's build, when a gate's lease at the
term reads lost or a mirror's create or start, forced or not, is refused for
the lost lease (EPERM with the mirror module's text that names the lease,
`leaseLostRefusal`; a leg another claim holds is refused with EPERM too, and
that is the mirror's error row only): the build ends there, and the pass
marks the term, runs the deposed teardown over what the pool holds on the
node, the legs the build attached included, and takes the standby shape, its
rows those of a pass at a deposed term (`deposeInBuild`). The gates keep
following the lost lease in the standby shape, so the mark is the process's
memory only: a restarted agent's converge at the term reads the deposition
again, from the gates before it builds anything, or, in a pool with no gate,
at its first mirror's start, and no request at the term retries, round after
round, a start that cannot succeed. A primary request at a deposed term
keeps the standby shape and builds nothing; every read and converge reports
each group's mirror row `RES_STATUS_ERROR` with `RES_REASON_LEASE_LOST` and
the condition with it (`deposedRows`), which the worker counts against the
primary, and a stack still on the node fails the verdict, so the converge
tears it down, while no call the lost lease refuses does, since no request
at the term can make it succeed; a request at a higher term ends it. A clone
source's controller the teardown keeps for another pool's reader (CN55) is
no stack left: no converge ends it, and the sweep detaches it once nothing
reads it (CN21).

CN65. **The gate watch** (`gatewatch.go`: `gateWatchDue`, `gateWatchCntlr`;
`architecture.md`, Primary cntlr). A fence watch round (CN34) ends, on a
primary that serves its term while the pool's lease holds, what holds or
fails a gate's IO for no step of a converge, with no call of the worker. Its
screen (`gateWatchDue`) reads the round's probe alone and sends nothing; a
cntlr it shows due gets a pass of its own, its probe read under the node
read lock and the cntlr's object lock, taken with `TryLock` only (a cntlr
whose converge or read runs is passed over in that round), which judges
every test again before any call. The watch acts on a gate only when all of
these hold:

* a. the probe and every listing answered, `dnv_tgt` is accepted, and the
  request makes the cntlr the primary at a term neither lost (CN39) nor
  deposed;
* b. the term file says the term served under the pass's instance;
* c. the level keeps the volumes' bases and gives a gate mode;
* d. the pool's lease is held: at least one of its mirrors runs at the term
  with its lease held, none is frozen, and none at the term has lost it, so
  that a replay never meets a lease flag that reads not serving;
* e. no slice's concat lost a member (`storeGoneMembers`; a concat that
  lost one is the converge's re-stack, CN45);
* f. the gate is a namespace's of an NQN this cntlr builds, not parked,
  wanting the level's mode, or a transfer's, wanting fail_writes. The
  screen takes the park by the records alone (`nsParked`), since the
  pass's park reads the lvols of a clone's volume (CN41), which a lookup
  of the screen's probe would send a call for; the records park less, so
  the screen shows every gate the pass's park leaves, and the locked pass
  judges by the pass's park (`parkedNs`);
* g. the gate is not in this agent's snapshot barrier;
* h. the gate follows the pool's lease group at the term, not lost;
* i. the gate stands on its volume's base (`volBaseName`, matched by name,
  alias or UUID);
* j. the gate is due: held on an error of its base with no memo, active in
  the fail_all a hold's deadline set with no memo or one of another count,
  or held on no-space while the hold on no-space's rule (CN66) answers and
  every slice's store has room or the rule does not want the option.

For such a gate it makes the calls of a converge's gate step through the
helper under the step's `gateEndHold` (`gateEndHoldSent`, CN49): the hold
resumed, or the deadline's mode set to the wanted one; for a gate held on
no-space whose option the rule does not want, the option off first
(`noSpaceStep`). The memo (`cntlrState.gateWatch`, under `bgMu`, by gate) is
what makes "once per hold": an end of a hold on error or of a deadline's
mode records the dnv_tgt instance, the gate's `counters.holds` read before
the calls, and the time, as soon as the resume or the mode's change went
through, though a listing after it failed; a round that lists the gate
active with no hold, in a mode no deadline set, drops the entry once it is
`hold_ms` old, a round whose gate listing answered without the gate drops
it whatever the request names (`gateWatchForget`: a dropped namespace's or
transfer's gate, swept), and an entry of another instance counts as none
(the counters start again with the process). So a hold that starts within
the pool's gate hold of the watch's resume is taken for the same fault (the
replayed IO failed again, maybe at the leg deadline) and left to the check
read, which names it (CN30), and to its deadline, whose fail_all the watch
ends once (a new `counters.holds`).
A hold on no-space has no memo. The watch's pass stores no observation and
writes no row; each act writes the timeline event `gate_watch_resumed` with
the gate, why (`error`, `hold_deadline`, `no_space`, `no_space_stuck`) and
the count. A failed call is logged; a failed resume or mode's change sets
no memo and is retried by the next round. The memo is memory only: a
restarted agent ends each gate's hold once more. The watch never touches a
gate a release holds on a standby, a suspended gate, one in a transition, a
parked one, one in the barrier, one on another base, or one of a lost or
deposed cntlr; a gate that follows a lost lease is the
fence watch's. A base that still fails holds the gate again at the replay:
the watch leaves that hold, the read names it, the worker's converge
resumes it once per check round, and with no worker its deadline passes
and the watch ends its fail_all once.

### Levels

CN19. **Levels** (`layersOf`; `architecture.md`, SpLevel). The levels are a
ladder of the cntlr's layers, which the build makes and the sweep keeps:
`SP_LEVEL_READWRITE` and `SP_LEVEL_READONLY` every layer and the hydrators,
`SP_LEVEL_NO_CLONE` every layer but the hydrators (the clones' step still
runs there: it detaches a clone latched for deletion and reports each
clone's typed state, CN52), `SP_LEVEL_NO_STORE` the
subsystems, the namespaces, the legs and the mirrors,
`SP_LEVEL_NO_MIRROR` and `SP_LEVEL_NO_MIGRATION` the subsystems, the
namespaces and the legs, `SP_LEVEL_NO_SIDE` the subsystems and the
namespaces, and `SP_LEVEL_DISABLE` nothing. A standby keeps only the
subsystems and namespaces of its level. Below the store levels the gates
have no base, so a host's IO waits on a path status; the serving step runs
only at a level that keeps the stores, and the listener is optimized only at
one that keeps it. Raising the level removes the layers it drops through the
sweep, at once for what a syncup dropped (CN21); lowering it builds them
again. A row of an object the level does not keep reads
`RES_STATUS_MISSING` with `RES_REASON_SP_LEVEL`, and the uncreated snapshot
volumes' rows read so below the store levels.

### The sweep

CN21. **Two scopes, one order** (`sweepCntlr`, `sweepNode`;
`architecture.md`, Teardown by sweep). The cntlr's sweep, step 15 of every
pass, judges the objects of its pool on the node that no held request of the
CN wants (`wantedNames` over every held cntlr: a shared subsystem stays while
one wants it); the node sweep of a CN's converge judges the objects of the
pools no held cntlr names and that the CN's request does not list, and the
host-facing subsystems no held request names, these only while the agent
holds every cntlr the CN's request lists. Attribution is by name alone
(`dataplane.md` DP22): the names `dnv-{c}-{cn}-…` of the CN, the slice stores
of the cluster and the volume lvols in them, the transfer subsystems of the
cluster, and a host-facing subsystem by the held request that names it at a
level that keeps none, or that a syncup dropped, else, at the node, by
model `NvmeModel` and a 16-hex-digit serial (`ownSubsystem`); a host-facing
subsystem is removed only with that model and serial, so that one of the
same NQN made by someone else is never touched, and a name that does not
decode exactly is never touched. An object goes once a syncup dropped it
(the prompt set) or once this process first listed it unwanted
`common.OrphanGrace` ago on the monotonic clock (`pastGrace`); a name the
node no longer lists is forgotten, so its next one starts a new grace. A
pass any of whose listings did not answer removes nothing, the step-4
removal below aside, and names those listings. The order is the stack's,
top down, each object only once nothing
above it holds it (`sweepRemove`): gates (released, their namespaces
removed once idle under CN16's rule, or a transfer's subsystem deleted whole
instead, CN17, then deleted), stripes no gate holds, volume lvols no stripe
holds and whose store is not suspect, stores, member views, concats no
store is loaded on, mirrors no concat holds, controllers no mirror holds (a
clone source's while a member view over its namespace bdev, or an lvol of
the node, of any pool, whose external snapshot is that bdev, stands:
`cloneSourceInUse`, since the lvol's hold on that bdev would make the detach
wait, and the detach's own look on a fresh listing, CN52), and subsystems
whose gates are idle (a transfer's subsystem goes already with its gate,
CN17); a volume lvol deleted runs the hidden
snapshots' collection (CN48). What stays is a leftover of the verdict
(`ReplyCodeLeftover`), so the worker sends the syncup again. One removal
of the cntlr's sweep runs earlier, in step 4, by these same rules: the gate
of a dropped namespace whose nsid the request gives to another namespace
(`freeReusedIndexes`, CN16), so that the new namespace is built in the
same pass; step 15 still follows the build and finds that gate gone. That
removal judges the listings as they stand when step 4 reaches the gate's
subsystem: one read by then that did not answer stops it. One read after
the removal that does not answer — the subsystem's listeners, which step 4
reads right after its namespaces (afresh after a removal), or a store's
lvols, which a later step reads — makes step 15 remove nothing and name it,
but does not undo the removal step 4 made. A read only judges; a release in
HOLD not yet ended keeps the stack's kinds for its own
sequence (CN55). The node sweep drops the term and made files of a pool no
held request names and the CN's request does not list once nothing of the
pool is on the node and every listing answered (`forgetFiles`): the term
gate of a cntlr that comes back is then the worker's term again.

CN58. **An orderly end only under a served term.** A sweep unloads a store
clean only while the cntlr serves at the held term — the primary, not lost
or deposed, its term file at the request's term — and abandons it
otherwise; it stops a mirror in order (`dnv_mirror_stop`) only when that
term is also served under the current instance, and deletes it
(`dnv_mirror_delete`) otherwise, which writes nothing; the node sweep's
removals, of pools no cntlr names, abandon and delete. The HOLD release
follows the mirror half of the rule, stopping a mirror in order only under
a term served under this instance and deleting it otherwise, and always
unloads its stores clean (CN55); the deposed teardown abandons and deletes
(CN57). Reason: a mirror's orderly stop marks its superblocks, and a start
after it decides clean and lets a new primary skip its lease wait (CN50); an
orderly stop under a term not served could be taken for a clean end of a
term that never held the lease, so the worker also starts a planned
handover only once the primary reports its term served (`architecture.md`,
Failover, Planned handover).

### The local store files

CN59. **The files** (`files.go`; `architecture.md`, Agent local-store
paths; `dnagent.md` SH4 to SH7). Each is a protobuf message written by an
atomic replace:

* `LocalCnPath`, the held `SyncupCnRequest`, and `LocalCntlrPath`, the held
  `SyncupCntlrRequest`, saved at intake (CN7, CN40); a cntlr's is removed
  when its pointer leaves the CN's list (CN7), and nothing removes a CN's;
* `LocalCloneBmPath`, one has-data chunk of a clone's source, the
  `PushCloneBitmapRequest` that brought it (CN22), removed with its clone or
  its cntlr;
* `LocalStackTermPath`, the term file of a cntlr (`StackTerm`: term,
  served, instance), written by the term step, the serving and the deposed
  teardown, held whether or not the agent holds the cntlr's request, and
  removed only by the node sweep once nothing of its pool is left (CN21);
* `LocalMadePath`, the made file of a pool (`MadeObjects`): the groups whose
  mirror the node created, the slices whose store it created or adopted
  before the record knew, the volumes' lvols, the snapshot volumes taken
  under a term and the forced-start attempts per group and term, each
  entered after its create answers or, for a forced start, before its call,
  and always before the object is built on or reported (`madeFile`); an
  entry stays until the file goes, removed with the pool's term files
  (Known limits), but for a forced-start attempt the mirror refused with
  nothing written, which is dropped (CN42). A forced-start attempt that
  succeeded is marked `acted`, saved before anything is built on its mirror
  or reported (CN42, CN60);
* `LocalCnProbePath`, the probe and store test file (`dnagent.md` SH35);
* `StoreFileTgtCn`, the instance the agent last converged under completely
  (CN2, CN38).

A term or made file that does not load keeps the agent starting (CN37); a
request or chunk file that does not load is logged and skipped. A save of a
term or made file that fails builds nothing on what it would record.

### Replies, rows and reads

CN20. **The `SyncupCntlr` reply** (`architecture.md`, `service
ControllerNodeAgent`). An accepted request answers `agent_reply`, its
pass's verdict (`ReplyCodeLeftover` when it is not clean), the revision of
the request held, `cntlr_info`, `bm_info_list` (per clone of the request the
chunks it holds, CN22), the stamp of the observation the converge stored and
`save_time`; a refused one answers its gate's code at the revision held,
with no info (`dnagent.md` SH9).

CN60. **The typed fields** (`readRows`; `architecture.md`, Live-state
reporting). The reading fills, for every cntlr that is not lost, each
namespace's and each transfer's gate reading (`GateInfo`), a namespace's
with `parked_drained` while the pass parks it (`parkedNs`, CN41), the park
drained its gate at the held request's revision and the gate is in mode
fail_all; and
for a primary that is not lost:

* per group, the mirror's reading (`MirrorInfo`, `mirrorInfoOf`), each slot's
  leg found by its namespace bdev or by `Leg.uuid`; the scrub's
  `done_epoch` is the request epoch the agent saw end while the request asks
  for it, and the regions whose legs differ are listed for the group whose
  scrub the request asks for alone; `fill_stop`, the last fill of the
  mirror's instance that stopped for want of a readable source, names the
  leg it filled and the leg it could not read alike, by leg id (zero for a
  leg the request does not name); a mirror that does not hold its lease
  reads its row `RES_STATUS_ERROR` with `RES_REASON_LEASE_LOST`;
* per slice, the store's fields (`StoreInfo`), its OK row carrying
  `RES_REASON_NO_SPACE` with no free cluster and `RES_REASON_MD_PAGES_LOW`
  at the warning mark;
* per clone, its copy's (`CloneInfo`) as the clones' steps keep it:
  `hydrated` and `total`, `degraded`, `detached` (CN52), and `parented`,
  set once every slice's store is up and lists the volume's lvol as an esnap
  clone, or the record carries `Clone.parented`, and never cleared: the
  worker writes the record's flag from it, which the detach needs (CN52);
  a refused clone (CN14) never sets it, nor does a clone latched for
  deletion, whose forced detach needs no record (CN52);
* per repair whose group's mirror runs, the verdict (`RepairInfo`): started
  while the new leg holds a slot, filling or healthy, whole once it is
  healthy and the bad leg holds none, and the refusal the leg step keeps
  (CN43); a migration has no verdict of its own: the mirror's reading shows
  its legs' slots;
* `held_leg_list`, the legs the lineage rule holds (CN43);
* `grp_id_to_forced_term`, per group of the request, the largest term at
  which the made file records the node's forced start of the group's mirror
  as acted (CN42), on a converge and a read alike; a group the node never
  started by force has no entry. No health rule reads it: the worker clears
  a group's forced-start mark and raises its forced term from it;
* `term_served`, the request's term once the term file names it served
  under the instance and the listener is optimized for every namespace whose
  gate has its base and that is not parked; a deposed primary reports none,
  though its term file still names the term served.

For every cntlr that is not lost, `released` is the request's term for a
request in HOLD whose term the term file holds, which the release writes
only once it has ended (CN55); and a standby, which serves no stack, reads
`stack_left` when a mirror, a concat, a store or a stripe of its pool, or a
gate of its with a base, is on the node, or a listing of the pool's objects
did not answer, so that the worker never elects it over a stack it cannot
see (`dnv-worker.md` AR5). A deposed primary, which keeps the standby shape,
reads its stack too, after the rows of the loss (CN34). A lost primary
carries no typed field, `stack_left` included (CN39).

A cntlr whose request does not make it the primary reads
`unreached_leg_id_list` (`standbyReach`): the member legs of its request
whose first side is provisioned and names an address whose listener did not
answer a dial of the agent's dial memo (CN10), ascending. A read dials each
distinct address once, in parallel, each dial bounded by
`common.LegDialTimeoutMs` and the whole by the memo's wait; a converge
reuses the result the agent holds for an address and dials only one it
holds none for, so it never waits on a dial whose answer is known. A read
reuses no result the cntlr's last pass, a read or a converge, got of an
address (`cntlrState.reached`), so that two reads of a standby report two
dials however close together they come, which the election counts as two
looks (`dnv-worker.md` AR10); only an address whose dial still runs past
the read's wait answers the last failure again (CN10). A leg
whose side is not provisioned or names no address, a joining or leaving
leg, and a leg whose dial ended with no verdict are not listed; at a level
where a primary attaches no leg nothing is dialled or listed. A primary,
lost or deposed included, lists nothing. No health rule reads the field: it
sets and clears no epoch and changes no row; the failover's election reads
it (`dnv-worker.md` AR5). The dial proves that the listener answers TCP, not
that the disk node admits the cntlr's host NQN or exports the leg.

CN30. **What a read judges** (`dnagent.md` SH28, SH29, SH31). A background
read of a cntlr is a pass marked reading: its probe, the reading of CN28 and
the sweep judging only; a CN's read is its rows and the node sweep judging
only (CN5). A read of an object the node lacks reports the row the cntlr's
last converge wrote when it said more than missing — a row of another
status, or a missing one with `RES_REASON_SOURCE_FAULT`, a wait on a
clone's source (CN18) — and missing otherwise
(a leg whose controller is gone reads missing with what the dial of its
disk node answered, CN10), and an object whose listing did not answer the
last converge's row or an error naming the listing. A listed lvol of a volume that neither the request
nor the made file calls created is the converge's to adopt or refuse (CN14):
a read reports the last converge's row when it is not OK or missing, and
pending otherwise, never OK, so that the worker marks no refused volume
created from a read. The listed source controller of a clone the agent
does not hold detached and whose hydrator does not run (stopped before a
detach that answered an error, or for the forced detach, CN52) reads the
source row the last converge wrote when it said more than OK — a row of
another status than OK and missing, or a missing one with
`RES_REASON_SOURCE_FAULT` — and OK otherwise: a detach that answered an
error stays named by its slice and its error until the next converge. The
verdict of a converge or a read names: the listings
that did not answer; the sweep's leftovers; a namespace's ANA group that
differs from what the pass keeps (CN51); a lease wait that is due (CN50); a
stack left under a deposed term (CN34); a hydrated clone not detached
whose record carries `parented` (CN52); a clone whose detach did not end in
a converge (CN52), the forced one's included; a clone not detached that
needs a source and whose source controller or source bdev the node does
not list while the request names a path to its source, unless it waits for
another clone of the node (CN18: the source is
attached in a converge alone, as after an attach the source's subsystem
refused before the source pool's primary admitted the clone's host); in a
read, under the re-drive rule (CN63), a clone latched for deletion and not
held detached whose every slice's store lists with no lvol degraded (a
converge detaches it, CN52), and a clone with a degraded lvol whose source
bdev the node lists (a converge stacks its slice again, CN45); in a read,
each decision of the leg step that would call `dnv_tgt`
(CN43: a re-add, an add, a replace, a remove, a fail) in a running mirror,
whose slots the mirror changes on its own between converges, but the re-add
of a leg the lineage rule holds with a forced-start record that the request
does not confirm, which waits for a person's confirmation in the request
(`heldForAPerson`); in a read, a row
named under the re-drive rule (CN63), among them a gate that passes the gate
watch's tests a to i (CN65) and is held on an error of its base, fails every
IO in the fail_all its hold's deadline set, or is held on no-space while
every slice's store has room or the rule does not want the hold on no-space
(CN66; never while it waits for a grow), named whether the watch acted or
not (`gateDue`); in a converge,
an old stack or a release not done (CN35, CN55), a freeze that failed
(CN57), a gate the HOLD could not hold and a serving step that could not
read or save; and every step whose call to `dnv_tgt` failed or did not
answer, by the object and the words of the row it wrote (`rowRef.Failed`,
`nameFailedSteps`): a leg's attach, a mirror's start or create, a concat's
create or append, a store's load, create, grow or unload, a volume's lvol or
stripe, a gate's create, lease, mode, attach or resume, the host side's and
a transfer's subsystem, namespace, listener, hosts and ANA group, a park's
mode or drain, a member view, a snapshot take's read of its origin, a torn
snapshot's delete, and a save of the made file. A read names such a row again for an object it finds absent, as
it reports the last converge's row (`cntlrState.lastFailed`). A row of a
state no re-sent request cures is named by nothing: an object of another
identity left alone, a controller of another subsystem, a created slice's
store whose base holds no valid store (`RES_REASON_STORE_LOAD_FAILED`,
CN13), a volume lost
(`RES_REASON_VOLUME_LOST`), refused (`RES_REASON_VOLUME_NOT_ADOPTED`) or
degraded with no clone of the request naming it
(`RES_REASON_VOLUME_DEGRADED`, CN14), a clone refused
(`RES_REASON_CLONE_REFUSED`, CN14), a clone whose volume the request does
not name, a lease lost, a forced start refused. Its code is `ReplyCodeLeftover` when the
verdict is not clean.

CN63. **The re-drive rule** (`redrive.go`; `dnv-worker.md` RW4, RW12). The
worker sends a cntlr's request again only on a round whose code is not
clean, with no backoff, so a cntlr's background read names in its verdict
(`errRedrive`) the rows a converge sent now advances, and no other but a
namespace's add whose holder no listing shows (its row of the table below):

* a wanted object the node does not list though the cntlr's last converge
  reported it OK (`reading.absent`, its rebuild): a host-facing subsystem,
  by the cntlr that builds its NQN (CN16), its namespaces and their gates, a
  transfer's subsystem, namespace and gate, the agent's listener of a
  subsystem of the cntlr (`listenerGone`), an allowed host of the request
  that such a subsystem's list lacks, of a host-facing subsystem the cntlr
  builds or of a transfer's subsystem (`hostsGone`, CN33), and, for a
  primary whose term is neither lost nor deposed, the mirrors, concats,
  stores and stripes. Never
  an lvol: a lost lvol is never made again (CN14), and one whose store is
  not loaded follows the store's row; nor a clone's source controller, which
  CN18's rule names. The converge that follows lists the object again or
  writes a row that is not OK, and the rule names it no more;
* a wait the last converge left (`pass.wait`), once the read sees its
  condition cleared (`redriveWaits`), in a read of a `dnv_tgt` the agent
  accepts under a term neither lost nor deposed. The waits, with what clears
  each, and in the last four lines the cases that no converge leaves, which
  the read tests itself: a leg's by CN10's dial (`reading.legGone`), a
  gate's on the gate's state as the read lists it (`reading.gateDue`), a
  clone's on the listings (`cloneVerdict`):

| What waits | Cleared when the read sees |
|---|---|
| a snapshot take held back (CN47) | its next try due and no store of the pool suspect (`snapRetryDue`); the hydrating origin's clone detached; the store listing the metadata pages a take needs; each gate of the origin absent, with no base, active, or suspended with no hold that resumes it (`snapGatesLetTake`) |
| the rows of a take that waits for a clone's detach, written with no source reason (CN18) | the clone's hydrator backing off (`cloneHydrateBacksOff`) |
| the rows of a take that waits for a clone's detach, written with the source reason while the origin's base does not wait on the source (CN18) | the clone's hydrator not backing off, and the source controller and the source bdev listed (`waitSnapSourceBack`) |
| a host's removal, or a subsystem's remake, behind a gate that holds IO (CN33, CN16) | the subsystem not listed, or none of its gates holding IO (`waitIdleGates`) |
| a namespace whose nsid the gate of a namespace the request dropped still holds (CN16, CN21) | the subsystem listed with no namespace of that nsid over that gate: the index is free once the sweep of the same pass or of a later one removed the gate |
| a namespace's add, of a host-facing or a transfer's subsystem, that a controller of this process holds (CN16) | the controllers and the subsystem listed, with no controller of this process whose paths into the subsystem at the agent's own listener, open by the subsystem's listener and host list, hold it: none whose every path is such a path and that is not a clone source of the pool, and no such clone source whose namespace bdev a member view or an lvol of the node reads (`selfPathsHeld`); a store load of the node that held a clone source's detach (CN52), and the controllers of a host taken off the subsystem's list (CN33), show in none of these listings, so a read names the add they still hold, and the converge it brings waits again until the load answers or those controllers are gone |
| a gate whose UUID the gate of a namespace the request dropped still carries (CN49) | the bdev listing with no bdev of that UUID, by name or alias, but the waiting gate: the UUID is free once the sweep of the same pass or of a later one removed the dropped gate |
| a gate in a transition, in this agent's snapshot barrier or not active after its attach (CN49, CN17), and a park's drain (CN41) | the gate not listed, or in another state that is no transition (`waitGate`) |
| a stripe listed in a state other than online (CN15) | the stripe not listed, or online |
| a mirror listed in another state or term (CN12) | the mirror not listed, or running at the request's term |
| a leg's controller listed with no namespace bdev (CN10) | its namespace bdev listed |
| a clone whose detach did not end in the converge (CN52) | the clone not held detached (`waitCloneDetach`) |
| a leg's controller gone (CN10), the read's own test, no converge's wait | its disk node's listener answering a dial |
| a gate held on an error of its base, or failing every IO in the fail_all its hold's deadline set (CN65), or held on no-space (CN66), the read's own test, no converge's wait | the gate unparked and passing the gate watch's tests a to i on the read's probe, and for a hold on no-space every slice's store listing room or the hold on no-space's rule not wanting the option (`gateDue`) |
| a clone latched for deletion and not held detached (CN52), the read's own test, no converge's wait | every slice's store listed, its lvols listed, and no lvol of the clone's volume degraded (`cloneForcedDue`) |
| a clone's lvol degraded (CN45, CN18), the read's own test, no converge's wait | the node listing the clone's source bdev, at every slice count: a converge makes the member views over it (CN18) and stacks the slice again (`cloneDegradedBack`) |

A read never names a wait whose condition it does not see cleared, but for
the three leg cases below that only the converge's own call can test: a
pool whose other waits all stay blocked gets no syncup from its rounds. The
one wait a read names while it may stay blocked is a namespace's add whose
holder no listing shows (its row above): a syncup a round, each converge
waiting again, while a store load of the node runs (up to
`common.StoreLoadTimeout`) or a removed host's controllers remain. A
converge's step records its wait with `pass.wait` (a key within the cntlr,
the row, why, and the read's test of the condition) as it writes its
pending row, with no change of that row; a read's judgement names a row
with `pass.redrive`; every case of this rule goes through these two calls
and no other mechanism. Each converge's set of waits replaces the last whole
(`cntlrState.lastWaits`, kept by `noteInfo`), a fence watch pass leaves
none, and the set is memory only: a restarted agent's startup pass
converges, and its steps leave their waits again. A wait's test reads the
read's own probe through the lookups a read uses, the request and the
cntlr's memory, with the function the converge decided by; it calls nothing
that changes `dnv_tgt`, refreshes no listing and writes no row. A read that
names changes nothing on the node, and keeps in memory only what it
observed itself and a later read needs: the results of its dials (CN10).

A snapshot take held back by an origin that is not in the request or not
created, by a suspect store, by an origin that is an esnap clone with no
clone of the request or whose chain ends in an external snapshot, is never
named: nothing on the node clears it, or only a load of the store does, and
a new request brings its own converge; a take whose read of its origin
failed writes a failed step's rows (CN30). Waits with no case of their own:
a start that waits for legs, a concat or a store that waits on its mirrors,
a volume that waits on its store and a gate with no base each follow the row
below them, and the lowest is a leg, which CN10's dial or the leg step's
verdict names; a leg not provisioned or not confirmed waits on the request,
which the worker's relay sends again; a lease wait is CN50's; a removed
host whose controllers remain is its waiter's (CN33). A joining leg the
wipe guard refuses, a leg held because its superblock could not be read and
a leg whose re-add the mirror refuses with nothing written are tested only
by the converge's read of the superblock or by its call, which a read may
not make: the leg step's verdict names them each round (CN30), at the cost
of one syncup a round for the pool. A leg the lineage rule holds with a
forced-start record that the request does not confirm is not named: it
waits for a person's confirmation in the request, which brings its own
converge (CN43). A hold whose record the request confirms is named:
a converge that carried the confirmation and did not wipe and add the leg,
as when its re-add answered busy, left the hold standing, and the next
converge wipes and adds it.

A named row is one a converge can advance, but a namespace's add whose
holder no listing shows (above). A converge that follows a named row and
fails writes a failed step's row (`rowRef.Failed`, `rowRef.FailedPending`),
which the verdict names each round as CN30 says: that is the only other way
a named row repeats.

### The other RPCs

CN22. **`PushCloneBitmap`** (`pushCloneBitmap`; `architecture.md`, Bitmap
push protocol). The push needs a cntlr the agent holds, refused as unknown
under the node read lock alone otherwise, and runs under its object lock.
Its gate: the held request carries the clone, and the chunk's two indexes
are each in range, the source slice index below the clone's
`src_slice_cnt` and the chunk index below `common.MaxCloneBmCnt`, else
`ReplyCodeUnknownObject` naming both indexes and both limits. The push
carries no revision: a chunk is position-addressed and its ids are never
reused. A chunk byte-identical to the held one answers at once; any other is
saved first (`LocalCloneBmPath`, replacing the file of a chunk that grew)
and held only once the save holds, so a save that fails answers
`ReplyCodeSaveFailed` and the held set, and the `bm_info_list` of the next
reply, keep what they had; the worker pushes it again. The hydrator takes
the held chunks at the cntlr's next converge (CN52). The sense of a chunk's
bits is `architecture.md`'s (Bitmap push protocol).

CN23. **`GetCnInfo` and `GetCntlrInfo`** answer from the object's latest
observation (`dnagent.md` SH28), taking no lock, reading nothing of the
node and starting no read. A `GetCntlrInfo` with `read_io_stats` also reads,
at the call, each leg's namespace bdev of a primary at a level that keeps
legs, its side provisioned, and each namespace gate at a level that keeps
namespaces (`cntlrIoStat`, `bdev_get_iostat`, one call per bdev,
`passWidth` at once), every counter the answer carries for the bdev,
through the read both roles share (`agent.ReadBdevIoStat`, `dnagent.md`
DN47), so that a bdev that is not there reads as an error in its entry,
never as zero counters; a request the conf gate refuses reads nothing.

CN24. **`CheckCn` and `CheckCntlr`** instantiate the `dnagent.md` SH24 to
SH26 loop: a round answers from the object's latest observation as the info
read does (CN23), and then starts the object's background read when no read
of it runs, no converge of it and no node-level syncup is in flight, and the
start has ended; the info rides with `show_info`, on the stream's first
reply and whenever it differs from the last one sent.

CN26. **`GetThinDeviceBm`** (`getThinDeviceBm`; `architecture.md`, Bitmap
reads). On the primary, for one volume and one slice (`slice_idx`), a window
of the clusters of the slice's lvol of the volume, the volume's size over
the slice count in the pool's store clusters, from `start_cluster` for
`cluster_cnt` clusters, a zero count reading to the part's end; the window
is checked after the pass's probe and before the volume's state on the node
is judged, and one past the part is InvalidArgument, the count compared with
what is left. The read takes the node read lock and the cntlr's object
lock, and is refused while anything of the pool on the node may still
write the volume (`volumeQuiet`): a namespace of the request over
the volume that is not parked and drained under the held request, a clone
that still copies into the volume, or a gate of the pool whose base, open,
closed by a suspend or drained by a resume, is the volume's lvol or stripe,
opened for writes, and that is no parked and drained namespace's gate; a
listing that did not answer refuses it too. It reads the pages of the
lvol's allocated clusters that cover the window
(`bdev_lvol_get_allocated_clusters`), a page refused EBUSY asked
`thinBmBusyTries` times in all, and refuses an lvol whose chain ends in an
external snapshot, whose unlisted clusters may hold data there. The reply
carries no code, so a refusal is a gRPC status: NotFound for a cntlr,
volume or slice the agent does not hold, FailedPrecondition for a cntlr that
is not the primary, or is lost or deposed (CN39, CN34), a held request the
conf gate refuses, and a read the volume's state refuses, Unavailable for a
`dnv_tgt` that does not answer, is refused or stays busy, Internal for
another refusal of `dnv_tgt`. The sense of the reply's bits is
`architecture.md`'s (Has-data bitmap math): the read sets every bit of the
window and clears the bit of each cluster the allocated clusters list, so
that a bit is set only where the lvol holds no data.

CN31. **`InspectGrp`** (`inspectGrp`; `architecture.md`, Repairs,
`InspectGroup`). On the primary, for one group: its mirror on the node and,
for each member — the group's legs, then the new legs of its repair and of
each migration of one of its legs, each with its role and the leg it takes
the place of — whether it is attached and its decoded superblock
(`dnv_mirror_read_superblock`, which opens the bdev read-only, a running
mirror's leg too; the valid slot with the larger key). A member that is not
read says why in `read_error`, as does a read that failed or found a newer
version; a slot that could not be read is named there too, the superblock
then the other slot's. The call holds the node read lock and the cntlr's
object lock only while it reads the request, the node's mirror and which
legs are attached; the superblock reads and the dry run run after the locks,
in a goroutine the call waits for until its own ctx ends, since a read of a
leg whose disk node stalls ends only at the deadline the mirror gives each
slot's read (`dataplane/mirror/design/DESIGN.md`); a read that outlives the
call ends on its own. With a leg, the dry run of a forced start from it and
the further legs (`dryRun`) makes the primary's checks, then asks the
mirror's dry run of the start (`dnv_mirror_start` with `dry_run`, which
decides as the start would and writes nothing), given what the forced start
gives (the legs' bdevs, force, the group's array UUID, the pool's leg
deadline) at the held request's revision plus one, a lower bound of the
term the mark's write gives, through the loop of the forced start
(`forcedLegs`, CN42), so that the two cannot differ. Its refusal, which no
override passes, is the first of a mirror of the group that runs
(starting, running or stopping), a given leg that is no member, a given leg
not attached, the mirror's refusal of the start that the loop does not
pass (a fork, the term, no healthy leg among the given ones, a given leg
that cannot be read, a name in use), and a dry run that did not answer;
`refused_leg_list` names each given leg the loop leaves out with the
mirror's words, and `kept_leg_id_list` the given legs the mirror would keep
healthy. The checks that follow judge the legs of the last dry-run call:
its refusal list holds `COPY_TARGET` for a given leg that is a repair's or
migration's new leg, and `OLDER_LEG` for each member left out that holds a
superblock of the array newer than every given leg's (in the slot read, when
its other slot could not be read), or whose superblock is not read (a slot
of it not read, or neither slot valid, too) and that a given leg's
superblock of the array shows healthy while a given leg is out, or that the
node's mirror or the info of the cntlr's last converge or fence watch pass
(`cntlrState.lastInfo`) shows healthy while a given leg is out, filling or
failing (with no given leg's superblock of the array, every left-out member
holding one is newer), or that the cntlr's earlier converges and fence watch
passes showed healthy while a given leg was out, filling or failing
(`behind`, kept in memory by `noteInfo`: a leg seen healthy again leaves
it), unless a given leg's superblock of the array was written after that was
last seen; each refusal is marked overridden when the request's overrides
name its kind. It writes nothing and starts nothing; its refusals are gRPC
statuses as `GetThinDeviceBm`'s are (CN26).

CN32. **`GetCnStore`** (`getCnStore`; `architecture.md`, Controller nodes,
CheckControllerNodeRestore). It answers the desired state the agent holds:
for each CN of the request's cluster it holds, the one `cn_id` names or every
one for a zero `cn_id`, the held `SyncupCnRequest`'s revision and pointer
list, and a summary of each held cntlr request the list names
(`cnStoredCntlr`): its pointer, revision and role, its thin devices, its
NQNs, the `ns_id` of every namespace and of every one its records park
(`nsParked`, CN41: every clone with auto-resume that is not latched counts
as filling its volume), and the largest side id and the count of sides of
its groups' legs and of its repairs' and migrations' new legs. It reads the held requests under the
leaf lock alone, touches no `dnv_tgt` and changes nothing; with no CN of the
cluster held it answers `ReplyCodeUnknownObject`.

### The test hooks

CN61. **The product build has no hook** (`dnagent.md` CM7). The role's
hooks live in the test build alone (`TestHooks`, set only by the test
build's flag and environment, `cnTestFlags` and `cnTestHooks`): the product
build (`testhooks_product.go`, `TestBuild` false) holds no event, reads no
hold folder and runs no mutant, and its `cn` and `check cn` refuse
`--test-hold-dir` as an unknown flag.

CN62. **The hold folder and the mutant.** In the test build,
`--test-hold-dir` names a folder: a pass that reaches a timeline event with
a file of the event's name and the hold suffix in it writes a reached mark
naming the event and the pool, then waits in its own goroutine until the
hold file is gone, at most `holdBound` or until its ctx ends, so that a test
acts — a kill, a leg's snapshot — at exactly that point. The events are the
pass's timeline records (the term written, the freeze, the stripes deleted,
the unloads, the mirrors stopped or deleted, the detach, the store loaded,
the snapshot barrier's suspend and take, among others) and the hydrator's.
The environment variable the test build reads (`cnMutantEnv`) names a
mutant the suites must catch: `MutantCloneNoFinalCheck` makes the converge
detach a hydrating clone at once, with no final check (CN52).

## Integration test plan

The cn role's unit tests run on the fake `dnv_tgt` (`dataplane.md` DP24):
every rule above, the crash walks that end the process before and after each
mutating call of a pass and start it again over the same local store and
node, and the comparison with the fake agent (`dnv-worker.md`, Integration
test plan). They converge one cntlr more than `MaxCntlrCntPerCn` on the
fake, each the primary of a pool of its own, since the agent bounds no
count, and one primary of the widest redundant pool: `MaxSliceCntPerSp`
slices of `DefaultMaxDataGroups` data groups each, every group a mirror of
`MaxLegCntPerGrp` legs, the data groups past the first added as a grow adds
them. What they cannot show runs on the lane:

**The lane smoke.** `integtest/cn_smoke.sh`, a run of the runner
(`layout.md`, Directory tree, The runner) against the lane through
`integtest/lanelib.sh` (`dataplane.md` DP26), drives one DN-role
`dnv_tgt` with three dn agents and two CN-role `dnv_tgt` with a cn agent
each, all of the test builds and each process started with its role
config, through `integtest/cnagentctl` and `integtest/dnagentctl`, which
play a minimal worker, with the lane's kernel NVMe/TCP host as the pool's
host. It shows, on the real processes: a pool of one slice whose groups
have two legs each, the sides fenced to the first primary's host NQN of its
term and the primary building its stack over the relayed confirmations and
serving its term after the lease wait (CN10, CN12, CN13, CN50); the kernel
host connecting through both cntlrs, one namespace with two paths, one
optimized and one inaccessible (CN16, CN51), and a verified fio load
running throughout; a planned handover with HOLD and FLIP, with no fio pass
failing and no sample of the host showing every path inaccessible, the new
primary skipping its lease wait on clean starts or waiting it, which the
smoke logs and does not judge (CN55, CN56, CN50); a
takeover after the new primary's `dnv_tgt` is killed, the old one serving
only after the whole lease plus margin, and the killed node's agent
reporting the restart and taking its standby request when its process comes
back (CN39, CN54); an agent killed and started again while IO runs, which
sends no mutating call and reports the term served (CN2); and a teardown by
syncups with no cntlr and no side that leaves no dnv object, no file of the
pool, no SPDK process and no hugepage. The pauses it measures — the
handover's, the takeover's and the agent restart's — are logged and never
judged. The smoke runs the debug variant's test builds; a pause it logs is
that variant's (`dataplane.md` DP9).

**The driver.** `integtest/cnagentctl` speaks `ControllerNodeAgent` and
prints each reply as protojson, its info reads answering from the agent's
latest observation and its fresh rounds waiting for one read after the
command began (`dnagent.md` SH28, SH29). For the smoke it plays a minimal
worker: it writes a pool's record as a request that names no cntlr, sends
it to one cntlr with that cntlr's role, the pool's term, a standby's release
and a primary's relayed confirmations, writes into the record what a
primary's report shows created, as the worker records it, and polls a cntlr
until its report shows the term served, the term released or every gate
with no base.

## Known limits

* **A gate whose base keeps failing is resumed by the watch once per hold
  and by a converge once per check round** (CN65); between them its hosts'
  IO waits for the gate hold and then gets a path status.
* **The hold on no-space follows the stores, and goes on only at a
  converge** (CN66). It goes off within a watch period when a store gets
  stuck under a held gate; a pool whose stuck store got room again keeps
  failing writes that need space at once until its next converge, which the
  delete of a snapshot or a volume brings and room a host's unmap alone
  freed does not. The agent cannot see that a grow will not come for lack of
  room on the disk nodes or a short budget: the hold then only delays the
  error. While a write waits for space every IO of its namespace waits with
  it, reads too.
* **A deposed primary serves nothing until a higher term.** A primary whose
  lease is lost on its node keeps the standby shape at that term and
  reports its mirrors lost (CN34), so its pool fails over by the worker's
  election, or, with no other candidate, the worker promotes the same cntlr
  again under a new term (`dnv-worker.md` AR5); until then the pool has no
  serving primary.
* **A primary's stack with no term file is taken down** (CN35, CN57). The
  agent holds the term files it loaded at its start, so one that starts
  again without a cntlr's term file while its `dnv_tgt` serves on, its
  local files lost or cleared, or the term file alone removed (CN37) or
  skipped at its second read, meets the primary's stack with no term file
  in the startup pass (CN2), which converges the cntlr's stored request,
  or else at the cntlr's next request: the term step takes it as built
  under another term and runs the deposed teardown over it, whose freeze
  loses the lease of the pool's lease group and term for the life of the
  process. The build that follows meets that lost lease and deposes the
  term (CN34), so the pool of each cntlr met with no term file fails over,
  or is promoted again under a new term: every pool whose primary is on
  the node when the local files are lost or cleared, that cntlr's pool
  alone when its term file alone is removed or skipped. Its mirrors,
  deleted with no orderly stop, start unclean. Until then the stack serves
  on. The step of an etcd restore that clears every agent's local store
  under a running `dnv_tgt` does this on every controller node, to every
  pool whose primary holds a stack there, once the workers start
  (`architecture.md`, etcd backup and restore).
* **An agent restart forgets what the agent keeps in memory.** The legs
  given to a start (the serving falls back to the healthy slots of the
  mirrors running at the term), the receipts of the confirmations (a
  restarted agent that has not served its term waits a whole lease plus the
  margin from its restart), the snapshot barriers (the next pass resumes the
  gates, and the torn rule cleans up), the snapshot retries and the suspect
  stores (a suspect store is trusted again), the hydrators (started again,
  from what the lvols hold), the scrubs seen to end (a scrub runs again),
  and the fills stopped for want of a readable source (CN43: the leg's fill
  is tried once at once, then backs off again). Each costs time, not data. The deposed mark (CN34) is read again
  from the node. The legs seen lagging behind others (CN31's `behind`) go
  too: after a restart a forced start's dry run judges a left-out leg it
  cannot read from the superblocks, the node's mirror and the passes since
  the restart alone, so it can miss an `OLDER_LEG` that only an earlier
  pass showed.
* **The safety files are read twice and trusted by their content** (CN37,
  CN59). The start's wait (`waitSafetyFiles`) loads every term and made
  file and keeps nothing of them; the store's load (`loadStore`) reads them
  again, and a file that fails that second read is logged and skipped, so
  the agent starts with no term gate for that cntlr, or with an empty made
  record for that pool, which its next save writes over the file. A record
  is keyed by the ids inside it, never held against its file's name, and
  carries no checksum: an empty file decodes as a record of cntlr 0 and
  loads. And one term or made file that does not decode keeps the whole
  agent starting (CN37), so every pool of the node reads as down after the
  start hold, the healthy ones too.
* **A restart can run a forced start the operator withdrew** (CN42). The
  forced start acts on the mark of the request the agent holds, at its
  term, while no attempt of it is recorded (`ForcedTried`), and the
  startup pass converges the stored request (CN2). An agent that restarts,
  its `dnv_tgt` still running, after the operator withdrew a mark whose
  start waited for its legs and before it saved the request that withdraws
  it, runs that forced start once the legs are attached.
* **A pass has no bound of its own** (CN9, CN36). A converge runs on the
  process's context, its polls alone held to `common.InCallPollBound`: a
  store's load waits up to `common.StoreLoadTimeout` of its metadata pages,
  which is no shorter than the worker's call bound, and a release in HOLD
  suspends the gates, each up to its drain, unloads the stores, stops the
  mirrors and detaches the legs one after another (CN55). Such a pass goes
  on under the cntlr's lock after the worker gave its call up, and a later
  request of the cntlr, a demotion or a promotion, waits behind it.
* **A forced start can leave out a leg it cannot read, with newer data,
  with no override** (CN31). The dry run, which is `ForceStartGroup`'s
  loss guard, lists `OLDER_LEG` for a left-out leg whose superblock it
  cannot read only when a given leg's superblock, the node's mirror, the
  info the cntlr last kept of it or the legs seen lagging (`behind`) show
  that leg healthy while a given leg is out. A given leg that went out before
  any superblock of its own said so still calls every leg healthy and
  shows nothing, so with the leg of the newest data on a disk node that
  cannot be reached, a forced start from a stale leg passes with no
  override, and the writes only the unread leg held are lost with no
  error. A new primary after a failover holds no reading of the group's
  mirror and no `behind`, and a restarted agent has forgotten both (the
  item on an agent restart, above), so either makes the case likelier.
* **A forced start's dry run cannot see everything the start meets**
  (CN31). It reads the legs read-only with no claim, so a leg another
  writer on the node has claimed reads all the same and the start then
  cannot open it; it makes no lease object, so a lease of the term lost on
  the node shows only at the start; it judges at a lower bound of the term,
  which refuses where the start would pass only while the agent's request
  is behind the pool; and the start's own superblock writes can fail. Each
  of these is the start's refusal, after the dry run passed.
* **A host's controllers that outlive its removal's waiter are watched no
  more** (CN33). Once the waiter's bound has passed, the subsystem's row
  reads OK while a controller of the host taken off its list may still be
  connected, its path open, and only the record "cn host's controllers
  remain", which names the subsystem and the host, shows it. The host cannot
  connect again; a controller that stays is ended by the host's own
  disconnect, or by a restart of the node's CN-role `dnv_tgt` once its
  primaries are handed over (`dataplane.md` DP5).
* **The reset of a silent source needs `ss`.** The reset of CN53 runs `ss`
  of iproute2 as root and needs a kernel that destroys sockets on request;
  where either is missing the reset fails, is logged, and the hydrator only
  backs off, so a silent path to the source recovers by the controller's own
  reconnect alone.
* **A source that completes no read for a whole `hydrateCallTimeout` is
  reset** (CN53): a single read of the source that takes longer than that
  never completes, since each reset fails it, and the hydration then makes
  no progress until the source reads faster.
* **Only a hydrate call probes a clone's source** (CN53). While no hydrate
  call runs — at a level that keeps no hydrator, while the clone's volume
  has no base, or once nothing is left to copy and the detach waits — a
  source whose path goes silent is not noticed and its connections are not
  reset, and a host's read of a cluster the clone does not hold waits on
  that path with no bound below the gate. A clone latched for deletion has
  no hydrator: its forced detach resets the source's connections only when
  a read of its lvols answers busy or a gate's suspend reaches its timeout
  (CN52). A node's `dnv_tgt` stopped while a hydrate call hangs on a silent
  source waits at its stop for that call to end.
* **A controller node reads a source subsystem for one clone at a time**
  (CN18). Every controller a `dnv_tgt` attaches connects under the
  process's one Host ID, and a source target of dnv admits one controller
  of a Host ID per listener of a subsystem (`dup_host_policy`
  `restrict_per_listener`); two clones of one pool also share their host
  NQN, so SPDK refuses the second controller of one address and host
  outright. A second controller would gain nothing either: its namespace
  bdev carries the source namespace's identity as its UUID, which the
  first one's bdev holds, and SPDK registers a UUID once. So a second
  clone of the same source whose primary is on the node waits, attaching
  nothing, until the first one's controller goes, after its detach or, for
  a refused clone, once it leaves the request, then copies; its source row
  names the reader and reads as a wait on the source, which keeps no
  primary from settling (`dnv-worker.md` HL2). A clone that waits before
  its copy started gets no base (CN14), so its volume serves its hosts
  nothing. A clone in mid-copy can
  meet such a reader too, as when its pool's primary moves onto the node,
  or the node's `dnv_tgt` restarts and the other clone attaches first.
  Over several slices its lvols then open degraded, since its member
  views are its own (`ViewUuid`), and its volume serves nothing until the
  other clone has detached, its whole copy ended; its forced delete (CN52)
  waits as long, since SPDK refuses to detach a degraded lvol. Over one
  slice a load opens its lvol over the reader's source bdev, which carries
  the UUID the lvol names as its external snapshot: its volume serves and
  its hydrator copies through the reader's controller while its source row
  still reads as the wait, and the reader's controller stays after its own
  clone's detach, and after a teardown of the reader's pool on the node
  (CN55), with no detach call, until that lvol is detached (CN21); a third
  clone of the source on the node waits as long. Such a clone's hydrator
  probes a source bdev of its own (CN53), which it does not have, so a
  silent source is not reset for it. The copy goes on only while the
  source admits the reader's host. A transfer of this cluster admits the
  clone-source host of each cntlr of the pools that hold a clone of it
  (`dnv-worker.md` RW16): once the reader's pool holds none, its own clone
  drained, or the reader pool's cntlr on the node is deleted or replaced,
  the source pool's cntlrs take that host off the transfer, which ends the
  reader's controller and refuses each of its reconnects, and a source
  elsewhere does the same once its operator removes the host. Once the
  reader's own clone has detached, or its pool's stack has left the node,
  no pass keeps the reader's paths either (`cloneSource` and
  `dropCloneSrcPaths` run only for a clone that needs a source), so a
  change of the source pool's cntlrs that leaves the one serving the source
  with no path from the reader stops the copy the same way. Every hydrate
  call of the clone then fails, a host's read of a cluster not copied
  fails, and a thread's first channel to the source can stall the IO of
  its slice's store (the entry below, with no path left). Nothing re-drives
  the clone: a reader is listed (`cloneSourceDue`) and the clone has no
  source bdev of its own (`cloneDegradedBack`), so neither verdict names
  it. A delete with force (CN52) detaches it, its volume reading zeros
  where it had not copied, only while no host read is held up so: a held
  read never completes, so the forced detach's gate suspend reaches its
  deadline at every try, and the reset of the source's connections finds
  none the source has not ended already. A restart of the node's
  `dnv_tgt`, or a move of its pool's primary to another node, ends it
  either way.
* **A store load the agent gave up on runs on outside `cloneSrcMu`** (CN52,
  CN1). A load holds the lock shared until its call answers, and a load that
  gives no answer within `common.StoreLoadTimeout` of its metadata pages
  goes on in `dnv_tgt` (the next load of its base meets `EBUSY`,
  `storeInvalid`); the agent tracks no such load. As its blobs open, before
  its lvol bdevs register, it may open the lvol of a one-slice clone over
  another pool's clone-source controller's namespace bdev, as such a clone
  reads through that controller (the item above). If that pool's pass
  detaches the controller then (`cloneSrcDetach`: its own clone detached,
  its sweep, its teardown), the detach's fresh look lists no lvol of the
  load yet and sends the detach, whose unregister waits on the lvol's hold
  on its external snapshot until SPDK's delete gives up (10 s), the
  controller left being deleted under that lvol (`cloneSourceInUse`). At
  that controller's first path drop the clone loses its source: its copy
  stops and a host's read of a cluster not copied fails, and no pass moves
  it on. A restart of the node's `dnv_tgt`, or a move of the clone pool's
  primary to another node, ends it. It needs a load past its time bound
  whose blobs open while the other clone's controller goes.
* **One unreachable path of a clone's source can stall its slice's IO on
  a thread** (CN18). A clone's source controller is multipath, with a path
  per source cntlr that keeps reconnecting (`cloneSrcCtrlrLossSec`), and
  the CN role's bdev_nvme retries no failed IO (`dataplane.md` DP7): SPDK refuses a
  new IO channel of the source's bdev whole while one path cannot make its
  queue pair, a disabled path aside. The blobstore then has no channel to
  the clone lvol's external snapshot and fails the op with no memory, the
  lvol bdev completes it so, and the bdev layer retries it without end,
  queueing behind it, on that thread, the IO of every lvol of the slice's
  store, and the hydrator's calls of that slice stop. It lasts until the
  path's cntlr is back or the worker's request drops the path; a delete
  with force of the clone (CN52) waits as long, since its gate suspend
  cannot drain the held IO and reaches its deadline. The agent
  does not disable such a path, though SPDK has an RPC for it: in SPDK
  v26.09 a disable that lands while a failed reconnect's disconnect is
  still in progress (the path lists `enabled`) meets that disconnect: its
  own disconnect is refused as busy, so it completes as a failed reset,
  whose next step, the disconnect for the delayed reconnect, is refused the
  same way and completes the reset again at once, each time dropping a
  reference no one took, until, within that one call, SPDK's assert on the
  last reference stops `dnv_tgt` or, in the release build, the controller
  is freed while still in use (`dataplane/docs/upstream/`, draft 25).
* **A clone source other than a dnv transfer can stop the node for up to
  30 s after a namespace change** (CN16, CN18). SPDK's host answers a
  target's namespace-change notice with a Get Log Page that it waits for by
  polling the controller's admin queue, on the thread that polls it, until
  the answer comes or the admin timeout of 30 s passes
  (`dataplane/docs/upstream/`, draft 26). No controller of the node's own
  process gets that notice from the node (CN16), and no transfer, of this
  cluster or another, sends one (CN17); but a clone whose source is any
  other subsystem at the clone's own paths, another cluster's host-facing
  subsystem or a target outside dnv (`architecture.md`, Common
  validation), gets one whenever that subsystem's target adds or removes a
  namespace of it, of any volume. A target that stops answering right after it sent the
  notice, as one that hangs or one cut off with no reset of the
  connection, holds that thread up to 30 s: the agent's calls to
  `dnv_tgt` wait, and on a node of one core so does every poller, the
  mirrors' lease polls and the legs' keep-alives among them, so that every
  term the node serves can lose its lease and its primary be deposed
  (CN57). The agent cannot keep it away, as the source's target changes
  its namespaces as its owner does (`dataplane/open_questions.md` B34).
* **A clone latched for deletion whose source is gone for good while a
  slice's lvol is degraded is never detached** (CN52). The forced detach
  needs every slice's lvol opened with its source, and SPDK refuses to
  detach a degraded lvol; a source in another cluster, whose transfer this
  cluster cannot hold, can vanish first, and a store of the pool loaded
  after that opens the lvol degraded, with no bdev. The volume then serves
  nothing, the clone's source row waits on the source, and the clone's
  record stays until the operator deletes the volume, which removes the
  lvol and ends the wait (`dnv-worker.md`, The clone drain).
* **A clone's detach does not cover a gate left suspended** (CN52). The
  detach suspends the gates that hold an open base over the clone's volume
  (`cloneGatesReading`), and only those active or held; a gate left
  suspended with the action resume, as after a resume that failed, has no
  open base and is not among them, and its deadline can open the base again
  during the detach, so that a read of a hole then in flight uses the
  source's channel the detach destroys.
* **Clone sources are attached one path after the other before any mirror
  starts** (CN18). Step 6b runs before step 7, and each path's attach waits
  up to the controller node's TCP connect bound (`dataplane.md` DP7) when
  its address takes no connection, up to SPDK's own bound on the
  transport's opening exchange when the address takes the connection and
  nothing answers there, and up to the Fabrics Connect bound of the leg
  deadline (`connectTimeoutUs`) when the source answers that exchange but
  not the Connect. So a source that cannot be reached costs every converge
  of the clone's pool one such bound for each of its paths, a takeover's
  too, before the pool's own mirrors start.
* **A replace whose data bitmap is never answered, or whose new leg the
  wipe guard keeps out, waits for a cancel** (CN43, CN46). A replace has no
  deadline, and its new leg's fill copies nothing until the mirror's
  request for the data bitmap is answered. The mirror's responder answers
  each request it reads, with every region for
  what it cannot read, but while its own reads of the mirror, the concat or
  the store's used clusters fail or go unanswered, the request stays open:
  the new leg stays filling and takes every write, the old leg stays a
  member, and the replace does not end by itself, until those reads succeed
  or the cancel or abort that makes the new leg a leaving leg fails it. A
  new leg whose writes fail, or pass the leg deadline, is still dropped by
  the mirror's leg rules. Only the responder's log records (`msgResponder`,
  one for each new error) say why; no row of the report names the open
  request, and the worker waits for the replace (`dnv-worker.md`, Known
  limits). The wipe guard (CN43, `wipeGuard`) keeps a joining leg out with
  no clock either, while its superblock cannot be read or names it a
  healthy member of the array, a copy an earlier primary completed: each
  pass leaves its row pending with the guard's text, which is a repair's
  refusal too (CN60), and the worker waits as well, until a
  pass reads a superblock the guard lets through or a cancel or an abort
  makes the new leg a leaving leg.
* **A fill whose last source cannot read a region gets no further**
  (CN43). The mirror never fails its last healthy leg and skips no region
  (`dataplane/mirror/design/DESIGN.md`), so a fill that cannot read a
  region from any healthy leg stops there; the agent backs off, the leg's
  row names the leg that could not be read and the region, and each later
  try stops at the same region while it does not read. Nothing copies past
  it: the group runs a copy short until the region reads again or its data
  is moved off the unreadable leg.
* **The made file keeps an entry for every volume made under the pool**
  (CN59). No pass forgets a volume's lvols or snapshot take
  (`DropVolume` has no caller), so the pool's made file grows by an entry
  per volume lvol and per snapshot take for as long as the pool lives on
  the node, and every save of it writes it whole; the node sweep removes it
  with the pool's term files once nothing of the pool is left (CN21).
* **Every pass over a cntlr lists the whole `dnv_tgt`** (CN28). A converge
  and a check read of a cntlr each begin with the probe's listings of every
  object kind of the node's process, with no filter, a converge makes them
  again at its end, and every cntlr of
  the node shares that process, so the work of one check round over the
  node grows with its cntlrs times the objects of the process. Nothing
  shares or caches a listing between passes, since a pass's creates and
  removals rest on listings of its own. The cost is read from the code,
  not measured.
* **Every primary converge asks once more for each hidden snapshot** (CN48).
  The collection of hidden snapshots (`snapGcStore`) runs in every primary
  converge that finds every slice's store up, over each slice store that
  holds one, a takeover's too, and reads each hidden snapshot lvol's bdev
  with its own `bdev_get_bdevs` to count its clones (`snapClonesOf`), under
  the cntlr's lock and before the gates' step: a pool of many snapshots
  over many slices pays that many calls in each converge before its gates
  take their bases. A check read runs no collection.
* **A leg source address bounds the node's connections.** SPDK binds a
  connection's source address before it connects and asks the kernel for a
  local port at the bind, so with a leg source address (CN-CM1) each leg
  and clone-source connection takes a local port of its own: one
  controller node holds at most as many of them as the kernel's local port
  range has ports, where without the setting the bound is for each
  listener. A leg controller is one admin connection and one for each IO
  queue pair. One setting serves the legs and the clone sources (CN18), so
  a clone source on another pool's controller node, reached over the host
  network, is connected from an address of the leg network when the
  setting names one: that node must route back to it, and a reverse-path
  filter on the way must let it through.
* **A leg's dial proves the listener, not the leg's subsystem** (CN10). A
  disk node's listener is one port for every leg subsystem of the node: a
  read names a leg whose controller is gone once that port answers TCP,
  whether or not the leg's subsystem admits the cntlr. While the listener
  answers and the attach fails, the failed attach's row is named and the
  request sent again every check round, until the export admits the cntlr.
* **A leg whose controller bdev_nvme gave up comes back through the worker
  alone** (CN10, CN63). Only a converge attaches a leg, and a read names a
  leg with no controller only once a dial of its disk node's listener
  succeeds, so the leg is attached again one check round after its disk
  node's return at the earliest, not at the return, and never while no
  worker sends the request again, as in an outage of the control plane,
  through which its group runs a copy short. A leg back within the loss
  timeout needs none of it: its controller reconnects by itself.
* **A cntlr whose stored request the conf gate refuses reports clean**
  (CN8). The disk node errs its store row for a stored request it cannot
  use (`dnagent.md` DN27); the cn agent reports such a cntlr with no row and
  builds nothing, so the worker reads its check rounds as OK and the fault
  shows only in the agent's log records of an invalid stored conf, until a
  syncup at a later revision of the pool replaces the file.
* **A volume costs its primary's `dnv_tgt` heap memory by its size, not by
  its data.** The slice store keeps, for each lvol, an array of 8 bytes for
  each store cluster of the lvol's size, a thin lvol's too, allocated from
  the heap and zeroed when the lvol is made and at every load of the store
  (the blob resize of the fork's blobstore), outside the hugepage memory; a
  snapshot volume adds two lvols of its size, its own and the hidden
  snapshot of its take. Only the gateway's volume ceiling
  (`architecture.md`, Thin devices) bounds it, by the pool's own ceiling
  and not a fixed size, so a pool created with a large `max_data_groups`
  admits a volume whose array a controller node's memory must hold, at its
  first primary and at every cntlr that takes the pool over.
* **The node sweep takes the host-facing subsystems of another record of
  the agent** (CN21). The node sweep keeps the host-facing subsystems the
  held cntlrs of the one controller node it sweeps for name
  (`orphanSubsystems`), and takes any other of dnv's model and serial
  (`ownSubsystem`) once it is past the grace: an agent that holds a second
  controller node's record, of another cluster or of a node created again
  under a new id on the same machine, deletes the subsystems the other
  record's cntlrs serve at the node sweep of a later `SyncupCn`.
* **A data bitmap sent in pieces can be cut off by another upload**
  (CN46). A bitmap too large for one call is sent in pieces of
  `BitmapPieceBytes`, and the mirror keeps one pending upload for each
  mirror name, dropped by a piece at offset 0 or of another token: the
  responder's answer and a pass's token 0 for the same mirror can cut each
  other off, both refused as continuing no upload. The responder answers
  again at its next poll; the token 0 is not sent again in that pass, so
  the mirror's resync stays over every region, or its scrub runs over the
  bitmap it held (CN44). It needs a bitmap past one call: a group above
  about 9 TiB at the default region.
* **A resync after a crash with one healthy leg walks every region at the fill
  rate** (CN44). After an unclean start of a group with one healthy leg every
  region that holds data is still marked for the compare and walked, though
  the walk reads nothing, there being no second copy, and the walk is charged
  the pool's fill rate: with a rate set it lasts the group's data over the
  rate, and until it passes a region a first read there waits for that
  region's barrier (`dataplane/mirror/design/DESIGN.md`). With no rate set it
  ends at once.
