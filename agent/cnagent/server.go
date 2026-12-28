package cnagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Register registers the ControllerNodeAgent service on grpcServer.
func (s *CnAgentServer) Register(grpcServer *grpc.Server) {
	pb.RegisterControllerNodeAgentServer(grpcServer, s)
}

// ---------------------------------------------------------------------------
// Object keys and state lookup
// ---------------------------------------------------------------------------

func cnKey(clusterId, cnId uint64) string {
	return fmt.Sprintf(common.IdKeyFmt+"-"+common.IdKeyFmt, clusterId, cnId)
}

// cntlrKey is a cntlr's object key: (cluster, cn, sp, cntlr).
func cntlrKey(clusterId, cnId, spId, cntlrId uint64) string {
	return fmt.Sprintf(common.IdKeyFmt+"-"+common.IdKeyFmt+"-"+
		common.IdKeyFmt+"-"+common.IdKeyFmt, clusterId, cnId, spId, cntlrId)
}

func cntlrKeyOf(req interface {
	GetClusterId() uint64
	GetCnId() uint64
	GetCntlrPointer() *pb.CntlrPointer
}) string {
	ptr := req.GetCntlrPointer()
	return cntlrKey(req.GetClusterId(), req.GetCnId(), ptr.GetSpId(),
		ptr.GetCntlrId())
}

func cntlrPointerText(ptr *pb.CntlrPointer) string {
	return fmt.Sprintf("(sp %d, cntlr %d)", ptr.GetSpId(), ptr.GetCntlrId())
}

// pointerKnown reports whether the CN's request lists the cntlr pointer:
// what makes a cntlr known to the agent at all.
func pointerKnown(req *pb.SyncupCnRequest, ptr *pb.CntlrPointer) bool {
	for _, known := range req.GetCntlrPointerList() {
		if known.GetSpId() == ptr.GetSpId() &&
			known.GetCntlrId() == ptr.GetCntlrId() {
			return true
		}
	}
	return false
}

func (s *CnAgentServer) getCn(key string) *cnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cns[key]
}

// putCn and putCntlr hold a state under its key; a state they replace has
// its read cancelled.
func (s *CnAgentServer) putCn(key string, st *cnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.cns[key]; old != nil && old != st {
		old.obs.CancelReadLocked()
	}
	s.cns[key] = st
}

func (s *CnAgentServer) getCntlr(key string) *cntlrState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cntlrs[key]
}

func (s *CnAgentServer) putCntlr(key string, st *cntlrState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.cntlrs[key]; old != nil && old != st {
		old.obs.CancelReadLocked()
	}
	s.cntlrs[key] = st
}

// dropCntlr forgets a cntlr's state and cancels its read.
func (s *CnAgentServer) dropCntlr(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.cntlrs[key]; st != nil {
		st.obs.CancelReadLocked()
	}
	delete(s.cntlrs, key)
}

func (s *CnAgentServer) cnKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.cns))
	for key := range s.cns {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func (s *CnAgentServer) allCntlrKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.cntlrs))
	for key := range s.cntlrs {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// cntlrKeysOf lists the cntlrs of one CN.
func (s *CnAgentServer) cntlrKeysOf(clusterId, cnId uint64) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for key, st := range s.cntlrs {
		req := st.req.Load()
		if req.GetClusterId() == clusterId && req.GetCnId() == cnId {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func (s *CnAgentServer) cntlrFloor(key string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cntlrFloors[key]
}

func (s *CnAgentServer) setCntlrFloor(key string, revision uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision > s.cntlrFloors[key] {
		s.cntlrFloors[key] = revision
	}
}

func (s *CnAgentServer) dropCntlrFloor(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cntlrFloors, key)
}

// ---------------------------------------------------------------------------
// The RPCs of ControllerNodeAgent
// ---------------------------------------------------------------------------

// GetCnSize (cnagent.md CN3) answers the --capacity flag as it is (0: no
// budget of its own) and the machine's host name, read on every call; it takes
// no lock and cannot fail.
func (s *CnAgentServer) GetCnSize(ctx context.Context,
	req *pb.GetCnSizeRequest) (*pb.GetCnSizeReply, error) {
	return &pb.GetCnSizeReply{
		Size:     s.capacity,
		HostName: agent.HostName(ctx, s.oc),
	}, nil
}

// SyncupCn (cnagent.md CN4, CN7) marks its converge as it arrives, before it
// waits for its node lock (dnagent.md SH30), then runs the intake under the
// node write lock, or, for a newer request that only adds cntlrs, under the
// node read lock (intake.go).
func (s *CnAgentServer) SyncupCn(ctx context.Context,
	req *pb.SyncupCnRequest) (*pb.SyncupCnReply, error) {
	if s.starting() {
		return &pb.SyncupCnReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp(s.now())}, nil
	}
	adds, end := s.markNodeSyncup(req)
	defer end()
	if adds {
		if reply := s.syncupCnAdds(ctx, req); reply != nil {
			return reply, nil
		}
	}
	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()
	return s.syncupCn(ctx, req), nil
}

// SyncupCntlr (cnagent.md CN8, CN40) marks its cntlr's converge in flight and
// cancels the cntlr's read before it takes a lock, unless the gates refuse it
// against the held request (markSyncup). It takes the cntlr's object lock only
// for a cntlr the agent holds or a request the gates admit, so a refused
// request leaves no lock entry behind (dnagent.md SH11); the intake runs every
// gate again under the object lock.
func (s *CnAgentServer) SyncupCntlr(ctx context.Context,
	req *pb.SyncupCntlrRequest) (*pb.SyncupCntlrReply, error) {
	if s.starting() {
		return &pb.SyncupCntlrReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp(s.now())}, nil
	}
	receipt := s.now()
	key := cntlrKeyOf(req)
	defer s.markSyncup(key, req)()
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	if s.getCntlr(key) == nil {
		if reply := s.gateCntlr(ctx, req, s.cntlrFloor(key)); reply != nil {
			return reply, nil
		}
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	return s.syncupCntlr(ctx, key, req, receipt), nil
}

// PushCloneBitmap (cnagent.md CN22) refuses a push for a cntlr the agent does
// not hold under the node read lock alone; the push itself runs under the
// cntlr's object lock (rpcs.go).
func (s *CnAgentServer) PushCloneBitmap(ctx context.Context,
	req *pb.PushCloneBitmapRequest) (*pb.PushCloneBitmapReply, error) {
	if s.starting() {
		return &pb.PushCloneBitmapReply{AgentReply: s.startingReply()}, nil
	}
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	key := cntlrKeyOf(req)
	if s.getCntlr(key) == nil {
		return &pb.PushCloneBitmapReply{AgentReply: unknownCntlr(
			req.GetCntlrPointer())}, nil
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	st := s.getCntlr(key)
	if st == nil {
		return &pb.PushCloneBitmapReply{AgentReply: unknownCntlr(
			req.GetCntlrPointer())}, nil
	}
	return s.pushCloneBitmap(ctx, key, st, req), nil
}

// GetCnInfo answers from the CN's latest observation and starts no read
// (cnagent.md CN23; dnagent.md SH28).
func (s *CnAgentServer) GetCnInfo(ctx context.Context,
	req *pb.GetCnInfoRequest) (*pb.GetCnInfoReply, error) {
	if s.starting() {
		return &pb.GetCnInfoReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp(s.now())}, nil
	}
	obs, since, known := s.answerCn(ctx, cnKey(req.GetClusterId(),
		req.GetCnId()), false)
	now := s.now()
	if !known {
		return &pb.GetCnInfoReply{AgentReply: unknownCn(req.GetCnId()),
			ObsStamp: s.startup.Stamped((&cnObs{}).Stamp(now, time.Time{}))}, nil
	}
	return &pb.GetCnInfoReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		CnInfo:     obs.Info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(now, since)),
	}, nil
}

// GetCntlrInfo (cnagent.md CN23) answers from the cntlr's latest observation
// and starts no read; a request with read_io_stats also reads each leg's and
// each gate's counters at the call (rpcs.go, cntlrIoStat).
func (s *CnAgentServer) GetCntlrInfo(ctx context.Context,
	req *pb.GetCntlrInfoRequest) (*pb.GetCntlrInfoReply, error) {
	if s.starting() {
		return &pb.GetCntlrInfoReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp(s.now())}, nil
	}
	key := cntlrKeyOf(req)
	obs, since, known := s.answerCntlr(ctx, key, false)
	now := s.now()
	if !known {
		return &pb.GetCntlrInfoReply{
			AgentReply: unknownCntlr(req.GetCntlrPointer()),
			ObsStamp:   s.startup.Stamped((&cntlrObs{}).Stamp(now, time.Time{})),
		}, nil
	}
	reply := &pb.GetCntlrInfoReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		CntlrInfo:  obs.Info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(now, since)),
	}
	if req.GetReadIoStats() {
		if st := s.getCntlr(key); st != nil {
			reply.IoStat = s.cntlrIoStat(s.passCtx(ctx), st)
		}
	}
	return reply, nil
}

// GetThinDeviceBm (cnagent.md CN26) answers the has-data bitmap of one slice's
// lvol of a volume (rpcs.go). While the agent starts, or refuses its
// dnv_tgt (starting), it answers gRPC Unavailable, its reply carrying no
// code.
func (s *CnAgentServer) GetThinDeviceBm(ctx context.Context,
	req *pb.GetThinDeviceBmRequest) (*pb.GetThinDeviceBmReply, error) {
	if s.starting() {
		return nil, status.Error(codes.Unavailable,
			s.startingReply().GetDetails())
	}
	return s.getThinDeviceBm(ctx, req)
}

// InspectGrp (cnagent.md CN31) answers a group's mirror and the superblock of
// each of its legs, with a forced start's dry run (rpcs.go). While the agent
// starts, or refuses its dnv_tgt, it answers gRPC Unavailable.
func (s *CnAgentServer) InspectGrp(ctx context.Context,
	req *pb.InspectGrpRequest) (*pb.InspectGrpReply, error) {
	if s.starting() {
		return nil, status.Error(codes.Unavailable,
			s.startingReply().GetDetails())
	}
	return s.inspectGrp(ctx, req)
}

// GetCnStore answers the desired state the agent holds (cnagent.md CN32;
// rpcs.go).
func (s *CnAgentServer) GetCnStore(ctx context.Context,
	req *pb.GetCnStoreRequest) (*pb.GetCnStoreReply, error) {
	if s.starting() {
		return &pb.GetCnStoreReply{AgentReply: s.startingReply()}, nil
	}
	return s.getCnStore(ctx, req), nil
}

// heldRequests are the requests of the CNs of one cluster the agent holds,
// one CN's or every one's for a zero cnId, and of their cntlrs by key,
// read under the leaf lock.
func (s *CnAgentServer) heldRequests(clusterId, cnId uint64) (
	[]*pb.SyncupCnRequest, map[string]*pb.SyncupCntlrRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cnReqs []*pb.SyncupCnRequest
	held := map[uint64]bool{}
	for _, st := range s.cns {
		r := st.req.Load()
		if r.GetClusterId() != clusterId || (cnId != 0 && r.GetCnId() != cnId) {
			continue
		}
		cnReqs = append(cnReqs, r)
		held[r.GetCnId()] = true
	}
	slices.SortFunc(cnReqs, func(a, b *pb.SyncupCnRequest) int {
		return cmp.Compare(a.GetCnId(), b.GetCnId())
	})
	cntlrReqs := map[string]*pb.SyncupCntlrRequest{}
	for key, st := range s.cntlrs {
		r := st.req.Load()
		if r.GetClusterId() == clusterId && held[r.GetCnId()] {
			cntlrReqs[key] = r
		}
	}
	return cnReqs, cntlrReqs
}

// startingStamp is the stamp of a reply the agent gives while it starts or
// refuses its dnv_tgt (starting).
func (s *CnAgentServer) startingStamp(now time.Time) *pb.ObsStamp {
	return s.startup.Stamped(&pb.ObsStamp{AnswerTime: agent.Timestamp(now)})
}

func unknownCn(cnId uint64) *pb.AgentReply {
	return agent.UnknownObjectReply("unknown cn %d", cnId)
}

func unknownCntlr(ptr *pb.CntlrPointer) *pb.AgentReply {
	return agent.UnknownObjectReply("unknown cntlr %s", cntlrPointerText(ptr))
}

// ---------------------------------------------------------------------------
// Check streams (cnagent.md CN24; dnagent.md SH24 to SH26)
// ---------------------------------------------------------------------------

// The check loops: rounds are the worker's, exactly one reply per request,
// never an unsolicited send. A round answers from the object's latest
// observation, takes no lock and changes nothing, then starts the object's
// background read when one may start (answerCn, answerCntlr). The info
// rides along with show_info, on the stream's first reply, and whenever it
// differs from the last one sent.

func streamEnded(ctx context.Context, err error) bool {
	return errors.Is(err, io.EOF) || ctx.Err() != nil
}

func (s *CnAgentServer) CheckCn(stream pb.ControllerNodeAgent_CheckCnServer) error {
	ctx := stream.Context()
	var lastSent *pb.CnInfo
	for {
		req, err := stream.Recv()
		if err != nil {
			if streamEnded(ctx, err) {
				return nil
			}
			return err
		}
		reply, info := s.checkCnRound(agent.CheckRoundCtx(ctx,
			req.GetTraceId()), req, lastSent)
		if info != nil {
			lastSent = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

func (s *CnAgentServer) checkCnRound(ctx context.Context,
	req *pb.CheckCnRequest, lastSent *pb.CnInfo) (*pb.CheckCnReply, *pb.CnInfo) {
	if s.starting() {
		return &pb.CheckCnReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp(s.now())}, nil
	}
	obs, since, known := s.answerCn(ctx, cnKey(req.GetClusterId(),
		req.GetCnId()), true)
	now := s.now()
	if !known {
		return &pb.CheckCnReply{AgentReply: unknownCn(req.GetCnId()),
			ObsStamp: s.startup.Stamped((&cnObs{}).Stamp(now, time.Time{}))}, nil
	}
	reply := &pb.CheckCnReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		ObsStamp:   s.startup.Stamped(obs.Stamp(now, since)),
	}
	info := obs.Info
	if info == nil ||
		!req.GetShowInfo() && lastSent != nil && proto.Equal(info, lastSent) {
		return reply, nil
	}
	reply.CnInfo = info
	return reply, info
}

func (s *CnAgentServer) CheckCntlr(stream pb.ControllerNodeAgent_CheckCntlrServer) error {
	ctx := stream.Context()
	var lastSent *pb.CntlrInfo
	for {
		req, err := stream.Recv()
		if err != nil {
			if streamEnded(ctx, err) {
				return nil
			}
			return err
		}
		reply, info := s.checkCntlrRound(agent.CheckRoundCtx(ctx,
			req.GetTraceId()), req, lastSent)
		if info != nil {
			lastSent = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

func (s *CnAgentServer) checkCntlrRound(ctx context.Context,
	req *pb.CheckCntlrRequest,
	lastSent *pb.CntlrInfo) (*pb.CheckCntlrReply, *pb.CntlrInfo) {
	if s.starting() {
		return &pb.CheckCntlrReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp(s.now())}, nil
	}
	obs, since, known := s.answerCntlr(ctx, cntlrKeyOf(req), true)
	now := s.now()
	if !known {
		return &pb.CheckCntlrReply{AgentReply: unknownCntlr(req.GetCntlrPointer()),
			ObsStamp: s.startup.Stamped((&cntlrObs{}).Stamp(now, time.Time{}))}, nil
	}
	reply := &pb.CheckCntlrReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		ObsStamp:   s.startup.Stamped(obs.Stamp(now, since)),
	}
	info := obs.Info
	if info == nil ||
		!req.GetShowInfo() && lastSent != nil && proto.Equal(info, lastSent) {
		return reply, nil
	}
	reply.CntlrInfo = info
	return reply, info
}

// ---------------------------------------------------------------------------
// Observations (dnagent.md SH28 to SH30)
// ---------------------------------------------------------------------------

type (
	cnObs    = agent.Observation[*pb.CnInfo]
	cntlrObs = agent.Observation[*pb.CntlrInfo]
)

// answerCn is what a round or a GetCnInfo answers from: the CN's latest
// observation and the start of a converge of it in flight, read in one hold
// of mu, in which a round also begins the CN's read when one may start.
func (s *CnAgentServer) answerCn(roundCtx context.Context, key string,
	startRead bool) (obs cnObs, since time.Time, known bool) {
	s.mu.Lock()
	st := s.cns[key]
	if st == nil {
		s.mu.Unlock()
		return cnObs{}, time.Time{}, false
	}
	obs = st.obs.LatestLocked()
	since = s.marks.SinceLocked(key)
	var readCtx context.Context
	if startRead && s.mayReadLocked(key, st.obs.ReadingLocked()) {
		readCtx = st.obs.BeginReadLocked(s.readParent(roundCtx))
		s.reads.Add(1)
	}
	s.mu.Unlock()
	if readCtx != nil {
		go func() {
			defer s.reads.Done()
			s.refreshCn(readCtx, key, st)
		}()
	}
	return obs, since, true
}

// answerCntlr is answerCn for a cntlr.
func (s *CnAgentServer) answerCntlr(roundCtx context.Context, key string,
	startRead bool) (obs cntlrObs, since time.Time, known bool) {
	s.mu.Lock()
	st := s.cntlrs[key]
	if st == nil {
		s.mu.Unlock()
		return cntlrObs{}, time.Time{}, false
	}
	obs = st.obs.LatestLocked()
	since = s.marks.SinceLocked(key)
	var readCtx context.Context
	if startRead && s.mayReadLocked(key, st.obs.ReadingLocked()) {
		readCtx = st.obs.BeginReadLocked(s.readParent(roundCtx))
		s.reads.Add(1)
	}
	s.mu.Unlock()
	if readCtx != nil {
		go func() {
			defer s.reads.Done()
			s.refreshCntlr(readCtx, key, st)
		}()
	}
	return obs, since, true
}

// mayReadLocked reports whether a round may start a read of key: none of
// it runs, no converge of it and no node-level syncup is in flight, and
// the start has ended. Called with mu held.
func (s *CnAgentServer) mayReadLocked(key string, reading bool) bool {
	return s.roundReads && !reading && s.marks.QuietLocked(key) &&
		!s.starting()
}

// readParent is the ctx a round's read derives from: the process's, under
// the trace id of the round that starts it.
func (s *CnAgentServer) readParent(roundCtx context.Context) context.Context {
	traceId, ok := common.TraceIdFromCtx(roundCtx)
	if !ok {
		traceId = common.NewTraceId()
	}
	return common.WithTraceId(s.rootCtx, traceId)
}

// refreshCn is the CN's read (cnagent.md CN5, CN30): under the node read lock,
// its probe, the CN's rows and the node sweep's read-only verdict, stored as
// the CN's observation with the revision held when it took the lock. While the
// store refuses writes, the read writes its probe file (agent.Store.Probe). A
// read that finds the node's dnv_tgt refused stores nothing (CN38).
func (s *CnAgentServer) refreshCn(ctx context.Context, key string,
	st *cnState) {
	defer s.endRead(func() { st.obs.EndReadLocked(ctx) })
	if ctx.Err() != nil {
		return
	}
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	if s.getCn(key) != st || ctx.Err() != nil {
		return
	}
	req := st.req.Load()
	if err := s.store.Probe(ctx, s.nf.LocalCnProbePath(req.GetClusterId(),
		req.GetCnId())); err != nil && ctx.Err() == nil {
		s.logProbeFailed(ctx, err)
	}
	np := s.newNodePass(ctx, st)
	np.reading = true
	switch {
	case np.probe.ok() && s.seeInstance(ctx, np.probe.Info):
		np.sweepNode(false)
	case np.probe.ok():
		return
	default:
		for _, f := range np.probe.Failures() {
			np.sweep.Fail(f.What, f.Err)
		}
	}
	s.storeCnObs(ctx, st, req.GetRevision(), np.cnInfo(st), np.sweep.Reply())
}

// refreshCntlr is the cntlr's read: under the node read lock and its object
// lock, one pass that changes nothing (readCntlr), stored as the cntlr's
// observation with the revision held when it took its locks. A cancelled
// read stores nothing, nor does one that finds the node's dnv_tgt refused
// (CN38).
func (s *CnAgentServer) refreshCntlr(ctx context.Context, key string,
	st *cntlrState) {
	defer s.endRead(func() { st.obs.EndReadLocked(ctx) })
	if ctx.Err() != nil {
		return
	}
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	if s.getCntlr(key) != st || ctx.Err() != nil {
		return
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	if s.getCntlr(key) != st || ctx.Err() != nil {
		return
	}
	info, verdict, refused := s.readCntlrOf(ctx, key, st)
	if refused != "" {
		return
	}
	s.storeCntlrObs(ctx, st, st.req.Load().GetRevision(), info,
		verdict.Reply())
}

// readCntlr is a cntlr's read (cnagent.md CN30): a pass marked reading, its
// rows from the node (readRows) and the sweep's verdict with nothing removed.
// The caller holds the node read lock and the cntlr's object lock.
func (s *CnAgentServer) readCntlr(ctx context.Context, key string,
	st *cntlrState) (*pb.CntlrInfo, *agent.SweepResult) {
	info, verdict, _ := s.readCntlrOf(ctx, key, st)
	return info, verdict
}

// readCntlrOf is readCntlr; refused is why the read found the node's
// dnv_tgt refused, "" when it did not.
func (s *CnAgentServer) readCntlrOf(ctx context.Context, key string,
	st *cntlrState) (*pb.CntlrInfo, *agent.SweepResult, string) {
	req := st.req.Load()
	if err := validateCntlrConf(req); err != nil {
		return &pb.CntlrInfo{}, &agent.SweepResult{}, ""
	}
	p := s.newPass(ctx, key, st)
	p.reading = true
	switch {
	case p.refused != "":
		return &pb.CntlrInfo{}, p.sweep, p.refused
	case !p.probe.ok() || p.refusal() != "":
		p.failListings()
	default:
		p.sweepCntlr(false)
	}
	return p.finish(), p.sweep, ""
}

func (s *CnAgentServer) logProbeFailed(ctx context.Context, err error) {
	logError(ctx, "local store probe failed", err)
}

// endRead runs end, an EndReadLocked, under mu, on every path out of a
// read.
func (s *CnAgentServer) endRead(end func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	end()
}

// storeCnObs stores the CN's observation that a converge or a read under
// ctx made; a done ctx stores nothing. It returns the latest observation.
func (s *CnAgentServer) storeCnObs(ctx context.Context, st *cnState,
	rev uint64, info *pb.CnInfo, reply *pb.AgentReply) cnObs {
	traceId, _ := common.TraceIdFromCtx(ctx)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st.obs.WriteLocked(ctx, cnObs{Info: info, Reply: reply, Revision: rev,
		Time: now, TraceId: traceId})
	st.obs.EndReadLocked(ctx)
	return st.obs.LatestLocked()
}

// storeCntlrObs is storeCnObs for a cntlr.
func (s *CnAgentServer) storeCntlrObs(ctx context.Context, st *cntlrState,
	rev uint64, info *pb.CntlrInfo, reply *pb.AgentReply) cntlrObs {
	traceId, _ := common.TraceIdFromCtx(ctx)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st.obs.WriteLocked(ctx, cntlrObs{Info: info, Reply: reply, Revision: rev,
		Time: now, TraceId: traceId})
	st.obs.EndReadLocked(ctx)
	return st.obs.LatestLocked()
}

// markSyncup marks a SyncupCntlr of key in flight as it arrives and cancels
// the cntlr's running read, before the syncup waits for any lock (SH30). A
// request the gates refuse against the held request marks nothing and
// cancels nothing; while the store's latest save failed, an admitted
// request marks the cntlr and cancels nothing. The func it returns ends the
// mark.
func (s *CnAgentServer) markSyncup(key string,
	req *pb.SyncupCntlrRequest) func() {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.cntlrs[key]
	if st != nil {
		cn := s.cns[cnKey(req.GetClusterId(), req.GetCnId())]
		if reply, _ := cntlrGates(cn, req, st.req.Load().GetRevision(),
			s.terms[key]); reply != nil {
			return func() {}
		}
	}
	s.marks.BeginLocked(key, now)
	if st != nil && !s.store.SaveFailing() {
		st.obs.CancelReadLocked()
	}
	return func() { s.endMark(key, false) }
}

// markNodeSyncup marks a SyncupCn of the CN as it arrives and reports
// whether it only adds cntlrs to the held request (addsCntlrsOnly). A
// request newer than the held one, or of a CN not held, marks the node too
// and cancels every read; a re-send at the held revision, or a request that
// only adds cntlrs, cancels the CN's own read alone; a stale one marks and
// cancels nothing; while the store's latest save failed, an admitted one
// marks the CN alone and cancels nothing.
func (s *CnAgentServer) markNodeSyncup(req *pb.SyncupCnRequest) (bool, func()) {
	key := cnKey(req.GetClusterId(), req.GetCnId())
	revision := req.GetRevision()
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.cns[key]
	var held uint64
	adds := false
	if st != nil {
		heldReq := st.req.Load()
		held = heldReq.GetRevision()
		if agent.GateRevision(held, revision) != nil {
			return false, func() {}
		}
		adds = addsCntlrsOnly(heldReq, req)
	}
	s.marks.BeginLocked(key, now)
	if s.store.SaveFailing() {
		return false, func() { s.endMark(key, false) }
	}
	if st != nil && (revision == held || adds) {
		st.obs.CancelReadLocked()
		return adds, func() { s.endMark(key, false) }
	}
	s.marks.BeginNodeLocked()
	for _, st := range s.cns {
		st.obs.CancelReadLocked()
	}
	for _, st := range s.cntlrs {
		st.obs.CancelReadLocked()
	}
	return false, func() { s.endMark(key, true) }
}

// addsCntlrsOnly reports whether req, a newer SyncupCn of the CN whose held
// request is held, only adds cntlrs: it keeps every pointer, adds at least
// one and carries the same qos_ratio. Such a request removes nothing, so it
// needs no node write lock.
func addsCntlrsOnly(held, req *pb.SyncupCnRequest) bool {
	if req.GetRevision() <= held.GetRevision() ||
		!proto.Equal(held.GetQosRatio(), req.GetQosRatio()) {
		return false
	}
	for _, ptr := range held.GetCntlrPointerList() {
		if !pointerKnown(req, ptr) {
			return false
		}
	}
	for _, ptr := range req.GetCntlrPointerList() {
		if !pointerKnown(held, ptr) {
			return true
		}
	}
	return false
}

func (s *CnAgentServer) endMark(key string, node bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks.EndLocked(key)
	if node {
		s.marks.EndNodeLocked()
	}
}
