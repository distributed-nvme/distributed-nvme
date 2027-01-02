// Package cnagent is the cn role of dnv-agent (cnagent.md, The cn role —
// package cnagent): the ControllerNodeAgent service of a controller node,
// which builds each cntlr's stack on the node's CN-role dnv_tgt over its
// JSON-RPC socket (agent/tgt) and reports it.
//
// The package holds the RPC handlers, the check streams and the background
// reads (server.go), the server, its lock mapping, its state, its start and
// its loops (agent.go), the intake of the syncups with
// their gates (intake.go), the local store files of the role (files.go),
// the reading of dnv_tgt one pass makes (probe.go), the pass and its driver,
// which runs the steps of a cntlr's converge in their order (converge.go),
// the rows and typed fields of the replies (rows.go), and one file per
// group of steps: the host side, the gates, the gate watch, the legs, the
// mirrors, the store, the volumes, the snapshots, the clones, the serving,
// the release, the deposed teardown and the fence watch, the hold on
// no-space, the levels, the sweep and the other RPCs, beside the re-drive
// rule, the dial memo and the test hooks. The mechanism both roles share
// (serve, local store, revision gate, locks, observations, rows, sweep
// verdicts) is package agent's.
package cnagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// DefaultTgtSocket is the socket of a CN machine's CN-role dnv_tgt, the
// default of --tgt-socket.
const DefaultTgtSocket = "/run/dnv-tgt-cn/tgt.sock"

// Options shapes a cn agent.
type Options struct {
	// Oc is the process's single OsClient.
	Oc common.OsClient
	// LocalStore is the --local-store prefix.
	LocalStore string
	// Capacity is the --capacity budget GetCnSize answers.
	Capacity uint64
	// TrConf is the agent's host-facing NVMe/TCP listener (--tr-*): every
	// host-facing and transfer subsystem listens there.
	TrConf *pb.NvmeTrConf
	// Tgt is the client of the node's CN-role dnv_tgt. It carries
	// concurrent calls: cntlrs of different pools converge at once. The
	// process builds it with TgtConns connections, of which the converges
	// take the bulk share (convergeCtx).
	Tgt *tgt.Client
	// LegSrcAddr is the --leg-src-addr value: the source address of the
	// node's connections to the legs' disk nodes and to clone sources;
	// empty for none.
	LegSrcAddr string
	// Hooks are the test build's hooks; the product build sets none.
	Hooks TestHooks
}

// CnAgentServer serves ControllerNodeAgent for one controller node: every
// CN and cntlr whose syncups this agent holds, on the node's CN-role
// dnv_tgt.
//
// Locks (cnagent.md CN1; dnagent.md SH10 to SH13): the node write lock around
// the startup pass and a SyncupCn that may remove a cntlr; the node read lock
// and the CN's object lock around a newer SyncupCn that only adds cntlrs
// (addsCntlrsOnly); the node read lock and a cntlr's object lock around a
// SyncupCntlr, a PushCloneBitmap, a GetThinDeviceBm, the locked half of an
// InspectGrp (rpcPass), a cntlr's background read, a background waiter's
// commit and the fence watch of the cntlr; the node read lock alone around a
// CN's background read. mu is a leaf: it guards the maps
// of this struct and the observations, and is never held across a call to
// dnv_tgt or the OsClient. cloneSrcMu and selfPathMu are node-scoped and held
// across calls to dnv_tgt, inside a pass's locks (their comments).
type CnAgentServer struct {
	pb.UnimplementedControllerNodeAgentServer

	oc       common.OsClient
	nf       *common.NameFmt
	store    *agent.Store
	tgt      *tgt.Client
	locks    *agent.LockSet
	capacity uint64
	trConf   *pb.NvmeTrConf
	hooks    TestHooks
	// legSrc is the leg source address in its canonical text, "" for none,
	// and legSrcV4 says it is an IPv4 address (hostaddrFor). Both are set
	// at the server's build and never written after.
	legSrc   string
	legSrcV4 bool

	mu     sync.Mutex
	cns    map[string]*cnState
	cntlrs map[string]*cntlrState
	// cntlrFloors are, by cntlr key, the revisions of the cntlr files the
	// startup pass decoded but did not hold, because the cntlr's cn file did
	// not load or does not name it: the floor of the revision gate of such a
	// cntlr until a request of it is accepted.
	cntlrFloors map[string]uint64
	// terms are the term files by cntlr key (files.go), held whether or not
	// the agent holds the cntlr's request, so that the term gate holds for a
	// cntlr the agent has forgotten.
	terms map[string]*pb.StackTerm
	// mades are the made files by pool key (files.go).
	mades map[string]*madeFile
	// prompt are the names of objects a syncup stopped wanting: the sweep
	// removes them without the grace (intake.go).
	prompt map[string]struct{}
	// seen is when this process first listed each object no held request
	// wants, by name, on the monotonic clock: the sweep's grace counts from
	// it (intake.go).
	seen map[string]time.Time
	// startBlock is why the start waits on the local store, "" for nothing
	// (waitSafetyFiles).
	startBlock string

	marks *agent.ConvergeMarks
	// roundReads says whether a check round starts the background read of
	// its object; a field so that a unit test runs the reads itself.
	roundReads bool
	// reads counts the background reads that run; tests join it.
	reads sync.WaitGroup

	// bg holds the agent's background tasks by name: the waiters of
	// converge.go, the data-bitmap responders, the hydrators, the scrub
	// watches, the fence watch and its teardown tasks, the store test and
	// the data-plane loop; WaitBackground joins them.
	bg *bgTasks
	// fenceTeardowns holds a place for each teardown of the fence watch's
	// tasks that runs, at most fenceTeardownWidth (fenceTeardownTask); a
	// field so that a test narrows it.
	fenceTeardowns chan struct{}
	// dp is the agent's view of its dnv_tgt (dataPlane).
	dp dataPlane
	// snap is the agent's memory of the snapshots' work (snapshots.go).
	snap *snapState
	// dials is the agent's dial memo of the disk nodes' listeners
	// (reach.go).
	dials *reachMemo

	// cloneSrcMu keeps a clone-source controller's detach apart from the
	// stores' loads across the node's pools (cnagent.md CN1): a load call,
	// which may open an lvol of another pool over that controller's
	// namespace bdev, holds it shared, so that the loads of a pool's slices
	// still run at once; the detach's fresh look for an lvol that reads the
	// bdev and its detach call hold it alone (cloneSrcDetach), taken only
	// when it is free, so that no detach waits for a load and no load waits
	// behind a detach that waits. selfPathMu
	// serializes an attach of a path to this node's own listener with a
	// namespace change of a subsystem of this process (nsChange): the look
	// for such paths into the subsystem, their detach and the change. A
	// holder of selfPathMu may take cloneSrcMu, never the other way round;
	// neither is a leaf, as both are held across calls to dnv_tgt, and no
	// other lock is taken under them.
	cloneSrcMu sync.RWMutex
	selfPathMu sync.Mutex

	// rootCtx is the process's ctx, captured by Prepare (or at Reconcile
	// when nothing prepared the server, as in a test): every call to
	// dnv_tgt and every background task derives from it, never from a gRPC
	// call's ctx, so that a cancelled call never cuts a sequence of calls
	// to dnv_tgt in half.
	rootCtx context.Context
	rootSet bool
	startup agent.Startup

	// fenceInterval is the fence watch's period, storeTestInterval the
	// store test's, tgtRetry how often a start that waits for an accepted
	// dnv_tgt, and the data-plane loop while the agent refuses its
	// dnv_tgt, ask again; fields so that a test shortens them.
	fenceInterval     time.Duration
	storeTestInterval time.Duration
	tgtRetry          time.Duration
	// now and sleep are the clock seams: now gives the monotonic reading
	// every wait and grace is timed on.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// ValidateOptions refuses options no controller node runs with (cnagent.md
// CN-CM2): a client of its dnv_tgt, a host-facing listener of the one
// transport dnv's dnv_tgt serves (tcp) at an ipv4 or ipv6 address and a
// port, and a leg source address that is no IP address or is the
// unspecified address.
func ValidateOptions(opts Options) error {
	tr := opts.TrConf
	switch {
	case opts.Tgt == nil || opts.Tgt.SocketPath() == "":
		return fmt.Errorf("--tgt-socket is empty")
	case !strings.EqualFold(tr.GetTrType(), common.NvmeTrTypeTcp):
		return fmt.Errorf("--tr-type must be %s, got %q", common.NvmeTrTypeTcp,
			tr.GetTrType())
	case !strings.EqualFold(tr.GetAdrFam(), "ipv4") &&
		!strings.EqualFold(tr.GetAdrFam(), "ipv6"):
		return fmt.Errorf("--adr-fam must be ipv4 or ipv6, got %q",
			tr.GetAdrFam())
	case tr.GetTrAddr() == "" || tr.GetTrSvcId() == "":
		return fmt.Errorf("--tr-addr and --tr-svc-id are required")
	case opts.LegSrcAddr != "" && !legSrcValid(opts.LegSrcAddr):
		return fmt.Errorf("--leg-src-addr must be an IPv4 or IPv6 address "+
			"of this node, got %q", opts.LegSrcAddr)
	}
	return nil
}

// legSrcValid says whether addr is a leg source address a node can bind: an
// IPv4 or IPv6 literal that is not the unspecified address.
func legSrcValid(addr string) bool {
	ip := net.ParseIP(addr)
	return ip != nil && !ip.IsUnspecified()
}

// hostaddrFor is the hostaddr of an attach to a transport of address
// family adrFam: the leg source address when the agent has one of that
// family, else "". SPDK parses the hostaddr in the destination's family, so
// an address of the other family would fail the attach (cnagent.md CN10).
func (s *CnAgentServer) hostaddrFor(adrFam string) string {
	switch {
	case s.legSrc == "":
		return ""
	case strings.EqualFold(adrFam, common.NvmeAdrFamIpv4) && s.legSrcV4,
		strings.EqualFold(adrFam, common.NvmeAdrFamIpv6) && !s.legSrcV4:
		return s.legSrc
	}
	return ""
}

// NewCnAgentServer builds the cn role's server.
func NewCnAgentServer(opts Options) *CnAgentServer {
	localStore := opts.LocalStore
	if localStore == "" {
		localStore = common.DefaultLocalStorPrefix
	}
	legSrc, legSrcV4 := "", false
	if ip := net.ParseIP(opts.LegSrcAddr); ip != nil && !ip.IsUnspecified() {
		legSrc, legSrcV4 = ip.String(), ip.To4() != nil
	}
	return &CnAgentServer{
		oc:                opts.Oc,
		nf:                common.NewNameFmt(localStore),
		store:             agent.NewStore(opts.Oc, localStore),
		tgt:               opts.Tgt,
		locks:             agent.NewLockSet(),
		capacity:          opts.Capacity,
		trConf:            opts.TrConf,
		hooks:             opts.Hooks,
		legSrc:            legSrc,
		legSrcV4:          legSrcV4,
		cns:               make(map[string]*cnState),
		cntlrs:            make(map[string]*cntlrState),
		cntlrFloors:       make(map[string]uint64),
		terms:             make(map[string]*pb.StackTerm),
		mades:             make(map[string]*madeFile),
		prompt:            make(map[string]struct{}),
		seen:              make(map[string]time.Time),
		marks:             agent.NewConvergeMarks(),
		roundReads:        true,
		bg:                newBgTasks(),
		fenceTeardowns:    make(chan struct{}, fenceTeardownWidth),
		snap:              newSnapState(),
		dials:             newReachMemo(),
		rootCtx:           context.Background(),
		fenceInterval:     common.CnFenceCheckInterval,
		storeTestInterval: common.DnStoreTestInterval,
		tgtRetry:          tgtRetryInterval,
		now:               time.Now,
		sleep:             agent.SleepCtx,
	}
}

// tgtRetryInterval is how often a start that waits for an accepted dnv_tgt,
// and the data-plane loop while the agent refuses its dnv_tgt, ask again.
const tgtRetryInterval = 2 * time.Second

// cnState is one synced CN: its last accepted SyncupCnRequest, its rows'
// history and its latest observation.
type cnState struct {
	req     atomic.Pointer[pb.SyncupCnRequest]
	tracker *agent.ResTracker
	obs     agent.ObsSlot[*pb.CnInfo]
}

func newCnState(req *pb.SyncupCnRequest) *cnState {
	st := &cnState{tracker: agent.NewResTracker()}
	st.req.Store(req)
	return st
}

// cntlrState is one synced cntlr: its held request, its rows' history and
// observation, and what the agent keeps of it in memory. The fields below
// the request are read and written under the cntlr's object lock or the
// node write lock, but those under bgMu, which background tasks write.
// What the steps keep across passes lives here; a restart loses it, and
// each field says what covers the loss.
type cntlrState struct {
	// req is the held request: an atomic pointer, since other cntlrs'
	// passes read it (a shared host-facing NQN) holding no lock of this
	// cntlr. A stored request is never modified.
	req     atomic.Pointer[pb.SyncupCntlrRequest]
	tracker *agent.ResTracker
	obs     agent.ObsSlot[*pb.CntlrInfo]

	// receipt is the monotonic time the held request was accepted.
	receipt time.Time
	// confirmTerm and confirmAt: for each leg the requests at confirmTerm
	// confirmed at that term and this cntlr's host NQN of it, the
	// monotonic receipt of the first such request. The lease wait counts
	// from the latest of them over the legs given to a start or create
	// (serve.go). A restart starts them again at the startup pass, so a
	// restarted agent that has not served its term waits a whole lease
	// from its own restart.
	confirmTerm uint64
	confirmAt   map[uint64]time.Time
	// givenTerm and given: the legs given to a mirror's start or create at
	// givenTerm, which the mirrors' step notes (pass.noteGiven). A restart
	// loses them; the serving falls back to the healthy slots of the
	// mirrors running at the term.
	givenTerm uint64
	given     map[uint64]bool
	// drained: by namespace id, the revision of the request under which
	// the park drained the namespace's gate (hostside.go): the typed
	// parked_drained of that request.
	drained map[uint64]uint64
	// held: the legs the lineage rule holds, by leg id (mirrors.go).
	held map[uint64]*pb.CntlrInfo_HeldLeg
	// refusals: by repair or migration name, why the primary does not add
	// its new leg (mirrors.go).
	refusals map[string]string
	// fillBackoff: by leg id, the fills of the leg the group's mirror
	// stopped for want of a readable source and the wait before the next
	// one (mirrors.go, noteFillStop). It is memory only: a restarted agent
	// takes the stop it finds as seen, so it tries once at once, then backs
	// off again.
	fillBackoff map[uint64]*fillBackoff
	// barriers: the gates in this agent's snapshot barrier (snapshots.go);
	// the gate step does not resume them. A restart loses them: the next
	// pass resumes the gates and the torn rule cleans up.
	barriers map[string]bool
	// chunks are the clone bitmap chunks of the cntlr's clones, loaded from
	// the clone-bm- files at the start and kept as PushCloneBitmap saves
	// them (rpcs.go); the files stay the truth of the applied set.
	chunks map[uint64]*agent.CloneChunkSet
	// lastInfo is the info of the cntlr's last converge or fence watch
	// teardown (noteInfo), which a background
	// read reports for an object it finds absent (rows.go); lastFailed the
	// keys of its rows a step's failed call wrote (rowRef.Failed), which
	// such a read names in its verdict again; lastWaits the waits its steps
	// left (pass.wait), which such a read names once it sees their
	// condition cleared (redriveWaits). They are memory only: a restarted
	// agent's startup pass converges, and its steps leave their waits again.
	lastInfo   *pb.CntlrInfo
	lastFailed map[string]bool
	lastWaits  map[string]passWait
	// reached: by listener address, the seq of the dial result the cntlr's
	// last pass got of the dial memo as a standby (standbyReach), which its
	// next read does not reuse (reach). It is memory only: a restarted
	// agent's memo holds no result.
	reached map[string]uint64
	// behind: what the infos of the cntlr's converges and fence watch
	// passes showed of its groups' legs (noteInfo): a leg out, filling or
	// failing while another leg of its group was healthy, so that the first
	// lacks writes the second holds, with the mirror's term and generation
	// when it was last seen; a leg seen healthy again leaves it. The forced
	// start's dry run reads it (rpcs.go, healthyWhileOut) after the mirror
	// that showed it is gone (a deposition, a term whose start is refused).
	// It is memory only, as lastInfo.
	behind map[behindKey]mirrorKey
	// deposed is the term whose lease this node lost while the cntlr was
	// its primary (a mirror of the pool at the term frozen, or its lease
	// not held), 0 for none: the deposed teardown ran, and a primary
	// request at that term keeps the standby shape and reports the loss
	// until a higher term comes (deposed.go). It is memory only: dnv_tgt
	// keeps the lost lease of that (group, term) for its process's life,
	// and a restarted agent's converge at the term reads it from there
	// again (termLeaseLost, noteLeaseLost) and marks the term anew.
	deposed uint64
	// detachOk: by clone id, the aliases of the clone's lvols whose
	// bdev_lvol_detach_parent_bdev answered with no error in this process
	// (clones.go, cloneDetach); the clone is held detached only once every
	// slice's alias is here (cnagent.md CN52). It is memory only: a
	// restarted agent sends each slice's call once more, which writes a
	// detach that a failed metadata write left in memory alone.
	detachOk map[uint64]map[string]bool

	// bgMu guards the fields below, which background tasks of the cntlr
	// write: the scrubs seen to end, by group, with the request epoch of
	// their request (mirrors.go), each clone's typed state (clones.go), and
	// the gate watch's memo (gatewatch.go): by gate name, the hold the watch
	// last ended. The memo is memory only: a restarted agent's watch ends
	// each gate's hold once more.
	bgMu      sync.Mutex
	scrubDone map[uint64]uint64
	cloneInfo map[uint64]*pb.CntlrInfo_CloneInfo
	gateWatch map[string]gateWatched
}

// gateWatched is the gate watch's memo of one gate (cntlrState.gateWatch):
// the dnv_tgt instance it acted under, the gate's counters.holds before it
// acted, and when it acted on the server's clock. An entry of another
// instance counts as none: the counters start again with the process.
type gateWatched struct {
	instance string
	holds    uint64
	at       time.Time
}

func newCntlrState(req *pb.SyncupCntlrRequest) *cntlrState {
	st := &cntlrState{
		tracker:   agent.NewResTracker(),
		confirmAt: make(map[uint64]time.Time),
		given:     make(map[uint64]bool),
		drained:   make(map[uint64]uint64),
		held:      make(map[uint64]*pb.CntlrInfo_HeldLeg),
		refusals:  make(map[string]string),
		barriers:  make(map[string]bool),
		chunks:    make(map[uint64]*agent.CloneChunkSet),
		scrubDone: make(map[uint64]uint64),
		cloneInfo: make(map[uint64]*pb.CntlrInfo_CloneInfo),
		gateWatch: make(map[string]gateWatched),
		behind:    make(map[behindKey]mirrorKey),
		detachOk:  make(map[uint64]map[string]bool),
	}
	st.fillBackoff = make(map[uint64]*fillBackoff)
	st.req.Store(req)
	return st
}

// behindKey is one observation of cntlrState.behind: in group grp, leg
// behind was out, filling or failing while leg ahead was healthy.
type behindKey struct{ grp, behind, ahead uint64 }

// mirrorKey is a mirror's term and generation, a superblock's key.
type mirrorKey struct{ term, generation uint64 }

// below reports whether k is older than superblock sb's key.
func (k mirrorKey) below(sb *pb.LegSuperblock) bool {
	return k.term < sb.GetTerm() ||
		k.term == sb.GetTerm() && k.generation < sb.GetGeneration()
}

// noteInfo keeps the info of a converge or a fence watch pass as the
// cntlr's last (lastInfo, lastFailed, lastWaits: the whole set of the
// pass's waits replaces the last one), and reads into behind what its
// mirrors show of their legs: each pair of a leg out, filling or failing and
// a healthy leg of the same mirror, at the mirror's term and generation; a
// leg the info shows healthy leaves every pair where it is behind.
func (st *cntlrState) noteInfo(info *pb.CntlrInfo, failed map[string]bool,
	waits map[string]passWait) {
	st.lastInfo, st.lastFailed, st.lastWaits = info, failed, waits
	for grpId, mi := range info.GetGrpIdToMirrorInfo() {
		var healthy, lagging []uint64
		for _, sl := range mi.GetSlotList() {
			id := sl.GetLegId()
			if id == 0 {
				continue
			}
			switch sl.GetState() {
			case pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY:
				healthy = append(healthy, id)
			case pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT,
				pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING,
				pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING:
				lagging = append(lagging, id)
			}
		}
		for k := range st.behind {
			if k.grp == grpId && slices.Contains(healthy, k.behind) {
				delete(st.behind, k)
			}
		}
		at := mirrorKey{mi.GetTerm(), mi.GetGeneration()}
		for _, b := range lagging {
			for _, a := range healthy {
				st.behind[behindKey{grpId, b, a}] = at
			}
		}
	}
}

// chunkSet returns, creating it on first use, the chunk set of one clone.
func (st *cntlrState) chunkSet(cloneId uint64) *agent.CloneChunkSet {
	set, ok := st.chunks[cloneId]
	if !ok {
		set = agent.NewCloneChunkSet()
		st.chunks[cloneId] = set
	}
	return set
}

// ---------------------------------------------------------------------------
// The start
// ---------------------------------------------------------------------------

// Prepare hands the server the process's ctx before its listener opens
// (agent.Serve) and begins the startup state: every call is answered
// "starting" until Reconcile ends.
func (s *CnAgentServer) Prepare(ctx context.Context) {
	s.rootCtx, s.rootSet = ctx, true
	s.startup.Begin(s.now(), false)
}

// Reconcile is the startup pass (cnagent.md CN2; dnagent.md SH3, SH33). It
// lists the local store, waits until every term and made file loads
// (waitSafetyFiles), waits until the node's dnv_tgt answers and is accepted
// (its API version, its instance, its build and its CN role's settings,
// checkDataPlane), each refusal
// kept as the reason the agent answers "starting" with, loads the held
// requests, term, made and clone chunk files, and converges every CN and every
// cntlr under the node write lock, the cntlrs several at once. When every
// converge of that pass ran completely it saves the instance it converged
// under (tgt-cn); otherwise the first complete converge after the start saves
// it (convergedUnder). It then ends the start, and starts the fence watch,
// the store test and the data-plane loop (startDataPlaneLoop). Only a
// listing of the local store that fails is fatal.
func (s *CnAgentServer) Reconcile(ctx context.Context) error {
	if !s.rootSet {
		s.rootCtx = ctx
	}
	files, err := s.waitSafetyFiles(ctx)
	if err != nil {
		return err
	}
	info, err := s.waitDataPlane(ctx)
	if err != nil {
		return err
	}
	restarted, save := agent.SeeInstance(ctx, s.store, agent.StoreFileTgtCn,
		info.Instance)
	if restarted {
		s.startup.MarkRestarted()
	}
	s.dp.accept(info, save)

	s.locks.Node().Lock()
	s.loadStore(ctx, files)
	complete := s.convergeAll(ctx)
	s.locks.Node().Unlock()

	if complete {
		s.keepInstance(ctx)
	}
	s.startup.End()
	s.startFenceWatch()
	s.startStoreTest()
	s.startDataPlaneLoop()
	return nil
}

// storeKinds are the kinds of the local store's files the start lists.
var storeKinds = []string{agent.StoreKindCn, agent.StoreKindCntlr,
	agent.StoreKindCloneBm, agent.StoreKindTerm, agent.StoreKindMade,
	agent.StoreKindCnProbe, agent.StoreFileTgtCn}

// waitSafetyFiles (cnagent.md CN37) lists the local store and loads every term
// and made file until all of them load, every tgtRetry, and answers the
// listing of the round in which they did. A term file is a cntlr's term gate
// and a made file the record of what the node created (the forced-start
// attempts among it): a start without one of them could serve a lower term,
// start a group by force a second time or create an object twice. So, unlike a
// request file, one that does not load is never skipped: the agent stays
// starting with a reason that names the file, until a person mends or removes
// it. It returns early only when ctx ends or a listing fails.
func (s *CnAgentServer) waitSafetyFiles(ctx context.Context) (map[string][]string, error) {
	last := ""
	for {
		files, err := s.store.List(ctx, storeKinds...)
		if err != nil {
			return nil, err
		}
		var bad, paths []string
		for _, kind := range []string{agent.StoreKindTerm, agent.StoreKindMade} {
			for _, path := range files[kind] {
				var msg proto.Message = &pb.StackTerm{}
				if kind == agent.StoreKindMade {
					msg = &pb.MadeObjects{}
				}
				err := s.store.LoadAtStart(ctx, path, msg, s.sleep)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					bad = append(bad, fmt.Sprintf("%s: %v", filepath.Base(path), err))
					paths = append(paths, path)
				}
			}
		}
		if len(bad) == 0 {
			s.setStartBlock("")
			return files, nil
		}
		reason := "local store file not loaded: " + strings.Join(bad, "; ")
		if reason != last {
			slog.ErrorContext(ctx, msgSafetyFileNotLoaded,
				slog.String("paths", strings.Join(paths, " ")),
				slog.String("why", strings.Join(bad, "; ")))
			last = reason
		}
		s.setStartBlock(reason)
		if serr := s.sleep(ctx, s.tgtRetry); serr != nil {
			return nil, fmt.Errorf("the agent stopped before its %s", reason)
		}
	}
}

// msgSafetyFileNotLoaded is the record of a term or made file the start
// cannot load: the agent stays starting until it does.
const msgSafetyFileNotLoaded = "cn agent start waits: a term or made file does not load"

// setStartBlock keeps why the start waits on the local store, "" for
// nothing: the starting reply shows it.
func (s *CnAgentServer) setStartBlock(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startBlock = reason
}

// WaitBackground joins the agent's background tasks once the process's ctx
// is cancelled: the waiters, responders, hydrators, scrub watches, the fence
// watch and its teardown tasks, the store test and the data-plane loop, the
// background
// reads, and the dials of the dial memo (reach.go).
func (s *CnAgentServer) WaitBackground() {
	s.bg.stopAll()
	s.bg.wait()
	s.reads.Wait()
	s.dials.close()
}

// convergeAll converges every held CN, then every held cntlr, at most
// startupWidth cntlrs at once; the caller holds the node write lock, so the
// passes take no lock of their own. A converge that finds its dnv_tgt
// refused stores no observation (cnagent.md CN38). It reports whether every
// converge ran completely.
func (s *CnAgentServer) convergeAll(ctx context.Context) bool {
	var incomplete atomic.Bool
	for _, key := range s.cnKeys() {
		st := s.getCn(key)
		if st == nil {
			continue
		}
		info, verdict, complete, refused := s.convergeCnOf(ctx, st)
		if !complete {
			incomplete.Store(true)
		}
		if refused == "" {
			s.storeCnObs(ctx, st, st.req.Load().GetRevision(), info,
				verdict.Reply())
		}
	}
	keys := s.allCntlrKeys()
	sort.Strings(keys)
	sem := make(chan struct{}, startupWidth)
	var wg sync.WaitGroup
	for _, key := range keys {
		st := s.getCntlr(key)
		if st == nil {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(key string, st *cntlrState) {
			defer wg.Done()
			defer func() { <-sem }()
			st.receipt = s.now()
			s.noteConfirmations(st, st.req.Load(), st.receipt)
			info, verdict, complete, refused := s.convergeCntlrOf(ctx, key,
				st)
			if !complete {
				incomplete.Store(true)
			}
			if refused == "" {
				s.storeCntlrObs(ctx, st, st.req.Load().GetRevision(), info,
					verdict.Reply())
			}
		}(key, st)
	}
	wg.Wait()
	return !incomplete.Load()
}

// startupWidth is how many cntlrs the startup pass converges at once.
const startupWidth = 8

// ---------------------------------------------------------------------------
// The data plane: the node's CN-role dnv_tgt
// ---------------------------------------------------------------------------

// dataPlane is the agent's view of its dnv_tgt: the instance it accepted,
// with its info, the instance to save once a complete converge ran under
// it, and the reason a dnv_tgt is refused (empty when it is accepted).
type dataPlane struct {
	mu       sync.Mutex
	info     *tgt.TgtInfo
	instance string
	toSave   string
	refusal  string
}

func (d *dataPlane) accept(info *tgt.TgtInfo, save string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.info, d.instance, d.toSave, d.refusal = info, info.Instance, save, ""
}

func (d *dataPlane) refuse(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refusal = reason
}

// current is the accepted instance and the refusal, if any.
func (d *dataPlane) current() (string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.instance, d.refusal
}

// infoPb is the DataPlaneInfo of the accepted dnv_tgt, nil before any.
func (d *dataPlane) infoPb() *pb.DataPlaneInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return agent.DataPlaneInfoOf(d.info)
}

// waitDataPlane asks the node's dnv_tgt for its info and checks it
// (checkDataPlane) until it is accepted, every tgtRetry; each refusal is
// kept as the reason the agent answers "starting" with and logged once per
// change. It returns early only when ctx ends.
func (s *CnAgentServer) waitDataPlane(ctx context.Context) (*tgt.TgtInfo, error) {
	last := ""
	for {
		info, err := s.checkDataPlane(ctx)
		if err == nil {
			return info, nil
		}
		if reason := err.Error(); reason != last {
			slog.WarnContext(ctx, msgDataPlaneRefused,
				slog.String("socket", s.tgt.SocketPath()),
				slog.String("reason", reason))
			last = reason
		}
		s.dp.refuse(err.Error())
		if serr := s.sleep(ctx, s.tgtRetry); serr != nil {
			return nil, fmt.Errorf("the agent stopped before dnv_tgt at %s "+
				"was accepted: %s", s.tgt.SocketPath(), last)
		}
	}
}

// msgDataPlaneRefused is the record of a dnv_tgt the agent does not accept.
const msgDataPlaneRefused = "cn agent data plane refused"

// checkDataPlane reads the node's dnv_tgt and accepts it or says why not
// (cnagent.md CN38) (agent.CheckDataPlane for the CN role): dnv_tgt_get_info
// answers an API version this agent was built for, an instance and a build
// this agent runs on (agent.BuildRefusal), and framework_get_config shows
// the CN role's settings (zero_on_allocate on, which refuses a DN-role
// dnv_tgt, bdev_auto_examine off, the bdev_nvme options, the duplicate-host
// policy restrict_per_listener, a TCP transport with the role's queue
// settings).
func (s *CnAgentServer) checkDataPlane(ctx context.Context) (*tgt.TgtInfo, error) {
	sock := s.tgt.SocketPath()
	info, refusal, err := agent.CheckDataPlane(ctx, s.tgt, agent.DataPlaneCn)
	switch {
	case err != nil:
		return nil, fmt.Errorf("dnv_tgt at %s does not answer: %v", sock, err)
	case refusal != "":
		return nil, fmt.Errorf("dnv_tgt at %s is refused: %s", sock, refusal)
	}
	return info, nil
}

// seeInstance (cnagent.md CN38) compares the instance a pass read with the
// accepted one: a different one is a restart of dnv_tgt while the agent runs.
// The agent checks the new process as at its start: an accepted one becomes
// the instance, every later stamp says the data plane restarted, and the
// instance is saved after the next complete converge; a refused one keeps the
// refusal, and the passes build nothing until a process is accepted. It
// reports whether the pass may go on.
func (s *CnAgentServer) seeInstance(ctx context.Context, info *tgt.TgtInfo) bool {
	inst, refusal := s.dp.current()
	if info == nil {
		return refusal == ""
	}
	if info.Instance == inst && refusal == "" {
		return true
	}
	return s.judgeDataPlane(ctx)
}

// judgeDataPlane checks the node's dnv_tgt again (checkDataPlane) and records
// the outcome: a refusal kept, logged once per change; an accepted process
// clears the refusal, and an instance other than the accepted one is a
// restart of the data plane (Startup.MarkRestarted), saved after the next
// complete converge. It reports whether the process is accepted.
func (s *CnAgentServer) judgeDataPlane(ctx context.Context) bool {
	inst, refusal := s.dp.current()
	checked, err := s.checkDataPlane(ctx)
	if err != nil {
		if err.Error() != refusal {
			slog.WarnContext(ctx, msgDataPlaneRefused,
				slog.String("socket", s.tgt.SocketPath()),
				slog.String("reason", err.Error()))
		}
		s.dp.refuse(err.Error())
		return false
	}
	if refusal != "" {
		slog.InfoContext(ctx, msgDataPlaneAccepted,
			slog.String("socket", s.tgt.SocketPath()),
			slog.String("instance", checked.Instance))
	}
	if checked.Instance != inst {
		slog.InfoContext(ctx, agent.MsgInstanceSeen,
			slog.Bool("restarted", true),
			slog.String("instance", checked.Instance))
		s.startup.MarkRestarted()
		s.dp.accept(checked, checked.Instance)
		return true
	}
	s.dp.accept(checked, "")
	return true
}

// refusedReply is the answer of a converge that found the node's dnv_tgt
// refused (pass.refused): the agent is starting, for reason.
func refusedReply(reason string) *pb.AgentReply {
	reply := agent.StartingReply()
	reply.Details = agent.CutAgentText(reply.GetDetails() + ": " + reason)
	return reply
}

// msgDataPlaneAccepted is the record of a dnv_tgt the agent accepts again
// after it refused one while it ran.
const msgDataPlaneAccepted = "cn agent data plane accepted"

// starting reports whether the agent answers its calls as one that starts
// (dnagent.md SH33; cnagent.md CN38): its startup pass runs, or it refuses
// its node's dnv_tgt, at its start or at any time after it.
func (s *CnAgentServer) starting() bool {
	if s.startup.Starting() {
		return true
	}
	_, refusal := s.dp.current()
	return refusal != ""
}

// startDataPlaneLoop starts the data-plane loop (cnagent.md CN38): every
// tgtRetry while the agent refuses its node's dnv_tgt, that process is
// judged again (judgeDataPlane), so that the agent answers its calls again
// once a process it accepts answers; the loop calls nothing while the
// process is accepted.
func (s *CnAgentServer) startDataPlaneLoop() {
	s.bg.start(bgDataPlane, s.rootCtx, func(ctx context.Context) {
		for {
			if s.sleep(ctx, s.tgtRetry) != nil {
				return
			}
			if _, refusal := s.dp.current(); refusal == "" {
				continue
			}
			s.judgeDataPlane(common.WithTraceId(ctx, common.NewTraceId()))
		}
	})
}

// keepInstance saves the accepted instance once a complete converge ran
// under it (tgt-cn), and only once.
func (s *CnAgentServer) keepInstance(ctx context.Context) {
	s.dp.mu.Lock()
	save := s.dp.toSave
	s.dp.toSave = ""
	s.dp.mu.Unlock()
	if save != "" {
		agent.KeepInstance(ctx, s.store, agent.StoreFileTgtCn, save)
	}
}

// startingReply is the AgentReply of a call the agent does not answer while
// it starts or refuses its dnv_tgt (starting), with the reason its start
// waits on the local store (waitSafetyFiles) or its dnv_tgt is refused, if
// there is one.
func (s *CnAgentServer) startingReply() *pb.AgentReply {
	reply := agent.StartingReply()
	s.mu.Lock()
	block := s.startBlock
	s.mu.Unlock()
	if block != "" {
		reply.Details = agent.CutAgentText(reply.GetDetails() + ": " + block)
		return reply
	}
	if _, refusal := s.dp.current(); refusal != "" {
		reply.Details = agent.CutAgentText(reply.GetDetails() + ": " + refusal)
	}
	return reply
}

// ---------------------------------------------------------------------------
// The fence watch and the store test
// ---------------------------------------------------------------------------

// startFenceWatch starts the fence watch (cnagent.md CN34): every
// fenceInterval a round (fenceRound), which takes each cntlr whose held
// request makes it the primary and whose pool's mirrors the round's screen
// shows lost at its term, and runs the watch of deposed.go on it under the
// node read lock and the cntlr's object lock, over a pass of its own whose
// probe is read once the lock is held: in the round the stop of every such
// cntlr (fenceStop), then the teardown of each (fenceEnd) in a background
// task of its own, so that a round waits for no teardown, unless behind a
// node writer that waits for one (fenceRound). A primary whose lease the
// screen shows held runs the gate watch instead (gatewatch.go, cnagent.md
// CN65) when the screen shows one of its gates due. A cntlr whose object
// lock a converge or its teardown task holds is passed over in that round:
// the converge reads its mirrors and its gates itself. A partitioned CN gets
// no call, so this loop is the only actor there.
func (s *CnAgentServer) startFenceWatch() {
	s.bg.start(bgFenceWatch, s.rootCtx, func(ctx context.Context) {
		for {
			if s.sleep(ctx, s.fenceInterval) != nil {
				return
			}
			s.fenceRound(ctx)
		}
	})
}

// bgFenceWatch, bgStoreTest and bgDataPlane name the three loops in bg;
// bgFenceTeardown followed by a cntlr's key names the task of the fence
// watch's teardown of that cntlr (fenceRound).
const (
	bgFenceWatch    = "fence-watch"
	bgFenceTeardown = "fence-teardown/"
	bgStoreTest     = "store-test"
	bgDataPlane     = "data-plane"
)

// fenceTeardownWidth is the most teardowns of the fence watch's tasks that
// run at once (fenceTeardownTask): a quarter of the cn agent's connections
// to dnv_tgt (TgtConns), half of what the converges' share leaves
// (cnagent.md CN64). A teardown's calls are not marked bulk, so that none
// waits behind the converges. Its steps make their calls one at a time, the
// slow ones among them (a leg detach whose disk node does not answer holds
// its connection for seconds); only its probe's listings, which are short,
// go at once. So the teardowns, however many, beside converges that hold
// their whole share, still leave connections free for a round's screen and
// stops and the node's reads.
const fenceTeardownWidth = TgtConns / 4

// fenceRound is one round of the fence watch, under the node read lock, in
// two phases over the cntlrs in key order. One probe of the node, read once
// a primary is found, screens every primary of the round with no lock of it
// held: a pool none of whose mirrors it lists lost at the held request's
// term (leaseLostAt) gets no stop, and is passed over unless the screen
// shows a gate of it due to the gate watch (gateWatchDue). The first phase
// (fenceStops) takes the object lock of each cntlr the screen names, when
// it is free, and judges the cntlr again on a probe read under its locks
// (fenceCntlr), since a converge of it may have rebuilt its stack under a
// higher term, with the same names, since the screen was read; a cntlr the
// judge deposes is stopped there: frozen, its listener inaccessible, its
// gates released. A primary the screen shows not lost, with a gate due,
// gets the gate watch's pass there instead (gateWatchCntlr, cnagent.md
// CN65), under its object lock, which it releases at once: its resumes and
// mode changes are made in the first phase, before the later cntlrs are
// screened, and never together with a stop. The second phase hands each
// stopped cntlr's teardown (fenceTeardown), whose leg detaches may last
// seconds each, to a background task of its own (fenceTeardownTask), in key
// order. So no pool's freeze waits for another
// pool's teardown, and the round never waits for a teardown: the next round
// starts on time, and stops a pool whose lease was lost after this round's
// screen while the teardowns of this round go on. At most
// fenceTeardownWidth teardowns run at once, so that, however many pools the
// node serves, their leg detaches leave connections to dnv_tgt free for the
// rounds' calls beside the converges' share. A round's calls and its
// teardowns are not marked bulk: none waits behind the converges.
//
// One wait of a round for the teardowns stays, and no round can avoid it: a
// node writer (SyncupCn) waits for the read holds of the teardown tasks that
// run, and a round that comes while it waits waits behind it, since a
// sync.RWMutex makes a new read lock wait while a writer waits; that round
// starts once those teardowns and the writer have ended.
//
// A stopped cntlr's lock is held until its own teardown ends, and released
// then, by its task. Its teardown works on the objects its pass's probe
// listed under the lock, which hold only while no converge of the cntlr
// comes between its stop and its teardown. A later round passes over a
// cntlr whose teardown task runs, since its lock is held. A cntlr the judge
// leaves alone is released at once. The round never waits for a cntlr's
// lock. When a cntlr's teardown cannot go to a task (a node writer waits,
// the agent ends, or the cntlr's last teardown task has not yet left the
// set) the round runs it itself and releases the cntlr's lock then; the
// cntlrs after it in the round wait for it. A round whose ctx ends takes no
// cntlr more, tears down no stack more, hands none to a task, and releases
// every lock it took; a stopped cntlr left so keeps its term deposed and
// its term file saying the term served, and its next converge tears the
// rest of its stack down (the term step's old stack).
func (s *CnAgentServer) fenceRound(ctx context.Context) {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	ctx = common.WithTraceId(ctx, common.NewTraceId())
	for _, f := range s.fenceStops(ctx) {
		switch {
		case ctx.Err() != nil:
		case s.fenceTeardownTask(ctx, f):
			continue
		default:
			s.fenceTeardown(ctx, f)
		}
		f.lock.Unlock()
	}
}

// fenceTeardownTask hands the teardown of f (fenceTeardown) to a background
// task of its own, named bgFenceTeardown and the cntlr's key, under a ctx of
// the process's ctx with the round's trace id (passCtx, not marked bulk), so
// that the agent's end cancels it. It reports whether it did; the caller, a
// round under the node read lock and f's object lock, runs the teardown
// itself when it did not.
//
// The task holds f's object lock, which the round took, and a read hold of
// the node lock of its own, which the round takes for it beside its own
// with TryRLock. It waits, holding both, for a place among the teardowns
// that may run at once (fenceTeardowns, fenceTeardownWidth), runs the
// teardown, and releases the place and both locks when the teardown ends;
// it runs none when its ctx ends first, as a round does. Neither lock is
// tied to the goroutine that locked it: Go lets one goroutine lock a
// sync.Mutex or a sync.RWMutex and another unlock it, which the handover
// relies on. The task never takes the node lock itself: a converge of the
// cntlr holds the node read lock and waits for the object lock the task
// holds, and a node writer (SyncupCn) that waits behind that converge makes
// a new read lock wait too, which would deadlock the task. TryRLock never
// waits: it fails while a writer waits, and the handover with it. So does
// the handover when the set of background tasks refuses the task: it is
// closed at the agent's end, or the name is still that of the cntlr's last
// teardown task, which has released its locks but not yet left the set. A
// teardown the round runs itself takes no place: the round runs nothing
// beside it.
func (s *CnAgentServer) fenceTeardownTask(ctx context.Context,
	f *fencedCntlr) bool {
	node := s.locks.Node()
	if !node.TryRLock() {
		return false
	}
	if !s.bg.start(bgFenceTeardown+f.p.key, s.passCtx(ctx),
		func(tctx context.Context) {
			defer node.RUnlock()
			defer f.lock.Unlock()
			select {
			case s.fenceTeardowns <- struct{}{}:
			case <-tctx.Done():
				return
			}
			defer func() { <-s.fenceTeardowns }()
			if tctx.Err() == nil {
				s.fenceTeardown(tctx, f)
			}
		}) {
		node.RUnlock()
		return false
	}
	return true
}

// fencedCntlr is a cntlr the first phase of a fence watch round stopped
// (fenceCntlr), for its second phase (fenceTeardown): its pass, the pool's
// objects the pass's probe listed and the mirrors it found lost
// (pass.fenceStop), when its stop ended on the server's clock, and the
// cntlr's object lock, which the round holds until it hands it to the
// cntlr's teardown task (fenceTeardownTask) or releases it.
type fencedCntlr struct {
	p       *pass
	o       poolObjects
	bad     []string
	stopped time.Time
	lock    *sync.Mutex
}

// fenceStops is the first phase of a fence watch round (fenceRound): the
// screen, then each cntlr it names judged and, when deposed, stopped
// (fenceCntlr), in key order. A primary the screen shows not lost runs the
// gate watch there when the screen shows a gate of it due (gateWatchDue,
// gateWatchCntlr), under its object lock, which it releases at once: never
// both for one cntlr in a round. It returns the cntlrs it stopped, in that
// order, each with its object lock held; it holds no other lock.
func (s *CnAgentServer) fenceStops(ctx context.Context) []*fencedCntlr {
	var screen *Probe
	var out []*fencedCntlr
	for _, key := range s.allCntlrKeys() {
		if ctx.Err() != nil {
			break
		}
		st := s.getCntlr(key)
		if st == nil || !st.req.Load().GetCntlr().GetPrimary() {
			continue
		}
		if screen == nil {
			screen = NewProbe(ctx, s.tgt)
		}
		if !screen.ok() {
			break
		}
		req := st.req.Load()
		names, err := poolMirrorNames(screen, req)
		if err != nil {
			continue
		}
		lost := len(leaseLostAt(screen, names, req.GetTerm())) > 0
		if !lost && !s.gateWatchDue(screen, key, st, req, names) {
			continue
		}
		lock := s.locks.Obj(key)
		if !lock.TryLock() {
			continue
		}
		if !lost {
			if s.getCntlr(key) == st && ctx.Err() == nil {
				s.gateWatchCntlr(ctx, key, st)
			}
			lock.Unlock()
			continue
		}
		var f *fencedCntlr
		if s.getCntlr(key) == st && ctx.Err() == nil {
			f = s.fenceCntlr(ctx, key, st)
		}
		if f == nil {
			lock.Unlock()
			continue
		}
		f.lock = lock
		out = append(out, f)
	}
	return out
}

// fenceCntlr is the first phase of the fence watch of one cntlr, under the
// node read lock and its object lock: a pass of its own, its probe read
// under the locks, judges the cntlr and stops it when it deposes it
// (pass.fenceStop). It returns the cntlr for the second phase
// (fenceTeardown), its lock not set, nil when the watch did not act.
func (s *CnAgentServer) fenceCntlr(ctx context.Context, key string,
	st *cntlrState) *fencedCntlr {
	p := s.newPass(ctx, key, st)
	if !p.probe.ok() || p.refused != "" || p.refusal() != "" || p.lost {
		return nil
	}
	o, bad := p.fenceStop()
	if len(bad) == 0 {
		return nil
	}
	return &fencedCntlr{p: p, o: o, bad: bad, stopped: s.now()}
}

// fenceTeardown is the second phase of the fence watch of a cntlr
// fenceCntlr stopped, under the same locks, in its teardown task or in the
// round (fenceRound), on ctx, which its pass's calls move to (moveTo): the
// rest of its deposed teardown (pass.fenceEnd), its pass's polls bound as
// if it followed the stop at once (resumePolls), since the round's work on
// other cntlrs in between, and its task's wait for its place, are not the
// pass's; then the pass's rows and verdict are the cntlr's observation, as
// a converge's are, so that the next check round reports the deposition.
func (s *CnAgentServer) fenceTeardown(ctx context.Context, f *fencedCntlr) {
	p := f.p
	p.moveTo(ctx)
	p.resumePolls(f.stopped)
	p.fenceEnd(f.o, f.bad)
	info := p.finish()
	p.st.noteInfo(info, p.failedKeys(), p.waits)
	s.storeCntlrObs(ctx, p.st, p.req.GetRevision(), info, p.sweep.Reply())
}

// startStoreTest starts the store test loop (cnagent.md CN2; dnagent.md SH35):
// every storeTestInterval one write of a probe file (agent.Store.Test), at the
// path of the first held CN by key, since one local store serves every CN of
// the agent; an agent that holds no CN tests nothing. A store disk that fills
// thus marks the node before a save is needed. Each test runs under a trace id
// of its own; one cut off by the agent's end says nothing of the disk.
func (s *CnAgentServer) startStoreTest() {
	s.bg.start(bgStoreTest, s.rootCtx, func(ctx context.Context) {
		for {
			if s.sleep(ctx, s.storeTestInterval) != nil {
				return
			}
			s.testStore(ctx)
		}
	})
}

// testStore is one test of the store test loop.
func (s *CnAgentServer) testStore(ctx context.Context) {
	for _, key := range s.cnKeys() {
		st := s.getCn(key)
		if st == nil {
			continue
		}
		req := st.req.Load()
		path := s.nf.LocalCnProbePath(req.GetClusterId(), req.GetCnId())
		tctx := common.WithTraceId(ctx, common.NewTraceId())
		err := s.store.Test(tctx, path, common.DnStoreTestSize)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			slog.InfoContext(tctx, agent.MsgStoreTestFailed,
				slog.String("path", path), slog.String("error", err.Error()))
		default:
			slog.ErrorContext(tctx, agent.MsgStoreTestFailed,
				slog.String("path", path), slog.String("error", err.Error()))
		}
		return
	}
}
