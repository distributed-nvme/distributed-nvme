package dnagent

import (
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The reads of an agent (SH24 to SH31, DN47).
// GetDnInfo, GetSideInfo and every check round answer from the object's
// latest observation, the one its last converge or background read stored,
// and take no lock of the node or the object. A round starts a background
// read of its object when none runs and no converge of it, and no SyncupDn
// that marks the node, is in flight; the read runs on the agent's root
// context under the round's trace id, judges what it lists without changing
// anything, and stores what it found as the object's observation. A round's
// info rides along when show_info is set, on the stream's first reply with
// an observation, and whenever it differs from the last one sent.

// streamEnded reports whether a Recv error is the normal end of a stream.
func streamEnded(ctx context.Context, err error) bool {
	return errors.Is(err, io.EOF) || ctx.Err() != nil
}

// GetDnInfo answers from the disk node's latest observation.
func (s *DnAgentServer) GetDnInfo(
	ctx context.Context,
	req *pb.GetDnInfoRequest,
) (*pb.GetDnInfoReply, error) {
	if s.starting() {
		return &pb.GetDnInfoReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp()}, nil
	}
	key := dnKey(req.GetClusterId(), req.GetDnId())
	s.mu.Lock()
	st := s.dns[key]
	if st == nil {
		s.mu.Unlock()
		return &pb.GetDnInfoReply{
			AgentReply: agent.UnknownObjectReply("unknown dn %d",
				req.GetDnId()),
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
	if req.GetReadIoStats() {
		reply.DiskIoStat = s.diskIoStat(s.opCtx(ctx), st)
	}
	return reply, nil
}

// diskIoStat (DN47) reads the disk bdev's counters at the call, holding no
// lock.
func (s *DnAgentServer) diskIoStat(
	ctx context.Context,
	st *dnState,
) *pb.BdevIoStat {
	req := st.req.Load()
	name := s.idsOf(req.GetClusterId(), req.GetDnId()).diskBdev()
	out := &pb.BdevIoStat{BdevName: name}
	stat, err := s.tgt.BdevGetIostat(ctx, name)
	if err != nil {
		out.ReadError = agent.CutIoStatError(err.Error())
		return out
	}
	for _, b := range stat.Bdevs {
		if b.Name != name {
			continue
		}
		out.BytesRead, out.NumReadOps = b.BytesRead, b.NumReadOps
		out.BytesWritten, out.NumWriteOps = b.BytesWritten, b.NumWriteOps
		out.BytesUnmapped, out.NumUnmapOps = b.BytesUnmapped, b.NumUnmapOps
		out.TickRate = stat.TickRate
		return out
	}
	out.ReadError = agent.CutIoStatError("bdev_get_iostat lists no " + name)
	return out
}

// GetSideInfo answers from the side's latest observation.
func (s *DnAgentServer) GetSideInfo(
	ctx context.Context,
	req *pb.GetSideInfoRequest,
) (*pb.GetSideInfoReply, error) {
	if s.starting() {
		return &pb.GetSideInfoReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp()}, nil
	}
	key := sideKey(req.GetClusterId(), req.GetDnId(),
		req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
	s.mu.Lock()
	st := s.sides[key]
	if st == nil {
		s.mu.Unlock()
		return &pb.GetSideInfoReply{
			AgentReply: agent.UnknownObjectReply("unknown side %s",
				sidePointerText(req.GetSidePointer())),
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

// CheckDn serves the disk node's check stream: one reply per request.
func (s *DnAgentServer) CheckDn(stream pb.DiskNodeAgent_CheckDnServer) error {
	ctx := stream.Context()
	var lastSent *pb.DnInfo
	for {
		req, err := stream.Recv()
		if err != nil {
			if streamEnded(ctx, err) {
				return nil
			}
			return err
		}
		reply, info := s.checkDnRound(
			agent.CheckRoundCtx(ctx, req.GetTraceId()), req, lastSent)
		if info != nil {
			lastSent = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

// checkDnRound answers one round from the disk node's latest observation
// and starts a read of it when one may start.
func (s *DnAgentServer) checkDnRound(
	ctx context.Context,
	req *pb.CheckDnRequest,
	lastSent *pb.DnInfo,
) (*pb.CheckDnReply, *pb.DnInfo) {
	if s.starting() {
		return &pb.CheckDnReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp()}, nil
	}
	key := dnKey(req.GetClusterId(), req.GetDnId())
	s.mu.Lock()
	st := s.dns[key]
	if st == nil {
		s.mu.Unlock()
		return &pb.CheckDnReply{
			AgentReply: agent.UnknownObjectReply("unknown dn %d",
				req.GetDnId()),
			ObsStamp: s.startup.Stamped(noObsStamp[*pb.DnInfo](s.now())),
		}, nil
	}
	obs, since, readCtx := roundObsLocked(s, ctx, key, &st.obs)
	s.mu.Unlock()
	if readCtx != nil {
		go func() {
			defer s.bg.Done()
			defer s.reads.Done()
			s.refreshDn(readCtx, key, st)
		}()
	}
	reply := &pb.CheckDnReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), since)),
	}
	info := obs.Info
	if info == nil ||
		(!req.GetShowInfo() && lastSent != nil && proto.Equal(info, lastSent)) {
		return reply, nil
	}
	reply.DnInfo = info
	return reply, info
}

// CheckSide serves a side's check stream: one reply per request.
func (s *DnAgentServer) CheckSide(
	stream pb.DiskNodeAgent_CheckSideServer,
) error {
	ctx := stream.Context()
	var lastSent *pb.SideInfo
	for {
		req, err := stream.Recv()
		if err != nil {
			if streamEnded(ctx, err) {
				return nil
			}
			return err
		}
		reply, info := s.checkSideRound(
			agent.CheckRoundCtx(ctx, req.GetTraceId()), req, lastSent)
		if info != nil {
			lastSent = info
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

// checkSideRound answers one round from the side's latest observation and
// starts a read of it when one may start. It never creates a lock entry.
func (s *DnAgentServer) checkSideRound(
	ctx context.Context,
	req *pb.CheckSideRequest,
	lastSent *pb.SideInfo,
) (*pb.CheckSideReply, *pb.SideInfo) {
	if s.starting() {
		return &pb.CheckSideReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp()}, nil
	}
	key := sideKey(req.GetClusterId(), req.GetDnId(),
		req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
	s.mu.Lock()
	st := s.sides[key]
	if st == nil {
		s.mu.Unlock()
		return &pb.CheckSideReply{
			AgentReply: agent.UnknownObjectReply("unknown side %s",
				sidePointerText(req.GetSidePointer())),
			ObsStamp: s.startup.Stamped(noObsStamp[*pb.SideInfo](s.now())),
		}, nil
	}
	obs, since, readCtx := roundObsLocked(s, ctx, key, &st.obs)
	s.mu.Unlock()
	if readCtx != nil {
		go func() {
			defer s.bg.Done()
			defer s.reads.Done()
			s.refreshSide(readCtx, key, st)
		}()
	}
	reply := &pb.CheckSideReply{
		AgentReply: obs.Reply,
		Revision:   obs.Revision,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), since)),
	}
	info := obs.Info
	if info == nil ||
		(!req.GetShowInfo() && lastSent != nil && proto.Equal(info, lastSent)) {
		return reply, nil
	}
	reply.SideInfo = info
	return reply, info
}

// noObsStamp is the stamp of a reply about an object the agent does not
// hold: no observation, only the agent's clock as it answers.
func noObsStamp[T proto.Message](now time.Time) *pb.ObsStamp {
	return (&agent.Observation[T]{}).Stamp(now, time.Time{})
}

// roundObsLocked is what a round of the object key answers from: its latest
// observation and the start of a converge of it in flight, zero when none
// is. When a read may start (rounds start reads, none of the object runs,
// no converge of it and no node-wide syncup is in flight, the server still
// starts background work) it begins one, enrolled in bg, and returns its
// ctx, on which the caller runs the read; nil otherwise. The caller holds
// mu.
func roundObsLocked[T proto.Message](
	s *DnAgentServer,
	roundCtx context.Context,
	key string,
	slot *agent.ObsSlot[T],
) (agent.Observation[T], time.Time, context.Context) {
	obs := slot.LatestLocked()
	since := s.marks.SinceLocked(key)
	if !s.roundReads || slot.ReadingLocked() ||
		!s.marks.QuietLocked(key) || s.bgClosedLocked() ||
		s.startup.Starting() || s.dp.refusal != "" {
		return obs, since, nil
	}
	traceId, ok := common.TraceIdFromCtx(roundCtx)
	if !ok {
		traceId = common.NewTraceId()
	}
	readCtx := slot.BeginReadLocked(common.WithTraceId(s.rootCtx, traceId))
	s.bg.Add(1)
	s.reads.Add(1)
	return obs, since, readCtx
}

// writeObsLocked stores what a converge or a read of one object found as
// its latest observation: info and reply, the revision it ran under, the
// agent's clock now and ctx's trace id; nothing when ctx is done. The
// caller holds mu.
func writeObsLocked[T proto.Message](
	s *DnAgentServer,
	ctx context.Context,
	slot *agent.ObsSlot[T],
	info T,
	reply *pb.AgentReply,
	revision uint64,
) {
	traceId, _ := common.TraceIdFromCtx(ctx)
	slot.WriteLocked(ctx, agent.Observation[T]{
		Info:     info,
		Reply:    reply,
		Revision: revision,
		Time:     s.now(),
		TraceId:  traceId,
	})
}

// storeObs is writeObsLocked at the end of a converge, which runs before the
// converge lets go of its locks. It returns the object's latest observation.
func storeObs[T proto.Message](
	s *DnAgentServer,
	ctx context.Context,
	slot *agent.ObsSlot[T],
	info T,
	reply *pb.AgentReply,
	revision uint64,
) agent.Observation[T] {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeObsLocked(s, ctx, slot, info, reply, revision)
	return slot.LatestLocked()
}

// endRead ends the read run under ctx on every path out of it.
func endRead[T proto.Message](
	s *DnAgentServer,
	ctx context.Context,
	slot *agent.ObsSlot[T],
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.EndReadLocked(ctx)
}

// refreshDn (DN47) is the background read of one disk node, under the node
// read lock: convergeDn judging alone, with the sweep naming every orphan. A
// read that finds a process the agent does not trust stores nothing.
func (s *DnAgentServer) refreshDn(
	ctx context.Context,
	key string,
	st *dnState,
) {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	defer endRead(s, ctx, &st.obs)
	if s.getDn(key) != st || ctx.Err() != nil {
		return
	}
	revision := st.req.Load().GetRevision()
	info, res, refused := s.convergeDn(ctx, st, false, sweepReport)
	if refused != "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeObsLocked(s, ctx, &st.obs, info, res.Reply(), revision)
	st.obs.EndReadLocked(ctx)
}

// refreshSide (DN47) is the background read of one side: it finds the side
// under the node read lock before it takes the side's object lock, so a read
// of a side dropped meanwhile creates no lock entry, and checks again once it
// holds that lock. It then runs convergeSide judging alone, and stores nothing
// when it finds a process the agent does not trust.
func (s *DnAgentServer) refreshSide(
	ctx context.Context,
	key string,
	st *sideState,
) {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	defer endRead(s, ctx, &st.obs)
	if s.getSide(key) != st || ctx.Err() != nil {
		return
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	if s.getSide(key) != st || ctx.Err() != nil {
		return
	}
	defer st.tracker.Bind(ctx)()
	req := st.req.Load()
	revision := req.GetRevision()
	dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
	info, res, refused := s.convergeSide(ctx, st, dn, false)
	if refused != "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeObsLocked(s, ctx, &st.obs, info, res.Reply(), revision)
	st.obs.EndReadLocked(ctx)
}
