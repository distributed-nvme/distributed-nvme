package cnagent

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Prepare hands the server the process's ctx and begins its startup state,
// before agent.Serve opens the gRPC listener (dnagent.md SH33): every RPC
// goroutine then reads the rootCtx Reconcile keeps, and every reply says
// whether the agent started after a reboot of its machine.
func (s *CnAgentServer) Prepare(ctx context.Context) {
	s.rootCtx = ctx
	s.rootSet = true
	rebooted, bootId := agent.SeeBoot(ctx, s.store, agent.StoreFileBootCn)
	s.bootId = bootId
	s.startup.Begin(s.now(), rebooted)
}

// Reconcile is the SH1 startup pass (CN2): load the local store — while a
// cn-* file does not load, no cntlr or chunk whose CN is not loaded is loaded
// or deleted, and while a cntlr-* file does not load, neither is a chunk
// whose cntlr is not loaded but whose loaded CN still names that cntlr —
// converge every loaded CN's base state (architecture.md, Controller node,
// common), tear down cntlrs whose pointer left their CN's list, run each CN's
// node-level sweep, and then converge the rest — which, per CN18,
// re-creates over its clone meta group's metadata any clone whose dm-clone is
// gone (after a CN reboot the group is assembled again first, CN12) and
// finishes one whose dm-clone the dead agent left with hydration off; after a
// plain agent restart a clone whose build had enabled hydration converges as
// a no-op. It runs under the node write lock with the caller's
// startup trace id (SH2), and fails only when the local store itself is
// unreadable (SH3). The probers (CN11) and the path watchers (CN10) mint a
// fresh trace id per round, and a background disconnect of a pass that had
// none mints its own. It ends the agent's start as it returns nil
// (dnagent.md SH33).
func (s *CnAgentServer) Reconcile(ctx context.Context) error {
	if !s.rootSet {
		s.rootCtx = ctx
	}
	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()

	// The probe kind is listed so that List removes an interrupted probe
	// write, and a probe file whose removal a probe did not get to goes too:
	// nothing reads it, and it holds room the store may need (CN28).
	files, err := s.store.List(ctx, agent.StoreKindCn, agent.StoreKindCntlr,
		agent.StoreKindCloneBm, agent.StoreKindCnProbe, agent.StoreKindTorn,
		agent.StoreKindTerm, agent.StoreFileBootCn)
	if err != nil {
		return err
	}
	if probes := files[agent.StoreKindCnProbe]; len(probes) > 0 {
		if err := s.store.Remove(ctx, probes...); err != nil {
			slog.ErrorContext(ctx, agent.MsgProbeRemoveFailed,
				slog.String("error", err.Error()))
		}
	}

	// unreadCn is set when a cn-* file did not load. Such a file names no CN
	// — the ids come from the decoded request, never from the file name
	// (SH6) — so any cntlr whose CN is not loaded may be one its list still
	// names, and nothing read here proves that it left that list.
	unreadCn := false
	for _, path := range files[agent.StoreKindCn] {
		req := &pb.SyncupCnRequest{}
		if err := s.store.LoadAtStart(ctx, path, req, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable cn state file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			unreadCn = true
			continue
		}
		s.putCn(cnKey(req.GetClusterId(), req.GetCnId()), newCnState(req))
	}
	// unreadParent reports whether a cntlr or a chunk of the CN (clusterId,
	// cnId) goes with a cn-* file that did not load: its CN is not loaded
	// while such a file exists. Those are skipped with their CN — neither
	// loaded nor deleted, so nothing of them is converged, swept or applied.
	// Loading them would hand them to the pointer-absent branch below, which
	// reads a missing CN as "this cntlr left its parent's list" and deletes
	// the cntlr's request and chunks for want of a list that could not be
	// read. Out of memory, the CN and each such cntlr answer their Check
	// rounds with UnknownObject, so the worker re-sends the SyncupCn, which
	// rewrites the file, and then each SyncupCntlr, which CN8 admits once
	// that SyncupCn has put its pointer back, and only at the revision of
	// its skipped file or above (cntlrFloor).
	unreadParent := func(clusterId, cnId uint64) bool {
		return unreadCn && s.getCn(cnKey(clusterId, cnId)) == nil
	}
	// unreadCntlr is unreadCn one level down: set when a cntlr-* file did not
	// load, which names no cntlr either.
	unreadCntlr := false
	for _, path := range files[agent.StoreKindCntlr] {
		req := &pb.SyncupCntlrRequest{}
		if err := s.store.LoadAtStart(ctx, path, req, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable cntlr state file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			unreadCntlr = true
			continue
		}
		ptr := req.GetCntlrPointer()
		if unreadParent(req.GetClusterId(), req.GetCnId()) {
			slog.WarnContext(ctx,
				"skipping cntlr state file of an unloaded cn",
				slog.String("path", path),
				slog.Uint64("cluster_id", req.GetClusterId()),
				slog.Uint64("cn_id", req.GetCnId()))
			// Its revision stays as the floor of the cntlr's revision gate
			// (CN8): a request older than the file is refused while the
			// process holds no request of the cntlr, as the file holds a
			// desired state newer than that request.
			s.setCntlrFloor(cntlrKey(req.GetClusterId(), req.GetCnId(),
				ptr.GetSpId(), ptr.GetCntlrId()), req.GetRevision())
			continue
		}
		s.putCntlr(cntlrKey(req.GetClusterId(), req.GetCnId(),
			ptr.GetSpId(), ptr.GetCntlrId()), newCntlrState(req))
	}

	// Bitmap chunks name their own cntlr and their own (src_slice_idx,
	// bm_idx), so both the owner and the address are decoded from the
	// persisted request — the file name is only an address, the content is
	// authoritative. They are loaded **before** the converge, which is what
	// lets a (re)built dm-clone re-apply them in the same pass (CN18 step 4).
	// A chunk whose cntlr is not loaded is an orphan unless it goes with a
	// cn-* file that did not load (unreadParent), or with a cntlr-* file that
	// did not load while its loaded CN still names its cntlr (below).
	var orphans []string
	for _, path := range files[agent.StoreKindCloneBm] {
		chunk := &pb.PushCloneBitmapRequest{}
		if err := s.store.LoadAtStart(ctx, path, chunk, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable bitmap chunk file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			continue
		}
		// Not an orphan: nothing read here proves its cntlr gone.
		if unreadParent(chunk.GetClusterId(), chunk.GetCnId()) {
			slog.WarnContext(ctx,
				"skipping bitmap chunk file of an unloaded cn",
				slog.String("path", path),
				slog.Uint64("cluster_id", chunk.GetClusterId()),
				slog.Uint64("cn_id", chunk.GetCnId()))
			continue
		}
		ptr := chunk.GetCntlrPointer()
		st := s.getCntlr(cntlrKey(chunk.GetClusterId(), chunk.GetCnId(),
			ptr.GetSpId(), ptr.GetCntlrId()))
		// Nor, while a cntlr-* file did not load, is a chunk whose cntlr is
		// not loaded but whose loaded CN still names that cntlr: the file may
		// be this cntlr's, so nothing read here proves the cntlr gone. A
		// chunk whose CN no longer names its cntlr is an orphan whatever
		// cntlr-* file failed to decode — the cntlr left the list, and its
		// chunks go with it (SH7) — and so is one whose CN is not loaded
		// (with no cn-* file unread, see above), which reads as a list that
		// names no cntlr.
		if st == nil && unreadCntlr {
			cn := s.getCn(cnKey(chunk.GetClusterId(), chunk.GetCnId()))
			if cn != nil && pointerKnown(cn.loadReq(), ptr) {
				slog.WarnContext(ctx,
					"skipping bitmap chunk file of an unloaded cntlr",
					slog.String("path", path),
					slog.Uint64("sp_id", ptr.GetSpId()),
					slog.Uint64("cntlr_id", ptr.GetCntlrId()))
				continue
			}
		}
		if st == nil || findClone(st.loadReq(), chunk.GetCloneId()) == nil {
			orphans = append(orphans, path)
			continue
		}
		st.chunkSet(chunk.GetCloneId()).Put(agent.CloneChunkKey{
			SliceIdx: chunk.GetSrcSliceIdx(),
			BmIdx:    chunk.GetBmIdx(),
		}, chunk.GetBitmap())
	}
	if len(orphans) > 0 {
		if err := s.store.Remove(ctx, orphans...); err != nil {
			slog.ErrorContext(ctx, "removing orphan bitmap chunks failed",
				slog.String("error", err.Error()))
		}
	}
	s.loadTornMarks(ctx, files[agent.StoreKindTorn], unreadParent,
		unreadCntlr)
	s.loadStackTerms(ctx, files[agent.StoreKindTerm], unreadParent,
		unreadCntlr)

	cnInfos := make(map[string]*pb.CnInfo)
	for _, key := range s.cnKeys() {
		cnInfos[key] = s.convergeCn(ctx, s.getCn(key))
	}
	// A cntlr whose pointer has left its parent's list is FORGOTTEN here —
	// file, chunks, memory entry and object lock — without any attempt to
	// remove its resources. That is safe because the node-level sweep below
	// finds those resources by name, so a removal that fails is found again
	// by the next sweep instead of being forgotten with the file. A missing
	// CN reads as a list that names no cntlr — unless a cn-* file did not
	// load, and then its cntlrs never got this far (unreadParent).
	for _, key := range s.allCntlrKeys() {
		st := s.getCntlr(key)
		req := st.loadReq()
		cn := s.getCn(cnKey(req.GetClusterId(), req.GetCnId()))
		if cn == nil ||
			!pointerKnown(cn.loadReq(), req.GetCntlrPointer()) {
			s.dropCntlrState(ctx, key, st)
		}
	}
	// The node-level sweep (CN2). It can run before the cntlr converges
	// because its wanted set comes from the stored REQUESTS, not from what
	// happens to exist: the source of a clone this pass is about to (re)build is named
	// by its cntlr's clone_list already.
	//
	// Each CN's observation is its converge's rows with the code of its
	// node-level sweep, as a SyncupCn's reply would carry them, and each
	// cntlr's its converge's (dnagent.md SH28).
	for _, key := range s.cnKeys() {
		st := s.getCn(key)
		sweep := s.sweepCn(ctx, st, true, nil)
		s.storeCnObs(ctx, st, st.loadReq().GetRevision(), cnInfos[key],
			sweep.Reply())
	}
	for _, key := range s.allCntlrKeys() {
		st := s.getCntlr(key)
		info, sweep := s.convergeCntlr(ctx, st)
		s.storeCntlrObs(ctx, st, st.loadReq().GetRevision(), info,
			sweep.Reply())
	}
	// SH33: the boot this start began under is saved only now, so a start
	// that dies before here leaves the next one to report the reboot too.
	agent.KeepBoot(ctx, s.store, agent.StoreFileBootCn, s.bootId)
	s.startup.End()
	s.startStoreTest()
	return nil
}

// loadTornMarks is the startup reconcile's load of the torn marks' files
// (CN2, CN14): each names its cntlr by its content, never by its name
// (dnagent.md SH6), and its marks go into that cntlr's tornTds, saved as
// they stand. It runs after the cntlr files are loaded and before any
// converge, whose keepTornMarks then drops the marks the request no longer
// wants. A file whose cntlr is not loaded goes, as an orphan bitmap chunk
// does, unless it goes with a cn-* file that did not load (unreadParent), or
// with a cntlr-* file that did not load while its loaded CN still names its
// cntlr (unreadCntlr): nothing read then proves its cntlr gone. A file that
// does not load is logged and left, and names no cntlr; the drop of its
// cntlr (dropCntlrState) removes it by its name.
func (s *CnAgentServer) loadTornMarks(
	ctx context.Context,
	paths []string,
	unreadParent func(clusterId, cnId uint64) bool,
	unreadCntlr bool,
) {
	var orphans []string
	for _, path := range paths {
		marks := &pb.TornMarks{}
		if err := s.store.LoadAtStart(ctx, path, marks, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable torn marks file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			continue
		}
		if unreadParent(marks.GetClusterId(), marks.GetCnId()) {
			continue
		}
		ptr := marks.GetCntlrPointer()
		st := s.getCntlr(cntlrKey(marks.GetClusterId(), marks.GetCnId(),
			ptr.GetSpId(), ptr.GetCntlrId()))
		if st == nil && unreadCntlr {
			cn := s.getCn(cnKey(marks.GetClusterId(), marks.GetCnId()))
			if cn != nil && pointerKnown(cn.loadReq(), ptr) {
				continue
			}
		}
		if st == nil {
			orphans = append(orphans, path)
			continue
		}
		for _, tdId := range marks.GetTdIdList() {
			st.tornTds[tdId] = true
		}
	}
	if len(orphans) > 0 {
		if err := s.store.Remove(ctx, orphans...); err != nil {
			slog.ErrorContext(ctx, "removing orphan torn marks files failed",
				slog.String("error", err.Error()))
		}
	}
}

// syncupCn implements CN4-CN7. The node write lock is held by the caller. A
// request the gate refuses, or whose save fails (dnagent.md SH5), stores no
// observation; a saved one stores its converge's, unless its call is cut
// off, before the caller lets go of the lock (dnagent.md SH28).
func (s *CnAgentServer) syncupCn(
	ctx context.Context,
	req *pb.SyncupCnRequest,
) *pb.SyncupCnReply {
	key := cnKey(req.GetClusterId(), req.GetCnId())
	st := s.getCn(key)
	var stored uint64
	if st != nil {
		stored = st.loadReq().GetRevision()
	}
	if reject := agent.GateRevision(stored, req.GetRevision()); reject != nil {
		return &pb.SyncupCnReply{AgentReply: reject, Revision: stored}
	}

	// The cn file is persisted as soon as the gate admits the request,
	// BEFORE it becomes the desired state and before the sweep (CN7). The
	// sweep is what removes the resources of a cntlr whose pointer has just
	// left the list, and it can block for the whole failfast window on a dead
	// leg; with the new list on disk first, a crash or a cancellation in that
	// window is nothing but a startup sweep, never a Reconcile that rebuilds
	// the cntlr from a stale list against sides that no longer exist. A
	// request whose save fails is refused at the revision the agent holds,
	// zero for a CN it does not hold: it does not become the desired state, a
	// CN the agent does not hold stays unknown, and nothing is converged,
	// dropped or swept, so the cn file keeps the pointer list of the last
	// request the agent accepted, unless only the directory fsync after the
	// rename failed: the file then holds this request, which a restart
	// converges and the worker wants anyway. Were the request held in memory
	// over a failed save, a cntlr only its list names would pass CN8's
	// pointer gate and be built, and the next Reconcile, reading the older
	// list, would forget that cntlr and its sweep remove the devices its
	// hosts use. The worker sends the request again as dnagent.md SH5 says
	// (dnv-worker.md RW4, RW12).
	path := s.nf.LocalCnPath(req.GetClusterId(), req.GetCnId())
	if err := s.store.Save(ctx, path, req); err != nil {
		slog.ErrorContext(ctx, "persisting cn state failed",
			slog.String("path", path),
			slog.String("error", err.Error()))
		return &pb.SyncupCnReply{
			AgentReply: agent.SaveFailedReply(err),
			Revision:   stored,
		}
	}
	saveAt := s.now()
	var prev *pb.SyncupCnRequest
	if st == nil {
		st = newCnState(req)
	} else {
		prev = st.loadReq()
		st.storeReq(req)
	}
	s.putCn(key, st)

	info := s.convergeCn(ctx, st)
	s.dropRemovedCntlrs(ctx, prev, req)
	code := s.sweepCn(ctx, st, true, nil).Reply()
	// The converge's observation, stored under the node write lock before
	// the reply is built (dnagent.md SH28): the next round answers from it.
	obs := s.storeCnObs(ctx, st, req.GetRevision(), info, code)

	return &pb.SyncupCnReply{
		AgentReply: code,
		Revision:   req.GetRevision(),
		CnInfo:     info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(saveAt),
	}
}

// syncupCnAdds is a SyncupCn that only adds cntlrs to the CN's held request
// (addsCntlrsOnly; cnagent.md CN1, CN4 to CN7): under the node read lock and
// the CN's addsMu it runs the revision gate again, saves the request first
// (CN7), holds it, and then does what a read of the CN does (refreshCn): it
// probes the base state without writing it and takes the node sweep's
// read-only verdict, which it stores as the CN's observation and replies.
// It writes nothing on the node and removes nothing: that is what the write
// lock is for, while cntlr converges run beside it under the read lock. A
// base state the probe reads wrong (dnagent.md SH31) or a leftover the
// verdict names gives a code that is not zero, and the request the worker
// sends again at the held revision runs under the write lock (syncupCn).
// It returns nil for a request that is no longer such a request once it
// holds its locks, another syncup having landed meanwhile, or for a CN the
// agent no longer holds: the caller then runs syncupCn under the write
// lock. A request whose save fails is refused, as syncupCn refuses it.
func (s *CnAgentServer) syncupCnAdds(
	ctx context.Context,
	req *pb.SyncupCnRequest,
) *pb.SyncupCnReply {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	st := s.getCn(cnKey(req.GetClusterId(), req.GetCnId()))
	if st == nil {
		return nil
	}
	st.addsMu.Lock()
	defer st.addsMu.Unlock()
	held := st.loadReq()
	if reject := agent.GateRevision(
		held.GetRevision(), req.GetRevision()); reject != nil {
		return &pb.SyncupCnReply{
			AgentReply: reject,
			Revision:   held.GetRevision(),
		}
	}
	if !addsCntlrsOnly(held, req) {
		return nil
	}
	path := s.nf.LocalCnPath(req.GetClusterId(), req.GetCnId())
	if err := s.store.Save(ctx, path, req); err != nil {
		slog.ErrorContext(ctx, "persisting cn state failed",
			slog.String("path", path),
			slog.String("error", err.Error()))
		return &pb.SyncupCnReply{
			AgentReply: agent.SaveFailedReply(err),
			Revision:   held.GetRevision(),
		}
	}
	saveAt := s.now()
	st.storeReq(req)
	info, redrive := s.probeCn(ctx, st)
	code := s.sweepCn(ctx, st, false, redrive).Reply()
	obs := s.storeCnObs(ctx, st, req.GetRevision(), info, code)
	return &pb.SyncupCnReply{
		AgentReply: code,
		Revision:   req.GetRevision(),
		CnInfo:     info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(saveAt),
	}
}

// convergeCn builds the once-per-CN base state of architecture.md, Controller
// node, common, probe-first (CN5): the agent's nvmet port, whose outcome is
// the CnInfo's port row, beside the store row and the write cache row, which
// report what the agent last saw (CN28). A failure is its row's and never
// aborts the pass (CN29).
//
// CN6: QoS is accepted and not enforced (architecture.md, Controller node,
// common, and Known limits): an `io.max` written from any agent-created cgroup
// would bind the agent's own tools, not the nvmet kernel threads that carry
// host IO. The agent persists `qos_ratio` with the request
// (SH5 does that for free), applies nothing, and reports no QoS resource in
// CnInfo.
func (s *CnAgentServer) convergeCn(
	ctx context.Context,
	st *cnState,
) *pb.CnInfo {
	// A row made after the call is cut off moves no epoch, through a view of
	// its own, as the CN's read writes (agent.ResTracker.In).
	t := st.tracker.In(ctx)
	// The store row (CN28): after a SyncupCn whose save held it reads OK,
	// and at startup the store has refused no write yet. The write cache
	// loop device is asked for here too while it is not known to work, so
	// the write cache row reads from the node's first SyncupCn on, and the
	// SyncupCn a read's redrive brings tries the device again (wcacheRow,
	// wcacheRedrive; CN15).
	if !s.wcacheWorks() {
		s.wcacheDevNo(ctx, true)
	}
	return &pb.CnInfo{
		StoreInfo:  s.store.Row(t),
		PortInfo:   s.ensurePort(ctx, t),
		WcacheInfo: s.wcacheRow(t),
	}
}

// ensurePort converges this agent's single nvmet port — s.port.PortId, the
// --nvmet-port-id — and its three fixed ANA groups (SH19). Probing first
// keeps a converged port untouched — which is also what lets the dn and cn
// roles co-own one port in the lab, as they do whenever both default to
// common.NvmetPortId *and* their --tr-* values agree: whichever agent runs
// first creates it and the other issues zero writes. The second conjunct is
// not decoration — ProbePort compares the addr_* attributes against the
// CALLER's own PortConf, so two agents on one port id with different
// transports would each rewrite the other's every round, which is why
// different transports need different port ids.
//
// CN host-facing namespaces only ever use groups 1 (optimized) and 3
// (inaccessible); group 2 exists on every port ([D4]) but no cn code path
// assigns it.
func (s *CnAgentServer) ensurePort(
	ctx context.Context,
	t *agent.ResTracker,
) *pb.ResInfo {
	resName := fmt.Sprintf("%d", s.port.PortId)
	ok, details, err := s.nvmet.ProbePort(ctx, s.port.PortId, s.port)
	if err != nil {
		return t.Err(resKeyPort, resName, err.Error())
	}
	if ok {
		return t.Ok(resKeyPort, resName, "")
	}
	if err := s.nvmet.EnsurePort(
		ctx, s.port.PortId, s.port); err != nil {
		return t.Err(resKeyPort, resName, err.Error())
	}
	ok, details, err = s.nvmet.ProbePort(ctx, s.port.PortId, s.port)
	if err != nil {
		return t.Err(resKeyPort, resName, err.Error())
	}
	if !ok {
		return t.Err(resKeyPort, resName, details)
	}
	return t.Ok(resKeyPort, resName, "")
}

// dropRemovedCntlrs implements the CN7 pointer diff: a local cntlr whose
// pointer left the authoritative list is FORGOTTEN — its state file, its
// bitmap chunks, its memory entry and its object lock go, and its goroutines
// are cancelled. Nothing is removed from the node here; the node-level sweep
// that runs next finds every one of its resources by name.
//
// That separation is the whole point of the design: deleting the same state
// AFTER a best-effort removal pass whose every step only logged its failure
// would forget a cntlr whose array would not stop with its devices still
// live, and nothing would enumerate them again. Ids are never reused, so a
// dropped cntlr never comes back, an etcd restore aside (architecture.md, etcd
// backup and restore).
//
// The base state itself is never torn down — like the DN port it outlives
// every cntlr, and no agent removes it: only a removal by hand once the node
// is deleted (operations.md, Remove a node), or lab cleanup, does.
//
// It also drops the object lock of every pointer that left the list since
// prev, the request the agent held for the CN before req, whether or not the
// agent holds that cntlr: a SyncupCntlr that CN8's gates admitted for a
// cntlr the agent does not hold, and whose save then failed (dnagent.md
// SH5), leaves the entry it created, and no teardown runs for a cntlr never
// held. CN8 admits only a pointer of the held list, and a pointer leaves
// that list at one SyncupCn, whose diff here drops its entry. The node write
// lock is held, so no call holds an object lock or waits for one, and
// dropping an entry the set does not hold does nothing.
func (s *CnAgentServer) dropRemovedCntlrs(
	ctx context.Context,
	prev, req *pb.SyncupCnRequest,
) {
	for _, key := range s.cntlrKeysOf(req.GetClusterId(), req.GetCnId()) {
		st := s.getCntlr(key)
		if st == nil || pointerKnown(req, st.loadReq().GetCntlrPointer()) {
			continue
		}
		s.dropCntlrState(ctx, key, st)
	}
	for _, ptr := range prev.GetCntlrPointerList() {
		if !pointerKnown(req, ptr) {
			s.locks.DropObj(cntlrKey(req.GetClusterId(), req.GetCnId(),
				ptr.GetSpId(), ptr.GetCntlrId()))
		}
	}
}

// dropCntlrState is the bookkeeping half of a cntlr's drop (CN7): stop what
// this cntlr is running, delete what it persisted — its request, its bitmap
// chunks and its torn marks' file — and forget it, which cancels its running
// read too (dropCntlr).
func (s *CnAgentServer) dropCntlrState(
	ctx context.Context,
	key string,
	st *cntlrState,
) {
	s.stopLegProbers(st, nil)
	s.keepPathWatchers(st, nil)
	s.keepFenceWatch(st, key, nil)
	s.keepThinChecks(st, nil)
	req := st.loadReq()
	ptr := req.GetCntlrPointer()
	paths := []string{s.nf.LocalCntlrPath(
		req.GetClusterId(), req.GetCnId(),
		ptr.GetSpId(), ptr.GetCntlrId())}
	paths = append(paths, s.allChunkPathsOf(st,
		req.GetClusterId(), req.GetCnId(), ptr.GetSpId())...)
	paths = append(paths, s.nf.LocalTornPath(req.GetClusterId(),
		req.GetCnId(), ptr.GetSpId(), ptr.GetCntlrId()),
		s.nf.LocalStackTermPath(req.GetClusterId(), req.GetCnId(),
			ptr.GetSpId(), ptr.GetCntlrId()))
	if err := s.store.Remove(ctx, paths...); err != nil {
		slog.ErrorContext(ctx, "removing cntlr state files failed",
			slog.String("error", err.Error()))
	}
	s.dropCntlr(key)
	s.locks.DropObj(key)
}

// ---------------------------------------------------------------------------
// CN28 — the node-level probe map
// ---------------------------------------------------------------------------

// probeCn reads the base state (architecture.md, Controller node, common) into
// its rows, and also returns what of it the probe read wrong in a way a
// SyncupCn's converge would cure (dnagent.md SH31): an absent port
// directory or ANA group, which EnsurePort makes; and an ANA group in a state
// other than its fixed one on a port whose transport attributes all match,
// which EnsurePort rewrites, since nvmet takes an ana_state write whatever is
// linked to the port; and a transport attribute of the port that differs
// while no subsystem is linked to it, which EnsurePort rewrites; and the
// write cache loop device while the agent's last look, make or table load
// of it failed and the retry wait has passed (wcacheRedrive), which
// convergeCn tries again. A probe that did not answer proves nothing, and
// the next read asks again. A transport
// attribute that differs while a subsystem is linked is left to its row and
// not returned: nvmet refuses to rewrite it then (EACCES), so every re-send
// would fail on it the same way.
func (s *CnAgentServer) probeCn(
	ctx context.Context,
	st *cnState,
) (*pb.CnInfo, []agent.BaseRedrive) {
	// A row made after the read is cancelled moves no epoch
	// (agent.ResTracker.In).
	t := st.tracker.In(ctx)
	info := &pb.CnInfo{}
	// While the store refuses writes, every read saves the probe file
	// (agent.Store.Probe): a probe that holds turns the store row OK in this
	// same read, and a refused one gives the row its error. A healthy store
	// is not written.
	req := st.loadReq()
	_ = s.store.Probe(ctx,
		s.nf.LocalCnProbePath(req.GetClusterId(), req.GetCnId()))
	info.StoreInfo = s.store.Row(t)
	info.WcacheInfo = s.wcacheRow(t)
	var redrive []agent.BaseRedrive
	if piece := s.wcacheRedrive(); piece != nil {
		redrive = append(redrive, *piece)
	}
	portName := fmt.Sprintf("%d", s.port.PortId)
	portState, details, err := s.nvmet.ProbePortState(
		ctx, s.port.PortId, s.port)
	switch {
	case err != nil:
		info.PortInfo = t.Err(resKeyPort, portName, err.Error())
	case portState != agent.PortOk:
		info.PortInfo = t.Err(resKeyPort, portName, details)
		// The shared rule of dnagent.md SH31: a transport attribute that
		// differs while a subsystem is linked (PortAttrMismatch) is not
		// re-driven, see above.
		if piece := agent.PortRedrive(
			portName, portState, details); piece != nil {
			redrive = append(redrive, *piece)
		}
	default:
		info.PortInfo = t.Ok(resKeyPort, portName, "")
	}
	return info, redrive
}
