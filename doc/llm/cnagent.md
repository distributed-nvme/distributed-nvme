# cnagent.md — the cn role of `dnv-agent`

This document owns the cn role of `dnv-agent`: package `cnagent`, which
serves `ControllerNodeAgent` and builds each cntlr's stack in the node's
CN-role `dnv_tgt`, the cn-only flag of `cmd/dnv-agent` and the role's test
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
cntlrs of different pools converge at once (CN1).

### Files

`agent.go` holds the options, the server and its state, the startup pass,
the view of the node's `dnv_tgt`, and the loops of the fence watch, the
store test and the data plane; `server.go` the RPC handlers, the check
streams, the observations and the background reads; `intake.go` the
syncups' gates and intake, the names a request wants, the prompt set and
the sweep's grace; `files.go` the local store files; `probe.go` one pass's
reading of `dnv_tgt`; `converge.go` the pass and its order, the waits and
their waiters, and the background tasks; `rows.go` the rows, the typed
fields and the reading of the node at a pass's end; `deposed.go` the term
step, the deposed teardown and the fence watch; `hostside.go` and
`gates.go` the host side, the park and the gates; `legs.go` and
`mirrors.go` the legs and the mirrors; `store.go` the concat, the slice
store, the re-stack and the data bitmaps; `volumes.go` and `snapshots.go`
the volumes, stripes and snapshots; `clones.go` the clones and the
transfers; `serve.go` the serving; `release.go` the standby and the
release; `levels.go` the levels; `sweep.go` the sweep; `rpcs.go` the other
RPCs; `testhooks.go`, `testhooks_dnvtest.go` and `testhooks_product.go` the
test hooks (CN61, CN62). The file list is a guide; package boundaries are
binding.

## `cmd/dnv-agent cn`

CN-CM1. The `dnagent.md` CM2 flags gain one cn-only flag, `--capacity`: the
capacity budget in bytes this CN is willing to host, which `GetCnSize`
answers (CN3); zero means "use the control-plane default" (`DefaultCnCap`,
the largest budget), so the flag is optional. It is a string flag held to a
plain decimal number (`capacityFromViper`, `dnagent.md` CM3).
`--tgt-socket`, which both roles take, defaults to the socket the CN-role
unit gives its process (`DefaultTgtSocket`; `dataplane.md` DP6). The test
build adds `--test-hold-dir` (CN62). `addCnFlags` adds them, and `dnv-agent
check cn` takes every flag of `cn`. The dn does not take them.

CN-CM2. `runCn` is the cn's start (`dnagent.md` CM4): the values every role
requires, the log level, then the role's options (`cnOptionsFromViper`):
the local store, `--capacity`, the host-facing listener of the four
transport flags, a client of the node's `dnv_tgt` over `--tgt-socket`, and
in the test build the hooks (`cnTestHooks`). `ValidateOptions` refuses,
before anything starts or touches the node, an empty socket, a transport
other than TCP (`NvmeTrTypeTcp`), an address family other than ipv4 or
ipv6, and a listener with no address or no port. The shared lifecycle then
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
(CN34) and the locked half of `GetThinDeviceBm` and `InspectGrp` take the
node read lock and the cntlr's object lock; a CN's background read the node
read lock alone. `GetCnSize`, `GetCnStore`, the info reads, the check
rounds and the counters of `GetCntlrInfo` (CN23) take none, and neither do
the hydrators, the data-bitmap responders and the scrub watches, which make
calls to `dnv_tgt` only. Cntlrs of different pools converge at once under
the node read lock, the startup pass `startupWidth` at a time; within one
pass the slices of a pool build at once, `passWidth` at a time, unless a
slice is stacked again in place (CN45). The fence watch takes a cntlr's
object lock only when it is free (CN34). The server's own maps are guarded
by a leaf mutex never held across a call.

CN36. **Waits of a pass, and their waiters** (`architecture.md`, Common
agent rules, Waits inside a converge). Every poll of one pass — an object's
wait to leave a listing, a gate's transition, a host removal's wait for its
controllers — stops at what is left of `common.InCallPollBound`, counted
from the pass's first poll (`pollLeft`), so that the polls of one pass
together never reach the worker's deadline of the call. A poll so stopped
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
waiter may wait for that lock, and the process's end cancels every task and
joins them all with the background reads (`WaitBackground`).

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
answered, the process is accepted and no cntlr is lost (`keepInstance`);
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
`agent.CheckDataPlane` and the CN role's requirements (`DataPlaneCn`;
`checkDataPlane`): at its start it waits for a process it accepts (CN2),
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
sources (no leg row: a leg's row is the leg's health, HL2), every one
`RES_STATUS_ERROR` with `RES_REASON_DATA_PLANE_RESTARTED`, so that a pool
with no host-facing subsystem shows the loss too, and its info carries no
typed field, so its pool fails over (`dnv-worker.md` AR5); its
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
  (CN17), and step 12b, the clones' hydration (CN52);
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
it, and a sweep removes nothing in that pass (`dataplane.md` DP16). At the
pass's end the reading (`readRows`) writes, from the node as the pass leaves
it, every row no step wrote and every typed field (CN60), so a converge and
a read report alike: a step writes only the conditions it finds — an error,
a wait, a difference — and the reasons its decisions establish.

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
  (CN55) in place of what follows;
* otherwise tears down an old stack by the deposed teardown (CN57): any
  stack object on a standby; on a primary, a stack with no term file, built
  under a lower term, or whose mirrors run at another term, are frozen or
  do not hold their lease, and a gate that follows the lease of a lower term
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
* per namespace, a gate (CN49) with no base, then the namespace over it
  (`nvmf_subsystem_add_ns`): its nsid and its ANA group the namespace's
  index, its uuid and nguid the record's. A namespace of that nsid over
  another bdev, or of another identity, is an error row, never changed;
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

CN33. **A host taken off a list** (`ensureHosts`; `architecture.md`,
Primary cntlr). A host the request no longer allows is removed only once
every gate of the subsystem's namespaces is idle — no queue, no transition,
and a gate that holds IO only in mode fail_all (`gateIdle`) — since a
removal pauses the subsystem for its namespaces' IO; until then the row is
pending, naming the gates. The removal (`nvmf_subsystem_remove_host`, its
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
semantics). A namespace is parked while the request keeps it effectively
suspended (`nsParked`): its suspended flag, or a transfer with auto-suspend
naming it, unless a clone with auto-resume fills its volume. On a primary,
before the gate step, each parked ready namespace's ANA group goes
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
`legReconnectDelaySec` and `legFastIoFailTimeoutSec`, so that a lost path
fails its IO at once and the mirror's leg deadline judges the leg; the legs
attach `passWidth` at a time. A controller already listed is kept once its
namespace bdev is listed, whether or not the request confirms its leg
again: its host NQN carries the term, which no other cntlr or term carries,
and a confirmation holds for its term. A listed controller to another
subsystem or of another host is an error row, left alone. An attach that
did not answer is read again, and a controller listed after it is kept.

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
  pending, neither started nor created;
* else, with every member attached, created (`dnv_mirror_create`, wipe),
  which overwrites only superblocks of other arrays; the made file records
  the create once it answers, and nothing is built on the mirror or
  reported before that save holds.

A start is given every attached leg of the group, its members and its
joining and leaving legs, so that the superblocks judge each: a refusal that
names a joining or leaving leg starts again without it, a bounded number of
times a pass, and a member refused while joining legs are given starts once
more without them; a start that misses a healthy leg waits, pending, and any
other refusal is an error row. The legs given to a start or a create at the
term are kept for the serving (CN50). A start or create that did not answer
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
term, is started by force (`dnv_mirror_start` with force) from the leg the
mark names and the further legs it gives, every one attached, else the
group waits with no attempt recorded. The attempt is saved in the made file
before the call, so a refusal, a crash or a restart never makes a second
attempt for the same group and term; once it is held, the group follows
CN12 again. A forced start never creates.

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
  the mirror's replace (`dnv_mirror_replace_leg`, wipe, no deadline:
  `replaceDeadlineS` 0, so that the mirror never drops a new leg whose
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
  failed when filling; any other is left and logged.

A re-add that did not answer, or that the mirror refuses as busy, is tried
again by the next pass, and one it refuses as done, the leg healthy or
filling already, counts as done. One refused because the leg holds no usable
superblock, was removed from the mirror or is no member of it is removed and
added again with wipe; one refused for a superblock of another array or
geometry writes nothing and is an error row; one refused because another
lineage wrote the leg is judged as below. A removal that did not answer, or
that the mirror refuses as busy, waits, pending; one refused because the leg
is the mirror's last healthy one is an error row, and the agent never
removes that leg. `dataplane.md` DP15 says which of these answers are read
from the message's text.

A joining leg is never wiped while its superblock cannot be read or carries
the array's superblock naming itself a healthy member, a copy an earlier
primary completed (`wipeGuard`): it waits, and the repair's or migration's
verdict says why (CN60). Such a superblock older than the running mirror (by
term, then generation), whose leg holds no slot of the mirror and is not the
joining leg's (the slot UUID the record holds for it), is a leftover of a
leg the array dropped, removed while it could not be reached, at the head of
a new side on extents that leg's side held (a disk node zeroes nothing,
`dnagent.md` DN36): it guards nothing (`staleSuperblock`). A re-add the
mirror refuses because another lineage wrote the leg reads the leg's
superblock (`lineageHold`): a forced-start record that no lineage
confirmation of the group names (leg, forced term and generation) holds the
leg, as does a superblock that cannot be read, which holds it with no
record; a held leg is left alone, its row pending with
`RES_REASON_LINEAGE_HELD`, logged once per hold and reported in
`held_leg_list`; otherwise the leg is removed and added again with wipe, the
add left to the next pass when the mirror has not freed the slot. A hold is
forgotten once the leg's re-add or remove-and-add runs, its slot is healthy
or filling, or the group no longer names it. A refused add or replace, or
the wipe guard, is the record's refusal. In the test build a leg whose hold
is set is attached and left alone, pending.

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
pending, for the mirrors a created store spans, and one whose members are
not a prefix of the slice's mirrors is an error row. The store
(`SliceStoreName`) is never made over what may be one:

* a store the node lists on the concat under the slice's name is adopted,
  whatever the record says, and entered in the made file when neither the
  record nor the made file calls it created; one of that name on another
  bdev is an error row;
* else the concat is loaded (`bdev_lvol_load_lvstore`, timed by
  `common.StoreLoadTimeout` of the store's metadata pages), and a store of
  the slice's name that loads is adopted;
* a store of another name on the concat, loaded or listed, is a deleted
  pool's leftover on reused extents on a slice never created: it is
  unloaded without writing (abandon), then the store is created; on a
  created slice it is an error with `RES_REASON_STORE_LOAD_FAILED`;
* a load that answers EILSEQ, "no valid store", which a damaged super block
  also gives, is followed by a create only on a slice that neither the
  record (`Slice.store_created`) nor the made file calls created
  (`bdev_lvol_create_lvstore`: the pool's cluster, `ClearMethodNone`, the
  metadata region of member 0, `max_growable_size`), which writes zeros
  over the metadata region alone; the made file records it before anything
  is built on it or reported;
* on a created slice every refused load is an error with
  `RES_REASON_STORE_LOAD_FAILED`, never a create, and a load that did not
  answer is an error without the reason; on a slice not created, a refusal
  other than EILSEQ is an error.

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
A superset is always safe, so whatever cannot be read — no concat, no
store, a member off the region grid — is answered with every region, and a
token 0 that fails or is refused is logged and leaves that mirror's resync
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
  it is never made again; a clone's created lvol opened degraded waits,
  pending, for its source and a load of the store (CN45);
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
lvol with no parent that holds no cluster and the clone is neither latched
for deletion nor detached: it keeps its UUID, so its gates' base stays, and
serves the source's data at once. A volume's base, which its gates attach
to, is its lvol at one slice and its stripe over several (CN15); a snapshot
volume's base comes only once it is created (CN47).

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
  makes the store suspect unless the delete wrote nothing (CN48);
* not created, with no piece: taken.

A take waits, pending and with no call, until its origin is in the request
and created, the origin's lvol stands in every slice, is no esnap clone (a
clone still hydrating: the take waits for its detach) and its chain ends in
no external snapshot, every store has the free metadata pages a take needs
(`snapMdPagesNeeded`), no store is suspect (CN48), no failed try is within
`snapRetry`, and every gate of the origin on the node is active, has no base,
or is suspended with nothing that resumes it but this agent
(`snapTakeBlockers`). The take is a barrier: every gate of the origin on the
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
is missing (it may be the only copy). It runs after the sweep deleted a
volume's lvol.

### The gates and the serving

CN49. **The gates** (step 4 for their making, step 12 for their bases;
`architecture.md`, Primary cntlr). A namespace's gate (`GateName`, its UUID
the namespace's) is made (`dnv_gate_create`) with no base, holding an IO
that fails below it for the pool's `hold_ms` before it fails it with ANA
Inaccessible, a queue of `gateQueueLimit`, and on a primary the pool's lease
group and term; a listed gate of another UUID, size or block size is an
error row, never touched, and a primary's gate whose lease differs is set to
the term's (`dnv_gate_set_lease`). A lease the gate reads lost is an error
row: the gate fails IO, the build ends there, and the pass deposes the term
and tears the stack down (CN34, `deposeInBuild`). At
the gate step each ready gate is attached to its volume's base: attached
when it has none (`dnv_gate_attach`), resumed when suspended (onto the base
when its closed base is another) or held on that base (`dnv_gate_resume`),
unless it is in this agent's snapshot barrier (CN47); then its mode is set
by the level (`gateModeOf`: pass, or fail_writes at the read-only levels) or
fail_all when parked, and a mode a hold's deadline set is set again. A
gate active or held on another base, its namespace repointed at another td
(`architecture.md`, Subsystems, namespaces: UpdateNamespaceDev), is
repointed (`repointGate`): suspended with the action resume
(`gateRepointDeadlineMs`), which drains the IO in flight on the old base and
queues new IO, then resumed onto its volume's base, which replays the queue
there, so the host sees a pause; a refused suspend or resume is an error
row, and the next pass tries again (the gate's deadline reopens the old base
meanwhile). One in a transition waits. A volume with no base yet leaves its
gate pending. The unparked namespaces whose gate ends active on its base, on
a primary under the term's lease not lost, are the pass's attached ones.
`releaseGate` releases a gate's base: mode fail_all, which fails what it
queued with ANA Inaccessible, then a suspend whose action fails the queue at
its deadline (`releaseDeadlineMs` unless its caller gives one), so the gate
ends with no base; a gate suspended with the action resume is resumed in
fail_all first, since its deadline would reopen its base, and one whose
closed base is gone counts as released.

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
(CN16). A primary's transfer gate follows the term's lease; at the gate step
it is attached read-only to the origin's volume base, in fail_writes set
before the attach, resumed when suspended or held but in this agent's
barrier; one on another base is an error row, never touched; a level that
keeps no base releases its base. Its group is inaccessible on a standby
(kept as a release in HOLD left it) and on a primary whose term is not
served or whose level keeps no optimized listener, and the ANA step
optimizes it (CN51).

CN18. **Clone sources** (step 6b; `cloneSources`; `architecture.md`,
Clones). On a primary at a level that keeps stores, each clone not detached
gets, before any mirror starts and any store loads — so that a store loaded
mid-clone opens its clone lvols with their source — its source controller
(`CloneSrcCtrlrName`, `bdev_nvme_attach_controller` in multipath mode, the
options `cloneSrcCtrlrLossSec`, `cloneSrcReconnectSec` and
`cloneSrcFastIoFailSec`, under this cntlr's clone-source host NQN
`CloneSrcHostNqn`, never the term's), with one path per address the request
names (`clone_id_to_src_paths`). The source is the controller's namespace
the clone's `src_ns_idx` names (`CloneSrcBdevName`); while the source lists
no such namespace the source is not ready. A path the request no longer
names is detached once a named one is attached (`dropCloneSrcPaths`), never
the last. Over several slices each slice gets a member view
(`CloneViewName`, `dnv_stripe_view_create`, UUID `ViewUuid`), member
`slice_idx` of a stripe over the source with the pool's slice count and
unit, read-only, which the slice's clone lvol keeps as its external
snapshot; a controller or a view of the name over another source or geometry
is an error row, never touched. Each clone's typed state (CN60) is kept by
the clones' steps; after a restart a clone whose every slice's lvol lists no
external snapshot is held detached, unless one of them holds no cluster and
the clone is not latched for deletion: that is a volume made before its
clone, not yet given its parent (CN14). While the source is not ready the
clone's source row reads `RES_STATUS_MISSING` with
`RES_REASON_SOURCE_FAULT`. A first attach can be refused because the
source pool's primary has not yet admitted the clone-source host the clone's
create gave the transfer; a controller that exists reconnects by itself,
but one never made is made by a converge alone, so while the request names
a path and the node lists no source controller, or no source bdev, the
verdict names the clone (CN30) and the worker sends the converge again.

CN52. **Hydration, the final check and the detach** (step 12b; `clones`;
`architecture.md`, Clones, Clone metadata durability). At a level that keeps
the hydrators, each clone whose volume has a base has a hydrator
(`cloneHydrator`), a background task of the cntlr that takes no lock: the
converge gives it its jobs — per slice, the has-data clusters its lvol must
map, from the clone's chunks (CN22) through the source's and this pool's
geometries: every cluster but those whose every source cluster has its bit
set, so a cluster no chunk covers counts as has-data, the safe way — its
source paths and its pace (`HydrateConf`). It reads each lvol's allocated
clusters before every call and copies what is not mapped, a batch per call
(`bdev_lvol_hydrate`, bounded by `hydrateCallTimeout`), a pause apart,
backing off `hydrateBackoff` after a call that failed or had no answer
(CN53). The clone's source row reads OK with the copy's progress while its
calls go through, and `RES_STATUS_MISSING` with `RES_REASON_SOURCE_FAULT`
while it backs off. Once it finds nothing left, the converge stops it and
runs the final check: every slice's lvol read whole, every has-data cluster
mapped, no lvol degraded (`cloneFinalCheck`; the detach trusts its caller,
and an early one loses data silently). Then, under a suspend of every gate
that reads the clone's lvols (`cloneGatesReading`; `cloneDetachDeadlineMs`,
action resume), each slice's lvol is detached from its source
(`bdev_lvol_detach_parent_bdev`), a slice detached already skipped, and the
gates resumed; a gate whose suspend reached its deadline stops the detach
before the next slice. A detach that does not end is pending and fails the
verdict; a hydrated clone not detached yet fails a read's verdict too
(`cloneVerdict`), so that the worker sends the converge that detaches it.
Once detached, the clone's views, then its source controller, go. A level
that keeps no hydrator stops them, each after its call in flight; a clone
the request no longer names loses its hydrator, its typed state and its
chunk files.

CN53. **A silent source** (`resetSourceConns`). SPDK's initiator acts on no
missed keep-alive and a clone source sends no command timeout, so a hydrate
call with no answer within `hydrateCallTimeout` is the probe of the
source's paths: when the lvol mapped clusters of the call's range meanwhile,
the source is slow and the hydrator only backs off; otherwise the agent
resets this node's connections to every path of the source — each
established TCP socket of its `dnv_tgt` (by the pid `dnv_tgt_get_info`
answers) to the path's address and port, aborted one at a time with `ss`
(`ss -K`, through the `OsClient`) — so that the IO in flight fails and the
controller reconnects, then backs off. A socket still established after the
abort is an error of the reset, which is logged with the hydrator's timeline
event. The reset is node-local: the agent runs as root beside its
`dnv_tgt`.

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
removes what its level does not keep (CN21).

CN55. **The release in HOLD** (`releaseHold`; `architecture.md`, Failover,
Planned handover). A request that makes the cntlr a standby with release
HOLD arrives at the new, higher term, so the term step runs the HOLD
sequence on the stack of the term the term file names, before it writes the
new term. With nothing to release — no stack object and no gate with a base
— the new term is written at once. A stack whose mirrors do not serve the
term file's term (another term, frozen, the lease not held), or with no term
file, gets the deposed teardown instead (CN57): nothing of it can stop in
order. Otherwise, in order (`holdTeardown`): the hydrators stopped; every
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
controllers detached, responders stopped. A gate that does not hold stops
the sequence, since a clean unload under a gate that still passes IO would
fail the host's IO; so does a stripe that stays. Until the sequence is done
nothing is built, the condition reads pending, the verdict asks for the
next pass, and `released` stays unreported; once it is done the new term is
written, which the reading reports as `released` at the new term (CN60).
The sweep keeps the stack's kinds while the release has not ended (CN21).

CN56. **The flip, and the end of a release.** Under FLIP, the listener goes
inaccessible for every ready namespace first, then every gate of the pool
with a base or IO is released (`releaseGate`): its mode fail_all fails what
it queued with the path status at once, so the hosts retry on the new
primary's path, which serves already; no moment has every path
inaccessible. A gate whose HOLD suspend closed its base ends with no base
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
(CN54); a primary at a higher term builds its stack.

CN34. **The fence watch** (`fenceRound`, `fenceWatch`; `architecture.md`,
Failover, The fence watch). Every `CnFenceCheckInterval` the agent screens
each cntlr whose held request makes it the primary, under the node read lock
and on one probe of the node: a pool none of whose mirrors runs at the held
request's term frozen or with its lease not held (`leaseLostAt`) is passed
over. A cntlr the screen names is judged again on a pass of its own, its
probe read under its object lock, which the watch takes only when it is free
(a converge that holds it reads the mirrors itself), since a converge may
have rebuilt its stack under a higher term with the same names. When a
mirror at the request's term is frozen or does not hold its lease, the lease
of that term is lost on this node for good: the watch marks the term deposed
on the node and runs the deposed teardown (CN57), whatever the worker says,
and the pass's rows and verdict become the cntlr's observation, with the
condition `RES_REASON_LEASE_LOST`. A controller node cut off from the worker
gets no call, so this loop is the only actor there. A converge marks the
term deposed too, from what the node shows, since `dnv_tgt` keeps a lost
lease's flag for the life of its process: the term step, when a mirror at
the request's term is frozen or does not hold its lease, or a gate follows
the lease of that term and reads it lost (`termLeaseLost`, CN35); and a
primary's build, when a gate's lease at the term reads lost or a mirror's
create or start, forced or not, is refused for the lost lease (EPERM with
the mirror module's text that names the lease, `leaseLostRefusal`; a leg
another claim holds is refused with EPERM too, and that is the mirror's
error row only): the build ends there, and the pass marks the term, runs the
deposed teardown over what the pool holds on the node, the legs the build
attached included, and takes the standby shape, its rows those of a pass at
a deposed term (`deposeInBuild`). The gates keep following the lost lease in
the standby shape, so the mark is the process's memory only: a restarted
agent's converge at the term reads the deposition again, from the gates
before it builds anything, or, in a pool with no gate, at its first mirror's
start, and no request at the term retries, round after round, a start that
cannot succeed. A primary request at a deposed term keeps the standby shape
and builds nothing; every read and converge reports each group's mirror row
`RES_STATUS_ERROR` with `RES_REASON_LEASE_LOST` and the condition with it
(`deposedRows`), which the worker counts against the primary, and a stack
still on the node fails the verdict, so the converge tears it down, while no
call the lost lease refuses does, since no request at the term can make it
succeed; a request at a higher term ends it.

### Levels

CN19. **Levels** (`layersOf`; `architecture.md`, SpLevel). The levels are a
ladder of the cntlr's layers, which the build makes and the sweep keeps:
`SP_LEVEL_READWRITE` and `SP_LEVEL_READONLY` every layer and the hydrators,
`SP_LEVEL_NO_CLONE` every layer but the hydrators, `SP_LEVEL_NO_STORE` the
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
pass any of whose listings did not answer removes nothing and names those
listings. The order is the stack's, top down, each object only once nothing
above it holds it (`sweepRemove`): gates (released, their namespaces
removed once idle, deleted), stripes no gate holds, volume lvols no stripe
holds and whose store is not suspect, stores, member views, concats no
store is loaded on, mirrors no concat holds, controllers no mirror holds (a
clone source's while a view or an esnap clone of its pool stands), and
subsystems whose gates are idle; a volume lvol deleted runs the hidden
snapshots' collection (CN48). What stays is a leftover of the verdict
(`ReplyCodeLeftover`), so the worker sends the syncup again. A read only
judges; a release in HOLD not yet ended keeps the stack's kinds for its own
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
  `SyncupCntlrRequest`, saved at intake (CN7, CN40) and removed with their
  object;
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
  (Known limits);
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
with `parked_drained` while the request parks it, the park drained its gate
at the held request's revision and the gate is in mode fail_all (CN41); and
for a primary that is not lost:

* per group, the mirror's reading (`MirrorInfo`, `mirrorInfoOf`), each slot's
  leg found by its namespace bdev or by `Leg.uuid`; the scrub's
  `done_epoch` is the request epoch the agent saw end while the request asks
  for it, and the regions whose legs differ are listed for the group whose
  scrub the request asks for alone; a mirror that does not hold its lease
  reads its row `RES_STATUS_ERROR` with `RES_REASON_LEASE_LOST`;
* per slice, the store's fields (`StoreInfo`), its OK row carrying
  `RES_REASON_NO_SPACE` with no free cluster and `RES_REASON_MD_PAGES_LOW`
  at the warning mark;
* per clone, its copy's (`CloneInfo`) as the clones' steps keep it;
* per repair and migration whose group's mirror runs, the verdict
  (`RepairInfo`): started while the new leg holds a slot, whole once it is
  healthy and the bad leg holds none, and the refusal the leg step keeps
  (CN43);
* `held_leg_list`, the legs the lineage rule holds (CN43);
* `term_served`, the request's term once the term file names it served
  under the instance and the listener is optimized for every namespace whose
  gate has its base and that is not parked.

For every cntlr that is not lost, `released` is the request's term for a
request in HOLD whose term the term file holds, which the release writes
only once it has ended (CN55); and a standby, which serves no stack, reads
`stack_left` when a mirror, a concat, a store or a stripe of its pool, or a
gate of its with a base, is on the node, or a listing of the pool's objects
did not answer, so that the worker never elects it over a stack it cannot
see (`dnv-worker.md` AR5). A deposed primary, which keeps the standby shape,
reads its stack too, after the rows of the loss (CN34). A lost primary
carries no typed field, `stack_left` included (CN39).

CN30. **What a read judges** (`dnagent.md` SH28, SH29, SH31). A background
read of a cntlr is a pass marked reading: its probe, the reading of CN28 and
the sweep judging only; a CN's read is its rows and the node sweep judging
only (CN5). A read of an object the node lacks reports the row the cntlr's
last converge wrote when it said more than missing, and missing otherwise,
and an object whose listing did not answer the last converge's row or an
error naming the listing. A listed lvol of a volume that neither the request
nor the made file calls created is the converge's to adopt or refuse (CN14):
a read reports the last converge's row when it is not OK or missing, and
pending otherwise, never OK, so that the worker marks no refused volume
created from a read. The verdict of a converge or a read names: the listings
that did not answer; the sweep's leftovers; a namespace's ANA group that
differs from what the pass keeps (CN51); a lease wait that is due (CN50); a
stack left under a deposed term (CN34); a hydrated clone not detached
(CN52); a clone not detached whose source controller or source bdev the
node does not list while the request names a path to its source (CN18:
the source is attached in a converge alone, as after an attach the
source's subsystem refused before the source pool's primary admitted the
clone's host); in a read, each decision of the leg step that would call `dnv_tgt`
(CN43: a re-add, an add, a replace, a remove, a fail) in a running mirror,
whose slots the mirror changes on its own between converges; in a converge,
an old stack or a release not done (CN35, CN55), a freeze that failed
(CN57), a gate the HOLD could not hold and a serving step that could not
read or save; and every step whose call to `dnv_tgt` failed or did not
answer, by the object and the words of the row it wrote (`rowRef.Failed`,
`nameFailedSteps`): a leg's attach, a mirror's start or create, a concat's
create or append, a store's load, create, grow or unload, a volume's lvol or
stripe, a gate's create, lease, mode, attach or resume, the host side's and
a transfer's subsystem, namespace, listener, hosts and ANA group, a park's
mode or drain, a member view, a torn snapshot's delete, and a save of the
made file. A read names such a row again for an object it finds absent, as
it reports the last converge's row (`cntlrState.lastFailed`). A row of a
state no re-sent request cures is named by nothing: an object of another
identity left alone, a controller of another subsystem, a created slice's
store whose load is refused (`RES_REASON_STORE_LOAD_FAILED`), a volume lost
(`RES_REASON_VOLUME_LOST`) or refused (`RES_REASON_VOLUME_NOT_ADOPTED`), a
lease lost, a forced start refused. Its code is `ReplyCodeLeftover` when the
verdict is not clean.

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
`passWidth` at once), so that a bdev that is not there reads as an error in
its entry, never as zero counters; a request the conf gate refuses reads
nothing.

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
is checked before the node, and one past the part is InvalidArgument, the
count compared with what is left. The read takes the node read lock and the
cntlr's object lock, and is refused while anything of the pool on the node
may still write the volume (`volumeQuiet`): a namespace of the request over
the volume that is not parked and drained under the held request, a clone
that still copies into the volume, or a gate of the pool whose base, open or
closed by a suspend, is the volume's lvol or stripe, opened for writes, that
is no parked and drained namespace's gate; a listing that did not answer
refuses it too. It reads every page of the lvol's allocated clusters
(`bdev_lvol_get_allocated_clusters`), a page refused EBUSY asked again
`thinBmBusyTries` times, and refuses an lvol whose chain ends in an external
snapshot, whose unlisted clusters may hold data there. The reply carries no
code, so a refusal is a gRPC status: NotFound for a cntlr, volume or slice
the agent does not hold, FailedPrecondition for a cntlr that is not the
primary, a held request the conf gate refuses, and a read the volume's state
refuses, Unavailable for a `dnv_tgt` that does not answer, is refused or
stays busy, Internal for another refusal of `dnv_tgt`. The sense of the
reply's bits is `architecture.md`'s (Has-data bitmap math): the read sets
every bit of the window and clears the bit of each cluster the allocated
clusters list, so that a bit is set only where the lvol holds no data.

CN31. **`InspectGrp`** (`inspectGrp`; `architecture.md`, Repairs,
`InspectGroup`). On the primary, for one group: its mirror on the node and,
for each member — the group's legs, then the new legs of its repair and of
each migration of one of its legs, each with its role and the leg it takes
the place of — whether it is attached and its decoded superblock
(`dnv_mirror_read_superblock`, which opens the bdev read-only, a running
mirror's leg too; the valid slot with the larger key). A member that is not
read says why in `read_error`, as does a read that failed or found a newer
version. The call holds the node read lock and the cntlr's object lock only
while it reads the request, the node's mirror and which legs are attached;
the superblock reads and the dry run run after the locks, in a goroutine the
call waits for until its own ctx ends, since a read of a leg whose disk node
stalls may last until its controller is given up; a read that outlives the
call ends on its own. With a leg, the dry run of a forced start from it and
the further legs (`dryRun`) judges from the reads, with no call to the
mirror: its refusal, which no override passes, is the first of a mirror of
the group that runs (starting, running or stopping), a given leg that is no
member, and a given leg's superblock not read, absent or another array's;
its refusal list holds `COPY_TARGET` for a given leg that is a repair's or
migration's new leg, and `OLDER_LEG` for each member left out that holds a
superblock of the array newer than every given leg's, or whose superblock is
not read and that a given leg's superblock of the array, the node's mirror
or the cntlr's last report shows healthy while a given leg is out (with no
given leg's superblock of the array, every left-out member holding one is
newer), or that the cntlr's earlier converges and fence watch passes showed
healthy while a given leg was out, filling or failing (`behind`, kept in
memory by `noteInfo`: a leg seen healthy again leaves it), unless a given
leg's superblock of the array was written after that was last seen; each
refusal is marked overridden when the request's overrides name its kind. It writes nothing and starts nothing; its refusals are gRPC
statuses as `GetThinDeviceBm`'s are (CN26).

CN32. **`GetCnStore`** (`getCnStore`; `architecture.md`, Controller nodes,
CheckControllerNodeRestore). It answers the desired state the agent holds:
for each CN of the request's cluster it holds, the one `cn_id` names or every
one for a zero `cn_id`, the held `SyncupCnRequest`'s revision and pointer
list, and a summary of each held cntlr request the list names
(`cnStoredCntlr`): its pointer, revision and role, its thin devices, its
NQNs, the `ns_id` of every namespace and of every effectively parked one,
and the largest side id and the count of sides of its groups' legs and of
its repairs' and migrations' new legs. It reads the held requests under the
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
test plan). What they cannot show runs on the lane:

**The lane smoke.** `integtest/cn_smoke.sh`, run by hand against the lane
through `integtest/lanelib.sh` (`dataplane.md` DP26), drives one DN-role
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
primary skipping its lease wait on clean starts (CN55, CN56, CN50); a
takeover after the new primary's `dnv_tgt` is killed, the old one serving
only after the whole lease plus margin, and the killed node's agent
reporting the restart and taking its standby request when its process comes
back (CN39, CN54); an agent killed and started again while IO runs, which
sends no mutating call and reports the term served (CN2); and a teardown by
syncups with no cntlr and no side that leaves no dnv object, no file of the
pool, no SPDK process and no hugepage. The pauses it measures — the
handover's, the takeover's and the agent restart's — are logged and never
judged.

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

* **A deposed primary serves nothing until a higher term.** A primary whose
  lease is lost on its node keeps the standby shape at that term and
  reports its mirrors lost (CN34), so its pool fails over by the worker's
  election, or, with no other candidate, the worker promotes the same cntlr
  again under a new term (`dnv-worker.md` AR5); until then the pool has no
  serving primary.
* **An agent restart forgets what the agent keeps in memory.** The legs
  given to a start (the serving falls back to the healthy slots of the
  mirrors running at the term), the receipts of the confirmations (a
  restarted agent that has not served its term waits a whole lease plus the
  margin from its restart), the snapshot barriers (the next pass resumes the
  gates, and the torn rule cleans up), the snapshot retries and the suspect
  stores (a suspect store is trusted again), the hydrators (started again,
  from what the lvols hold), and the scrubs seen to end (a scrub runs
  again). Each costs time, not data. The deposed mark (CN34) is read again
  from the node. The legs seen lagging behind others (CN31's `behind`) go
  too: after a restart a forced start's dry run judges a left-out leg it
  cannot read from the superblocks, the node's mirror and the passes since
  the restart alone, so it can miss an `OLDER_LEG` that only an earlier
  pass showed.
* **A forced start can leave out a leg it cannot read, with newer data,
  with no override** (CN31). The dry run, which is `ForceStartGroup`'s
  loss guard, lists `OLDER_LEG` for a left-out leg whose superblock it
  cannot read only when a given leg's superblock, the node's mirror, the
  cntlr's last report of it or the legs seen lagging (`behind`) show that
  leg healthy while a given leg is out. A given leg that went out before
  any superblock of its own said so still calls every leg healthy and
  shows nothing, so with the leg of the newest data on a disk node that
  cannot be reached, a forced start from a stale leg passes with no
  override, and the writes only the unread leg held are lost with no
  error. A new primary after a failover holds no reading of the group's
  mirror and no `behind`, and a restarted agent has forgotten both (the
  item above), so either makes the case likelier.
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
* **Only a hydrate call probes a clone's source** (CN53). While no hydrate
  call runs — at a level that keeps no hydrator, while the clone's volume
  has no base, or once nothing is left to copy and the detach waits — a
  source whose path goes silent is not noticed and its connections are not
  reset, and a host's read of a cluster the clone does not hold waits on
  that path with no bound below the gate. A node's `dnv_tgt` stopped while a
  hydrate call hangs on a silent source waits at its stop for that call to
  end.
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
  pass leaves its row pending and gives the guard's text as the repair's
  or the migration's refusal (CN60), and the worker waits as well, until a
  pass reads a superblock the guard lets through or a cancel or an abort
  makes the new leg a leaving leg.
* **The made file keeps an entry for every volume made under the pool**
  (CN59). No pass forgets a volume's lvols or snapshot take
  (`DropVolume` has no caller), so the pool's made file grows by an entry
  per volume lvol and per snapshot take for as long as the pool lives on
  the node, and every save of it writes it whole; the node sweep removes it
  with the pool's term files once nothing of the pool is left (CN21).
* **A cntlr whose stored request the conf gate refuses reports clean**
  (CN8). The disk node errs its store row for a stored request it cannot
  use (`dnagent.md` DN27); the cn agent reports such a cntlr with no row and
  builds nothing, so the worker reads its check rounds as OK and the fault
  shows only in the agent's log records of an invalid stored conf, until a
  syncup at a later revision of the pool replaces the file.
