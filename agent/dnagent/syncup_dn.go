package dnagent

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// SyncupDn applies a disk node's request (DN27): under the node write lock,
// the revision gate and the conf gate (a zero extent size), the save of the
// request, then the converge of the disk node (convergeDn) with the removal of
// the sides it does not list and the sweep. It marks its converge as it
// arrives and cancels the reads beginDnSyncup names.
func (s *DnAgentServer) SyncupDn(
	ctx context.Context,
	req *pb.SyncupDnRequest,
) (*pb.SyncupDnReply, error) {
	if s.starting() {
		return &pb.SyncupDnReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp()}, nil
	}
	key := dnKey(req.GetClusterId(), req.GetDnId())
	if end := s.beginDnSyncup(key, req); end != nil {
		defer end()
	}
	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()
	return s.syncupDn(ctx, req), nil
}

// msgInvalidStoredConf is the record of a request whose conf the control
// plane cannot have written; the converge it would drive does not run.
const msgInvalidStoredConf = "invalid stored conf"

// syncupDn is SyncupDn under the node write lock.
func (s *DnAgentServer) syncupDn(
	ctx context.Context,
	req *pb.SyncupDnRequest,
) *pb.SyncupDnReply {
	key := dnKey(req.GetClusterId(), req.GetDnId())
	st := s.getDn(key)
	var stored uint64
	if st != nil {
		stored = st.req.Load().GetRevision()
	}
	if reject := agent.GateRevision(stored, req.GetRevision()); reject != nil {
		return &pb.SyncupDnReply{AgentReply: reject, Revision: stored}
	}
	if err := agent.ValidateExtentSize(req.GetExtentSize()); err != nil {
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.Uint64("cluster_id", req.GetClusterId()),
			slog.Uint64("dn_id", req.GetDnId()),
			slog.String("error", err.Error()))
		return &pb.SyncupDnReply{
			AgentReply: agent.InvalidConfReply("%v", err),
			Revision:   stored,
		}
	}
	octx := s.opCtx(ctx)
	path := s.nf.LocalDnPath(req.GetClusterId(), req.GetDnId())
	if err := s.store.Save(octx, path, req); err != nil {
		slog.ErrorContext(octx, "persisting dn state failed",
			slog.String("path", path), slog.String("error", err.Error()))
		return &pb.SyncupDnReply{AgentReply: agent.SaveFailedReply(err),
			Revision: stored}
	}
	savedAt := s.now()
	var prev *pb.SyncupDnRequest
	if st == nil {
		st = &dnState{tracker: agent.NewResTracker()}
	} else {
		prev = st.req.Load()
	}
	st.req.Store(req)
	s.mu.Lock()
	s.dns[key] = st
	s.mu.Unlock()
	s.dropLeftPointerLocks(req, prev)

	s.readTestHooks(octx)
	info, res, refused := s.convergeDn(octx, st, true, sweepRemove)
	if refused != "" {
		return &pb.SyncupDnReply{AgentReply: s.refusedReply(refused),
			ObsStamp: s.startingStamp()}
	}
	reply := res.Reply()
	obs := storeObs(s, octx, &st.obs, info, reply, req.GetRevision())
	return &pb.SyncupDnReply{
		AgentReply: reply,
		Revision:   req.GetRevision(),
		DnInfo:     info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(savedAt),
	}
}

// convergeDn converges, or with mutate false reads, one disk node (DN27 to
// DN34, DN47): its data plane, the local store row, the listener, one
// listing, the disk and its adapter, the store and its counts; then,
// mutating, the removal of the sides its request does not list, the sweep in
// mode, and the fence records of pools with nothing left; reading, the rows
// found missing and the held sides its request does not list, then the sweep
// in mode. A failed step never stops the pass but what depends
// on it. A process the agent does not trust stops it before any other call: it
// answers why, with no info. The caller holds the node write lock when mutate
// is true, the read lock otherwise.
func (s *DnAgentServer) convergeDn(
	ctx context.Context,
	st *dnState,
	mutate bool,
	mode sweepMode,
) (*pb.DnInfo, *agent.SweepResult, string) {
	req := st.req.Load()
	d := s.idsOf(req.GetClusterId(), req.GetDnId())
	t := st.tracker.In(ctx)
	res := &agent.SweepResult{}
	dataPlane, refused := s.seeDataPlane(ctx)
	if refused != "" {
		return nil, res, refused
	}
	info := &pb.DnInfo{DataPlane: dataPlane}
	if !mutate {
		// A read probes the store's disk while a save is refused, so that
		// the row of a quiet node clears once the disk takes a write.
		if err := s.store.Probe(ctx,
			s.nf.LocalDnProbePath(d.c, d.dn)); err != nil {
			slog.InfoContext(ctx, "local store probe failed",
				slog.String("error", err.Error()))
		}
	}
	info.LocalStoreInfo = s.store.Row(t)
	info.ListenerInfo = s.listenerRow(t, req)
	if err := agent.ValidateExtentSize(req.GetExtentSize()); err != nil {
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn),
			slog.String("error", err.Error()))
		info.LvstoreInfo = t.Err(resKeyLvstore, d.storeName(), err.Error())
		return info, res, ""
	}
	l := s.list(ctx, d)
	diskRow, base, ok := s.ensureDisk(ctx, t, st, d, l, mutate)
	info.DiskInfo = diskRow
	if ok {
		store, row := s.ensureStore(ctx, t, d, l, base, req, mutate)
		info.LvstoreInfo = row
		if store != nil {
			info.Lvstore = storeInfo(store)
			info.DiskCounts = diskCounts(store)
		}
	} else {
		info.LvstoreInfo = t.Err(resKeyLvstore, d.storeName(), "no store: "+
			"the disk row says why")
	}
	if info.Lvstore == nil && l.lvolErr == nil {
		// The disk node's lvols are listed only from a store it accepts:
		// the lvols of a store it refuses, or the absence of a store it
		// has not loaded, prove nothing, so the removal, the sweep and the
		// fence records act on none of them.
		l.lvols = nil
		l.lvolErr = errStoreNotAccepted
	}
	if mutate {
		s.removeDroppedSides(ctx, d, req, l, res)
	} else {
		nameMissing(res, info.GetDiskInfo(), info.GetLvstoreInfo())
		for _, sreq := range s.sideReqsOf(d.c, d.dn) {
			if !pointerKnown(req, sreq.GetSidePointer()) {
				res.Fail("side "+sidePointerText(sreq.GetSidePointer()),
					errSideDropped)
			}
		}
	}
	s.sweepDn(ctx, d, l, mode, res)
	if mutate {
		s.dropStaleFences(ctx, d, l, res)
	}
	res.Log(ctx, slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn))
	return info, res, ""
}

// errStoreNotAccepted is the lvol listing of a disk node whose store its
// converge did not accept: refused, or not loaded (DN30). The store row says
// why.
var errStoreNotAccepted = errors.New("the disk node's store is not " +
	"accepted; its row says why")

// dropLeftPointerLocks (DN27; SH5) drops the object lock entry of every side
// whose pointer left the disk node's list since prev, the request held before
// req, and which the agent does not hold: a SyncupSide the gates admitted for
// such a side, whose save then failed, left its entry, and no removal of a
// held side drops it. A held side's entry goes with its removal. The caller
// holds the node write lock, so no call holds or waits for such an entry.
func (s *DnAgentServer) dropLeftPointerLocks(req, prev *pb.SyncupDnRequest) {
	for _, p := range prev.GetSidePointerList() {
		if pointerKnown(req, p) {
			continue
		}
		key := sideKey(req.GetClusterId(), req.GetDnId(), p.GetSpId(),
			p.GetSideId())
		if s.getSide(key) == nil {
			s.locks.DropObj(key)
		}
	}
}

// errSideDropped names a held side whose pointer its disk node does not
// list, which the next SyncupDn removes.
var errSideDropped = sideDroppedError{}

type sideDroppedError struct{}

func (sideDroppedError) Error() string {
	return "its pointer left the disk node's list; a SyncupDn removes it"
}

// beginDnSyncup marks a SyncupDn's converge as it arrives (SH30), before the
// syncup waits for the node write lock, and returns what ends the marks it
// made, nil when it made none. A request newer than the one held, or for a
// disk node the agent does not hold, marks the disk node and the node and
// cancels every read; a re-send at the held revision marks the disk node and
// cancels its read alone; a request the gates refuse marks nothing and cancels
// nothing, so that a request the worker re-sends every round keeps no read
// from ending; while the store's latest save failed, a request the gates admit
// marks the disk node alone and cancels nothing.
func (s *DnAgentServer) beginDnSyncup(
	key string,
	req *pb.SyncupDnRequest,
) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var held *pb.SyncupDnRequest
	if st := s.dns[key]; st != nil {
		held = st.req.Load()
	}
	if agent.GateRevision(held.GetRevision(), req.GetRevision()) != nil ||
		agent.ValidateExtentSize(req.GetExtentSize()) != nil {
		return nil
	}
	s.marks.BeginLocked(key, s.now())
	if s.store.SaveFailing() {
		return func() { s.endConverge(key) }
	}
	if held != nil && req.GetRevision() == held.GetRevision() {
		s.dns[key].obs.CancelReadLocked()
		return func() { s.endConverge(key) }
	}
	s.marks.BeginNodeLocked()
	for _, st := range s.dns {
		st.obs.CancelReadLocked()
	}
	for _, st := range s.sides {
		st.obs.CancelReadLocked()
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.marks.EndLocked(key)
		s.marks.EndNodeLocked()
	}
}

// endConverge ends the one mark a syncup or a converge made of key.
func (s *DnAgentServer) endConverge(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks.EndLocked(key)
}
