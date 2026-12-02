# dnagent.md — `dnv-agent` and the dn role

This document owns the `dnv-agent` binary: the mechanism package `agent`
both roles share (bootstrap and lifecycle, the local store, the revision and
conf gates, the lock hierarchy, `ResInfo` tracking, the dm, nvmet and
nvme-host wrappers, the bitmap-chunk store, the check-stream rules and the
observations), the `cmd/dnv-agent` command with its node check and gather
(package `nodecheck`), and the dn role, package
`dnagent`, which serves
`DiskNodeAgent`: the startup reconcile, `SyncupDn` with the on-disk format,
side provisioning and zeroing, the per-CN exports and the sweep, `SyncupSide`
with the migration source and destination roles and the fence, bitmap
pushes, the info and check handlers, and probing. `cnagent.md` adds the cn
role to the same mechanism and command and does not restate them. This
document leans on `log.md`, `osclient.md` and `grpc.md` for the rules it
builds on (one record per operation at its log level, `OsClient`-only OS access,
trace-id propagation and the four shared interceptors), on `schema.proto` for the
service and its messages, and on `architecture.md` for the disk-node device
stack, the names, the agent local-store paths, the common agent rules, the
migration procedure, the levels, the cntlid slots and the decisions [D4],
[D12], [D13], [D14] and [D15].

## Scope and placement

| package | path | role | may import (`layout.md`, Dependency rules) |
|---|---|---|---|
| `agent` | `agent/` | shared dn/cn **mechanism**: bootstrap, local store, revision gate, locks, `ResInfo` tracking, OS wrappers, bitmap store, check-loop rules, observations | `common`, `pb` |
| `dnagent` | `agent/dnagent/` | dn **policy**: the `DiskNodeAgent` service — which extent allocations, dm tables and nvmet objects to build and when | `common`, `pb`, `agent` |
| `nodecheck` | `agent/nodecheck/` | the node check and the gather (CM5, CM6): one-shot reads of the node, never a server | `common`, `pb`, `agent`, `agent/cnagent` |
| `main` | `cmd/dnv-agent/` | the cobra command tree (CM1), viper flags, dependency construction | `agent`, `agent/dnagent`, `agent/cnagent`, `agent/nodecheck`, `common`, `pb` |

Agents never talk to etcd (`layout.md`, Dependency rules). The gRPC server
carries the **server** interceptors and the message limit of `grpc.md`,
Wiring, and no client interceptors — the agent's outbound connections are
its `nvme connect`s and, on a cn, the TCP dial before each (`cnagent.md`
CN10), never gRPC. The split rule for new code: anything both roles need
verbatim is mechanism and belongs in `agent`; anything that knows *which*
resource to build is policy and belongs in `dnagent` or `cnagent`.

## Shared mechanism — package `agent`

### Files

`agent.go` holds the bootstrap (Bootstrap and lifecycle), `store.go` the
local store, `revision.go` the revision gate and the reply builders,
`conf.go` the stored-conf validators (the rejection they build is SH9),
`locks.go` the lock hierarchy, `resinfo.go` the `ResInfo` tracker,
`oswrap.go`, `dm.go`, `nvmet.go` and `nvmehost.go` the OS wrappers
(`oswrap.go` is the shared command, listing and configfs plumbing the other
three sit on), `bitmap.go` the bitmap-chunk store, `observation.go` the
observation, the slot that holds an object's latest one and its running
background read, and the converge marks (SH28 to SH30), `startup.go` the
startup state — whether the startup pass still runs, the start time every
reply's stamp carries — and the starting refusal (SH33), `sweep.go` the
part of DN6's sweep both roles share (the leftover kinds, the result value
a pass accumulates, its log record and the `AgentReply` it becomes),
`text.go` the cuts of texts (`CutAgentText`, the row text cap of
`architecture.md`, Live-state reporting, which keeps a text's head and end;
`JoinNote`, which cuts a note to the room a row's own text leaves; and
`CutText`, which keeps the end alone, for the errors of the counter reads),
`version.go` the version reads the start record and the node check share
(`KernelRelease`, `MdadmVersion`) and the start record itself
(`LogStartVersions`; CM4, CM5), `hostcut.go` the read of whether the
kernel can end an nvmet connection that the cn agent's start check and the
node check share (`HostCutCauses`; CM5, `cnagent.md` CN-CM2),
`hostname.go` the host name both size calls report (SH34), and
`waitbudget.go` the `WaitBudget`, the bounded wait one converge pass may
spend on the node catching up with what that pass asked of it: DN13's two,
the retries of the connect to the migration source export and the wait for
the source's namespace, and the cn's pass budgets of its connect step and
of its cut (`cnagent.md` CN10, CN18 and CN33).

`conf.go` is a **deliberate second copy** of `model`'s stored-conf rules.
`layout.md`, Dependency rules, forbids the agent packages from importing
`model`, which links the etcd client, so `agent.ValidateBdevConf` and
`agent.ValidateExtentSize` restate the presence checks of
`model.ValidateBdevConf` and `model.ValidateClusterConf` with
**byte-identical error strings** — the same "invalid stored conf" prefix and
the same proto field names — and `agent.InvalidConfReply` turns one into the
SH9 rejection. Identical by construction is the point: one grep finds every
refusal across the control plane and both agents, and the two sides pin the
same strings so that a change made to one copy and not the other goes red.
Both validators check **presence only** — the range checks of
`architecture.md`, Common validation, belong to the gateway, which sees the
request that set the value — and `low_water_mark_pct` is checked for zero
alone, because a mark that cannot be reached is the legal "never grow this
pool automatically" setting.

The file list above is a guide to the package; package boundaries are
binding (`layout.md`, Directory tree), file names are not. There is no LVM
wrapper: **no** dnv agent runs any LVM command at all ([D13] on the dn,
[D14] on the cn).

### Names and constants in `common`

The agents' constants live in `common/constants.go`, the name helpers in
`common/name_fmt.go`, and their inverses in `common/name_parse.go`: DN6's
sweep has to look at a name the kernel hands back and say whether it is
ours, of which kind and of which sp, so the two name shapes the sweep
decodes have parsers there — `ParseDmName` for the dm device names (every
`DmKind`) and `ParseNqn` for the dnv-format NQNs (every `NqnKind`). The rest
of the name helpers have no inverse: the `/dev` and local-store paths and
the md names are formatted only — an md array is attributed
by its members' dm names instead (`cnagent.md` CN21) — and the hashed forms
(`DnNsIdentity`, `NvmeHostId`, the short ids of `CnMdDevName` and
`CnCloneMdDevName`) could not have one.
Parsing is strict: a name that does not decode exactly is "not a dnv name",
never a half-decoded one, because the caller's next move is a removal.

The constants this document relies on, whose values and comments
`common/constants.go` holds:

* `NvmetPortId`, the default configfs id of the nvmet port an agent
  converges (exactly one port per agent, `architecture.md`, Disk node);
  `dnv-agent --nvmet-port-id` overrides it, which is what lets several
  agents share one node's kernel, each converging its own port.
* `NvmetQidMax`, the default IO queue cap an agent writes on each
  subsystem it links to its port (SH32), which `dnv-agent --nvmet-qid-max`
  overrides, and `NvmetQidMaxLimit`, nvmet's own bound on that cap and its
  default for a new subsystem.
* `AnaGrpIdOptimized`, `AnaGrpIdNonOptimized` and `AnaGrpIdInaccessible`,
  the three fixed ANA groups on every node's port ([D4]). The first always
  exists in nvmet and defaults to optimized; the other two are created at
  port setup. Each group's state is fixed: `EnsurePort` writes it
  probe-first and puts back one found in another state (SH19); every ANA
  transition rewrites a namespace's "ana_grpid" instead.
* The `AgentReply.code` values. Zero is OK. `ReplyCodeStaleRevision`,
  `ReplyCodeUnknownObject`, `ReplyCodeInvalidConf` and
  `ReplyCodeSaveFailed` are rejections: the request was not applied, so the
  worker reads no verdict from the reply's rows; so is `ReplyCodeStarting`,
  the answer of an agent whose startup reconcile still runs (SH33), which
  applies nothing and reads nothing. `ReplyCodeInvalidConf` refuses a
  request whose conf carries a value the control plane cannot have written
  — a proto3 zero where `architecture.md`, Common validation, requires a
  concrete geometry, a side's length to zero outside the bounds of DN8's
  side conf gate, or, on a cn, a cntlr request's NQN that the gateway's
  rules refuse (SH9, `ValidateCntlrNqns`), which only a store written
  before those rules, or by hand, can carry; the object is known and the
  revision is current, it is the conf that is unusable, which is why it is
  neither of the first two. `ReplyCodeSaveFailed` refuses a request the
  gates admitted whose save to the local store failed (SH5): the request is
  current and its conf usable, and the agent cannot keep it, which is why
  it is none of the other three; a dn agent also refuses with it a
  migration piece whose push could not first remove the chunks stored at
  its index and above, or could not then save the piece (DN15).
  `ReplyCodeLeftover` reports an **accepted** request with residue: the
  desired state is stored and the converge built what it could, but the
  node still holds objects the desired state does not want, or an
  enumeration of what exists did not answer. It is the one thing that
  travels in `agent_reply` rather than in the `*Info` rows, because a
  leftover by definition has no row — nothing wanted names it. An agent
  also reports a few conditions this way so that the worker re-sends the
  `Syncup*` whose converge acts on them (`architecture.md`, Teardown by
  sweep): on a dn a disk identity not yet confirmed, a side with bytes
  still to zero and nothing zeroing it, save a migration destination whose
  side device row reads the clone-metadata area's refusal of its run, a
  wait for a free run or a refusal no wait cures (DN13, DN16), what a read
  found absent that a re-sent `Syncup*` would build, or the port in a state
  one would rewrite (SH31, DN16), or a side or clone-metadata record a
  converge's pass could not free (DN19); on a cn what `cnagent.md` CN30
  lists. Only a read's verdict names a side nothing zeroes, what a read
  found absent, and the port in a state one would rewrite, so the
  observation a converge stores leaves them out until the object's next
  read (SH31, DN16); `cnagent.md` CN30 says which of the cn's conditions
  only a read names. It is not a rejection: the worker evaluates the
  reply's rows exactly as for code zero and re-issues the `Syncup*` on
  every round whose reply carries the code from an observation that is not
  too old (`dnv-worker.md` HL7; RW12, no backoff) until the code changes.
  "Pending" is never stored as a flag: the code is recomputed by
  enumerating the node in every converge and every background read, and
  kept only as the code of the observation each of them stores (SH28). Any
  non-zero code in a `Check*` reply makes the worker issue a `Syncup*`
  (`dnv-worker.md` RW4), save in a reply whose observation is too old
  (`dnv-worker.md` HL7) and in a reply of `ReplyCodeStarting`, which the
  worker judges by the agent's start time (`dnv-worker.md` HL8), and in a
  `Push*Bitmap` reply ends that push plan. Among the rejections the
  specific value sets the level of the worker's "syncup rejected" record
  (`dnv-worker.md` RW5), a round answered with `ReplyCodeUnknownObject` is
  not judged by its observation's age (`dnv-worker.md` HL7), and a
  `SyncupCntlr` refused with `ReplyCodeInvalidConf` or
  `ReplyCodeSaveFailed` at a revision newer than the one the agent holds
  makes the worker judge an enabled primary's later rounds unhealthy while
  they answer from the older one (`dnv-worker.md` HL9); otherwise it serves
  details and tests.
* `DnMigrConnectPassBudget`, `DnMigrCutoverConnectBudget` and
  `DnMigrConnectRetryPause`, the migration destination's retries of a
  failed connect to the migration source export within one pass (DN13):
  connect again after the last, for as long as the pass's budget, which
  each failed connect's own time draws on too, still covers the pause. The
  budget is `DnMigrCutoverConnectBudget` in the converge the cutover brings
  and `DnMigrConnectPassBudget` in every other.
* `DnMigrDstNsWait` and `DnMigrDstNsPause`, the migration destination's
  wait for the source namespace after a connect that succeeded (DN13):
  re-read, pausing the latter between reads and the former in all. Not a
  connect retry: it has a budget of its own, apart from the connect's.
* `DnExportOrphanGrace`, the age a side export without namespace one must
  exceed before a sweep lists its namespaces and, when it has none, its port
  links, and before a sweep removes it when it has no namespace and is
  linked to no port but the agent's own (DN6): until then it may be a
  sibling agent's build in flight. The age is the subsystem directory's
  mtime, read from the node in the agent's own process (SH18).
* `DnStoreTestInterval` and `DnStoreTestSize`, the store test (DN18, The
  store test): how often the agent tests its local store's disk with a
  write while no refusal holds, and how big that write is; the cn agent's
  test runs at them too (`cnagent.md` CN28).
* `DnZeroBatchMaxBytes`, `DnZeroBatchMinBytes`, `DnZeroAlign`,
  `DnZeroRetryInterval`, `DnZeroConcurrency` and `DnZeroKillBackoff`, the
  side provisioning knobs ([D15], DN9): the background zeroing goroutine
  zeroes the first `zero_bytes` bytes of a side, at most
  `DnZeroBatchMaxBytes` per `blkdiscard --zeroout` command, through the
  side's dm-linear, and persists the count of bytes zeroed from the side's
  start after each success. A bound in bytes keeps a command's length, and
  so its time under the soft timeout, independent of the extent size. A
  failed or timed-out batch is retried no sooner than `DnZeroRetryInterval`
  later, never a hot loop. At most `DnZeroConcurrency` zeroing batches run at once per agent; a
  batch the soft timeout killed halves the side's next batch, never below
  `DnZeroBatchMinBytes`, a success doubles it again up to
  `DnZeroBatchMaxBytes`, and `DnZeroKillBackoff` kills in a row drop the
  side straight to `DnZeroBatchMinBytes` — rate control in the side's
  goroutine only, never a record of what is zeroed. What
  `DnZeroBatchMinBytes` asks of a disk is in `architecture.md`, Side
  provisioning protocol. `DnZeroAlign` is the unit a side's length to zero
  comes in (DN8's side conf gate), so every batch starts and ends on a
  logical block of the disk.
* `SuspendSeconds`, the source-cutover grace window of `architecture.md`,
  Migration: a migration source's per-CN dm-linears stay suspended at least
  this long before they are reloaded onto their dm-errors — sooner where an
  export above one is to go (DN12, [D12]).
* `AgentStopGrace`, how long `Serve`'s graceful stop lets the RPCs in
  flight end before it stops the server at once and cancels the handlers
  still running, and `AgentHandshakeTimeout`, how long the server waits
  for a connection's handshake, which a stop also waits for (Bootstrap and
  lifecycle).
* The dnv disk format ([D13]), all byte offsets on the raw `--disk`
  device: `DnHeaderOffset` and `DnHeaderSize` (the header block),
  `DnTableSlotAOffset`, `DnTableSlotBOffset` and `DnTableSlotSize` (the two
  volume-table slots), `DnCloneMetaOffset`, `DnCloneMetaSize` and
  `DnCloneMetaUnit` (the dm-clone metadata slot area and its allocation
  granularity) and `DnDataOffset`, where the extent area starts — fixed for
  the life of the format. `DnCloneMetaUnitCnt`, the slot area in units, is
  derived from them and is no part of the format: it is the ceiling of the
  units the control plane charges a DN, and a destination's run is
  `CloneMetaUnits` units, the formula the control plane charges by
  (`architecture.md`, Metadata units).

`DnNsIdentity`, a package-level function of `common/name_fmt.go`, derives
the deterministic namespace identity both sides of a leg MUST present
identically (`architecture.md`, Disk node): a hash of the cluster, sp and
leg ids, rendered as an RFC-4122-shaped uuid string and as a bare hex nguid.

### Bootstrap and lifecycle

SH1. The lifecycle is **serve, then reconcile** (`architecture.md`, Common
agent rules): the gRPC listener opens before the startup reconcile, which
runs while the agent answers that it is starting (SH33), and the agent
serves every request as the rules below say once the reconcile has
finished. A fresh node has an empty local store — an empty directory, which
must already exist: the agent creates none, and a missing one is SH3's fatal
case — so its reconcile is instant.

SH2. The startup reconcile runs under a ctx carrying a freshly minted trace
id (`common.NewTraceId`), so every startup "os command" record is
correlatable.

SH3. Reconcile returns an error only for **fatal** conditions (the
local-store prefix unreadable); per-resource failures are captured as
`RES_STATUS_ERROR` (`ResInfo` tracking) and never abort startup. A fatal
reconcile stops the gRPC server SH33 opened and ends the process.

SH33. **The agent answers while it starts.** (Its number is out of order
because rule ids never shift.) `Serve` first prepares the role server — it
hands it the `rootCtx` its background work derives from (SH27) and marks it
**starting** from that moment, its **start time** — then opens the gRPC
listener and serves, and then runs the startup reconcile (SH1); the agent
is starting until that reconcile ends. While it starts, every check round
and every info read, of any object, answers `ReplyCodeStarting` with no
observation, every `Syncup*` and push is refused with that code, the cn's
`GetCnStore` (`cnagent.md` CN32) answers it with no CN, and a bitmap read
or the cn's `InspectGrp` (`cnagent.md` CN31) is refused with gRPC's
Unavailable, its reply carrying no code (an inspect call's `GetDnInfo` or
`GetCntlrInfo` is an info read, and answers `ReplyCodeStarting`): none of
them takes a lock, touches the node or starts a read (SH29). Every reply's
stamp carries the start time (`ObsStamp.agent_start_time`), by the node's
clock, during the start and after it. Before it marks the start, the
prepare step reads the kernel's boot id (`BootIdPath`) and compares it with
the one its role's store file (`StoreFileBootDn`, `StoreFileBootCn`) holds
from its last start that ended: when they differ, the agent starts after a
reboot of its machine, and every reply's stamp says so
(`ObsStamp.agent_rebooted`) for as long as the process runs. These two
reads are the prepare step's only touch of the node. A boot
id it cannot read, and a file that is absent or does not load, as at the
first start of an agent, say no reboot. It logs `agent boot seen` with the
answer, at Warn with the error when the boot id could not be read. The new
id is saved only as the startup reconcile ends, so a start that dies
before its end, and every restart after it until one ends, still reports
the reboot, the kernel's devices not built yet; a save that fails logs
`agent boot id save failed` at Warn, and the next start compares with the
older id again. The startup listing names the role's file, so a temp file
a save left is removed (SH6). After a reboot the kernel's devices are gone, so the hold the
worker gives a restarted agent's serving stack keeps nothing, and the
worker fails the node's primaries over at their usual time while another
cntlr of their pool serves (`dnv-worker.md` HL8). A round or an info read reads whether
the agent is starting before it reads the object's observation, and the
reconcile ends the start only after it has stored its last observation, so
one that finds the start ended answers from every observation the reconcile
made. Reason: the startup reconcile holds the node write lock while it
converges every object, at many pools for minutes, and a worker's round to
an agent whose gRPC listener is not yet open is a missed round, two of
which fail a primary over (`dnv-worker.md` AR10); an agent that answers
that it starts lets the worker hold its verdict for a bounded time
(`dnv-worker.md` HL8), and the start time lets it bound that hold by the
node's clock across a worker restart. Every object answers starting, not
only the ones the reconcile has not converged yet: no read runs while the
reconcile holds the node write lock, so an object converged early would
answer from an observation that ages for the rest of the pass. A listen
that fails comes before the reconcile, so a second agent on a gRPC address
already in use ends before it touches the node.

SH27. **Background tasks and process exit.** (Its number is out of order
because rule ids never shift: code comments cite them.) A role server MAY
run goroutines outside any RPC: the DN12 fence timer, the DN9 side-zeroing
workers, the background reads the check rounds start (SH29), the CN11 leg
probers, the CN10 path watchers, the cn sweep's background
`nvme disconnect` (`cnagent.md` CN10), the cn's fence watch loop
(`cnagent.md` CN34), the cn's
checks of a thin pool's metadata (`cnagent.md` CN13, The needs-check
mark) and each role's store test loop (DN18, The store test; `cnagent.md`
CN28), which the join also stops through a channel of its own, as a test
may join a server whose `rootCtx` stays open. The DN12 fence timer is the one of
them that runs a converge. Every one of them derives its ctx from the
server's **`rootCtx`** — the process-lifetime ctx, which `Serve` derives
from its own ctx, hands the server before the gRPC listener opens (SH33)
and cancels before returning, and which `Reconcile` captures instead when
nothing prepared the server, as in a test — and, the background disconnect
and the background reads aside, mints a fresh trace id per attempt
(`common.NewTraceId`), taking the SH11 locks, where it takes any, for the
attempt only, never across the whole task. The background disconnect is one
command of the pass that set it going: it carries that pass's trace id,
minting one only when that pass had none, and, like the CN11 probers and
the CN10 path watchers, takes no SH11 lock at all. A background read reads
for the round that started it: it carries that round's trace id, minting
one only when that round had none, so its records, a verdict that is not
clean among them, name the round that brought them; and it takes the SH11
or SH12 locks for that one read.

A background task may additionally run a **child process**: DN9's
`blkdiscard --zeroout` batches do, so can the converge the DN12 fence
timer runs, so do the
background reads, whose probes run commands (SH17),
each role's store test runs `rm` (DN18, The store test; `cnagent.md`
CN28),
the cn's metadata checks run `thin_check`,
and the cn sweep's background `nvme disconnect` is one.
Such a child must not outlive the agent — the cn sweep's background
`nvme disconnect` (below) is allowed to — so the dn server registers every
goroutine that owns one, its background reads included, in a wait group
before it starts and exposes a `WaitBackground` that waits for them, and
the cn server does so for its metadata checks and its store test loop; a
registration and the start of that wait take one lock, so the join waits
for every task that registered before it and none registers once it has
begun — a task that would start then is refused, and the next process's
reconcile starts its work again (DN2). `Serve` takes it as its
`waitBackground` parameter; the task ctx derives from the signal ctx, so a
signal cancels it as the graceful stop starts, and `Serve` waits once the
stop has ended, every RPC drained or, past `AgentStopGrace`, cut and its
handler returned (Bootstrap and lifecycle). Cancellation kills the in-flight
child through the SH15 soft/hard timeout machinery (`osclient.md`,
RunCommand, sends SIGTERM then SIGKILL), so the wait is bounded by
`CmdHardTimeout` per in-flight command — unless the child sits in an
uninterruptible kernel wait, which no signal ends: the join then lasts until
the kernel returns (SH15). A second SIGINT or SIGTERM ends the process at
once and skips the join (CM4): a zeroing child can then outlive the agent,
holding its side device open until its batch ends, and the next start's
reconcile meets it as after a kill (below).

**Only child-owning tasks are waited for.** The cn's `WaitBackground`
joins its metadata checks, whose `thin_check` holds the meta concat open,
and its store test loop, whose removal of its file runs `rm` (`cnagent.md`
CN28), alone: a CN11 prober's IO is a direct, uninterruptible syscall
(`cnagent.md`, Leg-probe IO leaves the `OsClient`), so joining it could hang
shutdown forever — cancelling is the whole contract there. Nor is the child
of the cn sweep's background `nvme disconnect` joined (`cnagent.md` CN10):
it holds nothing a restarted agent needs, a delete already in the kernel
finishes whether or not anybody waits for it, and a join could hold shutdown
for the kernel's whole admin timeout. Nor are the cn's path
watchers (`cnagent.md` CN10): a tick runs bounded commands, which the
cancellation of `rootCtx` ends, and nothing waits for them. Nor are the cn's background
reads (SH29): a read runs bounded commands too, which the same
cancellation ends, and its children hold nothing a restarted agent needs.
Object-scoped tasks that hold a device open are additionally cancelled
**and waited for** at teardown, before the resources they hold are removed
(DN6, DN9): a live child keeps an fd on the dm device and `dmsetup remove`
would fail EBUSY. A background read is cancelled at its object's teardown
and not waited for (SH30): the teardown runs under the node write lock, so
no read runs beside it, and a read waiting for that lock finds the object
gone once it gets it.

One deliberate carve-out from "every goroutine that owns one": the DN12
fence timer's callback — which runs a full side converge and so can spawn
children — is **not** enrolled. The join stops every armed fence timer
before it waits, and no timer is armed once it has begun; a callback a
timer started before that is not waited for. It is benign: the callback
derives from `rootCtx`, which `Serve` cancels before the join, so every OS
call it makes from then on is refused and spawns nothing, and only a
command it had already started can outlive the join.
The suspension a stopped timer would have ended is the next process's to
end: its restart finds the linears suspended and treats the window as
elapsed (DN12 rule 1), save the restarts Known limits names.

Before `Serve`, the role's `RunE` logs the start record, `agent node
versions` (CM4). `Serve` in `agent/agent.go` is the shared lifecycle: it mints the startup
trace id, derives the run ctx, hands it to the role server's prepare step,
which keeps it as `rootCtx`, looks at the machine's boot and marks the
agent starting (SH33), listens,
builds the gRPC server with the message limit, a handshake bound of
`AgentHandshakeTimeout` and the two server interceptors, registers the
role's service, serves and logs `agent serving`, then runs the role's
reconcile and logs `agent started` with the time the reconcile took, and
serves on until its own ctx is cancelled (SIGTERM or SIGINT, CM4). Then it
stops the gRPC server gracefully, which lets the RPCs in flight end, for at
most `AgentStopGrace`, and past it stops the server at once, which ends
every stream still open and cancels the ctx of every handler still running;
`Serve` returns only once that stop has ended, which waits until every
handler has returned. A converge so cut has its commands killed through its
cancelled ctx (SH15) and is left as a crash would leave it, and the next
start's reconcile converges the node again from the local store (SH1).
Reason: a worker's `Check*` stream never ends by itself, and a worker whose
rounds the agent answers in time drops it once those answers, which no read
refreshes after the signal has cancelled `rootCtx`, have aged past its
bound (`dnv-worker.md` HL7), so an unbounded drain would keep a stopping
agent answering stale rounds for seconds; bounded, the agent stops
answering within about a second of its signal. A connection whose handshake
is still pending holds grpc's stop, so the handshake bound keeps that wait
to a few seconds. `Serve` waits for the handlers the stop cut so that no
converge goes on, and no command of one outlives the process, once it has
returned. A reconcile that fails stops the server at once and returns its
error (SH3). A gRPC server that ends without a signal, as on a failed
accept, is stopped as a signal stops it, gracefully for at most
`AgentStopGrace`, once the startup reconcile has ended. On both paths
`Serve` waits for the handlers still running before it returns. The
cancel-then-join pair is deferred, so **every** return path takes it. A
return after the reconcile, which has armed the background goroutines (and
forked their children), is the one that needs it: on a signal the cancel is
done already and the join remains, and a gRPC server that ends without a
signal returns with `rootCtx` still live, so it needs both; cancellation
alone does not reap a child — the watchdog that turns it into SIGTERM and
then SIGKILL lives in this process and dies with it, so the child would be
reparented to init still holding its dm device open. A failed listen
returns before the reconcile, and a failed reconcile from the listing of
the local store, its first step (SH3), so neither has armed anything.
Cancel first, then join, in that order: the background goroutines only
unwind on cancellation, so joining first would hang shutdown for ever.
`CheckRoundCtx` is SH24's helper: the stream's ctx re-keyed to the trace id
a round's request carries, or the stream's own when that id is empty.

### Local store — `store.go`

SH4. The store holds exactly what `architecture.md`, Common agent rules and
Agent local-store paths, prescribe: the last accepted `Syncup*Request` per
object, persisted at the point SH5 gives (or the refused one after it whose
save failed only at the directory sync, SH5), and one file per received
`Push*BitmapRequest` chunk, all written via `OsClient.WriteProto` (atomic
replace) at the `Local*Path` locations and read back via `ReadProto`. On a
cn, a cntlr's torn marks file (`cnagent.md` CN14) and its term file
(`cnagent.md` CN35) are saved the same way, through the same save, outside
the gates: their saves and removals follow the marks and the kept term,
not a request. The
probe file of DN18 is written the same way while the store refuses writes,
and by each role's store test while it does not (DN18, The store test;
`cnagent.md` CN28), and never read. Both calls, `WriteProto` and `ReadProto`, run on a ctx
carrying the SH15 soft timeout, as the store's listing and `rm` do (SH6,
SH7): the calls are in-process, so the bound ends only a wait for an
`OsClient` slot. A save takes its slot under the locks its RPC holds (SH10,
SH11), and without the bound a save that finds every slot held could wait
until the RPC's deadline. A save the bound cuts off fails like any other:
its caller logs it, and a request whose save failed is refused with no
converge (SH5) and a migration piece whose save failed is refused too
(DN15), while a clone chunk whose save failed is acked at once
(`cnagent.md` CN22); each RPC then returns and releases its locks. The
store keeps two states over every save, of a request, a chunk or a torn
marks file, whatever its object. The first is whether its latest save failed, until a save
succeeds (`Store.SaveFailing`); SH30 says what a syncup does while it holds.
The second is whether the disk refused a save: a save that fails with an
error of the write itself, such as no space left, a read-only file system or
an IO error, sets it, with that error, and so does a store test write that
fails so (DN18, The store test; `cnagent.md` CN28); the next save that succeeds clears
both, and a probe of DN18 that holds clears the second alone (DN18 says when
it does not); a save its ctx cut off — the bound, the call's deadline or a
cancel — leaves it as it is (`Store.Refusal`). The node's store row reads
the second, and a node's read writes a probe file while it holds (DN18).
Reason: a cut-off save fails on a healthy disk too, so it says nothing of
the disk.

SH5. Every request, a **parent** request (`SyncupDn`/`SyncupCn`) or an
**object** request (`SyncupSide`/`SyncupCntlr`), is persisted as soon as
it has passed the gates, before it becomes the desired state and before
its converge. Reason: a converge can run long, and a
save that waited for it would be skipped by a request the worker cancels
inside it, or by a crash there, so the next startup reconcile would
converge the request before it and undo what the cut-off pass had begun. A
parent's converge runs the sweep that removes the resources of a pointer
which has just left the list (DN6), and that sweep can block for a whole
failfast window on a dead remote; the parent's pointer list is the
authoritative record of which objects still exist, and the reconcile would
rebuild an object from the **old** list, against sides that no longer
exist. An object's converge can run a migration's cutover or finish (DN12,
DN13), a failover's primary flip (DN10) or a thin volume's creation
(`cnagent.md` CN14), and the reconcile would undo it. With the new request
on disk first, a crash mid-converge is nothing worse than a startup
reconcile that completes the pass, save a cn agent's removal of a thin
volume whose id the pass deletes, which waits for the worker's request
(`cnagent.md` CN14). Per-resource `RES_STATUS_ERROR`
outcomes do not block persistence — the errors travel in the `*Info`, the
worker's health loop reads them, and the worker re-sends a request at the
same revision only on a reply's code, which the verdicts set for what a
re-send would build or rewrite: a side's converge and read alike, a DN's
read alone for its port (SH31, DN16); such
a re-send re-applies idempotently. The gates' rejections — stale revision, unknown pointer,
invalid stored conf (SH9) — never reach persistence.

A request whose save fails is refused, whatever made the save fail: a
full or read-only store disk, the SH4 bound or a cancelled call. The call
logs the failure and replies `ReplyCodeSaveFailed` (SH9), its `details`
carrying the save's error, at the revision the agent holds for the
object, zero when it holds none. The save comes before the request
becomes the desired state, so the process that refuses a request never
makes it the desired state: the agent keeps the request it held (on a cn,
a refused `SyncupCntlr` above the held revision makes the held request
count as delivered no more, `cnagent.md` CN8), and an object it did not
hold stays unknown — the agent does not take that DN,
CN, side or cntlr into the set of objects it holds, and of a side or
cntlr keeps only the lock entry the call created (Concurrency —
`locks.go`).
Nothing that follows the save runs: no converge, no pointer diff (DN6,
`cnagent.md` CN7), no sweep, and no observation is stored (SH28), so the
object's next check round answers the old revision, or unknown object for
an object the agent does not hold (SH25). A save whose rename held but
whose directory sync then failed
(`osclient.md`, ReadFile / WriteFile / WriteFileDirect) is refused the
same way, though the file then holds the refused request: an agent
restart that finds it there reloads it as it does every stored request
(DN2, `cnagent.md` CN2), and the worker wants it anyway. The worker re-sends a refused
request at a revision the agent does not hold, or for an object it does
not hold, on every round, with no backoff, until a save holds, and one at
the held revision while the object's rounds answer a non-zero code
(`dnv-worker.md` RW4, RW5, RW12); what that costs while the store disk
refuses writes is under Known limits. Reason: the local files
then never hold a request older than the last one the agent accepted, so
a restart never undoes anything. Were a request converged over a failed
save, the request before it would stay on disk, and the next startup
reconcile would converge that older request and undo what the newer one
did: on a dn, a side the newer `SyncupDn` added, whose own `SyncupSide`
had then been accepted and built, would be missing from the older side
list, so the restart would forget that live side and converge the rest
from the older files until the worker's syncups came (DN2, DN6).

SH6. Enumeration on startup: one listing of the prefix through
`OsClient.ReadDir`, in the agent's own process, on a ctx carrying the SH15
soft timeout (the store calls the `OsClient` directly, so it applies that
bound itself); a prefix that is missing, is not a directory or whose listing
fails in any other way is SH3's fatal case. It filters every name the
listing returns, a folder's as a file's, by the role's
`Local*Path` kind prefixes (`StoreKindDn`, `StoreKindSide`,
`StoreKindMigrBm` and `StoreKindDnProbe` for the dn; `StoreKindCn`,
`StoreKindCntlr`, `StoreKindCloneBm`, `StoreKindCnProbe`, `StoreKindTorn`
and `StoreKindTerm` for the cn), and the role's boot file
(`StoreFileBootDn`, `StoreFileBootCn`, SH33), which the listing names so
that a temp file a save of it left is removed with the others; the
probe file of DN18 is never loaded: the enumeration deletes it, and its temp
files with the others, before anything is loaded, since nothing reads it and
it holds room the store may need; a failed delete is logged, and the next
startup tries again. File names are used only for discovery; the ids come
from the decoded protos. The committed file is the only truth
(`architecture.md`, Common agent rules): a name of one of those kinds that
carries `AtomicWriteTmpInfix` is no store file but the temp file of a
`WriteProto` that did not succeed — one whose process died before its
rename, for instance; `osclient.md`, ReadFile / WriteFile / WriteFileDirect,
lists every way one is left behind. The enumeration never returns one, so
nothing reads it: nothing tells a whole one from a half-written one, which
can decode with its tail missing, and what it holds was never committed (a
request whose save fails is refused, SH5, and a chunk whose save fails is
not applied, DN15, `cnagent.md` CN22), so the restarted agent reports only
what was committed, and the worker sends again whatever that lacks. It sorts
right after the file it was meant to replace, so a reload that decoded it
would let it win — and, left on disk, win again at every later restart, long
after later saves had overtaken it. So the enumeration also deletes every
such file of the role's kinds, before anything is loaded, in one `rm -f`
under the same bound as the listing. A delete that fails is logged and never
fails the reconcile; the next startup's enumeration finds the file again.
The other role's kinds are left alone: a dn and a cn agent may share one
prefix (CM2), and the other agent's temp file may be a write in flight. A
temp file of the role's own kinds never is: the enumeration runs before the
agent saves anything, and two agents of one role must not share a prefix
(CM2). The one other listing of the store, the dn's format gate (DN5), lists
the side files alone (`Store.Paths`), returns no temp file and deletes
nothing, so it is safe beside any save.

Each file the startup pass loads (DN2, `cnagent.md` CN2) is loaded
through `Store.LoadAtStart`: a read that fails is made again,
`StartReadTries` reads in all, `StartReadWait` apart, before the file
counts as one that does not load. A read whose next would answer the same
is not made again: bytes that were read and do not decode (`ReadProto`'s
`ErrProtoDecode`, `osclient.md`, ReadProto / WriteProto), a file that is
gone or a folder under a store file's name, and a read the agent's end cut
off. Once one file of the start has used all its reads, every later file
of that start is read once. Reason: a file that does not load leaves its
object with no revision to gate a request by (SH8), so an older request of
it, which a pool's old owner can still send, would pass, and one failed
read of the store disk should not cost that; but a store disk that fails a
file's every read fails the others too, and a start that waited on each
of them could outlast the worker's start hold (`dnv-worker.md` HL8). The
boot file, which the enumeration lists too, is SH33's and is read once,
before the agent listens: a read that fails reports no reboot, which
costs a failover held as for a restart, not data, while more reads would
delay every first start, whose boot file is absent. The format gate's
read of the side files (DN5) is made once as well: a read that fails only
refuses the format, and the next converge reads again.

SH7. When an object's pointer leaves its parent's list, its state is dropped
**at that moment** and nothing of it is removed from the node yet: its
request file and its bitmap-chunk files (on a cn, its torn marks file and its term
file too, `cnagent.md` CN14, CN35) are deleted with one `rm -f` under
the same bound as SH6's listing, its memory entry and object lock go, and its
goroutines are stopped. The resources are found afterwards **by name**, by
the sweep that runs later in the same pass (DN6), so no file has to be kept
as a to-be-deleted list. Keeping the file until the resources are gone would
be the opposite of idempotent: a removal pass that only logs its failures
and deletes the file regardless destroys the one record naming the object
exactly when the object has failed to go. The exception is a file no memory
entry names — a chunk the startup reload skipped (DN2, `cnagent.md` CN2),
or one a push left outside the applied set when its save failed only at
the directory sync (DN15, `cnagent.md` CN22), that no push has rewritten
or, for a migration, removed since; the `side-*` or `cntlr-*` file of an
object the reload skipped that no `SyncupSide` or `SyncupCntlr` has
rebuilt; or the one a
`SyncupSide` or `SyncupCntlr` for an object the agent does not hold left
behind when it was refused for a save whose rename held and whose
directory sync failed (SH5): it is not deleted when its object's pointer
leaves the list. The sweep still removes the object's resources
by name, save those of a side that holds a revision floor (DN2): it counts
as known (`knownSides`), so nothing of it is removed until a later start,
whose node-level sweep names it. A later restart that decodes the file
finds the pointer
absent and deletes it.

### Revision gate — `revision.go`

SH8. Per `architecture.md`, Common agent rules, with `stored` = revision of
the last accepted request for the object, as this process holds it (zero
when it holds none, as for an object whose file the startup reload did not
load), except for a side whose file the reload decoded and skipped with its
DN (DN2), and on a cn for a cntlr whose file the reload decoded and skipped
with its CN, whose revision is the object's floor while the process holds
no request of it (`cnagent.md` CN8): `GateRevision` returns nil when that
rule lets the request be applied, and a `ReplyCodeStaleRevision` rejection
whose `details` name the incoming and the stored revision for a stale one.

SH9. Unknown-object rejections use `ReplyCodeUnknownObject` with a
`details` string naming the missing pointer or id. A request whose conf
carries a value the control plane cannot have written is rejected with
`ReplyCodeInvalidConf` and the validator's message of Files (DN4,
`cnagent.md` CN8) — on a cn that also covers a cntlr request's NQNs, held
to the gateway's rule (`ValidateCntlrNqns`) — or the message of DN8's side
conf gate: the object is
known and the revision is current, so it is neither a stale revision nor
an unknown object, and `details` names the proto field rather than an id.
A request the gates admit whose save then fails is rejected with
`ReplyCodeSaveFailed`, its `details` carrying the save's error (SH5): the
request is current and its conf usable, so it is none of the other three.
A migration piece whose push could not first remove the chunks stored at
its index and above, or could not then save the piece, is rejected with
it too (DN15).
All four rejection kinds, and the refusal of a request that reaches an
agent still starting (`ReplyCodeStarting`, SH33),
return a normal gRPC reply (`AgentReply.code` non-zero), never a gRPC
error status — only `GetDnSize`/`GetCnSize`, `Get*Bm` and `InspectGrp`
report failure through the status, the Unavailable of an agent still
starting among them (`architecture.md`, Common agent rules). A request a
gate refuses is never persisted (SH5); one refused for a failed save is
in the store only when its rename held and the directory sync after it
failed (SH5). Neither becomes the desired state of the process that
refused it; a restart that finds the second still in its file reloads it
as it does every stored request (DN2, `cnagent.md` CN2).
`ReplyCodeLeftover` is **not** one of these: it reports an accepted
request whose node still holds unwanted objects (DN19), so it is the one
non-zero code whose request becomes the desired state and whose rows are
worth reading.

### Concurrency — `locks.go`

The control plane guarantees per-object ordering (sequential `Syncup*` per
object, one `Push*Bitmap` in flight per migration or clone) but different
objects MAY hit the agent concurrently, and `Check*` streams run alongside
`Syncup*` (`architecture.md`, Bitmap push protocol and Check streams). The
agent therefore serializes with a **two-level hierarchy**, `LockSet`: a
node-level read-write lock (`Node`) and one mutex per object (`Obj`),
created on first use and dropped (`DropObj`) only while the node write
lock is held: by the teardown of an object the agent holds, and by the
parent's pointer diff (DN6, `cnagent.md` CN7) for every pointer that left
the list, whether or not the agent holds that object. First use is a
call, a background converge attempt, a background read (SH29) or a
zeroing batch's volume-table update (DN9) that has found, under the node
read lock, that the agent holds the object, or a
`SyncupSide` or `SyncupCntlr` of an object it does not hold whose gates
(DN8, `cnagent.md` CN8) admit the request: a request refused as unknown,
or refused by those gates before the agent holds the object, leaves no
entry, and a check round or an info read takes no lock of the hierarchy
(SH28). A request those gates admit whose save then fails (SH5) leaves
the entry it created: the request sent again reuses it, and since the
gates admit only a pointer of the parent's held list, the pointer diff
drops it once the pointer leaves the list. Lock order is always node
before object. Reason: only the teardown and the pointer diff drop an
entry, the diff only for a pointer that leaves the list, so an entry a
request refused as unknown created would stay for the life of the
process whenever the parent's list never names its pointer, and refused
requests would grow the set without bound. A request the later gates
refuse names a pointer of the held list, whose entry the diff would
drop; it leaves none all the same because every gate runs before the
entry is made.

SH10. Node **write** lock: the startup reconcile and the node-level syncup
(`SyncupDn`/`SyncupCn` — they diff the pointer list and run the node-level
sweep, which enumerates the whole node and may remove the resources of any
object **of this agent** on it), save a `SyncupCn` that only adds cntlrs,
which removes nothing and takes the node read lock (SH12; `cnagent.md`
CN1, CN7). Which background reads a node-level
syncup cancels as it arrives, and which it waits for, is SH30; one that
cancels every read of the agent waits behind a read no longer than that
read's current command, or than the holder of the object lock that read
waits for, which holds the node read lock too.

SH11. Node **read** lock + the object's lock: every object-scoped RPC
but a check round and an info read (SH12) — `SyncupSide`/`SyncupCntlr`,
`Push*Bitmap`, the cn's `Get*Bm` bitmap reads — the background read of a
side or a cntlr (SH29), a zeroing batch's volume-table update (try-acquire,
DN9), and the dn's one background converge, which the DN12 fence timer
runs (`reconvergeSide`), the one SH27 background task that converges; the
cn runs none (`cnagent.md` CN1, CN10). Each takes the object's lock only once it has found the object, or
its gates have admitted the request, under the node read lock (Concurrency
— `locks.go`): a call its gates refuse for an object the agent does not
hold takes the read lock alone, and a `SyncupSide` or `SyncupCntlr` they
admit whose save then fails leaves the lock entry it created (SH5). A
`SyncupSide` or `SyncupCntlr` cancels the object's read before it takes a
lock, save one a gate refuses as it arrives, which marks nothing, and one
that arrives while the store's latest save failed (SH30); every other
holder waits for a read as it waits for a converge, and so do those two.

SH12. Node **read** lock only: the background read of a DN or a CN (SH29),
and, on a cn, a `SyncupCn` that only adds cntlrs, with a lock of its CN's
own that keeps two of them of one CN apart (`cnagent.md` CN1, CN7).
`GetDnSize`/`GetCnSize`, the four info reads and every check round take no
lock of the hierarchy (SH25, SH28).

SH13. Lock order is node then object, never nested object locks. Probing
under a lock is acceptable: every OS command is bounded by
`CmdSoftTimeout`/`CmdHardTimeout` (SH15), the cn's array builds by
`MdBuildTimeout` in place of the first (SH15), except a child in an
uninterruptible kernel wait (SH15) — which is why the cn sweep's
`nvme disconnect` runs off the locks (`cnagent.md` CN10) — and an in-process
`OsClient` listing, modification-time read, device-number read, file or
block call is bounded only up to its syscall: its ctx is checked once,
before it (`osclient.md`, ReadFile / WriteFile / WriteFileDirect; for a
listing, `osclient.md`, ReadDir; for a modification-time read,
`osclient.md`, ReadMtime; for a device-number read, `osclient.md`,
ReadDevNo), so a sysfs, configfs or device access the kernel holds returns
only when the kernel does, the discards of a chunk apply included
(`osclient.md`, DiscardRanges). A check round and an info read probe
nothing, the inspect call's counter read aside (SH28), so a probe under a
lock that runs long holds up the object's next observation and the calls
that wait for its locks, never the reply to a round or an info read, and the
worker judges that observation's age (`dnv-worker.md` HL7).

### `ResInfo` tracking — `resinfo.go`

SH14. A per-object in-memory tracker (`ResTracker`) turns probe outcomes
into a `pb.ResInfo` of `res_name`, `status`, `details`, `reason` and `epoch`
per `architecture.md`, Live-state reporting: `epoch` is the unix seconds of
the last **status** change (a change of `details` or of `reason` alone does
not bump it); `details` is cut to the row text cap there
(`agent.CutAgentText`), so the tracker records and returns the cut text; the
agent emits `RES_STATUS_MISSING`, `RES_STATUS_ERROR`, `RES_STATUS_OK` and
`RES_STATUS_PROVISIONING`, the cn agent also `RES_STATUS_PENDING` on a
primary's leg rows (`cnagent.md` CN11) and on a subsystem row with a stray
connection still listed while the lockdown file shows no mode in force,
after the cut's wait, after a write the kernel refused, after a failed read
of a written connection's "state", or at a read whose listing shows it
(`cnagent.md` CN33), and on the subsystem row of a shared NQN on the cntlr
that built it or that has no namespace under it (`cnagent.md` CN16, A
shared NQN), and the dn agent on the primary's dm-linear whose path
waits for the fence (DN10) and on a migration source's export whose link
waits for the fence (DN12), and never `RES_STATUS_UNKNOWN` (worker-only).
`RES_STATUS_PENDING` means *waiting on something else before it can be
judged or built — no health verdict*: on a leg row, the primary's prober for
the leg has not completed a round since it started (a build, a promotion or
an agent restart), and it neither sets nor clears `Leg.err_epoch`
(`architecture.md`, Live-state reporting and sp role).
`RES_STATUS_PROVISIONING` means *healthy, not ready, no action needed*, with
the meaning `architecture.md`, Live-state reporting, gives it (DN18 and
`cnagent.md` CN28 say which rows carry it), and unlike `RES_STATUS_ERROR` it
never feeds `err_epoch` (`architecture.md`, Live-state reporting, dn / cn
roles, sp role and Automatic reactions). A resource that leaves the desired
state must lose its history, or the next object built with the same id would
inherit a dead one's epoch and read as unchanged since. An object whose own
converge derives a per-resource key set — a side (DN6), a cntlr
(`cnagent.md` CN9) — therefore has its tracker pruned the way its devices
are: `Keep` drops every key the wanted set does not name, derived from the
wanted set rather than from a diff against a remembered plan. Tracker state
is in-memory; after a restart epochs restart at the reconcile time —
acceptable, the epoch means "last observed change".

A pass that is cut off — a background read a syncup cancels (SH30), or a
converge whose call was cut off — stores no observation (SH28, SH29), but
it still makes rows after the cut, and since every command after the cut
fails at once, those rows tell of the cut and not of the node. So a row a
pass makes once its ctx is done is returned, with the epoch the status
rule gives it, but not recorded, and the tracker keeps the history the cut
would break. Every pass that writes an object's rows writes them under its
own ctx: a side's or a cntlr's passes, which its object lock or the node
write lock serializes, bind theirs to the object's tracker while they hold
that lock; a DN's or a CN's passes each write through a view of the
tracker of their own, since a read of a DN or a CN holds only the node
read lock and stops counting as the object's running read (SH29) when it
stores, before it lets that lock go, so the object's next read can start
under the same shared lock before the first has returned. Reason:
recorded, the cut would move the epoch of each row whose status it
changed, the next pass that reads the resource would change the
status back and move the epoch again, and every reply after that would
give that next pass as the row's last status change, though the node
changed nothing; each syncup that cancels a running read would move
epochs so.

### OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`

Thin, mechanism-only wrappers over the process's single
`common.NewLimitedOsClient` instance. They issue the commands the device
stacks of `architecture.md`, Data-plane device stacks, need; policy (which
device, which table) stays in the role packages.

`Dm.ListInfo` and `Dm.ListTables` are the cn agent's whole-node readers,
which a cntlr's background read takes (SH29, `cnagent.md` CN28): each lists
every dm device of the node in one `dmsetup` run, the first with each
device's number and attr flags, the second with each device's live table.
`Dm.InfoDevNo` is its per-device read with the number: one device read the
way `Dm.ListInfo` reads each. Their answer rule is in `osclient.md`,
RunCommand.

**A reload fails closed.** `Dm.Reload` and `Dm.ReloadMulti` swap a live
device's table in three commands — `dmsetup suspend`, `dmsetup reload` (the
table on stdin for `ReloadMulti`), `dmsetup resume` — and return at the
first one that fails. A reload whose load fails therefore returns that error
with the device still **suspended** on its old table: the wrapper does not
resume it. One whose resume fails can leave it suspended too — on its old
table or on its new one, depending on where the resume failed — and so can
one whose suspend was killed after the kernel had carried it out (SH15).
That is deliberate. On the dn, a reload that moves a per-CN dm-linear onto
its dm-error is a fence — the old primary's linear on a primary flip
(DN10), DN12's phase 2, the step before the sweep's first layer (DN6) — and
resuming the old table after a failed load would leave the old primary live
on the side device beside the new one, or replay onto the side's data the
IO the cutover window absorbed. Suspended, the device serves nothing and
writes nothing; the cost is liveness. Its bios queue with no timeout
([D12]) until a later reload or resume of it succeeds.

**A resume keeps the live table.** A load that went through and a resume
that never reached the kernel — killed or refused before its call, or an
agent that stopped between the two commands — leave the new table waiting:
`dmsetup` calls it the inactive table, and a plain `dmsetup resume` makes
it live. `Dm.Resume` drops a waiting table with `dmsetup clear` and then
resumes, so a resume keeps the live table and never makes live one a
stopped reload left waiting. A clear that fails resumes nothing: the device
stays suspended, as after a reload that fails. Two resumes keep the waiting
table: the one inside `Dm.Reload` and `Dm.ReloadMulti`, whose waiting table
is the one its own load has just put there, and `Dm.FinishReload`, which a
caller uses only after it has read the waiting table (`Dm.WaitingTable`)
and wants it live, as DN12 rule 2 and DN10's build do. The attr column's
second place says whether a table waits (`DmDevInfo.Waiting`). Reason: a
dm-linear whose reload onto the side device stopped after its load, and
that the next request wants on its dm-error again, would be put on the
side's data by a plain resume; one rule in the wrapper covers every resume
of both roles, and one added later cannot forget it.

On the dn, the build phase first finishes on its dm-error a per-CN linear
whose own dm-error waits (DN10), then reloads a device whose live table is
not the one it wants and resumes one whose live table is, a fenced linear
inside its cutover window aside; the step before the sweep's first layer
reloads onto its dm-error a suspended linear it is about to remove or
unexport, and resumes, on whatever table is live, every other suspended
device of the node's under an export it is about to remove (DN6); the sweep
of a side that plays no migration source finishes a fence cut after its
load on any per-CN dm-linear of the side it finds suspended, and ends the
suspension of any other onto a table its held IO may go to, leaving the
rest for the build phase's reload (DN12 rule 2); and the sweep's removal of
a dm device of any kind resumes one it finds suspended, on whatever table
is live, before the `dmsetup remove`, which does not succeed on a suspended
device (`removeDm`). The cn's paths are `cnagent.md` CN16's. The rule is
the wrappers', so it holds for every reload of either role, the ones that
fence nothing — a grow, a repoint — included, and [D12]'s bound on a
suspension holds only as far as the reloads succeed.

**A refusal a caller decides by is typed.** A command that fails comes back
as an error of its own type (`CmdError`): its text is the command line and
the tool's own output, word for word, for the logs and, cut to the row
text cap of `architecture.md`, Live-state reporting, for the rows'
details, and it also carries the exit status and, for a dmsetup refusal,
the errno
the output names. That errno is read from the output in one place, the
wrapper's own table of the tool's words in the C locale, the one every
command runs in (`osclient.md`, RunCommand), and a caller asks the type
(`IsNoData`, `IsExists`, `IsBusy`, `IsNoDevice`), never the text: ENODATA,
with which dm-thin refuses a thin table whose id its pool does not hold
(`cnagent.md` CN14); EEXIST, with which a thin create or snapshot message
meets an id the pool holds already (`cnagent.md` CN14); EBUSY, with which a
metadata-snapshot reserve meets a reservation already held (`cnagent.md`
CN25); and ENXIO, the kernel's answer to a `dmsetup info` of a name no
device has, which dmsetup words in its own line, "Device does not exist.":
the one failure `Dm.Info` and `Dm.InfoDevNo` read as a device that is not
there (SH15). A run that never reported — killed, or never started —
refused nothing and carries no errno, whatever it printed first. No caller
of the agent reads a refusal's text to decide. Reason: a tool's wording is
no contract; one wrapper maps it, and a change of it is fixed there, while
a decision built on the text goes wrong silently. The one exception is the
md replay (CM5), which tests mdadm itself: it judges a refused start by
mdadm's own words for its degraded gate (`mdadmGateWords`), and a change of
those words fails the replay loudly rather than silently.

SH15. Every wrapper call wraps its ctx with a deadline of `CmdSoftTimeout`
before calling the `OsClient` (the soft/hard timeout contract of
`architecture.md`, Common validation; `osclient.md`, RunCommand, handles
SIGTERM and SIGKILL). A role package that calls the `OsClient` directly
instead of through a wrapper — `cnagent.md` CN25's read of the `thin_dump`
file, and the dn's raw-device `ReadBlockDirect`/`WriteBlock` calls of the
[D13] disk metadata (`DiskMeta`) — takes the same bound from
the exported
`agent.CmdCtx`. Of the shared wrappers, `Dm.DiscardRanges` is the one call
that passes its caller's ctx on unchanged, and `cnagent.md` CN14's discard
of a deleted thin volume, which calls `OsClient.DiscardRanges` directly for
the count of chunks it sent, passes its pass's ctx on unchanged too: the
`OsClient` bounds its wait for a slot, and waits for each discard it sends
as long as the kernel takes (`osclient.md`, DiscardRanges), so a deadline
would only cut the list between chunks, which the pass's chunk count
already bounds. The cn's md wrapper runs an array's `--create` and
`--assemble`, the forced one's included, under `MdBuildTimeout` in place
of `CmdSoftTimeout` (`agent.Cmd.RunOkFor`), the hard stop following as for
every command: on a node that builds many arrays at once an assembly can
outlast the soft timeout, and a stop once md holds a member leaves the
array inactive (`cnagent.md` CN12); the node check's md replay runs its
create and assembly through the same wrapper, under the same bound. The
md wrapper passes its caller's ctx on unchanged to three in-process calls,
as `Dm.DiscardRanges` does — the superblock reads of `Md.ReadMember` and
the md sysfs writes of `Md.SetSyncAction` and `Md.SetSyncMin` (`cnagent.md`
CN12) — where a deadline would bound only the wait before the syscall
starts (below); its sysfs reads, of `Md.Gone`, `Md.Holders`, `Md.ArrayUuid`
and the walk, go through `agent.Cmd`'s attribute and directory reads, which
take the command bound (`cmdCtx`) as every such read does. The bound holds in full only for a child the signals end. A
dial (`NvmeHost.Dial`) runs in the agent's own process and ends at the
timeout its caller passes or at the deadline, whichever comes first
(`osclient.md`, DialTcp). The node check and the gather take the same bound
from `agent.CmdCtx` for their reads and commands (CM5, CM6), but for the md
replay's superblock reads, which `Md.ReadMember` makes on the check's ctx
unchanged, as above, and for three that can take longer than the soft
timeout and run under a bound of their own: the gather's detached children
(`osclient.md`, StartDetached), which nothing waits for, under the gather's
deadline, its read of the agent's log, under a second bound of that length,
and the md replay's wait for udev after each mdadm call, under the wait's
own timeout. An in-process `OsClient` call — a directory listing, a
modification-time read, a device-number read, a file, proto or block read
or write — is bounded only until its syscall starts: its ctx is checked
once, before it (`osclient.md`, ReadFile / WriteFile / WriteFileDirect; for
a listing, `osclient.md`, ReadDir; for a modification-time read,
`osclient.md`, ReadMtime; for a device-number read, `osclient.md`,
ReadDevNo). A child blocked in an uninterruptible kernel wait is not
bounded at all: both signals are delivered, and the call returns, and gives
back its `OsClient` slot, only when the kernel does (an `nvme disconnect`
whose target vanishes mid-delete waits out the kernel's admin timeout;
`cnagent.md` CN10 runs the cn sweep's off the locks, while the cn build's
dead-path disconnect and the dn sweep's source-connection disconnect still
run under them — Known limits).

**A command that was killed did not answer, and "did not answer" is not
"absent".** `OsClient.RunCommand` returns an exit code of -1 with a non-nil
error when the process never reported — killed at the soft timeout, killed
at the hard timeout, failed to start, ctx cancelled, semaphore refused — and
an exit code above zero when the tool ran and answered "no".
`agent.Reported` (a nil error, or an exit code above zero) is the single
test, and `osBase.runProbe` is the one probe wrapper that applies it to a
probe whose non-zero exit means "not there" (the cn's whole-node dm
listings apply it under their own rule, `osclient.md`, RunCommand): a
probe that did not answer returns an **error**, never a "not there".
`Dm.Info` and `Dm.InfoDevNo` keep a stricter rule: dmsetup exits 1 both
for a device that is not there and for a read that failed, as one that
cannot reach the driver, so they read as absent only the typed refusal
that says the device does not exist (OS wrappers, "A refusal a caller
decides by is typed"), and every other failure, a reported one included,
is an error. The
distinction is not cosmetic. A killed command may still have completed in
the kernel — the ioctl finishes regardless of the signal — so the only thing
a caller learns from a kill is that it must probe again; and a caller that
reads a kill as "absent" skips the removal, forgets the object and never
enumerates it again, which is the leak the sweep exists to end (DN6).
`Dm.BlkZeroout` applies `agent.Reported` as well and is not a probe: it
hands the verdict back as `answered`, so DN9's zeroing loop can tell a batch
the soft timeout killed from one the tool refused.

These primitives must honour it, because each one's caller answers an
"absent" with a removal, with a decision that can destroy data, or —
`dirMtime`'s — with a clean verdict or a re-sent `SyncupDn` or `SyncupCn`:

* `Dm.Info`, whose "absent" answer gates `FreeSide` and `FreeCloneMeta`
  (DN6's record rule);
* `osBase.listDir` and the `dirExists` above it, the listing of the nvmet
  configfs tree in the agent's own process (`OsClient.ReadDir`, SH18),
  which `Nvmet.RemoveSubsystem` and `RemovePortLink` walk their children
  through and the sweeps enumerate the tree through: only a directory that
  is not there is absent, and a listing that failed otherwise, read as an
  empty directory, would make a removal skip every object in it, a sweep
  see no export, and `Nvmet.EnsureSubsystem` and `ProbeSubsystem` see no
  allowed host, so that a subsystem that is to admit no host keeps a
  retired one admitted while both read it converged;
* `osBase.dirMtime` beside them, the read in the agent's own process
  (`OsClient.ReadMtime`) behind `Nvmet.SubsysMtime`, DN6's age of an export
  without namespace one: a subsystem directory that reads absent is passed
  over and is no leftover, so only `fs.ErrNotExist` is absent, and a read
  that failed otherwise or did not answer is named as a failed enumeration
  instead, and the verdict is not clean; and behind the port probe's test
  of whether the port's directory is there (`Nvmet.ProbePortState`,
  SH31), where a port directory read as absent would make a read's
  verdict re-send a `SyncupDn` or `SyncupCn` for a port that is there;
* `Md.Detail`, a lookup in an `Md.Walk` of "/sys/block" through
  `Cmd.ListDir` and `readAttrStrict` (`cnagent.md` CN12), whose "absent"
  sends `ensureGroup` into an assembly;
* `Md.ReadMember` (`cnagent.md` CN12, The superblock read: the read of a
  member's superblock area, on a leg whose DN side is gone, can fail or not
  answer — and a read that failed taken as "no superblock" would make
  `assembleGroup` run `mdadm --create --assume-clean` over live data);
* `Md.NameInUse` (`cnagent.md` CN12: an `lsblk` of the array's node under
  "/dev/md" whose "not in use" is what lets `assembleGroup` run
  `mdadm --create --assume-clean` beside an array already running under
  that name).

`NvmeHost.readTrimmed` follows the same rule from the other side of the
fence: it reads sysfs rather than running a tool, so **only** a not-exist
error is "absent" and every other read failure is an error — the nvme class
directories under "/sys/class" can stall while a controller is mid-reset,
and a stalled read taken as absence would report a live subsystem as not
connected (SH20); in the cn's lookups, a subsystem whose "subsysnqn" read
failed, passed over as another NQN's, would send the connect step after
sides whose controllers are live (`cnagent.md` CN10). The read under it,
`osBase.readAttrStrict`, carries the rule for the other strict reads besides
`Md.Detail`'s above, among them: `Nvmet.NsDevicePath` (a namespace's
"device_path", by which the cn sweep attributes a host-facing subsystem no
stored request claims — a namespace over another device makes it foreign,
and a read taken as absent could leave only the model to decide and get a
dnv-model subsystem removed, `cnagent.md` CN21 — and by which DN6 attributes
a `SideToCnNqn` export: an export whose read did not answer is left alone
for that pass, as a foreign one is, and named as a failed enumeration; and
by which DN6's step before the first layer finds the device a migration
source export serves: a read that did not answer stops the descent before
L1, so no layer runs), `Nvmet.NsAnaGrpId` (a namespace's "ana_grpid", by
which DN13 reads, in a destination pass whose step stopped, whether a per-CN
stack serves through the dm-clone: a group read that did not answer, taken
as not optimized, would reload the leg's only serving path onto its
dm-error), `Nvmet.SubsysModel` (a subsystem's "attr_model", by which the cn
sweep calls a subsystem with no namespace device dnv's: a read that did not
answer is not ours for the pass and named, `cnagent.md` CN21), the "enable"
reads of `Nvmet.RemoveNamespace` and `RemoveSubsystem` (an "absent" would
skip the disabling write and the rmdir of a namespace the kernel still has
enabled), the attribute reads of `Nvmet.ProbeNamespace` (a namespace's path,
identity, "enable" and "ana_grpid", SH31: an empty path read beside an
enable that answered would make `EnsureNamespace` disable a live export's
namespace, and an empty enable would make a cn step move a serving
namespace's ANA group), the attribute reads of `Nvmet.ProbePortState` (SH31:
a group whose state read did not answer, read as absent, would make a read's
verdict re-send a `SyncupDn` or `SyncupCn` for a port that is there) and,
through `Cmd.ReadAttr`, the md sysfs reads of `Md.ListArrays` and `Md.Gone`
(`cnagent.md` CN12: an array read as absent, or as gone, would let the sweep
disconnect a leg under a live array).

The listings the agent makes in its own process honour the file-read half
of the same rule (`osclient.md`, RunCommand): `Cmd.ListDir`, through which
the md walk (`cnagent.md` CN12) lists sysfs,
`NvmeHost`'s listings of the nvme class directories, which its walk makes
beside the `NvmeHost.readTrimmed` reads, and `Nvmet`'s listings of the
configfs tree (above).

SH16. **Convergence is probe-first.** Every `Ensure*` helper reads current
state and mutates only differences; an equal-revision re-apply on a live,
converged object issues no mutating command. This is what makes re-applies
safe: gratuitous re-writes of live objects are not no-ops (re-linking a
live port-to-subsystem link or reloading a live dm table stalls host IO).

SH17. Probing follows these conventions: the probe commands — the dn's are
`dmsetup info`, `dmsetup status`, `dmsetup table` and `dmsetup ls`, and
`lsblk` for a device's number, since it lists the nvmet configfs tree,
sysfs and its local store in its own process (`OsClient.ReadDir`, SH18)
and reads there too a subsystem directory's age and, in
the port probe, whether its port's directory is there (`OsClient.ReadMtime`,
SH18), and the size and the logical block size of its `--disk`: the number
of the device the `--disk` path names (`OsClient.ReadDevNo`), then the size
sysfs keeps under that number, the file `lsblk` reads it from, and the
logical block size its `queue/` directory keeps; the cn's are `cnagent.md`
CN28's, and CN12's superblock read and `lsblk` of the array node — the walk
of "/sys/class/nvme-subsystem" and "/sys/class/nvme" for every nvme host fact —
the namespace device, controller liveness and ANA state alike (SH20,
`cnagent.md` CN12 and CN28) — configfs **reads** for nvmet, and for the
DN's [D13] metadata a read of the disk header with O_DIRECT
(`ReadBlockDirect`), as is the read of the header and both slots that a
load of the table makes when none is loaded (DN18). No LVM report is probed
anywhere ([D14]). A partition has no `queue/`, and a `partition` file under
the number marks one: its block size read goes on through `..`, which the
kernel resolves in the disk's directory once it has followed the number's
link to the partition's own, which lies there; a path cleaned as text would
drop that step and read nothing. Reason for the disk's sizes: every
background read of a DN reads them, and a read in the agent's own process
costs far less than a process, which on a node of many dn agents waits for
its turn on the CPU.
These commands create, change and remove nothing; the one file a read writes
itself is the store's probe file while the store refuses writes, which the
read removes once the write holds (DN18), a file of the agent's own store
and no object of the node. And a status read is not always free of writes. A
thin pool's status read carries the `--noflush` flag, which makes the kernel
skip the commit of the pool's metadata it otherwise makes first. Reason:
once its metadata has changed since the pool device was set up, a thin
pool's commit flushes its data device first, which reaches every leg the
pool sits on, so in a migration gap a read that committed would wait on the
leg with no usable path while the cn agent's read or converge that made it
holds its cntlr lock (`cnagent.md` CN1; `architecture.md`, Known limits).
With the flag the counts are the open transaction's: a data block freed
since dm-thin's last commit already counts free, and a metadata block freed
since then counts used until the next commit, so the thin-pool auto-grow
(`dnv-worker.md` AR6) grows metadata at most a little earlier than the
committed counts would, and data no differently. A read with the flag still
takes the pool's metadata lock for reading, so it waits behind a commit
already running on that pool, and on that commit's IO. A dm-clone's status
read carries the flag too, so it commits nothing and waits on no flush of
the clone's destination, which a commit of the clone's metadata makes first;
its counts are those of memory, which dm-clone commits on its own about
once a second. A converge's or a read's status read of a dm-clone that
finds the copy whole is followed by one read without the flag
(`Dm.CloneStatus`), whose commit flushes the destination and records the
last copied regions, and its line is the answer; when that read fails,
the status read fails with it and answers no line, so a row reports the
error and never the line read with the flag. The reads inside a bitmap
chunk's apply, which report nothing, take the read with the flag alone
(`agent.ApplySkipRanges`). Reason: the clone drain
and a migration's finish act on a report that says the copy is whole
(`dnv-worker.md`, The clone drain; `architecture.md`, Migrations), and a
node that died before that commit would come back with
those regions neither recorded as copied nor sure to be on the
destination; once the copy is whole the metadata no longer changes, so the
second read commits at most the last transaction. Probe
reads MUST tolerate padded or normalized read-back; compare canonically,
never byte-wise:

* "attr_serial" reads back space-padded — compare trimmed.
* "device_uuid" and "device_nguid" read back **dash-separated and
  lower-cased** whichever of the two accepted forms was written (the kernel
  prints them in its uuid format), while `DnNsIdentity` supplies the uuid
  dashed and the nguid bare. Both roles compare them through the one shared
  `agent.SameNsId` (strip the dashes, fold case). A byte-wise comparison
  reports a permanent difference on the nguid, which makes the converge
  disable the namespace, rewrite the attribute and re-enable it on
  **every** pass — an SH16 violation that drops a live export's namespace
  each time its side or cntlr converges — and makes every probe report the
  healthy namespace `RES_STATUS_ERROR`.

SH18. nvmet configfs access: attribute writes go through
`OsClient.WriteFileDirect` (the atomic replace of `WriteFile` cannot work on
configfs); directory and link operations go through `RunCommand` (`mkdir`,
`rmdir`, `ln -s`, `rm`); attribute reads through `ReadFile`; a directory's
modification time through `OsClient.ReadMtime`, in the agent's own process:
on the dn a subsystem directory's, for its age, and never an "attr_*"
file's, whose lookup moves the directory's time on a kernel that stamps the
directory on an attribute lookup, on both agents the agent's own port
directory's, for whether it is there (`Nvmet.ProbePort`,
`Nvmet.ProbePortState`), and each port's link of a subsystem whose queue cap
is about to be written, for whether the subsystem is linked there (SH32);
and directory listings through `OsClient.ReadDir`, in the agent's own
process too, where only a directory that is not there reads as absent and
any other failure is an error naming the listing, never an empty directory.
Reason for the time read: it is no listing — it looks up the one directory
and opens nothing in it — and DN6 reads it for every export without
namespace one that a sweep meets, which every export is for a moment while
it is built or removed, so a child process for each time read would make a
burst of builds or removals cost a background read or a converge one child
per export in flight; and every background read of a DN or a CN probes the
agent's port, so a child for the port's directory would cost every such read
one more; like every in-process call, it is bounded only up to its syscall
(SH13). Reason for the listings in process: `ls` exits with the same status
for a directory that is not there and for one it cannot open, so only its
words could tell them apart, and a tool's words are no contract (OS
wrappers, "A refusal a caller decides by is typed"); a failed listing read
as an empty directory is the false absence SH15 forbids. The listing in
process tells them apart by the error alone, gives the names `ls` prints, in
the same order (byte order), and fails whole, with no names. It also gives a
name that starts with a dot, which `ls` would hide: dnv makes none, but
nvmet refuses none, so a link made by hand with such a name under a
subsystem's `allowed_hosts`, which admits its host, is unlinked by the
converge and named by the probe like any other entry. It costs less than a
child, but no listing is free: each still opens the directory, and the open
waits for the directory's lock (below), so the configfs listings a converge
or a background read makes are kept few. On the cn that holds every time: it
lists the subsystems directory once, and attributes every dn export, a
co-hosted dn agent's included, by its NQN alone (`cnagent.md`, CN21), so
what it lists follows the subsystems and transfers on the node, never the
slices of a pool; the listings that grow with the slice count are the sysfs
ones (`osclient.md`, ReadDir). On the dn, a sweep lists few configfs
directories as long as no export it meets without namespace one is older
than `DnExportOrphanGrace`: the attribution reads namespace one in process
and, for an export without it or whose namespace one has no device written,
the export's age in process too (DN6), so the number of listings a converge,
a background read or the node-level sweep makes then grows with neither the
slice count nor the number of agents on the kernel, and there too the
listings that grow with the slice count are the sysfs ones. The dn's
attribution lists a directory only for an export without namespace one, or
whose namespace one has no device written, that is older than the grace
(DN6): its namespaces, once each time a sweep meets it, and, when it has no
namespace at all or none with a device written, the port links — a listing
of the ports directory and one of each port's links, as many as the kernel
has ports — at most once a sweep. On a kernel that stamps the directory on
an attribute lookup no build in flight reads that old; Known limits names
when a live export reads old. No time limit bounds a configfs listing:
opening and closing a configfs directory wait for the directory's lock,
which a `mkdir`, `rmdir`, link or unlink in it holds for its whole run, and
no signal ends that wait, so a listing behind one holds its goroutine, and
the thread under it, until that call returns (SH13). `WriteFile` MUST NOT be
used on paths under "/sys/kernel/config".

SH19. `nvmet.go` owns the [D4] fixed-ANA-group model:

* `EnsurePort` creates the port directory of the calling agent's
  `--nvmet-port-id` (`NvmetPortId` by default) with that agent's
  `NvmeTrConf` attributes **and** the three fixed groups: it creates the
  group directories that do not exist, then writes "optimized",
  "non-optimized" and "inaccessible" into the three groups probe-first: a
  group already in its state is skipped, and one found in another state is
  rewritten by the next converge that runs `EnsurePort` (on the dn, a DN5
  converge whose `ProbePort` found the port short of correct). It is the
  only writer of an "ana_state"; no ANA transition ever writes one — those
  rewrite a namespace's "ana_grpid". Probe-first is also what lets two
  agents on one node co-own one port id (`architecture.md`, Disk node): the
  second one finds every attribute already as it wants it and writes
  nothing. That holds only while their `--tr-*` values agree — two agents
  sharing a port id with different transports would each try to rewrite
  the other's address attributes each time its DN or CN converges — so
  agents that need different transports need different
  `--nvmet-port-id`s.
* every ANA transition is `SetNsAnaGrpId` — a single `WriteFileDirect` of
  the namespace's "ana_grpid", valid on a live namespace because the
  target group always exists.
* the subsystem and namespace lifecycle helpers follow the build order of
  `architecture.md`, Data-plane device stacks; teardown is reverse order (port link removed first, then the
  namespace disabled and removed, then the allowed-hosts links, then the
  subsystem). Absent objects are skipped so a re-run after a crash is a
  no-op, but the "enable" read that decides whether the disable is needed
  is a **strict** one (SH15): a read that did not answer must not let the
  pass skip the disable and then remove a namespace the kernel still has
  enabled. `RemoveSubsystem` and `RemoveNamespace` both read it that way,
  and both propagate the error instead of continuing.

SH32. **The IO queue cap.** Every subsystem an agent of either role links
to its port — on the dn a side export or a migration source export, on the
cn a host-facing or a transfer subsystem — gets the agent's
`--nvmet-qid-max` (CM2) as its "attr_qid_max": the number of IO queues one
controller of it may create, each its own TCP connection. Without it nvmet
allows `NvmetQidMaxLimit` queues, and a host makes one per CPU up to that,
so each path of a large host would hold that many connections, standbys'
paths included. `Nvmet.EnsurePortLink` writes the cap just before it
links a subsystem not yet linked to the agent's port, and only when the cap
reads otherwise and the subsystem is linked to no port at all, this
agent's or another's on the kernel. Reason: nvmet sizes a controller's
queues when it makes the controller, and a write of the cap, even of the
value it holds, deletes every controller of the subsystem, which only a
port link lets exist, so the cap is written only where no controller can
exist yet. The cap is read strictly: a read that did not answer writes
nothing, and the link waits for a later converge. So a linked subsystem is
never rewritten: one linked before the cap changed, or linked by another
agent of the kernel with another cap, keeps its cap until it is unlinked
everywhere or removed. A cap of 0 writes none. A failed write fails the
link step, which the converge reports as it reports a failed link. Hosts
need no setting of their own: the target's cap binds every host, the
Kubernetes driver's connect included (`csi.md` CSI14). A kernel whose nvmet
has no "attr_qid_max" fails every first link while the cap is above 0; such
a node runs with `--nvmet-qid-max 0`.

SH34. **The host name.** Both size calls, `GetDnSize` (DN3) and the cn
role's `GetCnSize` (`cnagent.md` CN3), reply the machine's host name
beside the size: "/proc/sys/kernel/hostname", read through the OsClient
under the SH15 soft timeout on every call, trimmed of white space
(`HostName`). A read that fails gives an empty name and fails nothing:
the size is still answered, so a node created with a `location` never
depends on the read. Reason: the gateway takes the name as the default
`location` of a node created with none (`architecture.md`, Disk nodes),
which makes the nodes of one machine one failure domain; read at every
call, a renamed machine reports its new name to the next create, while a
node already created keeps its `location`. The agent judges nothing: the
gateway refuses a name that is no valid `location`.

SH20. `nvmehost.go`: `Connect` always passes `--fast_io_fail_tmo` set to
the timeout its caller gives and `--ctrl-loss-tmo` set to never give up,
the caller's hostnqn, and `--hostid` set to `common.NvmeHostId` of that
hostnqn — never the node-wide host id file, which the kernel's one-to-one
hostnqn-to-hostid rule turns into an EINVAL the moment anything else on the
node holds it. The cn agent's leg connections take their pool's
`event_threshold.leg_fast_io_fail_tmo` (`cnagent.md` CN10); every other
connection takes `DefaultNvmeFastIoFailTmo`: a clone source's, since one
source controller serves every clone of that source on the node, of
whichever pool (`cnagent.md` CN18), and a migration destination's
connection to its source disk node (DN13), since the side syncup carries
no pool setting. A timeout of zero is refused before nvme-cli runs:
nvme-cli does not pass a zero, so the kernel would keep its own default, a
timeout that never fails IO, on a connection that also never gives up. The
underscores in `--fast_io_fail_tmo` are nvme-cli's own spelling and must
not be "fixed" to dashes. `Disconnect` is `nvme disconnect --nqn`. The
connections the host holds are read from **sysfs**
("/sys/class/nvme-subsystem", "/sys/class/nvme") — a subsystem's namespace
device, controller liveness and per-path ANA state — because
`nvme list-subsys` carries none of the three, listing no namespaces at all
and no ANA state without a namespace block device argument (`cnagent.md`
CN12 and CN28).

Both agents read them through one code, the sysfs walk. The walk lists
"/sys/class/nvme-subsystem" and reads each entry's "subsysnqn", recording
each read that failed apart from one that found nothing. A lookup reads one
entry's directory: its namespace node, picked by "nsid" when the caller
names a namespace; whether that node's ng device is listed beside it,
taken from the names the listing holds, so at no read's cost, which
`cnagent.md` CN10's head wait judges; and of its controllers what its
caller reads — address, state and ANA state, with the transport where
`ListSubsys` reads it; for `HeldWithHostNqn` each controller's "hostnqn"
alone, up to the first that matches; for the cn's disconnect by controller
of a clone source every controller's "hostnqn", naming each that matches
(`CtrlHostNqnEach`; `cnagent.md` CN21); for `SubsysDevicePath` nothing.
`ListAllSubsys`, `ListSubsys`,
`HeldWithHostNqn` and `SubsysDevicePath` each fail on a listing they make
that failed, and each has its own rule for the reads past it:
`ListAllSubsys` fails on any failed "subsysnqn" read; `ListSubsys` walks
for each call, stops at the first match, and fails on a failed "subsysnqn"
read of an entry before the match and on any failed read inside the match;
`HeldWithHostNqn` fails on a failed "hostnqn" read before a match;
`SubsysDevicePath` reads nothing past its listing. A read that found
nothing fails none of the four. The cn's lookups record each failed read
and read on, under `cnagent.md` CN10's rule. The dn agent's lookups by NQN
are `ListSubsys` calls, each of which walks afresh. Reason: two codes that
read one entry's layout drift apart, and a change to one is easily missed
in the other.

Every read and listing of the walk carries the SH15 soft timeout: unlike
most of sysfs, the nvme class directories can stall while a controller is
mid-reset or being torn down, which is exactly when these probes run, and
no converge or background read — nor, through the DN1 and CN1 locks,
every converge and read that waits behind it — may be held on one. The
bound is on the read's own scheduling, not a magic abort of a read already
blocked inside the kernel.
`DisconnectDevice` is `nvme disconnect --device` for retiring **one**
controller of an NQN whose other paths must live — the two sides of
a migrating leg share a subsystem NQN (`architecture.md`, [D1]), so the cn
agent cannot use `--nqn` to drop a dead side or cut a live one
(`cnagent.md` CN10), nor to drop its own controllers of a clone source a
host stack on the same machine also holds (`cnagent.md` CN21); which
controller it selects,
and by which reads, is the cn role's rule (`cnagent.md`,
`NvmeHost.DisconnectDevice`).

### Bitmap-chunk store — `bitmap.go`

SH21. Implements the agent side of `architecture.md`, Bitmap push protocol:
persist the received `Push*BitmapRequest` verbatim at its `Local*BmPath`
(via `WriteProto`) **before** applying; the applied set is derived from the
files present, save those the startup reload leaves unloaded and those a
failed push left in place for a chunk outside the set, since a push whose
save fails adds nothing to it, and it still lists the migration chunks
whose files a removal that failed deleted (below). The set is reported as
`BitmapInfo.bm_idx_list` for a migration, keyed by the piece index, and
`BitmapInfo.chunk_id_list` for a clone, keyed by the `src_slice_idx` and
`bm_idx` pair that addresses the chunk. The file name carries that pair too,
but only as an address: the persisted request's CONTENT is what the startup
reload decodes it from. A file that reload leaves unloaded — one that does
not decode, DN2's skips while a `dn-*` or `side-*` file does not load, and
`cnagent.md` CN2's while a `cn-*` or `cntlr-*` file does not — is in no
applied set until a push rewrites it or a later restart loads it, unless
a migration push removes it first (DN15). A push whose save failed only at
the directory sync, after its rename, leaves its file in place and applies
nothing (DN15, `cnagent.md` CN22). A clone chunk then stays in the
applied set as it held it before that push: out of the set if it was out,
in it at the bytes it held if it was in, which for a chunk that grows in
place are its older bytes. A migration chunk is out of the set, as the
push took the chunk at its index out before its save (DN15). Either stays
so until a push rewrites the file or a later restart loads it, unless a
later migration push removes a migration chunk's file first (DN15). A
migration push whose removal fails leaves the applied set as it was, even
where it deleted some of the chunk files at its index and above, until a
push at or below their indexes takes them out of it or a restart reloads
the set from the files present (DN15, DN2).

SH22. Of `architecture.md`, raid0 bitmap math, this file holds the
migration's chunk placement (concatenation in `bm_idx` order,
`ChunkSet.ContiguousPrefix`, SH23), the store of a clone's chunks
(`CloneChunkSet`), each self-positioned by its `src_slice_idx` and `bm_idx`
pair at the fixed capacity `CloneBmChunkBytes`, and the
fully-skippable-region to discard range computation (`SkipRanges`,
`ApplySkipRanges`). Where a clone chunk's bits land, and the fold over the
source geometry, are the cn agent's (`cnagent.md`, Files). The single
wire-convention inversion
(**wire 1 = unwritten/skippable**) is *not* here: the one place that reads
the "written = 1" side of the convention is the thin-pool metadata
reader in `agent/cnagent/thinbm.go`, so that is where it inverts, exactly
once, and every chunk reaching this file is already in wire convention.
The dn supplies only the positioning parameters (it shifts by the leg's
`meta_blocks` first, `architecture.md`, Bitmap push protocol).

SH23. Migration chunks are interpretable only as a contiguous prefix from
`bm_idx` zero; the apply computation uses the longest contiguous prefix of
the applied set's chunks (`ChunkSet.ContiguousPrefix`, SH21). A push whose
save fails opens no gap: it takes the chunks at its index and above out of
the set before its save and is refused (DN15), so the set then ends below
that index until the worker pushes the piece again (`dnv-worker.md` BM6,
BM7). A gap opens where a chunk goes while chunks above it stay or are
saved after it, as with a startup reload that leaves a chunk's file
unloaded (SH21), a crash of the machine before a push's save holds
(DN15), or the two workers that both drive the side for a moment in an
ownership change (`dnv-worker.md` VW7), when one saves a piece above an
index from which a push of the other took the chunks out; it lasts until
a push at or below it removes the chunks above it (DN15). A saved chunk first takes
every chunk above it out of the set (DN15), so a piece is placed only
behind pieces of the same read or older chunks equal to them byte for
byte, never behind an older chunk of another length. The applied set still
reports every chunk in it, not only that prefix.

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
(unknown ⇒ reply `agent_reply.code` of `ReplyCodeUnknownObject`, `revision` zero, no info, and a stamp with no
observation time — the stream stays open); otherwise answer from the
object's latest observation (SH28) — its code in `agent_reply`, its
revision, its info as SH26 says, and the reply's stamp — then start the
object's background read when SH29 allows one. The round takes no lock of
the SH10 to SH13 hierarchy and reads nothing of the node.

SH26. Whether a reply carries the `*Info` is the contract's `show_info`
rule; the handler decides "changed" by a protobuf equality comparison of
the observation's `*Info` against the last info actually sent on this
stream. An object with no observation yet has no info to carry, so a
reply about it carries none; the first reply on a fresh stream that has
an observation to carry carries it, because no info has been sent on
that stream yet.

### Observations — `observation.go`

SH28. **The observation.** For every DN, side, CN and cntlr it holds, the
agent keeps in memory its latest observation (`architecture.md`, Live-state
reporting): the rows, the code, the revision of the request the agent held
for the object while the converge or read that made it ran, the time by the
node's clock when that converge or read ended, and the trace id of the call
whose converge or read made it. Once the agent has started (SH33), the four
check rounds and the four info reads (`GetDnInfo`, `GetSideInfo`,
`GetCnInfo`, `GetCntlrInfo`) answer from it alone: they take no lock of the
SH10 to SH13 hierarchy, read nothing of the node (but for an inspect call's
`GetDnInfo` or `GetCntlrInfo` with `read_io_stats`, which also reads the
device counters at the call, still with no lock of the hierarchy and storing
nothing: DN16, `cnagent.md` CN23), and put in the reply its stamp
(`ObsStamp`) — the observation's time and trace id, the agent's clock as it
answers, the start of a converge of the object in flight (SH30), unset when
none is, and the agent's start time (SH33). An info read starts no read. An
object the agent holds but has no observation of yet is answered with code
zero, revision zero and no observation time; how the worker judges such a
reply is `dnv-worker.md` HL7.

The end of every converge stores an observation before its locks go: a
syncup's, the startup reconcile's for each object it converges, and the
DN12 fence timer's. It holds the rows and the
code the converge's own reply carries, or would carry where no reply is
sent, and the revision of the request it converged. A converge whose call
was cut off stores none: every command after the cut fails at once, so
its rows tell of the cut and not of the node. The object keeps the
observation it had before the syncup until another converge or a read
stores one, and a round that answers from it brings the syncup again when
its revision or code calls for one (`dnv-worker.md` RW4). A round that
finds it too old brings none (`dnv-worker.md` HL7), and a read that round
starts stores the node's state at the revision the agent now holds, the
cut-off syncup's own (SH8), so the rounds after it answer at that
revision, and the syncup comes again once that read's verdict names what
the cut-off converge left not as wanted (SH31). A DN's or a CN's read
names the leftovers a cut-off sweep did not remove, and of its build only
the node's port (SH31, DN16, `cnagent.md` CN30), so the rest of a cut-off
DN or CN build waits for its desired revision to move on. A syncup's reply to a request
the agent accepted carries the stamp of the observation its converge
stored, with no converge start, and the time the agent saved the request
to its local store (SH5), which every accepted request has. A reply that
refuses the request, a gate's refusal or a failed save's (SH9), carries
its code and its revision alone — the stored request's, none for an
unknown object — with no rows, no bitmap info (`bm_info`,
`bm_info_list`), no stamp and no save time, and its call stores no
observation;
the refusal of an agent still starting carries no rows and no save time
either, and a stamp with no observation (SH33).
An object's observation times only increase: a time not later than
the stored one is stored as just after it, so equal times mean the same
observation.

Reason: a reply that waited for the object's lock behind a converge, or
for its own node reads on a loaded node, would make the
worker miss rounds, which sets health epochs and can fail a primary over
(`dnv-worker.md` HL1, HL2, AR10). A converge must store, because the
worker's next round after a syncup's reply would otherwise answer from the
observation before the converge, at the old revision, and make the worker
re-send the syncup every time (`dnv-worker.md` RW4).

SH29. **The background read.** A check round of an object the agent holds
starts a read of that object when no read of it runs, no converge of it is
in flight and no node-level syncup marks the node (SH30), the agent has
started (SH33), and, on the dn, the join of
SH27 has not begun. The read runs under `rootCtx` with the trace id of the
round that started it (SH24, SH27), so it outlives the round and its
stream. It holds the node read lock, plus the object's lock for a side or a
cntlr (SH11, SH12), which it takes only once it has found under the node
read lock that the agent still holds the object, so a read of an object
dropped meanwhile leaves no lock entry (Concurrency — `locks.go`). It runs
the probes and then the read-only verdict (DN16; `cnagent.md` CN23, CN30)
and stores the observation at its end, with the revision the agent held
when it took its locks, even when a listing did not answer, as the verdict
then says. A cancelled read stores nothing. At most one read of an object
runs at a time: a read counts as running until it stores its observation
or, storing none, until it ends. The dn enrolls
each read in its wait group, because a read runs child processes (SH27);
the cn joins none, as it joins only its checks of thin-pool metadata and
its store test loop: a read's children hold nothing a restarted agent
needs. Reason: the worker stays the only driver
of node reads, so the agent needs no period of its own and never learns the
cluster's interval. Cost: a round answers what an earlier read or converge
found, so a change on the node reaches the worker one round later than a
read in the round's own path would bring it.

SH30. **Converge marks.** A syncup marks a converge of its object in flight
as it arrives, then cancels the object's running read, and only then waits
for its locks; its mark ends once its converge has stored its observation,
or once its call has ended without one, as a refusal does.

A syncup that a gate refuses as it arrives marks nothing and cancels
nothing; its gates run again under its locks, and that run decides. That
is a node-level syncup (`SyncupDn`, `SyncupCn`) that the revision gate
(SH8) refuses against the request the agent holds for its DN or CN, a
`SyncupDn` that DN4's conf gate refuses, whether the agent holds the DN or
not, and a `SyncupSide` or `SyncupCntlr` for an object the agent holds
that any of its three gates refuses (DN8, `cnagent.md` CN8). The gates
run as the syncup arrives with no lock of the SH10 to SH13 hierarchy and
no read of the node. The held revision only grows, and what the other
gates read changes only under a node-level syncup, so the two runs differ
only when another syncup lands between them, which costs that one syncup a
wait for a read or one cancelled read. Reason: the worker
re-sends such a syncup every round — after an etcd restore, or over a bad
stored conf — and its cancel would stop each such round's read unless the
read beat the re-send, so the observation could go too old: a round on it
would then be a missed round, which brings no syncup and so lets its own
read end, and the object's health epoch would go on and off with no fault
on the node (`dnv-worker.md` HL7).

A node-level syncup that marks its object marks the node too, save one at
the revision the agent holds for its DN or CN, one that arrives while
the store's latest save failed (below), and, on a cn, a `SyncupCn` that
only adds cntlrs (below). The node's mark keeps every
read from starting until the syncup ends, and the syncup cancels every
read of the agent, each of which holds the node read lock its write lock
waits for. A node-level syncup at the held revision is the re-send the
worker issues on every round while the DN's or CN's code is not zero, as it is
while a leftover lasts (`dnv-worker.md` RW4): it marks its DN or CN and
cancels that object's read alone, and its write lock waits for the side or
cntlr reads that hold the node read lock when it asks for it; a side or
cntlr read a round starts after that waits for the node read lock until
the syncup ends, so it takes no lock ahead of the syncup. Reason: were
each re-send to cancel the side or cntlr reads and keep them from
starting, such a read would end only between two re-sends, none would
while a read takes longer than that, and the observations of sides and
cntlrs with no fault would go too old (`dnv-worker.md` HL7).

A `SyncupCn` newer than the held request that only adds cntlrs to it
(`cnagent.md` CN7) marks its CN and cancels the CN's own read alone, as
a re-send at the held revision does, and takes the node read lock, not
the write lock (`cnagent.md` CN1): it holds no cntlr's read off, and it
waits for no cntlr's read or converge, save as its read lock waits behind
a node-level syncup that asked for the write lock first, and for another
such syncup of its CN. One that no longer only adds cntlrs once
it holds that lock takes the write lock after it, with the CN's mark
alone, and so does one that arrives while the store's latest save failed
(below). Reason: a build of many pools brings one for each new cntlr, back
to back; were each to mark the node, cancel every read and wait for the
write lock behind the cntlr converges in flight, no read of a cntlr
built already would start or end while the build lasts, and their
observations would go too old (`dnv-worker.md` HL7). The disk node has
no such exception: each new side's `SyncupDn` marks the node as above.

While the store's latest save failed, of a request, a chunk or, on a cn, a
torn marks file or a term file, whatever its object (`Store.SaveFailing`, SH4), a syncup
that marks its object as it arrives marks that object alone and cancels no
read, its own object's included, whatever its revision: a node-level syncup
marks no node. It then waits for its locks behind the reads that hold them,
each of which runs bounded commands (SH13): a `SyncupSide` or `SyncupCntlr`
behind its object's read, a node-level syncup behind every read that holds
the node read lock when it asks for it, as one at the held revision does
(above), a `SyncupCn` that only adds cntlrs among them: it takes the write
lock in this state, since it cancels no read of its CN, which would
otherwise store over its observation beside it. A syncup a gate refuses as
it arrives still marks nothing. The
first save that succeeds ends the state; the probe of DN18 leaves it as it
is. Reason: the worker re-sends a request refused for a failed save round
after round (SH5), as it re-sends one a gate refuses, and nothing knows
before the save that the request will be refused; a cancel on each re-send
would stop the reads of every round that brings one, so the observations of
objects with no fault would go too old (`dnv-worker.md` HL7) and their
health epochs would go on and off. The state is the outcome of the latest
save, not a reading of the disk: a save that fails because its call was
cancelled or the SH4 bound ran out sets it on a healthy disk as a full or
read-only one does. It records no work owed and starts no retry. The second
state of SH4, which only the store row and its probe read (DN18), plays no
part here.

A background converge attempt, the DN12 fence timer's alone (the cn runs
none, `cnagent.md` CN10), marks its object before it waits for the
object's lock and cancels nothing. The
teardown of an object's state cancels its read and waits for nothing. The
converge start a reply reports (SH28) is when the object's own marks began
to stand without a break, so a node-level syncup shows as a converge start
only in its DN's or CN's replies: its mark of the node, where it makes one,
shows in no side's or cntlr's, though no read of them starts while it
stands. Reason: the worker's deadline cannot cut a lock wait, so a syncup
cancels a read rather than wait for all of its probes, and waits for it no
longer than its current command, save the side or cntlr reads a
node-level syncup at the held revision waits for and the reads a syncup
waits for while the store's latest save failed (above); the other lock
holders it may wait for are
the converges, the `Push*Bitmap` calls, the cn's bitmap reads and a zeroing
batch's volume-table update (DN9). Marking before the
cancel keeps a round in between from starting a read the lock might be
handed to first. A `Push*Bitmap` and the cn's bitmap reads cancel
nothing: they wait for a read as they wait for a converge.

SH31. **What a pass names for a re-send.** The worker re-sends a
`Syncup*` on a `Check*` reply's code, never on its rows (`dnv-worker.md`
RW4), and a read builds and rewrites nothing (SH29). So a verdict also
names what its pass found not as the desired state wants it, absent or
different, where a re-sent `Syncup*` of the same scope would cure it. For
a side and a cntlr both a converge and a read name it, each from the rows
it has just made, so the converge's own code names what its steps left
undone — a step whose command failed or was cut off by its own deadline
(SH15), a device left suspended, a namespace whose ANA move failed — and
the worker's next round sends the
`Syncup*` again; each role lists the rows, a side's in DN16 and a
cntlr's in `cnagent.md` CN30. On the dn the name is the only re-drive of
a build step that stopped short of an agent restart, whose reconcile
converges every side it holds again (DN2): the one background converge of
a side, the DN12 fence timer's, is armed only for a migration source's
window, never because a step stopped, though its converge runs that
source's steps again. An object that serves but differs, a
namespace whose ANA group is not the wanted one while the wanted one is
not optimized (`agent.AnaServesAsWanted`), reads `RES_STATUS_OK` with
`RES_REASON_DIFFERS` and the difference in its details; one that cannot
serve IO as wanted, a suspended device or a namespace wanted optimized
and not, which leaves the primary without its optimized path, reads
`RES_STATUS_ERROR`; both are named. A configfs read that does not answer
is an error, never an empty value (`agent.Nvmet.ProbeNamespace` reads
strictly): read as empty, it would make a converge disable a live
export's namespace or move a serving namespace's ANA group. A move to the
inaccessible group reads the namespace's group alone and is tried even
when that read does not answer, since inaccessible is the safe direction;
on a side, a per-CN export the pass wants inaccessible is moved so even
when the export's own step stopped at a read of another attribute
(DN10). A verdict names nothing a re-sent request
would refuse at a gate (DN8, SH9) or at `AllocSide`, nor what the
clone-metadata area would refuse as a destination's run (DN16), nothing the
design
holds back on purpose — a side still zeroing, a cntlr's layer whose own
layer below is not there (`cnagent.md` CN30), what the level switches off
— and no state a converge
does not cure, such as a dm-clone whose metadata is read-only (DN13). A
cntlr's cut error rows depart from this and from both channels naming a
row: a subsystem whose nvmet connections cannot be read, or that a
lockdown the lockdown file shows keeps from being ended, is named by a
read alone, though no converge cures a lockdown, so that the read's round
counts toward the failover the error row should bring (`cnagent.md` CN30,
CN33). A disk whose identity is not confirmed is named by DN6's record
step, for its own reason.

For a DN and a CN only the read names what this rule adds, a DN's in
DN16 and a CN's in `cnagent.md` CN30. The node's nvmet port follows one
rule on both roles (`agent.PortRedrive`): a missing port directory or ANA
group is named as absent; an ANA group whose "ana_state" reads other than
its fixed one, on a port whose transport attributes all match, as
differing, since nvmet takes an "ana_state" write whatever is linked to
the port and `EnsurePort` rewrites a state that differs; and a transport
attribute that differs while no subsystem is linked to the port, as
differing, since nvmet takes its write then and `EnsurePort` rewrites it.
A transport attribute that differs while a subsystem is linked is left to
the port row: nvmet refuses every transport-attribute write then (EACCES),
and `EnsurePort` stops at it, before the groups, so the probe does not
read the groups of such a port either. The port is read with strict reads
(`agent.Nvmet.ProbePortState`), so a read that did not answer is an
`ERROR` row naming the read and names nothing; the next read asks again.
The node's converge carries none of the port's names: it has just tried
to build them, and the read after it names them again.

What a verdict adds is rendered as an enumeration that did not answer is
(DN19): "enumeration failed" with the object's name, then "absent" or
"differs", or on a cntlr "pending" for a subsystem row with a stray
connection still there (`cnagent.md` CN33, CN30), with the row's or the
probe's words after it where it has some.
A piece that can never be built — a `mkdir` refused every time, say — is
re-sent on each round where the converge names it too, as a side's and a
cntlr's rows; a DN's or a CN's port, which only the read names, at most
every second round (`dnv-worker.md` RW4); each attempt is logged. Reason: without the name
in the code nothing would re-send the `Syncup*` until the object's revision
moved for another reason or the agent restarted, and an object a reboot or
one failed command left unbuilt or wrong would stay so.

## `cmd/dnv-agent` — cobra + viper

CM1. The binary is a cobra root command `dnv-agent` with four
subcommands: `dn` and `cn`, which serve the two agents (CM2 to CM4); `check`,
whose two subcommands `check dn` and `check cn` are the node check (CM5);
and `collect`, the gather (CM6). The root itself takes one flag, the
`--version` every program answers, which no subcommand takes
(`architecture.md`, Components: invocation reference). The node check and
the gather are one-shot tools of package `nodecheck`: they start no server,
and no agent runs them. The five subcommands that run, `dn`, `cn`,
`check dn`, `check cn` and `collect`, take no argument and refuse one, as
the other daemons do; the check and the gather refuse it with
`nodecheck.ExitNotRun` (CM5, CM6). A bool flag's value goes after `=`: a
word after a space is no value of the flag, so `check cn --md-replay false`
and `cn --ignore-host-disconnection false` are refused for the word
`false`, not run with the flag on (`cnagent.md` CN-CM1).
cobra and viper live in `cmd/` and in `ctl/`, dnvctl's command tree
(`dnvctl.md`, Files); both are direct dependencies (`dependencies.md`,
Direct dependencies).

CM2. Flags (`architecture.md`, Components: invocation reference; every flag
of the two roles is also settable via config file and environment through
viper). Both roles
take `--grpc-network` (the listen network) and `--grpc-address` (the gRPC
endpoint, required; the control plane stores it as the `addr_port` of
`DnConf`/`CnConf`); the four transport flags `--tr-type`, `--adr-fam`,
`--tr-addr` and `--tr-svc-id` of this agent's single nvmet port (its
`NvmeTrConf`, required; the transport conf the node is created with is the
operator's own input and may differ from these flags, `architecture.md`,
Components: invocation reference);
`--nvmet-port-id`, the configfs id of the nvmet port this agent converges
(several agents on one node's kernel take distinct ids, `architecture.md`,
Disk node; a value below one is refused, CM3); `--nvmet-qid-max`, the IO
queue cap the agent writes on each subsystem before it links it to the port
(SH32; `NvmetQidMax` by default, 0 writes none, and a value outside 0 to
`NvmetQidMaxLimit` is refused, CM3); `--local-store`, the
`localStorPrefix` of `common.NewNameFmt` (`DefaultLocalStorPrefix` by
default; the directory must exist before the agent starts, SH3);
`--log-level`, one of the three words of `log.md` R6, `info` by default; and
`--config`, an optional viper config file. The dn alone takes `--disk`, the
raw block device that carries the dnv disk format ([D13]; `diskmeta.go`),
required. The cn alone takes `--capacity` and `--ignore-host-disconnection`
(`cnagent.md` CN-CM1).

Running several agents on one node takes more than distinct port ids. Each
needs its own `--grpc-address`; two agents of the **same role** also need
their own `--local-store` — SH6 reads the store back by the role's kind
prefixes alone, so a dn and a cn agent may share one and two agents of one
role must not — and each dn agent its own `--disk`. The `--tr-*` values
follow the port id rather than the agent: distinct across port ids,
identical between the agents that co-own one (SH19). `architecture.md`,
Disk node, holds the sharing rule with its reasons, and the placement rule
that comes with a shared kernel: the `SideToCnNqn` export is keyed by the
leg and not by the dn, so two dn agents of one kernel must never hold the
two sides of one leg. The cn role's rule is stricter — at most one cn agent
per kernel (`architecture.md`, Controller node, common).

CM3. Viper binding per subcommand (`bindViper`): bind the command's flags,
set the environment prefix with the dash-to-underscore key replacer, enable
automatic environment reads, and when `--config` is set read that config
file. All value reads go through viper (so file and environment win per
viper precedence).

Five checks run **after** that resolution rather than through cobra's own
flag machinery, so that a config file or an environment variable is subject
to the same rule as a flag: `requireValues` over `requiredCommon` (the
values both roles must have, plus `--disk` for dn), the `--nvmet-port-id`
floor (`nvmetPortIdFromViper`), the `--nvmet-qid-max` range
(`nvmetQidMaxFromViper`), for the cn a `--capacity` from the flag, the
environment or a config file's string that is a plain unsigned decimal
number that fits 64 bits: digits alone, with no leading zero but in "0"
itself (`capacityFromViper`), and the `--log-level` word
(`common.ParseLogLevel`, `log.md` R6). A port id below one makes the
subcommand's
`RunE` return an error naming the floor and the value it got, a queue cap
outside 0 to `NvmetQidMaxLimit` one naming the range and the value as it was
given, and a capacity from those three sources that is not such a number, as
"500GiB", "1e12", "-1", "1.5", "0x100", "+5", "0100" or an empty string in a
config file, one naming the flag and the value as it was given, where
viper's read would turn some of them into zero, which the control plane
reads as no local opinion (`cnagent.md` CN3). `--capacity` is a string flag,
so pflag's own parse, which takes Go integer syntax, never runs on it, and
the flag is held to the same decimal rule as the environment and a config
file's string. A leading zero is refused rather than read as decimal, since
Go integer syntax, which pflag takes, and a YAML number both read it as
octal, so reading it as decimal would give one spelling two values. A config
file's YAML number is the one source with a syntax of its own: it reaches
the check as YAML decoded it, written out in decimal, so `capacity: 1e12`
there is taken as 1000000000000, `capacity: 0x100` as 256 and
`capacity: 0100` as 64, and one that is no whole number, as `capacity: 1.5`,
is refused. The cn's start check, a cause it finds while
`--ignore-host-disconnection` is not set, is a refusal of the same form,
after these checks and the start record (`cnagent.md` CN-CM2). The root
command sets `SilenceUsage`, so `dnv-agent` exits non-zero with no usage
dump, printing that message **twice** — cobra's own error line plus
`main`'s own print to stderr — which is what anything grepping the output
sees. For the port id and the queue cap it is the same rule, not the same
validation: a non-numeric `--nvmet-port-id` or `--nvmet-qid-max` **flag**
never reaches its check, because pflag rejects it at parse time, while
viper's integer read turns any non-numeric env or config value into zero,
which the port-id floor then reports as zero. The queue-cap check parses the
resolved value itself, so such a value is refused there rather than read as
zero, which would turn the cap off without a word. An **empty** env var is
ignored by viper, so an empty variable leaves the default standing. Every
flag's env spelling is the prefix plus the flag with dashes replaced by
underscores.

CM4. The `RunE` of `dn` and of `cn`: bind viper, then run CM3's checks —
`requireValues`, then the `--nvmet-port-id` floor and the `--nvmet-qid-max`
range, and for the cn the `--capacity` number, whose resolved values are
carried on to the constructor, then the `--log-level` word; set that level,
and watch SIGUSR1 and SIGUSR2 until the agent ends, under a trace id of the
watch's own, as the role's startup id is minted inside `agent.Serve`
(`log.md` R13); a ctx the first SIGINT or SIGTERM cancels,
which starts `Serve`'s bounded stop (Bootstrap and lifecycle), while a
second one ends the process at once with exit status 1, as every other dnv
daemon's second signal does (`signalContext`, `watchSignals`), skipping
SH27's join of background work; construct `common.NewNameFmt` over the
local store and the process's **single** `common.NewLimitedOsClient` (with
the default limit); log the start record, `agent.LogStartVersions`
(`log.md`, Agent start): the build version of the binary
(`common.BuildVersion`), the kernel release, and for the cn the version of
the mdadm it runs (`cnagent.md` CN-CM2), a read that fails logged in the
record, and the start going on, since no version the agent reads stops its
start (the kernel and the tools are the node check's to judge, CM5, save
the one kernel fact of the cn's start check), unlike CM3's checks of its
values; for the cn, run its start check, whether the
kernel can end an nvmet connection, which can end the start and decides
the cut mode (`cnagent.md` CN-CM2); build the role server
(`dnagent.NewDnAgentServer` / `cnagent.NewCnAgentServer`); call
`agent.Serve` with the role's prepare step (SH33) and reconcile, a register
func that calls `pb.RegisterDiskNodeAgentServer` (resp.
`pb.RegisterControllerNodeAgentServer`), and the role's SH27 background
waiter — the dn passes its `WaitBackground`, the cn its `WaitBackground`,
which joins its checks of thin-pool metadata and its store test loop alone
(its probers are
cancelled, never joined, and neither its sweep's background
`nvme disconnect` nor its background reads are joined — SH27). Transport is
plaintext (`grpc.md`, Wiring). No flag is marked required through cobra:
"required" is checked after the viper binding, so a config file or env var
satisfies it too (CM2, CM3).

CM5. **The node check.** `dnv-agent check dn` and `dnv-agent check cn`
read, as root and in the order of the rows below, the facts the role's
agent needs to work and dnv's safety rests on, and print one result for
each: what it read, its level, and for a warning or a failure one fix
line. A failure is a fact the agent cannot work without or that safety
rests on. A warning is one of four kinds (`nodecheck.Check`): a node
setting the check warns for rather than fails, which must still be set
(lvm2, mdadm.conf, a cn's md check timers of the system, the modules
loaded at boot, a cn kernel before 6.19,
where every controller node of the cluster must run one kernel series, and
a dn's `nvme_core.io_timeout` at the value that never times out); a known
limit, a disk whose IO size is above what nvmet-tcp takes, and a cn whose
host cut row finds a cause, checked with `--ignore-host-disconnection`
(`architecture.md`, Known limits); a fact outside what dnv is tested with
(the kernel series, the mdadm version, a dnv udev rule's text, a cn's
`nvme_core.io_timeout` other than the kernel's default); and a fact the
check could not read, whose detail starts "not read" and whose fix line
says how to read it by hand or what to do first. Each takes its role's
flags, bound through `bindViper` as the role binds them, so the agent's
own config file and command line serve its check; it runs no
`requireValues`, reads no `--log-level` and needs no cluster value;
`check dn` reads the one disk `--disk` names. It prints
text, or with `--output json` one JSON report for the suites. It exits
`nodecheck.ExitOk` when nothing failed, warnings allowed,
`nodecheck.ExitFailed` when a result failed, and `nodecheck.ExitNotRun`
when it could not run — not root, an output form it does not know, a flag
it cannot parse, a word given as an argument, or a bare `check` or a word
after it that names no role — by a `nodecheck.ExitError`, which `main`
turns into the exit status in place of cobra's error print. It logs at Warn (`log.md`
R6). Apart from the cn's md replay, and the cn's write cache row, which
makes a file and a loop device and removes both, it changes nothing on the
node. The rows, by role:

- the kernel release (`agent.KernelRelease`): below the oldest series with
  every feature both agents use fails, outside the tested series warns,
  each compared by series, never by build (`nodecheck` names both);
- cn only, md's side of the line from which md writes an array's logical
  block size into its superblock (`cnagent.md`, Known limits): md_mod's
  `check_new_feature` parameter present is that side, absent warns, as a
  setting to fix: every controller node of a cluster must run one kernel
  series, since a failover to a node before the line cannot start an array
  a node after it made; md_mod not loaded warns as not read;
- mdadm (`agent.MdadmVersion`): on a dn the absolute path the md assembly
  mask's rule imports must run, else it fails; on a cn the mdadm the agent
  runs by name must run, else it fails, and another version than the
  tested one warns;
- udev's version (`udevadm --version`): one older than `minUdevVersion`,
  the first that takes the shipped md array rule's link removal, fails,
  and so does a udevadm that does not run;
- the md assembly mask (`architecture.md`, Components: invocation
  reference), which must keep md's incremental assembly off a dnv leg. The
  check counts a mask in exactly two ways; a node with neither fails. The
  shipped mask rule is in effect: the file udev reads for `mdMaskRuleName`,
  found in udev's order of directories as its rule row finds it, a name that
  starts with "." skipped as udev skips it, byte for byte the shipped text.
  Or the configuration mdadm reads, in mdadm's order (/etc/mdadm.conf and
  its directory, else Debian's file and its directory, else
  /etc/mdadm.conf.d alone, a directory's name that starts with "." skipped
  as mdadm skips it), is in a strict form: its first AUTO line names no
  `homehost`, under which mdadm takes an array it judges the node's own, as
  a host's superblock carrying the node's name is, and every dnv array is
  under `HOMEHOST any`; the first word of that line that names each format
  (0.90, 1.x, ddf, imsm), as mdadm's autoline names them, or `all`, is a
  minus word, a `yes` or `no` before it, which ends mdadm's reading of the
  line, not being one; no POLICY line sets `auto=`, since the check does not
  judge POLICY lines; no ARRAY line matches by `devices=` or `super-minor=`
  with no uuid, by which mdadm assembles any device the line covers, which
  the check does not judge either, and which no line
  `mdadm --detail --brief` prints is; and no ARRAY line can match a dnv
  array, since mdadm assembles an array a line matches whatever AUTO says.
  The configuration's lines and words are read as mdadm reads them: the
  first AUTO line alone, a line that starts with a blank continuing the one
  before, quotes taken away, and a `#` that starts a comment only at a
  word's start; the `MDADM_CONF_AUTO` environment variable, whose words
  mdadm puts before the AUTO line's, is not read. An ARRAY line is read as
  mdadm's arrayline reads it: its device name is the first word, at any
  place, that starts with "/" or holds no "=", and its uuid is the first
  `uuid=` mdadm's parse takes. mdadm matches a line to an array by its uuid,
  its `devices=` or its super-minor, never by its name= or device name: a
  line with a uuid counts when the uuid is that of a dnv array running on
  the node, or when its name= or device name has the exact form of a dnv
  array's name (`common.CnMdArrayNameGlob`) or node, since such a line was
  copied from one and matches it by its uuid wherever the array's legs
  appear, a standby's among them; a name that only starts with "dnv-", as a
  node's own array's does on a host called "dnv-...", does not count by
  itself, since the match is on the exact form, while a line in that exact
  form counts even when its array runs here with no dnv member, as a dnv
  array udev assembled straight over a leg's NVMe device does. Any other
  rule or setting is no mask to the check, a hand-written rule, the stock
  rule hidden and an equivalent configuration among them: a rule's text
  cannot be judged soundly, since udev's order of a line's keys, its lookup
  of the program and its substitutions all stand between the text and what
  runs, and a correct node installs the shipped rules. The failure says why
  neither way counts and names the shipped rule's install. The shipped mask
  rests on the stock assembly rule skipping a device it marks not ready and
  sorting after it, as the tested distribution's mdadm ships that rule,
  which the check does not read;
- each of the three rules of `deploy/udev/` (`dmRuleName`, `mdMaskRuleName`,
  `mdArrayRuleName`): absent fails, and so does one masked by an empty file
  or a link to /dev/null of its name, which udev reads in its place,
  whatever else masks md; another text than the shipped one, byte for byte,
  warns; the texts are copies in the code that a unit test holds to the
  files;
- lvm2's scan, by lvm2's effective settings (`lvmconfig`): no devices file
  in use and no filter or global filter that rejects a dnv device by every
  name lvm2 reads it by warns, by lvm2's rule that a name's first matching
  item decides it and one accepting name accepts the device. lvm2 walks /dev
  whole and takes every link to a device as one more name, so the names are
  a dm device's /dev/mapper link, kernel node and /dev/block link (the dm
  rule keeps the /dev/disk links off it), an md array's /dev/md link, kernel
  node, /dev/block link and its /dev/disk/by-id links by name and by uuid,
  and the same names of a partition of one; a devices file lvm2 uses that
  cannot be read, with no filter that rejects, warns as not read; a node
  with no lvm2 passes;
- mdadm.conf's `AUTO -all`: a configuration not in the mask's strict form
  warns, and so does an ARRAY line of a dnv array, and one of the node's own
  arrays that no ARRAY line names, which `AUTO -all` then keeps from
  starting at boot;
- cn only, the system's md check timers (`mdCheckTimerUnits`;
  `architecture.md`, Components: invocation reference): for each, the unit
  file systemd loads, the first of its name in systemd's order of unit
  directories (`systemdUnitDirs`). A mask there, an empty file or a link to
  /dev/null, passes, and so does a timer with no file in any directory,
  which the node's mdadm does not ship. Any other file warns, as a setting
  to fix, and so does a mask under /run, which a reboot takes away; a file
  that cannot be read warns as not read. The row counts a mask alone, so a
  timer that is disabled, or that a drop-in changes, warns. It reads the
  files, not the units systemd has loaded, so a mask written by hand counts
  before systemd has loaded it, and it reads no check another job of the
  system starts;
- the kernel modules: one that must be loaded before the agent starts and
  is neither loaded nor built in, one the kernel loads on demand that the
  running release does not ship, nvmet's configfs tree missing, and native
  NVMe multipath off or not built (nvme_core without its multipath
  parameter) each fail; such a module, loaded by hand, that no
  modules-load file names, directly or as one a named module needs, warns;
- the role's commands, looked up by PATH as the agent runs them, and on a
  cn the flags of the thin tools' header read (`cnagent.md` CN14): each
  missing fails;
- `nvme_core.io_timeout`: the value that never times out fails on a cn,
  whose legs are NVMe connections, and warns on a dn, as a setting to fix;
  on a cn another value than the kernel's default warns;
- cn only, the cut of a removed host's nvmet connection, read as the cn
  agent's start check reads it (`agent.HostCutCauses`; `cnagent.md`
  CN-CM2): nvmet not loaded or configfs not mounted, debugfs not mounted at
  /sys/kernel/debug, nvmet without its debug directory, a lockdown the
  lockdown file shows or a read of these that did not answer fails, since
  the agent refuses to start there, and warns when the check is given
  `--ignore-host-disconnection`, under which the agent starts without the
  cut;
- cn only, the write cache loop device (`cnagent.md` CN15): the check makes
  the agent's folder (`common.CnWcacheDir`) when it is not there, writes a
  file of the device's size in it under a name the agent never uses, puts
  a loop device over it with `losetup --find --show`, reads its number,
  and reads that the device is over that file, holds at least
  `common.DmErrorWcSectors` and its write cache reads "write back", then
  detaches the device, removes the file, and the folder if it made
  it; a step that fails, or a cleanup that fails, fails the row, naming the
  step and what is left. Reason: while the agent cannot make that device,
  its td's dm-errors report no write cache, so a host that connects
  meanwhile reads its path as having none; a folder root cannot write or a
  loop device the kernel will not give shows before the agent runs;
- dn only, the disk's logical block size, read as the agent reads it
  (`Dm.DiskSizes`): any but `DnLogicalBlockSize` fails, as DN3 refuses it;
  and its best and minimum IO size (`Dm.IoSizes`): above
  `MaxNvmeTcpCmdBytes` warns, since nvmet passes them to every controller
  node a side of the disk is exported to, which raises its largest request
  to them past what nvmet-tcp takes; no `--disk` fails both.

`check cn --md-replay` runs the md replay last (`cnagent.MdReplay`), never
by default, on a spare machine: on two small loop devices, with the cn
agent's own `Md` calls, it creates an array, stops it, has one clean leg's
assembly refused with its superblock unchanged, assembles both, fails one
and stops the array, has the failed leg alone refused, starts the survivor
degraded and writes a block through it, has the array started from both
legs read that block, then zeroes the failed leg and starts the survivor
alone with the forced start's form; at each assembly the agent's model of
mdadm's start (`mdadmStarts`) must agree with what mdadm did, a refusal
must be mdadm's degraded gate's, and at each read of the legs the agent's
superblock reader (`Md.ReadMember`) must agree with mdadm's examine of
each, after the zero too, where both must find none. The examine names the
1.2 format after its mode words, as the agent's create, assemblies and zero
do (`cnagent.md` CN12, The superblock format; an add, which writes a
member's superblock too, names none, since mdadm refuses the flag in its
manage mode), and is judged by what it prints: named so, mdadm answers a
leg with no 1.2 superblock with exit status 0 and nothing on its output,
and no output of a run whose exit status is not 0 is trusted. No read of
the replay names a format to `--examine-bitmap` or `--examine-badblocks`,
on which mdadm 4.5 aborts or crashes with nothing on its output. It refuses
to start on a node that holds an md array over a dnv dm device, an earlier
replay's array, a dnv dm device, an nvmet subsystem under dnv's NQN prefix
or a file in the local store `--local-store` names, and when the mask row
failed; it stops at the first step that fails, always tears down, and names
what a teardown could not remove. The check and the gather catch SIGINT,
SIGTERM, SIGHUP and SIGQUIT (`toolSignals`): the first stops the replay at
its next step, later ones are ignored, so a hang-up of the session that
runs it still leaves its teardown to run; the teardown also finds by its
file a loop device losetup attached and did not print. Each step is one
result. It covers neither the bitmap re-add's range nor the fence order of
`integtest/md_fence_order.sh`, which need a writer in flight
(`architecture.md`, Known limits).

CM6. **The gather.** `dnv-agent collect` gathers, as root, the node's state
into one tar.gz built in memory and written once through the `OsClient`
(`nodecheck.Gather`), for a bug report, in this order: the versions (the
kernel release, the distribution's, mdadm's, nvme-cli's, dmsetup's, the thin
tools' and the agent's own build); the kernel log; md's array and member
attributes and each NVMe controller's state, transport, NQNs and paths' ANA
state from sysfs, and the device number each /dev/md link leads to, which
names an array beside its kernel node; dmsetup's listing, info and tables;
then the reads that can wait in the kernel; then the tail of the agent's
log, the last `gatherLogBytes` of `--log-file` or the last
`gatherJournalLines` records of `--journal-unit`, newest first, under a
bound of the deadline's length of its own, a read the bound cuts keeping
what it printed, the newest of the journal's, and saying it was cut (with
neither, the archive says it holds none), since dnv rotates no log (`log.md`
R2) and the archive and the memory it takes stay bounded; and last the local
store's file names, sizes and times, never their contents, each file read
whole in its own process for its size alone. Nothing that can wait in the
kernel runs in its own process, since one thread stuck in such a wait keeps
the whole process from exiting: `/proc/mdstat`, whose read takes md's bitmap
mutex, which md's bitmap daemon holds while it waits for an earlier bitmap
write stuck at a suspended or dead member, though a read does not wait while
md waits to update the superblock (seen with kernel 7.0.0-42,
`cnagent_integtest.md`, Lab facts); the nvmet configfs walk, whose listings
wait on a directory's lock that a `mkdir` or `rmdir` holds; each NVMe
controller's address, whose show takes nvme-tcp's queue lock; and each dm
device's status, always with `--noflush`, which still waits behind a commit
already running. Each runs as a detached child in a process group of its
own, its output in a file (`OsClient.StartDetached`), a few at a time; the
gather collects them until one shared deadline, `--deadline`, never waits
past it, names in the archive's read list each read that did not finish and
what it waits on, and each the deadline left unstarted, and only then kills
the group of each child still running, which takes effect once its wait
ends: a kill at the deadline would end a child whose wait a signal ends, a
shell's for its command among them, and its read would read as done. The
gather runs no mdadm read of the arrays: `mdadm --detail` loads a superblock
from a member device. Of sysfs, it reads in its own process only attributes
whose show function takes no sleeping lock, each checked in the kernel's
source: a member's dm name is not one, so the archive names a member by its
device number. It reads no member device and runs no examine. The configfs
walk reads no attribute of a subsystem's own directory, since such a read
moves the directory's time, which DN6's attribution of an export judges by,
and no host's key. The archive is its owner's alone, mode 0600, since it
holds the kernel log, which is root's alone on most distributions: it is
written into a directory of its own beside its path and moved to it, never
into it; an `--out` that names a directory, or a link to one, fails the
gather before it reads anything. It prints the archive's path, a warning
that the archive names hosts, NQNs and addresses, and each read that did not
finish; it exits `nodecheck.ExitOk` once the archive is written and
`nodecheck.ExitNotRun` when it could not run or write it, a flag it cannot
parse or a word given as an argument among them; it logs at Warn
(`log.md` R6). It does not call the gateway: an agent never does
(`layout.md`, Dependency rules).

## The dn role — package `dnagent`

### Files

`server.go` holds the `DnAgentServer` type, the lock mapping and the RPC
entry points other than the check streams of `check.go`; `diskmeta.go` the
[D13] on-disk format (header, A/B volume-table slots, extent and
clone-metadata allocators); `syncup_dn.go` and `syncup_side.go` the two
converges; `plan.go` the per-side desired-state plan derived from the
request; `migr.go` the source and destination choreography of
`architecture.md`, Migration, and the DN12 fence timer's converge;
`fence.go` the DN12 two-phase fence (window bookkeeping, timer, adoption,
settle); `zeroing.go` the DN9 side-provisioning registry and its
`blkdiscard --zeroout` batches; `push_migr_bm.go` the bitmap pushes;
`sweep.go` DN6 (the node's enumeration, the two scopes' wanted sets, the
claim rules, the layers and the record gate); `check.go` the check streams,
the background reads of a DN and of a side (SH29) and the converge marks
(SH30); `probe.go` the `DnInfo`/`SideInfo` probing.

### Server type and lock mapping

`DnAgentServer` embeds the generated unimplemented server and holds the
name formatter, the local store, the `DiskMeta`, the `Dm`, `Nvmet` and
`NvmeHost` wrappers — the `OsClient`-backed wrappers, no raw client field —
the `LockSet` (object key = the `LocalSidePath` id tuple), the `--disk`
path, the port conf (`--tr-*`, `--nvmet-port-id` and `--nvmet-qid-max` as
one `PortConf`), the per-object `ResInfo` trackers, each DN's and each
side's latest observation and running background read (SH28, SH29), the
converge marks (SH30), the per-side zeroing registry and its zeroing slots
(DN9), the startup state of SH33, and the SH27 background-task bookkeeping:
the `rootCtx` `Serve` hands it before the gRPC listener opens, the wait
group that `WaitBackground` waits on, and the mark that wait sets when it
begins, under the lock every registration and every fence-timer arming
takes, and never clears: from then on no task registers and no fence timer
is armed (SH27). The observations and the converge marks sit under that
same lock, so a round's test that no read and no converge of its object
runs and its start of a read are one step against a syncup's mark and its
cancel of that read (SH30).

DN1. Lock mapping (instantiates SH10 to SH13): `SyncupDn` and the startup
reconcile — node write; `SyncupSide`, `PushMigrBitmap`, a side's background
read, one DN12 fence-timer converge, and a DN9 zeroing
batch's volume-table update (try-acquire) — node read + that side's object
lock (key = `(cluster_id, dn_id, sp_id, side_id)`); a DN's background
read — node read; `GetDnSize`, `GetDnInfo`, `GetSideInfo` and every
`CheckDn` and `CheckSide` round — no lock of the hierarchy, nor the disk
counters an inspect call's `GetDnInfo` reads (DN16).
`SyncupDn` and `SyncupSide` cancel the reads SH30 names for each, as each
arrives and before it takes a lock.

### Startup reconcile

DN2. Enumerate the store (SH6). For each `dn-*` file: re-run the `SyncupDn`
converge (DN5 and DN6) from the stored request — **unless** its
`extent_size` is zero, which DN4's gate never persists. Such a file is
**loaded** into the in-memory DN set exactly
as read — not skipped like an unreadable one — and refused by `convergeDn`
instead, once per pass: a zero extent size is not a geometry any converge
may run on, so the converge stops before DN5 touches anything (no read of
the disk's size, no header read, the port left as found) and reports the
conf fault of `architecture.md`, Common validation, as one Error record
(msg "invalid stored conf", naming the cluster and the dn). The
`meta_info` of `RES_STATUS_ERROR` that `convergeDn` hands back names the
field as well, in the DN's observation the reconcile stores (SH28), until
the DN's first background read re-probes the header against the zero and
reports the meta row as a foreign disk on a formatted disk, as an
unformatted disk on a blank one. Refusing there rather than converging is
what keeps the fault legible: DN5's `EnsureFormatted` cannot confirm this
disk against a zero (a formatted one answers "foreign disk", a blank one
"extent_size is 0"), so a converge would bury the conf fault under an
identity error on every side of that DN instead of one record naming the
field. Loading rather than skipping is what keeps the fault harmless: with
no DN state in memory and no `dn-*` file left unread, every `side-*` file
of that node takes the pointer-absent branch below, and its request and its
bitmap chunks are deleted on the spot (SH7) — the agent would forget every
side it hosts, and every bitmap chunk it holds for them, because one field
of its parent is zero. It would not even remove their resources in
exchange: a DN that was never loaded gets no node-level sweep of its own
(DN6), and no other DN's sweep reaches them either — that sweep's
enumeration is filtered to its own dn id, and an export whose namespace
names another node's per-CN linear reads as **foreign** — so the dm
devices, exports and records would simply sit there with nothing on the
node naming them. A conf fault must destroy neither the desired state nor
the resources. So every side still in that DN's stored pointer list is left
**exactly as the restart found it**, neither converged nor swept: its
exports, dm devices, store file and extent record stay, and its stored
`migr-bm-*` chunks are loaded but applied to nothing. A side whose pointer
already left the list still has its **state** dropped as usual (SH7) — the
pointer check runs before the conf check — but the node-level sweep of that
DN is skipped along with everything else of it, so its dm devices and its
records are not removed until the conf is fixed: a leak, which is the side
of the trade a conf fault is allowed to fall on. The record step would free
nothing here even if it ran: it needs a confirmed disk, and a disk is
confirmed only against the identity a DN5 converge has asked for, which
this one stopped before asking (the probe above hands `DiskMeta` no
identity). There is no compatibility path: a cluster whose stored conf
carries zeros is refused loudly everywhere and has to be recreated.

A `dn-*` file that does not load — its reads fail (SH6) or it does not
decode — is skipped, and while one is unread, so is every `side-*` file and
`migr-bm-*` chunk whose DN is not loaded: a file that did not load names no
DN (SH6), so any of those sides may be one its list still names, and a list
that could not be read proves nothing about which sides left it. Skipped is
neither loaded nor deleted: none of them is converged, swept or applied,
and every one of those files stays on disk exactly as the restart found it
— loaded, each side would reach the pointer-absent branch below, which
would delete its request and its chunks for want of a list that could not
be read. Nor is anything hidden: with none of it in memory, once the agent
has started, the DN and each of those sides answer their Check rounds
`ReplyCodeUnknownObject` (SH25), and the worker re-sends each `Syncup*`
(`dnv-worker.md` RW4). A skipped `side-*` file that decodes keeps its
revision as the side's floor: until the agent accepts a request of the
side, a `SyncupSide` of it must reach that revision (SH8), as a cn does for
a cntlr file it skips with its CN (`cnagent.md` CN2). Reason: out of
memory the side would take a request of any revision, and at a change of
a pool's owner the old owner can still send an older one, which can name
an older primary and open the side to it again. Such a side also counts
as a side the node may still host (`knownSides`, DN6), so a `SyncupDn`
whose list lacks it, as an older one of the pool's old owner, removes and
frees nothing of it while it holds the floor: the disk node itself holds
no floor, and an older list would otherwise take a side made since. The
`SyncupDn` rewrites the file, and from there each skipped side the list
still names is where a lost `--local-store`
leaves one — known by its pointer alone (DN6) — until its `SyncupSide`,
which DN8 admits only after that `SyncupDn`, converges from the request it
carries and rewrites its file; that reply's `bm_info` acknowledges no
chunk, so the worker pushes each chunk of the migration again
(`dnv-worker.md` BM2; DN15). A skipped side the re-sent list no longer
names is in no list and not loaded, yet it holds its floor, so nothing of
it is removed or freed until a later start, whose pass finds its pointer
absent and drops its files (SH7) and whose node-level sweep then names its
resources, which the next `SyncupDn` removes (DN6; Known limits).

The order over the rest of the store is: the orphan `migr-bm-*` chunks are
**deleted** as the store is loaded, before any DN converges — a chunk not
skipped with its DN whose side is not loaded, and a chunk whose `migr_id`
no longer matches that side's stored `migr_dst_conf`; then every side whose
pointer is absent from its DN's stored `side_pointer_list` is dropped, then
each usable DN's node-level sweep runs with no removal: it runs P0 (DN6,
The layers), names what those sides left behind and what else the stored list
does not name, and removes no device and frees no record, then the remaining `side-*` files re-run the
`SyncupSide` converge (DN8 to DN14) from the stored request, whose own
sweep removes nothing either (below) — a converge that finds bytes of the
side still to zero while the request says `provisioned` false (re)starts
that side's DN9 zeroing goroutine, which is how provisioning resumes after
a restart (on a migration destination, only once it holds its run in the
clone-metadata area: a converge refused the run starts none, and the
converge that takes the run, which a re-sent `SyncupSide` brings, starts
it, DN13); one under `provisioned` true takes the count as complete and
writes it to its end, zeroing nothing (DN9, row 5); and one whose stored
length to zero DN8's side conf gate refuses converges and sweeps nothing of
that side. Then every chunk that was kept is re-applied (SH21 to SH23);
that step deletes nothing.

**The start removes nothing.** The local files may be older than the
node: a system disk put back from a backup while the data disk stays, old
files copied into the folder, a mount missing at one start and back at the
next. So the startup pass removes no device and frees no record, at the
node's level or at a side's: the node-level sweep of each DN names what the
stored list does not name, and a side's own sweep (DN6's Scope 2) removes
nothing until this process accepts a `SyncupSide` of that side
(`sideState.synced`) — in the startup converge and in the DN12 fence
timer's converge of a side loaded from its file it names its chain. Both
still run what removes nothing, so that no device stays suspended while
the start waits ([D12]): the side's transitions (`sidePreSteps`: the
fence's clear or end, the resume of a linear left suspended after its
window, the repoint of a wanted per-CN linear off a device the stored
plan does not want) and the park step
P0 of both scopes (a suspended per-CN linear the request does not name
goes onto its dm-error, a device a cut-off reload left suspended under an
export is resumed). A DN's removal is its `SyncupDn`'s sweep, which
carries the worker's list; a side's is the sweep of its converges from its
first `SyncupSide` of the process on, whose request is the worker's. A
side loaded from its file is no proof of its pool's migrations: until its
`SyncupSide`, the side counts as known by its pointer alone (`knownSides`),
so the migration objects of its pool and their clone-metadata records,
which wait for every side of the pool to be synced (`spFullyKnown`), are
neither removed nor named by any sweep, a `SyncupDn`'s included; the side's
own pass then names its wait while the node holds a migration device
(`DnMigrSrcName`, or a destination's dm-clone or its clone-metadata
wrapper), a migration source export of this disk node, a destination's
source connection that this agent opened, or a
clone-metadata record of its pool that no held side claims
(`migrHeldBack`), which brings its `SyncupSide`. The export is tested
apart from its device, as they are claimed apart (DN6): a side whose
stored level is `SP_LEVEL_NO_SIDE`, the one level that wants the source's device and no export, claims the device, and an
export left from a level below would otherwise name no wait and stay until
a `SyncupSide` of the pool's sides came for another reason. A
destination's source connection is tested apart from its dm-clone and its
wrapper too, though the three share one claim: a sweep whose host walk did
not answer, or whose read of the connection's host NQN did not, leaves the
connection in
place while it removes the dm-clone and the wrapper and frees the record
(DN6; Known limits), and a level that suppresses the destination role
keeps the record, claimed (DN6); when the agent restarts before a later
pass has disconnected it, the connection stands with nothing of its
migration beside it that names a wait. It is attributed as DN6 attributes
it, by the host NQN its controllers were opened with
(`NvmeHost.HeldWithHostNqn`), so a connection that another dn agent on the
kernel opened names no wait; a host NQN read that did not answer is named
as a failed enumeration (SH15), which brings the `SyncupSide` as the wait
does. What the start names is in the observations' codes, and the
revision of a file older than the worker's differs from the one it wants,
so the worker's first round sends the `Syncup*` (`dnv-worker.md` RW4); a
clean start stays clean. Reason: removal by an older list frees the
extents of every side made since, which in a pool without RAID loses the
group's data; an older side file's claims would let the first `SyncupDn`
tear down a live migration and free its clone-metadata run, which the
side's own syncup would then take afresh and copy over newer writes. One
hazard stays (`scope.md` entry "A disk node's agent that starts on older
local files builds old sides until the worker's first round"): an older
file of a side still
makes the start build that side as the file has it, until the worker's
first round sends its request, which waits while the control plane is
down; the operations document's rule is the guard (never put an agent's
local files back from an older copy). The chunks an older build left for a migration
under way at the upgrade are loaded and re-applied like any other, at the
places that build gave them; the first piece of the worker's that this
agent saves, one that is not byte for byte the chunk it holds at that
index, takes out every chunk at its index or above before its save (DN15).
A chunk whose side is not loaded is no orphan while a `side-*` file does
not load and the chunk's loaded DN still names its side: that file names no
side, so it may be this side's, and the chunk is skipped like the files of
a DN that did not load — neither loaded nor deleted. The chunk's side is
then where a lost `--local-store` leaves one, as above, until its
`SyncupSide` rewrites its file and the worker pushes the chunk again. A
chunk whose loaded DN no longer names its side is an orphan whatever
`side-*` file failed to decode: the side has left the list, and its chunks
go with it (SH7). Every other deletion — with the side that owns them (DN6,
SH7), on a destination's `migr_id` change (DN13), and in the side-level
sweep of a converge (DN6's Scope 2) once the side's request carries no
`migr_dst_conf` of the chunks' `migr_id` (the finish of `architecture.md`,
Migration; a level that only suppresses the destination role keeps them,
DN11) — names the files from the side's in-memory chunk set, keyed by the
one `migr_id` that set is tracking, so a file this process never loaded is
invisible to all of them, and a restart is the only place that can collect
it, save a push of a chunk that is not equal to the one held, which removes
its migration's chunk files at its index and above by their paths (DN15).
The reconcile holds the node write lock throughout, with the SH2 trace id,
while the agent answers that it is starting (SH33). Outside it, a side's
drop runs under `SyncupDn`'s node write lock, and DN13's deletions and the
sweep's inside a converge of the side — a `SyncupSide`'s or the DN12 fence
timer's — and a push's removal under the node read lock and the side's
object lock (DN1).

### `GetDnSize`

DN3. Read the byte size and the logical block size of the `--disk` device
(SH17); reply the size **minus `DnDataOffset`** — the byte size of the [D13]
data area, which is what the control plane divides by `extent_size`
(`architecture.md`, Size → extents). A size at or below `DnDataOffset` is a
"disk too small" error. A logical block size other than 512 bytes
(`common.DnLogicalBlockSize`) is refused, the error naming the size and the
fix: format the disk to 512-byte blocks with `nvme format`, or set its loop
device up with `losetup` without `-b` and without `--direct-io`, or with
`-b 512`. A loop device with direct IO and no `-b` takes the backing file's
direct-IO alignment as its block size, 4096 over a disk of 4 KiB sectors,
and `-b 512` turns its direct IO off there. Reason: every dm-error target dnv
builds, the per-CN dm-error of a standby or a fenced side (DN10, DN12)
and the cn agent's error devices, names no device, so it serves 512-byte
blocks whatever the disk under the leg; only over a disk of 512-byte blocks
is that the leg's own block size. A disk of larger blocks would need error
targets that carry the disk's block size, which dnv does not build. Failures
(bad disk, parse, too small, a block size other than 512) return a gRPC
Internal status (`architecture.md`, Common agent rules — this RPC has no
`AgentReply`), so the gateway registers no disk node on such a disk.
The reply also carries the machine's host name (SH34), whose read never
fails the call. `dn_id` may be zero (pre-registration call from the
gateway); it is for logging only. No locks, no store access.

### `SyncupDn`

DN4. Gate the revision (SH8) against the stored `SyncupDnRequest`. Then,
still with **zero** side effects, the **conf gate** of `architecture.md`,
Common validation: `agent.ValidateExtentSize` (Files) refuses a zero
`extent_size` with `ReplyCodeInvalidConf` and the message "invalid stored
conf: dn_bin_conf.extent_size is zero", echoing the **stored** revision so
the worker sees the request was not accepted, and writing one Error record
(msg "invalid stored conf") naming the cluster and the dn. `extent_size` is
what this disk's [D13] header is formatted with and what every side's runs
are carved out of, so a value this node substituted would be one the rest
of the cluster does not share; the control plane resolves it when it
*writes* the `ClusterConf`, and a zero arriving here is refused rather than
replaced. Placement is load-bearing: the gate sits **before** the
local-store save and before the request becomes the desired state, so
nothing is converged, no dm device is removed, no volume-table block is
written and no local-store file is touched. After the save it would
instead persist the zero, replacing any request accepted before it, and
the next startup reconcile would load that file and refuse it,
converging neither the DN nor its sides (DN2).
(DN5's header-identity guard is not this gate: it refuses a disk formatted
for another cluster, dn or extent size, which is a disk fact, not a conf
fact.)

A request both gates admit is saved at once, under the node write lock,
and only then becomes the DN's desired state (SH5). A save that fails
refuses it with `ReplyCodeSaveFailed` at the stored revision, zero for a
DN the agent does not hold, which it then still does not hold: the agent
keeps the request it held, and none of DN5 to DN7 runs.

DN5. Converge the once-per-DN base state of `architecture.md`, Disk node,
probe-first (SH16), building `DnInfo` as it goes:

* report the store row (DN18): OK here, since the converge runs only after
  its own save held, or at startup before any save;
* read the `--disk` device's size and logical block size (SH17) — to
  report `disk_info`, to give the disk counts of DN18 their total, and to
  hand the allocator the raw size, the one input the disk format itself
  does not carry (the extent count is that size minus `DnDataOffset`,
  divided by the **header's** `extent_size`). A logical block size other
  than 512 makes `disk_info` `RES_STATUS_ERROR` with DN3's refusal, and so
  does a read that did not answer, with its error. The two reads stand
  apart: a size read that did not answer still lets the format below run,
  and a block size read that did not answer does not.
* **the [D13] disk format.** Read the header block. Magic absent ⇒ the disk
  is blank, and it is formatted only when this pass's read found its logical
  block size 512 (DN3): otherwise the converge writes nothing to the disk
  and `meta_info` is `RES_STATUS_ERROR` with details "blank disk header;
  refusing to format" and DN3's refusal, or the read's error, and the next
  converge whose read answers 512 formats it. Reason: the format is where a
  disk enters use, and DN3's reason holds for every side carved from it. A
  disk already formatted converges as it would at 512, whatever its block
  size reads now up to the size of its header's direct reads
  (`common.DnHeaderSize`; above it, no read of its table answers: DN18,
  Known limits), and nothing of it is removed: a loop device set up again
  with `-b` over the same file holds the same table and the same sides'
  data, which stay in place with the sides' devices for the operator's fix
  and for a by-hand recovery. Until the device reads 512 again, by DN3's
  reason, its legs serve no controller node reliably: in an md-raid1 pool md
  on the controller node refuses them or fails them, and leg repair moves
  them; a `RedundNone` pool has neither md nor leg repair (`dnv-worker.md`
  AR8), so its leg stays so until the operator sets the device up at 512
  again (Known limits). Its `disk_info` reads DN3's refusal, an `ERROR` row,
  so the worker sets the node's `err_epoch`, which takes its capacity key
  and so every new side away from it (`dnv-worker.md` HL1;
  `architecture.md`, Capacity index keys), until the operator sets the
  device up again at 512. Nor is a blank disk formatted while a side device
  or clone-metadata wrapper maps it — the only devices dnv builds on the
  disk itself: a `dmsetup ls`, then a `dmsetup table` of every `DnSideName`
  and `DnMigrMetaDmName` on the node, whatever cluster or dn the name
  carries, compared against the disk's device number. A header can go blank
  under live side devices (one mistaken write over its header block is
  enough), and a fresh, empty table would hand their extents to the next
  side, which zeroes the part it must and serves them as its own. So while
  one of them maps the disk, or while any of those reads does not answer,
  the converge writes nothing to the disk and `meta_info` is
  `RES_STATUS_ERROR` with details "blank disk header; refusing to format"
  and the cause. This dn's DN6 sweep removes its own such devices once
  nothing wants them. A device named for another cluster or dn is not its to
  remove: while one maps the disk, the disk stays blank, `meta_info` names
  the first device that maps it and the DN's code is `ReplyCodeLeftover`
  (DN6's record step), in every `SyncupDn`'s reply and every observation of
  the DN, until an operator removes it. Nor is a blank disk formatted while
  the local store holds a side at `provisioned` true, read afresh from the
  store's side files (`Store.Paths`), or while that listing or one of those
  files does not answer or does not decode; the converge's `meta_info` then
  names the side, the file, or the store directory whose listing failed.
  Reason: dm devices do not survive a reboot, so after one a header blanked
  by a stray write has no device over it, while the stored sides still say
  the disk held their records; a format would take away the by-hand recovery
  of the old table and hand its extents to the next side. Sides not
  provisioned never refuse, since they hold no data yet. A DN's list of side
  pointers never refuses either, since a new disk's first `SyncupDn` can
  bring a list before any side is stored; it only lets pass a stored side
  that a DN this agent holds no longer lists, such as one whose state file
  the drop could not delete (SH7), which no one wants any more. While the
  format is refused the disk stays blank, so DN6's record step names it and
  the DN's code is `ReplyCodeLeftover`, as under a live device. Once no side
  device or clone-metadata wrapper maps the disk, and every side file of the
  store decodes and is either not provisioned or a side that a DN this agent
  holds no longer lists, the next converge whose reads all answer and whose
  block size read answers 512 formats. The format writes slot A with an
  empty table at the first sequence number **first**, then the header (a
  fresh `format_uuid` from the kernel's random source, the request's
  `cluster_id`, `dn_id` and `extent_size`, and the three layout fields; the
  two envelopes, what each holds and what makes a slot a candidate are
  `architecture.md`, Disk node's) — slot-A-before-header is what lets a load
  read a valid header with no valid slot as corruption, since a crash
  between the two writes leaves an inert slot rather than a header with no
  table. Magic present but CRC wrong, or a version this build does not read
  ⇒ **error**, and every later operation errors too — a corrupt header is
  never formatted over, and neither is one written under a version of the
  format this build does not read (`architecture.md`, [D13]): such a disk is
  refused until a build that reads its version serves it, or it is made
  again. The header is written here alone, so a disk keeps the version it
  was formatted with, and every table write keeps the disk's own version
  ([D13]). A header whose three layout fields are not
  this build's constants (`DnDataOffset`, `DnCloneMetaOffset`,
  `DnCloneMetaSize`) is refused the same way, naming the field, its value
  and the constant (`parseDnHeader`): every reader takes the layout from the
  constants, so such a disk would be read and written at the wrong places.
  Every disk any build formatted carries the constants. Magic present and
  valid ⇒ verify `cluster_id`, `dn_id` and `extent_size` match; a mismatch
  is a "foreign disk" error naming both identities, and the disk is
  **never** overwritten. `extent_size` is therefore immutable for the life
  of a format. A re-call on an already-converged disk issues **zero** writes
  (SH16).

  A rewrite of the volume table keeps every field this build does not know,
  in the table and in each side and clone-metadata record, as the slot held
  it: a read keeps the fields it does not know, and every mutation writes a
  copy of the table it read with its one change. Reason: the format lets a
  later build add a field with no new version ([D13]); a build meets such a
  field only when it replaces a newer one, a downgrade dnv does not support
  (`architecture.md`, Upgrade in lockstep), and even then its rewrite drops
  nothing it cannot judge, though the field keeps the value it had.

  The identity check is what makes the volume table this node's to build on
  and to change: handing out a record it already holds (`AllocSide`,
  `AllocCloneMeta` — an existing record's extents are this node's only if
  its table is) and every mutation (allocate, free, the DN9 zeroed-count
  updates, the DN6 record step) refuse on a disk whose identity this node
  has not confirmed, and so does DN9's re-read of the record before each
  zeroing batch (`LookupConfirmedSide`), so no batch is computed from
  another node's record. Confirming needs no read of its own: this converge
  hands `DiskMeta` the identity it asks for **before** it reads anything,
  one identity per disk node, which a converge of another disk node leaves
  as it is, and each of those operations is made for one disk node — the
  side's own or the migration's side's; the record step's frees are made
  for the disk node the header names (`Identity`), against every held
  disk node's list — and compares the header the table in memory was
  loaded under with the identity that disk node's converge asked for. So
  one header read that did not answer — this converge's at startup, say —
  leaves the disk unconfirmed only until a later read of it (a side
  converge's, a DN18 probe's) has answered, and a disk whose header names
  another cluster, dn or extent size is refused whether or not a check has
  answered. An agent that holds two disk nodes — an operator's mistake:
  its address created as a disk node of a second cluster, or two agents
  that share one folder of local files — serves each side only from a disk
  whose header names the side's own disk node, whichever of the two
  converged last, and the disk node the header does not name reads its
  disk as foreign, a meta row in error. For an address made a disk node of
  a second cluster, that row reaches the second cluster's worker and marks
  the node unhealthy there (`dnv-worker.md` HL1); for two agents that share
  a folder, the agent holds the other disk node from its file alone, and
  that disk node's worker reaches the other agent, so this row reaches no
  worker. While no read has answered, the DN6
  record step says so and the verdict is not clean, which re-drives this
  converge. The side converge's first look at the record, which fills the
  counters, and the DN18 side probe pass the check too
  (`LookupConfirmedSide`), so on another node's disk a record whose ids
  collide is the lookup's refusal, the side device row's error, and fills
  neither count: `zeroed_bytes` stays zero and `zero_bytes` the request's
  (DN9), so the worker's flip (`dnv-worker.md` RW18) never runs on another
  node's record; a table that holds no such record answers "absent"
  whoever's disk it is. The guard has to live at that layer rather
  than in the caller, because a failed DN converge does not stop the side
  converges that follow (DN19) — without it, a node pointed at another
  node's disk would report `meta_info` as `RES_STATUS_ERROR` and then
  allocate extents in that disk's volume table, or build its devices over
  the records that table holds, anyway.
* the disk counts of DN18, beside an OK meta row and before DN6's pointer
  diff and sweep, so the reply to a `SyncupDn` that drops a pointer still
  counts that side's record and says the side records do not match the
  new list.
* `EnsurePort` (SH19: the agent's `--nvmet-port-id` port, default
  `NvmetPortId`, from the `--tr-*` flags + the three fixed ANA groups).

DN6. **Removal is a sweep of actual minus desired, never a memory.**
`side_pointer_list` is authoritative (full sync, `architecture.md`, Common
agent rules). A pointer in the request without local state needs nothing
yet — resources come with its first `SyncupSide`; the accepted request
the agent holds for the DN is what makes the pointer *known* (DN8). A
side this process holds whose pointer has **left** the list is dropped
on the spot (SH7): its DN9 zeroing goroutine is cancelled **and waited
for**, its fence is cleared, and its `side-*` and `migr-bm-*` files, memory
entry and object lock are deleted. Nothing of it is removed from the node
at that point. The files deleted are the ones its memory entry names — the
request's own path and its chunk set's files — so a file no memory entry
names stays: a chunk DN2's reload skipped, or one a push left outside the
applied set when its save failed only at the directory sync (DN15), that
no push has rewritten or removed since; every file of a side DN2 skipped that no
`SyncupSide` has rebuilt, which the process does not hold at all; and the
`side-*` file a `SyncupSide` left for a side the process does not hold
when its save failed only at the directory sync (SH5). They wait for a
later restart (SH7). The pointer diff of a
`SyncupDn` also drops, under its node write lock, the object lock entry of
every pointer that left the list since the request the agent held for the
DN before this one, whether or not the agent holds that side: a
`SyncupSide` that DN8's gates admitted for a side the agent does not hold,
and whose save then failed, leaves the entry it created (Concurrency —
`locks.go`), and no teardown runs for a side never held.

What to remove is derived afterwards from the node itself: enumerate what
exists — `dmsetup ls`, the configfs subsystem listing, the walk of
"/sys/class/nvme-subsystem" — subtract what the desired state wants, remove
the rest top-down, and verify every removal with a probe.
`architecture.md`, Teardown by sweep, states the principle both roles share
— including why nothing about a failed removal may be remembered — and
what follows is the dn's instance of it. Every dnv name carries its own
ids, so a side the agent has already forgotten is still found by name —
which is what makes dropping the state first safe, and what a teardown
that deletes the state after a best-effort removal pass cannot do: when
every step of that pass only logs its failure, nothing ever enumerates the
object again.

**Scope 1, node-level.** Under the node write lock, in `SyncupDn` after the
DN converge, and in the startup reconcile after every DN has converged,
where it runs P0 and otherwise names what it would remove, removing no
device and freeing no record (DN2, The start removes nothing). Its
wanted set is empty for every side that is not in any authoritative list: a
`DnErrorName`/`DnLinearName`/`DnSideName` device whose `(sp_id, side_id)`
appears in no synced DN's `side_pointer_list`, in no side whose
stored request this process holds (a side whose file DN2's reload did not
load is on disk but held by none until its `SyncupSide`) **and** in no
side that holds a revision floor (DN2, DN8) goes — save a
`DnSideName` device while the sweep cannot settle every export of its sp and
no side of the sp anchors it (An sp waits for its exports, below) — together
with the migration objects no held side claims (once every side of their sp
this node may host is synced, below) and the exports this agent can attribute
to itself that name no side it must keep — a `SideToCnNqn` export carries no
dn id, so it is attributed before it is judged (below), or the sweep would
take a sibling agent's. It judges only the `SideToCnNqn` exports of an sp
this agent holds a device of or knows a side of. Reason: an agent that
judged every export on a kernel dozens of dn agents share would read the
whole configfs tree of exports on every pass, its siblings' included, though
it can own none of an sp it has nothing of. It never touches a side that
**is** in a pointer list, even when that side's file is absent (DN8): a node
that lost `--local-store` but kept its disk must rebuild those sides from
their records, and sweeping them would free the extents and send the next
`SyncupSide` through the provisioning protocol again, zeroing live data.
Nor, while such a side is not synced — its file absent or unreadable, or
loaded from its file and not yet synced by a `SyncupSide` of this process
(`sideState.synced`, DN2) — does it judge a migration object of that side's
sp: the migration objects follow the known-with-state rule of the
`CloneMetaRecord` (the record rule, below). Each names `(sp_id, migr_id)`
and no side, and the claim rule reads the held sides' requests only, so
while any side of its sp is not synced, "no held side claims it" proves
nothing — that side may be the one playing the migration. Judging them anyway, in the `SyncupDn` that brings a
lost store's pointer list back, would take a source's `DnMigrSrcName` and
its `MigrSrcNqn` export out from under the destination's dm-clone, whose
reads of every region not yet hydrated then fail on the leg the host is
using. Such an object is neither removed nor named as a leftover — naming it
would only have the worker re-send a `SyncupDn` that must not remove it —
and the wait ends by itself: a side with no file loaded answers its Check
round `ReplyCodeUnknownObject` until its `SyncupSide` stores the request, and
that rejection is what brings the `SyncupSide` (`dnv-worker.md` RW4); a side
loaded from its file names its own wait while the node holds a migration
device, a migration source export of this disk node, a destination's
source connection that this agent opened or a clone-metadata
record of its pool that no held side claims (`migrHeldBack`, DN2), so its rounds answer the leftover code, which brings
it; once every side of the sp this node may host is synced, the next pass
judges the object by the claim rule again. A destination's source connection waits with its
dm-clone, not only behind L3's stop rule: with the clone out of the chain,
L3 would find no clone of its own to fail on and disconnect the source under
the live one. It also takes the namespace-less exports nobody can attribute,
once they are older than `DnExportOrphanGrace` (below). When no DN has been
synced or reloaded at all nothing is authoritative and the sweep does
nothing.

**Scope 2, side-level.** Inside `convergeSide` and ahead of its build phase
(`SyncupSide`), under whatever DN1 locks that caller holds (SH10/SH11); in a
converge of a side whose request is still its stored file's, no
`SyncupSide` of this process accepted, it runs its transitions and P0 and
names its chain, and removes no device and frees no record (DN2, The start
removes nothing). Its
wanted set is exactly what the build phase would ensure for this side's
plan were DN9's gate open, with the source deferral of `architecture.md`,
Migration, already applied: `DnSideName` at every level (DN11), the per-CN
`DnErrorName` and `DnLinearName` while `sp_level` keeps the dm layer, the
`SideToCnNqn` exports while it keeps the export layer, `DnMigrSrcName` and its
`MigrSrcNqn` export while an **effective** `migr_src_conf` is set — each
still under the level gate above it (DN12) — and `DnMigrFinalName`,
`DnMigrMetaDmName` and the source connection while a destination role is
wanted (DN13). Everything of that side which the node holds and that set
does not name is removed. Of the `SideToCnNqn` exports it judges only its
**own leg's**: the NQN names the leg, so another leg's export is skipped by
name, before anything of it is read. It is another side's business — that
side's own `SyncupSide`, or Scope 1 once the side has left the list — and
this pass holds only the node read lock, beside every other side's converge
on this kernel, a sibling agent's included: a side-level sweep that judged
the whole sp would strip a sibling's half-built export of another leg of
its host link and namespace. A side-level sweep whose `dmsetup ls` did not
answer removes nothing (`architecture.md`, Teardown by sweep), not even a
chunk file (DN2), and runs none of its pre-steps: DN12's window clear,
resume and mark, and the repoint (below).

The node write lock excludes every side-level sweep while the node-level
one runs, so the two scopes never race. Those locks are per process: they
order nothing between the sibling dn agents of one kernel, whose builds can
be in flight while this agent sweeps (below). Two side-level sweeps of
different sides of one sp can both see the same unclaimed migration object,
because a migration belongs to no side (below); a second removal is
harmless — its probe simply finds the device already gone, which is the
same answer it gives for any object that vanished between the enumeration
and the removal.

A side-level sweep judges the migration objects of its sp only under Scope
1's condition: once every side of the sp this node may host is held. Short
of it, the sp's migration devices, `MigrSrcNqn` exports and source
connections are left out of its chain, neither removed nor named. A DN may
host sides of two groups of one sp (`architecture.md`, Per-operation
allocation), and after a lost store the first `SyncupSide` may be that of
the side not playing the migration. Judged by the claim rule alone, its
pass would remove a live source's `DnMigrSrcName` and `MigrSrcNqn` export
with a clean reply, and on a destination try to remove the dm-clone — EBUSY
under the per-CN linears — and name it, its wrapper and its source
connection as leftovers, re-driving that side every round until the
migrating side's own `SyncupSide` stored its request. The condition is read
before the claims: this scope holds only the node read lock, so another
side's `SyncupSide` can store its request meanwhile, and read after the
claims the condition could hold on claims that miss it.

**Objects whose name carries no side.** A migration device
(`DnMigrSrcName`, `DnMigrFinalName`, `DnMigrMetaDmName`) is keyed by
`(sp_id, migr_id)`, a `SideToCnNqn` export by the cluster, sp, leg and cn
ids, and the `MigrSrcNqn` a destination connects to carries the **source**
DN's id — none of them names the side that built it. Two questions have to
be answered about such an object, and in this order: *is it mine*, and
*does anything still want it*. The first is not the same as the second, and
skipping it is how a sweep takes a sibling agent's live object
(`architecture.md`, Teardown by sweep).

For the three migration dm devices the first question is already answered
by the enumeration — their names carry this cluster and this dn, as the
`MigrSrcNqn` export's own name does — so for those the claim rule below is
the whole test, taken once every side of their sp this node may host is
held (both scopes, above). The side export carries no dn id at all and the
source connection carries only the **source** DN's, so neither names the
agent holding it; both are visible to every agent sharing the kernel, so
each needs attributing first. A side export is attributed by the per-CN
dm-linear that backs its namespace: one naming another dn agent's per-CN linear
(`DmKindDnLinear`) is **foreign** and is never touched; one naming ours
belongs to the side in that name, and survives for as long as that side is
in an authoritative list, which is what keeps a side that must be rebuilt
from its record exporting (DN8) even though no held side claims it. The
namespace is read by its id — namespace one's "device_path"; every side
export has that one namespace and no other (`SyncupSide`) — and the
namespaces are listed only when there is no namespace one, or one with no
device written, and the export is older than `DnExportOrphanGrace` (below); one whose namespace one names no
per-CN linear of this cluster is foreign, whatever else it holds. A
namespace whose "device_path" was never written is no namespace here: the
kernel prints its path as "(null)" (`NsDevicePathUnset`), nvmet enables no
namespace without a device, so it names nobody and serves nothing, and an
export whose namespace one is such is judged as one with no namespace one
(below). The cost is the reason. Scope 1 attributes, in every sweep — each background
read's verdict among them, the sweep with its removals left out (DN16) —
every export of an sp this agent holds a device or a known side of that no
held side of its own claims, which includes every sibling's export of that
sp. Listing each one's namespaces would cost a listing per export, so each
sweep of every agent holding sides of an sp would grow with all the other
agents' exports of it, quadratically in the agents of one sp on a kernel.
The read of namespace one is one file read in process, so attributing an
export that has it costs a sweep no command and no listing at all. No
attribution is kept from one sweep to the next, and none needs to be: one
sweep attributes an export at
most once, and a read's verdict and the `SyncupDn` after it each attribute
it afresh — an owner remembered between them could be stale, the export
removed and built again by another agent in between. An export holding no namespace at all
exports nothing and holds nothing open — but it is not therefore nobody's.
It is the shape of **every** export between its subsystem `mkdir` and its
namespace `mkdir` — an export is built subsystem first, with its
attributes and then its allowed hosts, then its namespace, then its port
link — and from the build's host-link step on, that half-built export
already carries the CN's host link. On a kernel several dn agents share,
the build in that window may be a sibling's, whose request no claim of ours
can show. Removing it there takes the sibling's host link — and any
namespace it adds meanwhile — from under its build, and a broken dn export
is rebuilt only by some later converge of its side, which the breakage
itself never triggers: a leg is lost that way. Only age tells an abandoned
half-built export from one in flight, so an export without namespace one —
or whose namespace one has no device written, what a build abandoned
between its namespace `mkdir` and its "device_path" write leaves — is
judged by its **age** first: while its configfs subsystem directory is no
older than `DnExportOrphanGrace` it is left alone that sweep, whatever else
it holds and whatever port it is linked to — not removed, not a leftover,
not a failure, so the reply code is unaffected — and each later sweep judges
it again, until it either has a namespace one whose "device_path" names its
owner's linear, or the age of an export nobody is building. Only an older
one has its namespaces listed: a namespace at another id, which dnv never
builds but another tool can make, decides it when its "device_path" names a
per-CN linear of this cluster, as namespace one's would, and makes it
foreign when none does; a namespace with no device written counts as none.
One with no namespace at all, or none with a device written, is then
attributed by the nvmet **port** it is linked to, each agent converging exactly one port
id: linked to a sibling's port, it is that sibling's; linked to no port, or
only to ours, it is an orphan and goes — unless a held side still claims
it, which is the claim rule again. The order is the cost. The age is one
read of the directory itself in the agent's own process (SH18); the
namespaces are a listing; the port links are a listing of the ports
directory and one of each port's links, as many as the kernel has ports,
built at most once a sweep, each listing in process too and each waiting
for its directory's lock (SH18). Every export is without namespace one for
a moment while it is built or removed, and the age alone settles every one
that is young or already gone, so a burst of builds or removals costs a
sweep no listing for those. On a kernel that stamps the directory on
an attribute lookup, every export a build has in flight reads young — the
build's own attribute reads and writes keep it so — so a burst of builds on
a kernel many dn agents share makes no agent list a namespace or a port;
Known limits names when a live export reads old. The port links are still
read for an old export, because they can decide it. An export one agent
links alone is never left namespace-less on a port by that agent — a build
links the port after it makes the namespace, a removal unlinks the port
before it removes the namespace. But two agents of one kernel can hold the two sides of one leg,
which the placement rule does not always prevent (`architecture.md`, Disk
node). Both link the one export, each to its own port, and a removal by one
unlinks only its own port and leaves the export namespace-less on the
other's: there the port links make it the other agent's, so no sibling of
that agent reads it as an orphan. They also guard against a configfs
change made outside dnv. A namespace with no device written widens a race
the namespace-less shape has already, which Known limits names. The age
is read from the node, never remembered: the directory's mtime
(`Nvmet.SubsysMtime`, read in the agent's own process, SH18) against the
agent's clock, as exact as the kernel keeps it. A read of it that fails
leaves the export alone for that sweep, as a foreign one is left, and so
does every other failed read of the attribution — one on a sibling's port
or holding a namespace at another id included, since both are read only
after the age: one that did not answer, or failed other than as "not
exist", is named as a failed enumeration, so the verdict is not clean
(SH15), and holds the side devices of the export's sp as a young export
does (An sp waits for its exports, below); one that found the directory
gone is simply passed over. The mtime is set at `mkdir`, and adding an
allowed-host link or a namespace directory under it does not move it.
Kernels differ in one respect. One that stamps the parent directory on
every lookup of one of the subsystem's own "attr_*" files — a read, a
write, even a "stat" of one, because configfs instantiates an attribute's
inode on each lookup — makes the age read "since the subsystem was created
or an attribute of it was last touched": a first build is young from its
`mkdir` on, its attribute writes only keep it so, and the stamp also
protects a rebuild — an owner rebuilding, more than the grace after its
first `mkdir`, an export whose first build stopped before its namespace
makes it young again with the rebuild's attribute reads. One that stamps
the directory only when a directory or a link is created under it reads
the plain time since the `mkdir`, and there such a rebuild reads old, as
does a first build still short of its namespace that long after its
`mkdir`.
Nothing a sweep does looks up
one of the subsystem's own "attr_*" files (it reads namespace one's
"device_path", which sits in the namespace's directory and not the
subsystem's, and which such an export does not have or never had written;
it reads the
directory's own time, which looks up none of its entries, and, for an old
export, lists the namespaces and the port links), so an abandoned export
ages, and the first sweep that finds it
older than the grace settles it: a Syncup's removes it, and a background
read's verdict reports it as a leftover, which brings that Syncup. Anything
else that keeps looking up those files keeps it young for as long as it
does. A source connection is
attributed by its controller's "hostnqn" under "/sys/class/nvme": the nvme
host namespace is per kernel, and since the NQN names the **source** DN,
the host NQN it was opened with is the only field that names the agent
holding it (`NvmeHost.HeldWithHostNqn`).

What that leaves is judged by the **claim rule**: the object goes unless
some side this agent holds state for still wants it, read from that side's
stored request — its **effective** `migr_src_conf` (a source whose
request carries `dst_provisioned` false — its destination not provisioned
yet, or the migration's cutover still pending — claims nothing,
`architecture.md`, Migration), its `migr_dst_conf` under a wanted destination role, its export
under a wanted export layer.

**A claim on a kernel object carries its claimant's gate, and the source
needs two of them.**
A claim is not "this object exists"; it is "somebody still WANTS it", so it
is recorded only under the same condition that keeps the object in the
wanted set. The migration source is the one role whose two objects part
company: the `DnMigrSrcName` linear is wanted under the dm layer, its
`MigrSrcNqn` export under the export layer, and `SP_LEVEL_NO_SIDE` sits
exactly between them. A single ungated claim would make both permanently
unsweepable — the wanted set drops them correctly, but every sweep skips
what the claim map holds, so they would be neither removed NOR reported,
the reply would stay OK, and an sp taken to `SP_LEVEL_NO_SIDE` would go on
exporting its migration source until `migr_src_conf` itself was dropped.
Being skipped rather than named is what makes this class silent: a
leftover at least re-drives. A side's request is stored before its converge
builds anything, so no claim of a role this process started can be
invisible to the rule; one a lost store took stays invisible until the
side's `SyncupSide` stores its request again, which both scopes wait out
(above). And the claim is recomputed from the requests every pass, never
read from what a converge left behind. That is what lets a **finished**
migration's objects go in the same pass that drops its conf (unless that
wait holds them), with no "applied destination" to remember — a field
holding one would be overwritten by the very converge that is supposed to
retry the removal.

The claim on a clone-metadata slot, which the record rule below reads, is
not a claim on a kernel object and carries no level gate: a held side
claims the slot for as long as its stored request carries that migration's
`migr_dst_conf`, at every level, from before the side zeroes, since the
destination takes its run first (DN13). The slot holds the dm-clone's
persistent metadata and belongs to the migration, not to the role a level suppresses:
a level at or above `SP_LEVEL_NO_MIGRATION` takes the dm-clone, its
wrapper and its source connection and keeps the slot. Freed, the slot
would lose the hydration state: the slot allocated again when the level
comes back down starts with its head zeroed (DN13), and the freed units
can go to another migration meanwhile.

**The layers.** Each scope removes its unwanted objects in one order,
top-down. Every position is a dependency, not a preference.

*Before the first layer* (the dn sweep's P0), every suspended per-CN
dm-linear the pass is
about to remove, or whose export it is about to remove — wanted or not — is
put on its dm-error and resumed: DN12's phase 2, brought forward. A
dm-error that is gone is built first, or the step would fail on every pass.
When the desired state does not name that dm-error, this pass leaves it,
since the pass's listing was taken before the step built it; the next
pass's sweep removes it, and a read between names it as a leftover. L1
disables the nvmet namespace above it, and that write first waits for every
request in flight on the namespace; one whose bio a suspended dm target
holds never completes, since such a target queues bios with no timeout and
no error path ([D12]), and the agent cannot know that none is held. The
cutover of `architecture.md`, Migration, leaves exactly such devices behind
— holding the old primary's in-flight IO is what its window is for — and
not only under a side torn down inside the cutover window: `SP_LEVEL_NO_SIDE`
keeps the linears and takes only the exports off them. The linear under an
export is the one its attribution read off the namespace (above). A bare
resume would free the device too, but against the table it was suspended
with — the primary CN's maps the side's data — so what the window absorbed
would be replayed onto it; against the dm-error it fails instead. The one
exception is a request that also ends the source role: its pre-step has
already made that bare resume where that role ending's own rule allows it
(DN12 rule 2), so this step retires only a linear the pre-step left
suspended. The same step
then walks the live tables down from the namespace device of every export
the pass removes — the per-CN linear of a side export, the migration
source's linear of a `MigrSrcNqn` export, read off its namespace's
`device_path` — and resumes, on whatever table is live, every suspended
device of this node's that it finds on the way to the disk, a device before
the one that maps it: a per-CN dm-error under a linear the step just
retired, a dm-clone, its metadata wrapper, a side device or a source
linear. A live device above passes new bios into a device below that a
failed or cut-off reload left suspended, and the disable waits for those as
for one a suspended linear holds; it runs after the retire, so that a
retired linear's dm-error is on its path. The bare resume is safe there:
but for a reload's own moment between its suspend and its resume, only the
fence and the apply of a bitmap chunk suspend a device on purpose, and
only a per-CN linear, which the apply resumes before it returns unless
that resume fails
(`agent.ApplySkipRanges`), so any other device found suspended was left so by a reload that failed or was cut off,
and what it holds came through devices that still map it. A device this
step cannot prove out of suspension — a probe, a table read, the read of a
source export's `device_path`, a reload or a resume failed — stops the
descent before L1, as a layer that left something behind does: no layer
runs, every unwanted object of the scope is named as a leftover, and the
next pass tries again. In the node-level scope that is every unwanted
object of the node, so one device below one export that keeps failing
holds every layer of the node's sweep. A linear whose reload onto its
dm-error went through is retired even when the clear of its read-only flag
that follows fails, which is logged: the flag stops nothing of the
teardown (DN10, A read-only device is made writable).

L1. The `SideToCnNqn` exports and the `MigrSrcNqn` export: an enabled nvmet
namespace holds its backing device open, and removing the subsystem is what
disables it — nothing below can go while an export still names it.

L2. The per-CN `DnLinearName`: every device below is one of its table
targets, and `dmsetup remove` on a device another live dm device still maps
fails EBUSY.

L3. `DnMigrFinalName`, then the source connection: the connection is the
dm-clone's source device, and pulling it out from under a live clone
strands the clone's in-flight hydration IO.

L4. `DnMigrSrcName`: it maps the side device, so it goes before L7; nothing
local maps it once its own export is gone.

L5. The per-CN `DnErrorName`: nothing maps a dm-error once the linear that
targeted it is gone.

L6. `DnMigrMetaDmName`, then its `CloneMetaRecord`: it is the dm-clone's
metadata device and cannot go before the clone.

L7. `DnSideName`, then its `SideRecord`: everything above maps it.

Getting this backwards does not merely log an error: a clone that survives
keeps its metadata wrapper and the side device under it alive too, and no
later empty side list can remove them either — the side leaks until the
node is scrubbed by hand.

**Finish the layer, never descend below one that left something.** Every
removal of a layer is attempted; if anything of that layer is still there
afterwards, the layers below are **reported** as leftovers and not touched.
Continuing would disconnect a live clone's source, or attempt a device
something still maps; stopping at the first failure inside a layer would
lose the rest of its names from the report. Nothing is lost by waiting: the
pass is re-run on the next round, by which time the failfast window has passed
and no command blocks, unless the target behind one of the node's connections
stalls but still takes the reconnect, which holds the IO without limit, as on a
leg (`osclient.md`, Exported raw helpers and the probe-IO carve-out).

**An sp waits for its exports.** Scope 1 judges an export only while this
agent holds a device of its sp or knows a side of it (Scope 1, above), so a
sweep finds an abandoned export old only if its sp is still in view then. A
removal that stops after the namespace went — any later step of it does not
answer or is refused, or the agent ends there — leaves an export of ours
without its namespace, which the age rule leaves alone while it reads young.
Were the next sweep to take the side's devices from beneath it, and leave
the sp with no device and no known side, no sweep would judge the export
again, and it would stay for ever, unnamed. So while an sp has no anchoring
side and an export of it that a sweep cannot settle — young, or whose
attribution read failed — that sweep keeps the side devices of the sp's
dropped sides and every side record of the sp, neither removed nor named,
and the layers above the side devices go as they would. A sweep whose
listing of the nvmet subsystems did not answer can settle no export, so it
keeps them in every sp that has a dropped side's device and no anchoring
side; it names the failed listing. An anchoring side is a known side whose
own `DnSideName` device is on the node: it keeps that device for as long as
it is known, at every level (DN11), so its sp stays in view whatever becomes
of a side dropped beside it. A side known by its pointer alone anchors too
while its side device is still on the node, as after a lost `--local-store`.
A known side with no side device on the node — none built yet, as before its
first `SyncupSide`, or its allocation refused — anchors nothing, and once it
is dropped too nothing of it would keep the sp in view. One device keeps the
sp in view, and the side device is the one at the bottom: nothing above it
waits on it, and a dropped side's export stands over that side's own side
device — a side's export is built over its side device, which no level
removes, and a removal that leaves the export stops the descent above it.
They are not named for the reason the young export is not: naming them would
only bring a `SyncupDn` that must not remove them yet. Once a sweep settles
the export — it has its namespace one, with a device written; or it is older
than the grace and so ours, an orphan or foreign; or it is gone — the side
devices and records are
judged as any others: a read's verdict names them, and the export too when
it is an orphan, and the `SyncupDn` that verdict brings removes them. A
sibling's export of the sp that stands young without namespace one, or with
one that has no device written, on a shared kernel keeps them the same way,
with the side's extents, until it has its namespace one with a device or is
old (Known limits).

**"Gone" is probe-verified.** Every removal is followed by a re-probe —
`dmsetup info` for a dm device, the configfs directory for a subsystem, the
sysfs walk for a connection — and that probe, never the removal command's
exit status, is the evidence. A killed command may have completed in the
kernel, and a killed probe proves nothing at all (SH15). For a connection
the question that walk asks is whether any **controller** is left, not
whether the subsystem is: the kernel keeps the subsystem's entry after its
last controller is deleted for as long as something holds its multipath
head open (`architecture.md`, Teardown by sweep), and a controller whose
device is deleted, which the subsystem lists until the last reference to
it drops, is gone (`cnagent.md` CN10). L3 removes the dm-clone before it
disconnects, so what keeps an entry past that disconnect is something
other than this agent's dm-clone. Read as present, such an entry would
hold back the layers below L3 in the pass that disconnected it, and no
later pass names it: with no controller, it has no "hostnqn" to be
attributed by (above).

**The record rule.** An allocation record is released **only** after the
sweep has verified its device is gone **and** the authoritative pointer
lists prove its owner is gone. Both halves are load-bearing, and the second
one is where "provably" has to be taken literally, because the volume table
— not the local store — is authoritative for extent placement ([D13]). A
`SideRecord` is an orphan only when its `(sp_id, side_id)` appears in no
synced DN's `side_pointer_list`, in no side whose stored request this
process holds (a side whose file DN2's reload did not load is held by none
until its `SyncupSide`) and in no side that holds a revision floor (DN2).
Missing local state is *not* proof: a node that
lost `--local-store` but kept its disk still has every side in its DN's
pointer list, and freeing those extents makes the next `SyncupSide` either
re-allocate them and zero live data away (`provisioned` false) or, at
`provisioned` true, refuse to allocate and report the side permanently dead
("record missing", DN9) — both outcomes lose the data. A `CloneMetaRecord`
is an orphan only when no held side claims its `(sp_id, migr_id)` (a
claim no level gates, above) **and**
every side of that `sp_id` this node may host is synced, accepted by a
`SyncupSide` of this process (`sideState.synced`, DN2) — otherwise a side it has not heard from yet could
still own the slot, and freeing it would strand an in-flight migration
whose hydration is supposed to resume from disk (`architecture.md`,
Migration). Freeing a record while its device still maps those extents is
not a leak but a corruption path: the next allocation hands the same
extents to another side, which zeroes the part it must and serves them as
its own. In this agent that is where reading a `dmsetup info` that was
killed, or that failed for any reason but the device's absence, as "the
device is gone" destroys data rather than leaking a device, and it is why
SH15's rule is a rule.

**The record step.** The same proof, run over the volume table itself
rather than over the devices the enumeration found, closes the crash window
between a removal and its table update (`sweepOrphanRecords`). It runs on
every node-level pass — after the pointer drop in `SyncupDn`, and after the
DNs converge in the startup reconcile, where it frees nothing and names
what it would free (DN2, The start removes nothing). It removes **no**
device: the layers
do that, in the order the kernel needs and stopping the descent where
something above will not go, and a removal issued from here would jump that
order. What is left for this step is the record, and the only record it
frees is one whose owner is provably gone **and** whose device it has
probed and found already gone. A record whose device is still there — or
whose `dmsetup info` did not answer or failed otherwise, which is not an
absence (SH15) — is
reported as a leftover and stays allocated until a later pass finds the
device gone; freeing extents a live device still maps is the corruption
path above, not a leak. The side records of an sp that waits for its
exports (An sp waits for its exports, above) the step neither frees nor
names while it waits. Cancelling the zeroing goroutine is not this step's
business either: the goroutine ends when the side's state is dropped,
ahead of the sweep — the drop of a side whose pointer left the list cancels
and waits for it — because a live `blkdiscard --zeroout` child holds
`DnSideName` open and `dmsetup remove` on an open device fails EBUSY
(DN9). The whole step refuses on a disk whose identity
this node has not confirmed, as every mutation of the table does (DN5), and
it says so: the table it cannot use counts as a listing that did not answer
("volume table: disk identity is not confirmed for this node"), so the
verdict is not clean and the worker re-drives the `SyncupDn`, whose DN5
converge checks the disk again — every round, for as long as the disk stays
unreadable, corrupt, another node's, or blank while DN5's format gate
refuses it (DN5, DN16).

Ids are never reused, so a swept side never comes back, an etcd restore
aside (`architecture.md`, etcd backup and restore).

**Finishing a migration is not a teardown of the side.** When a
`SyncupSide` drops `migr_dst_conf` while the side keeps exporting (the
destination finish of `architecture.md`, Migration), the per-CN dm-linears
are **wanted** — they are not in the chain at all — while the dm-clone they
still map is not. The sweep therefore repoints before it removes: a wanted
per-CN linear whose **live table** maps a device this pass is about to
remove is reloaded onto the backing the plan wants, first, so that L3 does
not find the clone pinned under it and lose the whole chain to the stop
rule for a round (DN13). The live table is read, not remembered — the
reload's target is `linearBacking` with no live clone, which is what the
build phase would give it anyway. The primary's repoint needs no fence
check (DN10): its linear serves through the dm-clone, which writes to the
side device, so the move adds no writer. A suspended wanted linear is left alone.
On a migration source that is the fence's suspension, deliberate, and
ending it is the fence's own job (DN12); on any other side DN12 rule 2's
resume, which the same pass runs just before, has tried to end it (a failed
reload can leave a device suspended, OS wrappers), and one still suspended
— its probe or its resume failed, or the rule left it for its reload onto
its dm-error — is the build phase's to reload or resume.

**The verdict.** Whatever a pass could not remove, plus any enumeration
that did not answer, is what the reply's `agent_reply` and the observation
the converge stores carry (DN19, SH28). It is one comparison's result,
taken afresh by every converge and every background read, and kept only
as the code of the observation each of them stores.

DN7. The request was persisted before the converge (SH5) and the node-level
sweep has run (DN6); reply `agent_reply` — the sweep's verdict (DN19) —
`revision` (= the stored revision after this call), `dn_info`, and the
stamp and save time of SH28.

### `SyncupSide`

DN8 to DN14 below; the converge order is build bottom-up (side device, then
dm, then nvmet), tear down top-down, probe-first throughout (SH16).

DN8. **Gating.** The pointer MUST be present in the `side_pointer_list`
of the `SyncupDnRequest` this process holds for the DN (SH8) — else
`ReplyCodeUnknownObject` (`SyncupDn` introduces pointers first,
`architecture.md`, `service DiskNodeAgent`). Then the SH8 revision gate against the `SyncupSideRequest`
this process holds — while it holds none, the side's floor: the revision of
its side file that DN2's reload decoded and skipped with its DN, the
highest when several files name the side, and zero for a side with no
floor, as for one whose own file did not load. A refusal by that gate
carries the floor as its revision. The floor ends at the first request of
the side the agent accepts, and refuses nothing that a start which loaded
the file would take; a request whose save fails keeps it.

Then, last and still with **zero** side effects, the **side conf gate**:
`side_conf.zero_bytes`, the length to zero that DN9 records when it
allocates the side, must be above zero, a whole multiple of `DnZeroAlign`
and no longer than the side, `side_conf.ext_cnt` times the DN's stored
`extent_size`. The sp worker derives the length from stored values alone,
the group's block counts and the pool's block size (`dnv-worker.md` RW15),
so a length outside these bounds means a stored conf is wrong, and a record
allocated with it would keep it for the side's life. The refusal is
`ReplyCodeInvalidConf` (SH9) with details that name `side_conf.zero_bytes`
under the "invalid stored conf" prefix every conf refusal shares, and the
reply echoes the **stored** revision, so the worker sees the request was
not accepted; one Error record (msg "invalid stored conf") names the
cluster, the dn, the sp and the side. Placement is load-bearing, as in
DN4: the gate sits before the local-store save and before the request
becomes the side's desired state, so nothing is swept, allocated, built or
persisted. While the DN's stored `extent_size` is unusable (DN2) the side
has no size to bound the length by, and only the first two bounds are
checked.

A request the three gates admit is persisted at once, before it becomes
the side's desired state and before its converge (SH5). A save that fails
refuses it with `ReplyCodeSaveFailed` at the revision this process holds
for the side, zero when it holds none: no converge runs, the agent keeps
the request it held, and a side it did not hold stays unknown, with only
the lock entry the call created (SH11).

The same check runs inside the converge, for the entrances that do not
come through this RPC: DN2's startup reconcile and the DN12 fence timer,
which converge from a request stored earlier. There
it writes the same Error record and returns an empty `SideInfo` before
the converge touches anything — a conf fault must not destroy resources
(`architecture.md`, Common agent rules) — so it converges and sweeps
nothing of the side and settles no DN12 fence either (Known limits).
DN2's re-apply of the side's kept migration chunks at a restart still
runs for such a side, and so does the apply of a pushed chunk (DN15);
neither deletes anything, since no dnv dm-clone passes a discard down
(DN13). Such a side has no verdict either (DN16), and a probe of it
refuses it the same way (DN18).

After a lost `--local-store`, the first `SyncupSide` of each listed side
meets no stored request: there is no revision to gate it against, and its
converge adopts, probe-first, what the node still holds for it — all but a
migration source's fence: with no request to probe its linears by, the
restart adopted no window, so the source's first converge that builds its
per-CN stacks opens a whole new one, over the linears still suspended on
their pre-fence tables when the store was lost inside the window and over
their dm-errors when after it (Known limits). The `SyncupDn` that brought
the list back left the side's devices and the exports attributed to it in
place (DN6's Scope 1), and the migration objects of its sp as well: both of
DN6's scopes judge a migration object only once every side of its sp this
node may host is synced, so neither that pass nor the first `SyncupSide` of
another listed side of the same sp takes a migration source's
`DnMigrSrcName` and `MigrSrcNqn` export, or a destination's dm-clone,
wrapper and source connection, from under a live migration before the
migrating side's own request is back.

DN9. **Side device and the side provisioning protocol** (`architecture.md`,
Side provisioning protocol). Look up `(sp_id, side_id)` in the volume
table. An existing record whose extent total disagrees with
`side_conf.ext_cnt`, or whose `zero_bytes` disagrees with
`side_conf.zero_bytes`, is an error: resize is out of scope, and a side's
length to zero is fixed when the side is allocated.

**Allocation is permitted only while `side_conf.provisioned` is false.** At
false with no record: allocate `side_conf.ext_cnt` extents — first fit one
contiguous run, else free runs largest-first — and persist the record with
`zero_bytes` from `side_conf.zero_bytes` and a `zeroed_bytes` of zero. The
allocation refuses a length of zero or one longer than the side, as DN8's
gate does, so no record holds one. An allocation failure is reported as it
is, never swallowed: the three converge outcomes below must stay
distinguishable. At true with no record the agent **never** allocates: the
data is gone (a lost or foreign disk), and silently re-allocating would
present a fresh impostor as the data-bearing leg. That is the hard
resource error `side_dev_info` of `RES_STATUS_ERROR` with details "record
missing", which feeds `err_epoch` and the replacement flows
(`architecture.md`, Side provisioning protocol).

Build `DnSideName` as a multi-target dm-linear concatenating the record's
runs, each run mapping to the disk at `DnDataOffset` plus the run's start
times `extent_size`, for the run's count times `extent_size` bytes (both in
sectors for the table).

Then the protocol — **a zeroed prefix behind a `provisioned` gate**. The
agent zeroes the first `zero_bytes` bytes of `DnSideName` and nothing else;
the sp worker computes that length from the side's group (`dnv-worker.md`
RW15). Which part of a side that is, and why, is `architecture.md`, Side
provisioning protocol; why the rest of a side may keep what an earlier
pool left there is `architecture.md`, [D15]:

1. the extent runs are allocated and the record persisted with its
   `zero_bytes` and a `zeroed_bytes` of zero (above);
2. `DnSideName` is built (above);
3. a **background zeroing goroutine** (the registry below) — on a
   migration destination only once it holds its clone-metadata run (DN13)
   — zeroes from `zeroed_bytes` up to `zero_bytes`, one batch at a time,
   **through the dm-linear** — the side is contiguous in that device's
   address space, so one command covers a whole batch whatever the
   physical fragmentation: one `blkdiscard --zeroout` at byte offset
   `zeroed_bytes`, for the batch's length, on the `DnSideName` path
   (`Dm.BlkZeroout`). After each
   successful batch the advanced count is persisted in the volume table
   (`SetSideZeroed`, which writes nothing for a batch the count already
   covers and refuses one that would leave a gap after the count or run
   past `zero_bytes`);
4. the per-CN export stacks (DN10) and the migration roles (DN12, DN13)
   converge **only** when the request says `provisioned` true **and** the
   record's `zeroed_bytes` equals its `zero_bytes`. The agent trusts its
   own record over the flag — the disk is authoritative ([D13]); the etcd
   flag is a gate, never evidence — except for a partial count under
   `provisioned` true, which it takes as complete (row 5 below).

`zeroed_bytes` counts the bytes zeroed from the side's start, so what is
zeroed is always one prefix of the side, and the count alone says where
the next batch starts. It belongs to the side's allocation, not to the
disk extents (`architecture.md`, Side provisioning protocol): `AllocSide`
is the only constructor of a record and `FreeSide` deletes records whole,
so a new record starts with nothing zeroed, whatever its extents held and
whatever an earlier side zeroed there.

`provisioned` only ever flips false to true (the flip rule of
`architecture.md`, sp role) and the agent only ever advances
`zeroed_bytes`, yet the gate can close again on a side that already
exports: a row 5 or row 6 outcome below, or any fault of the side device
(DN12). Closing it removes nothing, because the sweep's wanted set is what
the build would ensure were the gate open (DN6).

**Converge matrix** (`side_conf.provisioned` × local state):

| `provisioned` | record | zeroed | behavior | `side_dev_info` |
|---|---|---|---|---|
| false | absent | — | allocate (nothing zeroed), build the linear, ensure the goroutine | `RES_STATUS_PROVISIONING`, "zeroing 0/n MiB" |
| false | present | partial | ensure the linear + the goroutine | `RES_STATUS_PROVISIONING`, "zeroing k/n MiB" |
| false | present | complete | linear ensured; no goroutine; **no exports** | `RES_STATUS_OK` (the per-CN rows the level emits report `RES_STATUS_PROVISIONING`, "side provisioning", DN18) |
| true | present | complete | full DN10 export converge | normal |
| true | present | partial | **take the count as complete**: stop a goroutine that runs, write `zeroed_bytes` up to `zero_bytes` (`SetSideZeroed`), log a warning, zero nothing, then as the row above | as the row above; `RES_STATUS_ERROR`, "not zeroed", while the write has not held |
| true | absent | — | **never allocate**; no linear, nothing converges | `RES_STATUS_ERROR`, "record missing" |

Row 5's reason: the worker flips `provisioned` only on a whole count
(`dnv-worker.md` RW18, the provisioned flip), so a partial count under it
is a record rolled back one save (`architecture.md`, Known limits) or a hand
edit; zeroing again would write over the pool's data the side holds since,
and refusing the exports would have leg repair replace a whole leg whose
data is intact. The warning comes once: the count is whole after the write.
A write that does not hold leaves the row "not zeroed", and the side's read
names the side (`zeroingVerdict`), so the worker's re-send tries the write
again, never the zeroing; a background read reads the row "not zeroed" too
until a converge's write has held.

Partial means the record's `zeroed_bytes` is short of its `zero_bytes`,
complete that the two are equal; k and n are those two counts in MiB,
written exactly, so a length below one MiB reads as a fraction. A
migration destination adds one step to the first two rows: after the
linear and before the goroutine it takes its run in the clone-metadata
area (DN13). While the area has no free run for it, no goroutine starts
and `side_dev_info` reads `RES_STATUS_PROVISIONING` with the details
"waiting for metadata room: " followed by the area's own message; any
other refusal of the run reads `RES_STATUS_ERROR` with the refusal. Every
row above is a *converge* outcome. A background read (DN16, SH29) allocates
nothing, so "no record" at `provisioned` false reads `RES_STATUS_MISSING`
there while an allocation would succeed — the converge that would allocate
has not run yet, and `n` must never be taken from the request — and the
read's verdict names that row, so the worker re-sends the `SyncupSide`
whose converge allocates (SH31, DN16). While a side with no record at
`provisioned` false is one `AllocSide` would refuse — no room, a disk not
confirmed — and while a record disagrees with the request or sits on a
disk not confirmed, the read reads `RES_STATUS_ERROR` with the refusal, as
the converge does. Reason: a converge's error and a read's missing would set
and clear the side's health epoch in turn, so no threshold would ever pass,
and leg repair would never try to abort a repair whose new leg's side the
disk cannot hold (`dnv-worker.md` HL2, AR8).

**The zeroing registry** (the dn twin of the cn's leg probers,
`cnagent.md` CN11):

* keyed by the side tuple `(cluster_id, dn_id, sp_id, side_id)`,
  single-flight per side, created on demand by any converge — the startup
  reconcile included (DN2) — that finds zeroing still needed, and, for a
  migration destination that has not provisioned, holds its run in the
  clone-metadata area (DN13). Sides zero
  in **parallel**, but at most `DnZeroConcurrency` batches run at once per
  agent: N concurrent batches split the disk's zeroing rate N ways, and
  enough of them would have every batch killed at the soft timeout and
  redone for ever. Only the `blkdiscard` holds a slot; waiting for one
  publishes no error, holds no lock, and a cancel reaches it at once.
* each batch mints a fresh trace id (SH2's `common.NewTraceId`); the
  `blkdiscard` itself runs **lock-free** and through the ordinary
  `OsClient` under the standard SH15 timeouts — it is a *child process*,
  so a semaphore slot is held for at most `CmdHardTimeout`, or for as long
  as an uninterruptible kernel wait holds the child past it (SH15), and no
  `LimitedOsClient` carve-out is needed (unlike the CN11 probe IO,
  `cnagent.md`, Leg-probe IO leaves the `OsClient`). Only the volume-table
  update afterwards takes the DN1 locks (node read + the side's object
  lock) on top of `diskmeta`'s own writer serialization, and it takes them
  with **try-acquire and a short poll, never a blocking wait**
  (`zeroAcquire`): teardown cancels this goroutine and waits for it while
  holding the node **write** lock, and a read-write mutex acquire cannot be
  released by cancelling a ctx, so a blocking read lock here would deadlock
  the agent permanently.
* a failed or timed-out batch puts the killed command's output into
  `side_dev_info` (`RES_STATUS_ERROR`) and is retried no sooner than
  `DnZeroRetryInterval` later — never a hot loop. While such a failure is
  outstanding `RES_STATUS_ERROR` wins over the matrix's
  `RES_STATUS_PROVISIONING`; the next successful batch clears it. A side
  device an operator set read-only fails every batch, since the kernel
  refuses a zeroing of a read-only device (EPERM), until a converge clears
  the flag (DN10, A read-only device is made writable). Partial
  zeros are harmless: `zeroed_bytes` advances only after a batch succeeds,
  so a failed or interrupted batch is zeroed again from the stored count,
  which is also where a restart resumes.
* **the batch size follows the kills.** A batch the SH15 soft timeout
  killed — the tool did not answer (`agent.Reported`) — makes the side's
  next batch half the killed one, rounded down to a whole multiple of
  `DnZeroBatchMinBytes` and never below it; a success doubles it again, up
  to `DnZeroBatchMaxBytes`; `DnZeroKillBackoff` kills in a row drop it
  straight to `DnZeroBatchMinBytes`, and while that kill is outstanding the
  bullet above's `RES_STATUS_ERROR` — shown only on a side still at
  `provisioned` false; at true the row reads "not zeroed", per the matrix —
  has details of the command output followed by the kill streak and the
  batch size the side backed off to. A batch the tool refused (it ran and
  answered no) keeps the size and ends the streak. No batch runs past
  `zero_bytes`: the last one is what is left. The size and the streak are
  the goroutine's own memory — rate control derived from the kills it saw,
  never a record: the size caps the next command and the streak also words
  the details above, and they decide nothing else (where a batch starts,
  and whether the side is done, only the record decides). Every new
  goroutine for the side, a restart's included, starts again at
  `DnZeroBatchMaxBytes` with no kills counted.
* zeroing runs at **every** `sp_level`, `SP_LEVEL_DISABLE` included (DN11):
  it is bottom-layer provisioning. It starts no batch on a side whose held
  request says `provisioned`: the goroutine checks the request before each
  batch (`zeroLoop`), and the converge of row 5 cancels a batch still in
  flight and waits for it (`stopZeroing`) before it writes the count, and
  starts none.
* cancellation: the drop of a side whose pointer left the list (DN6, which
  is also where a cancelled migration lands — `CancelMigration` reaches
  the agent as the side pointer leaving the list) **cancels the goroutine
  and waits for it** before the sweep removes the dm device, because the
  running child holds `DnSideName` open and `dmsetup remove` would fail
  EBUSY. Process exit is SH27's `WaitBackground`, so no orphan
  `blkdiscard` outlives an agent that exits through it; an agent killed
  outright leaves its child, which holds the side device until its batch
  ends: a sweep that removes that device meanwhile fails EBUSY and names it
  a leftover (DN6), and a side still wanted is converged over it, its new
  goroutine zeroing beside it.
* `SideInfo.zeroed_bytes` / `zero_bytes` are filled by every converge and
  every background read (DN14, DN16, DN18) of a side DN8's gate admits, so
  every info of such a side carries them.
  `zero_bytes` comes from the record, or from `side_conf.zero_bytes` while
  there is no record yet, or while the record is on a disk this node has
  not confirmed as the side's disk node's own (DN5), whose record fills
  neither count — so "no record" reads zero of the request's length, never
  equal counts. Equality is what the worker's flip rule
  watches (`dnv-worker.md` RW18), guarded by a non-zero length, which also
  keeps the empty `SideInfo` of a side DN8's gate refuses from reading as
  done.

DN10. **Per-CN export stacks.** They converge **only** with DN9's gate open
— `side_conf.provisioned` true and the record's `zeroed_bytes` equal to its
`zero_bytes`. While it is closed the whole per-CN stack is skipped
(dm-error, dm-linear, nvmet subsystem, namespace), but never a migration
source's fence (DN12), and nothing is torn down either (DN9); each
`cn_id_to_dm_error` / `cn_id_to_dm_linear` / `cn_id_to_nvmeof` entry
reports `RES_STATUS_PROVISIONING` with details "side provisioning" (the
export row only below `SP_LEVEL_NO_SIDE`; DN18).
The fault of a row 5 or row 6 side stays on `side_dev_info` alone —
duplicating one cause across every per-CN row would multiply `err_epoch`
churn. With the gate open, for `primary_cn_id` and
every `standby_id_list` entry: `DnErrorName` (dm-error sized like
`DnSideName`), `DnLinearName` (table → the side device for the primary CN,
the dm-error for standbys), nvmet subsystem `SideToCnNqn` on the node port
with the allowed hosts set to that CN's `CnHostNqn` alone, the cntlid range
("attr_cntlid_min"/"attr_cntlid_max") from `side_conf.cntlid_slot`
(`architecture.md`, cntlid slots; `DnCntlidSlotBase`, `DnCntlidSlotStep`),
and one namespace, `sideNsid`, "device_path" = the CN's dm-linear, identity
from `common.DnNsIdentity` of the cluster, sp and leg ids (Names and
constants in `common` — both sides of a migrating leg MUST match),
"attr_serial" = the
leg id in `IdKeyFmt`, "attr_model" = `NvmeModel`. ANA: the primary CN's
namespace joins `AnaGrpIdOptimized`, standbys join `AnaGrpIdNonOptimized`
([D4]; overridden by the migration phases below, by `sp_level`, and by
the fence rule below). A
`primary_cn_id` change reloads the dm-linear tables and rewrites the two
"ana_grpid"s — nothing else. A reload of the old primary's linear whose
load fails leaves it suspended on its old table (OS wrappers); DN12 rule
2's resume leaves it so while the CN is not the primary, and the next
converge's reload puts it on its dm-error, which fails the IO it queued;
a request that makes the CN the primary again first is a known limit
(Known limits). One whose load went through and
whose resume never ran has its dm-error waiting: the next pass makes that
table live before anything else touches the linear (DN12 rule 2,
`finishFence`), so the IO it held at the fence fails whatever the CN is by
then.

**The dm-error reports the disk's write cache.** Each per-CN `DnErrorName`
has the table `agent.ErrorWcTable` over the node's disk, whose number the
agent reads once and keeps: its last error target takes the disk's write
cache and sends it no IO. A cntlr's path served from it then reads, at its
controller node's scan, the write cache the side's own device, a dm-linear
over the same disk, has, so a failover that puts that device under the path
changes nothing the controller node read (`architecture.md`, The write
cache a path reads). A migration's cutover puts the new side's dm-clone
there, which reports a write cache whatever the disk's; the primary's
rescan reads that (`cnagent.md` CN10, The write cache of a leg's path). A
converge loads an older agent's one-target table again into this one; a
read reads either table OK and names neither, and the primary's rescan
covers a path read meanwhile. With the disk's number unread the dm-error
gets `agent.ErrorTable`, logged at Warn; the side's own device needs that
number too, so its build fails in that pass and the next pass loads both.

**The fence comes first.** A pass converges the per-CN stacks in
`cnIdsOf`'s order — the standbys ascending, the primary last — so every
other CN's dm-linear is fenced before the primary's path opens, and every
other namespace has left the optimized group before the primary's joins
it. The primary's path is
its dm-linear on the device it serves through: the side device, or a
migration destination's dm-clone (DN13). A dm-linear that serves there
already — live, resumed and writable on it — stays, whatever the other
dm-linears read: a read that did not answer must not cut a serving
primary from its leg. Any other change that would let IO reach that
device — a create, a reload, the resume of a dm-linear suspended there,
the finish of a reload onto it cut after its load — waits for the fence
check (`fenceGap`): from a fresh `dmsetup ls`, every per-CN dm-linear of
the side but the primary's, the ones the request no longer names
included, is absent or has every target of its live table on its own
CN's dm-error, suspended or not. A dm-linear suspended on the side device
is not fenced, since a resume would let the IO it holds reach the side,
and a read that did not answer proves nothing.
Writable, in the test of a dm-linear that serves, is the converge's test,
not the kernel's: the reads, writes and discards of a namespace already
enabled over a read-only dm-linear go on, since the block layer only
warns (DN10, A read-only device is made writable), but the step for such
a dm-linear is a reload and a clear of the flag, one of the changes that
wait for the check. A pass that cannot make it writable, while the check
fails or when the clear fails, therefore counts its path closed, on the
converge and on the read alike, and its namespace leaves the optimized
group although its IO would still go through, until a pass makes it
writable. Reason: that costs availability only when an operator's
`blockdev --setro` meets a second fault, a failed clear or another
dm-linear not proven fenced, and counting such a dm-linear as serving
would change the fence code for a state only an operator makes.
While the check fails the primary's step changes nothing that serves
(`ensurePrimaryLinear`): an
absent dm-linear is created on the primary's own dm-error, one whose live
table is there stays there, resumed, unless a reload onto the serving
device waits on it, and any other is left as it is — one suspended on the
serving device, or with its reload onto it cut after its load, holding
the primary's own IO for the pass that opens it. Its row reads
`RES_STATUS_PENDING`, details "path closed until the fence is proven: "
and the dm-linears not fenced (DN18), which the side's verdict names
(DN16), so the worker sends the `SyncupSide` again; the dm-linear that
could not be fenced reads `RES_STATUS_ERROR`, or, when the request no
longer names it, the sweep names it as a leftover (DN6). The worker's
fence round reads a reply's `cn_id_to_dm_linear` rows, the standbys' and
the primary's, to count the side as fenced (`dnv-worker.md` RW24). A finished
migration's repoint of the primary's dm-linear off its dm-clone onto the
side device (DN6) opens no path, since the dm-clone writes to the side
device, and needs no check. The primary's namespace joins the optimized
group only while its dm-linear serves through the serving device, or
heads there with a reload onto it cut after its load
(`servingAnaGrpId`), and is inaccessible otherwise. So the primary's
cntlr is not pointed at a path that returns errors, nor at one held
suspended for the fence, which it would count as an available leg and
read through (`cnagent.md` CN12). The move to inaccessible is tried even
when the export's own step stops at a read of the namespace that did not
answer, as SH31's moves are; only a move the kernel refuses leaves the
group, and the export's row then reads it, which the side's verdict
names. One held path is pointed at
all the same: a reload onto the serving device cut after its load. The
pass that loaded it opened the path by this rule — after the check held,
or by a finished migration's repoint, which adds no writer — and its
group is the record a migration destination's stopped pass reads (DN13).
So while a later fence check fails, the cntlr's reads there wait until
the check holds and a pass finishes the reload. While a read of the
primary's own dm-linear, or of the serving device's number, does not
answer, the pass cannot tell where the path is, and the namespace keeps
the group it has (`keptAnaGrpId`). When only the serving device's number
does not answer, the dm-linear can still show the path closed by itself
— absent, suspended with no table waiting, or live on the primary's own
dm-error with none waiting — and the namespace then goes inaccessible.

**A read-only device is made writable.** A converge that reloads a device
of the side because it reads read-only — a per-CN dm-linear, a migration
source's dm-linear (DN12), a destination's metadata wrapper (DN13) or the
side device (DN9) — reloads it onto the table it wants and then clears the
block layer's read-only flag of the device with `blockdev --setrw`
(`Dm.SetWritable`, `makeWritable`). A device that reads writable gets no
clear, and a reload that fails runs none. What a clear that fails does
follows what the flag stops on the device:

* a per-CN or migration source dm-linear: the flag fails the enable of a
  namespace over it, so the clear is part of its step, and a clear that
  fails fails the step. The converge's reply names its row with blockdev's
  error, the read after it names the dm-linear read-only again (DN18), and
  the worker's re-send on that round reloads it and tries the clear again;
  the cost lasts only while blockdev keeps failing on a device that is
  there, a fault of the node.
* the wrapper: the flag stops nothing dnv does there, since dnv writes its
  run through the disk, the dm-clone opens it by its number and its
  metadata bios only warn, but step (2)'s read names a read-only wrapper
  (DN13), so a clear that fails fails step (2) too, with blockdev's error
  in the destination's rows (DN18). On the pass the cutover brings, that
  leaves the dm-clone unbuilt and the migration gap going on until a pass's
  clear works: each re-send reloads the wrapper and tries the clear again,
  so the cost lasts only while blockdev keeps failing, a fault of the node.
  Reason: it is the smallest rule that keeps the two channels alike. A
  converge that went on past a failed clear would read step (2) as held
  where the read reads it stopped; the other way, a step (2) that reads the
  flag on neither channel, changes both channels' step (2) for a case that
  needs both an operator's flag and a fault of the node.
* the side device: the devices above it open it by its number and their
  bios only warn, so a clear that fails is logged and the side device's
  step holds; the clear alone never closes DN9's gate, and the next
  converge, which finds the device read-only still, clears it again. Its
  row does not read the flag (DN18), so the read names nothing for it. On a
  side still zeroing the flag costs more: the kernel refuses a zeroing of a
  read-only device (EPERM), so every DN9 batch fails and the row reads
  `ERROR` with blkdiscard's output, which no verdict names (DN16), and the
  side does not provision until a converge that comes for another reason
  clears the flag.
* a per-CN dm-linear a pass reloads outside its build — the fence's phase 2
  in a pass that builds no per-CN stack (`settleFence`, DN12), and the
  sweep's retire and repoint (DN6) — goes through the same step, and there
  a clear that fails is logged. The retire counts a dm-linear resumed on
  its dm-error as retired (DN6), and the build phase of a converge that
  still wants the dm-linear reloads it and clears it again.

No dm-error and no dm-clone is reloaded for the flag, and no read names
either for it. A dm-error is reached only by the bios device-mapper remaps
onto it, which the flag does not stop. On a dm-clone the flag fails DN15's
discards, which the agent sends from its own process (EPERM, logged), each
after a pause of the side's IO spent for nothing: the copy then also reads
from the source the regions those discards would have marked. That costs
copy time and no data, for a state only an operator makes, so no step is
added for it. Reason for the clear: the flag refuses a user-space write or
discard to the device node (EPERM), a zeroing of the device in the kernel
(EPERM), which is how the BLKZEROOUT ioctl and nvmet's Write Zeroes zero,
and nvmet's enable of a namespace over the device (EACCES); the reads,
writes and discards that reach the device as bios, those of a namespace
already enabled over it and those device-mapper remaps onto it, go on,
since the block layer only warns. dmsetup reads a device read-only while
its table's mode or the block layer's own flag of the device says so, and a
reload of a read-write table clears only the first; the lab fact is
`cnagent.md` CN10's, A read-only device is made writable. dnv never makes a
device read-only ([D11]); an operator's `blockdev --setro` does, and
without the clear the read's name of such a device would bring a
`SyncupSide` on every second round that cures nothing (`dnv-worker.md`
RW4).

DN11. **`sp_level` gating** (`architecture.md`, SpLevel; numeric
comparisons — the enum values are ordered). Levels are desired state:
raising tears layers down, lowering rebuilds them; bitmap chunks stay
applied-by-file throughout (SH21).

| condition | additional dn behavior |
|---|---|
| at or above `SP_LEVEL_READONLY` | nothing — the level has no DN-side behavior; read-only is enforced on the CN's user-facing namespaces only (`architecture.md`, [D11]) |
| at or above `SP_LEVEL_NO_MIGRATION` | no migration dm-clone: no `DnMigrFinalName`, no `nvme connect`, no `DnMigrMetaDmName`; a destination side keeps its per-CN exports on dm-error, all namespaces `AnaGrpIdInaccessible` |
| at or above `SP_LEVEL_NO_SIDE` | no nvmet exports at all (side subsystems and migration-source subsystem removed); dm devices remain |
| at or above `SP_LEVEL_DISABLE` | only the side device and its allocation record remain, and a migration destination's clone-metadata record; the DN9 zeroing goroutine keeps running at this level too, and a destination takes the run its zeroing waits for (DN13) — provisioning sits *below* the level ladder |

The CN-only intermediate levels (`SP_LEVEL_NO_CLONE`,
`SP_LEVEL_NO_THINPOOL`, `SP_LEVEL_NO_REDUND`) have no DN-side behavior
either — on the DN, every level below `SP_LEVEL_NO_MIGRATION` behaves like
`SP_LEVEL_READWRITE`.

**dnv has no DN-side read-only mechanism at all** (`architecture.md`,
[D11]). nvmet opens a namespace's backing device for reading and writing,
so no export's namespace can be enabled over a read-only top device; and a
read-only flag does not stop the reads, writes and discards of a namespace
already enabled over the device, nor the writes device-mapper remaps onto a
device *below* the top, because the block layer only warns on a bio that
writes to a read-only device. The DN could not fail writes even if it
wanted to: md superblock and bitmap writes, resync, failover assembly and
the health-check block writes of `architecture.md`, Group on-leg layout:
meta region, data region, health block, must keep flowing at every
read-only level. dnv therefore never makes a per-CN dm-linear or
`DnSideName` read-only, whatever the level, and a converge clears an
operator's flag on them (DN10, A read-only device is made writable).
`SP_LEVEL_READONLY` is enforced solely on the CN's user-facing namespaces,
by reloading each `CnNsDevName` onto a dm-flakey table that errors writes
(reads pass, writes error).

DN12. **Migration source** (`migr_src_conf` set): the three src steps of
`architecture.md`, Migration, numbered as there and run in the order given
there, which takes step 3 in two parts, its build and its port link. The
dn's part of them is the gate on that build and the two-phase fence of
step 2 (below), and the ANA groups: step 1 moves the per-CN namespaces to
`AnaGrpIdInaccessible`, and the `MigrSrcNqn` export's one namespace,
`sideNsid`, sits in `AnaGrpIdOptimized`.

**The `dst_provisioned` gate.** With `migr_src_conf.dst_provisioned` false
the source behaves exactly as if `migr_src_conf` were absent
(`architecture.md`, Migration); the one difference is reporting, where the
would-be `migr_src_info.dm_linear_info` and `.nvmeof_info` are
`RES_STATUS_PROVISIONING` instead of absent, with no reason and with the
details "waiting for the cutover" while `migr_src_conf.cutover_pending` is
set and "side provisioning" otherwise (DN18). The worker sends
`dst_provisioned` true only once the destination is provisioned and the
cutover has started (`dnv-worker.md` RW15), so `cutover_pending` changes
nothing on the source but that text. With `dst_provisioned` true the three
steps run in that order, and `cutover_pending` changes nothing of them.

**Step 3's build gates steps 1 and 2.** The converge builds step 3's
export first: the `DnMigrSrcName` linear and, at a level with an export
layer, the `MigrSrcNqn` subsystem with its allowed host and its namespace,
probe-first, all of step 3 but the port link. When any part of the build
fails, the converge runs neither step 1 nor the suspend of step 2 and goes
no further: its `migr_src_info` rows carry the failure, its per-CN rows are
read as a background read reads them, and a fence that an earlier converge
began is settled as under rule 4 below. Until a converge's build has held,
no converge of the migration has run steps 1 and 2, so there a failed build
leaves the side serving, and a later converge of the side builds again:
the side's verdict names the failed part (DN16), so the worker's next round
sends the `SyncupSide` again. Once one has held, a failed build undoes
nothing an earlier pass did of steps 1 and 2 and the port link: it only
stops its own pass. The port link itself comes after steps 1 and 2, so its
failure cannot stop them; its row, the export's, reads `RES_STATUS_ERROR`
with the refusal, and the verdict names it too, so the next converge links
the export — unless the node's port itself is gone: the row then reads
"the port is not there", which the DN's verdict names instead (DN16).
Reason: steps 1 and 2 cut the primary's
path through this side, and without the export the destination has nothing
to serve the leg from, so after a failed build they would leave the leg
with no usable path until a later converge's build held, which blocks the
pool's commits on the primary (`architecture.md`, Known limits) and can
fail over a healthy primary. A serving leg with an error row is the safe
state, and an operator can cancel the migration, with force once its
cutover has started (`architecture.md`, Migrations).

**The port link waits for the fence.** The link puts the export in the
destination's reach, and the copy may read a region before a write the
old primary still had in flight through a per-CN dm-linear lands there
([D12]), so a pass links the export only when every per-CN dm-linear of the
side that a fresh `dmsetup ls` finds, those of CNs the request no longer
names included, is proven fenced: absent, suspended (phase 1 below), or
with every target of its live table on its own dm-error (`sourceFenceGap`).
A pass with a gap links nothing: an export an earlier pass linked stays
linked, since that pass's fence held and nothing but a request that ends
the source role takes a source's dm-linear off its fence, and its row
reads as the link reads; an export not linked reads `RES_STATUS_PENDING`
naming the gap, on a converge and on a read alike, and the verdict names
it (DN16), so the worker sends the syncup again.

**The step-2 fence ([D12]).** Phase 1: suspend each per-CN dm-linear **in
place**, leaving its table alone, and record when. Phase 2, on the first
converge at or after `SuspendSeconds` have passed: reload it onto its
dm-error, which resumes it — unless the load fails, which leaves it
suspended on its pre-fence table (a reload fails closed, OS wrappers) until
a later converge's reload of it succeeds or the role's end resumes it (rule
2 below), so the bound the rules below keep holds only as far as those
reloads succeed. Swapping the table in phase 1 would error the very IO the
window exists to absorb; resuming without the swap would replay it onto the
side's data. The RPC never waits out the window — a one-shot timer arms the
converge that ends it, the agent's one background converge of a side
(`reconvergeSide`, SH27) — and every converge is idempotent, so an early one at an exporting level simply stays
in phase 1.

Four rules keep the suspension bounded, which is what makes it safe:

* A side whose linears are suspended but whose window start is unknown — an
  agent restart mid-window — is treated as **elapsed** once the restarted
  agent finds them so (`adoptFence`), and phase 2 runs on the side's first
  converge at a usable extent size that gets past DN8's side conf gate, so
  a restart that finds them suspended opens no second window. The window's
  start, and the mark rule 3 leaves when a level ends a window early, live
  only in memory; what a restart that does not find the linears suspended,
  or that holds no state for the side, does with the window is a known
  limit, and so is how long they stay suspended when a conf gate refuses
  the restart's stored request (Known limits).
* The role ending clears the window and returns the linears to their
  normal targets, resumed. The condition is a **state**, not an event:
  every converge of a side whose *effective* `migr_src_conf` is absent —
  dropped, or deferred behind `dst_provisioned` false — clears the window
  and resumes the per-CN dm-linears of that side it finds suspended
  (`unfenceLinears`), unless its sweep could not list the node's dm
  devices (DN6), so nothing has to remember that a window was ever
  opened. The set comes from the **enumeration** of what the node holds,
  not from the plan's cn list: a linear built for a CN that has since left
  `standby_id_list` is exactly the one a remembered list would miss, and
  leaving it suspended would queue bios with no timeout. A linear whose
  own dm-error waits on it is a fence cut after its load: that table is
  made live (`Dm.FinishReload`), whatever the CN is now, so the IO held at
  the fence fails; the build phase does the same before it converges a
  linear (DN10). Reason: on a failback after a demotion whose resume did
  not run, that IO is older than what the other primary wrote to the side
  since. Any other linear ends its suspension onto a table the IO it holds
  may go to: for the primary the device it serves through — the side
  device, or on a migration destination its dm-clone — and then its own
  dm-error; for any other CN its own dm-error alone, where the IO fails.
  It tries those targets in that order, and for each takes the live table
  when it maps the target, resumed with any waiting table dropped (OS
  wrappers), and otherwise a waiting table that maps it, made live
  (`Dm.FinishReload`): a promotion cut after its load, whose held IO is
  then served, even in a pass that stops before its build. So a fenced
  linear of a migration that is over ends its suspension without the
  dm-error swap the side no longer needs: a standby's held IO fails on its
  dm-error, and the primary's reaches the device it serves through. The
  build phase then reloads the linear onto the target the new desired
  state wants.

  Four kinds of linear stay suspended through this step. The first is the
  primary's, while DN10's fence check fails: it comes last, and its
  resume or finish onto the device it serves through opens its path, so
  it waits for the check as the build's step does. The second is one none
  of whose tables maps such a target: a linear that is not the primary,
  live on the side device or the dm-clone with no dm-error waiting — a
  demotion whose load failed (DN10), whose resume would release the old
  primary's queued IO onto the side's data — or a primary live on a
  dm-clone of a migration the request no longer names. The third is one
  whose tables do not answer. The fourth is one with a table waiting and
  a target whose number does not answer, since the waiting table may map
  that target; with no table waiting, such a target is passed over for
  the next, as a migration destination's dm-clone not built yet is. The
  build phase reloads a wanted one onto the table it wants, and the step
  before the sweep's first layer retires one the desired state no longer
  names onto its dm-error (DN6); either reload fails the IO a fenced
  linear holds. While no converge's build phase
  reloads it — one that stops at the side-device gate (rule 4 below), a
  destination that cannot read where its stacks serve from (DN13), or a
  build whose step for that CN's dm-error, or whose read of the linear's
  waiting table, fails (DN10) — such a linear stays suspended and queues
  its IO, the closed side.
* Tearing the side down, or taking its exports away, inside the window
  ends the window early, with the same reload. **Before** its first layer
  (DN6) the sweep puts every suspended per-CN linear it is about to
  remove, or whose export it is about to remove, on its dm-error and
  resumes it — never a bare resume, which would replay the absorbed IO
  onto the side's data — because disabling an nvmet namespace first waits
  for every request in flight on it, and one whose bio a suspended dm
  target holds never completes. A request that also ends the role is rule
  2's case first: its pre-step resumes the linears that rule resumes onto
  their pre-fence tables before this step runs, and this step retires the
  ones it leaves. A level with no export layer —
  `SP_LEVEL_NO_SIDE`, which keeps the linears and takes only their
  exports, or any level above it — ends the window outright: for a source
  side at such a level the sweep's pre-step marks it over (`endFence`),
  the way an adopted one is, until the role itself ends (a state again,
  and in memory like the window's start), so a later converge of the same
  process at an exporting level — the level coming back down — rebuilds
  the exports over linears on their dm-errors instead of opening a second
  window over them. A restart forgets the mark (Known limits).
* A converge that stops at the side-device gate — *any* DN9 outcome short
  of ready: still provisioning (zeroing, or zeroed and not yet released by
  the control plane), or a side-device fault (an unreadable disk, "record
  missing", "not zeroed", a refused allocation, a table or probe that
  would not converge) — or at the gate on step 3's build (above) skips the
  whole per-CN stack, but never the fence (`settleFence`): inside the
  window it re-arms the timer; past it, it finishes phase 2 itself.
  Nothing else would end the window there: the timer nils itself before
  converging, the only other unfences are the two above and neither
  applies while the role, the side and its exports are still wanted, no
  periodic converge of a side runs, a side's background read neither
  converges nor bumps a revision, and the converge a read's verdict brings
  through the worker stops at the same gate.
  One transient probe failure would otherwise leave the linears suspended,
  queueing bios with no timeout, until the worker next happened to re-sync
  the side. Running phase 2 under that gate is safe: it
  only puts each per-CN dm-linear on its dm-error, building either device
  where it is absent, as after a level with no export layer marked the
  fence over (`endFence`), and that only moves the side further from
  exporting data.

While the window is open the per-CN `dm_linear_info` is `RES_STATUS_OK`
with details "suspended (migration cutover grace window)", unless DN9's
gate is closed, when it reads `RES_STATUS_PROVISIONING` unprobed (DN18):
it is an expected, time-bounded state. A background read reads the linear
by the test phase 1 converges it to — there and suspended, on whatever
table it carries — so the converge and the read report the same status for
the same state, a healthy cutover reports no table mismatch, the second
window of Known limits included, and a linear found absent inside the
window reads `RES_STATUS_MISSING`, one found resumed `RES_STATUS_ERROR`.

**Ending the role removes nothing directly.** `DnMigrSrcName` and its
`MigrSrcNqn` export simply stop being wanted, and the sweep takes them (DN6
L4 and L1) once every side of the sp this node may host is held. The
linear is keyed by `(sp_id, migr_id)` and the export by the cluster, dn, sp
and migration ids; neither names a side, so both are judged by the claim
rule — no side of this DN whose stored request this process holds still
names that `migr_src_conf` (it holds none for a side DN2's reload skipped)
— rather than by an "applied source" the converge would have overwritten
on its way past. Deferral is the same condition: while `dst_provisioned`
is false the effective source conf is absent, so anything an earlier pass
built for it is unwanted and goes, which is what makes "behaves exactly as
if `migr_src_conf` were absent" true of the removal half as well.

DN13. **Migration destination** (`migr_dst_conf` set).

**Provisioning first.** The destination zeroes like any side of its
group: its request carries the group's length to zero (`dnv-worker.md`
RW15), and DN9 zeroes that length before anything is copied. Before it
zeroes, at every level, it takes its run in the clone-metadata area
(`holdMigrMeta`): the record alone, through `AllocCloneMeta`, with the
run's head zeroed before the record is persisted as for step (2), and
nothing above it — the ordering and its reason are `architecture.md`,
Migration, Phase 0. While the destination
side's own `side_conf.provisioned` is false, or its record's
`zeroed_bytes` is short of its `zero_bytes`, **none** of steps (1) to (5)
run. The converge goes no further than the DN9 shape — the extent record,
`DnSideName`, the run's record and the zeroing goroutine — and sets up
none of the per-CN stacks, the metadata wrapper, the source connection or
the dm-clone. Nor does the gate remove any of them: neither the flag nor
the record's counts enter the wanted set the sweep removes against (DN6).
Below
`SP_LEVEL_NO_MIGRATION`, `migr_dst_info.target_info` and `.dm_clone_info`
report `RES_STATUS_PROVISIONING` with details "side provisioning" — at or
above it the level comes first and no `migr_dst_info` row is emitted at all
(DN18). Bitmap chunks pushed meanwhile are still persisted and counted as
applied (DN15) and are applied when the dm-clone is finally created
(`architecture.md`, Migration, says when the worker reads the leg bitmap
they come from). Cancelling the migration inside this window is the DN9
cancel-and-wait path: the goroutine is stopped and waited for before
`DnSideName` is removed.

**No room is a wait.** When the area answers that it has no free run for
the destination's run — the allocator's refusal, an error of its own type,
so the caller does not read the text to decide — the side zeroes nothing:
no goroutine starts, so its zeroing stays incomplete, the worker never
flips it, and the source keeps serving as if no migration had started.
`side_dev_info` reads `RES_STATUS_PROVISIONING` with the details "waiting
for metadata room: " followed by the area's own message, and the two
`migr_dst_info` rows, where the level emits them, read the same in place
of "side provisioning". Nothing runs the converge again by itself: the
side's read leaves the side out of its zeroing check while its side device
row reads that refusal, and names the side once the area could supply the
run — when a destination role of the node ends and its run is freed (DN6) —
so the worker's re-send takes the run and starts the goroutine (DN16). The
read's row decides, not the area's answer alone: a side device with a
fault of its own — absent, on another table, suspended — is one a converge
acts on before it reaches the run, and it is named whatever the area
answers. Any other refusal of the run — a record of this migration smaller
than the request, a run larger than the whole area, a zero
`migr_dst_conf.block_size` — reads `RES_STATUS_ERROR` on `side_dev_info`
with the refusal, the rows above it staying "side provisioning". A
re-sent request meets it the same way, so the read names nothing for it
while the side device row reads it; a run whose write failed is named like
any side that zeroes nothing (DN16).

**Waiting for the cutover.** With the gate open and
`migr_dst_conf.cutover_pending` set, the converge runs step (2) — the
wrapper over the run the side took before zeroing — and builds the per-CN
stacks, and nothing more: no walk of the source connection, no connect,
no dm-clone and no status read. Where the stacks go is read as after a
step that stops (below); a destination has no dm-clone before its
cutover, so they take step (1)'s shape, each on its dm-error with its
namespace `AnaGrpIdInaccessible`. A background read reads step (2) and
where the stacks are, and no further. Once step (2) holds, `target_info`
and `dm_clone_info` read `RES_STATUS_PROVISIONING` with the details
"waiting for the cutover" and the reason `RES_REASON_AWAITING_CUTOVER`, in
the converge and in the read alike, from what that converge or read itself
found of step (2) and from the request's flag, never from a text; the
worker's cutover reads that reason (`dnv-worker.md` RW18), and the
side's verdict does not name them, as it names no `RES_STATUS_PROVISIONING`
row (DN16). The per-CN rows of a waiting pass are named as every per-CN
row is, so a primary stack that did not converge where the pass put it
brings the worker's re-send. A pass whose step (2) stops reads as the
shared rule below gives it, which the verdict names, save a refusal of the
run a re-sent request meets the same way (DN16), so the re-send builds the
wrapper the cutover waits for. Reason: the source still serves and has
built no migration source export, so there is nothing to connect to, and
only the worker's cutover ends the wait; but the cutover waits for the
primary's path through its export (`dnv-worker.md` RW18), so a primary
stack that did not converge, with nothing naming it, would hold the
migration until the SP's next revision. The request that clears the flag
runs steps (3) to (5).

The worker never sends `cutover_pending` again once its cutover cleared
it, so a pass that waits for the cutover and finds a per-CN stack serving
through the dm-clone converges a request older than the one whose
converge built that dm-clone. That pass leaves the stack serving through
the dm-clone, as a step that stops does, until the worker sees the side's
older revision and sends the newer request again (`dnv-worker.md` RW4).
Reason: reloading the leg's only serving path onto its dm-error would
fail host IO until that request came.

With the gate open, the five dst steps of `architecture.md`, Migration,
numbered as there. What the dn adds to them: the slot of step (2) is the
run taken before zeroing (above), contiguous `DnCloneMetaUnit` units of the
[D13] clone-metadata area, `CloneMetaUnits` of the side's `ext_cnt` extents
and `migr_dst_conf.block_size` (`migrMetaUnits`; `architecture.md`,
Metadata units), whose head is zeroed **before** its record is persisted so
that bytes an earlier migration left in those units cannot be misparsed as
a dm-clone superblock; step (2) finds that record and builds the wrapper
over it, and refuses as the run's own step does — no free run reads both
`migr_dst_info` rows `RES_STATUS_PROVISIONING` with the wait's details, any
other refusal the pair the shared rule below gives; the connect of step (3)
carries the hostnqn `DnHostNqn` of this cluster and dn (SH20), the one
field by which the connection is later attributed to this agent (DN6); the
dm-clone of step (4) carries the features **no_hydration and
no_discard_passdown** — both are mandatory on **every** dnv dm-clone, dn
and cn alike (`cnagent.md` CN18), because the bitmap protocols of
`architecture.md`, Bitmap push protocol and raid0 bitmap math, use a
discard on a dm-clone as the metadata-only "mark this region hydrated"
primitive: dm-clone turns discard passdown on by default whenever the
destination's discard granularity is no larger than one region — a
dm-linear over a raw disk always satisfies that — and would then *also*
remap the discard to the destination. The hazard is **after** the cutover,
not before it: host IO already flows through the destination dm-clone, a
host write hydrates region *r*, and a skip-bitmap chunk whose bit for *r*
was read from the CN thin metadata before that write arrives later — pushes
are legal at any time and a restart re-applies every stored chunk — so the
resulting discard would destroy the only copy of an acknowledged write.
Without passdown the same discard is the metadata no-op that
`architecture.md`, Bitmap push protocol, and `architecture.md`, [D7]
assume, and a pass that creates the dm-clone re-applies the applied set
onto it (SH21 to SH23); and step (5) puts the primary's namespace in
`AnaGrpIdOptimized` and the standbys' in `AnaGrpIdNonOptimized`. The
implemented converge order differs from that numbering without changing any
end state (`SyncupSide` builds bottom-up: slot, connect, clone, linear,
"ana_grpid"): `ensureMigrDst` runs steps (2) to (4) **before** the per-CN
stacks converge, so a pass that runs steps (2) to (4) and finds no per-CN
stack *creates* the primary's dm-linear directly on the dm-clone and puts
its namespace straight into `AnaGrpIdOptimized`, unless a step of it stops
(below). A migration whose record the create wrote with `cutover_pending`
set never takes that path: the pass that waits for the cutover builds its
stacks first, in step (1)'s shape, and the request that clears the flag
moves the primary onto the dm-clone with step (5)'s reload. Step (1)'s
dm-error and `AnaGrpIdInaccessible` shape is what a pass builds when its
source connection answers with no namespace device, or when a step stops or
the pass waits for the cutover and it finds the dm-clone absent or, with
every read answered, no per-CN stack serving through it (below); step (5)'s
*reload* then moves the primary onto the dm-clone in a later pass that has
one to serve through: the converge of a `SyncupSide`, or DN2's re-run after
a restart. Trying step (3) again (`architecture.md`, Migration) is done in
two tiers: the retry within one pass, and past it the worker's re-send
(below). A converge pass whose sysfs walk finds no controller for the
source — no subsystem entry, an entry the kernel keeps with no controller
in it (`architecture.md`, Teardown by sweep), or one that lists only
controllers whose device is deleted (`cnagent.md` CN10) — connects, and
after a connect that failed connects again, pausing
`DnMigrConnectRetryPause` between attempts, for as long as the pass's
connect budget still covers the pause, each failed connect's own time
drawing on it too (`connectMigrSrc`, a `WaitBudget`, the dn twin of
`cnagent.md` CN10's in-pass retry), so a connect that runs long can spend
it at once. The budget is `DnMigrCutoverConnectBudget` in the converge the
cutover brings and `DnMigrConnectPassBudget` in every other. The converge
the cutover brings is that of a `SyncupSide` whose request carries
`migr_dst_conf` without `cutover_pending` while the request this process
held for the side before it carried the flag for the same migration; the
RPC reads the held request before it saves the new one and lets it replace
the held one (SH5), and stores nothing of the reading. Every other converge
keeps the shorter budget, among them a `SyncupSide` that finds the process
holding a request without the flag or none for the side, and the DN12 fence
timer and DN2's re-run, which converge a request the process already holds.
The error is not classified: an export not linked yet, a source disk node
that is down and a refused host are tried alike, and the budget caps how
often. Reason: after the cutover the source links its migration source
export to its nvmet port only after its step 1 and the suspend that starts
its step 2 (DN12), in its own pass, so the pass the cutover brings often
connects too early. The worker sends the request that brings the cutover at
once (`dnv-worker.md` RW6), but it sends it again only on the side's next
round, up to one interval later (`dnv-worker.md` RW4), the leg in the
migration gap all that time; the longer budget is sized to outlast the
source's pass on a loaded node, so that normally the gap holds only the two
sides' own steps. A process gives it to one pass per cutover, since once
that pass's request has replaced the held one the process holds no request
with the flag, so a source that never answers holds the side's locks that
long once, not on every re-send and not on every revision. A request
without the flag whose save fails is refused before it replaces the held
one (SH5), so the process still holds the request with the flag, and the
converge of the request the worker sends again is still the one the cutover
brings. The longer budget is a bound, not a wait for the source: a source
whose pass outlasts it leaves the gap to the converge of the worker's
re-send (`architecture.md`, Known limits), and so does a source slower than
the shorter budget wherever no pass gets the longer one: for a migration
whose record never carried the flag (`architecture.md`, Upgrade in
lockstep), and wherever the process holds no request with the flag when the
request that clears it comes, as after a restart inside the cutover's
converge, whose re-run starts from the stored request alone, or after a
restart that left the process holding no request for the side, as a lost
`--local-store`, a missing `side-*` file or a side DN2 skips does. After a
connect that succeeded the pass re-reads the subsystem until the source's
namespace device is there, pausing `DnMigrDstNsPause` between reads and
`DnMigrDstNsWait` in all (`awaitMigrSrcNs`, a `WaitBudget` of its own) —
the kernel returns from the connect once the controller is live and only
queues the namespace scan that adds the device, so a single re-read could
fail the target "controller has no namespace" for a device milliseconds
away. The wait also holds for the head's ng device listed beside its node
(`SubsysState.NgListed`), which the kernel adds last, once the node can be
opened by its number, which the dm-clone's table takes; past the budget the
head is used as the last read found it (the dn twin of `cnagent.md` CN10's
head wait); a read that fails ends that wait at once. Both waits hold the
pass's DN1 locks, so a `SyncupDn`
waits behind them, about the two budgets together and longer when a connect
itself runs long, and while that `SyncupDn` waits for the node write lock
every later call, task and background read of the agent that takes the node
lock waits too (SH30). No read of the side starts while the pass runs,
since its converge mark stands (SH30): the side's rounds answer at once
from the observation before the pass, which ages for as long as the pass
runs (`dnv-worker.md` HL7). A re-sent `SyncupSide` against a source that
keeps refusing holds the locks about the shorter connect budget; its pass
ends in the observation its reply stamps, and the worker's loop of the side
waits for that call before its next round (`dnv-worker.md` RW1). The
dm-clone holds the source's multipath head open, so after the host deletes
the source's controllers — as it does when the target refuses a reconnect
with DNR — the walk finds the subsystem's entry still there with no
controller in it, and the side's next converge connects again: step (4)
reloads the dm-clone onto the namespace device the new controller brings, a
new multipath head with a new device number. That converge is the
`SyncupSide` the side's verdict brings once a read finds the connection
gone and names the destination's rows (DN16), or DN2's re-run. When the
connect still fails once its budget is spent, the pass records
`target_info` as `RES_STATUS_ERROR` with the connect's error, and nothing
runs the converge again by itself: the second tier is the worker's re-send.
The side's verdict names the rows every step that stops leaves not as
wanted, on the converge's reply and on the read after it, while a re-sent
`SyncupSide` would act on them (DN16), so the worker sends the `SyncupSide`
again on its next round (`dnv-worker.md` RW4). That covers the connect, the
slot or its wrapper, a walk of the source connection that did not answer,
the dm-clone, the status read, hydration that will not converge (a knob or
the enable), as the status line read after the messages shows it, a step
(5) that leaves the primary's dm-linear or its export unconverged (the
linear onto the dm-clone, the namespace in `AnaGrpIdOptimized`), and a pass
that waits for the cutover and leaves them unconverged where it puts them
(above). Three states leave the target row unnamed, since a re-send would
do nothing for it (DN16): a controller the walk finds with no namespace
device, live or not, whether this pass's connect brought it or an earlier
one did, which leaves the dm-clone row unnamed too while that row reads the
walk's answer; a source controller with a namespace device whose paths are
not live, which the kernel reconnects by itself — no converge connects
beside a controller; and a refusal of the run that a re-sent request meets
the same way, which leaves the dm-clone row unnamed too. Over a namespace
device a fault of the dm-clone's own is still named, and the next read
names the dm-clone once the namespace device is there. With the source
having handed IO over by then (DN12), a destination not serving through its
dm-clone leaves the leg with no serving path until a re-send finishes it,
and one whose hydration is off copies nothing in the background. While no
worker drives the pool, a stopped step stays as it is (Known limits).

**Short of the source connection's own answer, a step that stops takes the
serving path neither onto the dm-clone nor off it.** Where the per-CN
stacks go is read instead from the dm-clone and the side's per-CN stacks
as the pass finds them (`migrDstStopped`): when a stack serves through the
dm-clone — its dm-linear maps it and its namespace is in
`AnaGrpIdOptimized` or `AnaGrpIdNonOptimized` — the primary's goes or
stays on it as after the whole sequence; when the dm-clone is absent, or every read answered and no stack
serves through it, the stacks sit on their dm-errors with every namespace
`AnaGrpIdInaccessible` (step 1); when a read the answer needs did not
answer — the dm-clone's own, its device number, a dm-linear's or a
namespace's — and no stack was found serving through it, the pass leaves
the per-CN stacks exactly as they are and reports them as a background
read would. Only a pass that serves through the dm-clone puts a namespace in
`AnaGrpIdNonOptimized`: over the dm-clone, that is a CN a primary flip
demoted whose fence failed, while the new primary's path waits for that
fence in `AnaGrpIdInaccessible` (DN10). A dm-linear left suspended with a table waiting, a reload cut
after its load, is judged by its waiting table, where its last pass put
the stack: judged by its live table, a promotion onto the dm-clone cut
after its load would read off the dm-clone, and its stack would be resumed
on its dm-error, failing the IO it holds. One unanswered command must not
reload the leg's only serving path onto its dm-error, and a stopped pass
must not put the stacks back on a dm-clone the source connection's answer
took them off. The namespace's group is the half of that read that records
the answer: the pass that takes the stacks off moves every namespace to
`AnaGrpIdInaccessible` even when its reload of a dm-linear is refused, and
that dm-linear stays on the dm-clone (a reload fails closed; a later pass's
pre-step resumes the primary's there when no dm-error table waits on it,
DN12 rule 2, and the build reloads any other). The read covers only the
CNs the side's request lists, so when a primary flip also drops the old
primary, whose stack goes with it (DN6),
the read finds no stack serving through the dm-clone and the new primary
waits on its dm-error until a pass runs the whole sequence: the re-send
that the stopped step's named row brings (DN16). The source
connection's own answer, that there is no namespace device to read from —
no controller and a connect that failed or brought none, or a controller
without one — puts the stacks on their dm-errors whatever the dm-linears
show, as a level that suppresses the role does (DN11): the dm-clone has
lost the device it reads unhydrated regions from. The pass leaves the
dm-clone in place. Hydration that will not converge (a knob or the
enable), with the status read after it answering, is decided like the
whole sequence: steps (2) to (4) held, the dm-clone reads through to the
source this pass found, and the primary's stack goes onto it.

**One rule decides the destination's rows on both channels.** The two
channels a side's observation comes from, a converge and a background read
(SH28, SH29), decide the status of `migr_dst_info.target_info` and
`migr_dst_info.dm_clone_info`, and where the per-CN rows are judged to
serve from, by one rule, from what each reads of the destination in the
order of its steps: step (2), the run behind the area's own gates and its
wrapper; while the cutover is pending, nothing past it; step (3), the walk
of the source connection; step (4), the dm-clone on the table the step
builds; and the dm-clone's status line.
The read only reads. The converge reads what its own steps left, and a
step whose command fails reads as not held, the command's error in the
details of the row it concerns. So for the same state the two report the
same statuses, and a row's epoch moves only when the state does — a pass
that is cut off, a read a syncup cancels or a converge whose call was cut
off, records no row it makes after the cut (SH14) — with one exception. A
converge one of whose commands took effect in
the kernel and still failed, as a killed one can (SH15), reads as not held
a step the node holds, so its statuses, and the side's health epoch with
them, can differ from a read's until the next converge finds the step
held. The rule:

* `target_info` reads step (2)'s refusal first — `RES_STATUS_PROVISIONING`
  for an area with no free run (above), `RES_STATUS_MISSING` for any
  other — then, while the request carries `cutover_pending`,
  `RES_STATUS_PROVISIONING` "waiting for the cutover", then the source
  connection: `RES_STATUS_ERROR` when the walk did not answer or a
  converge's connect failed, when the walk finds no controller, when the
  controllers have no namespace device, or when none of them is live, and
  `RES_STATUS_OK` otherwise;
* `dm_clone_info` reads the first step that stopped — step (2)'s
  refusal, `RES_STATUS_PROVISIONING` for an area with no free run and
  `RES_STATUS_ERROR` for any other; then, while the request carries
  `cutover_pending`, `RES_STATUS_PROVISIONING` "waiting for the cutover";
  then `RES_STATUS_MISSING` "target not connected" when the source
  connection answers that there is nothing to read from, and
  `RES_STATUS_ERROR` for a walk that did not answer, step (4)'s dm-clone
  and its status read — and past them `RES_STATUS_ERROR` with the details
  "dm-clone metadata mode " and the mode while the line shows the
  dm-clone's metadata read-only or failed, then `RES_STATUS_ERROR` while
  the status line does not show the knobs the conf sets and hydration on,
  or does not parse, and `RES_STATUS_OK` once it does. dm-clone leaves
  read-write mode when an operation on its metadata fails, and no step
  brings it back: a reload of its table would reopen its metadata from
  its last commit, and read the regions copied since from the source
  again, over what was written to them. So the side's verdict does not
  name the row (DN16), and no re-send repeats a converge that cannot cure
  it. While the copy does not show whole only an operator ends the
  migration, at what a forced end costs (`architecture.md`, Migrations;
  `operations.md`, Ending a migration with force): in a pool with RAID1,
  leg repair ends a bad leg's migration after the cutover only once its
  copy shows whole, and then replaces the leg where another leg of its
  group is in sync with a zero `err_epoch` (`dnv-worker.md` AR8);
* both rows carry the reason `RES_REASON_AWAITING_CUTOVER` while they read
  the wait for the cutover, and no reason in any other state;
* the per-CN rows are judged where the rule puts the stacks (above), and,
  where a pass that stopped or waits for the cutover cannot read where
  they are, by the dm-clone's presence.

`dm_clone_info` carries the raw status line whenever the converge or read
that made the row read it, whatever the row's status — the line SH17's
status read answers, none when its read without the flag failed — because
`FinishMigration` judges hydration from it (`architecture.md`, Migrations): a read reads the line whenever
the dm-clone is there, short of the wait for the cutover, which reads
nothing past step (2), and a converge only once its steps through step (4)
have held, so the two channels' details can differ where their statuses
agree. What a pass serves from stays the steps' above. Reason: two
reports of one device cannot both be right, and rows that differ between
the channels flip their status, and the side's health epoch with it,
each time a converge's observation and a read's follow each other, while a
command that took effect and still failed makes them differ once, until
the next converge.

**Retiring the role is the sweep's, and it starts with a repoint.** When
`migr_dst_conf` goes — the finish of `architecture.md`, Migration, or the
side leaving its DN's list — or a level at or above
`SP_LEVEL_NO_MIGRATION` suppresses the role,
`DnMigrFinalName`, `DnMigrMetaDmName` and the source connection stop being
wanted and DN6's layers take them, clone before connection and wrapper
after both, once every side of the sp this node may host is held. All
three are identified by `(sp_id, migr_id)` — the connection's NQN carries
the **source** DN's id, not this node's, so that pair is the only part of
it which names the migration. Nothing in that NQN names *this* agent
either, and the nvme host namespace is per kernel, so the connection is
attributed first by its controller's "hostnqn" (DN6): a controller some
other dn agent on this node opened is not a candidate at all. What that
leaves is decided by the claim rule: no side of this DN whose stored
request this process holds (it holds none for a side DN2's reload skipped)
still names that `migr_dst_conf` under a wanted destination role. That is
the whole replacement for an "applied destination" to diff against — a
field the converge would overwrite on its way past, so a removal that
failed would be forgotten by the pass that was meant to retry it.

On the finish path the per-CN dm-linears are **kept** and still map the
clone, so the sweep repoints each one onto the plain `DnSideName` first,
deciding that it needs the repoint by reading the linear's **live table**
rather than by remembering what it applied last time (DN6). Without that
the clone's removal fails EBUSY under the linear and the whole chain waits
a round for the build phase to repoint it. The metadata slot is released
only after the wrapper's removal has been **verified**, and only when the
record rule (DN6) also proves the slot orphaned; a slot whose wrapper would
not go stays allocated and is retried by the next pass. A level that only
suppresses the role leaves `migr_dst_conf` in the request, and with it the
slot's claim, which no level gates (DN6): the slot stays allocated, and the
dm-clone a lower level rebuilds over it resumes from its metadata.

**Chunks of a previous migration on the same side are quarantined.** The
side records the `migr_id` its stored chunks belong to, and a destination
converge whose `migr_id` differs drops them — files included — before step
(2); a push naming another `migr_id` never gets that far (DN15). Migration
ids are never reused, so a mismatch is proof the chunks describe a
different copy, and applying them would discard regions this migration
never copied, leaving the destination serving whatever its own extents
hold, which may be an earlier side's bytes (`architecture.md`, [D15]),
where the source's data should be.

**The clone-metadata area is per DN, and it is a real ceiling.**
`DnCloneMetaSize` is one region of the disk shared by every destination
role this node hosts, across every SP on it. A migration costs the units
its dm-clone metadata needs — a fixed base plus one byte per region, rounded
up to whole `DnCloneMetaUnit`s — so the area bounds the concurrent
destination roles per DN, and bounds them tighter for large sides at small
block sizes. `MaxMigrCntPerSp` bounds none of this; the control plane
counts the area's units and creates no migration whose destination lacks
the room (`architecture.md`, Metadata units), so this agent meets an area
with no free run only where the free units lie in runs too short, or a
run the count gave back has not been freed yet. That wait is the one
above: the side zeroes nothing, its rows read `RES_STATUS_PROVISIONING`
with the area's text, no health epoch is set, the source keeps serving,
and once one comes free the side's read names the side, so the worker's
re-send takes the run.

DN14. Reply `agent_reply` — the side-level sweep's verdict
(DN19) — `revision`, `side_info` — including
`zeroed_bytes`/`zero_bytes`, filled on every reply to a request DN8's
gates admit and whose save holds (DN9) — `bm_info`
(the applied set, SH21), and the stamp and save time of SH28. A request
whose save fails gets SH5's refusal instead, `agent_reply` and `revision`
alone (SH28).

### `PushMigrBitmap`

DN15. Gate: the side must be known, its `migr_dst_conf.migr_id` must equal
the request's `migr_id`, and the chunk's `bm_idx` must be below
`MaxMigrBmCnt` (`ReplyCodeUnknownObject` otherwise, the last refusal naming
the index and the limit). Only a destination side accepts chunks, and only
at an index a migration can hold: the worker cuts a leg's bitmap into at
most `MaxMigrBmCnt` pieces (`dnv-worker.md` BM7), so a chunk past it is
none of the migration's, and a file persisted for it would stay in the
applied set (SH21) every `SyncupSide` reply reports. The cn
agent bounds a clone chunk's index the same way (`cnagent.md` CN22). There
is **no revision gate**: the request carries no `revision` field at all. A
chunk is position-addressed data keyed by ids that are never reused, and
applying one never advances the stored revision, so a push the worker
planned against a report the agent has since replaced with a newer one is
harmless — while rejecting it would throw away work the worker has already
done and need a whole re-sync to re-drive (`dnv-worker.md` BM3). A chunk
equal, byte for byte, to the one the applied set holds at its index for
the same migration is answered code zero with nothing removed, nothing
saved and nothing applied: a worker pushes every piece again after each
read of the bitmap (`dnv-worker.md` BM7), and applying an unchanged piece
again would only pause the volume once more, as the cn agent's identical
clone chunk does not (`cnagent.md` CN22); the chunks above it keep their
places, as it keeps its length. Otherwise the push first removes the
migration's chunk files at its `bm_idx` and at every index above it below
`MaxMigrBmCnt`, by their paths (`Store.Remove`), so a file the startup
reload left unloaded goes too, and takes those indexes out of the applied
set. Reasons: a chunk above the index was placed behind the chunk the
push replaces, which may be of another length — an older build's chunks
are of any length (`architecture.md`, Upgrade in lockstep) — so it would
join the new piece at the wrong place, and the copy would never copy the
regions it then marks skippable; the worker pushes every piece above one
it pushes, in rising order (`dnv-worker.md` BM2), so the drop costs a save
and an apply, with its pause of the volume, for each of them, and only
when a piece changes. The chunk at the index
goes too, so that a save that fails leaves no older chunk there. The
removal comes before the save and syncs no directory: the save's
directory sync makes it durable with the new file (`architecture.md`,
Common agent rules), and a crash of the machine before that sync can
bring the removed files back, which a restart reloads (DN2). So a push
past the byte-for-byte check answers code zero only once its save holds;
a removal that fails, or a save that fails after it, refuses the push
with `ReplyCodeSaveFailed`, its `details` naming the index and the error.
A code-zero reply would let the worker push the next piece, whose save
could put it above an older chunk the removal left or a crash brought
back; the refusal ends the worker's plan, and its next offer, or an
accepted `SyncupSide` reply that comes first, pushes the piece again
(`dnv-worker.md` BM6, BM7). A removal that
fails saves and applies nothing and leaves the applied set as it was, even
where `rm` deleted some of the files before its error; the next push of
that piece removes them again and takes them out of the set. Then SH21 to
SH23: persist
the chunk at `LocalMigrBmPath`, recompute from the applied
set's contiguous prefix (SH23; shifted by the leg's `meta_blocks`),
discard the fully-skippable regions of `DnMigrFinalName`, in one call of
the agent's own process (`OsClient.DiscardRanges`: one open and one
BLKDISCARD per range, no child process), with the per-CN dm-linears that
map the dm-clone paused and its background copy stopped for the moment
(`architecture.md`, Bitmap push protocol, The apply pauses the writers). If
the dm-clone does not currently exist — not built yet, suppressed by
`sp_level`, or still behind DN13's provisioning gate — or is suspended, the
file still counts as applied; chunks are re-applied whenever DN13 step 4
creates, resumes or reloads the dm-clone. A **failed persist is
refused**, as above, with the error logged and neither the recompute nor
the discard attempted: not persisted is not applied, so the push adds
nothing to the applied set, which it has already left without a chunk at
its index or above (SH21), even when only the directory sync after the
rename failed and its file is in place. The cn agent acks a clone chunk
whose persist failed instead (`cnagent.md` CN22): a clone's chunks are
self-positioned, so no later chunk depends on it. Reply `agent_reply`
only.

### `GetDnInfo` / `GetSideInfo`

DN16. Each answers from the object's latest observation (SH28) and reads
nothing of the node: `agent_reply` is the observation's code, `revision`
its revision and the info its rows, beside the reply's stamp; it takes no
lock of the SH10 to SH13 hierarchy and starts no read. An unknown DN or
side pointer — one this process holds no request for, as when none was ever
accepted, or when the startup reload could not load or skipped its file
(DN2) and none has been accepted since — ⇒ `ReplyCodeUnknownObject` with
`revision` zero and no observation time (SH25). While the agent starts,
every info read, of a known object or not, answers `ReplyCodeStarting` with
no observation instead (SH33).

The one exception is an inspect call's: a `GetDnInfo` with `read_io_stats`,
which only the gateway's `InspectDiskNode` sends (`gateway.md`), answers as
above and, for a DN the agent holds once it has started, then also reads, at
the call, the disk's block counters, the kernel's sysfs "stat" file under
the disk's number (`Dm.BlockStat`), into the reply's `disk_io_stats`; a
starting or unknown-object answer carries none. It takes no lock of the
hierarchy, starts no read and stores nothing in the observation; a disk
whose counters do not read carries the read's text, cut as `cnagent.md` CN23
cuts it, never zeros. The reason is the cn's (`cnagent.md` CN23): the
counters are for a person, and no round, syncup reply or other caller
carries them. A disk's health beyond its counters — its SMART data, its
error counts — is the node's usual tools' (smartd, the Prometheus node
exporter), not dnv's.

The DN18 probes and the read-only **verdict** run in the object's
background read (SH29), under the DN1 locks, and the read stores both. For a known
object the verdict is the sweep of DN6 run with its removals left out — the
same enumeration, the same wanted set, the same comparison, nothing touched
— so a DN's read stores `ReplyCodeLeftover` while the node holds
node-level leftovers, while one of its listings does not answer, and while
the disk's identity is not confirmed (DN6's record step, which a
`SyncupDn`'s sweep runs too: for as long as the disk stays unreadable,
corrupt, another node's, or blank while DN5's format gate refuses it,
and the worker
re-sends `SyncupDn` on the rounds
whose reply carries the code), and a side's read while that side holds
leftovers, while one of its listings does not answer, and — the first of
the two comparisons a side's verdict makes beyond its sweep's — while its record,
read from a table this node has confirmed (DN5), still has bytes to zero
and no DN9 zeroing goroutine is running for it ("zeroing k/n MiB: nothing
is zeroing the side"; under `provisioned` true, where DN9's row 5 writes
the count complete and zeroes nothing, "zeroing k/n MiB: the count is short
under provisioned, and a converge writes it complete"). Only a converge starts that goroutine, and one that
could not — the startup reconcile's, while no read of the disk answered —
would otherwise leave every read reporting the same progress with nothing
to re-send its `SyncupSide`; each read takes the registry and the record
afresh, so nothing about the failed converge is remembered. A migration
destination that has not provisioned adds nothing while the side device
row its read just made reads the area's refusal of its run, as the area
answers it afresh (`readsRunRefusal`): `RES_STATUS_PROVISIONING` with the
wait's text for an area with no free run, and `RES_STATUS_ERROR` with the
refusal for any other — a zero `migr_dst_conf.block_size`, a record
smaller than the request, a run larger than the whole area. It zeroes
nothing until it holds its run (DN13), and the converge a re-sent
`SyncupSide` brings would stop at the same refusal. The read's row
decides, not the area's answer alone: both channels set that row only once
the side device held, so a destination whose side device reads a fault of
its own — absent, on another table, suspended — is named whatever the area
answers, since a converge acts on the side device before it reaches the
run. A destination whose run the area could supply, and that still zeroes
nothing, is named like any other side, so the re-send takes its run. A
record that `AllocSide` refuses, as one
that disagrees with the request, adds nothing either: no converge starts its
zeroing, and a re-sent request is refused the same way.

Both verdicts also name what their read found that a re-sent `Syncup*`
would cure (SH31). A DN's names its port under SH31's rule. A side's
names the rows a side's converge names too, from the rows of its own read
(`rowVerdict`), and a side's converge takes the same rows of its own build
after it, so the two channels name one node alike:

* The side device's row when it reads `RES_STATUS_MISSING` while
  `AllocSide` would hand a record back (`DiskMeta.SideAllocRefusal`): a
  record absent at `provisioned` false where an allocation would succeed,
  or a record that agrees with the request over a dm-linear that is gone;
  and when it reads `RES_STATUS_ERROR` over a record of a confirmed disk
  that is fully zeroed, so that the error is the side device's own: a table
  that differs, a suspended device, a check that did not answer. A
  converge that the check stopped before the stacks — the one a cutover
  brings, say — is thus named, and the read after it names what it left
  undone above.
* Each per-CN dm-error, dm-linear and export row, a migration source's
  dm-linear and export rows and a migration destination's target and
  dm-clone rows that read `RES_STATUS_MISSING` or `RES_STATUS_ERROR`, the
  primary's dm-linear that reads `RES_STATUS_PENDING` because its path
  waits for the fence (DN10), a migration source's export that reads
  `RES_STATUS_PENDING` because its link waits for the fence (DN12), or
  `RES_STATUS_OK` with
  `RES_REASON_DIFFERS` — an export that serves and whose ANA group
  differs. A part an export's build makes that is
  not there — its namespace, the namespace's enable, its link into a port
  that is there — is rendered as absent; any other as differing.

It names nothing of a side `AllocSide` would refuse (no room, a record
that disagrees with the request, a disk not confirmed): a re-sent request
is refused the same way, and the rows above are judged by the request's
geometry, which such a record does not have. It names no side device of a
provisioned side with
no record, whose row feeds leg repair (DN9), nor of a record not fully
zeroed, which the zeroing comparison above covers; no export whose
subsystem and namespace are there as built while the port itself is not
("the port is not there"), since the DN's verdict names the port and the
sides are not re-sent for the link alone; no migration destination's
dm-clone whose metadata is read-only or failed (DN13), which no converge
brings back; and no `RES_STATUS_PROVISIONING` row: a side still zeroing,
a side the control plane has not released, and a destination waiting for
its cutover or for room in the clone-metadata area are holds of the
design. An export that lacks more than its link is still named, and its
re-send builds the rest and fails at the link until the port is back.

A migration destination's two rows are named only while the converge a
re-sent `SyncupSide` brings would act on them (`nameMigrDstRows`). They
are named while the walk of the source connection finds no controller,
though they rest on another node, unlike a cntlr's legs (`cnagent.md`
CN30): they are one side's, the re-send's connect (DN13) is what cures
them once the old side's export serves again, and the cost is one
`SyncupSide` a round for that side alone. They are named while the walk
does not answer, too. The target row is not named while the walk finds a
controller that is not live, which the kernel reconnects by itself, or a
live one with no namespace device; nor is the dm-clone row then while it
leads with "target not connected", the walk's same answer, whether or not
a read that found the dm-clone standing added its status line after it
(DN18). Over a namespace
device the dm-clone row is the dm-clone's own, which a converge acts on,
and it is named as it reads. Neither row is named while the
clone-metadata area refuses the destination's run (`migrMetaRefusal`): a
zero `migr_dst_conf.block_size`, a record smaller than the request and a
run larger than the whole area meet a re-sent request the same way, as an
`AllocSide` refusal does. Reason: a converge connects only where the walk
finds no controller (DN13). Where it finds one, the target row's fault is
the kernel's to cure — a reconnect, or a namespace the source has not
added — and with no namespace device the converge builds nothing past the
walk either, so a name would bring a `SyncupSide` every round with nothing
to do for as long as that lasts. Where the walk finds none, the re-send's
connect is what cures the rows, and a walk that did not answer is read
again by the next converge, as any check that did not answer is (SH31).

The verdict reads only the rows its own pass just set, so nothing about a
failed build is remembered. Both store zero otherwise.

The read probes before it takes the verdict: the probe's read of the disk
can be the first to answer, which is what confirms the identity (DN5) and
loads the volume table a side's verdict reads its record from, and a
verdict taken first would report the table unconfirmed beside a meta row
that reads OK. A DN's verdict covers the node-level scope only and a side's
covers its own side; each drives its own `Syncup*`. The verdict is
recomputed by every read and kept only in the observation that read
stores, so a leftover that has since gone stops being reported once a read
finds it gone, without anyone clearing a flag. A side's converge stores
the code of its own sweep and of the rows its build made (SH28), which
leaves out the zeroing comparison only the read makes: while nothing
zeroes a side and the re-sent `SyncupSide` cannot start the goroutine, a
read's observation names the side and the converge's does not, so the
worker re-sends the `SyncupSide` on the rounds that answer a read's
observation. A DN's converge stores its sweep's code alone. A DN whose
stored `extent_size` is unusable has **no** verdict — the conf gate says it
converges nothing and sweeps nothing, so naming leftovers there would
report objects this agent has deliberately refused to touch — and neither
has a side whose DN is unknown or in that state, since its own geometry
comes from the DN, nor a side whose stored request DN8's side conf gate
refuses, which converges and sweeps nothing for the same reason. The side
device row of a side whose DN's stored `extent_size` is unusable reads
`RES_STATUS_ERROR` with the DN's own refusal ("invalid stored conf:
dn_bin_conf.extent_size is zero"), on a converge and on a read
(`ensureSideDev`, `probeSideDev`), and not the refusal of the table that
the DN's refusal leaves unconfirmed: the fault is the DN's conf.

A read never creates, changes or removes an object of the node, though one
that finds a migration destination's copy whole reads the dm-clone's status
once more without the noflush flag, which makes the kernel commit the
clone's metadata (SH17); a check round and an info read change nothing
at all, save that a round starts a read. In particular a read never
allocates a record and never registers a DN9 zeroing goroutine (registration
happens only on a converge path), and it reports `RES_STATUS_MISSING` for a
side whose record the converge has not written yet. That holds for the
verdict too: it enumerates and compares, and removes nothing. What a read
does change is the agent's own account of what it observed: the object's
observation (SH28), the SH14 tracker, the disk size the allocator reads, and
`DiskMeta`'s copy of the volume table, which a disk read that answers loads
(that disk read can be the one that confirms the identity, DN5) and which a
header other than the one it came from drops (DN18), so the converges, reads
and DN9 goroutines that follow re-read the disk. While the store refuses
writes, the DN's read also writes the store's probe file and removes it once
the write holds, and a probe that holds clears the store's second state
(DN18 says when it does not).

### `CheckDn` / `CheckSide`

DN17. Instantiate the SH24 to SH26 loop: a round answers from the object's
latest observation as the corresponding `Get*Info` does (DN16), and starts
the object's background read when SH29 allows one; while the agent starts,
every round answers `ReplyCodeStarting` with no observation and starts no
read (SH33). The read runs the probes of Probing and error capture and the
read-only verdict under the DN1 locks. That is what makes the retry
worker-driven: while leftovers exist, a read's verdict and a converge's
sweep both name them, so the rounds reply `ReplyCodeLeftover`, the worker
re-issues the `Syncup*` that owns them (`dnv-worker.md` RW4), and the sweep
inside it tries again — including after a restart, where the observations
the startup reconcile stores (SH28) report what the startup sweep left, as
it removes nothing (DN2). While the node's store disk refuses writes, the
re-issued `Syncup*` is refused for its failed save before its converge, so
it runs no sweep (SH5), and no syncup re-drives the leftover until a save
holds again. No other pass removes it but the DN12 fence timer's
converge of a side a `SyncupSide` of the process synced, whose sweep runs
as a syncup's: neither a background converge attempt (SH11) of a side no
`SyncupSide` of the process has synced nor a restart's reconcile (DN2)
removes anything (Known limits). The
conditions only a read's verdict names re-drive on the rounds that answer a
read's observation (DN16, SH31). While a leftover keeps every round
re-sending, each re-sent `Syncup*` cancels the read that the round which
brought it started, so a read of the object ends only where it beats the
re-send, save while the store's latest save failed, when a re-send cancels
no read (SH30); what that does to the worker's runs of rounds in a row is
the worker's (`dnv-worker.md` RW23; `dnv-worker.md`, Known limits). No
agent-side loop exists for leftovers, because the one the worker already
runs is enough; DN12's fence timer sweeps only as part of the converge it
runs for a reason of its own.

### Probing and error capture — `probe.go`

DN18. Probe map (all via SH17 conventions; a `res_name` and a probe per
resource). `RES_STATUS_PROVISIONING` rows are **healthy**: the resource is
deliberately not created yet, being prepared (the side device while it
zeroes at `provisioned` false, DN9), kept unprobed behind DN9's gate
after it closed again (DN9), waiting for a free run in the clone-metadata
area (DN13), or waiting for a migration's cutover (DN12, DN13), no action is
needed, and the worker never turns one into an `err_epoch`
(`architecture.md`, Live-state reporting); `RES_STATUS_ERROR` keeps meaning
*needs intervention*.

* `DnInfo.disk_info`, named by the `--disk` path: the disk's size and
  logical block size reads succeed and the block size is 512, by DN3's
  rule and the converge's own text, so a read and a converge report one
  row (DN5). It reads sysfs and the device's number alone, so it checks
  that the device is there with its geometry, not that it can be read.
* `DnInfo.meta_info`, named by the `--disk` path: a read of the header
  with O_DIRECT (`ReadBlockDirect`), so the disk answers it, not the page
  cache a side device keeps alive while it holds the disk open — a disk
  that fails every read reads `RES_STATUS_ERROR` here, which a buffered
  read could miss; the read cannot be cut off once it has started, and
  waits for as long as the disk holds the IO (`osclient.md`,
  ReadBlockDirect), holding the node read lock (a `SyncupDn` then waits for
  it, and once one waits, so does every later call that takes the node
  lock, a side's syncup, read or push and the fence timer's converge alike)
  and an `OsClient` slot, but not the disk table's lock, which
  it takes only after the read. It checks magic, version, CRC, the three
  layout fields against this
  build's constants (DN5) and the `cluster_id`/`dn_id`/`extent_size`
  identity (`DiskMeta.ProbeHeader`) — a header other than the one the loaded
  volume table came from (blank, corrupt, of another layout, or valid with
  another identity or another `format_uuid`) also drops that table, so
  whatever uses the table next re-reads the disk, its header and both
  slots with O_DIRECT too, since the page cache a side device keeps alive
  can still hold the old disk's header and table, and nothing is handed
  out or written from the old one, and a blank disk is then formatted only as
  DN5 allows — until then every side's lookup finds no record (the
  `side_dev_info` row below); a header read that did not answer changes
  nothing. The details when OK are `DiskMeta.Describe`'s summary (the table
  sequence, the side and clone-metadata record counts, the free extents and
  units, and the count of sides whose zeroing is not done, DN9); on failure
  the error text instead.
* `DnInfo.disk_counts`, no row: the disk counts (`architecture.md`,
  Live-state reporting), read from memory (`DiskMeta.Counts`) — the data
  area's extents, by the size the last answered size read gave and the
  header's `extent_size`; the volume table's free extents, side records
  and free clone-metadata units, the figures the meta row's details
  summarize; and whether those side records name exactly the sides of the
  stored request's `side_pointer_list`, by sp id and side id, the request
  whose revision the reply carries. They are sent only beside an OK meta
  row, from a volume table this node has confirmed for the request's
  cluster and dn (DN5), and once a read of the disk's size has answered;
  otherwise the part is left out, never filled with zeros, so a count not
  known never reads as zero. They are part of the info SH26 compares, so a
  change of the counts alone, a match that flips included, is sent.
* `DnInfo.port_info`, named by the agent's port id as a decimal — so on a
  node running several agents the rows differ: the configfs address
  attributes match the `--tr-*` flags and the three [D4] groups are
  present with their fixed states. A background read's probe reads them
  with strict reads (`Nvmet.ProbePortState`), so there a read that did not
  answer is an `ERROR` naming it; the `SyncupDn` converge's own check reads
  them loosely (`Nvmet.ProbePort`). What of the port the DN's verdict names
  is SH31's.
* `DnInfo.store_info`, the store row, named by the `--local-store`
  directory: the local store's second state of SH4 (`Store.Refusal`) —
  `RES_STATUS_ERROR`, with the latest refused write's error, from a save the
  disk refused until a later save or probe holds, and `RES_STATUS_OK`
  otherwise; no reason. Both channels fill it. The `SyncupDn` converge's row
  reads OK, since the converge runs only after its own save held, or at
  startup before any save (DN5), but where a store test write the disk
  refused came between that save and the row. While the second state holds, the
  background read first writes the probe file, `LocalDnProbePath`, the one
  file a read writes itself (SH17): random bytes, at least as many as the
  refused save tried to write, through the store's own write and under its
  bound (SH4). A probe that holds clears the second state alone, so the row
  reads OK in that same read, with no syncup, while the first state waits
  for a save of a request or a chunk (SH30), and then removes the file, so
  that it keeps none of the room it proved; one that began before a newer
  refused save clears nothing; a refused one keeps the state and gives the
  row its error, and once the row reads ERROR a refused probe leaves its
  epoch where it is. A removal that fails leaves the file until the next
  startup deletes it (SH6). A read writes no probe file while the second
  state is clear. Reason: the worker pushes a piece whose save failed
  again only after a later accepted syncup of its side or on an offer of
  its migration, and an offer pushes only while the primary reports a
  live path to the side and the side shows its dm-clone (DN15;
  `dnv-worker.md` BM2, BM7); a quiet node gets neither while the offers
  pause, so without the probe the row of such a node would read the
  refusal, with an old error, until the next save of anything, and the
  worker would offer the node for no new side for that long; and the bytes
  are random, since a file system that compresses or shares blocks stores
  zeros in next to no room.

  **The store test.** While the second state is clear, the agent's store
  test loop, which the startup pass starts once
  it has ended, writes the probe file of a disk node it holds every
  `DnStoreTestInterval`, `DnStoreTestSize` random bytes through the
  store's own write and under its bound, under a trace id of
  its own, and removes it (`Store.Test`); a write the disk refuses is a
  refusal as a refused save's is, the second state with the write's error,
  so the next read's row reads `RES_STATUS_ERROR` and the worker marks the
  node, and the reads' probe then takes over; a cut-off write changes
  nothing; an Error record names a test that failed, its write or its
  removal (`log.md`, The store test). No read writes for it, and no node lock is taken: it touches the
  local store alone. The join stops the loop (SH27). Reason: a store disk
  that fills while nothing is saved shows nothing until the next save,
  which may be the one a failover needs (`scope.md` entry "A failover does
  not bring a pool back while a disk node's agent takes no syncup"). The row
  is the node's alone: a side's refused save marks the node and no side;
  what the worker does with it is `dnv-worker.md` HL1's.
* `SideInfo.side_dev_info`, named `DnSideName`: the volume-table record —
  its runs, `zero_bytes` and `zeroed_bytes` — and the live table, judged by
  the DN9 matrix: a record that disagrees with the request, or that sits
  on a disk not confirmed, and no record at `provisioned` false where
  `AllocSide` would refuse the side (no room, a disk not confirmed, the
  header gone blank under the side: a blank header reads as an unformatted
  disk with no records, and the meta row's probe drops a table loaded
  before the header went blank — the side's device is still there all the
  same, and its DN9 goroutine, if one is running, ends at its next re-read
  of the record) ⇒ `RES_STATUS_ERROR` with the refusal, as the converge
  reads it (DN9); no record ⇒ `RES_STATUS_MISSING` at `provisioned` false
  otherwise (no converge has allocated one yet) and
  `RES_STATUS_ERROR`, details "record missing", at `provisioned` true (a
  lost or foreign disk, or that same blank header, under which the side's
  devices keep serving its data: nothing removes a device the side still
  wants, and DN5 will not format while they map the disk, nor, after a
  reboot has taken them, while the local store holds the side); zeroing not done
  ⇒ `RES_STATUS_PROVISIONING`, details "zeroing k/n MiB", at false and
  `RES_STATUS_ERROR`, details "not zeroed", at true; at false, an
  outstanding batch failure ⇒ `RES_STATUS_ERROR` with the killed command's
  output, followed by the kill streak and the batch size the side backed off
  to once DN9's backoff holds; a live table that does not match the record's
  extent runs ⇒ `RES_STATUS_ERROR`; a matching table on a suspended device
  ⇒ `RES_STATUS_ERROR`, details "suspended", since it serves no IO. On a migration destination at
  `provisioned` false whose live table matches and whose record still has
  bytes to zero, the row next reads the area's refusal of the
  destination's run, computed from the loaded volume table with nothing
  allocated (`CloneMetaRefusal`): no free
  run ⇒ `RES_STATUS_PROVISIONING` with the converge's wait details (DN13),
  any other refusal it establishes ⇒ `RES_STATUS_ERROR` with the refusal; a
  failed write of the run, which only the converge meets, does not show
  here. The same record read, which hands out a record only from a disk
  this node has confirmed as the side's disk node's own (DN5), fills
  `SideInfo.zeroed_bytes`/`zero_bytes` in every background read of the
  side. A side whose stored request DN8's
  side conf gate refuses is not probed at all: the probe writes that gate's
  Error record and answers an empty `SideInfo`.
* `cn_id_to_dm_error` and `cn_id_to_dm_linear` per cn, named `DnErrorName`
  and `DnLinearName`: `dmsetup info` plus `dmsetup table` (`probeDmTarget`;
  the linear's target — side device, dm-error or dm-clone — must match the
  desired role; on a migration destination, the backing DN13's shared rule
  gives, judged by the dm-clone's presence only where a pass that stopped
  or waits for the cutover cannot read where the stacks are, DN13). A
  read-only dm-linear reads `RES_STATUS_ERROR`, details "read-only":
  nvmet refuses to enable a namespace over it, though the reads, writes
  and discards of one already enabled go on, and its converge reloads it
  and makes it writable (DN10, A read-only device is made writable). When
  the primary's dm-linear does not serve
  through the side device or the dm-clone, its row is judged by DN10's
  fence check, as the converge judges it: while the check fails it reads
  `RES_STATUS_PENDING`, details "path closed until the fence is proven: "
  and the dm-linears not fenced. A
  device suspended outside a cutover window serves no IO and reads
  `RES_STATUS_ERROR`, details "suspended", as a side device does. Inside
  the cutover window of
  `architecture.md`, Migration, the linear is read by phase 1's test
  (DN12): there and suspended, on whatever table it carries, with the
  details "suspended (migration cutover grace window)"; the probe never
  starts a window (DN16). While DN9's gate is closed neither device is
  probed and, below `SP_LEVEL_DISABLE` (at it neither row is emitted,
  DN11), both
  report `RES_STATUS_PROVISIONING`, details "side provisioning", whether
  or not they exist: a gate that closes again on a side that
  already exports removes nothing (DN9).
* `cn_id_to_nvmeof` per cn, named by the `SideToCnNqn`: configfs —
  subsystem present with its attributes, namespace enabled over the right
  "device_path" and in the desired "ana_grpid" (on a migration
  destination, the group DN13's shared rule gives; the primary's
  namespace is wanted optimized only while its dm-linear serves through
  the serving device, or heads there with a reload cut after its load,
  inaccessible otherwise, and in the group it has while a read of its
  dm-linear does not answer, DN10), linked to the port (`probeExport`). An export whose "ana_grpid" alone differs while the
  wanted group is not optimized reads `RES_STATUS_OK` with
  `RES_REASON_DIFFERS` and the difference in its details, and one wanted
  optimized and not in that group reads `RES_STATUS_ERROR` (SH31). A converge reads an export whose step failed again the
  same way, so the two channels agree, and keeps the step's own error for
  one that reads otherwise. `RES_STATUS_PROVISIONING`, details "side
  provisioning", while DN9's gate is closed (the row only below
  `SP_LEVEL_NO_SIDE`).
* `migr_src_info.dm_linear_info` and `.nvmeof_info`, named `DnMigrSrcName`
  and the `MigrSrcNqn`: the dm target probe and configfs. With
  `migr_src_conf.dst_provisioned` false neither object exists by design
  (DN12) and both report `RES_STATUS_PROVISIONING` with no reason, details
  "waiting for the cutover" while `migr_src_conf.cutover_pending` is set
  and "side provisioning" otherwise. While DN9's gate is closed on the
  source side neither is probed either: each reports
  `RES_STATUS_PROVISIONING`, with those details where `dst_provisioned` is
  false and "side provisioning" where it is true (the export row only
  below `SP_LEVEL_NO_SIDE`), whether or not the objects exist (DN9).
* `migr_dst_info.target_info`, named by the `MigrSrcNqn`: the SH20 **sysfs
  walk** (the subsystem matched by "subsysnqn", the controllers' "state"
  and the namespace device — never `nvme list-subsys`), behind step (2)'s
  read, and not taken at all while the cutover is pending; its status
  and its reason, on a converge and a background read alike, are DN13's
  shared rule's. `RES_STATUS_PROVISIONING` while DN9's gate is closed on
  the destination side, details "side provisioning".
* `migr_dst_info.dm_clone_info`, named `DnMigrFinalName`: step (2)'s and
  step (4)'s reads, then `dmsetup status` with the noflush flag, and once
  more without it when the copy reads whole (SH17), none past step (2) while the
  cutover is pending; its status and its reason are DN13's shared rule's,
  and the details carry the raw status line whenever it was read,
  whatever the row's status (`architecture.md`, Live-state reporting —
  hydration progress); `RES_STATUS_PROVISIONING` while DN9's gate is
  closed on the destination side, details "side provisioning". A dm-clone
  whose metadata is read-only or failed reads `RES_STATUS_ERROR`, details
  "dm-clone metadata mode " and the mode (DN13). The
  `DnMigrMetaDmName` wrapper has no `ResInfo` of its own: its health
  folds into this one, through step (2)'s read, which a background read
  takes from the loaded volume table with nothing allocated, behind the
  gates the converge's allocation applies, in their order and texts.

The level comes first for both `migr_dst_info` rows: at a level that does
not want the destination role (`SP_LEVEL_NO_MIGRATION` and above, DN11)
neither row is emitted, whether or not DN9's gate is open, and only
`side_dev_info` shows a destination that waits for its run; below it, a
destination behind the closed gate reports both `RES_STATUS_PROVISIONING`,
with the wait details of DN13 while the area has no free run for its run,
and "side provisioning" otherwise.

DN19. Error capture (`architecture.md`, Common agent rules): a failed
command marks that resource `RES_STATUS_ERROR` with the command output in
`details`, cut to the row text cap of `architecture.md`, Live-state
reporting (SH14), and the converge pass **continues** with the remaining resources
— the agent converges as much as it can — except for a layer a gate holds
back on purpose, which the pass reports instead: the per-CN stacks and the
migration roles above a side device short of ready (DN9, DN10), the
per-CN stacks of a migration source whose step 3 build failed (DN12), and
the per-CN stacks of a migration destination whose stopped pass could not
read where they are (DN13). A failed clear of the side device's read-only
flag marks no row: it is logged, and `side_dev_info` reads as its other
checks read (DN10, "A read-only device is made writable"). The rows of a
migration destination take
their status from DN13's shared rule, a failed step reading as not held
with the command's output in their details, and a migration source's
per-CN dm-linears inside the cutover window from phase 1's test (DN12).

**Leftovers are the one non-protocol outcome that travels in
`agent_reply`**, and the reason is structural: the `*Info` rows are keyed
by the ids of **wanted** objects, and a leftover is by definition something
nothing wanted names, so it has no row to ride in. A pass whose sweep (DN6)
could not remove everything, or whose enumeration did not answer, replies
`ReplyCodeLeftover` with `details` listing the leftovers as "kind:name"
entries with their count — at most `maxLeftoverNames` names, then a "[+k
more]" tail — and an "enumeration failed" entry naming what did not answer
and the error, for each such listing, at most `maxLeftoverNames` of them,
each error cut to the row text cap of `architecture.md`, Live-state
reporting, then a "[+k more failures]" tail (`LeftoverReply`). Four dn checks that
are not listings are folded into the same outcome, in that same form, so
that they drive the same re-send: DN6's record step on a disk whose
identity is not confirmed; a record of a side, or of the clone-metadata
area, that a converge's pass could not free — a read frees nothing — named
as that record with the error (`log.md`, Leftovers); and, in the read-only
verdict only, so a converge's observation leaves them out until the
object's next read (DN16), a side with bytes still to zero and no zeroing
goroutine, other than a migration destination whose side device row reads
the clone-metadata area's refusal of its run (DN13, DN16), and what the
read found absent that a re-sent `Syncup*` would build, or the port in a
state one would rewrite (SH31, DN16). The full list goes to the agent log
as the "sweep leftover" record (`log.md`, Leftovers), once per converge and
once per background read, so a lingering leftover is visible in each of
them rather than once.

It is **not** a rejection (SH9). The request was applied, the desired state
is stored, and the `*Info` rows are the full account of every wanted
object by the converge or the read that made the observation (SH28,
SH29), so the worker evaluates them exactly as it does for code zero and
simply re-issues the `Syncup*` on every round whose reply carries the
code from an observation that is not too old, until the code changes
(`dnv-worker.md` RW4, RW5, HL1, HL7). Everything
else reported through `agent_reply` is still a protocol-level refusal.

## Known limits

* A side that holds a revision floor (DN2) counts as one the node may
  still host, and as one whose request the agent does not hold. So one
  that the pool deleted while its disk node's file could not be read keeps
  its devices, its exports and its record, named by no round, until the
  agent's next start: its extents stay in use on the disk while the
  control plane counts them free, so a side placed on the node can fail
  for want of room, and the node's record counts compare differ, which
  refuses a node delete without force. Its pool on the node is not fully
  known meanwhile (`spFullyKnown`), so a migration object or a
  clone-metadata record of that pool that no held side claims, one a live
  side's finished migration leaves included, is neither removed nor named
  either. A restart of the agent ends it: by then the newer `SyncupDn` has
  written the disk node's file again, the start finds the side's pointer
  gone and drops its files (SH7), and the next `SyncupDn`'s sweep removes
  and frees what is left (DN6). A side whose own file does not load either
  holds no floor, so an older `SyncupDn` of the pool's old owner whose
  list lacks it can still free it, with its leg.
* The migration destination's connect to the migration source export
  (DN13) takes no connect place and dials nothing first, as the cn agent's
  connects do (`cnagent.md` CN10). A source disk node whose machine is down
  holds the kernel's one fabrics connect at a time on the machine for about
  three seconds an attempt, its SYNs going unanswered, and every other
  connect of the machine waits behind it, the cn agent's on the same
  machine among them; a source whose port answers while its target is
  stuck holds it until the kernel's own timeouts end the connect.
* A disk formatted at 512-byte blocks that reads another block size later,
  as a loop device set up again with `-b 4096` over the same file does,
  keeps its table, its sides' devices and their data (DN5), but until the
  device reads 512 again its legs serve no controller node reliably, as
  DN3's reason has it. A primary's per-CN namespace is enabled at the side's
  larger blocks, and in an md-raid1 pool md on the controller node refuses
  to add a member of larger blocks to its running array ("incompatible
  logical_block_size"). A standby's per-CN namespace was enabled over its
  dm-error at 512, and nvmet keeps a namespace's block size from its enable
  on, so after a failover the reload onto the side leaves it at 512 over the
  larger blocks, and there md fails the leg on the first IO the disk refuses
  as not aligned to its blocks. Leg repair then moves an md-raid1 pool's
  legs (`dnv-worker.md` AR8); a `RedundNone` pool's leg, which no leg repair
  moves (`dnv-worker.md`, Known limits), serves unreliably until the
  operator sets the device up at 512 again. The disk row's error names the
  fix, and the node takes no new side meanwhile (DN5). A device whose
  logical blocks read larger than the agent's direct reads of its header
  and table (`common.DnHeaderSize`, `dnSlotBlock`; DN18) refuses them too, so its check round and every load of
  its table fail, and its sides' converges fail with them until the device
  reads 512 again; the table and the data stay in place.
* A migration's bitmap apply takes time that grows with its ranges: each
  push of a piece not held byte for byte applies the whole skip set under
  the side's DN1 locks (DN15), each
  create, resume or reload of the dm-clone does under the converge's locks,
  and the startup reconcile does for every side under the node write lock.
  The discards run in the agent's own process, one open and one ioctl per
  range with no child process each (`osclient.md`, DiscardRanges), but a
  fragmented source's many ranges hold the locks for as long as the kernel
  takes over them, and once the primary's per-CN dm-linear maps the
  dm-clone (DN13 step 5) that dm-linear stays paused for as long, so the
  leg's IO through this side waits for the apply (`architecture.md`, Bitmap
  push protocol, The apply pauses the writers). Every apply discards the
  whole set again, so the pause comes with every push of a new or changed
  piece. A copy still in
  flight when the pause begins holds it for up to the second wait's bound,
  and one that outlasts that bound ends the apply with no discard: a pause
  for nothing, and those regions are copied, until the next apply. A
  cancelled push sends no further range and still waits for the one in the
  kernel. The side's own background read takes its object lock too (SH11),
  so it waits out a push's or a converge's apply, and the side's
  observation ages with no `SyncupDn` at all; a `SyncupDn` that arrives
  meanwhile waits for the node write lock behind the apply, and no read of
  the node starts until it has run (SH10, SH30), so every observation of
  the DN and of its other sides ages as well. Past `ObsMaxAgeIntervals` of
  their intervals the worker counts their rounds as missed and sets their
  health epochs (`dnv-worker.md` HL7), so a long apply by itself sets the
  destination side's.
* A reload whose load fails leaves its device suspended (OS wrappers), so
  [D12]'s bound on a suspension holds only as far as the reloads succeed.
  When a primary flip's reload of the old primary's linear fails its load,
  the linear stays suspended on the side device, holding the old primary's
  IO. No dm-error table waits on it, so nothing marks it as a fence cut
  after its load (DN12 rule 2). A request that
  makes that CN the primary again before a later converge has fenced it
  resumes it there (DN12 rule 2, or the build phase's resume of a live
  table it wants), and the held writes land on the side: DN10's fence
  check passes then, the other primary's linear being on its dm-error.
  That other primary wrote nothing to this side while the linear was
  held, since its path there waited for the fence, and the legs end equal
  ([D16]): the other primary starts the group's array without this leg
  only where the old primary's md had recorded this leg as failed on the
  other legs before their fence, and md's next start then takes this leg as
  behind and copies over the held writes; otherwise it starts no array of
  the group, and the held writes land on a group nothing else wrote. What
  stays is a write its host saw fail that lands after all.
* The fence window's start, and the mark a level with no export layer
  leaves when it ends a window early (DN12 rule 3), live only in memory.
  After the window, with the linears resumed on the dm-errors phase 2 left
  them on, a restarted agent's first converge that builds the side's per-CN
  stacks at an exporting level, with the role still standing, opens a
  second window over those dm-errors — unless a pass at a level with no
  export layer has marked the window over again before it. Nothing that
  window absorbs can reach the side's data — the table that holds it is
  already the dm-error — but the linears sit suspended for another
  `SuspendSeconds`.
* A restart inside the window whose probes of the linears all go
  unanswered does not find them suspended either, and one that ends up
  holding no state for the side keeps nothing of what it found: after a
  lost `--local-store`, with the side's `side-*` file missing or not
  loading, or with its `dn-*` file not loading (DN2 skips the side) or
  missing (DN2 drops the side as one whose pointer left the list). A found
  suspension is marked on the side's in-memory state, which such a restart
  does not keep; nothing else touches the side's linears before its
  `SyncupSide` arrives — the node-level sweep keeps those of a side its
  DN's list names (DN6), and a DN not loaded is not swept at all — and that
  side's first converge finds no window this process knows of. Either way
  the process treats no window as elapsed: the linears stay suspended on
  their pre-fence tables with no window running and no timer armed, and no
  verdict names them: they are wanted, their side's pointer is listed, or
  their DN is not loaded. At an exporting level, with the role still
  standing, a converge that stops at the DN9 gate leaves them so — DN12
  rule 4 acts only on a window the process knows of — and, unless a pass at
  a level with no export layer has marked the window over and put them on
  their dm-errors before it (DN12 rule 3), the first one that builds the
  side's per-CN stacks opens a second window over them, which phase 2 ends
  `SuspendSeconds` later, however long that converge was in coming. While
  they sit so, a probe that gets past the side device expects the dm-error
  and reports the primary's linear `RES_STATUS_ERROR`; a side the restart
  does not hold has no probe, and answers its Check rounds
  `ReplyCodeUnknownObject` until that `SyncupSide` arrives.
* A restart inside the window whose stored conf a conf gate refuses
  settles no fence. When DN8's side conf gate refuses a migration
  source's stored request, the restart finds the side's per-CN linears
  suspended and marks the window elapsed (DN12 rule 1), but its converge
  of the side stops at that gate (DN8): no pass runs phase 2 and no timer
  is armed. The linears stay suspended on their pre-fence tables, and the
  side's Check rounds answer code zero at the stored revision, so the
  worker re-sends nothing while that is the SP's revision
  (`dnv-worker.md` RW4). They stay so until a `SyncupSide` the gate
  accepts arrives; the restart's mark is still on the side's state, so
  that converge ends the window (DN12). A `SyncupDn` that drops the side
  ends it too: its node-level sweep puts the linears on their dm-errors
  before it removes them (DN12 rule 3). When DN2 refuses the stored
  extent size of the side's DN instead, the restart marks the window
  elapsed the same way but converges none of that DN's sides (DN2), and a
  `SyncupSide` that keeps the role at an exporting level does not end the
  window. DN8 then checks only its first two bounds and accepts a request
  that passes them. Its converge cannot size the side without an extent
  size, so phase 2 reloads nothing. The reconcile stores no observation of
  a side it does not converge, so the side's first round after the restart
  answers revision zero with no observation time (SH28). The worker takes
  that round for a missed round (the bullet below on a side the startup
  reconcile holds but does not converge), or, when it does not find it too
  old, takes no verdict from it and re-sends the side's request, since
  revision zero is not the SP's (`dnv-worker.md` HL7); while the stored
  revision is the SP's, that `SyncupSide` carries the stored request
  again, which DN8 accepts and whose converge leaves the window as it is.
  From the side's first stored observation on, the side's and the DN's
  Check rounds answer code zero at their stored revisions, so the worker
  re-sends nothing more while those are the SP's and the DN's revisions.
  The linears
  stay so until a `SyncupDn` that DN4 accepts: if it drops the side, its
  node-level sweep ends the window as above; if not, the side's first
  converge after it that gets past DN8's side conf gate ends it. Before
  that, a `SyncupSide` that ends the role (DN12 rule 2) or takes the
  side's exports away (DN12 rule 3) still ends it, since neither needs the
  extent size. Only a corrupt store file produces such a request; an
  upgrade does not (`architecture.md`, Upgrade in lockstep).
* On a kernel that keeps a subsystem directory's time at its `mkdir`, an
  agent's build can lose its export to the sweep of another agent of the
  kernel that holds a side of the same sp (DN6). A build still short of
  its "device_path" write more than `DnExportOrphanGrace` after the
  export's `mkdir` — a rebuild of an export whose first build stopped
  early, or a first build retried that long — has its export read old with
  no namespace one, or with one that has no device written yet, and with
  no port link yet, since the port link is the build's last step; the
  other agent then removes it as an orphan. The build fails a step, its
  side's row reads the failure, and the converge the worker's re-send
  brings builds the export again. Counting a namespace with no device
  written as none widens that window by the steps from the namespace
  `mkdir` to the "device_path" write.
* A live export that reads older than `DnExportOrphanGrace` while it has no
  namespace costs a listing of its namespaces and of the port links (DN6,
  SH18): every agent on the kernel that holds a side of its sp, save one
  whose held side still claims the export (DN6), lists its namespaces, and
  the ports — a listing per port, once a sweep — in each sweep that meets
  it; each listing waits for its directory's lock behind any `mkdir`,
  `rmdir`, link or unlink in that directory, which on a kernel shared by many dn agents can
  make a background read run long: the object's rounds answer its
  observation from before the read meanwhile, and an observation that ages
  past the worker's bound makes a missed round (`dnv-worker.md` HL7). Three
  shapes leave a live export without its namespace. A removal unlinks the port, then removes the
  namespace, then the directory, so its export is namespace-less for a
  moment. A build that is still short of its namespace's "device_path"
  write more than the grace after the export's `mkdir` — a rebuild of an
  export whose first build stopped before it, or a first build retried that
  long — reads as namespace-less until that write: a namespace with no
  device written counts as none. An export that two agents of
  one kernel link, one for each side of a leg, is left namespace-less on one
  agent's port by the other's removal (DN6), and stays so until a converge
  of that agent builds its namespace again or removes the export, which can
  be long after: every sweep that meets it in that time lists the ports. On a
  kernel that keeps a subsystem directory's time at its `mkdir`, each of the
  three reads old unless the export was made less than the grace before. A
  kernel that stamps the directory on an attribute lookup pays for none of
  them while an attribute of the export was looked up less than the grace
  before: a build's own attribute reads and writes keep its export young,
  and so does a side that wants the export, whose background reads and
  converges look up its attributes. There a removal reads old when no read
  and no converge of its side looked up the export's attributes within the
  grace before it — under a `side_interval` longer than the grace with no
  converge in between, or when the side's reads and converges stopped that
  long before the removal; and the export two agents link reads old once no
  side of the agent whose port it is left on has looked up its attributes
  within the grace, as when no side of that agent wants it any more.
* A dropped side whose sp keeps no anchoring side on this node keeps its
  side device, its record and so its extents, neither removed nor named, for
  as long as one of three holds (DN6, An sp waits for its exports): an
  export of the sp that no held side claims stands on the kernel without
  namespace one, or with one that has no device written, and younger than
  `DnExportOrphanGrace`; a read of an export
  of the sp that no held side claims fails, whatever the export holds; or
  the listing of the nvmet subsystems does not answer. The failed read and
  the failed listing are named in the verdict; the young export is not. A
  sibling's build in flight is in the first state for a moment, and one that
  keeps failing after its subsystem `mkdir` and before its namespace stays
  in it while it retries, on a kernel that stamps the directory on an
  attribute lookup. So is an export that two agents of one kernel link, one
  for each side of a leg, once a removal by one of them left it without its
  namespace: on a kernel that stamps the directory on an attribute lookup it
  reads young while a side of the other agent that wants it looks up its
  attributes, that is until a converge of that agent builds its namespace
  again or removes it. On a kernel that keeps the directory's time at its
  `mkdir`, an export made longer than the grace before reads old, and the
  next sweep finds it the other agent's by its port link; from that sweep
  on, the dropped side's device and record are judged as any others: a
  read's verdict names them, and the `SyncupDn` that verdict brings removes
  them. While the record waits, the disk counts say the side records do not
  match the pointers, so the worker's count compare waits (`dnv-worker.md`
  RW13), and a side placed on this node meanwhile that needs those extents
  reads `RES_STATUS_ERROR` for want of room (DN9) until the record goes,
  though the control plane counts them free since the drop.
* The dn sweep's disconnect of a destination's source connection (DN6 L3)
  runs under the DN1 locks, as the cn build's dead-path disconnect does;
  only the cn sweep's runs off them (`cnagent.md` CN10 and CN21). A target
  that vanishes mid-delete therefore holds the side's converge, and the
  `SyncupSide` carrying it, for the kernel's admin timeout (SH15).
* A fault DN13's shared rule reads holds the destination side's health
  epoch for as long as it lasts, a background read reading it as a converge
  does: a source connection with no controller, or with controllers and
  no namespace device, a dm-clone whose hydration is off or short of the
  knobs its conf sets, a status line that does not parse, as the kernel's
  fail mode prints, and a fault of step (2) or step (4) under a live
  dm-clone each read `RES_STATUS_ERROR` in one of the destination's rows,
  so the side's `err_epoch` stays set (`dnv-worker.md` HL2), and a fan-out
  that loads it does not wait for the side (`dnv-worker.md` RW14). The rule rests on a dm-clone keeping
  hydration enabled once it has hydrated in full; one that turned it off
  would read every finished destination `RES_STATUS_ERROR`.
* The drop of a side whose pointer left the list (DN6) cancels its DN9
  zeroing goroutine and joins it under the node write lock
  (`dropSideState`), and the join lasts as long as the in-flight
  `blkdiscard --zeroout` child does: bounded by the SH15 kill of that
  child, unless it sits in an uninterruptible kernel wait on a stalled
  disk, which no signal ends. For that long every call, task and
  background read of the agent that takes a DN1 lock waits behind the
  write lock (SH30): the rounds answer at once, from
  observations that age, past the worker's bound when the join lasts long
  enough (`dnv-worker.md` HL7).
* A side the startup reconcile holds but does not converge — one whose
  DN's stored extent size is unusable (DN2) — has no observation until its
  first read (SH28), so its first round after the restart is answered with
  no observation time. When a round of the side found the agent starting
  (SH33), the first round after the start is the first after a pause in
  the worker's rounds of the side, and that reply's age counts from it
  alone (`dnv-worker.md` HL8). When none did, as when the whole start fell
  between two rounds, the restart is no pause in the worker's rounds of
  the side (`dnv-worker.md` HL7), so unless those rounds paused meanwhile
  for a reason of the worker's own, the worker counts that reply's age
  from a round before the restart, and takes the round for a missed round
  once that earlier round lies more than its bound back.
* The dn sweep gates its removals on its `dmsetup ls`: an nvmet listing or
  a host walk that did not answer is named in the verdict, so the reply is
  not clean and the worker re-drives the pass, and the layer that removes
  exports or the one that disconnects source connections finds nothing to
  remove. The layers below run on, save that a pass whose nvmet listing did
  not answer keeps the side devices of the dropped sides, and the side
  records, of every sp that has such a device and no anchoring side (DN6,
  An sp waits for its exports). A read of a source connection's host NQN
  that did not answer is named the same way and leaves that one connection
  out of the pass, which still removes its dm-clone and its wrapper, and
  frees its clone-metadata record where the record rule allows (DN6). The
  connection goes with a later pass: the one the worker re-drives, or,
  where the agent restarts first, the `SyncupSide` that the wait of a side
  of its pool brings (DN2), or, with no side of its pool left on the node,
  the `SyncupDn` that the start's naming of it brings (DN6).
* A migration destination that waits for a free run in the clone-metadata
  area waits until another destination role of the node ends and its run
  is freed, and then for the worker's re-send that a read's name brings
  (DN13, DN16); while no worker drives the pool, it waits for the next
  worker's rounds (below). A
  run whose write fails — the area has the room but the volume table cannot
  be saved — reads `RES_STATUS_ERROR` on the `side_dev_info` of a
  converge's observation and not on a background read's, which reads the
  area's answer without writing (DN18) and reports the side's zeroing
  progress instead: the two channels trade that row while the write keeps
  failing, and a read's verdict names the side as one nothing zeroes, so
  the worker re-sends its `SyncupSide` on the rounds that answer a read's
  observation (DN16).
* A row the side's verdict names on both channels and that the converge
  keeps failing to cure keeps the side in back-to-back converges: the
  worker re-sends the `SyncupSide` on every round (`dnv-worker.md` RW4),
  each re-send cancels the read its round started (SH30), so a read of the
  side ends only where it beats the re-send, and the rounds answer from the
  converges' observations (DN17). A configfs write or a dm reload the kernel
  keeps refusing is one; a migration destination whose source has no
  controller after the cutover is another: its rows stay named while the
  walk finds none, since only a converge's connect cures them (DN16), and
  each re-send holds the side's DN1 locks for about the shorter connect
  budget (DN13). The worker sends one `SyncupSide` of the side at a time
  (`dnv-worker.md` RW1); what the rounds' answers do to its runs of rounds
  is the worker's (`dnv-worker.md` RW23; `dnv-worker.md`, Known limits).
* While no worker drives the pool, as in a handoff between owners, nothing
  re-drives a stopped step of a side: no converge runs because a step
  stopped but the one a re-sent `SyncupSide` brings (SH31), so a migration
  destination whose connect failed, or one waiting for room, waits for the
  next worker's first round of the side and the re-send its name brings
  (DN13).
* While a node's store disk refuses writes, full or read-only, every
  request the gates admit is refused for its failed save (SH5), so every
  change of that node's desired state stalls until a save holds again: a
  failover's fence or primary flip, a migration's cutover or finish and a
  cntlr's promotion stall with it, and so does a removal, such as a pool
  delete's. So does every re-converge a syncup at the held revision would
  bring, such as a leftover's sweep (DN17) or the start of a side's zeroing
  that nothing runs (DN16); only the converges no syncup brings still run —
  the background converge attempts (SH11) and a restart's reconcile (DN2).
  A restart's reconcile removes nothing (DN2, The start removes nothing),
  and neither does a background converge of a side no `SyncupSide` of the
  process has synced; the fence timer's converge of a side synced before
  the fault still sweeps that side (DN6), the one removal that goes on
  through the fault.
  The one background converge is the DN12 fence timer's (the cn runs none,
  `cnagent.md` CN10), so on the dn two waits last the whole fault short of
  an agent restart, whose reconcile converges each side from its held
  request with no new save (DN2): the migration gap a cutover request
  leaves when it was saved and a step of its pass stopped — the check of
  its side device, its slot or wrapper, the walk of the source connection
  or its connect, its dm-clone or the dm-clone's status read, or a step (5)
  that leaves the primary's dm-linear or its export unconverged, DN10's
  fence check that fails included (DN9, DN13, DN10) — and a destination
  waiting for room in the clone-metadata area. Short of that restart, only
  a re-sent `SyncupSide` closes the one or takes the run of the other
  (DN13), and each re-send is refused for its failed save. Apart from two
  narrow cases on a CN, during an ownership change of a pool (`cnagent.md`,
  Known limits) and at the failover below, nothing is lost on either role:
  the node serves on as the requests it accepted left it, and md's
  arbitration keeps a group from two writers (`architecture.md`, Failover).
  On a CN, what a `SyncupCntlr` refused for its failed save does to the
  forced-start marks and thin-id sweeps of the request the agent holds for
  that cntlr is `cnagent.md` CN8; what that costs is `cnagent.md`, Known
  limits. The worker sends each refused change again every round, with no
  backoff (SH5), each a failed save and no converge; each such syncup waits
  for the reads in flight rather than cancel them (SH30). A rejection
  neither sets nor clears a health epoch (`dnv-worker.md` HL1); the node's
  store row does (DN18), from the first save the disk refuses, with the
  effects `dnv-worker.md` HL1 gives it. On a CN, the rounds of an enabled
  primary whose agent so refuses a `SyncupCntlr` newer than the request it
  holds read unhealthy while they answer from the held one, so the worker
  fails it over, and fails no primary over onto a cntlr while such a
  refusal of its own marks it, and where every healthy, enabled standby is
  so marked too it moves no role at all (`dnv-worker.md` HL9, AR5, AR7); a
  refused re-send of the held revision marks a cntlr only until its next
  round answers, accepted, at that revision, and makes none of its rounds
  unhealthy (`cnagent.md`, Known limits). The old primary's demotion is
  refused as well, so it serves on until the fence (`architecture.md`,
  Known limits, A failover while the old primary serves can lose an
  acknowledged write). The fault also shows in the logs: the agent's record
  of each failed save, and the worker's record of each rejection, on each
  round that re-sends the refused request (SH5; `dnv-worker.md`, Log
  records).
* A node whose store disk fills, or turns read-only, while nothing is
  saved reads healthy until its store test is refused: the store row reads
  the saves and the tests, and each role's store test marks the node within
  `DnStoreTestInterval` and the time its next read takes to reach the
  worker, after a restart too (DN18, The store test; `cnagent.md` CN28). A
  request whose save is refused in that time waits on the node until the
  disk takes writes again. A store with room for small saves only can read
  OK while a larger request is refused: a smaller save that holds clears
  the refusal, and the row reads ERROR again only once the larger
  request's next re-send is refused. A restart forgets the refusal, so the
  row reads OK until a save of the new process, or its store test, is
  refused.
