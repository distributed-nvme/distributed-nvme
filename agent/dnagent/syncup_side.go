package dnagent

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// SyncupSide applies a side's request (DN35): under the node read lock and the
// side's object lock, the gates (the side's pointer in its disk node's list,
// the revision, the side conf), the save of the request, then the converge of
// the side (convergeSide): its lvol, its export, its pool's fence. It marks
// its converge as it arrives and cancels the side's running read
// (beginSideSyncup). A request the gates refuse for a side the agent does not
// hold is answered under the node read lock alone, so it leaves no lock entry
// behind.
func (s *DnAgentServer) SyncupSide(
	ctx context.Context,
	req *pb.SyncupSideRequest,
) (*pb.SyncupSideReply, error) {
	if s.starting() {
		return &pb.SyncupSideReply{AgentReply: s.startingReply(),
			ObsStamp: s.startingStamp()}, nil
	}
	key := sideKeyOf(req)
	if s.beginSideSyncup(key, req) {
		defer s.endConverge(key)
	}
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	if s.getSide(key) == nil {
		if reply := s.gateSide(ctx, req, s.sideFloor(key)); reply != nil {
			return reply, nil
		}
	}
	objLock := s.locks.Obj(key)
	objLock.Lock()
	defer objLock.Unlock()
	return s.syncupSide(ctx, key, req), nil
}

// sideFloor is the revision a SyncupSide of a side the agent does not hold
// must reach: the revision of its side file the startup pass skipped with
// its disk node, zero for any other.
func (s *DnAgentServer) sideFloor(key string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sideFloors[key].revision
}

// syncupSide is SyncupSide under the node read lock and the side's object
// lock.
func (s *DnAgentServer) syncupSide(
	ctx context.Context,
	key string,
	req *pb.SyncupSideRequest,
) *pb.SyncupSideReply {
	st := s.getSide(key)
	stored := s.sideFloor(key)
	if st != nil {
		stored = st.req.Load().GetRevision()
	}
	if reply := s.gateSide(ctx, req, stored); reply != nil {
		return reply
	}
	octx := s.opCtx(ctx)
	spId, _, sideId := sideIds(req)
	path := s.nf.LocalSidePath(req.GetClusterId(), req.GetDnId(), spId, sideId)
	if err := s.store.Save(octx, path, req); err != nil {
		slog.ErrorContext(octx, "persisting side state failed",
			slog.String("path", path), slog.String("error", err.Error()))
		var held uint64
		if st != nil {
			held = st.req.Load().GetRevision()
		}
		return &pb.SyncupSideReply{AgentReply: agent.SaveFailedReply(err),
			Revision: held}
	}
	savedAt := s.now()
	if st == nil {
		st = &sideState{tracker: agent.NewResTracker()}
	}
	st.req.Store(req)
	s.mu.Lock()
	s.sides[key] = st
	delete(s.sideFloors, key)
	s.mu.Unlock()

	dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
	s.readTestHooks(octx)
	defer st.tracker.Bind(octx)()
	info, res, refused := s.convergeSide(octx, st, dn, true)
	if refused != "" {
		return &pb.SyncupSideReply{AgentReply: s.refusedReply(refused),
			ObsStamp: s.startingStamp()}
	}
	reply := res.Reply()
	obs := storeObs(s, octx, &st.obs, info, reply, req.GetRevision())
	return &pb.SyncupSideReply{
		AgentReply: reply,
		Revision:   req.GetRevision(),
		SideInfo:   info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(savedAt),
	}
}

// gateSide gates a side's request against stored, the revision the agent
// holds for the side or its floor: the side's pointer must be in its disk
// node's list, the revision must not be stale, and the side conf usable
// (sideConfErr). It returns the refusal, nil when the request passes.
func (s *DnAgentServer) gateSide(
	ctx context.Context,
	req *pb.SyncupSideRequest,
	stored uint64,
) *pb.SyncupSideReply {
	dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
	reply, confErr := sideGates(dn, req, stored)
	if confErr != nil {
		ptr := req.GetSidePointer()
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.Uint64("cluster_id", req.GetClusterId()),
			slog.Uint64("dn_id", req.GetDnId()),
			slog.Uint64("sp_id", ptr.GetSpId()),
			slog.Uint64("side_id", ptr.GetSideId()),
			slog.String("error", confErr.Error()))
	}
	return reply
}

// sideGates is gateSide's gating against dn, the state of the side's disk
// node, nil for one the agent does not hold. It reads nothing but dn's
// request and writes nothing, so beginSideSyncup runs it under mu.
func sideGates(
	dn *dnState,
	req *pb.SyncupSideRequest,
	stored uint64,
) (*pb.SyncupSideReply, error) {
	if dn == nil || !pointerKnown(dn.req.Load(), req.GetSidePointer()) {
		return &pb.SyncupSideReply{
			AgentReply: agent.UnknownObjectReply(
				"side pointer %s not in the dn's list",
				sidePointerText(req.GetSidePointer())),
		}, nil
	}
	if reject := agent.GateRevision(stored, req.GetRevision()); reject != nil {
		return &pb.SyncupSideReply{AgentReply: reject, Revision: stored}, nil
	}
	if err := sideConfErr(req, dn.req.Load().GetExtentSize()); err != nil {
		return &pb.SyncupSideReply{
			AgentReply: agent.InvalidConfReply("%v", err),
			Revision:   stored,
		}, err
	}
	return nil, nil
}

// sideConfErr refuses a side conf the worker cannot have sent (DN35): no
// extent, a side larger than a 64-bit size, a disk node with no extent size, a
// fence of another shape than the pool's term and its primary's host NQN of
// that term (agent.ValidateSideFence).
func sideConfErr(req *pb.SyncupSideRequest, extentSize uint64) error {
	extCnt := req.GetSideConf().GetExtCnt()
	if extCnt == 0 {
		return fmt.Errorf("%s: side_conf.ext_cnt is zero",
			msgInvalidStoredConf)
	}
	if err := agent.ValidateExtentSize(extentSize); err != nil {
		return err
	}
	if extCnt > ^uint64(0)/extentSize {
		return fmt.Errorf("%s: side_conf.ext_cnt %d of %d-byte extents "+
			"overflows", msgInvalidStoredConf, extCnt, extentSize)
	}
	return agent.ValidateSideFence(req)
}

// convergeSide converges, or with mutate false reads, one side (DN35 to DN47):
// the data plane, the side's lvol, its export, its pool's fence. It answers
// the side's info and its verdict: OK, or the failures a later pass may cure,
// named as leftovers are. A process the agent does not trust stops it before
// any other call: it answers why, with no info. The caller holds the node read
// lock and the side's object lock, with the side's tracker bound to ctx.
func (s *DnAgentServer) convergeSide(
	ctx context.Context,
	st *sideState,
	dn *dnState,
	mutate bool,
) (*pb.SideInfo, *agent.SweepResult, string) {
	req := st.req.Load()
	res := &agent.SweepResult{}
	d := s.idsOf(req.GetClusterId(), req.GetDnId())
	t := st.tracker
	spId, legId, sideId := sideIds(req)
	alias := d.sideAlias(spId, sideId)
	nqn := d.legNqn(spId, legId)
	if dn == nil {
		return &pb.SideInfo{
			SideInfo:   t.Err(resKeySide, alias, "its disk node is not held"),
			ExportInfo: t.Err(resKeyExport, nqn, "its disk node is not held"),
		}, res, ""
	}
	extentSize := dn.req.Load().GetExtentSize()
	if err := sideConfErr(req, extentSize); err != nil {
		return &pb.SideInfo{
			SideInfo:   t.Err(resKeySide, alias, err.Error()),
			ExportInfo: t.Err(resKeyExport, nqn, err.Error()),
		}, res, ""
	}
	if _, refused := s.seeDataPlane(ctx); refused != "" {
		return nil, res, refused
	}
	l := s.list(ctx, d)
	lv, sideRow, sideErr := s.ensureSide(ctx, t, d, l, req, extentSize, mutate)
	if sideErr != nil {
		res.Fail(alias, sideErr)
	}
	exportBdev := alias
	var ex exportStep
	if lv != nil && exported(req) {
		bdev, err := s.wrapSide(ctx, d, l, req, lv, mutate)
		if err != nil {
			ex = exportStep{nqn: nqn, wanted: true, failed: err,
				row: t.Err(resKeyExport, nqn, err.Error())}
		} else {
			exportBdev = bdev
		}
	}
	if ex.row == nil {
		ex = s.ensureExport(ctx, t, d, l, req, lv, exportBdev, mutate)
	}
	if ex.failed != nil {
		res.Fail(nqn, ex.failed)
	}
	fs := s.ensureFence(ctx, d, l, spId, mutate)
	info := &pb.SideInfo{
		SideInfo:   sideRow,
		ExportInfo: s.exportRow(t, d, l, ex, fs, mutate),
		Fence:      fenceInfo(fs.rec),
		Ready:      lv != nil,
	}
	if !mutate {
		nameMissing(res, info.GetSideInfo(), info.GetExportInfo())
	}
	switch {
	case fs.err != nil:
		res.Fail("fence of pool "+fmt.Sprintf("%016x", spId), fs.err)
	case fs.waits != "" && !fs.waiter:
		// Nothing goes on with this fence: no waiter of it runs, and the
		// worker's next SyncupSide resumes it.
		res.Fail("fence of pool "+fmt.Sprintf("%016x", spId),
			fmt.Errorf("%s", fs.waits))
	}
	res.Log(ctx, slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn),
		slog.Uint64("sp_id", spId), slog.Uint64("side_id", sideId))
	return info, res, ""
}

// nameMissing names, in a read's verdict, each row the read found MISSING for
// a reason other than the pool's level (DN47; SH31): an object the desired
// state wants and the node lacks, which a re-sent syncup of the same scope
// builds. The worker re-sends a syncup on a round's code, never on its rows,
// so a read that did not name it would leave it missing until the next
// revision.
func nameMissing(res *agent.SweepResult, rows ...*pb.ResInfo) {
	for _, row := range rows {
		if row.GetStatus() == pb.ResStatus_RES_STATUS_MISSING &&
			row.GetReason() != pb.ResReason_RES_REASON_SP_LEVEL {
			res.Fail(row.GetResName(), errMissing{row.GetDetails()})
		}
	}
}

// errMissing is a row a read found MISSING, which a re-sent syncup builds.
type errMissing struct{ details string }

func (e errMissing) Error() string {
	return e.details + "; a re-sent syncup builds it"
}

// exportRow is a side's export row once the fence step ran: the fence's
// refusal, before all else; the export step's own row when it decided one;
// the fence's failure; MISSING while the leg subsystem is not made; PENDING
// while the fence waits, which it does whenever its record is not confirmed
// (unconfirmedWaits); MISSING in a read that finds the fence's host not
// admitted; OK otherwise.
func (s *DnAgentServer) exportRow(
	t *agent.ResTracker,
	d dnIds,
	l *listing,
	ex exportStep,
	fs fenceStep,
	mutate bool,
) *pb.ResInfo {
	nqn := ex.nqn
	switch {
	case fs.refusal != "":
		return t.Err(resKeyExport, nqn, fs.refusal)
	case ex.row != nil:
		return ex.row
	case fs.err != nil:
		return t.Err(resKeyExport, nqn, ex.text+fs.err.Error())
	case !ex.built:
		return t.Missing(resKeyExport, nqn, "the leg subsystem is not made")
	case fs.waits != "":
		return t.Set(resKeyExport, nqn, pb.ResStatus_RES_STATUS_PENDING,
			ex.text+fs.text+fs.waits)
	}
	host := fs.rec.GetHostNqn()
	if fs.rec == nil {
		return t.Ok(resKeyExport, nqn, ex.text+"exported; admits no host: "+
			"the pool has no fence")
	}
	if !mutate {
		hosts := hostsOf(l.subs[nqn])
		if len(hosts) != 1 || hosts[0] != host {
			return t.Missing(resKeyExport, nqn, fmt.Sprintf("admits %v, "+
				"the fence's host is %s", hosts, host))
		}
	}
	return t.Ok(resKeyExport, nqn, fmt.Sprintf("%s%sexported; admits %s "+
		"(term %d)", ex.text, fs.text, host, fs.rec.GetTerm()))
}

// beginSideSyncup marks a SyncupSide's converge of the side key as it arrives
// (SH30), before it waits for any lock, and cancels the side's running read in
// the same hold of mu. A request the gates refuse against the request the
// agent holds marks nothing and cancels nothing, so that a refused request the
// worker re-sends every round keeps no read from ending; while the store's
// latest save failed, a request the gates admit marks the side and cancels
// nothing. It reports whether it marked.
func (s *DnAgentServer) beginSideSyncup(
	key string,
	req *pb.SyncupSideRequest,
) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.sides[key]
	if st != nil {
		dn := s.dns[dnKey(req.GetClusterId(), req.GetDnId())]
		if reply, _ := sideGates(dn, req,
			st.req.Load().GetRevision()); reply != nil {
			return false
		}
	}
	s.marks.BeginLocked(key, s.now())
	if st != nil && !s.store.SaveFailing() {
		st.obs.CancelReadLocked()
	}
	return true
}
