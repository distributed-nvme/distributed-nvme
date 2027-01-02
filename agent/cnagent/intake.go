package cnagent

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// msgInvalidStoredConf is the record of a request the conf gate refuses
// (architecture.md, Common validation), the string both roles and the
// worker share.
const msgInvalidStoredConf = "invalid stored conf"

func logError(ctx context.Context, msg string, err error) {
	slog.ErrorContext(ctx, msg, slog.String("error", err.Error()))
}

// ---------------------------------------------------------------------------
// SyncupCn
// ---------------------------------------------------------------------------

// syncupCn (cnagent.md CN4, CN7) is a SyncupCn under the node write lock: the
// revision gate (dnagent.md SH8), the save (SH5), the held request replaced,
// every cntlr whose pointer left the list dropped (its wanted objects to the
// prompt set, its request and chunk files removed, its lock entry dropped),
// then the CN's converge: the node sweep and the CN's rows. A converge that
// finds the node's dnv_tgt refused answers that the agent is starting and
// stores no observation; the saved request stays the desired state
// (cnagent.md CN38).
func (s *CnAgentServer) syncupCn(ctx context.Context,
	req *pb.SyncupCnRequest) *pb.SyncupCnReply {
	key := cnKey(req.GetClusterId(), req.GetCnId())
	st := s.getCn(key)
	var held *pb.SyncupCnRequest
	if st != nil {
		held = st.req.Load()
		if reject := agent.GateRevision(held.GetRevision(),
			req.GetRevision()); reject != nil {
			return &pb.SyncupCnReply{AgentReply: reject,
				Revision: held.GetRevision()}
		}
	}
	path := s.nf.LocalCnPath(req.GetClusterId(), req.GetCnId())
	if err := s.store.Save(ctx, path, req); err != nil {
		logError(ctx, "persisting cn state failed", err)
		return &pb.SyncupCnReply{AgentReply: agent.SaveFailedReply(err),
			Revision: held.GetRevision()}
	}
	saveAt := s.now()
	if st == nil {
		st = newCnState(req)
		s.putCn(key, st)
	} else {
		st.req.Store(req)
	}
	s.dropRemovedCntlrs(ctx, req)
	info, verdict, refused := s.convergeCn(ctx, st)
	if refused != "" {
		return &pb.SyncupCnReply{AgentReply: refusedReply(refused),
			ObsStamp: s.startingStamp(s.now())}
	}
	obs := s.storeCnObs(s.passCtx(ctx), st, req.GetRevision(), info,
		verdict.Reply())
	return &pb.SyncupCnReply{
		AgentReply: verdict.Reply(),
		Revision:   req.GetRevision(),
		CnInfo:     info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(saveAt),
	}
}

// syncupCnAdds is a newer SyncupCn that only adds cntlrs, under the node
// read lock and the CN's object lock: the gate, the save and the held
// request replaced as one, the
// CN's rows read again. It answers nil when, under its lock, the request
// is no such request any more; the caller then runs it under the write
// lock.
func (s *CnAgentServer) syncupCnAdds(ctx context.Context,
	req *pb.SyncupCnRequest) *pb.SyncupCnReply {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	key := cnKey(req.GetClusterId(), req.GetCnId())
	lock := s.locks.Obj(key)
	lock.Lock()
	defer lock.Unlock()
	st := s.getCn(key)
	if st == nil || !addsCntlrsOnly(st.req.Load(), req) {
		return nil
	}
	held := st.req.Load()
	path := s.nf.LocalCnPath(req.GetClusterId(), req.GetCnId())
	if err := s.store.Save(ctx, path, req); err != nil {
		logError(ctx, "persisting cn state failed", err)
		return &pb.SyncupCnReply{AgentReply: agent.SaveFailedReply(err),
			Revision: held.GetRevision()}
	}
	saveAt := s.now()
	st.req.Store(req)
	np := s.newNodePass(s.passCtx(ctx), st)
	np.reading = true
	if np.probe.ok() {
		np.sweepNode(false)
	}
	info := np.cnInfo(st)
	obs := s.storeCnObs(s.passCtx(ctx), st, req.GetRevision(), info,
		np.sweep.Reply())
	return &pb.SyncupCnReply{
		AgentReply: np.sweep.Reply(),
		Revision:   req.GetRevision(),
		CnInfo:     info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(saveAt),
	}
}

// dropRemovedCntlrs (cnagent.md CN7) drops every held cntlr of the CN whose
// pointer the request no longer lists: its wanted objects go to the prompt
// set, so the sweep removes them without the grace, its background tasks are
// cancelled (a waiter among them may wait for the node lock this call holds),
// its request and chunk files go, its state and lock entry are dropped. Its
// term file stays until nothing of its pool is left (sweep.go). The caller
// holds the node write lock.
func (s *CnAgentServer) dropRemovedCntlrs(ctx context.Context,
	req *pb.SyncupCnRequest) {
	for _, key := range s.cntlrKeysOf(req.GetClusterId(), req.GetCnId()) {
		st := s.getCntlr(key)
		if st == nil {
			continue
		}
		held := st.req.Load()
		ptr := held.GetCntlrPointer()
		if pointerKnown(req, ptr) {
			continue
		}
		s.notePrompt(s.wantedNames(held, nil))
		s.bg.cancelPrefix(bgPrefixOf(key))
		if err := s.removeCntlrFiles(ctx, held.GetClusterId(),
			held.GetCnId(), ptr); err != nil {
			logError(ctx, "removing a dropped cntlr's files failed", err)
		}
		s.dropCntlr(key)
		s.locks.DropObj(key)
	}
}

// bgPrefixOf is the name prefix of every background task of one cntlr: a
// task of a cntlr is named bgName(key, what).
func bgPrefixOf(cntlrKey string) string { return "cntlr/" + cntlrKey + "/" }

// bgName names a background task of a cntlr: a waiter, a responder, a
// hydrator, a scrub watch.
func bgName(cntlrKey, what string) string { return bgPrefixOf(cntlrKey) + what }

// ---------------------------------------------------------------------------
// SyncupCntlr
// ---------------------------------------------------------------------------

// syncupCntlr (cnagent.md CN40) is a SyncupCntlr under the node read lock and
// the cntlr's object lock: the gates (pointer, revision, term, conf), the save
// (SH5: a request whose save fails is refused, the held request kept), the
// held request replaced, what the new request no longer wants added to the
// prompt set, the confirmations it carries timed by its receipt, then the
// converge, whose observation it stores before it answers. A converge that
// finds the node's dnv_tgt refused answers that the agent is starting and
// stores no observation; the saved request stays the desired state
// (cnagent.md CN38). receipt is the agent's monotonic time when the call
// arrived: the time the lease wait counts from.
//
// A request at the held revision is saved and applied again: the worker
// sends one when a field it derives changes, the leg confirmations the sides
// report, the clones' source paths or the transfers' hosts (dnv-worker.md
// RW16; a request may change at an equal revision).
func (s *CnAgentServer) syncupCntlr(ctx context.Context, key string,
	req *pb.SyncupCntlrRequest, receipt time.Time) *pb.SyncupCntlrReply {
	st := s.getCntlr(key)
	var held uint64
	stored := s.cntlrFloor(key)
	if st != nil {
		held = st.req.Load().GetRevision()
		stored = held
	}
	if reply := s.gateCntlr(ctx, req, stored); reply != nil {
		return reply
	}
	ptr := req.GetCntlrPointer()
	path := s.nf.LocalCntlrPath(req.GetClusterId(), req.GetCnId(),
		ptr.GetSpId(), ptr.GetCntlrId())
	if err := s.store.Save(ctx, path, req); err != nil {
		logError(ctx, "persisting cntlr state failed", err)
		return &pb.SyncupCntlrReply{AgentReply: agent.SaveFailedReply(err),
			Revision: held}
	}
	saveAt := s.now()
	if st == nil {
		st = newCntlrState(req)
	} else {
		old := st.req.Load()
		s.notePrompt(setMinus(s.wantedNames(old, st),
			s.wantedNames(req, st)))
	}
	st.req.Store(req)
	st.receipt = receipt
	s.noteConfirmations(st, req, receipt)
	s.putCntlr(key, st)
	s.dropCntlrFloor(key)

	info, verdict, refused := s.convergeCntlr(ctx, key, st)
	if refused != "" {
		return &pb.SyncupCntlrReply{AgentReply: refusedReply(refused),
			ObsStamp: s.startingStamp(s.now())}
	}
	code := verdict.Reply()
	obs := s.storeCntlrObs(s.passCtx(ctx), st, req.GetRevision(), info, code)
	return &pb.SyncupCntlrReply{
		AgentReply: code,
		Revision:   req.GetRevision(),
		CntlrInfo:  info,
		BmInfoList: bitmapInfoList(st, req),
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(saveAt),
	}
}

// gateCntlr runs the gates of a SyncupCntlr against stored, the revision
// held for the cntlr (zero, or its floor, for one not held), and logs a
// conf refusal. It writes nothing else, so SyncupCntlr runs it under the
// node read lock before it takes the object lock of a cntlr not held.
func (s *CnAgentServer) gateCntlr(ctx context.Context,
	req *pb.SyncupCntlrRequest, stored uint64) *pb.SyncupCntlrReply {
	cn := s.getCn(cnKey(req.GetClusterId(), req.GetCnId()))
	reply, confErr := cntlrGates(cn, req, stored, s.termOf(cntlrKeyOf(req)))
	if confErr != nil {
		ptr := req.GetCntlrPointer()
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.Uint64("cluster_id", req.GetClusterId()),
			slog.Uint64("cn_id", req.GetCnId()),
			slog.Uint64("sp_id", ptr.GetSpId()),
			slog.Uint64("cntlr_id", ptr.GetCntlrId()),
			slog.String("error", confErr.Error()))
	}
	return reply
}

// cntlrGates (cnagent.md CN8) are the gates of a SyncupCntlr, in order: the
// CN's request must list the cntlr's pointer (a SyncupCn introduces it first);
// the revision must not be below the held one (SH8); the term must not be
// below the cntlr's term file's (term, nil: none), so that the agent never
// serves an older term again (ReplyCodeStaleTerm); the conf must be concrete
// and its NQNs well formed (validateCntlrConf). It returns the refusal, or
// nil, and the conf gate's error. It reads its arguments alone, takes no lock
// and writes nothing.
func cntlrGates(cn *cnState, req *pb.SyncupCntlrRequest, stored uint64,
	term *pb.StackTerm) (*pb.SyncupCntlrReply, error) {
	if cn == nil || !pointerKnown(cn.req.Load(), req.GetCntlrPointer()) {
		return &pb.SyncupCntlrReply{AgentReply: agent.UnknownObjectReply(
			"cntlr pointer %s not in the cn's list",
			cntlrPointerText(req.GetCntlrPointer()))}, nil
	}
	if reject := agent.GateRevision(stored, req.GetRevision()); reject != nil {
		return &pb.SyncupCntlrReply{AgentReply: reject, Revision: stored}, nil
	}
	if term != nil && req.GetTerm() < term.GetTerm() {
		return &pb.SyncupCntlrReply{
			AgentReply: &pb.AgentReply{
				Code: common.ReplyCodeStaleTerm,
				Details: fmt.Sprintf("term %d below the term %d the cntlr "+
					"holds", req.GetTerm(), term.GetTerm()),
			},
			Revision: stored,
		}, nil
	}
	if err := validateCntlrConf(req); err != nil {
		return &pb.SyncupCntlrReply{
			AgentReply: agent.InvalidConfReply("%v", err),
			Revision:   stored,
		}, err
	}
	return nil, nil
}

// validateCntlrConf is the conf gate of a cntlr request (architecture.md,
// Common validation): the bdev conf concrete and every NQN well formed.
func validateCntlrConf(req *pb.SyncupCntlrRequest) error {
	if err := agent.ValidateBdevConf(req.GetBdevConf()); err != nil {
		return err
	}
	return agent.ValidateCntlrNqns(req)
}

// bitmapInfoList is one BitmapInfo per clone of the request, its applied
// chunks (architecture.md, Bitmap push protocol); nil with no clone.
func bitmapInfoList(st *cntlrState, req *pb.SyncupCntlrRequest) []*pb.BitmapInfo {
	var out []*pb.BitmapInfo
	for _, c := range req.GetCloneList() {
		bi := &pb.BitmapInfo{ResId: c.GetCloneId()}
		if set := st.chunks[c.GetCloneId()]; set != nil {
			for _, id := range set.Ids() {
				bi.ChunkIdList = append(bi.ChunkIdList, &pb.BmChunkId{
					SrcSliceIdx: id.SliceIdx, BmIdx: id.BmIdx})
			}
		}
		out = append(out, bi)
	}
	return out
}

// noteConfirmations (cnagent.md CN40) times the confirmations a request
// carries: for each leg confirmed at the request's term for this cntlr's host
// NQN of that term, the receipt of the first request at that term that carried
// it. A request at a higher term starts the times again; one at a lower term
// than the held times' changes nothing (the term gate refuses it anyway). The
// caller holds the object lock or the node write lock.
func (s *CnAgentServer) noteConfirmations(st *cntlrState,
	req *pb.SyncupCntlrRequest, receipt time.Time) {
	term := req.GetTerm()
	if term < st.confirmTerm {
		return
	}
	if term > st.confirmTerm {
		st.confirmTerm = term
		st.confirmAt = map[uint64]time.Time{}
	}
	ptr := req.GetCntlrPointer()
	host := s.nf.CntlrHostNqn(req.GetClusterId(), ptr.GetSpId(),
		ptr.GetCntlrId(), term)
	for legId, f := range req.GetLegIdToFence() {
		if f.GetTerm() != term || f.GetHostNqn() != host {
			continue
		}
		if _, ok := st.confirmAt[legId]; !ok {
			st.confirmAt[legId] = receipt
		}
	}
}

// ---------------------------------------------------------------------------
// What a request wants, the prompt set and the sweep's grace
// ---------------------------------------------------------------------------

// wantedNames (cnagent.md CN21) are the names of the node's objects a request
// wants, by its role and level (layersOf): its host-facing and transfer
// subsystems, their gates, and for a primary its leg controllers (the groups'
// legs and the joining legs), mirrors, concats, stores, volume lvols
// (aliases), stripes, and its clones' source controllers and member views, but
// those of a clone st holds detached and of a clone whose volume the request
// does not name (a clone latched for deletion whose volume went). st may be
// nil.
func (s *CnAgentServer) wantedNames(req *pb.SyncupCntlrRequest,
	st *cntlrState) map[string]struct{} {
	out := map[string]struct{}{}
	add := func(name string) { out[name] = struct{}{} }
	nf := s.nf
	c, cn := req.GetClusterId(), req.GetCnId()
	sp := req.GetCntlrPointer().GetSpId()
	primary := req.GetCntlr().GetPrimary()
	L := layersOf(primary, req.GetSpLevel())
	if L.has(layerSubsystem) {
		for nqn := range req.GetNqnToSubsystem() {
			add(nqn)
		}
		for _, x := range req.GetXferList() {
			add(nf.XferNqn(c, sp, x.GetXferId()))
		}
	}
	if L.has(layerNamespaces) {
		for _, ss := range req.GetNqnToSubsystem() {
			for _, ns := range ss.GetNsList() {
				add(nf.GateName(c, cn, sp, ns.GetNsId()))
			}
		}
		for _, x := range req.GetXferList() {
			add(nf.XferGateName(c, cn, sp, x.GetXferId()))
		}
	}
	if !primary {
		return out
	}
	ids := sliceIds(req)
	if L.has(layerLegs) {
		for _, l := range legsOf(req) {
			add(nf.LegCtrlrName(c, cn, sp, l.leg.GetLegId()))
		}
	}
	for _, g := range allGroups(req) {
		if L.has(layerMirrors) {
			add(nf.MirrorName(c, cn, sp, g.grp.GetGrpId()))
		}
	}
	for _, id := range ids {
		if L.has(layerConcats) {
			add(nf.ConcatName(c, cn, sp, id))
		}
		if L.has(layerStores) {
			add(nf.SliceStoreName(c, sp, id))
			for _, td := range req.GetTdList() {
				add(nf.VolumeAlias(c, sp, id, td.GetTdId()))
			}
		}
	}
	if !L.has(layerStores) {
		return out
	}
	if len(ids) > 1 {
		for _, td := range req.GetTdList() {
			add(nf.StripeName(c, cn, sp, td.GetTdId()))
		}
	}
	for _, cl := range req.GetCloneList() {
		if st != nil && cloneDetached(st, cl.GetCloneId()) ||
			tdOf(req, cl.GetDstTdId()) == nil {
			continue
		}
		td := cl.GetDstTdId()
		add(nf.CloneSrcCtrlrName(c, cn, sp, td))
		// The member views are one per slice of the clone's own pool.
		if n := len(ids); n > 1 {
			for i := range n {
				add(nf.CloneViewName(c, cn, sp, td, uint32(i)))
			}
		}
	}
	return out
}

// cloneDetached reports whether the clones' steps hold the clone detached.
func cloneDetached(st *cntlrState, cloneId uint64) bool {
	st.bgMu.Lock()
	defer st.bgMu.Unlock()
	return st.cloneInfo[cloneId].GetDetached()
}

func setMinus(a, b map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	for k := range a {
		if _, ok := b[k]; !ok {
			out[k] = struct{}{}
		}
	}
	return out
}

// notePrompt adds names to the prompt set: objects a syncup stopped
// wanting, which the sweep removes at once.
func (s *CnAgentServer) notePrompt(names map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range names {
		s.prompt[name] = struct{}{}
	}
}

// prompted reports whether the sweep removes name without the grace.
func (s *CnAgentServer) prompted(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.prompt[name]
	return ok
}

// pastGrace (cnagent.md CN21) reports whether the sweep may remove an object
// no held request wants: named in the prompt set, or first seen by this
// process common.OrphanGrace ago or more, on the monotonic clock. A first
// sighting is recorded now.
func (s *CnAgentServer) pastGrace(name string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.prompt[name]; ok {
		return true
	}
	first, ok := s.seen[name]
	if !ok {
		s.seen[name] = now
		return false
	}
	return now.Sub(first) >= common.OrphanGrace
}

// forgetGone keeps, of the prompt set and the first sightings, only the
// names of objects present on the node (present answers whether the
// listing holds name and whether it answered): an object the node no
// longer holds is forgotten, so that its name made again starts a new
// grace, and a listing that did not answer forgets nothing.
func (s *CnAgentServer) forgetGone(present func(name string) (bool, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range []map[string]struct{}{s.prompt} {
		for name := range m {
			if here, known := present(name); known && !here {
				delete(m, name)
			}
		}
	}
	for _, name := range slices.Collect(maps.Keys(s.seen)) {
		if here, known := present(name); known && !here {
			delete(s.seen, name)
		}
	}
}
