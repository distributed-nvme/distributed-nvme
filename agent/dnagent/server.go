// Package dnagent is the dn role of dnv-agent: the DiskNodeAgent service of
// one disk of a disk node (dnagent.md, The dn role — package `dnagent`). It
// builds, in the node's DN-role dnv_tgt, the objects of its disk node and its
// sides: the disk bdev (aio over a file or a block device, or a pcie drive's
// namespace), the blk4k adapter where the disk has 512-byte blocks, the DN
// store on it, one thick lvol per side, one NVMe-oF subsystem per side's leg,
// and each pool's fence on those subsystems. It names every object from ids
// (dataplane.md DP21), so that several agents of one machine share one dnv_tgt
// and each touches only its own objects (DN21).
//
// The mechanism every role shares (bootstrap, local store, revision gate,
// locks, rows, observations, sweep verdict, check streams) is package agent's;
// the JSON-RPC client of dnv_tgt is package agent/tgt. Every call to dnv_tgt
// runs on the agent's own context, never on a gRPC call's, so a call the
// worker cancels never cuts a sequence of calls in half.
package dnagent

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The disk kinds of --disk-kind (DN20).
const (
	// DiskKindAio is a file or a block device, opened by SPDK's aio bdev.
	DiskKindAio = "aio"
	// DiskKindPcie is an NVMe drive at a PCI address, driven by SPDK's
	// userspace NVMe driver; the node's dnv_tgt must be started with the
	// address allowed.
	DiskKindPcie = "pcie"
)

// DefaultTgtSocket is the RPC socket of the node's DN-role dnv_tgt, as its
// unit starts it (DN20; dataplane.md DP6).
const DefaultTgtSocket = "/run/dnv-tgt-dn/tgt.sock"

// Options are what a dn agent is started with (cmd/dnv-agent's dn flags).
type Options struct {
	// Oc is the process's single OsClient.
	Oc common.OsClient
	// LocalStore is the --local-store folder.
	LocalStore string
	// Disk is the --disk: a path for an aio disk, a PCI address for a
	// pcie disk.
	Disk string
	// DiskKind is DiskKindAio or DiskKindPcie.
	DiskKind string
	// Blk4k puts the blk4k adapter between a disk of 512-byte blocks and
	// the store.
	Blk4k bool
	// Tr is the agent's own NVMe/TCP listener: every leg subsystem it
	// exports listens there.
	Tr *pb.NvmeTrConf
	// Tgt is the client of the node's DN-role dnv_tgt.
	Tgt *tgt.Client
}

// ValidateOptions refuses options no disk node can run with (DN20): an unknown
// disk kind, a pcie disk that is no PCI address, an empty disk, a listener
// with no address or port.
func ValidateOptions(opts Options) error {
	switch opts.DiskKind {
	case DiskKindAio:
		if opts.Disk == "" {
			return fmt.Errorf("--disk names no file or block device")
		}
	case DiskKindPcie:
		if _, ok := common.CanonPciAddr(opts.Disk); !ok {
			return fmt.Errorf("--disk %q is no PCI address, which a disk "+
				"of kind %s needs", opts.Disk, DiskKindPcie)
		}
	default:
		return fmt.Errorf("--disk-kind %q: the kinds are %s and %s",
			opts.DiskKind, DiskKindAio, DiskKindPcie)
	}
	if opts.Tr.GetTrAddr() == "" || opts.Tr.GetTrSvcId() == "" {
		return fmt.Errorf("the NVMe/TCP listener needs an address and a " +
			"port")
	}
	return nil
}

// DnAgentServer serves DiskNodeAgent for the disk node of one disk.
type DnAgentServer struct {
	pb.UnimplementedDiskNodeAgentServer

	oc    common.OsClient
	nf    *common.NameFmt
	store *agent.Store
	cmd   *agent.Cmd
	locks *agent.LockSet
	tgt   *tgt.Client

	disk     string
	diskKind string
	blk4k    bool
	tr       *pb.NvmeTrConf

	// hooks are the test hooks of the dnvtest build, empty in the product.
	hooks testHooks

	// now and sleep are the clock seams, real by default. now gives the
	// monotonic reading every grace and every poll bound is timed by.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	// The timers, fields so that unit tests shorten them; nothing else
	// changes them: a fence's controller poll (pollInterval), its bound
	// inside a call (inCallBound) and its waiter's bound from the record's
	// start (backgroundBound), the sweep's grace (grace), the wait between
	// two looks at a data plane the agent does not accept (tgtRetry), the
	// store test's interval (storeTestInterval), and the least time between
	// two probes of the disk (probeInterval).
	pollInterval      time.Duration
	inCallBound       time.Duration
	backgroundBound   time.Duration
	grace             time.Duration
	tgtRetry          time.Duration
	storeTestInterval time.Duration
	probeInterval     time.Duration
	// probes lets a read pass probe the disk (DN50), and probeTimeoutMs is
	// the time each probe gives dnv_tgt's read. A unit test clears probes
	// to keep the calls of its passes as they are without the probe.
	probes         bool
	probeTimeoutMs uint32

	// bg tracks every background goroutine: the reads check rounds start,
	// the fence waiters, the data plane loop and the store test loop, so
	// that WaitBackground joins them. A task enrolls under mu, and only
	// while bgClosed is unset.
	bg       sync.WaitGroup
	bgClosed bool
	// stop ends the data plane loop and the store test loop, closed by the
	// join.
	stop     chan struct{}
	loopsSet bool
	// wake wakes the data plane loop.
	wake chan struct{}

	// mu guards the maps below, the observation slots and the marks, the
	// data plane state, the sweep's sightings and the fence states. It is
	// a leaf lock: never held across a call to dnv_tgt or the OS.
	mu         sync.Mutex
	dns        map[string]*dnState
	sides      map[string]*sideState
	sideFloors map[string]sideFloor
	marks      *agent.ConvergeMarks
	dp         dataPlaneState
	// seen is when this process first saw each orphan of the sweep, by
	// "<kind>:<name>", on the monotonic clock: an agent restart restarts
	// every grace.
	seen map[string]time.Time
	// pools is the in-memory state of each pool's fence on a disk node, by
	// poolKey: when its unconfirmed record began in this process and
	// whether a waiter runs (DN42).
	pools map[string]*poolState
	// writeCacheLogged says this process logged that its disk reports a
	// volatile write cache (DN51).
	writeCacheLogged bool
	// waiterGen numbers the fence waiters of the process, so that a waiter
	// that ends never takes a later waiter's state for its own.
	waiterGen uint64

	// roundReads lets a check round start the background read of its
	// object. A unit test clears it to run reads itself.
	roundReads bool
	// reads counts the background reads check rounds started that have not
	// ended, so a unit test can join them.
	reads sync.WaitGroup

	// rootCtx is the process lifetime ctx Prepare captures, or Reconcile
	// when nothing prepared the server (a test); every call to dnv_tgt and
	// every background task runs on it.
	rootCtx context.Context
	rootSet bool
	startup agent.Startup
}

// dataPlaneState is what the agent knows of the node's dnv_tgt, under mu.
type dataPlaneState struct {
	// accepted is the instance of the process the agent accepted last.
	accepted string
	// info is that process's dnv_tgt_get_info.
	info *tgt.TgtInfo
	// refusal names why the agent refuses the process it reached last,
	// empty once it accepts one: the agent answers that it is starting.
	refusal string
	// waiting names what the startup pass waits for before it accepts a
	// process: one that answers, or one it accepts; the replies of the
	// startup pass name it rather than refusal.
	waiting string
	// unsaved is the instance the local store saves once a complete
	// converge under it ends, empty when it holds it.
	unsaved string
	// rebuild asks the data plane loop to build every object again, as a
	// restart of the data plane needs.
	rebuild bool
}

// poolState is one pool's fence in memory, under mu.
type poolState struct {
	// start is when the unconfirmed record of the fence began in this
	// process: its write, or the first resume that found it.
	start time.Time
	// waiter says a background waiter of the fence runs; gen is its number
	// (waiterGen), term and host name the fence it waits for, and cancel
	// ends it.
	waiter bool
	gen    uint64
	term   uint64
	host   string
	cancel context.CancelFunc
}

// sideFloor is a side the startup pass skipped with its disk node, whose dn
// file did not load (DN23): the revision of its side file, which its next
// SyncupSide must reach, and its ids, which the sweep keeps as wanted (its
// lvol and its leg subsystem), since no list the agent holds is known to
// be newer than that file. A floor ends when a request of the side is
// accepted.
type sideFloor struct {
	revision                     uint64
	clusterId, dnId, spId, legId uint64
	sideId                       uint64
}

// dnState is one disk node the agent holds: its last accepted request, the
// history of its rows and its latest observation.
type dnState struct {
	// req is replaced only under the node write lock; it is an atomic
	// pointer all the same, so that no load depends on its caller's lock.
	req     atomic.Pointer[pb.SyncupDnRequest]
	tracker *agent.ResTracker
	obs     agent.ObsSlot[*pb.DnInfo]
	// probe is the disk's last probe verdict (DN50), under mu.
	probe diskProbe
}

// sideState is one side the agent holds.
type sideState struct {
	// req is replaced under the node read lock and the side's object lock;
	// other sides' converges read it under the node read lock alone (a
	// pool's highest fence term), hence an atomic pointer.
	req     atomic.Pointer[pb.SyncupSideRequest]
	tracker *agent.ResTracker
	obs     agent.ObsSlot[*pb.SideInfo]
}

// NewDnAgentServer builds the dn role's server.
func NewDnAgentServer(opts Options) *DnAgentServer {
	tr := opts.Tr
	if tr == nil {
		tr = &pb.NvmeTrConf{}
	}
	return &DnAgentServer{
		oc:                opts.Oc,
		nf:                common.NewNameFmt(opts.LocalStore),
		store:             agent.NewStore(opts.Oc, opts.LocalStore),
		cmd:               agent.NewCmd(opts.Oc),
		locks:             agent.NewLockSet(),
		tgt:               opts.Tgt,
		disk:              opts.Disk,
		diskKind:          opts.DiskKind,
		blk4k:             opts.Blk4k,
		tr:                tr,
		now:               time.Now,
		sleep:             agent.SleepCtx,
		pollInterval:      fencePollInterval,
		inCallBound:       common.InCallPollBound,
		backgroundBound:   common.BackgroundPollBound,
		grace:             common.OrphanGrace,
		tgtRetry:          tgtRetryInterval,
		storeTestInterval: common.DnStoreTestInterval,
		probeInterval:     common.DnDiskProbeInterval,
		probes:            true,
		probeTimeoutMs:    common.DnDiskProbeTimeoutMs,
		stop:              make(chan struct{}),
		wake:              make(chan struct{}, 1),
		dns:               map[string]*dnState{},
		sides:             map[string]*sideState{},
		sideFloors:        map[string]sideFloor{},
		marks:             agent.NewConvergeMarks(),
		seen:              map[string]time.Time{},
		pools:             map[string]*poolState{},
		roundReads:        true,
		rootCtx:           context.Background(),
	}
}

// fencePollInterval is how often a fence lists a leg subsystem's
// controllers while it waits for the old ones to go.
const fencePollInterval = 100 * time.Millisecond

// tgtRetryInterval is how often an agent that does not accept the dnv_tgt
// it reaches, or reaches none, looks again.
const tgtRetryInterval = time.Second

// Register registers the DiskNodeAgent service on grpcServer.
func (s *DnAgentServer) Register(grpcServer *grpc.Server) {
	pb.RegisterDiskNodeAgentServer(grpcServer, s)
}

// WaitBackground joins every background goroutine of the agent: it marks
// the server closed under mu, which every enrollment takes, stops the loops
// and waits. cmd/dnv-agent passes it to agent.Serve, which calls it once
// every RPC has ended and rootCtx is cancelled.
func (s *DnAgentServer) WaitBackground() {
	s.mu.Lock()
	if !s.bgClosed {
		s.bgClosed = true
		close(s.stop)
	}
	s.mu.Unlock()
	s.bg.Wait()
}

// bgClosedLocked reports whether no background work may start. The caller
// holds mu.
func (s *DnAgentServer) bgClosedLocked() bool {
	return s.bgClosed || s.rootCtx.Err() != nil
}

// goLocked starts fn as a background task enrolled in bg, unless the server
// is closed; it reports whether it started it. The caller holds mu.
func (s *DnAgentServer) goLocked(fn func()) bool {
	if s.bgClosedLocked() {
		return false
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		fn()
	}()
	return true
}

// opCtx is the context of the work a call asks for: the agent's own root
// context, under the call's trace id, so that the end of the call never
// cuts a sequence of calls to dnv_tgt in half.
func (s *DnAgentServer) opCtx(callCtx context.Context) context.Context {
	traceId, ok := common.TraceIdFromCtx(callCtx)
	if !ok {
		traceId = common.NewTraceId()
	}
	return common.WithTraceId(s.rootCtx, traceId)
}

// ---------------------------------------------------------------------------
// Object keys and state lookup
// ---------------------------------------------------------------------------

func dnKey(clusterId, dnId uint64) string {
	return fmt.Sprintf("%016x-%016x", clusterId, dnId)
}

func sideKey(clusterId, dnId, spId, sideId uint64) string {
	return fmt.Sprintf("%016x-%016x-%016x-%016x", clusterId, dnId, spId,
		sideId)
}

// poolKey names one pool on one disk node: its fence lock (DN44), its waiter
// and its in-memory fence state.
func poolKey(clusterId, dnId, spId uint64) string {
	return fmt.Sprintf("fence-%016x-%016x-%016x", clusterId, dnId, spId)
}

func sideKeyOf(req *pb.SyncupSideRequest) string {
	return sideKey(req.GetClusterId(), req.GetDnId(),
		req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
}

func (s *DnAgentServer) getDn(key string) *dnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dns[key]
}

func (s *DnAgentServer) getSide(key string) *sideState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sides[key]
}

func (s *DnAgentServer) dnKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedKeys(s.dns)
}

func (s *DnAgentServer) sideKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedKeys(s.sides)
}

// sideReqsOf lists the requests of the sides the agent holds of one disk
// node, by side key.
func (s *DnAgentServer) sideReqsOf(
	clusterId, dnId uint64,
) map[string]*pb.SyncupSideRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]*pb.SyncupSideRequest{}
	for key, st := range s.sides {
		req := st.req.Load()
		if req.GetClusterId() == clusterId && req.GetDnId() == dnId {
			out[key] = req
		}
	}
	return out
}

func sidePointerText(ptr *pb.SidePointer) string {
	return fmt.Sprintf("(sp %d, leg %d, side %d)",
		ptr.GetSpId(), ptr.GetLegId(), ptr.GetSideId())
}

// pointerKnown reports whether a side pointer is in the disk node's list,
// which is what makes a side known to the agent at all.
func pointerKnown(req *pb.SyncupDnRequest, ptr *pb.SidePointer) bool {
	for _, known := range req.GetSidePointerList() {
		if known.GetSpId() == ptr.GetSpId() &&
			known.GetSideId() == ptr.GetSideId() {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// The starting state
// ---------------------------------------------------------------------------

// starting reports whether the agent answers that it is starting: its
// startup pass runs, or it refuses the dnv_tgt it reaches (SH33, DN24).
func (s *DnAgentServer) starting() bool {
	if s.startup.Starting() {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dp.refusal != ""
}

// startingReply is the reply code of a starting agent; its details name
// what keeps the agent starting.
func (s *DnAgentServer) startingReply() *pb.AgentReply {
	reply := agent.StartingReply()
	s.mu.Lock()
	reason := s.dp.refusal
	if s.startup.Starting() && s.dp.waiting != "" {
		reason = s.dp.waiting
	}
	s.mu.Unlock()
	if reason != "" {
		reply.Details = agent.CutAgentText(reply.Details + ": " + reason)
	}
	return reply
}

// startingStatus is the gRPC status of a call whose reply carries no code
// while the agent is starting.
func (s *DnAgentServer) startingStatus() error {
	return status.Error(codes.Unavailable, s.startingReply().GetDetails())
}

// startingStamp is the stamp of a reply the agent gives while it is
// starting: no observation, the answer's time and the agent's start.
func (s *DnAgentServer) startingStamp() *pb.ObsStamp {
	return s.startup.Stamped(noObsStamp[*pb.DnInfo](s.now()))
}
