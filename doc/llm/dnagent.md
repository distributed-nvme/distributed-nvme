# dnagent.md — `dnv-agent` and the dn role

This document owns the `dnv-agent` binary: the mechanism package `agent`
both roles share (bootstrap and lifecycle, the local store and its row, the
revision and conf gates, the lock hierarchy, `ResInfo` tracking, the bound
on the agent's own OS calls, the clone bitmap-chunk store, the check-stream
rules, the observations and the check of the node's `dnv_tgt`), the
`cmd/dnv-agent` command with its node check and gather (package
`nodecheck`) and its test build, and the dn role, package `dnagent`, which
serves `DiskNodeAgent`. `cnagent.md` owns the cn role and restates none of
the mechanism or the command. This document leans on `log.md`,
`osclient.md` and `grpc.md` for the rules it builds on (one record per
operation at its log level, `OsClient`-only OS access, trace-id propagation
and the four shared interceptors), on `dataplane.md` for the contract with
the node's `dnv_tgt` (the process model, the checks an agent makes at
connect, the names of the objects it makes there and their attribution), on
`schema.proto` for the services and their messages, and on
`architecture.md` for the common agent rules, live-state reporting, the
check streams, teardown by sweep, the agent local-store paths and the bitmap
push protocol.

## Scope and placement

| package | path | role |
|---|---|---|
| `agent` | `agent/` | shared dn/cn **mechanism**: bootstrap, local store, revision and conf gates, locks, `ResInfo` tracking, the bounded OS calls, the clone bitmap-chunk store, check-stream rules, observations, the check of the node's `dnv_tgt` (SH36) |
| `dnagent` | `agent/dnagent/` | the dn role: the `DiskNodeAgent` service (DN20 to DN51) |
| `nodecheck` | `agent/nodecheck/` | the node check and the gather (CM5, CM6): one-shot reads of the node, never a server |
| `main` | `cmd/dnv-agent/` | the cobra command tree (CM1), viper flags |

What each package may import is `layout.md`'s (Dependency rules); agents
never talk to etcd. The gRPC server
carries the **server** interceptors and the message limit of `grpc.md`,
Wiring, and no client interceptors: an agent's outbound calls go to its
node's `dnv_tgt` through the JSON-RPC client of `agent/tgt` (`dataplane.md`,
The client), never over gRPC. The split rule for new code: anything both
roles need verbatim is mechanism and belongs in `agent`; anything that
knows *which* object to build in `dnv_tgt`, and when, is policy and belongs
in `dnagent` or `cnagent`.

## Shared mechanism — package `agent`

### Files

`agent.go` holds the bootstrap (`Serve`, Bootstrap and lifecycle) and the
ctx of a check round (`CheckRoundCtx`, SH24); `startup.go` the startup
state — whether the startup pass still runs, the start time every reply's
stamp carries and whether the node's `dnv_tgt` of the agent's role
restarted — with the records of the instance read and the starting refusal
(SH33); `dataplane.go` the check of the node's `dnv_tgt` of the agent's
role and the typed reading of it a reply carries (SH36), with
`testbuild.go` and `testbuild_dnvtest.go`, which say by the binary's tag
whether the agent runs on the test build of `dnv_tgt` too
(`TakesTestBuild`); `iostat.go` the read of a bdev's IO counters both roles'
inspects share (`ReadBdevIoStat`); `store.go` the
local store and its row (SH4 to SH7, SH35);
`revision.go` the revision gate and the reply builders (SH8, SH9); `conf.go`
the stored-conf validators, whose rejection is SH9's; `locks.go` the lock
hierarchy (SH10 to SH13); `resinfo.go` the `ResInfo` tracker (SH14);
`oswrap.go` the command and listing plumbing a package that touches the node
shares (`Cmd`, `CmdCtx`, `CmdError`; SH15), with `disk.go`, the reads of
a block device's byte size and logical block size (`Cmd.DiskSizes`) and of
its volatile write cache (`Cmd.WriteCache`);
`bitmap.go` the
clone bitmap-chunk store (SH21, SH22); `observation.go` the observation, the
slot that holds an object's latest one and its running background read, and
the converge marks (SH28 to SH30); `sweep.go` the part of teardown by sweep
both roles share — the leftover kinds, the verdict one pass accumulates, its
log record and the `AgentReply` it becomes (`architecture.md`, Teardown by
sweep; SH31); `text.go` the cuts of texts (`CutAgentText`, the row text cap
of `architecture.md`, Live-state reporting, which keeps a text's head and
end, and `CutText`, which keeps the end alone, for a counter read's error,
`CutIoStatError`); `version.go` the kernel release read the start record and
the gather share and the start record itself (`KernelRelease`,
`LogStartVersions`; CM4, CM6); `hostname.go` the host name both size calls
report (SH34); and `sleep.go` the real sleep behind the role servers' sleep
seams (`SleepCtx`).

`conf.go` is a **deliberate second copy** of rules the agents may not
import. `layout.md`, Dependency rules, forbids the agent packages from
importing `model`, which links the etcd client, and `gateway`, so
`agent.ValidateBdevConf` and `agent.ValidateExtentSize` restate the presence
checks of `model.ValidateBdevConf` and `model.ValidateClusterConf` with
**byte-identical error strings** — the same "invalid stored conf" prefix and
the same proto field names — and `agent.ValidateCntlrNqns` restates the
gateway's NQN rule (`validateNqn`, `gateway/validate.go`);
`agent.InvalidConfReply` turns a refusal into the SH9 rejection. Identical
by construction is the point: one grep finds every refusal across the
control plane and both agents, and the two sides pin the same strings so
that a change made to one copy and not the other goes red. The two copies
of `model`'s rules check **presence only** — the range checks of
`architecture.md`, Common validation, belong to the gateway, which sees the
request that set the value — and `low_water_mark_pct` is checked for zero
alone, because a mark that cannot be reached is the legal "never grow this
pool automatically" setting, and `fill_rate_mib_s` not at all, its zero
meaning no cap. `agent.ValidateCntlrNqns` and `agent.ValidateSideFence` hold
each NQN a request hands to `dnv_tgt` to the rule a name of a subsystem, an
admitted host or a controller needs. Which request each validator gates is
`architecture.md`, Common agent rules, Conf gate.

The file list above is a guide to the package; package boundaries are
binding (`layout.md`, Directory tree), file names are not.

### Names and constants in `common`

The names of the objects an agent makes in `dnv_tgt`, and of the NQNs it
serves and connects by, are `dataplane.md` DP21, and which of them belong to
which agent DP22; the agents' local-store file names are `architecture.md`,
Agent local-store paths. Their formatters live in `common/name_fmt.go` and
their strict parsers in `common/name_parse.go` (`ParseObjName`,
`ParseBdevName`, `ParseLvsName`, `ParseLvolName`, `ParseLvolAlias`,
`ParseProbeCtrlrName`, `ParseNqn`), since an agent's sweep has to look at a
name `dnv_tgt` hands back and say whether it is its own, of which kind and
of which pool.

The constants this document relies on, whose values and comments
`common/constants.go` holds:

* The `AgentReply.code` values. Zero is OK. `ReplyCodeStaleRevision`,
  `ReplyCodeUnknownObject`, `ReplyCodeInvalidConf`, `ReplyCodeSaveFailed`
  and `ReplyCodeStaleTerm` are rejections: the request was not applied, so
  the worker reads no verdict from the reply's rows; so is
  `ReplyCodeStarting`, the answer of an agent whose startup pass still runs,
  or that does not accept its node's `dnv_tgt` (SH33), which applies nothing
  and reads nothing. `ReplyCodeInvalidConf` refuses a request whose conf
  carries a value the control plane cannot have written — a proto3 zero
  where `architecture.md`, Common validation, requires a concrete geometry
  or timer, an NQN that breaks the gateway's rule, or a fence of another
  shape than the worker sends (`conf.go`) — which only a store written by
  hand, or by a build of other rules, can carry; the object is known and the
  revision is current, it is the conf that is unusable, which is why it is
  neither of the first two. `ReplyCodeSaveFailed` refuses a request the
  gates admitted whose save to the local store failed (SH5): the request is
  current and its conf usable, and the agent cannot keep it, which is why it
  is none of the other three. `ReplyCodeStaleTerm` refuses a `SyncupCntlr`
  whose term is below the term the cn agent holds for the cntlr
  (`architecture.md`, Common agent rules, Revision gate): an agent never
  serves an old term again. `ReplyCodeLeftover` reports an **accepted**
  request with residue: the desired state is stored and the converge built
  what it could, but the node still holds objects the desired state does
  not want, or an enumeration of what exists did not answer. It is the one
  thing that travels in `agent_reply` rather than in the `*Info` rows,
  because a leftover by definition has no row — nothing wanted names it. An
  agent also reports through it what SH31 names, so that the worker
  re-sends the `Syncup*` whose converge acts on it (`architecture.md`,
  Teardown by sweep). It is not a rejection: the worker evaluates the
  reply's rows exactly as for code zero and re-issues the `Syncup*` on every
  round whose reply carries the code from an observation that is not too
  old (`dnv-worker.md` HL7; RW12, no backoff) until the code changes.
  "Pending" is never stored as a flag: the code is recomputed by
  enumerating the node in every converge and every background read, and
  kept only as the code of the observation each of them stores (SH28). Any
  non-zero code in a `Check*` reply makes the worker issue a `Syncup*`
  (`dnv-worker.md` RW4), save in a reply whose observation is too old
  (`dnv-worker.md` HL7) and in a reply of `ReplyCodeStarting`, which the
  worker judges by the agent's start time (`dnv-worker.md` HL8), and in a
  `PushCloneBitmap` reply ends that push plan. Among the rejections the
  specific value sets the level of the worker's "syncup rejected" record
  (`dnv-worker.md` RW5), a round answered with `ReplyCodeUnknownObject` is
  not judged by its observation's age (`dnv-worker.md` HL7), and a
  `SyncupCntlr` refused with `ReplyCodeInvalidConf` or `ReplyCodeSaveFailed`
  at a revision newer than the one the agent holds makes the worker judge an
  enabled primary's later rounds unhealthy while they answer from the older
  one (`dnv-worker.md` HL9); otherwise it serves details and tests.
* `AgentStopGrace`, how long `Serve`'s graceful stop lets the RPCs in
  flight end before it stops the server at once and cancels the handlers
  still running, and `AgentHandshakeTimeout`, how long the server waits for
  a connection's handshake, which a stop also waits for (Bootstrap and
  lifecycle).
* `CmdSoftTimeout` and `CmdHardTimeout`, the bounds of every OS call of an
  agent (SH15).
* `DnStoreTestInterval` and `DnStoreTestSize`, the store test (SH35): how
  often each role tests its local store's disk with a write while no
  refusal holds, and how big that write is.

### Bootstrap and lifecycle

SH1. The lifecycle is **serve, then reconcile** (`architecture.md`, Common
agent rules): the gRPC listener opens before the startup reconcile, which
runs while the agent answers that it is starting (SH33), and the agent
serves every request as the rules below say once the reconcile has
finished. A fresh node has an empty local store — an empty directory, which
must already exist: the agent creates none, and a missing one is SH3's fatal
case.

SH2. The startup reconcile runs under a ctx carrying a freshly minted trace
id (`common.NewTraceId`), so every startup record is correlatable.

SH3. Reconcile returns an error only for **fatal** conditions (the
local-store prefix unreadable); per-resource failures are captured as
`RES_STATUS_ERROR` (`ResInfo` tracking) and never abort startup. A fatal
reconcile stops the gRPC server SH33 opened and ends the process.

SH33. **The agent answers while it starts.** (Its number is out of order
because rule ids never shift.) `Serve` first prepares the role server — it
hands it the `rootCtx` its background work derives from (SH27), and the role
marks itself **starting** from that moment, its **start time**
(`Startup.Begin`) — then opens the gRPC listener and serves, and then runs
the startup reconcile (SH1); the agent is starting until that reconcile ends
(`Startup.End`). While it starts, every call answers in the starting shape
of `architecture.md`, Common agent rules, RPC shapes, the code
`ReplyCodeStarting` with no observation, a refusal built by `StartingReply`,
or gRPC's Unavailable where a reply carries no code, the dn's `GetDnSize`
among them (DN26), but the cn's `GetCnSize`, which answers its flag and the
host name at once: none of them takes a lock, touches the node's `dnv_tgt`
or starts a read (SH29). An agent that does not accept its node's `dnv_tgt`
answers the same way for as long as it does not (`dataplane.md` DP19), with
the same start time; the details of a starting refusal name what the agent
waits for, the process it does not accept and why, where it knows (SH36).
Every reply's stamp carries the start time (`ObsStamp.agent_start_time`), by
the node's clock, during the start and after it (`Startup.Stamped`).

The startup reconcile waits for a `dnv_tgt` of the agent's role that
it accepts (`dataplane.md` DP19), then reads that process's instance and
compares it with the one its role's store file (`StoreFileTgtDn`,
`StoreFileTgtCn`) holds (`SeeInstance`, `Store.ReadInstance`), before it
converges anything: when they differ, the data plane restarted under the
agent (`dataplane.md` DP20), and every reply's stamp says so
(`ObsStamp.data_plane_restarted`) for as long as the process runs; a
restart the agent sees while it runs marks the same
(`Startup.MarkRestarted`). A file that is absent or does not load, as at
the first start of an agent, says no restart; an empty instance is an error
and says none. It logs `agent data plane seen` with the answer, at Warn with
the error for an empty instance. `KeepInstance` saves the new instance at the
moment `dataplane.md` DP20 gives; a save that fails logs `agent data plane
instance save failed` at Warn, and the next start compares with the older
instance again. The startup listing names the role's file, so a temp file a
save left is removed (SH6). The worker applies no start hold to an agent
whose stamp says its data plane restarted (`dnv-worker.md` HL8). A round or
an info read reads whether the agent is starting before it reads the
object's observation, and the reconcile ends the start only after it has
stored its last observation, so one that finds the start ended answers from
every observation the reconcile made. Reason: the startup reconcile holds
the node write lock while it converges every object, at many pools for
minutes, and a worker's round to an agent whose gRPC listener is not yet
open is a missed round, a run of which fails a primary over (`dnv-worker.md`
AR5); an agent that answers that it starts lets the worker hold its verdict
for a bounded time (`dnv-worker.md` HL8), and the start time lets it bound
that hold by the node's clock across a worker restart. Every object answers
starting, not only the ones the reconcile has not converged yet: no read
runs while the reconcile holds the node write lock, so an object converged
early would answer from an observation that ages for the rest of the pass.
A listen that fails comes before the reconcile, so a second agent on a gRPC
address already in use ends before it touches the node.

SH27. **Background tasks and process exit.** (Its number is out of order
because rule ids never shift: code comments cite them.) A role server MAY
run goroutines outside any RPC: the background reads the check rounds start
(SH29), the waiters that finish a converge's poll after its call has
returned (`architecture.md`, Common agent rules, Waits inside a converge),
each role's store test loop (SH35) and the loops a role runs of its own,
such as the dn role's data-plane loop (DN24), which the join also stops
through a channel of its own, as a test may join a server whose `rootCtx`
stays open.
Every one of them derives its ctx from the server's **`rootCtx`** — the
process-lifetime ctx, which `Serve` derives from its own ctx, hands the
server before the gRPC listener opens (SH33) and cancels before returning,
and which the role's reconcile captures instead when nothing prepared the
server, as in a test — and, the background reads and the dn role's fence
waiter aside, mints a fresh trace id per attempt (`common.NewTraceId`),
taking the SH10 to SH12 locks, where it takes any, for the attempt only,
never across the whole task. A background read reads for the round that
started it: it carries that round's trace id, minting one only when that
round had none, so its records, a verdict that is not clean among them, name
the round that brought them; and it takes the SH11 or SH12 locks for that
one read. The dn role's fence waiter (DN42) runs every poll and confirm
attempt under the trace id of the `SyncupSide` that started it, so its
records, the fence's confirmation among them, join that call's; it takes the
locks per attempt as the others do.

A background task may run a **child process**, as the store test's removal
of its file does (SH35). Such a child must not outlive the agent, so the
server registers every background goroutine in a wait group before it
starts and exposes the join of them, which `Serve` takes as its
`waitBackground` parameter; a registration and the start of that wait take
one lock, so the join waits for every task that registered before it and
none registers once it has begun — a task that would start then is
refused, and the next process's reconcile starts its work again. The task
ctx derives from the signal ctx, so a signal cancels it as the graceful
stop starts, and `Serve` waits once the stop has ended, every RPC drained
or, past `AgentStopGrace`, cut and its handler returned (below).
Cancellation kills the in-flight child through the soft and hard timeouts
(SH15; `osclient.md`, RunCommand, sends SIGTERM then SIGKILL), so the wait
is bounded by `CmdHardTimeout` per in-flight command — unless the child
sits in an uninterruptible kernel wait, which no signal ends: the join then
lasts until the kernel returns (SH15). A second SIGINT or SIGTERM ends the
process at once and skips the join (CM4): a child can then outlive the
agent, and the next start's reconcile meets what it left as after a kill.

**Every background task is joined.** Each role's join takes every background
task it starts, the background reads included: a node's read runs the local
store's probe while the store refuses writes, and the probe's removal of its
file is a child (SH35). Joining them all keeps the rule free of a list of
which task owns a child; a task whose calls go to `dnv_tgt` alone costs the
join no more than its cancelled call. A background read is cancelled at its
object's teardown and not waited for there (SH30): the teardown runs under
the node write lock, so no read runs beside it, and a read waiting for that
lock finds the object gone once it gets it; the process's end still joins
it.

Before `Serve`, the role's start logs the start record, `agent node
versions` (CM4). `Serve` in `agent/agent.go` is the shared lifecycle: it
mints the startup trace id, derives the run ctx, hands it to the role
server's prepare step, which keeps it as `rootCtx` and marks the agent
starting (SH33), listens, builds the gRPC
server with the message limit, a handshake bound of `AgentHandshakeTimeout`
and the two server interceptors (`grpc.md`, Wiring), registers the role's
service, serves and logs `agent serving`, then runs the role's reconcile and
logs `agent started` with the time the reconcile took, and serves on until
its own ctx is cancelled (SIGTERM or SIGINT, CM4). Then it stops the gRPC
server gracefully, which lets the RPCs in flight end, for at most
`AgentStopGrace`, and past it stops the server at once, which ends every
stream still open and cancels the ctx of every handler still running;
`Serve` returns only once that stop has ended, which waits until every
handler has returned. A converge so cut has its calls ended through its
cancelled ctx and is left as a crash would leave it, and the next start's
reconcile converges the node again from the local store (SH1). Reason: a
worker's `Check*` stream never ends by itself, and a worker whose rounds the
agent answers in time drops it once those answers, which no read refreshes
after the signal has cancelled `rootCtx`, have aged past its bound
(`dnv-worker.md` HL7), so an unbounded drain would keep a stopping agent
answering stale rounds for seconds; bounded, the agent stops answering
within about a second of its signal. A connection whose handshake is still
pending holds grpc's stop, so the handshake bound keeps that wait to a few
seconds. `Serve` waits for the handlers the stop cut so that no converge
goes on, and no command of one outlives the process, once it has returned.
A reconcile that fails logs `agent reconcile failed`, stops the server at
once and returns its error (SH3). A gRPC server that ends without a signal,
as on a failed accept, is stopped as a signal stops it, gracefully for at
most `AgentStopGrace`, once the startup reconcile has ended. On both paths
`Serve` waits for the handlers still running before it returns. The
cancel-then-join pair is deferred, so **every** return path takes it. A
return after the reconcile, which has armed the background goroutines (and
forked their children), is the one that needs it: on a signal the cancel is
done already and the join remains, and a gRPC server that ends without a
signal returns with `rootCtx` still live, so it needs both; cancellation
alone does not reap a child — the watchdog that turns it into SIGTERM and
then SIGKILL lives in this process and dies with it, so the child would be
reparented to init. A failed listen returns before the reconcile, and a
failed reconcile at or before the listing of the local store (SH3), so
neither has armed anything. Cancel first, then join, in that order: the
background goroutines only unwind on cancellation, so joining first would
hang shutdown for ever. `CheckRoundCtx` is SH24's helper: the stream's ctx
re-keyed to the trace id a round's request carries, or the stream's own
when that id is empty.

### Local store — `store.go`

SH4. The store holds exactly what `architecture.md`, Common agent rules and
Agent local-store paths, prescribe: the last accepted `Syncup*Request` per
object, persisted at the point SH5 gives (or the refused one after it whose
save failed only at the directory sync, SH5); one file per received
`PushCloneBitmapRequest` chunk; the records each role keeps beside its
requests, on a dn each pool's fence and on a cn each cntlr's stack term and
what the node made of each pool; and the role's instance file (SH33). Every
one is written via `OsClient.WriteProto` (atomic replace) and read back via
`ReadProto` (`Store.Save`, `Store.Load`); a record's saves and removals
follow its role's rules, outside the gates. The probe file is written the
same way while the store refuses writes, and by each role's store test
while it does not (SH35), and never read. Both calls run on a ctx carrying
the SH15 soft timeout, as the store's listing and `rm` do (SH6, SH7): the
calls are in-process, so the bound ends only a wait for an `OsClient` slot.
A save takes its slot under the locks its RPC holds (SH10, SH11), and
without the bound a save that finds every slot held could wait until the
RPC's deadline. A save the bound cuts off fails like any other: its caller
logs it, a request whose save failed is refused with no converge (SH5), and
a clone chunk whose save failed is refused too (SH21); each RPC then returns
and releases its locks.

The store keeps two states over every save, of a request, a chunk or a
record, whatever its object. The first is whether its latest save failed,
until a save succeeds (`Store.SaveFailing`); SH30 says what a syncup does
while it holds. The second is whether the disk refused a save
(`Store.Refusal`): a save that fails with an error of the write itself,
such as no space left, a read-only file system or an IO error, sets it,
with that error, and so does a store test write that fails so (SH35); the
next save that succeeds clears both, and a probe that holds clears the
second alone (SH35 says when it does not); a save its ctx cut off — the
bound, the call's deadline or a cancel — leaves it as it is. The node's
store row reads the second (SH35). Reason: a cut-off save fails on a
healthy disk too, so it says nothing of the disk.

SH5. Every request, a **parent** request (`SyncupDn`/`SyncupCn`) or an
**object** request (`SyncupSide`/`SyncupCntlr`), is persisted as soon as it
has passed the gates, before it becomes the desired state and before its
converge. Reason: a converge can run long, and a save that waited for it
would be skipped by a request the worker cancels inside it, or by a crash
there, so the next startup reconcile would converge the request before it
and undo what the cut-off pass had begun. A parent's converge runs the
sweep that removes the resources of a pointer which has just left the list,
and the parent's pointer list is the authoritative record of which objects
still exist: the reconcile would rebuild an object from the **old** list.
An object's converge can carry a failover, a repair or a migration a step
on, and the reconcile would undo it. With the new request on disk first, a
crash mid-converge is nothing worse than a startup reconcile that completes
the pass. Per-resource `RES_STATUS_ERROR` outcomes do not block persistence
— the errors travel in the `*Info`, the worker's health loop reads them,
and the worker re-sends a request at the same revision only on a reply's
code, which the verdicts set for what a re-send would build or rewrite
(SH31); such a re-send re-applies idempotently. The gates' rejections —
stale revision or term, unknown pointer, invalid stored conf (SH9) — never
reach persistence.

A request whose save fails is refused, whatever made the save fail: a full
or read-only store disk, the SH4 bound or a cancelled call. The call logs
the failure and replies `ReplyCodeSaveFailed` (SH9), its `details` carrying
the save's error (`SaveFailedReply`), at the revision the agent holds for
the object, zero when it holds none. The save comes before the request
becomes the desired state, so the process that refuses a request never
makes it the desired state: the agent keeps the request it held, and an
object it did not hold stays unknown — the agent does not take that DN, CN,
side or cntlr into the set of objects it holds, and of a side or cntlr
keeps only the lock entry the call created (Concurrency — `locks.go`).
Nothing that follows the save runs: no converge, no pointer diff, no
sweep, and no observation is stored (SH28), so the object's next check
round answers the old revision, or unknown object for an object the agent
does not hold (SH25). A save whose rename held but whose directory sync
then failed (`osclient.md`, ReadFile / WriteFile / WriteFileDirect) is
refused the same way, though the file then holds the refused request: an
agent restart that finds it there reloads it as it does every stored
request, and the worker wants it anyway. The worker re-sends a refused
request at a revision the agent does not hold, or for an object it does not
hold, on every round, with no backoff, until a save holds, and one at the
held revision while the object's rounds answer a non-zero code
(`dnv-worker.md` RW4, RW5, RW12); what that costs while the store disk
refuses writes is under Known limits. Reason: the local files then never
hold a request older than the last one the agent accepted, so a restart
never undoes anything. Were a request converged over a failed save, the
request before it would stay on disk, and the next startup reconcile would
converge that older request and undo what the newer one did.

SH6. Enumeration on startup: one listing of the prefix through
`OsClient.ReadDir`, in the agent's own process, on a ctx carrying the SH15
soft timeout (`Store.List`); a prefix that is missing, is not a directory
or whose listing fails in any other way is SH3's fatal case. It filters
every name the listing returns, a folder's as a file's, by the role's kind
prefixes — `StoreKindDn`, `StoreKindSide`, `StoreKindFence` and
`StoreKindDnProbe` for the dn; `StoreKindCn`, `StoreKindCntlr`,
`StoreKindCloneBm`, `StoreKindTerm`, `StoreKindMade` and `StoreKindCnProbe`
for the cn — and the role's instance file (`StoreFileTgtDn`,
`StoreFileTgtCn`, SH33), which the listing names so that a temp file a save
of it left is removed with the others. No kind is a prefix of another, nor
of a fixed file name, so a listing by kind never takes one kind's file for
another's. The probe file is never loaded: the startup pass deletes it
before it converges anything, the dn's before it loads a file and the cn's
once its files are loaded, since nothing reads it and it holds room the
store may need; a failed delete is logged (`MsgProbeRemoveFailed`), and the
next startup tries again. File names are used only for discovery; the ids
come from the decoded protos. The committed file is the only truth
(`architecture.md`, Common agent rules): a name of one of those kinds that
carries `AtomicWriteTmpInfix` is no store file but the temp file of a
`WriteProto` that did not succeed — one whose process died before its
rename, for instance; `osclient.md`, ReadFile / WriteFile /
WriteFileDirect, lists every way one is left behind. The enumeration never
returns one, so nothing reads it: nothing tells a whole one from a
half-written one, which can decode with its tail missing, and what it holds
was never committed (a request whose save fails is refused, SH5, and a chunk
whose save fails is not applied, SH21), so the restarted agent reports only
what was committed, and the worker sends again whatever that lacks. It
sorts right after the file it was meant to replace, so a reload that
decoded it would let it win — and, left on disk, win again at every later
restart, long after later saves had overtaken it. So the enumeration also
deletes every such file of the role's kinds, before anything is loaded, in
one `rm -f` under the same bound as the listing. A delete that fails is
logged and never fails the reconcile; the next startup's enumeration finds
the file again. The other role's kinds are left alone: a dn and a cn agent
may share one prefix (CM2), and the other agent's temp file may be a write
in flight. A temp file of the role's own kinds never is: the enumeration
runs before the agent saves anything, and two agents of one role must not
share a prefix (CM2). Every other listing of the store (`Store.Paths`)
lists one kind, returns no temp file and deletes nothing, so it is safe
beside any save.

Each file the startup pass loads is loaded through `Store.LoadAtStart`: a
read that fails is made again, `StartReadTries` reads in all,
`StartReadWait` apart, before the file counts as one that does not load. A
read whose next would answer the same is not made again: bytes that were
read and do not decode (`ReadProto`'s `ErrProtoDecode`, `osclient.md`,
ReadProto / WriteProto), a file that is gone or a folder under a store
file's name, and a read the agent's end cut off. Once one file of the start
has used all its reads, every later file of that start is read once.
Reason: a file that does not load leaves its object with no revision to
gate a request by (SH8), so an older request of it, which a pool's old
owner can still send, would pass, and one failed read of the store disk
should not cost that; but a store disk that fails a file's every read fails
the others too, and a start that waited on each of them could outlast the
worker's start hold (`dnv-worker.md` HL8). The instance file, which the
enumeration lists too, is SH33's and is read once in the reconcile, once
the agent accepts its `dnv_tgt`: a read that fails reports no
restart, which costs a failover held for the start hold, not data, while
more reads would delay every first start, whose instance file is absent.

SH7. When an object's pointer leaves its parent's list, the parent's
converge ends the object in that same pass, and no file is kept as a list
of removals owed. The cn role drops the object's state **at that moment**,
before anything of it is removed from the node: its request file and its
chunk files are deleted with one `rm -f` under the same bound as
SH6's listing (`Store.Remove`), its memory entry and object lock go, and its
goroutines are stopped; its resources are found afterwards **by name**, by
the sweep that runs later in the same pass (`architecture.md`, Teardown by
sweep), and its record files stay until nothing of its pool is left on the
node (`cnagent.md` CN7). The dn role removes the side's two objects first,
the leg subsystem
and the lvol its held request names exactly, and drops the side's file, its
memory entry and its lock entry only once both are gone; a removal that
fails keeps all of them, and the node's reply names the side until a pass
removes it (DN32). Either way a removal that failed is never forgotten: the
cn's sweep lists the objects again, and the dn's held side is the side's
request itself, which the next pass, a restart's included, acts on again.
The exception is a file no memory entry names — one the startup reload
skipped, or the one a `SyncupSide` or `SyncupCntlr` for an object the agent
does not hold left behind when it was refused for a save whose rename held
and whose directory sync failed (SH5): it is not deleted when its object's
pointer leaves the list. A later restart that decodes the file finds the
pointer absent: the dn removes the side then (DN23), and the cn neither
loads nor deletes the file, whose revision stays the cntlr's floor
(`cnagent.md` CN2). A pool's fence record on a dn goes
once nothing of the pool is left on the node (DN34).

SH35. **The store row, its probe and its test.** Each node's report carries
one row of its local store (`Store.Row`, the `local_store_info` of `DnInfo`
and `CnInfo`, under the tracker key `ResKeyStore`), named after the store's
directory, the `--local-store` flag: `RES_STATUS_ERROR` with the latest
refused write's error while the disk's refusal holds (SH4),
`RES_STATUS_OK` otherwise, at startup included. The worker sets a node's
health epoch from an error row and clears it on a clean round
(`dnv-worker.md` HL1), so a node whose store refuses writes gets no new side
or cntlr; no side or cntlr is marked by it. Two writes keep the row true
while no request is saved:

* **The probe.** While the refusal holds, a node's background read writes
  the role's probe file (`Store.Probe`, at `LocalDnProbePath` or
  `LocalCnProbePath`) every read: a quiet node gets no save, so without the
  probe its row would read the refusal until the next save of anything. The
  probe makes the write the refused save made — a temp file, its fsync, the
  rename and the directory's fsync, under the same bound — of random bytes,
  at least as many as that save tried to write, so that no file system
  stores it in less room by compressing it or sharing its blocks. A probe
  that holds proves the disk took one such write and clears the refusal,
  unless a save the disk refused came after it began, and then removes the
  file, so that it keeps none of the room it proved; a refused probe keeps
  the refusal and gives it the probe's error; a cut-off one changes nothing.
  It never touches the failed-save state of SH4, which waits for a save of a
  request, a chunk or a record to hold (SH30).
* **The test.** While no refusal holds, each role's store test loop writes
  the same probe file of `DnStoreTestSize` random bytes every
  `DnStoreTestInterval` and removes it (`Store.Test`): a write the disk
  refuses is a refusal as a save's is, so the row reads it before any save
  is needed; a cut-off write changes nothing; it never touches the
  failed-save state. Each test runs under a trace id of its own, and one
  that fails logs `local store test failed` (`MsgStoreTestFailed`;
  `log.md`, The store test). Reason: a store disk that fills while nothing
  is saved shows nothing until the next save, which may be the one a
  failover needs.

### Revision gate — `revision.go`

SH8. Per `architecture.md`, Common agent rules, Revision gate, with
`stored` = revision of the last accepted request for the object, as this
process holds it, zero when it holds none (as for an object whose file the
startup reload did not load): `GateRevision` returns nil when that rule lets
the request be applied, and a `ReplyCodeStaleRevision` rejection whose
`details` name the incoming and the stored revision for a stale one.

SH9. Unknown-object rejections use `ReplyCodeUnknownObject` with a
`details` string naming the missing pointer or id (`UnknownObjectReply`). A
request whose conf carries a value the control plane cannot have written is
rejected with `ReplyCodeInvalidConf` and the validator's message (`conf.go`,
`InvalidConfReply`): the object is known and the revision is current, so it
is neither a stale revision nor an unknown object, and `details` names the
proto field rather than an id. A request the gates admit whose save then
fails is rejected with `ReplyCodeSaveFailed`, its `details` carrying the
save's error (SH5): the request is current and its conf usable, so it is
none of the other three. A cn's `SyncupCntlr` whose term is below the term
the agent holds for the cntlr is rejected with `ReplyCodeStaleTerm`
(`architecture.md`, Common agent rules, Revision gate). All five rejection
kinds, and the refusal of a request that reaches an agent still starting
(`ReplyCodeStarting`, SH33), return a normal gRPC reply (`AgentReply.code`
non-zero), never a gRPC error status — only `GetDnSize`/`GetCnSize`,
`GetThinDeviceBm` and `InspectGrp` report failure through the status, the
Unavailable of an agent still starting among them (`architecture.md`,
Common agent rules). A request a gate refuses is never persisted (SH5); one
refused for a failed save is in the store only when its rename held and the
directory sync after it failed (SH5). Neither becomes the desired state of
the process that refused it; a restart that finds the second still in its
file reloads it as it does every stored request. `ReplyCodeLeftover` is
**not** one of these: it reports an accepted request whose node still holds
unwanted objects (`LeftoverReply`, `SweepResult.Reply`), so it is the one
non-zero code whose request becomes the desired state and whose rows are
worth reading.

### Concurrency — `locks.go`

The control plane guarantees per-object ordering (sequential `Syncup*` per
object, one `PushCloneBitmap` in flight per clone) but different objects MAY
hit the agent concurrently, and `Check*` streams run alongside `Syncup*`
(`architecture.md`, Bitmap push protocol and Check streams). The agent
therefore serializes with a **two-level hierarchy**, `LockSet`: a node-level
read-write lock (`Node`) and one mutex per object (`Obj`), created on first
use and dropped (`DropObj`) only while the node write lock is held: by the
teardown of an object the agent holds, and by the parent's pointer diff for
every pointer that left the list — on a cn whether or not the agent holds
that object, on a dn for a side it does not hold, a held side's entry going
with the side's removal (DN32). First use is a call, a background converge
attempt or a background read (SH29) that has found, under the node read
lock, that the agent holds the object, or a `SyncupSide` or `SyncupCntlr` of
an object it does not hold whose gates admit the request: a request refused
as unknown, or refused by those gates before the agent holds the object,
leaves no entry, and a check round or an info read takes no lock of the
hierarchy (SH28). A request those gates admit whose save then fails (SH5)
leaves the entry it created: the request sent again reuses it, and since the
gates admit only a pointer of the parent's held list, the pointer diff drops
it once the pointer leaves the list. A role's tests read the count of
entries (`ObjCount`) to show that a refused call leaves none. Lock order is
always node before object. Reason: only the teardown and the pointer diff
drop an entry, the diff only for a pointer that leaves the list, so an entry
a request refused as unknown created would stay for the life of the process
whenever the parent's list never names its pointer, and refused requests
would grow the set without bound. A request the later gates refuse names a
pointer of the held list, whose entry the diff would drop; it leaves none
all the same because every gate runs before the entry is made.

The dn role adds one lock below a side's: the **fence lock** of a pool on a
disk node, an entry of the same set keyed by the pool (DN44), which a side's
converge takes inside the side's object lock and the pool's fence waiter
under the node read lock alone; nothing takes a lock inside it. Reason: the
sides of one pool on one disk node each run the pool's one fence, and only
that fence's calls must not run at once.

SH10. Node **write** lock: the startup reconcile, the node-level syncup
(`SyncupDn`/`SyncupCn` — they diff the pointer list and run the node-level
sweep, which enumerates the whole node and may remove the resources of any
object **of this agent** on it), and the dn role's rebuild after a restart
of its data plane (DN25). A `SyncupCn` that only adds cntlrs drops no
pointer and so removes nothing: it takes the node read lock and the CN's
object lock instead (`cnagent.md` CN1). Which background reads a node-level syncup
cancels as it arrives, and which it waits for, is SH30; one that cancels
every read of the agent waits behind a read no longer than that read's
current call, or than the holder of the object lock that read waits for,
which holds the node read lock too.

SH11. Node **read** lock + the object's lock: every object-scoped RPC but a
check round and an info read (SH12) — `SyncupSide`/`SyncupCntlr`,
`PushCloneBitmap`, the cn's `GetThinDeviceBm` and the locked half of its
`InspectGrp` (`cnagent.md` CN1) — the background read of a
side or a cntlr (SH29), and every background attempt that converges an
object or writes its result (SH27), but the dn role's fence waiter, which
writes a pool's fence and takes the node read lock and that pool's fence
lock (DN42). Each takes the object's lock only once
it has found the object, or its gates have admitted the request, under the
node read lock (Concurrency — `locks.go`): a call its gates refuse for an
object the agent does not hold takes the read lock alone, and a
`SyncupSide` or `SyncupCntlr` they admit whose save then fails leaves the
lock entry it created (SH5). A `SyncupSide` or `SyncupCntlr` cancels the
object's read before it takes a lock, save one a gate refuses as it
arrives, which marks nothing, and one that arrives while the store's latest
save failed (SH30); every other holder waits for a read as it waits for a
converge, and so do those two.

SH12. Node **read** lock only: the background read of a DN or a CN (SH29),
and a `GetDnSize` of a `pcie` disk, which may attach a probe controller of
the drive (DN26). Every other `GetDnSize`, `GetCnSize`, the four info reads
and every check round take no lock of the hierarchy (SH25, SH28).

SH13. Lock order is node then object, never nested object locks, but for
the dn role's fence lock, which comes after a side's object lock: node,
side, fence (Concurrency — `locks.go`; DN44). Probing
under a lock is acceptable: every OS command is bounded by the soft and
hard timeouts (SH15) and every call to `dnv_tgt` by its class's timeout
(`dataplane.md` DP13), except a child in an uninterruptible kernel wait
(SH15), and an in-process `OsClient` listing, modification-time read,
device-number read, file or block call is bounded only up to its syscall:
its ctx is checked once, before it (`osclient.md`, ReadFile / WriteFile /
WriteFileDirect; for a listing, `osclient.md`, ReadDir; for a
modification-time read, `osclient.md`, ReadMtime; for a device-number read,
`osclient.md`, ReadDevNo), so a sysfs or device access the kernel holds
returns only when the kernel does. A check round and an info read probe
nothing, the inspect call's counter read aside (SH28), so a probe under a
lock that runs long holds up the object's next observation and the calls
that wait for its locks, never the reply to a round or an info read, and the
worker judges that observation's age (`dnv-worker.md` HL7).

### `ResInfo` tracking — `resinfo.go`

SH14. A per-object in-memory tracker (`ResTracker`) turns probe outcomes
into a `pb.ResInfo` of `res_name`, `status`, `details`, `reason` and
`epoch` per `architecture.md`, Live-state reporting: `epoch` is the unix
seconds of the last **status** change (a change of `details` or of `reason`
alone does not bump it); `details` is cut to the row text cap there
(`agent.CutAgentText`), so the tracker records and returns the cut text.
The agents emit `RES_STATUS_MISSING`, `RES_STATUS_ERROR`, `RES_STATUS_OK`,
`RES_STATUS_PROVISIONING` and `RES_STATUS_PENDING`, and never
`RES_STATUS_UNKNOWN` (worker-only). `RES_STATUS_PENDING` means *waiting on
something else before it can be judged or built — no health verdict*: a
fence whose old controllers are not gone yet, a host removal, a lease wait,
a held leg, a snapshot barrier; it neither sets nor clears an error epoch.
`RES_STATUS_PROVISIONING` means *healthy, not ready, no action needed*,
with the meaning `architecture.md`, Live-state reporting, gives it, and
unlike `RES_STATUS_ERROR` it never feeds `err_epoch`. A row's reason is
`RES_REASON_NONE` unless its writer names one (`ErrReason`,
`MissingReason`, `SetReason`), for a row whose state a control-plane
decision reads in place of its details. A resource that leaves the desired
state must lose its history, or the next object built with the same id
would inherit a dead one's epoch and read as unchanged since. An object
whose own converge derives a per-resource key set therefore has its tracker
pruned the way its objects are: `Keep` drops every key the wanted set does
not name, derived from the wanted set rather than from a diff against a
remembered plan. Tracker state is in-memory; after a restart epochs restart
at the reconcile time — acceptable, the epoch means "last observed change".

A pass that is cut off — a background read a syncup cancels (SH30), or a
converge whose call was cut off — stores no observation (SH28, SH29), but
it still makes rows after the cut, and since every call after the cut
fails at once, those rows tell of the cut and not of the node. So a row a
pass makes once its ctx is done is returned, with the epoch the status rule
gives it, but not recorded, and the tracker keeps the history the cut would
break. Every pass that writes an object's rows writes them under its own
ctx: a side's or a cntlr's passes, which its object lock or the node write
lock serializes, bind theirs to the object's tracker while they hold that
lock (`Bind`); a DN's or a CN's passes each write through a view of the
tracker of their own (`In`), since a read of a DN or a CN holds only the
node read lock and stops counting as the object's running read (SH29) when
it stores, before it lets that lock go, so the object's next read can start
under the same shared lock before the first has returned. Reason: recorded,
the cut would move the epoch of each row whose status it changed, the next
pass that reads the resource would change the status back and move the
epoch again, and every reply after that would give that next pass as the
row's last status change, though the node changed nothing; each syncup that
cancels a running read would move epochs so.

### OS calls — `oswrap.go`, `disk.go`

An agent touches its node through the process's single
`common.NewLimitedOsClient` (`osclient.md`), and its node's data plane
through `agent/tgt` (`dataplane.md`, The client). `Cmd` is the plumbing a
package that touches the node shares: it runs a command (`Cmd.Run`,
`Cmd.RunOk`), lists a directory in the agent's own process (`Cmd.ListDir`),
reads a block device's byte size and logical block size
(`Cmd.DiskSizes`) and its volatile write cache (`Cmd.WriteCache`). The node
check and the gather use it too (CM5, CM6). No
role calls `Cmd.ListDir`: the local store lists its directory through the
`OsClient` itself (SH6).

SH15. Every OS call of an agent, of the node check and of the gather
carries a deadline of `CmdSoftTimeout` (the soft/hard timeout contract of
`architecture.md`, Common agent rules; `osclient.md`, RunCommand, sends
SIGTERM and then SIGKILL): `Cmd`, the local store (SH4) and the host-name
read (SH34) wrap their ctx in it themselves, and a package that calls the
`OsClient` directly takes the same bound from the exported `agent.CmdCtx`.
The gather's reads of the agent's log and of the journals run under its
deadline instead (CM6). The bound holds in full only for a child the signals end. An
in-process `OsClient` call — a directory listing, a modification-time read,
a device-number read, a file, proto or block read or write — is bounded
only until its syscall starts: its ctx is checked once, before it
(`osclient.md`, ReadFile / WriteFile / WriteFileDirect; for a listing,
`osclient.md`, ReadDir). A dial (`OsClient.DialTcp`) is the exception:
it is bounded by its own timeout and by its ctx for its whole
length, and a caller passes a timeout below the soft timeout
(`osclient.md`, DialTcp). A child blocked in an uninterruptible kernel wait
is not bounded at all: both signals are delivered, and the call returns,
and gives back its `OsClient` slot, only when the kernel does.

**A command that was killed did not answer, and "did not answer" is not
"absent".** `OsClient.RunCommand` returns an exit code of -1 with a non-nil
error when the process never reported — killed at the soft or the hard
timeout, failed to start, ctx cancelled, semaphore refused — and an exit
code above zero when the tool ran and answered "no". A command that fails
comes back as a `CmdError`: its text is the command line and the tool's own
output, word for word, for the logs and, cut to the row text cap of
`architecture.md`, Live-state reporting, for the rows' details, and it
carries the exit status, -1 for a run that never reported. A caller decides
by the exit status, never by the tool's words: a tool's wording is no
contract. The reads the agent makes in its own process keep the same rule
from the other side: only a path that is not there is absent
(`fs.ErrNotExist`), and every other failure is an error naming the read,
never an empty directory or an empty value — a listing that failed, read as
an empty directory, would let a caller that enumerates what is there skip
every entry of it (`Cmd.ListDir`).

`Cmd.DiskSizes` reads the number of the device a path names once
(`OsClient.ReadDevNo`), then two files sysfs keeps under that number: the
size file, which counts the kernel's sectors whatever the device's own
block size, and the logical block size its `queue/` directory keeps. A
partition has no `queue/`, and a `partition` file under the number marks
one: its block size read goes on through `..`, which the kernel resolves in
the disk's directory once it has followed the number's link to the
partition's own; a path cleaned as text would drop that step and read
nothing. The two reads stand apart: one that fails leaves its size zero and
keeps the other's answer, and the error names every read that failed; a
failure is never a size. `GetDnSize`, the converge that makes an `aio` disk
bdev and the node check's block size row take the sizes (DN26, DN28, CM5).
Reason for the reads in process: a read in the agent's own process costs
far less than a child process. `Cmd.WriteCache` reads the same number, then
the write cache file of the same `queue/` directory, through `..` for a
partition, and answers one of the kernel's two texts, `WriteCacheBack` or
`WriteCacheThrough`; a missing file, another text or a read that failed is
an error, never a value.

SH34. **The host name.** `HostName` reads the machine's host name, which
the two size calls, `GetDnSize` and `GetCnSize`, reply beside the size
(`architecture.md`, `service DiskNodeAgent`; DN26): "/proc/sys/kernel/hostname"
(`HostNamePath`), read through the `OsClient` under the SH15 soft timeout on
every call, trimmed of white space. A read that fails gives an empty name
and fails nothing, so a size call still answers its size, and a node created
with a `location` never depends on the read. Reason: the gateway takes the
name as the default `location` of a node created with none
(`architecture.md`, Disk nodes), which makes the nodes of one machine one
failure domain; read at every call, a renamed machine reports its new name
to the next create, while a node already created keeps its `location`. The
agent judges nothing: the gateway refuses a name that is no valid
`location`.

### Bitmap-chunk store — `bitmap.go`

SH21. Implements the agent side of `architecture.md`, Bitmap push protocol:
persist the received `PushCloneBitmapRequest` verbatim at its
`LocalCloneBmPath` (via `WriteProto`) **before** using it; a chunk whose
save fails is refused with `ReplyCodeSaveFailed` (SH4) and applies nothing.
The applied set is derived from the files present, save those the startup
reload leaves unloaded and those a failed push left in place (below), and is
reported as `BitmapInfo.chunk_id_list`, keyed by the `src_slice_idx` and
`bm_idx` pair that addresses the chunk (`CloneChunkKey`). The file name
carries that pair too, but only as an address: the persisted request's
CONTENT is what the startup reload decodes it from. A file that reload
leaves unloaded — one that does not decode, or one its role skips at the
start — is in no applied set until a push rewrites it or a later restart
loads it. A push whose save failed only at the directory sync, after its
rename, leaves its file in place and applies nothing: the chunk then stays
in the applied set as it held it before that push — out of the set if it
was out, in it at the bytes it held if it was in, which for a chunk that
grows in place are its older bytes — until a push rewrites the file or a
later restart loads it.

SH22. This file holds the store of a clone's chunks (`CloneChunkSet`),
each self-positioned by its `src_slice_idx` and `bm_idx` pair at the fixed
capacity `CloneBmChunkBytes`, so that chunks may arrive in any order, a
chunk may be missing entirely, and one may keep growing in place up to its
capacity; a reader reads each in place, never a concatenation of them, and
the applied set it reports (`CloneChunkSet.Ids`) is derived from this set,
so it survives restarts. It holds the bit reads too (`BitmapBit`,
`BitmapBitCount`): bits are addressed LSB-first inside each byte, a bit out
of range reads as zero, and the trailing pad bits of a slice's last chunk
describe no cluster. What a bit means is `architecture.md`, Has-data bitmap
math; where a chunk's bits land in the clone's volume is the cn role's.

### Check-stream rules

The `Check*` handlers are role code (the stream types differ), but MUST all
carry out the stream contract of `architecture.md`, Check streams, the same
way:

SH24. The handler loops on the stream's receive — a receive returning
end-of-file, or the stream ctx ending, ends it with nil — and answers each
request from inside that loop, which is what keeps every reply solicited.
Each round runs under the trace id its request carries in `trace_id`
(`agent.CheckRoundCtx`), and so does the background read it starts (SH29):
the stream ctx holds only the id its metadata brought at open (`grpc.md`
T2) — on a worker's stream, that of the round that opened it (T3) — so
without it every later round's read would log under that first round's id.
An empty `trace_id` keeps the stream ctx's id.

SH25. Per round, once the agent has started (SH33): validate the object
(unknown ⇒ reply `agent_reply.code` of `ReplyCodeUnknownObject`, `revision`
zero, no info, and a stamp with no observation time — the stream stays
open); otherwise answer from the object's latest observation (SH28) — its
code in `agent_reply`, its revision, its info as SH26 says, and the reply's
stamp — then start the object's background read when SH29 allows one. The
round takes no lock of the SH10 to SH13 hierarchy and reads nothing of the
node.

SH26. Whether a reply carries the `*Info` is the contract's `show_info`
rule; the handler decides "changed" by a protobuf equality comparison of
the observation's `*Info` against the last info actually sent on this
stream. An object with no observation yet has no info to carry, so a reply
about it carries none; the first reply on a fresh stream that has an
observation to carry carries it, because no info has been sent on that
stream yet.

### Observations — `observation.go`

SH28. **The observation.** For every DN, side, CN and cntlr it holds, the
agent keeps in memory its latest observation (`architecture.md`, Live-state
reporting; `Observation`, in an `ObsSlot`): the rows, the code, the revision
of the request the agent held for the object while the converge or read
that made it ran, the time by the node's clock when that converge or read
ended, and the trace id of the call whose converge or read made it. Once
the agent has started (SH33), the four check rounds and the four info reads
(`GetDnInfo`, `GetSideInfo`, `GetCnInfo`, `GetCntlrInfo`) answer from it
alone: they take no lock of the SH10 to SH13 hierarchy, read nothing of the
node (but for an inspect call's `GetDnInfo` or `GetCntlrInfo` with
`read_io_stats`, which also reads the counters at the call, into a
`BdevIoStat` or a `CntlrIoStat`, still with no lock of the hierarchy and
storing nothing), and put in the reply its stamp (`ObsStamp`) — the
observation's time and trace id, the agent's clock as it answers, the start
of a converge of the object in flight (SH30), unset when none is, and the
agent's start time (SH33). An info read starts no read. An object the agent
holds but has no observation of yet is answered with code zero, revision
zero and no observation time; how the worker judges such a reply is
`dnv-worker.md` HL7.

The end of every converge stores an observation before its locks go: a
syncup's, the startup reconcile's for each object it converges, and a
background converge's. It holds the rows and the code the converge's own
reply carries, or would carry where no reply is sent, and the revision of
the request it converged. A converge whose call was cut off stores none:
every call after the cut fails at once, so its rows tell of the cut and not
of the node. The object keeps the observation it had before the syncup
until another converge or a read stores one, and a round that answers from
it brings the syncup again when its revision or code calls for one
(`dnv-worker.md` RW4). A round that finds it too old brings none
(`dnv-worker.md` HL7), and a read that round starts stores the node's state
at the revision the agent then holds, the cut-off syncup's own (SH8), so the
rounds after it answer at that revision, and the syncup comes again once
that read's verdict names what the cut-off converge left not as wanted
(SH31). A DN's or a CN's read names only what its role says a read names
(SH31), so the rest of a cut-off DN or CN build waits for its desired
revision to move on. A syncup's reply to a request the agent accepted
carries the stamp of the observation its converge stored, with no converge
start, and the time the agent saved the request to its local store (SH5),
which every accepted request has. A reply that refuses the request, a
gate's refusal or a failed save's (SH9), carries its code and its revision
alone — the stored request's, none for an unknown object — with no rows, no
bitmap info, no stamp and no save time, and its call stores no observation;
the refusal of an agent still starting carries no rows and no save time
either, and a stamp with no observation (SH33). An object's observation
times only increase: a time not later than the stored one is stored as just
after it, so equal times mean the same observation (`ObsSlot.WriteLocked`).

Reason: a reply that waited for the object's lock behind a converge, or for
its own node reads on a loaded node, would make the worker miss rounds,
which sets health epochs and can fail a primary over (`dnv-worker.md` HL1,
HL2, AR5). A converge must store, because the worker's next round after a
syncup's reply would otherwise answer from the observation before the
converge, at the old revision, and make the worker re-send the syncup every
time (`dnv-worker.md` RW4).

SH29. **The background read.** A check round of an object the agent holds
starts a read of that object when no read of it runs, no converge of it is
in flight and no node-level syncup marks the node (SH30), and the agent has
started (SH33). The read runs under `rootCtx` with the trace id of the round
that started it (SH24, SH27), so it outlives the round and its stream. It
holds the node read lock, plus the object's lock for a side or a cntlr
(SH11, SH12), which it takes only once it has found under the node read lock
that the agent still holds the object, so a read of an object dropped
meanwhile leaves no lock entry (Concurrency — `locks.go`). It runs the
probes and then the read-only verdict (SH31) and stores the observation at
its end, with the revision the agent held when it took its locks, even when
a listing did not answer, as the verdict then says. A cancelled read stores
nothing. At most one read of an object runs at a time: a read counts as
running until it stores its observation or, storing none, until it ends
(`ObsSlot.BeginReadLocked`, `ObsSlot.EndReadLocked`). Reason: the worker
stays the only driver of node reads, so the agent needs no period of its own
and never learns the cluster's interval. Cost: a round answers what an
earlier read or converge found, so a change on the node reaches the worker
one round later than a read in the round's own path would bring it.

SH30. **Converge marks.** A syncup marks a converge of its object in flight
as it arrives (`ConvergeMarks`), then cancels the object's running read, and
only then waits for its locks; its mark ends once its converge has stored
its observation, or once its call has ended without one, as a refusal does.

A syncup that a gate refuses as it arrives marks nothing and cancels
nothing; its gates run again under its locks, and that run decides. That is
a node-level syncup that a gate refuses against the request the agent holds
for its DN or CN, or that a conf gate refuses, whether the agent holds the
node or not, and a `SyncupSide` or `SyncupCntlr` for an object the agent
holds that any of its gates refuses. The gates run as the syncup arrives
with no lock of the SH10 to SH13 hierarchy and no read of the node. The
held revision only grows, and what the other gates read changes only under
a node-level syncup, so the two runs differ only when another syncup lands
between them, which costs that one syncup a wait for a read or one
cancelled read. Reason: the worker re-sends such a syncup every round —
after an etcd restore, or over a bad stored conf — and its cancel would stop
each such round's read unless the read beat the re-send, so the observation
could go too old: a round on it would then be a missed round, which brings
no syncup and so lets its own read end, and the object's health epoch would
go on and off with no fault on the node (`dnv-worker.md` HL7).

A node-level syncup that marks its object marks the node too
(`ConvergeMarks.BeginNodeLocked`), save one at the revision the agent holds
for its DN or CN, a `SyncupCn` that only adds cntlrs, which cancels its CN's
read alone (`cnagent.md` CN4), and one that arrives while the store's latest
save failed (below). The node's mark keeps every read from starting until
the syncup
ends, and the syncup cancels every read of the agent, each of which holds
the node read lock its write lock waits for. A node-level syncup at the held
revision is the re-send the worker issues on every round while the DN's or
CN's code is not zero, as it is while a leftover lasts (`dnv-worker.md`
RW4): it marks its DN or CN and cancels that object's read alone, and its
write lock waits for the side or cntlr reads that hold the node read lock
when it asks for it; a side or cntlr read a round starts after that waits
for the node read lock until the syncup ends, so it takes no lock ahead of
the syncup. Reason: were each re-send to cancel the side or cntlr reads and
keep them from starting, such a read would end only between two re-sends,
none would while a read takes longer than that, and the observations of
sides and cntlrs with no fault would go too old (`dnv-worker.md` HL7).

While the store's latest save failed, of a request, a chunk or a record,
whatever its object (`Store.SaveFailing`, SH4), a syncup that marks its
object as it arrives marks that object alone and cancels no read, its own
object's included, whatever its revision: a node-level syncup marks no
node. It then waits for its locks behind the reads that hold them, each of
which runs bounded calls (SH13): a `SyncupSide` or `SyncupCntlr` behind its
object's read, a node-level syncup behind every read that holds the node
read lock when it asks for it, as one at the held revision does (above). A
syncup a gate refuses as it arrives still marks nothing. The first save that
succeeds ends the state; the probe of SH35 leaves it as it is. Reason: the
worker re-sends a request refused for a failed save round after round
(SH5), as it re-sends one a gate refuses, and nothing knows before the save
that the request will be refused; a cancel on each re-send would stop the
reads of every round that brings one, so the observations of objects with
no fault would go too old (`dnv-worker.md` HL7) and their health epochs
would go on and off. The state is the outcome of the latest save, not a
reading of the disk: a save that fails because its call was cancelled or
the SH4 bound ran out sets it on a healthy disk as a full or read-only one
does. It records no work owed and starts no retry. The second state of SH4,
which only the store row and its probe read (SH35), plays no part here.

A background converge attempt marks its object before it waits for the
object's lock and cancels nothing. The teardown of an object's state
cancels its read and waits for nothing. The converge start a reply reports
(SH28) is when the object's own marks began to stand without a break
(`ConvergeMarks.SinceLocked`), so a node-level syncup shows as a converge
start only in its DN's or CN's replies: its mark of the node, where it
makes one, shows in no side's or cntlr's, though no read of them starts
while it stands. Reason: the worker's deadline cannot cut a lock wait, so a
syncup cancels a read rather than wait for all of its probes, and waits for
it no longer than its current call, save the side or cntlr reads a
node-level syncup at the held revision waits for and the reads a syncup
waits for while the store's latest save failed (above); the other lock
holders it may wait for are the converges, the `PushCloneBitmap` calls, the
cn's bitmap reads and the locked half of its `InspectGrp`, and on a dn a
`GetDnSize` of a `pcie` disk and the end of a fence's wait (SH12, DN42).
Marking before the cancel keeps a round in between from starting a read the
lock might be handed to first. A `PushCloneBitmap`, the cn's bitmap reads
and the locked half of its `InspectGrp` cancel nothing: they wait for a
read as they wait for a converge.

SH31. **What a pass names for a re-send.** The worker re-sends a `Syncup*`
on a `Check*` reply's code, never on its rows (`dnv-worker.md` RW4), and a
read builds and rewrites nothing (SH29). So a verdict also names what its
pass found not as the desired state wants it, absent or different, where a
re-sent `Syncup*` of the same scope would cure it. For a side and a cntlr
both a converge and a read name it, each from the rows it has just made, so
the converge's own code names what its steps left undone — a step whose call
failed or was cut off by its own deadline — and the worker's next round
sends the `Syncup*` again; each role lists the rows (DN47 for the dn). For a
DN and a CN only the read names what this rule adds, and the role says what:
the node's converge has just tried to build it, and the read after it names
it again. An object that serves but differs reads `RES_STATUS_OK` with
`RES_REASON_DIFFERS` and the difference in its details; one that cannot
serve IO as wanted reads `RES_STATUS_ERROR`; both are named. A read of
`dnv_tgt` that does not answer is an error, never an empty answer
(`dataplane.md` DP16). A verdict names nothing a re-sent request would
refuse at a gate (SH9), nothing the design holds back on purpose — a layer
whose own layer below is not there, what the level switches off, a wait a
row reads `RES_STATUS_PENDING` for while something other than a converge
ends it — and no state a converge does not cure; a pending row whose wait
only a converge ends is named (`architecture.md`, Live-state reporting;
DN42). What a verdict adds is rendered as an enumeration that did not answer
is (`SweepResult.Fail`): "enumeration failed" with the object's name, then
the cause, in the row's or the step's own words where it has some. A piece
that can never be built is re-sent on each round where the
converge names it too, as a side's and a cntlr's rows; a DN's or a CN's
piece, which only the read names, at most every second round
(`dnv-worker.md` RW4); each attempt is logged. Reason: without the name in
the code nothing would re-send the `Syncup*` until the object's revision
moved for another reason or the agent restarted, and an object a restart or
one failed call left unbuilt or wrong would stay so.

### The node's `dnv_tgt` — `dataplane.go`

SH36. **The check of the node's `dnv_tgt`** (`dataplane.md` DP18, DP19). A
role judges the process behind its client with `CheckDataPlane` and its
role's requirements, `DataPlaneDn` or `DataPlaneCn`. The check reads
`dnv_tgt_get_info` and refuses an API version the client is not built for
(`tgt.APIVersionSupported`), an empty instance, and a build the agent does
not run on (`dataplane.md` DP19): `BuildRefusal` judges the answer's build
by `TakesTestBuild`, which the binary's tag sets (CM7), after the instance
and before the settings, and the node check tells that refusal from one of
the settings by it (CM5). It then reads
`framework_get_config` of `bdev` and of `nvmf` and holds the process to the
role's settings of `dataplane.md` DP7 that those two show: the duplicate-host
policy, the role's least subsystem limit where it has one (a raised limit
is accepted, a lower one refused with the running value), a TCP transport with
the role's queue pairs per controller and the queue depth and in-capsule
data size both roles share, bdev examine off, a controller node's initiator
options that end retries (no command timeout, no action on a timeout, no
bdev retry; not its connect timeout), and the role's zero-on-allocate. It
reads no `sock` setting, so socket zero copy is not checked
(`dataplane.md`, Known limits). It answers one of three things:
the process is accepted; it is refused, with a text that names every
setting that differs, zero-on-allocate last, since the row text cut keeps a
text's end (`CutAgentText`) and that setting is the one a process of the
other role differs in; or it could not be judged, because a read of the
check failed or did not answer, which says nothing of the process
(`dataplane.md` DP14). What a role does with each — wait at its start,
answer that it is starting, look again — is the role's (DN24 for the dn,
`cnagent.md` CN38 for the cn).
`DataPlaneInfoOf` turns the process's answer, its build included, into the
typed `data_plane` a node's info carries (`architecture.md`, Live-state
reporting). Reason: a
process of the other role, or one started with another config, would hold
the role's objects under settings its safety rests on, zero-on-allocate and
the duplicate-host policy among them, and nothing else would tell.

## `cmd/dnv-agent` — cobra + viper

CM1. The binary is a cobra root command `dnv-agent` with four subcommands:
`dn` and `cn`, the two roles' agents (CM2 to CM4); `check`, whose two
subcommands `check dn` and `check cn` are the node check (CM5); and
`collect`, the gather (CM6). `dn` serves `DiskNodeAgent` for one disk (The
dn role — package `dnagent`) and `cn` serves `ControllerNodeAgent`
(`cnagent.md` CN-CM1, CN-CM2); each declares its role's flags, which its node check shares.
The root itself takes one flag, the `--version` every program answers, which
no subcommand takes (`architecture.md`, Components: invocation reference).
The node check and the gather are one-shot tools of package `nodecheck`:
they start no server, and no agent runs them. The five subcommands that run,
`dn`, `cn`, `check dn`, `check cn` and `collect`, take no argument and
refuse one, as the other daemons do; the check and the gather refuse it with
`nodecheck.ExitNotRun` (CM5, CM6). cobra and viper live in `cmd/` and in
`ctl/`, dnvctl's command tree (`dnvctl.md`, Files); both are direct
dependencies (`dependencies.md`, Direct dependencies).

CM2. Flags (`architecture.md`, Components: invocation reference; every flag
of the two roles is also settable via config file and environment through
viper). Both roles take `--grpc-network` (the listen network) and
`--grpc-address` (the gRPC endpoint, required; the control plane stores it
as the `addr_port` of `DnConf`/`CnConf`); the four transport flags
`--tr-type`, `--adr-fam`, `--tr-addr` and `--tr-svc-id` of this agent's
NVMe/TCP listener (its `NvmeTrConf`, required, `trConfFromViper`; the
transport conf the node is created with is the operator's own input and may
differ from these flags, `architecture.md`, Components: invocation
reference, which a dn agent reports, DN31); `--tgt-socket`, the RPC socket
of the machine's `dnv_tgt` of the role (the socket its unit gives the
process by default, `dataplane.md` DP6); `--local-store`, the prefix of the
agent's local store (`DefaultLocalStorPrefix` by default; the directory must
exist before the agent starts, SH3); `--log-level`, one of the three words
of `log.md` R6, `info` by default; and `--config`, an optional viper config
file. The dn alone takes the flags of its disk (`addDnFlags`): `--disk`, the
disk the agent gives the cluster, required, `--disk-kind` and `--blk4k`
(DN20). The cn alone takes `--capacity` and `--leg-src-addr` (`cnagent.md`
CN-CM1). The test build adds each role's hook flags (CM7).

Running several agents on one node: each needs its own `--grpc-address`
and its own NVMe/TCP listener; two agents of the **same role** also need
their own `--local-store` — SH6 reads the store back by the role's kind
prefixes alone, so a dn and a cn agent may share one and two agents of one
role must not — and each dn agent its own `--disk`. The agents of one role
on a machine share its one `dnv_tgt` of that role, every one of them given
its socket, and touch only their own objects in it (`dataplane.md` DP1,
DP3; DN21).

CM3. Viper binding (`bindViper`): bind the command's flags, set the
environment prefix (`envPrefix`) with the dash-to-underscore key replacer,
enable automatic environment reads, and when `--config` is set read that
config file. All value reads go through viper, so file and environment win
per viper precedence; an **empty** env var is ignored by viper, so an empty
variable leaves the default standing; every flag's env spelling is the
prefix plus the flag with dashes replaced by underscores. No flag is marked
required through cobra: a role's values are checked after that resolution,
so that a config file or an environment variable is subject to the same
rule as a flag, by three helpers: `requireValues` over `requiredCommon` (the
values both roles must have, plus `--disk` for the dn); for the cn,
`capacityFromViper`, which takes a `--capacity` from the flag, the
environment or a config file's string only as a plain unsigned decimal
number that fits 64 bits, digits alone, with no leading zero but in "0"
itself; and the `--log-level` word (`common.ParseLogLevel`, `log.md` R6). A
capacity that is not such a number, as "500GiB", "1e12", "-1", "1.5",
"0x100", "+5", "0100" or an empty string in a config file, is refused with
an error naming the flag and the value as it was given, where viper's read
would turn some of them into zero, which the control plane reads as no
local opinion. `--capacity` is a string flag, so pflag's own parse, which
takes Go integer syntax, never runs on it, and the flag is held to the same
decimal rule as the environment and a config file's string. A leading zero
is refused rather than read as decimal, since Go integer syntax, which
pflag takes, and a YAML number both read it as octal, so reading it as
decimal would give one spelling two values. A config file's YAML number is
the one source with a syntax of its own: it reaches the check as YAML
decoded it, written out in decimal, so `capacity: 1e12` there is taken as
1000000000000, `capacity: 0x100` as 256 and `capacity: 0100` as 64, and one
that is no whole number, as `capacity: 1.5`, is refused. Its range is the
control plane's to judge. The resolved values then pass the role's own check
of its options, `dnagent.ValidateOptions` (DN20) or `cnagent.ValidateOptions`
(`cnagent.md` CN-CM2), before anything starts or touches the node.

CM4. **A role's start and stop.** The pieces a role's start is built from:
`bindViper` and CM3's checks, whose resolved values it carries on to the
role server; `startLogLevel`, which sets the role's `--log-level` and
watches SIGUSR1 and SIGUSR2 until the agent ends, under a trace id of the
watch's own, as the role's startup id is minted inside `agent.Serve`
(`log.md` R13); `signalContext`, a ctx the first SIGINT or SIGTERM cancels,
which starts `Serve`'s bounded stop (Bootstrap and lifecycle), while a
second one ends the process at once with exit status 1, as every other dnv
daemon's second signal does (`watchSignals`), skipping SH27's join of
background work; the process's **single** `common.NewLimitedOsClient`; the
start record, `agent.LogStartVersions` (`log.md`, Agent start): the build
version of the binary (`common.BuildVersion`) and the kernel release, a
read that fails logged in the record and the start going on, since no
version the agent reads stops its start, unlike CM3's checks of its values;
the role's client of its `dnv_tgt` over `--tgt-socket` (`tgt.New`), which
the role closes as it ends; in the test build, the role's hooks given to its
server (CM7); and `agent.Serve` with the role's prepare step (SH33) and
reconcile, a register func of the role's service, and the role's SH27 join,
its server's `WaitBackground`. Transport is plaintext (`grpc.md`, Wiring).

CM5. **The node check.** `dnv-agent check dn` and `dnv-agent check cn` read,
as root and in the order of the rows below, what the role's `dnv_tgt` and
its agents need of the node and what dnv's safety rests on: the node's
preparation (`dataplane.md` DP8), the settings files the role's unit
starts the process with (`dataplane.md` DP6, DP7) and the running process
itself. Each prints one result for each row (`nodecheck.Check`): what it
read, its level (`nodecheck.Level`: ok, warn or fail), and for a warning or
a failure one fix line. A failure is a fact the role's process or agent
cannot work without, or that safety rests on. A warning is a setting the
check warns for rather than fails, which must still be set, as a
preparation the next boot would not repeat; a process that runs with
other settings or another file than its unit's next start gives it; a
fact the check could not read, whose detail starts "not read" and whose
fix line says how to read it by hand or what to do first; or a disk the
check cannot judge, as an `aio` file, or a failure a flag passes, as
`--ignore-write-cache` passes a volatile write cache. The rows, by role:

- `dnv_tgt settings`: the role's settings file, in the settings directory
  `--etc-dir` names (`nodecheck.DefaultEtcDir` by default, where the
  install kit puts it): missing, or not the lines its unit reads, fails;
  while the process runs, a core mask, a memory or PCI words on its command
  line other than the file's warn, since its next start takes the file's;
- `hugepages`: the pool of 2 MiB hugepages against the memory of every role
  whose settings file the machine holds: a pool below their sum fails, an
  empty pool fails whatever else is read, and so does, while the role's
  process does not run, a pool whose free pages its start would not find,
  an SPDK process left behind holding them among the causes; a default
  hugepage size other than 2 MiB warns, and so does a pool other than the
  count of the node preparation's settings, or no such settings, since the
  next boot would not reserve the pool again;
- `core mask`: every core of the role's mask online and, on a machine
  that runs both roles, none in the other role's mask, since each process
  polls its cores all the time;
- `memlock limit`: the running process's bound of locked memory, which
  binds a process without CAP_IPC_LOCK: a process that holds the
  capability, as root's does under the kit's unit (`dataplane.md` DP6), or
  whose limit is at least its memory passes, and one below its memory fails
  only when its settings let it take `pcie` drives, whose memory vfio-pci
  pins;
- `dnv_tgt binary`: the program the role's unit starts, `--tgt-binary`
  (`nodecheck.DefaultTgtBinary` by default): a path that is no regular
  file, or a file no one may run, fails; while the process runs, the
  detail names the version it answers, and a process that runs a file
  replaced since its start, an upgrade it has not taken yet (`dataplane.md`
  DP5), or another file warns;
- `dnv_tgt process`: the process on the role's socket, `--tgt-socket`,
  judged as the agent of the check's own binary judges it before it trusts
  it (`agent.CheckDataPlane`, SH36): no answer, an API version the agent is
  not built for, a build it does not run on, whose fix names the product
  build (`agent.BuildRefusal`), and settings other than the role's, a
  process of the other role's among them, each fail; an accepted process's
  detail names its build;
- `transport caps`: the TCP transport's queue pairs per controller in the
  role's start-up config, which must be the role's own, since its agents
  refuse a process of another; and on a machine that runs the controller
  node role, that role's core mask against both roles' caps, read from the
  start-up configs the machine holds, else the roles' own: the threads of a
  leg's controller must fit the disk node role's cap and those of a clone's
  source controller the controller node role's (`dataplane.md`, Known
  limits). A disk node machine holds no controller node's mask, so each
  controller node's own check holds its mask to the caps;
- cn given a leg source address alone (`--leg-src-addr`, `cnagent.md`
  CN-CM1), `leg source address`: a value that is no IPv4 or IPv6 literal,
  or the unspecified address, fails; else one bind of a TCP socket to it
  (`OsClient.BindTcp`, which leaves no socket, sends no packet and writes
  nothing): granted passes, refused as an address the machine does not
  hold fails, and any other refusal warns, its detail starting "not read".
  A machine that allows binds to addresses it does not hold passes any
  address, and the detail says what the kernel said. Without the setting
  the row is absent;
- dn with a `pcie` disk alone (`--disk-kind`), `IOMMU`: the IOMMU on, with
  the drive in a group; and `vfio-pci binding`: the drive bound to
  vfio-pci and the role's settings letting the process take it, else
  fails, while node preparation settings that do not name it warn, since
  the next boot would not bind it again;
- dn alone, `disk block size`: the disk's block size against DN28's rule,
  `--blk4k` included: an `aio` block device's as the kernel reports it, an
  `aio` file passing as a file, whose block size the agent sets; a `pcie`
  drive's namespace as the role's process reports it when a controller of
  the drive is attached there, else as the kernel reports it while its nvme
  driver drives the drive, else a warning that it was not read;
- dn alone, `disk write cache`: the disk's volatile write cache, on which
  the durability of a write a host saw complete rests, since dnv sends no
  flush (`architecture.md`, The write cache). An `aio` block device's is
  read as the kernel reports it in its queue (`Cmd.WriteCache`): write back
  fails, write through passes, a read that fails warns; an `aio` file
  warns, since neither its file system nor the device under it is read. A
  `pcie` drive's is its controller's volatile write cache bit, read from
  three sources in turn: through the role's process when a controller of
  the drive is attached there (`DnvTgtProbeBdev` of the drive's namespace
  bdev, its `WriteCache`), else as the kernel reports it while its nvme
  driver drives the drive, else a warning whose fix is to read the bit by
  hand before the node preparation binds the drive, or to run the check
  again once the disk node is created. A cache reported fails, unless
  `--ignore-write-cache` (`IgnoreWriteCache`) turns the failure into a
  warning; the dn agent refuses no drive for it (DN51).

Reason: an agent refuses a process it does not accept and stays starting
(`dataplane.md` DP19), and a process whose memory, cores or drive the node
does not give it fails its own start (`dataplane.md` DP8), so the check
names the fact behind either, before the node serves and after a failure.

Each takes its role's flags, bound through `bindViper` as the role binds
them, so the agent's own config file and command line serve its check: the
role's `--tgt-socket`, for `check dn` the disk's `--disk`,
`--disk-kind` and `--blk4k`, and for `check cn` the leg source address's
`--leg-src-addr`; both add `--tgt-binary` and `--etc-dir`, and `check dn`
`--ignore-write-cache`, which the agents do not take. It runs no
`requireValues`, reads no `--log-level` and needs no cluster value. It
prints text, or with
`--output json` one JSON report for the suites (`OutputText`,
`OutputJson`). It exits `nodecheck.ExitOk` when nothing failed, warnings
allowed, `nodecheck.ExitFailed` when a result failed, and
`nodecheck.ExitNotRun` when it could not run — not root, an output form it
does not know, a flag it cannot parse, a word given as an argument, or a
bare `check` or a word after it that names no role — by a
`nodecheck.ExitError`, which `main` turns into the exit status in place of
cobra's error print. It logs at Warn (`log.md` R6). It changes nothing on
the node: it reads files through the `OsClient`, runs only `stat` and
`readlink`, makes at most the one bind of the leg source address's
row, which leaves nothing behind, and calls only reads of `dnv_tgt`,
over a client of its own with one connection (`dataplane.md` DP11).
The check and the gather catch SIGINT, SIGTERM, SIGHUP and SIGQUIT
(`toolSignals`, `toolSignalContext`): the first stops the tool at its next
step, later ones are ignored, so a hang-up of the session that runs it
still leaves its teardown to run.

CM6. **The gather.** `dnv-agent collect` gathers, as root, the node's state
into one tar.gz built in memory and written once through the `OsClient`
(`nodecheck.Gather`), for a bug report, in this order: a README with the
warning below; the versions (the kernel release, the distribution's
os-release and the agent's own build); the node's memory summary, its pool
of 2 MiB hugepages and the settings files of both roles' `dnv_tgt` and of
the node preparation, from the directory `--etc-dir` names
(`nodecheck.DefaultEtcDir` by default); the kernel log (`dmesg`); the
dumps of each `dnv_tgt` whose socket `--tgt-socket` names, both roles'
sockets by default (`DefaultGatherTgtSockets`); the tail of the agent's
log, the last `gatherLogBytes` of `--log-file` or the last
`gatherJournalLines` records of `--journal-unit`, newest first, and the
tail of the journal of each unit `--tgt-unit` names, both roles' `dnv_tgt`
units by default (`DefaultGatherTgtUnits`), each read under a bound of
`--deadline` of its own (`DefaultGatherDeadline` by default), a read the
bound cuts keeping what it printed, the newest of the journal's, and
saying it was cut (with neither of the agent's flags, the archive says it
holds no agent log), since dnv rotates no log (`log.md` R2) and the
archive and the memory it takes stay bounded; the local store's file
names, sizes and times, never their contents, which name the cluster's
objects, each file read whole in its own process for its size alone; and
last the read list, every read and how it ended. The dumps of one
`dnv_tgt` are one JSON file per read, each read under a bound of
`--tgt-timeout` (`DefaultGatherTgtTimeout` by default) over a client of
its own with one connection (`dataplane.md` DP11): the process's info,
its framework subsystems and the config of each, its bdevs and their IO
statistics, its stores and lvols, its NVMe controllers, its NVMe-oF
subsystems and the controllers and the listeners of each, with each
listener's ANA states for a subsystem that reports ANA (a controller
node's host-facing and transfer subsystems, `cnagent.md` CN16 and CN17;
`dnv_tgt` lists none for any other), and the objects of the dnv modules
(`dataplane.md`, Scope and placement). An error answer is kept in
its file and the reads go on; a read that gets no answer ends the reads of
that process, each read it skips in the read list, so that a process that
does not answer, or a socket no process serves, as a role the machine
does not run, costs the gather one bound at most. Every call is a read,
so the gather changes nothing in `dnv_tgt`; the reads are no snapshot, and
an object may change between two of them. Reason: the agents' log records
name what they asked of `dnv_tgt` (`dataplane.md` DP17), and only
the process's own listings and its journal show what it holds and what it
did. The archive is its owner's alone, readable by its owner only,
since it holds the kernel log, which is root's alone on most
distributions: it is written into a directory of its own, which `mktemp`
makes beside its path, and moved to that path, never into it; an `--out`
that names a directory, or a link to one, fails the gather before it reads
anything. It prints the archive's path and a warning that the archive names
hosts, NQNs and addresses; it exits `nodecheck.ExitOk` once the archive is
written and `nodecheck.ExitNotRun` when it could not run or write it, a
`--deadline` or a `--tgt-timeout` not above zero, a flag it cannot parse
or a word given as an argument among them; it logs at Warn (`log.md` R6).
It does not call the gateway: an agent never does (`layout.md`, Dependency
rules).

CM7. **The test build.** `dnv-agent` has two builds from one source, as
`dnv_tgt` has (`dataplane.md` DP9): the product build, with no build tag,
which a node runs and the release ships, and the test build, built with the
tag `dnvtest` as `dnv-agent-test`, which adds each role's test hooks — the
dn role's wrap file (DN49) and the cn role's (`cnagent.md` CN62) — with the flags
and the environment variable that turn them on, and which the lane's suites
run beside the test build of `dnv_tgt`, whose RPCs the hooks call. The
product build has none of them: its roles refuse a hook's flag as unknown,
which a unit test built without the tag asserts, and read no such variable;
the role packages' hook files carry the tag, beside stand-ins of the product
build that do nothing, and the command's hook variables (`dnTestFlags` and
`dnTestApply` for the dn, `cnTestFlags` and `cnTestHooks` for the cn) stay
nil there. Reason: a hook makes a fault on purpose, which a node must never
be able to turn on by a flag or a config file. For the same reason the two
builds take different builds of `dnv_tgt` (`dataplane.md` DP19): the test
build's agents and node check accept either, and the product build's the
product build alone, which `agent.TakesTestBuild` says by the tag.

## The dn role — package `dnagent`

Package `dnagent`, at `agent/dnagent/`, is the dn role: `DnAgentServer`
serves `DiskNodeAgent` for the disk node of one disk, the contract of
`architecture.md`, `service DiskNodeAgent`. In the node's DN-role `dnv_tgt`
it builds the stack of `architecture.md`, Disk node: the disk bdev, the
blk4k adapter over a disk of `DnBlk4kDiskBlockSize` blocks, the DN store, a
side lvol per side, a leg subsystem per exported side, and each pool's fence
on those subsystems. The rules below are how the role meets that contract on
the mechanism above. Every call to `dnv_tgt` runs on the agent's `rootCtx`
under the trace id of the call that asked for it (`opCtx`), never on a gRPC
call's context, so a call the worker cancels never cuts a sequence of calls
in half (`architecture.md`, Common agent rules, Error capture).

### Files

`server.go` holds the options, the server and its state, and the answers
of a starting agent; `startup.go` the startup pass, the checks of the
node's `dnv_tgt`, the data-plane loop with its rebuild, and the store test
loop; `syncup_dn.go` and `syncup_side.go` the two syncups, their gates and
the converges of a disk node and of a side; `disk.go` the disk, its adapter
and `GetDnSize`; `store.go` the DN store, its typed reading and the
listener row; `side.go` the side lvol and its export; `fence.go` the fence;
`sweep.go` the removal of dropped sides, the sweep and the end of fence
records; `listing.go` the names, one pass's listing of `dnv_tgt` and the
attribution; `probe.go` the disk probe and the write cache record (DN50,
DN51); `check.go` the info reads, the check streams and the background
reads; `testhooks.go` the hook of the test build, and
`testhooks_off.go` its stand-in in the product build (DN48, DN49). As for
package `agent`, the file list is a guide; package boundaries are binding.

### The disk and the agents of one process

DN20. **One disk per agent.** A dn agent serves one disk, `--disk`, of one
kind (`--disk-kind`): `DiskKindAio`, a file or a block device that SPDK's
aio bdev opens, or `DiskKindPcie`, an NVMe drive at a PCI address that the
node's `dnv_tgt` drives in user space, which its unit must start with that
address allowed (`dataplane.md` DP6, DP8). `--blk4k` puts the blk4k adapter
between a disk of `DnBlk4kDiskBlockSize` blocks and the store, so that the
store and the sides above it have blocks of `BlockSize`. `ValidateOptions`
refuses, before anything starts, an unknown kind, a `pcie` disk that is no
PCI address (`common.CanonPciAddr`), an empty disk, and a listener with no
address or no port (CM3). The agent reaches its node's DN-role `dnv_tgt` at
`--tgt-socket` (`DefaultTgtSocket` by default).

DN21. **Several disk nodes share one process** (`dataplane.md` DP1, DP3).
Each disk of a machine has a dn agent of its own, with its own gRPC address,
NVMe/TCP listener port and local store (CM2), and all of them share the
machine's one DN-role `dnv_tgt`. Each name an agent makes carries its
cluster and DN ids or lies in its own store, save two: a leg subsystem's NQN
(`LegNqn`), which carries no DN id and is attributed by its namespace, a
side lvol of the agent's store, or, with no namespace, by its only listener,
the agent's own; and a size probe controller (`ProbeCtrlrName`), attributed
by the agent's own PCI address (`dataplane.md` DP21, DP22). Its removals,
its sweep and its fence act only on what its names, its store and its
listener attribute to it (`dataplane.md` DP22; DN32, DN33, DN41), never on
an NQN alone: a sibling's leg subsystem exports an lvol of the sibling's
store and listens on the sibling's port, so no agent takes it for its own,
and the orphan grace leaves a sibling's build in flight alone. The process's
own settings are its unit's (`dataplane.md` DP2): the agent calls no
start-up-only method and changes no process-wide option.

DN22. **Lock mapping** (SH10 to SH13). `SyncupDn`, the startup pass and a
rebuild after a restart of the data plane (DN25) take the node write lock;
`SyncupSide` and a side's background read the node read lock and the side's
object lock; a disk node's background read and a `GetDnSize` of a `pcie`
disk the node read lock alone, the second so that no converge attaches the
disk's controller while a probe controller of the same drive is attached
(DN26); a `GetDnSize` of an `aio` disk, the info reads and the check rounds
none. The fence lock of a pool on the disk node (DN44) is taken inside a
side's object lock by the side's converge and under the node read lock
alone by the pool's fence waiter (DN42); nothing takes a lock inside it. A
read takes no fence lock: the record is replaced whole, and a fence holds
its lock through its host removals, which wait for the hosts' controllers.

### Startup and the node's `dnv_tgt`

DN23. **The startup pass** (`Reconcile`; SH1, SH33). `Prepare` begins the
starting state. The pass first waits for a `dnv_tgt` the agent accepts
(DN24), looking again every `tgtRetryInterval`; meanwhile every reply says
the agent is starting and names what it waits for. It then compares the
process's instance with the one `StoreFileTgtDn` holds (`SeeInstance`), and
under the node write lock lists the local store (SH6), deletes the probe
files and loads every dn and side file (`Store.LoadAtStart`). A dn file
that does not load names no disk node, so the side files of the disk nodes
the agent does not hold are skipped with it, neither loaded nor deleted:
each keeps its revision as a **revision floor**, which the side's next
`SyncupSide` must reach (DN35) and which keeps the side's objects wanted by
the sweep (DN33), since no list the agent holds is known to be newer than
that file; a floor ends when a request of its side is accepted. The pass
then converges every disk node and then every side it holds, as a
`SyncupDn` and a `SyncupSide` do, except that the sweep names every orphan
and removes none (DN33), since the stored lists may be older than the node,
while each disk node's held sides that its stored list does not name are
removed (DN32): a side file is saved only while the disk node's held, and
so saved, list names its pointer, so the side was dropped by an accepted
`SyncupDn` whose removal had not ended. A side whose disk node the agent
does not hold, its node's file absent, waits for its node's next `SyncupDn`.
Every object's
observation is stored; the instance is saved once the whole pass ran under
it (`keepInstance`); the start ends; and the data-plane loop and the store
test loop start (SH27, SH35). The store test writes at the probe path of
the first disk node the agent holds, and tests nothing while it holds none.

DN24. **The `dnv_tgt` the agent trusts** (`dataplane.md` DP19; SH36). The
agent judges its node's process at its start, and again whenever the
instance it reads at the start of a converge or of a background read
(`seeDataPlane`) is not the one it accepted, or it refuses the process it
reached last. While it refuses one, the agent answers as one that starts
(SH33), the details naming the refusal, with its start time unchanged, and
the data-plane loop looks again every `tgtRetryInterval`; a refusal is
logged once, and so is the process accepted again. A converge or a read that
meets a process the agent refuses, or one the check could not judge, ends
there, before any other call to that process: a syncup answers
`ReplyCodeStarting` with the reason and stores no observation, the request
it saved staying the desired state; a read stores nothing; and a pass over
every object, the startup pass or a rebuild, stops and is run again in full
by the data-plane loop once a process is accepted (DN25 says when a rebuild
is not). A process that does not answer `dnv_tgt_get_info` at the start of a
converge is not judged: the converge goes on, its calls fail and its rows
say so, with no `data_plane` in the info. A disk node's info carries the
accepted process's `data_plane` (`DataPlaneInfoOf`).

DN25. **A data-plane restart** (`architecture.md`, A data-plane restart;
`dataplane.md` DP20). Another instance of a process the agent accepts is a
restart of the data plane: from then on every stamp says so
(`Startup.MarkRestarted`), and the data-plane loop builds every object again
from the local store (`rebuild`): it marks the node and cancels every read
(SH30), takes the node write lock, judges the process again, and runs the
startup pass's converge of every disk node and every side (DN23), saving the
new instance once that pass ran under it. A rebuild whose own judgement
refuses the process, or cannot judge it, ends there, and nothing runs it
again (Known limits). So the disk bdev and the adapter are made again, the
store is loaded, the exports of the provisioned sides are made again, and
each pool's leg subsystems admit only the host of its confirmed fence record
(DN43); an unconfirmed record resumes its fence, which a new process gives
no old controller to wait for. The worker drives nothing for it.

### `GetDnSize`

DN26. `GetDnSize` answers the disk's size in bytes and the host name
(SH34); gRPC's Unavailable while the agent starts, and gRPC's Internal for
a read that failed and for a disk whose block size the agent refuses
(DN28), so that no disk node is created on it. An `aio` disk's size comes
from the OS, with no call to `dnv_tgt`: a block device's size and logical
block size from sysfs by its device number (`Cmd.DiskSizes`), a regular
file's size by `stat`, and any other path is an error. A `pcie` disk's
comes from its namespace (`pcieDiskNsid`) through a controller of the
drive's PCI address that is attached already, the disk node's own or
another's, else through a probe controller (`ProbeCtrlrName`;
`dataplane.md` DP21) attached, read and detached at once; a namespace whose
block size the agent refuses is refused, and a probe whose detach fails is
logged and left to the sweep (DN33). The request's ids serve the logs
alone.

### `SyncupDn`

DN27. **Gates, save and the converge's order.** A `SyncupDn` is gated by
the revision (SH8) and by its conf, refused when its extent size is zero
(`agent.ValidateExtentSize`, SH9), saved (SH5), and marks and cancels as
SH30 says (`beginDnSyncup`); the lock entries of the pointers that left the
list since the held request, of sides the agent does not hold, are dropped
(`dropLeftPointerLocks`, SH5). Its converge, and a disk node's read, then
take in order: the data plane (DN24); the local store row (SH35); the
listener row (DN31); one listing of the node's `dnv_tgt` (`bdev_get_bdevs`,
`bdev_lvol_get_lvstores`, the lvols of the disk node's store when it is
listed, `nvmf_get_subsystems`), so that a pass with nothing to do sends
reads alone; the disk (DN28), whose step probes the disk in a read (DN50);
the store (DN29); and, in a converge, the removal of dropped sides (DN32),
the sweep (DN33) and the end of fence records (DN34). A failed step stops only what depends on it. A stored
request whose extent size is zero, which only a file written by hand
carries, errs the DN store row and converges and sweeps nothing of the disk
node (`architecture.md`, Common agent rules, Conf gate).

DN28. **The disk** (`architecture.md`, Disk node). An absent disk bdev
(`DiskName`) is made: for an `aio` disk `bdev_aio_create` with the block
size the agent runs with, `BlockSize`, or `DnBlk4kDiskBlockSize` under
`--blk4k`, and `fallocate` for a regular file alone, so that an unmap
punches a hole in the image file; a block device's logical block size is
read first, and a refused one makes nothing. For a `pcie` disk
`bdev_nvme_attach_controller` of its PCI address, whose namespace bdev
(`NvmeNsBdevName`) is the disk. A listed disk bdev is the agent's only as an
aio bdev over the `--disk` path, or an NVMe namespace on the `--disk`
address, with the block size the agent runs with: a disk of any other block
size is refused, the text naming `--blk4k` where it would fit. Under
`--blk4k` an absent adapter (`DiskAdapterName`) is made over the disk bdev
(`dnv_blk4k_create`), and a listed one is held to it: its base, blocks of
`BlockSize`, the disk's size. A problem is the `disk_info` row's error, and
no store is looked for, loaded or made in that pass. A read then probes the
disk bdev (DN50), whose failure errs the row alone. The drive's volatile
write cache is read by the node check (CM5) and logged by the agent
(DN51), which refuses no drive for it; nothing checks that the drive writes
a 4096-byte block whole (`architecture.md`, Known limits).

DN29. **The store is never made over what may be one** (`architecture.md`,
Disk node; [D21]). The store base is the disk bdev, or the adapter under
`--blk4k`, or the test hook's error bdev over either (DN49). A store
`dnv_tgt` lists on the base is adopted when it bears the disk node's name
(`DnStoreName`) and has the extent as its cluster; a store of another name
is an error and is never formatted over, one of another cluster size is an
error, and so is the disk node's store listed on another bdev. With none
listed, the agent loads one (`bdev_lvol_load_lvstore`, timed by
`StoreLoadTimeout` of the metadata pages a store of the disk's size is
created with), and a load that finds a store of another name is an error.
A load that answers EILSEQ, "no valid store", which a damaged super block,
a super block whose layout cannot be used or a mask of used pages, clusters
or blob ids that does not fit it gives too, or a store whose create never
completed, licenses a create only while the request's `formatted` is false;
once it is true that answer is an error and nothing is created. Any other
answer is an error, and so is a disk of fewer extents than a store needs. Local files license nothing: a side or a fence file may predate a
first create that failed. The create (`bdev_lvol_create_lvstore`) names the
store, takes the extent as its cluster, clears nothing (`ClearMethodNone`)
and sizes the metadata by a ratio of pages per hundred clusters
(`storeMdRatio`): the smallest whole ratio that gives pages for each side
the store can hold (`MaxSideCntPerDn` at most, never more than its
clusters), for its extent pages and for its masks, so that the metadata
fits in the disk's first extent, which holds no side (`architecture.md`,
Size → extents), and a dirty load reads few pages. The DN store row
(`lvstore_info`) says what the step did; an accepted store's row is OK,
beside the store's typed reading (`lvstore`, a `StoreInfo` whose metadata
region size is zero, a DN store having no region of its own) and the
`disk_counts`, one cluster being one extent (`architecture.md`, Live-state
reporting). Reason: a dirty load reads every metadata page, and a store
sized for the most sides it may hold reads few, where a whole extent of
pages would be read at every such load.

DN30. **A store the converge did not accept proves nothing.** While the disk
node's store is not accepted — refused, not loaded, or on a disk the pass
refused — its lvols count as a listing that did not answer: the removal of
a dropped side fails and keeps the side (DN32), the sweep removes no leg
subsystem and no side lvol and names neither (DN33), every fence record
stays (DN34), and a side's converge makes and adopts no lvol, its row
naming the store (DN36). Reason: a store on another bdev, or of another
cluster size, is not the disk node's, and a removal over its lvols would act
on another store's; a store not loaded lists no lvol, which is also the
shape of "no side left".

DN31. **The listener.** The agent's NVMe/TCP listener, from its transport
flags (CM2), is the one address every leg subsystem of the disk node
listens at. The `listener_info` row is an error when the transport is not
TCP (`NvmeTrTypeTcp`), or when the request's `nvme_tr_conf`, the address
the record gives the cntlrs to dial, differs from it; the subsystems listen
at the agent's own address either way.

DN32. **A dropped side goes at once.** A held side whose pointer the held
`SyncupDn` does not list is removed in that request's converge, and in the
startup pass's and a rebuild's (DN23): its leg subsystem, its own or one of
its leg's NQN with no namespace and no listener that its export began, then
the test wrappers over its lvol (DN49), then its lvol, only once no
subsystem exports it, then its file (`Store.Remove`), its state and its
lock entry, and, once the agent holds no side of the pool, the pool's fence
state, its waiter and its fence lock entry. A step that fails keeps the
side, and so do a listing that did not answer and a store the converge did
not accept (DN30): the reply names it (SH31), so the worker sends the
`SyncupDn` again, and a read names a held side whose pointer has left the
list. Reason: the side's request names exactly its two objects, so their
removal needs neither the sweep's attribution nor its grace, and the held
side keeps the removal owed where a restart finds it again (SH7).

DN33. **The sweep** (`architecture.md`, Teardown by sweep). A `SyncupDn`'s
converge removes each orphan past its grace; the startup pass, a rebuild and
every background read only name them (`sweepReport`). The orphans are a leg
subsystem of the cluster attributed to the disk node (`ownLeg`: its
namespace is a side lvol of the node's store, or with none its only listener
is the agent's) and a side lvol of the node's store, each one that no wanted
side names, and for a `pcie` disk a probe controller of the agent's own PCI
address (DN26), judged on the bdev listing alone. The wanted sides are the
held side requests, the pointers of the held `SyncupDn` — a side whose
request is not held yet, as after a lost local store, is adopted by its
`SyncupSide` and must not be swept before that comes — and the sides that
hold a revision floor (DN23). Leg subsystems go before side lvols, and a
side lvol that a subsystem still exports stays. Each orphan waits
`OrphanGrace` from the first time this process listed it, on the monotonic
clock, so an agent restart restarts every grace; a pass forgets the
sightings of a kind only when it judged that kind. A listing that did not
answer removes nothing and is named; a store the converge did not accept
removes nothing and names nothing, its row saying why (DN30); what is left
is named in the reply's code (`agent.LeftoverReply`). An object of another
disk node, and a name that does not decode exactly, is never touched.

DN34. **A fence record goes with its pool.** A `SyncupDn`'s converge
deletes the fence record of each pool of which nothing is left on the disk
node — no held side, no leg subsystem and no side lvol of the pool — and
drops the pool's fence state and lock entry with it. A listing that did not
answer, or a store the converge did not accept, keeps every record. A pool
at `SP_LEVEL_DISABLE` keeps its side lvols, and so its record. A record
that does not load is kept: the converge reads its pool and its node from
the record (`dropStaleFences`).

### `SyncupSide`

DN35. **Gates, save and the converge's order.** A `SyncupSide` is refused as
unknown unless the held `SyncupDn` of its disk node lists its pointer, which
is judged under the node read lock alone for a side the agent does not hold,
so that a refused request leaves no lock entry (Concurrency — `locks.go`);
its revision is gated against the held request's, or for a side the agent
does not hold against its revision floor (DN23); and its conf must be one
the worker writes: `ext_cnt` above zero, a side whose bytes a 64-bit size
holds, a disk node with an extent size, and, where it carries a fence, one
of the pool's term and its primary's host NQN of that term
(`agent.ValidateSideFence`; `architecture.md`, Common agent rules, Conf
gate). It marks and cancels as SH30 says (`beginSideSyncup`). Then the
request is saved (SH5), becomes the side's desired state and ends its floor,
and the side converges: the data plane (DN24), one listing, the side lvol
(DN36), its export (DN37) and its pool's fence (DN38 to DN46). A side of a
disk node the agent does not hold, or a stored conf the worker cannot have
written, errs the side's rows and changes nothing.

DN36. **The side lvol** (`architecture.md`, Disk node). A side lvol is made
or adopted only in the disk node's own store: listed under its name, with
the extent as its cluster, on the store base (DN29); otherwise the
`side_info` row is an error naming the store and the step makes nothing. An
absent lvol (`SideLvolName`) is made only while the request says the side is
not provisioned, thick: `bdev_lvol_create` of `ext_cnt` extents,
`ClearMethodNone`. For a provisioned side an absent lvol is the `side_info`
error `sideLvolMissing`, never made again, and its export waits (DN37).
Reason: the worker sets `provisioned` only from `ready` (`architecture.md`,
Side provisioning protocol), so the lost lvol held the group's bytes, and an
lvol made in its place would pass an empty leg for the one that bore them.
The row stays until the side leaves its disk node's request or an lvol of its
name is listed, which this rule then judges. A listed one is adopted when it
is thick, no snapshot or clone, not degraded and exactly of that size; any
other shape is an error and is left as it is. A side is never resized, and
nothing on it is zeroed. A standing lvol makes the side `ready`
(`SideInfo.ready`). The
converge's verdict names a listing that did not answer, a create that
failed and an lvol made but not listed (SH31).

DN37. **The export.** A side is exported only while it is provisioned and
its pool's level is below `SP_LEVEL_NO_SIDE`: its leg subsystem (`LegNqn`)
is made (`nvmf_create_subsystem` with the leg's serial, `NvmeSerial`, the
model `NvmeModel`, one namespace at most and the controller ids of
`DnLegCntlidSlot`, admitting no host but those it is given), its namespace
added (`nvmf_subsystem_add_ns`: the side's lvol, or its test wrapper
(DN49), at the nsid `legNsid`, with the leg's `DnNsIdentity`) and its
listener added at the agent's address (`nvmf_subsystem_add_listener`); its
hosts are the fence's alone (DN41, DN43). A listed subsystem of the leg's
NQN is held to the leg's identity — serial, model, controller ids,
`allow_any_host`, one namespace of that nsid, bdev and identity — and one of
another identity is the export row's error and is never changed, nor is
the pool's fence run while it stands (DN40); one that serves another disk
node is left alone. A side not to export has its own subsystem deleted
(`nvmf_delete_subsystem`), and its export row reads
`RES_STATUS_PROVISIONING` while the side is not provisioned and
`RES_STATUS_MISSING` with `RES_REASON_SP_LEVEL` at the levels that hold it
back; a side whose lvol does not stand reads `RES_STATUS_PENDING`. The
converge's verdict names a call of the export that failed (SH31).

### The fence

DN38. **The wanted fence and the decisions** (`architecture.md`, Failover,
sides). The fence of a pool on the disk node is the one of the highest term
among the held requests of the pool's sides on the node, and it applies to
every one of them (`wantedFence`); two hosts at one term, which the worker
never sends, give the record's host when it is one of them, else the first
in order. It is judged against the pool's fence record (`PoolFence`, at
`LocalFencePath`; `decideFence`): a term below the record's is refused, and
so is the record's term with another host; the record's term and host hold
when the record is confirmed (DN43) and resume when it is not (DN41); a
higher term, or no record, is a new fence. A refusal is the export row's
error and stays on the row, in the reads too, until a fence the record takes
comes. It leaves the record as it is, and the record's own fence goes on in
that pass as if no fence were asked: a confirmed record is held (DN43), and
an unconfirmed one has its removals and its poll run again (DN41) and is
never confirmed, since its end goes on only while the held requests carry
its fence. A pool whose sides carry no fence keeps its record the same way:
a confirmed one is held, and an unconfirmed one is confirmed by no pass
until a request carries its fence again, its wait named in the side's
verdict while no waiter of it runs (DN42), though no converge ends it: the
one verdict that breaks SH31's rule (Known limits).

DN39. **The record before any change.** A new fence writes its record
unconfirmed before any call to `dnv_tgt` that changes something; the
listings come first. A record whose write fails is the fence step's error.
A record that does not load ends the fence step, in a read and in a
converge, with no call and no write of the step: its error names the
record's file, and for bytes that do not decode (`common.ErrProtoDecode`)
it adds that the node admits and removes no host of the pool until a
person moves the file aside; a read that failed for another cause is
tried again by the next pass. No pass takes such a record as absent,
renames it or writes over it (Known limits). Reason: a fence carried out
and then forgotten by a crash would leave its hosts removed and no term to
refuse an older fence with; with the record first, the next pass resumes
it. A record that cannot be read hides the term below which the node
refuses a fence, and no request proves that term.

DN40. **A fence is judged on a whole listing.** The fence lists the node's
subsystems again, since the export step may have made one, and runs only
when every listing of its pass answered: the pool's leg subsystems are told
by their namespaces, which only the bdev and lvol listings attribute, so a
fence judged on part of the node could confirm while an old host stays
admitted on a leg it did not see. Such a pass writes no record, calls
nothing and confirms nothing, and its failure is the side's verdict. A leg
subsystem that exports a side of the disk node under another identity
keeps the fence from running at all, since it is never changed (DN37): a
refusal, the export row's error and never the verdict (DN47); it is
checked again before the host is admitted.

DN41. **Running a fence.** Under the fence lock, a new or resumed fence
takes every host off every leg subsystem of the pool on the disk node
(`nvmf_subsystem_remove_host`, its `timeout_ms` what is left of the call's
`InCallPollBound`, never above `RemoveHostTimeoutMs`): the answer that the
host's controllers were not all gone in time means the host is off the list
and the poll waits for them, and any other internal error leaves the list
unknown, so the subsystem is read again. It then lists each subsystem's
controllers and keeps the fence's own host's as old ones, made before the
removals, since the host cannot connect while it is off the list. It lets
the fence lock go and polls the controllers every `fencePollInterval` until
no controller of another host and none of the old ones remain, at most until
`InCallPollBound` into the call. Once they are gone it takes the fence lock
again and ends the fence (`finishFence`): it reads the record and the held
requests again and goes on only while both still hold the fence's term and
host, unconfirmed; it lists the node again, whole, waits also for the leg
subsystems it did not know, checks their controllers and their identities,
and takes off any other host it finds there, one that may have connected
since the removals, admitting none in that pass, so that the poll sees that
host's controllers gone first; otherwise it admits the fence's host on each
leg subsystem that lacks it (`nvmf_subsystem_add_host`) and writes the
record confirmed. **A fence never confirms on a timeout:** a poll that ends
at its bound leaves the export rows `RES_STATUS_PENDING` and hands the rest
to the pool's waiter (DN42).

DN42. **The waiter** (`architecture.md`, Common agent rules, Waits inside a
converge). A fence whose poll ended at the in-call bound starts the
background waiter of its pool on the disk node, at most one: a waiter of the
same term and host goes on, and one of an older fence is ended first. The
waiter polls up to `BackgroundPollBound` from the fence's start in this
process — the write of its record, or the first resume that found it
unconfirmed — so an agent restart restarts the bound, and so does a resume
while no waiter runs. Once the controllers are gone it takes the node read
lock and the fence lock and ends the fence as the call does (DN41),
confirming only while the record and the held requests still hold its term
and host. At its bound it ends without writing; the export rows stay
pending, and the next `SyncupSide` resumes the fence. A side's verdict is
clean while a waiter of the very fence its record holds runs, the worker
reading the pending row as "not yet" (`dnv-worker.md` HL2); with none, the
verdict names the fence (SH31), so that the worker sends the `SyncupSide`
again, which resumes it. The removal of the pool's last held side, and the
deletion of its record, end the waiter (DN32, DN34). The poll inside the
call (DN41) holds what its `SyncupSide` took, the side's object lock and the
node read lock (DN22), up to `InCallPollBound`, and each further
`SyncupSide` of the pool polls again, also while a waiter of that fence
runs; the waiter holds neither lock while it polls (Known limits).

DN43. **A confirmed fence holds.** A confirmed record is held on every
pass: any other host is taken off the pool's leg subsystems, each removal
waiting no later than the call's in-call bound, and the record's host is
admitted where it is missing, once no controller of another host is listed
on that subsystem. A removal whose controllers outlive its wait leaves them
listed: where the host is still to be admitted the step waits, its row
pending and its verdict naming it, since no waiter goes on with it; where
the host is admitted already, the removal is all a pass does. After a
restart of `dnv_tgt` this is how the exports come back admitting only the
stored confirmed host (DN25).

DN44. **The fence lock.** One lock per pool on the disk node (`poolKey`),
an entry of the lock set, taken after the side's object lock and before any
fence call or record write, and let go for every wait: the poll inside the
call and the waiter's (DN22). The end of a wait takes it again and reads the
record and the held requests again before it admits the host, so two
`SyncupSide` calls of one pool on one disk node — a pool's groups can place
several sides there — never run the fence's calls at once, and the second
finds the record resumed or confirmed. The entry and the pool's fence state
are dropped under the node write lock, with the pool's last held side
(DN32) or its record (DN34).

DN45. **A fence with no record.** A disk node that holds no record of a
pool, as a new pool's or one that lost its local store, takes the fence its
requests carry as confirmed, writing the record confirmed at once, when no
leg subsystem of the pool on the node lists another host and none has a
controller at all, not even of the fence's own host; a listing that did not
answer does not qualify. Otherwise the fence is new (DN41), its own host
included: a primary still connected to the pool's legs on the node, as
after a loss of the local store while `dnv_tgt` kept running, is taken off
them and admitted again once its controllers are gone, since the agent
cannot tell a lost record from a new pool and a connected host taken as
confirmed would weaken the fence. Known limits says what this costs.

DN46. **The fence in the reports.** Every side of a pool reports the pool's
record as its typed fence (`SideInfo.fence`, a `FenceInfo`: term, host,
confirmed), which the worker's fence round reads (`dnv-worker.md` RW24),
and its export row says what the fence did and what it waits for.

### Reads and verdicts

DN47. **What a read judges** (SH28, SH29, SH31). A background read of a
disk node or of a side runs its converge's pass with nothing changed: the
same listing and judgements, no call that changes anything, no fence lock,
and the sweep naming every orphan (DN33); a disk node's read also writes the
store's probe file while the store refuses writes (SH35). Besides the
sweep's leftovers, a disk node's read names each row it finds
`RES_STATUS_MISSING` (the disk bdev not made, the store not loaded) and each
held side whose pointer has left the node's list. A disk node's read also
probes its disk (DN50); a failed probe errs the disk row alone and is never
named, since a re-sent syncup does not cure a disk. A side's read names each
row it finds missing for a reason other than the level — the lvol of a side
not yet provisioned not made; the leg subsystem, its namespace or its
listener not made; the fence's host
not the one host admitted — a listed subsystem of a side not to export, a
fence no converge has begun (its record absent, or of a lower term) and an
unconfirmed fence with no waiter. A side's converge names its failed lvol
and export steps, its fence's failure and a fence wait with no waiter
(DN36, DN37, DN42, DN43); refusals — of the store, of a subsystem's
identity, of a fence, and the absent lvol of a provisioned side
(`sideLvolMissing`) — are rows alone, since a re-sent syncup would not cure
them. A disk node's converge names only its removals and its sweep (DN32,
DN33): the read after it names the rest. A `GetDnInfo` with `read_io_stats`
reads the disk bdev's counters at the call (`bdev_get_iostat`), holding no
lock (SH28): every counter the answer carries for the bdev — the bytes and
operations of each kind, copies among them, each kind's latency sum, maximum
and minimum, and its failed IOs by status — through `ReadBdevIoStat`, which
both roles' inspects share, so that a read that fails, or an answer that
does not list the bdev, carries its error and no counter, never zeros.

DN50. **The disk probe** (`probeDisk`). A disk node's read, once its disk
passes DN28, reads one block of the disk bdev through `dnv_tgt`
(`DnvTgtProbeBdev`, block 0, `DnDiskProbeTimeoutMs`; `dataplane.md` DP28):
the aio bdev, or a `pcie` drive's namespace bdev, never the blk4k adapter
nor the test hook's error bdev over the store base (DN49). It probes at most
once per `DnDiskProbeInterval` for each disk, and a converge never probes:
both answer the last verdict (`diskProbe`), kept with the instance of
`dnv_tgt` that answered it, so that a verdict of another instance counts as
none, and a disk bdev a converge makes starts with none. A probe that
succeeds stores a success. Three errors keep the verdict: busy with an
earlier probe read, the process shutting down, and the read pass
cancelled. One with no answer (`IsNoAnswer`) errs the row for that pass
alone and stores nothing, so that the next read probes again. Any other
error stores its error, among them a failed read, a read that did not end
within its timeout, no such bdev, a refused parameter, no such method in a
`dnv_tgt` without it, a process with no memory for the read, and another
errno of the open or the submit (DP28). A stored failure makes the
`disk_info` row `RES_STATUS_ERROR`, its text `probe: `, the probe's error
and the disk's own text, in reads and converges alike, until a probe
succeeds; the row is written once in a pass. The DN store row, the counts, the
lvols, the removals and the sweep are judged as before: the probe's errors
are verdicts of the disk row alone and license no create and no removal
(`architecture.md`, Common agent rules). The worker's rule for a disk node's
rows then gives the node a health epoch, so that it gets no new leg. A
change of the verdict is a record: `dn disk probe failed` when a failure
follows no verdict or a success, `dn disk probe recovered` when a success
follows a failure (`log.md`, The data plane). The probe is sent by a read
alone, under the node read lock, so it never runs beside a disk node's
converge, which alone loads or makes the store and holds the node write lock
(SH10). A side's converge (SH11) can run beside it. A probe whose read pass
is cancelled can still have its read in `dnv_tgt` beside a disk node's
converge, past its timeout when the disk does not answer (DP28): a
read-only open with no claim and one block of IO, which neither a load nor
a create conflicts with. Reason: no other pass reads the
disk, and an idle disk node sends no IO, so a disk whose reads fail would
keep its store listed from memory and its node allocatable.

DN51. **The write cache record.** A dn agent logs once in its process that
its disk reports a volatile write cache (`log.md`, Agent start): at its
start for an `aio` block device whose queue reads `agent.WriteCacheBack`
(`Cmd.WriteCache`), and at its first successful probe of a `pcie` drive
whose probe answers `WriteCache` (DN50). An `aio` block device whose read
fails logs that; a file, and a path that is not there, log nothing. The
agent refuses no drive for it and changes no row and no reply: dnv sends no
flush (`architecture.md`, The write cache), and the node check is the gate
(CM5).

### The test hook

DN48. **The product build builds no fault.** The role's test hook lives in
the test build alone (CM7): the product build (`testhooks_off.go`) reads no
wrap file, makes no wrapper, exports every side as it is, and attributes no
wrapper's name to the agent.

DN49. **The wrap file.** In the test build, `--test-wrap-file` names a JSON
map that the agent reads at the start of every converge: a side's alias
(`SideAlias`) to the kind error or delay, and the key disk to the kind
error. An absent file holds no entry; one that does not read or decode is
logged, and the converge keeps the entries it read last. Before a side's
export, the converge makes the side's wrapper over its lvol where it is
absent, an error bdev (`bdev_error_create`) or a delay bdev of every latency
zero (`bdev_delay_create`), and exports the wrapper in place of the lvol
(`dataplane.md` DP21); before the side's lvol goes, its wrappers go
(`bdev_error_delete`, `bdev_delay_delete`). The disk's entry puts an error
bdev over the store base, on which the store is looked for, loaded and
made; once made it stays the store's base, whatever the file says later. A
wrapper is made again after a restart of `dnv_tgt`, once the store has
loaded. The test drives the faults through the test build's own calls of
`dnv_tgt` (`bdev_error_inject_error`, `bdev_delay_update_latency`). The
wrappers' names are the agent's in the test build: its export adopts them,
and its removal and its sweep take them with their sides.

## Integration test plan

The dn role's unit tests run on the fake `dnv_tgt` (`dataplane.md` DP24):
every rule above, the crash walks that end the process before and after
each mutating call of a pass and start it again over the same local store
and node, and the comparison with the fake agent (`dnv-worker.md`,
Integration test plan). They converge one side more than `MaxSideCntPerDn`
on the fake, each side of a pool of its own, since the agent bounds no
count, and meet the subsystem cap of the process the disk node shares: the
export past it is an error row, every other side stays exported, and the
side exports once an id is free and its request comes again. The node
check's and the gather's unit tests run on a node made of the install
kit's own settings files and start-up configs, with a fake `dnv_tgt` of
each role on its socket, and hold both tools to calling reads alone (CM5,
CM6). What they cannot show runs on the lane:

**The lane smoke.** `integtest/dn_smoke.sh`, a run of the runner
(`layout.md`, Directory tree, The runner) against the lane through
`integtest/lanelib.sh` (`dataplane.md` DP26), drives one DN-role
`dnv_tgt` of the test build, started with its role config as its unit
starts it, and two dn agents of the test build beside it, each on an image
file of its own, through `integtest/dnagentctl`, with the lane's kernel
NVMe/TCP host in the place of the cntlr the pool's fence admits; a third
agent, on an image of its own with a store and no side, serves its probe
stage alone, so that no export meets its fault. It shows,
on the real process: two agents sharing one process, each touching only its
own objects (DN21), both reading the test build in its `data_plane`, which
the agents of the test build accept (SH36); a store made on a disk the request calls unformatted and
adopted after (DN29); a side's lvol and its export, which admits the fence's
host alone, so that the kernel host connects with that host NQN and another
cntlr's is refused (DN36, DN37, DN41); data written through the export and
read back whole; an agent killed and started again while IO runs, whose
startup pass sends no mutating call and sees no restart of the data plane,
while the IO goes on (DN23); `dnv_tgt` killed and started again, after which
the agents report the restart, the store loads, the exports come back
admitting the stored host alone and the kernel host reads the data back
(DN25, DN43); the log level's signals (`log.md` R13); the third agent's
disk probe, whose image cut below one block fails the read of its first
block while SPDK's aio module keeps the bdev, so that the disk row reads an
error from the probe while the DN store row stays OK and the agent sends no
mutating call, and reads OK again once the image is grown back with its
content, each change of the verdict a record (DN50); and a teardown by a
`SyncupDn` with no side that removes every subsystem, lvol, side file and
fence record (DN32, DN34), after which no dnv object, SPDK process or
hugepage is left. The pauses it measures, the IO's across an agent restart
and each leg's across a restart of `dnv_tgt`, are logged and never judged.
The smoke runs the debug variant's test builds; a pause it logs is that
variant's (`dataplane.md` DP9).

**The node check on the lane.** `integtest/nodecheck_lane.sh`, a run of
the runner (`layout.md`, Directory tree, The runner) against the lane
through `integtest/lanelib.sh`, runs `check dn`, on an
image file of kind `aio`, and `check cn` (CM5) as root against each role's
`dnv_tgt` of the release's product build, started as its unit starts it
(`dataplane.md` DP6) with the install kit's settings files and start-up
configs as they ship, once the node preparation has set the pool
`node.env` asks (`dataplane.md` DP8). With the files of both roles, as a
machine of both roles holds them, and with those of each role alone, every
row passes but the disk write cache row of the image file, which warns and
which the suite explains by the lane, the `dnv_tgt process` row naming the
product build. With both processes stopped and the pool given back, both
checks fail, the hugepages row on the empty pool. On a loop device of
4096-byte sectors over a second image, the disk write cache row follows
what the device's queue reports, which the suite reads itself: a
write-back cache fails the check and passes it with a warning under
`--ignore-write-cache`, a write-through one passes both. After it no SPDK
process, loop device or hugepage is left.

## Known limits

* **The disk probe sees that the disk answers, not what it holds** (DN50).
  It reads one block of the disk bdev, at most once per
  `DnDiskProbeInterval`: it does not see blocks a tool overwrote from
  outside while they still read, which show only when the store is next
  loaded; an image file removed or replaced while `dnv_tgt` holds it open,
  which `dnv_tgt` still reads through its open file; bad blocks elsewhere
  on the disk; a disk that fails writes alone; or a disk that answers within
  the probe's timeout, however slowly. A disk whose probe fails at times
  flips the row at each change, at most once per interval, with no
  hysteresis. A suite that empties or replaces a disk node's image under a
  running `dnv_tgt` reads that node unhealthy.
* **A disk node that lost its local store takes a fence with no stored
  term** (DN45). Its fence records went with the store, so after a restart
  of its `dnv_tgt` it holds no term for the pool, and it takes the fence its
  syncup carries as confirmed once the pool's leg subsystems on the node
  show no controller and no other host, with no host to remove (DN25). Until
  it stores that fence it has no term to refuse a lower one with, so a fence
  of an older term, from a worker that still drives the pool with an older
  load, is taken as well, and its host is admitted until a fence of a higher
  term comes. When its `dnv_tgt` kept running and the pool's primary is
  still connected, the fence is new instead (DN45): the primary, unchanged,
  is taken off the pool's leg subsystems on the node and admitted again once
  its controllers are gone, so it loses those legs until it reconnects and
  its mirrors catch them up; a group with no other healthy leg waits. An
  etcd restore, which deletes every agent's local files while each node's
  `dnv_tgt` keeps running, does this on every disk node within one fence
  round for every pool whose term did not move since the backup.
* **A fence record that does not decode stops the pool's fence on the
  node** (DN39). The agent admits no host to the pool's leg subsystems on
  the node and removes none, begins and confirms no fence, and keeps the
  file; the export row of each side of the pool on the node names the file
  and the step by hand, and the side's verdict names the fence, so the
  worker sends the side's `SyncupSide` again every round, with the same
  answer. A new primary gets none of those legs, and a group whose newest
  record calls such a leg healthy waits for it. Each fence round of the
  pool waits its whole bound for those sides, which answer and never
  confirm (`dnv-worker.md` RW24). Once the pool's last side leaves the
  node the converge keeps the file, which it cannot read (DN34), and a
  later side of the pool there stops the same way. No pass may take the
  record as absent: any path that admits a host without it could admit an
  older term's host. The step is a person's: confirm the pool's term, then
  move the file aside, which makes the next pass take the fence anew and
  costs a connected primary its legs on the node for a moment (DN45).
* **A fence that waits holds the node read lock for its poll** (DN42). A
  fence whose old controllers do not go, as with IO stuck on the disk,
  polls inside each `SyncupSide` of the pool for up to `InCallPollBound`
  while that call holds the side's object lock and the node read lock. A
  `SyncupDn` that arrives meanwhile waits for the node write lock, and Go's
  read-write lock then holds every later `SyncupSide` and every background
  read of the agent behind it. After a restart the startup pass
  (`convergeAll`) runs that poll once for each side of such a pool under
  the node write lock, and the agent answers starting throughout. The bound
  and the locks stay: the fence's safety rests on the order of its listings
  and its calls.
* **Every side read lists the whole `dnv_tgt`** (DN35). Each read and each
  converge of a side lists the whole process (`list`: `bdev_get_bdevs` and
  `nvmf_get_subsystems` with no filter and the store's two listings), and a
  fence lists the subsystems again (DN40). Each check round of each side
  starts one read (`refreshSide`), and the startup pass lists once for each
  side under the node write lock (`convergeAll`). All disk node agents of a
  machine share one `dnv_tgt`, whose shipped mask is one core, so one round
  costs the sides of the agent times the objects of the machine, written by
  the app thread on the core that also serves the legs' IO: on a machine of
  many legs the reads outlast their round, the side reports age, and leg IO
  waits behind the listings. No listing is shared or cached, since the
  agent's creates and removals rest on a whole listing of their own pass.
  The cost is read from the code, not measured.
* **A disk above about a hundred TiB at the smallest extent size loses
  its last extent** (DN29). The store's metadata ratio is a whole number of
  pages per hundred clusters, one at least (`storeMdRatio`), and past about
  1.6 million clusters that least ratio gives more metadata than one
  extent of the smallest size holds: the metadata passes the first extent,
  the store holds one data cluster fewer than `common.DnTotalExtCnt` counts
  and the disk node's record carries, and the allocation of the node's
  last extent fails. The agent reports the store's true count; nothing
  corrects the record. At the default extent size no disk reaches it.
* **A side behind a refused fence shows a fresh error row every pass**
  (DN37, DN38). For a side not yet exported in a pool whose fence the node
  refuses, the export step writes its own status and the export row
  (`exportRow`) then writes the fence's refusal over it in the same pass,
  so the row's status changes twice a pass and its epoch, which the status
  read gives as the row's age, is always the current time.
* **The node check's IOMMU line reads ok for a drive that shares its group
  with a device on a kernel driver** (CM5). vfio opens an IOMMU group only
  when every device of it is bound to vfio-pci or to no driver, and the
  line lists the drive's group fellows at level ok: the node preparation
  binds the drive, the check passes, and `dnv_tgt` cannot open the drive,
  which the disk node's disk row then reports.
* **A rebuild cut at its own judgement is not run again** (DN25). A
  rebuild clears its mark before it judges the process. When that
  judgement cannot judge the process, or refuses the instance just
  accepted, the rebuild ends with nothing built, and nothing marks it
  again: only an instance other than the accepted one marks a rebuild, and
  the process is still the accepted one. The disk node's and the sides'
  objects then come back one by one, through the syncups the worker sends
  again for the rows the reads name missing (DN47), and the instance is
  saved only by the agent's next start, whose startup pass builds every
  object again.
* **A pool with no fence re-runs its unconfirmed record** (DN38). While the
  worker sends no fence, the pool having no primary with a term
  (`dnv-worker.md` RW15), an unconfirmed record has its removals and its
  poll run on every converge of a side of the pool and is never confirmed,
  and each side's verdict names the wait whenever no waiter of it runs, so
  the worker sends the side's `SyncupSide` again every round until a fence
  comes.
* While a node's store disk refuses writes, full or read-only, every
  request the gates admit is refused for its failed save (SH5), so every
  change of that node's desired state stalls until a save holds again: a
  failover's fence or new term, a repair's or a migration's leg and a
  removal, such as a pool delete's, stall with it, and so does every
  re-converge a syncup at the held revision would bring; only what no
  syncup brings still runs, the background work of SH27 and a restart's
  reconcile. The worker sends each refused change again every round, with
  no backoff (SH5), each a failed save and no converge; each such syncup
  waits for the reads in flight rather than cancel them (SH30). A rejection
  neither sets nor clears a health epoch (`dnv-worker.md` HL1); the node's
  store row does (SH35), from the first save the disk refuses. On a CN, the
  rounds of an enabled primary whose agent so refuses a `SyncupCntlr` newer
  than the request it holds read unhealthy while they answer from the held
  one, so the worker fails it over (`dnv-worker.md` HL9). The fault also
  shows in the logs: the agent's record of each failed save, and the
  worker's record of each rejection, on each round that re-sends the refused
  request (`dnv-worker.md` RW5).
* A node whose store disk fills, or turns read-only, while nothing is saved
  reads healthy until its store test is refused: the store row reads the
  saves and the tests, and each role's store test marks the node within
  `DnStoreTestInterval` and the time its next read takes to reach the
  worker, after a restart too (SH35). A request whose save is refused in
  that time waits on the node until the disk takes writes again. A store
  with room for small saves only can read OK while a larger request is
  refused: a smaller save that holds clears the refusal, and the row reads
  ERROR again only once the larger request's next re-send is refused. A
  restart forgets the refusal, so the row reads OK until a save of the new
  process, or its store test, is refused.
