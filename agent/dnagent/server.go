// Package dnagent implements the dn policy of
// dnagent.md, The dn role — package `dnagent`: the
// DiskNodeAgent service — which disk-metadata records, dm tables and nvmet
// objects a disk node builds, and when. All mechanism (bootstrap, local store, revision gate,
// locks, ResInfo tracking, OS wrappers, bitmap store) comes from package
// agent; this package never touches the OS directly.
package dnagent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// DnAgentServer serves DiskNodeAgent for one disk node.
type DnAgentServer struct {
	pb.UnimplementedDiskNodeAgentServer

	// oc is the process's single OsClient, kept for the one read no wrapper
	// owns: the host name GetDnSize reports (SH34).
	oc    common.OsClient
	nf    *common.NameFmt
	store *agent.Store
	meta  *DiskMeta
	dm    *agent.Dm
	nvmet *agent.Nvmet
	host  *agent.NvmeHost
	locks *agent.LockSet

	disk string
	port agent.PortConf

	// diskNo is the disk's "major:minor" once a read of it answered
	// (diskDevNo); guarded by mu. The disk the agent was started with never
	// changes, so neither does its number while the agent runs.
	diskNo string

	// fenceWait is the src-cutover grace window of architecture.md, Migration,
	// src step 2 (common.SuspendSeconds).
	// It is a field rather than a constant so tests can shorten it; nothing
	// else ever changes it.
	fenceWait time.Duration

	// zeroRetryInterval paces the DN9 background zeroing loop's retries
	// (common.DnZeroRetryInterval). Field rather than constant for the same
	// reason as fenceWait: no unit test can wait out the production value.
	zeroRetryInterval time.Duration

	// storeTestInterval paces the store test loop (startStoreTest,
	// common.DnStoreTestInterval). A field for the same reason as fenceWait.
	storeTestInterval time.Duration
	// storeTestStop ends the store test loop: nil until the loop starts,
	// closed by the join (WaitBackground), under mu.
	storeTestStop chan struct{}

	// zeroBatchMax and zeroBatchMin bound a side's DN9 zeroing batch: its
	// first size and the ceiling a success doubles it back to
	// (common.DnZeroBatchMaxBytes), and the floor a kill halves it down to
	// (common.DnZeroBatchMinBytes). Fields for the same reason as
	// zeroRetryInterval: a unit-test side is a few MiB, which the production
	// first batch would zero in one command, hiding every multi-batch path.
	zeroBatchMax uint64
	zeroBatchMin uint64

	// zeroSlots holds one token per zeroing batch in flight, so at most
	// common.DnZeroConcurrency of them run at once on this agent however many
	// of its sides are zeroing (DN9).
	zeroSlots chan struct{}

	// now and sleep are the clock seams, real by default: DN6's orphan age
	// gate compares a subsystem directory's mtime with now, and DN13's
	// in-pass retry of the connect to the migration source export and its
	// wait for the source's namespace pace themselves through both
	// (agent.WaitBudget). Fields for the same reason as fenceWait: a unit
	// test runs them on a fake clock; nothing else changes them.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	// bg tracks every background goroutine that owns a child process, so
	// agent.Serve can join them after its stop and no orphan
	// `blkdiscard --zeroout` ever outlives the agent (DN9, SH27). A task
	// enrolls under mu (enrollLocked), and only while bgClosed is unset.
	bg sync.WaitGroup
	// bgClosed is set under mu when the join begins (WaitBackground) and
	// never cleared: from then on no task enrolls in bg and no DN12 fence
	// timer is armed (bgClosedLocked).
	bgClosed bool

	// mu guards the in-memory mirrors of the local store below: which DNs
	// and sides this agent holds. The request each of them holds is an
	// atomic pointer of its own (dnState.req, sideState.req). It also guards
	// bgClosed, each side's zeroing and fence fields, each DN's and
	// side's observation slot (obs) and marks, so a task's start and the
	// join's mark are ordered by it, and so are a round's start of a read
	// and a syncup's mark and its cancel of that read (SH30). It is a leaf
	// lock: never held across an OS call.
	mu    sync.Mutex
	dns   map[string]*dnState
	sides map[string]*sideState
	// sideFloors are, by side key, the revisions of the side files the
	// startup pass decoded and skipped with their DN (DN2): a SyncupSide of
	// such a side must reach its floor while the agent holds no request of
	// it, and the first one accepted ends the floor (DN8). Guarded by mu.
	sideFloors map[string]sideFloorOf

	// marks records the converges in flight, keyed by the DN and side keys,
	// and the SyncupDn calls in flight that carry a request newer than the
	// DN's held one, or for a DN the agent does not hold (SH30): a check
	// round starts no read while its object's or the node's mark stands, and
	// a reply reports the earliest start among its object's marks. Guarded
	// by mu.
	marks *agent.ConvergeMarks

	// roundReads lets a check round start the background read of its object
	// (SH29). NewDnAgentServer sets it and nothing else in production
	// changes it; it is a field so that a unit test can keep rounds from
	// starting reads of their own, which would race the test's own steps,
	// and call refreshDn and refreshSide itself instead.
	roundReads bool
	// reads counts the background reads check rounds started that have not
	// ended, so a unit test can join them. Production joins them through bg,
	// in which each read is enrolled too (SH27).
	reads sync.WaitGroup

	// rootCtx is the process lifetime ctx, captured by Prepare before the
	// gRPC listener opens, or at Reconcile when nothing prepared the server
	// (a test); the DN9 zeroing loops, the background reads and the DN12
	// fence timer's converge hang off it so shutdown stops them. rootSet
	// says Prepare set it.
	rootCtx context.Context
	rootSet bool
	// startup is the agent's startup state (SH33), and bootId the kernel's
	// boot id Prepare read, which the startup pass saves as it ends.
	startup agent.Startup
	bootId  string
}

// WaitBackground joins the dn background goroutines enrolled in bg — the DN9
// zeroing loops, the store test loop (DN18), which it stops, and the
// background reads check rounds start (SH29) — after it stops every armed DN12
// fence timer (SH27). It first marks the server closed (bgClosed) under mu,
// the lock every enrollment and every arming takes, so a task either enrolled
// before the join began and is waited for, or is refused, and no timer is
// armed once it has begun. The mark is never cleared: a joined server starts
// no background work again. A fence callback already running is the
// deliberate carve-out: it is not enrolled and not waited for, and its
// converge runs on rootCtx, which a signal cancels as the graceful stop starts
// and agent.Serve cancels on an error return, so it starts no command and no
// task. cmd/dnv-agent passes it to agent.Serve, which calls it once its stop
// has ended every RPC, drained or cut past the stop's grace with its handler
// returned, with rootCtx cancelled either way (SH27).
func (s *DnAgentServer) WaitBackground() {
	s.mu.Lock()
	s.bgClosed = true
	if s.storeTestStop != nil {
		close(s.storeTestStop)
		s.storeTestStop = nil
	}
	var timers []*time.Timer
	for _, st := range s.sides {
		if st.fenceTimer != nil {
			timers = append(timers, st.fenceTimer)
			st.fenceTimer = nil
		}
	}
	s.mu.Unlock()
	for _, timer := range timers {
		timer.Stop()
	}
	s.bg.Wait()
}

// bgClosedLocked reports whether no background work may start: the join has
// begun (bgClosed), or rootCtx is done and a task would only end. The caller
// holds mu, the lock the join marks the server closed under, and enrolls a
// task in bg (enrollLocked), or arms a fence timer, before it lets go of it
// (SH27).
func (s *DnAgentServer) bgClosedLocked() bool {
	return s.bgClosed || s.rootCtx.Err() != nil
}

// enrollLocked enrolls one background task in bg, the only way a task
// enrolls. The caller holds mu and has found the server open under it
// (bgClosedLocked); the join marks the server closed under mu before its
// bg.Wait, so the task is enrolled before that mark, and waited for, and no
// bg.Add can follow the Wait (SH27).
func (s *DnAgentServer) enrollLocked() {
	bgEnrolling(&s.mu)
	s.bg.Add(1)
}

// bgEnrolling runs at every enrollment in bg, given the lock the enrolling
// call must hold, and does nothing in production. It is the seam a test
// checks that lock through: an enrollment made after its start let go of mu
// goes wrong only when the join lands between the two, which the race
// detector sees only when it happens.
var bgEnrolling = func(*sync.Mutex) {}

// dnState is one synced DN: its last accepted request as this process holds it
// (SH8) — a SyncupDn stores it once it has passed the revision and conf gates
// and its save has succeeded (SH5), before its converge runs — plus the
// ResInfo history of its node-level resources and its latest observation.
type dnState struct {
	// req is replaced only under the node write lock (SyncupDn), which
	// orders it against every converge and read, since each holds the node
	// lock. It is an atomic pointer all the same, like a side's, so that no
	// load of it depends on which lock its caller happens to hold. A check
	// round and GetDnInfo never load it: they answer the revision of the
	// observation (SH28).
	req     atomic.Pointer[pb.SyncupDnRequest]
	tracker *agent.ResTracker
	// obs is the DN's latest observation and its running background read
	// (SH28, SH29), under s.mu.
	obs agent.ObsSlot[*pb.DnInfo]
}

func newDnState(req *pb.SyncupDnRequest) *dnState {
	st := &dnState{tracker: agent.NewResTracker()}
	st.req.Store(req)
	return st
}

// sideState is one synced side. chunks mirrors the migr-bm-* files this
// process loaded at startup or received since, which stay the source of
// truth for the applied set (SH21); a side rebuilt after DN2's reload skipped
// its files starts empty over them until the worker pushes them again.
type sideState struct {
	// req is the side's current request. Its SyncupSide replaces it under
	// the node read lock and this side's object lock, and passes that do
	// not hold that object lock read it: another side's converge or read,
	// and a read of the DN, read every held side's request — for the
	// claims and for the sides this node may host — under the node read
	// lock, which the replacement shares. So it is an atomic pointer, and
	// each of them loads a whole request, the old one or the new one.
	// Nothing else a SyncupSide changes is read that way: the chunk set and
	// the tracker stay under this side's object lock, and the zeroing and
	// fence fields and the observation under s.mu.
	req     atomic.Pointer[pb.SyncupSideRequest]
	tracker *agent.ResTracker
	chunks  *agent.ChunkSet
	// obs is the side's latest observation and its running background read
	// (SH28, SH29), under s.mu.
	obs agent.ObsSlot[*pb.SideInfo]
	// chunkMigrId identifies the migration the chunks belong to, so chunks
	// left over from an earlier migration are never applied to a new one.
	chunkMigrId uint64
	// zeroing/zeroCancel/zeroDone drive the DN9 background side-zeroing
	// goroutine. zeroDone is closed by the goroutine on exit, which is what
	// makes cancel-and-wait possible before the side device is removed — its
	// `blkdiscard --zeroout` child holds that device open.
	zeroing    bool
	zeroCancel context.CancelFunc
	zeroDone   chan struct{}
	// zeroErr is the last failed batch's error, published for side_dev_info
	// exactly the way a cn legProber publishes its outcome (CN11). It is
	// cleared by the next successful batch (DN9).
	zeroErr error

	// fenceAt is when this side's per-CN dm-linears were suspended for the
	// src cutover (architecture.md, Migration, src step 2); zero when no fence
	// is in progress. fenceTimer
	// re-runs the converge at the end of the window so the RPC never waits
	// for it. Both are in-memory only: after a restart a suspended linear
	// has no recorded start, and DN12 treats a side in which the restart
	// finds one as "the window is over" rather than starting a second one (a
	// restart whose probes of the side's linears all went unanswered finds
	// none, and one that ends up holding no state for the side keeps
	// nothing of what it found: DN12 rule 1's known limit) — the whole point
	// of the bound is that no dnv device stays suspended indefinitely.
	fenceAt    time.Time
	fenceTimer *time.Timer
	// fenceRestarted marks a side reloaded from the local store whose per-CN
	// linears this process found suspended: they are debris from the previous
	// one, and are retired at once rather than starting a second window. It is
	// set only for those sides — a blanket flag would silently skip the first
	// real cutover window after any restart (adoptFence).
	fenceRestarted bool
	// fenceEnded marks a window a level with no export layer ended early
	// (endFence): over, as an adopted one is, until the source role ends, so
	// no later converge of this process opens it again over linears phase 2
	// has already retired. A restart forgets it (DN12's known limit).
	fenceEnded bool
	// synced says this process accepted a SyncupSide for the side, whose
	// request is then the worker's own. Until then the side's own sweep
	// removes nothing, and the side proves nothing of its pool's migrations
	// (knownSides) (DN2): a side loaded from its file at the start converges
	// it, and its sweep, there and in the fence timer's converge, runs the
	// side's transitions and P0 and names the rest, removing no device and
	// freeing no record, as the file may be older than the node.
	synced atomic.Bool
}

// NewDnAgentServer builds the dn role server. oc is the process's single
// OsClient, localStore the --local-store prefix (the same one nf was built
// with), disk the --disk device, trConf the transport of this agent's nvmet
// port, portId the --nvmet-port-id it converges (common.NvmetPortId
// unless the flag says otherwise) and qidMax the --nvmet-qid-max IO queue
// cap of the subsystems it links (dnagent.md SH32; 0 writes none).
func NewDnAgentServer(
	oc common.OsClient,
	nf *common.NameFmt,
	localStore string,
	disk string,
	trConf *pb.NvmeTrConf,
	portId int,
	qidMax int,
) *DnAgentServer {
	return &DnAgentServer{
		oc:                oc,
		nf:                nf,
		store:             agent.NewStore(oc, localStore),
		meta:              NewDiskMeta(oc, disk),
		dm:                agent.NewDm(oc),
		nvmet:             agent.NewNvmet(oc),
		host:              agent.NewNvmeHost(oc),
		locks:             agent.NewLockSet(),
		disk:              disk,
		fenceWait:         common.SuspendSeconds * time.Second,
		zeroRetryInterval: common.DnZeroRetryInterval * time.Second,
		storeTestInterval: common.DnStoreTestInterval,
		zeroBatchMax:      common.DnZeroBatchMaxBytes,
		zeroBatchMin:      common.DnZeroBatchMinBytes,
		zeroSlots:         make(chan struct{}, common.DnZeroConcurrency),
		now:               time.Now,
		sleep:             agent.SleepCtx,
		marks:             agent.NewConvergeMarks(),
		roundReads:        true,
		port: agent.PortConf{
			PortId:  portId,
			TrType:  trConf.GetTrType(),
			AdrFam:  trConf.GetAdrFam(),
			TrAddr:  trConf.GetTrAddr(),
			TrSvcId: trConf.GetTrSvcId(),
			QidMax:  qidMax,
		},
		dns:        make(map[string]*dnState),
		sides:      make(map[string]*sideState),
		sideFloors: make(map[string]sideFloorOf),
		rootCtx:    context.Background(),
	}
}

// ---------------------------------------------------------------------------
// Object keys and state lookup
// ---------------------------------------------------------------------------

func dnKey(clusterId, dnId uint64) string {
	return fmt.Sprintf("%016x-%016x", clusterId, dnId)
}

// sideKey is the DN1 object key: (cluster_id, dn_id, sp_id, side_id).
func sideKey(clusterId, dnId, spId, sideId uint64) string {
	return fmt.Sprintf(
		"%016x-%016x-%016x-%016x", clusterId, dnId, spId, sideId)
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

func (s *DnAgentServer) putDn(key string, st *dnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dns[key] = st
}

func (s *DnAgentServer) putSide(key string, st *sideState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sides[key] = st
}

// sideFloor is the revision a SyncupSide for the side key must reach while
// the process does not hold the side: the revision of its side file that the
// startup pass decoded and skipped with its DN (sideFloors; DN2, DN8), zero
// for any other.
func (s *DnAgentServer) sideFloor(key string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sideFloors[key].revision
}

// sideFloorOf is one side's floor: the side's ids, as knownSides keys a
// side, and the revision of its skipped side file.
type sideFloorOf struct {
	spId     uint64
	sideId   uint64
	revision uint64
}

// setSideFloor raises the floor of the side key, the side sideId of sp spId,
// to revision (DN2).
func (s *DnAgentServer) setSideFloor(
	key string, spId uint64, sideId uint64, revision uint64,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.sideFloors[key]; !ok || revision > cur.revision {
		s.sideFloors[key] = sideFloorOf{spId: spId, sideId: sideId,
			revision: revision}
	}
}

// dropSideFloor ends the floor of the side key once a request of it is
// accepted, which the held request's revision gates from then on (DN8).
func (s *DnAgentServer) dropSideFloor(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sideFloors, key)
}

// dropSide forgets a side's state, the one place a state leaves the maps. It
// cancels the side's running read in the same hold of s.mu, and waits for
// nothing (SH30): the read may be parked on the node lock the dropper holds,
// and once it gets it, it finds the side gone and ends.
func (s *DnAgentServer) dropSide(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.sides[key]; st != nil {
		st.obs.CancelReadLocked()
	}
	delete(s.sides, key)
}

// sideKeysOf lists the sides currently belonging to one DN.
func (s *DnAgentServer) sideKeysOf(clusterId, dnId uint64) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for key, st := range s.sides {
		req := st.req.Load()
		if req.GetClusterId() == clusterId && req.GetDnId() == dnId {
			keys = append(keys, key)
		}
	}
	return keys
}

// ---------------------------------------------------------------------------
// RPC entry points — locking per DN1, the work in the syncup_*/check/probe
// files.
// ---------------------------------------------------------------------------

// GetDnSize returns the byte size of the --disk device's **data area** — the
// raw size minus DnDataOffset, the fixed [D13] prefix the header, the two
// volume-table slots and the clone-metadata area occupy. The CP divides this
// by extent_size to get total_ext_cnt (architecture.md, Size → extents), so
// there is no further subtraction anywhere. A disk whose logical block size
// is not DnLogicalBlockSize is refused, the error naming the size and the
// fix (readDisk), so no disk node is ever registered on one. It has no
// AgentReply, so failure travels in the gRPC status (architecture.md, Common
// agent rules); dn_id is for logging only, and the call takes no lock and
// touches no store (DN3). The reply also carries the machine's host name,
// read on every call (SH34); a failed read leaves it empty and fails nothing.
func (s *DnAgentServer) GetDnSize(
	ctx context.Context,
	req *pb.GetDnSizeRequest,
) (*pb.GetDnSizeReply, error) {
	disk := s.readDisk(ctx)
	if disk.err != nil {
		return nil, status.Error(codes.Internal, disk.err.Error())
	}
	if disk.size <= common.DnDataOffset {
		return nil, status.Errorf(codes.Internal,
			"disk too small: %d <= %d", disk.size, common.DnDataOffset)
	}
	return &pb.GetDnSizeReply{
		Size:     disk.size - common.DnDataOffset,
		HostName: agent.HostName(ctx, s.oc),
	}, nil
}

// diskRead is what one read of the --disk device found (readDisk).
type diskRead struct {
	// size is the device's byte size, 0 when its read did not answer.
	size uint64
	// err is the disk row's error (DN18) and GetDnSize's: a read that did
	// not answer, or a logical block size other than DnLogicalBlockSize
	// (DN3); nil when neither.
	err error
	// formatErr is nil only when the logical block size read answered
	// DnLogicalBlockSize, the one case in which DN5 may format a blank disk;
	// otherwise it is the refusal of the size, or the read's error.
	formatErr error
}

// readDisk reads the --disk device's byte size and logical block size
// (Dm.DiskSizes, SH17) and judges the block size by DN3's rule. GetDnSize,
// the DN converge and the DN's read all read the disk through this one
// function, so the disk row of a converge and of a read carry one text.
func (s *DnAgentServer) readDisk(ctx context.Context) diskRead {
	sizes, err := s.dm.DiskSizes(ctx, s.disk)
	read := diskRead{size: sizes.Bytes, err: err}
	switch block := sizes.LogicalBlock; {
	case block == 0:
		// DiskSizes leaves the size 0 only with an error that names the
		// read that failed.
		read.formatErr = fmt.Errorf("logical block size not read: %w", err)
	case block != common.DnLogicalBlockSize:
		read.formatErr = fmt.Errorf("disk %s has a logical block size of "+
			"%d bytes, not %d: use nvme format, or a loop device set up "+
			"by losetup without -b and without --direct-io, or with -b %d",
			s.disk, block, common.DnLogicalBlockSize,
			common.DnLogicalBlockSize)
		read.err = errors.Join(err, read.formatErr)
	}
	return read
}

// SyncupDn marks its converge as it arrives, before it waits for the node
// write lock (SH30). A request newer than the DN's held one, or for a DN the
// agent does not hold, marks the node too and cancels every read of the
// agent: each read holds the node read lock that lock waits for, and the
// node's mark keeps a round from starting a new one until the syncup ends.
// A re-send at the held revision, which a leftover brings every round,
// cancels the DN's read alone and waits for the side reads in flight, so it
// keeps no side's read from ending. A request DN4's gates refuse against the
// held request marks nothing and cancels nothing, so a request the worker
// re-sends every round keeps no read from ending; the gates refuse it under
// the write lock. While the store's latest save failed, a request the gates
// admit marks the DN alone and cancels nothing, since a request refused for
// a failed save (SH5) comes back every round as well (beginDnSyncup).
func (s *DnAgentServer) SyncupDn(
	ctx context.Context,
	req *pb.SyncupDnRequest,
) (*pb.SyncupDnReply, error) {
	if s.startup.Starting() {
		// SH33: refused, not applied, while the pass runs.
		return &pb.SyncupDnReply{
			AgentReply: agent.StartingReply(),
			ObsStamp:   s.startingStamp(),
		}, nil
	}
	key := dnKey(req.GetClusterId(), req.GetDnId())
	if end := s.beginDnSyncup(key, req); end != nil {
		defer end()
	}
	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()
	return s.syncupDn(ctx, req), nil
}

// SyncupSide marks its converge as it arrives and cancels the side's running
// read before it takes any lock (SH30); the mark ends once the call has,
// refusals included — save a request DN8's gates refuse against the side's
// held request, which marks nothing and cancels nothing, so a refused
// request the worker re-sends every round keeps no read from ending; the
// gates refuse it under the object lock, which waits for the side's read.
// While the store's latest save failed, a request the gates admit marks the
// side and cancels nothing, since a request refused for a failed save (SH5)
// comes back every round as well, and its object lock waits for the side's
// read (beginSideSyncup).
//
// It takes the side's object lock only for a side this process holds
// or a request DN8's gates admit: a request they refuse for a side it does
// not hold is answered under the node read lock alone, so it leaves no lock
// entry behind (dnagent.md, Concurrency — `locks.go`). The DN request the
// gates read cannot change under that lock, and syncupSide runs every gate
// again under the object lock. A request the gates admit whose save then
// fails, for a side the process does not hold, leaves the entry it
// created: the request sent again reuses it, and the DN6 pointer diff
// drops it once the side's pointer leaves the DN's list (dropRemovedSides).
func (s *DnAgentServer) SyncupSide(
	ctx context.Context,
	req *pb.SyncupSideRequest,
) (*pb.SyncupSideReply, error) {
	if s.startup.Starting() {
		// SH33: refused, not applied, while the pass runs.
		return &pb.SyncupSideReply{
			AgentReply: agent.StartingReply(),
			ObsStamp:   s.startingStamp(),
		}, nil
	}
	key := sideKey(req.GetClusterId(), req.GetDnId(),
		req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
	if s.beginSideSyncup(key, req) {
		defer s.endConverge(key)
	}
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	if s.getSide(key) == nil {
		if reply, _ := s.gateSide(ctx, req, s.sideFloor(key)); reply != nil {
			return reply, nil
		}
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	return s.syncupSide(ctx, key, req), nil
}

// PushMigrBitmap refuses a push for a side this process does not hold under
// the node read lock alone, so the refusal leaves no lock entry behind
// (dnagent.md, Concurrency — `locks.go`); pushMigrBitmap checks the side
// again under its object lock. It cancels no read: it waits for one as it
// waits for a converge (SH30).
func (s *DnAgentServer) PushMigrBitmap(
	ctx context.Context,
	req *pb.PushMigrBitmapRequest,
) (*pb.PushMigrBitmapReply, error) {
	if s.startup.Starting() {
		// SH33: refused, not applied, while the pass runs.
		return &pb.PushMigrBitmapReply{AgentReply: agent.StartingReply()}, nil
	}
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	key := sideKey(req.GetClusterId(), req.GetDnId(),
		req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
	if s.getSide(key) == nil {
		return &pb.PushMigrBitmapReply{
			AgentReply: agent.UnknownObjectReply(
				"unknown side %s", sidePointerText(req.GetSidePointer())),
		}, nil
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	return s.pushMigrBitmap(ctx, key, req), nil
}

// GetDnInfo answers from the DN's latest observation, as a check round does,
// and takes no lock, reads nothing of the node and starts no read (SH28),
// but for the disk's counters a request with read_io_stats asks for (DN16).
func (s *DnAgentServer) GetDnInfo(
	ctx context.Context,
	req *pb.GetDnInfoRequest,
) (*pb.GetDnInfoReply, error) {
	key := dnKey(req.GetClusterId(), req.GetDnId())
	s.mu.Lock()
	st := s.dns[key]
	if s.startup.Starting() {
		s.mu.Unlock()
		return &pb.GetDnInfoReply{
			AgentReply: agent.StartingReply(),
			ObsStamp:   s.startingStamp(),
		}, nil
	}
	if st == nil {
		s.mu.Unlock()
		return &pb.GetDnInfoReply{
			AgentReply: agent.UnknownObjectReply(
				"unknown dn %d", req.GetDnId()),
			ObsStamp: s.startup.Stamped(noObsStamp[*pb.DnInfo](s.now())),
		}, nil
	}
	obs := st.obs.LatestLocked()
	since := s.marks.SinceLocked(key)
	s.mu.Unlock()
	reply := &pb.GetDnInfoReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		DnInfo:     obs.Info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), since)),
	}
	// DN16's one exception: the flagged call, which only InspectDiskNode
	// makes, reads the disk's counters at the call, after the answer above
	// is taken and holding no lock of the hierarchy (Dm.DevIoStats).
	if req.GetReadIoStats() {
		reply.DiskIoStats = s.dm.DevIoStats(ctx, s.disk)
	}
	return reply, nil
}

// GetSideInfo answers from the side's latest observation, as a check round
// does, and takes no lock, reads nothing of the node and starts no read
// (SH28). A side the agent does not hold gets no lock entry from it.
func (s *DnAgentServer) GetSideInfo(
	ctx context.Context,
	req *pb.GetSideInfoRequest,
) (*pb.GetSideInfoReply, error) {
	key := sideKey(req.GetClusterId(), req.GetDnId(),
		req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
	s.mu.Lock()
	st := s.sides[key]
	if s.startup.Starting() {
		s.mu.Unlock()
		return &pb.GetSideInfoReply{
			AgentReply: agent.StartingReply(),
			ObsStamp:   s.startingStamp(),
		}, nil
	}
	if st == nil {
		s.mu.Unlock()
		return &pb.GetSideInfoReply{
			AgentReply: agent.UnknownObjectReply(
				"unknown side %s", sidePointerText(req.GetSidePointer())),
			ObsStamp: s.startup.Stamped(noObsStamp[*pb.SideInfo](s.now())),
		}, nil
	}
	obs := st.obs.LatestLocked()
	since := s.marks.SinceLocked(key)
	s.mu.Unlock()
	return &pb.GetSideInfoReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		SideInfo:   obs.Info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), since)),
	}, nil
}

func sidePointerText(ptr *pb.SidePointer) string {
	return fmt.Sprintf("(sp %d, leg %d, side %d)",
		ptr.GetSpId(), ptr.GetLegId(), ptr.GetSideId())
}
