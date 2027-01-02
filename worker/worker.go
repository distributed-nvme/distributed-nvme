// Package worker is dnv-worker's control-plane engine (dnv-worker.md): the
// vote layer that registers this process and computes shard ownership
// (VW1-VW11), the shard workers that watch one revision prefix each (SW1-SW6),
// the per-object revision workers that drive the agents through Syncup*/Check*
// (RW1-RW24), the health bookkeeping (HL1-HL10), the bitmap pushes (BM1-BM6)
// and the automatic reactions (AR1-AR18, SPD1-SPD16, CLD1-CLD15).
//
// It talks to etcd only through etcdutil and to the agents only as a gRPC
// client (layout.md, Dependency rules); it never serves gRPC and never talks to
// hosts.
package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
)

// The normative msg strings of dnv-worker.md, Log records. The integration
// suite (dnv-worker.md, Integration test plan) greps them, so they are
// constants and never formatted.
const (
	msgWorkerStarting   = "worker starting"
	msgWorkerStopping   = "worker stopping"
	msgWorkerRegistered = "worker registered"
	msgWorkerFenced     = "worker fenced"

	msgMembershipObserved  = "membership observed"
	msgMembershipCommitted = "membership committed"
	msgRoleUnderTwoWorkers = "role under two workers"

	msgShardOwned    = "shard owned"
	msgShardReleased = "shard released"

	msgRevisionWorkerStarted = "revision worker started"
	msgRevisionWorkerStopped = "revision worker stopped"

	msgClusterConfMissing = "cluster conf missing"
	msgInvalidStoredConf  = "invalid stored conf"

	msgSyncupResult   = "syncup result"
	msgSyncupRejected = "syncup rejected"
	msgSyncupLeftover = "syncup leftover"

	msgHealthChanged = "health changed"
	msgCntlrSettled  = "cntlr settled"

	msgLateObservation = "late observation"

	// msgAgentStarting and msgAgentStarted are HL8's records of a node's
	// agent start: the first round of a start series it answered starting,
	// and the first that answered from an observation after it, with the
	// start's length; msgAgentRestarted is a round's reply that carries
	// another agent start than the loop's rounds last carried.
	msgAgentStarting  = "agent starting"
	msgAgentStarted   = "agent started"
	msgAgentRestarted = "agent restarted"
)

// Config is everything cmd/dnv-worker passes to Run (CM1, CM4).
type Config struct {
	// Roles is the non-empty, duplicate-free subset of common.WorkerRoleDn,
	// WorkerRoleCn and WorkerRoleSp this process carries. Each role is
	// registered, voted and driven independently (VW10).
	Roles []string
	// VoteInterval is the registry heartbeat period (VW2). The dead
	// threshold is 2 x this and is never a constant of its own (dnv-worker.md,
	// Constants this document owns).
	VoteInterval time.Duration
	// GraceTime is how long an observed join must hold before it is
	// committed, and LeaveGraceTime how long an observed leave must (VW5).
	GraceTime      time.Duration
	LeaveGraceTime time.Duration
	// Endpoints are the etcd endpoints the client was built with. The worker
	// never dials them itself; they exist for the "worker starting" record
	// (CM6).
	Endpoints []string
}

// deadThreshold is 2 x the vote interval: a registration whose put has not
// been observed for this long is dead (VW3).
func (c Config) deadThreshold() time.Duration {
	return 2 * c.VoteInterval
}

// fenceThreshold is the dead threshold plus one vote interval: a worker fences
// itself once its own heartbeat has not fully reached etcd for this long, or
// once the watch of one of its roles has echoed none of its puts for this long
// (VW8 (a) and (b)). The extra interval lets it ride out one tick whose puts
// fail, as long as its puts return, and are echoed, within the interval: its
// observers, its own included, see that at most as a flap, which a grace
// window longer than the flap absorbs (VW5).
func (c Config) fenceThreshold() time.Duration {
	return c.deadThreshold() + c.VoteInterval
}

// ---------------------------------------------------------------------------
// Clock (testability)
// ---------------------------------------------------------------------------

// timerHandle is one pending single-shot timer. C fires once; stop cancels it
// and reports whether it had not fired yet.
type timerHandle struct {
	C    <-chan time.Time
	stop func() bool
}

// tickerHandle is one repeating timer.
type tickerHandle struct {
	C    <-chan time.Time
	stop func()
}

// clock is the package's single source of time. Every timer and every "now"
// of worker/ goes through it so that the unit tests can drive the vote
// grace windows, the liveness deadlines and the round timers deterministically
// instead of sleeping.
//
// Liveness is judged on monotonic readings (VW4): now() returns a time.Time
// carrying a monotonic component and callers compare with Sub, never with
// wall-clock arithmetic on a stored epoch. nowUnix() is the wall clock and is
// used only where a unix-seconds VALUE is stored (WorkerReg.epoch, err_epoch).
type clock interface {
	now() time.Time
	nowUnix() uint64
	newTimer(d time.Duration) *timerHandle
	newTicker(d time.Duration) *tickerHandle
	after(d time.Duration) <-chan time.Time
}

// realClock is the production clock.
type realClock struct{}

func (realClock) now() time.Time {
	return time.Now()
}

func (realClock) nowUnix() uint64 {
	return uint64(time.Now().Unix())
}

func (realClock) newTimer(d time.Duration) *timerHandle {
	t := time.NewTimer(d)
	return &timerHandle{C: t.C, stop: t.Stop}
}

func (realClock) newTicker(d time.Duration) *tickerHandle {
	t := time.NewTicker(d)
	return &tickerHandle{C: t.C, stop: t.Stop}
}

func (realClock) after(d time.Duration) <-chan time.Time {
	return time.After(d)
}

// ---------------------------------------------------------------------------
// Shared dependencies
// ---------------------------------------------------------------------------

// etcdStore is the etcd surface worker/ uses (EU2, EU3, EU4). *etcdutil.Client
// implements it as-is; the unit tests substitute in-memory fakes for the vote
// registry, the rev prefixes and the ClusterConf prefix. Everything else in
// the package that touches etcd does so through model, which takes the
// concrete client (deps.cli).
//
// SnapshotRev serves the dn role's read of a DnConf together with its DnRev
// (readDnRecord, RW13). Every read of it after the first is linearizable at
// the pinned revision, while Snapshot's are served by whichever member the
// client picks, so one that has not applied that revision yet makes Snapshot
// run its callback again, and fail once the lag outlasts its budget
// (snapshotView (etcdutil/etcdutil.go)).
type etcdStore interface {
	Get(ctx context.Context, key string, msg proto.Message) (bool, error)
	Put(ctx context.Context, key string, msg proto.Message) error
	Delete(ctx context.Context, key string) error
	Range(ctx context.Context, prefix string) ([]etcdutil.KV, int64, error)
	Decode(ctx context.Context, kv etcdutil.KV, msg proto.Message) error
	WatchTyped(
		ctx context.Context,
		prefix string,
		fromRev int64,
		newMsg func() proto.Message,
	) (<-chan etcdutil.Event, <-chan error)
	SnapshotRev(
		ctx context.Context,
		f func(s etcdutil.STM) error,
	) (int64, error)
}

// deps is what every layer of the worker shares: one etcd client, one
// ClusterConf cache (RW21), one connection cache (RW7), one health writer
// (HL1/HL2), one clock and the five fixed timeouts.
type deps struct {
	cfg    Config
	store  etcdStore
	cli    *etcdutil.Client
	conf   *confCache
	conns  *connCache
	health healthWriter
	clk    clock
	tmo    timeouts
	// kinds resolves a role's shard plumbing (SW1). It is a field so the
	// vote tests can substitute recording fakes for the real shard and
	// revision workers.
	kinds func(role string) (revKind, bool)
	// passOffset is the wait for a coordinator's first reaction pass, given
	// the pass interval (AR1): randomPassOffset in Run. nil starts the pass
	// ticker at once, which the unit tests rely on to count passes.
	passOffset func(period time.Duration) time.Duration
	// reach is the worker's record of agent reach, over all its loops
	// (agentReach; AR3, VW8). nil records nothing and holds nothing.
	reach *agentReach
}

// randomPassOffset is a random wait in (0, period], the offset of a
// coordinator's first reaction pass (AR1): the coordinators a worker starts
// together, as when it takes a shard over, then do not load their pools in
// step.
func randomPassOffset(period time.Duration) time.Duration {
	if period <= 0 {
		return period
	}
	return time.Duration(mrand.Int64N(int64(period))) + 1
}

// timeouts are the worker's five fixed timeouts: the per-call deadlines of a
// Syncup* and of a bitmap push (RW5, BM3), the two bounds of the demotion
// hold (RW22) — a takeover's, and a planned handover's, which waits for the
// old primary's release — and the bound of each etcd operation the worker
// bounds itself, the deletes of its orderly stop (CM5, shutdownCtx). The
// first two and the last are deadlines on the real clock, which no clock of
// deps shortens; the demotion hold runs on deps.clk, but its lengths are
// fixed with the others. Run uses prodTimeouts; the worker's whole-worker Go
// tests shorten them (dnv-worker.md, Integration test plan). The etcdutil
// client bounds each of its own operations by common.DefaultEtcdOpTimeout
// (EU5) whatever etcdOp says; a shorter deadline of the caller wins there.
type timeouts struct {
	syncup       time.Duration
	push         time.Duration
	demotionHold time.Duration
	// handoverRelease bounds a demotion hold in which a demoted cntlr's
	// plan carries a release in HOLD (holdDemotion).
	handoverRelease time.Duration
	etcdOp          time.Duration
}

// prodTimeouts are the production values of the five fixed timeouts.
func prodTimeouts() timeouts {
	return timeouts{
		syncup:          common.DefaultWorkerSyncupTimeout * time.Second,
		push:            common.DefaultWorkerPushTimeout * time.Second,
		demotionHold:    common.DemotionHoldTimeout * time.Second,
		handoverRelease: common.HandoverReleaseTimeout * time.Second,
		etcdOp:          common.DefaultEtcdOpTimeout * time.Second,
	}
}

// ---------------------------------------------------------------------------
// Seed (VW1)
// ---------------------------------------------------------------------------

// newSeed mints an incarnation's seed (VW1): 16 bytes from crypto/rand with
// the RFC 4122 version (4) and variant (0b10) bits set, rendered canonically
// as lower-case 8-4-4-4-12 hex. Shaped by hand exactly like
// common.NvmeHostId, so the package needs no uuid dependency.
func newSeed() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("worker seed: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexed := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hexed[0:8], hexed[8:12], hexed[12:16], hexed[16:20], hexed[20:32]), nil
}

// seedPrefix is the first 8 characters of a seed, the identity half of every
// trace id this worker mints (RW10). The worker suite (dnv-worker.md,
// Integration test plan) matches trace_id | split("-")[0] against it.
func seedPrefix(seed string) string {
	if len(seed) < 8 {
		return seed
	}
	return seed[:8]
}

// newTraceCtx returns ctx under a fresh worker trace id (RW10):
// "{seed[:8]}-{common.NewTraceId()}", so an agent's log attributes every
// request to the worker incarnation that sent it.
func newTraceCtx(ctx context.Context, seed string) context.Context {
	return common.WithTraceId(ctx, seedPrefix(seed)+"-"+common.NewTraceId())
}

// ---------------------------------------------------------------------------
// Run (CM4, CM5)
// ---------------------------------------------------------------------------

// Run mints the incarnation seed, starts the process-wide ClusterConf cache
// (RW21) and the vote worker (VW1-VW11), and blocks until ctx ends (CM4).
//
// On shutdown it performs CM5 in order: stop the heartbeat loop; tell every
// shard worker to stop, gracefully and in parallel (SW5 -> RW11), without
// waiting; delete this worker's own registrations best-effort so peers start
// their grace windows now rather than after the dead threshold; join the shard
// workers, which may take up to common.DefaultWorkerSyncupTimeout plus
// common.DefaultWorkerPushTimeout (a cntlr child stops its loop, then its
// bitmap pusher); close the cache watch; close the etcd client. It returns
// nil: nothing about a shutdown is an error.
//
// Everything after the seed is run's, with the production clock, the agent
// dial of grpc.md, Wiring, and the production timeouts.
func Run(ctx context.Context, cli *etcdutil.Client, cfg Config) error {
	seed, err := newSeed()
	if err != nil {
		return err
	}
	return run(ctx, cli, cfg, seed, runEnv{
		clk:        realClock{},
		dial:       dialAgent,
		tmo:        prodTimeouts(),
		passOffset: randomPassOffset,
	})
}

// runEnv is what run takes in place of the production wiring: the clock, the
// dial of one agent connection (the connection cache's, RW7) and the five
// fixed timeouts. Run passes the production ones; the worker's whole-worker
// Go tests pass their own (dnv-worker.md, Integration test plan).
type runEnv struct {
	clk        clock
	dial       func(addrPort string) (*grpc.ClientConn, error)
	tmo        timeouts
	passOffset func(period time.Duration) time.Duration
}

// run is Run from the minted seed on: the worker under seed, with env's
// clock, dial and timeouts. The caller mints the seed, so a test knows the
// worker's records (RW10) before the first one.
func run(
	ctx context.Context,
	cli *etcdutil.Client,
	cfg Config,
	seed string,
	env runEnv,
) error {
	d := &deps{
		cfg:    cfg,
		store:  cli,
		cli:    cli,
		conns:  newConnCache(),
		health: &modelHealthWriter{cli: cli},
		clk:    env.clk,
		tmo:    env.tmo,
		kinds:  kindFor,
		reach:  &agentReach{},

		passOffset: env.passOffset,
	}
	d.conns.dial = env.dial
	d.conf = newConfCache(d)

	slog.InfoContext(ctx, msgWorkerStarting,
		slog.String("version", common.BuildVersion()),
		slog.Any("roles", cfg.Roles),
		slog.String("seed", seed),
		slog.Any("endpoints", cfg.Endpoints),
		slog.Float64("vote_interval", cfg.VoteInterval.Seconds()),
		slog.Float64("grace_time", cfg.GraceTime.Seconds()),
		slog.Float64("leave_grace_time", cfg.LeaveGraceTime.Seconds()),
	)

	// The cache and the vote layer live as long as ctx. The cache is stopped
	// after the vote layer, because a revision worker draining its last
	// syncup still reads the cluster conf (RW9).
	confCtx, confCancel := context.WithCancel(context.WithoutCancel(ctx))
	var confWg sync.WaitGroup
	confWg.Add(1)
	go func() {
		defer confWg.Done()
		d.conf.run(confCtx)
	}()

	vote := newVoteWorker(d, seed)
	// run returns only after CM5's vote-layer steps are done: every shard
	// worker has stopped and the deletes have returned.
	vote.run(ctx)

	stopSeed := vote.currentSeed()

	confCancel()
	confWg.Wait()

	// At Info: a stop-time event the worker cannot act on (log.md R6).
	if err := cli.Close(); err != nil {
		slog.InfoContext(ctx, "etcd client close failed",
			slog.String("error", err.Error()),
		)
	}

	slog.InfoContext(ctx, msgWorkerStopping, slog.String("seed", stopSeed))
	return nil
}

// shutdownCtx bounds one best-effort etcd operation of the CM5 shutdown path
// by timeout, the etcd operation timeout of deps (common.DefaultEtcdOpTimeout
// in production). The parent ctx is already cancelled by then, so a plain
// child would be dead on arrival: the deletes run under a fresh ctx that keeps
// the parent's values (the trace id) but not its cancellation.
func shutdownCtx(
	ctx context.Context,
	timeout time.Duration,
) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// shardCode renders a shard the way every dnv key and log record does
// (common.ShardCodeFmt).
func shardCode(shard uint32) string {
	return fmt.Sprintf(common.ShardCodeFmt, shard)
}

// workerRegKey is model.WorkerRegKey, wrapped so the vote worker reads the
// same way everywhere.
func workerRegKey(role string, seed string) string {
	return model.WorkerRegKey(role, seed)
}
