package dnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The start of the agent and its data plane (DN23 to DN25; dataplane.md DP19,
// DP20).
//
// Prepare begins the starting state before the gRPC listener opens. The
// startup pass first waits for a dnv_tgt it accepts: one that answers
// dnv_tgt_get_info with the API version the client is built for, an instance
// and a build the agent runs on, and whose bdev and nvmf settings are the DN
// role's (agent.CheckDataPlane); until then every
// reply says that the agent is starting, and its details name what it waits
// for. It then compares the process's instance with the one its local store
// saved (tgt-dn): another instance means the data plane restarted, which every
// reply's stamp says from then on. Under the node write lock it loads the
// local store and converges every disk node and every side from it, removes
// the sides whose pointers their disk node does not list, and names every
// orphan without removing it, since the stored lists may be older than the
// node. It saves the instance once that converge has ended under it, ends the
// starting state and starts the data plane loop and the store test loop.
//
// The agent reads the instance again at the start of every converge and every
// background read. Another instance, of a process it accepts, is a restart of
// the data plane: the data plane loop builds every object again from the local
// store, under the node write lock, and saves the instance once that converge
// has ended under it. A process it does not accept puts the agent back in the
// starting state until one it accepts answers, and the converge or the read
// that found it ends there, before any other call to that process: a syncup
// answers that the agent is starting, a read stores nothing, and a pass over
// every object (the startup pass, a rebuild) is run again in full once a
// process is accepted.

// Prepare hands the server the process's ctx and begins its starting state,
// before agent.Serve opens the gRPC listener.
func (s *DnAgentServer) Prepare(ctx context.Context) {
	s.rootCtx = ctx
	s.rootSet = true
	s.startup.Begin(s.now(), false)
}

// Records of the agent's data plane.
const (
	msgDataPlaneWaits     = "agent data plane waited for"
	msgDataPlaneRefused   = "agent data plane refused"
	msgDataPlaneAccepted  = "agent data plane accepted"
	msgDataPlaneRestarted = "agent data plane restarted"
)

// Reconcile is the startup pass (see above). It fails only when the local
// store itself is unreadable; it returns nil when ctx ends while it waits
// for a dnv_tgt it accepts.
func (s *DnAgentServer) Reconcile(ctx context.Context) error {
	if !s.rootSet {
		s.rootCtx = ctx
	}
	s.readWriteCache(ctx)
	instance, ok := s.waitDataPlane(ctx)
	if !ok {
		return nil
	}
	restarted, unsaved := agent.SeeInstance(ctx, s.store,
		agent.StoreFileTgtDn, instance)
	if restarted {
		s.startup.MarkRestarted()
	}
	s.mu.Lock()
	s.dp.unsaved = unsaved
	s.mu.Unlock()

	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()
	files, err := s.store.List(ctx, agent.StoreKindDn, agent.StoreKindSide,
		agent.StoreKindDnProbe, agent.StoreKindFence, agent.StoreFileTgtDn)
	if err != nil {
		return err
	}
	if probes := files[agent.StoreKindDnProbe]; len(probes) > 0 {
		if err := s.store.Remove(ctx, probes...); err != nil {
			slog.ErrorContext(ctx, agent.MsgProbeRemoveFailed,
				slog.String("error", err.Error()))
		}
	}
	s.loadStore(ctx, files)
	s.convergeAll(ctx)
	s.startup.End()
	s.startLoops()
	return nil
}

// readWriteCache (DN51) reads, for an aio disk that is a block device, what
// the kernel reports of its volatile write cache, and logs it once when it
// reports one, or that the read failed. A file, and a path that is not
// there, log nothing; a pcie drive's cache is read at its first successful
// probe (probeDisk). Nothing is refused and no row changes.
func (s *DnAgentServer) readWriteCache(ctx context.Context) {
	if s.diskKind != DiskKindAio {
		return
	}
	cctx, cancel := agent.CmdCtx(ctx)
	_, err := s.oc.ReadDevNo(cctx, s.disk)
	cancel()
	if err != nil {
		return
	}
	wc, err := s.cmd.WriteCache(ctx, s.disk)
	switch {
	case err != nil:
		slog.WarnContext(ctx, msgDiskWriteCacheNotRead,
			slog.String("disk", s.disk), slog.String("error", err.Error()))
	case wc == agent.WriteCacheBack:
		s.logWriteCacheOnce(ctx)
	}
}

// waitDataPlane (DN23, DN24) waits until the node's dnv_tgt is one the agent
// accepts and answers its instance; false when ctx ends first.
func (s *DnAgentServer) waitDataPlane(ctx context.Context) (string, bool) {
	logged := ""
	for {
		instance, reason := s.checkDataPlane(ctx)
		if reason == "" {
			s.mu.Lock()
			s.dp.waiting = ""
			s.mu.Unlock()
			return instance, true
		}
		s.mu.Lock()
		s.dp.waiting = reason
		s.mu.Unlock()
		if reason != logged {
			slog.WarnContext(ctx, msgDataPlaneWaits,
				slog.String("socket", s.tgt.SocketPath()),
				slog.String("reason", reason))
			logged = reason
		}
		if s.sleep(ctx, s.tgtRetry) != nil {
			return "", false
		}
	}
}

// checkDataPlane (SH36, DN24) judges the node's dnv_tgt and records what it
// found: the accepted instance, or the refusal. It answers the instance, and
// why the agent does not accept the process, empty when it does.
func (s *DnAgentServer) checkDataPlane(ctx context.Context) (string, string) {
	info, refusal, err := agent.CheckDataPlane(ctx, s.tgt, agent.DataPlaneDn)
	if err != nil {
		return "", fmt.Sprintf("dnv_tgt at %s does not answer: %v",
			s.tgt.SocketPath(), err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if refusal != "" {
		if s.dp.refusal != refusal && !s.startup.Starting() {
			slog.ErrorContext(ctx, msgDataPlaneRefused,
				slog.String("reason", refusal))
		}
		s.dp.refusal = refusal
		return "", refusal
	}
	if s.dp.refusal != "" {
		slog.InfoContext(ctx, msgDataPlaneAccepted,
			slog.String("instance", info.Instance))
	}
	s.dp.refusal = ""
	changed := s.dp.accepted != "" && s.dp.accepted != info.Instance
	s.dp.accepted, s.dp.info = info.Instance, info
	if changed {
		s.dp.unsaved = info.Instance
		s.dp.rebuild = true
		s.startup.MarkRestarted()
		slog.WarnContext(ctx, msgDataPlaneRestarted,
			slog.String("instance", info.Instance))
	}
	return info.Instance, ""
}

// seeDataPlane (DN24) is the read of the instance at the start of every
// converge and every background read: the process's info for the reply, nil
// while it does not answer. Another instance than the accepted one is judged
// (checkDataPlane), and wakes the data plane loop. It also answers why the
// agent does not trust the process, "" when it does: a process it refuses, or
// one it could not judge. The caller then sends that process no call at all,
// stores no observation, and answers that the agent is starting
// (refusedReply), whatever the request.
func (s *DnAgentServer) seeDataPlane(
	ctx context.Context,
) (*pb.DataPlaneInfo, string) {
	info, err := s.tgt.DnvTgtGetInfo(ctx)
	if err != nil {
		return nil, ""
	}
	s.mu.Lock()
	same := info.Instance == s.dp.accepted && s.dp.refusal == ""
	s.mu.Unlock()
	if same {
		return agent.DataPlaneInfoOf(info), ""
	}
	_, reason := s.checkDataPlane(ctx)
	s.wakeLoop()
	return agent.DataPlaneInfoOf(info), reason
}

// refusedReply is the answer of a converge that found the process refused
// (seeDataPlane): the agent is starting, for reason.
func (s *DnAgentServer) refusedReply(reason string) *pb.AgentReply {
	reply := agent.StartingReply()
	reply.Details = agent.CutAgentText(reply.Details + ": " + reason)
	return reply
}

// passCut (DN24) records that a pass over every object ended at a process the
// agent does not trust: the data plane loop builds every object again once it
// accepts one.
func (s *DnAgentServer) passCut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dp.rebuild = true
}

// instanceNow is the instance the agent accepts now.
func (s *DnAgentServer) instanceNow() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dp.accepted
}

// keepInstance (SH33, DN23) saves the instance once a converge of every object
// ended under it: start is the instance it began under.
func (s *DnAgentServer) keepInstance(ctx context.Context, start string) {
	s.mu.Lock()
	unsaved := s.dp.unsaved
	ok := unsaved != "" && unsaved == start && s.dp.accepted == start &&
		s.dp.refusal == ""
	s.mu.Unlock()
	if !ok {
		return
	}
	agent.KeepInstance(ctx, s.store, agent.StoreFileTgtDn, unsaved)
	s.mu.Lock()
	if s.dp.unsaved == unsaved {
		s.dp.unsaved = ""
	}
	s.mu.Unlock()
}

// loadStore (DN23) loads the local store's dn and side files into the agent's
// state. A dn file that does not load names no disk node, so the sides of a
// disk node it did not load are skipped with it, neither loaded nor deleted:
// their revisions stay as floors their next SyncupSide must reach, and the
// sweep keeps their objects (sideFloor). The caller holds the node write lock.
func (s *DnAgentServer) loadStore(
	ctx context.Context,
	files map[string][]string,
) {
	unreadDn := false
	for _, path := range files[agent.StoreKindDn] {
		req := &pb.SyncupDnRequest{}
		if err := s.store.LoadAtStart(ctx, path, req, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable dn state file",
				slog.String("path", path), slog.String("error", err.Error()))
			unreadDn = true
			continue
		}
		st := &dnState{tracker: agent.NewResTracker()}
		st.req.Store(req)
		s.mu.Lock()
		s.dns[dnKey(req.GetClusterId(), req.GetDnId())] = st
		s.mu.Unlock()
	}
	for _, path := range files[agent.StoreKindSide] {
		req := &pb.SyncupSideRequest{}
		if err := s.store.LoadAtStart(ctx, path, req, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable side state file",
				slog.String("path", path), slog.String("error", err.Error()))
			continue
		}
		key := sideKeyOf(req)
		if unreadDn && s.getDn(dnKey(req.GetClusterId(),
			req.GetDnId())) == nil {
			slog.WarnContext(ctx, "skipping side state file of an unloaded dn",
				slog.String("path", path))
			ptr := req.GetSidePointer()
			s.mu.Lock()
			if req.GetRevision() > s.sideFloors[key].revision {
				s.sideFloors[key] = sideFloor{revision: req.GetRevision(),
					clusterId: req.GetClusterId(), dnId: req.GetDnId(),
					spId: ptr.GetSpId(), legId: ptr.GetLegId(),
					sideId: ptr.GetSideId()}
			}
			s.mu.Unlock()
			continue
		}
		st := &sideState{tracker: agent.NewResTracker()}
		st.req.Store(req)
		s.mu.Lock()
		s.sides[key] = st
		s.mu.Unlock()
	}
}

// convergeAll (DN23, DN25) converges every disk node and every side the agent
// holds, as the startup pass and a rebuild after a restart of the data plane
// do: the sides whose pointers their disk node does not list are removed,
// every orphan is named and none removed. Each object's observation is stored.
// The instance is saved when the whole pass ran under it. A process the agent
// does not trust, found on the way, ends the pass (passCut). The caller holds
// the node write lock.
func (s *DnAgentServer) convergeAll(ctx context.Context) {
	s.readTestHooks(ctx)
	start := s.instanceNow()
	for _, key := range s.dnKeys() {
		st := s.getDn(key)
		info, res, refused := s.convergeDn(ctx, st, true, sweepReport)
		if refused != "" {
			s.passCut()
			return
		}
		storeObs(s, ctx, &st.obs, info, res.Reply(),
			st.req.Load().GetRevision())
	}
	for _, key := range s.sideKeys() {
		st := s.getSide(key)
		if st == nil {
			continue
		}
		req := st.req.Load()
		dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
		if dn == nil {
			// A side with no disk node: its pointer is in no list, and its
			// file is the only record left of it; the next SyncupDn of its
			// disk node removes it.
			continue
		}
		cut := func() bool {
			defer st.tracker.Bind(ctx)()
			info, res, refused := s.convergeSide(ctx, st, dn, true)
			if refused != "" {
				return true
			}
			storeObs(s, ctx, &st.obs, info, res.Reply(), req.GetRevision())
			return false
		}()
		if cut {
			s.passCut()
			return
		}
	}
	s.keepInstance(ctx, start)
}

// wakeLoop wakes the data plane loop.
func (s *DnAgentServer) wakeLoop() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// startLoops starts the data plane loop and the store test loop once.
func (s *DnAgentServer) startLoops() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loopsSet {
		return
	}
	s.loopsSet = true
	s.goLocked(s.dataPlaneLoop)
	s.goLocked(s.storeTestLoop)
}

// dataPlaneLoop (DN24, DN25) looks at the data plane again while the agent
// refuses it, and builds every object again after a restart of it (rebuild),
// until the agent stops.
func (s *DnAgentServer) dataPlaneLoop() {
	for {
		s.mu.Lock()
		refused, rebuild := s.dp.refusal != "", s.dp.rebuild
		s.mu.Unlock()
		ctx := common.WithTraceId(s.rootCtx, common.NewTraceId())
		switch {
		case refused:
			s.checkDataPlane(ctx)
		case rebuild:
			s.rebuild(ctx)
			continue
		}
		var timer <-chan time.Time
		if refused {
			timer = time.After(s.tgtRetry)
		}
		select {
		case <-s.rootCtx.Done():
			return
		case <-s.stop:
			return
		case <-s.wake:
		case <-timer:
		}
	}
}

// rebuild (DN25) builds every object of the agent again after a restart of the
// data plane, under the node write lock: no read starts while it runs, and
// every running read is cancelled. It clears its mark before it judges the
// process, so a judgement that refuses the process or cannot judge it ends
// the rebuild and nothing marks it again (dnagent.md, Known limits).
func (s *DnAgentServer) rebuild(ctx context.Context) {
	s.mu.Lock()
	s.marks.BeginNodeLocked()
	for _, st := range s.dns {
		st.obs.CancelReadLocked()
	}
	for _, st := range s.sides {
		st.obs.CancelReadLocked()
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.marks.EndNodeLocked()
		s.mu.Unlock()
	}()
	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()
	s.mu.Lock()
	s.dp.rebuild = false
	s.mu.Unlock()
	if _, reason := s.checkDataPlane(ctx); reason != "" {
		return
	}
	slog.InfoContext(ctx, "dn rebuild after a data plane restart",
		slog.String("instance", s.instanceNow()))
	s.convergeAll(ctx)
}

// storeTestLoop (SH35, DN23) tests the local store's disk every
// storeTestInterval with a small write (testStore), until the agent stops. Its
// first test comes one interval after the start.
func (s *DnAgentServer) storeTestLoop() {
	for {
		timer := time.NewTimer(s.storeTestInterval)
		select {
		case <-s.rootCtx.Done():
			timer.Stop()
			return
		case <-s.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		s.testStore(common.WithTraceId(s.rootCtx, common.NewTraceId()))
	}
}

// testStore is one test of the local store's disk (agent.Store.Test), at
// the probe path of the first disk node the agent holds; with none it tests
// nothing. A refused write turns the store row to an error until a read's
// probe or a save holds.
func (s *DnAgentServer) testStore(ctx context.Context) {
	keys := s.dnKeys()
	if len(keys) == 0 {
		return
	}
	st := s.getDn(keys[0])
	if st == nil {
		return
	}
	req := st.req.Load()
	if err := s.store.Test(ctx,
		s.nf.LocalDnProbePath(req.GetClusterId(), req.GetDnId()),
		common.DnStoreTestSize); err != nil {
		level := slog.LevelError
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			level = slog.LevelInfo
		}
		slog.Log(ctx, level, agent.MsgStoreTestFailed,
			slog.String("error", err.Error()))
	}
}
