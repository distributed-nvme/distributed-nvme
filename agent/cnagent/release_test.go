package cnagent

import (
	"slices"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// lcServing makes the harness cntlr a primary serving term with its whole
// stack on the node, the listener optimized; served says whether its term
// file says served.
func lcServing(h *harness, term uint64, served bool) lcStack {
	h.t.Helper()
	lcHold(h, lcPrimaryReq(2, term))
	inst, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, lcPrimaryReq(2, term), term, served,
		inst); err != nil {
		h.t.Fatal(err)
	}
	return lcBuild(h, term, anaOptimized, false)
}

// lcStandbyReq is the harness cntlr's request as a standby at term with
// release mode r.
func lcStandbyReq(rev, term uint64, r pb.ReleaseMode) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, false)
	req.Release = r
	return req
}

// lcAna is the ANA state of the harness namespace's group at the agent's
// listener.
func lcAna(h *harness) string {
	h.t.Helper()
	ls, err := h.client.NvmfSubsystemGetListeners(h.ctx, testNqn)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, l := range ls {
		for _, a := range l.AnaStates {
			if a.AnaGroup == 1 {
				return a.AnaState
			}
		}
	}
	return ""
}

// lcRead is the harness cntlr's background read, run in the test's
// goroutine under the locks a round's read takes.
func lcRead(h *harness) (*pb.CntlrInfo, *agent.SweepResult) {
	h.t.Helper()
	h.s.locks.Node().RLock()
	defer h.s.locks.Node().RUnlock()
	lock := h.s.locks.Obj(testKey)
	lock.Lock()
	defer lock.Unlock()
	return h.s.readCntlr(h.ctx, testKey, h.held())
}

// lcGate is the harness namespace's gate as the node lists it.
func lcGate(h *harness) *tgt.GateStatus {
	h.t.Helper()
	g, err := h.client.GetGate(h.ctx, h.s.nf.GateName(testCluster, testCn,
		testSp, testNs))
	if err != nil {
		h.t.Fatal(err)
	}
	return g
}

// A planned handover's HOLD at the new term releases the served term's stack
// in order before the term moves: the listener stays optimized, the gate holds
// its IO in a queue whose deadline (the gate's longest suspend) fails it with
// ANA Inaccessible, the store unloads clean, the mirrors stop in order when
// the term was served and are deleted when it was not (cnagent.md CN58), the
// legs detach; then the new term is written and the reply carries released at
// it.
func TestLifecycleHoldReleasesInOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		served  bool
		mirrors string
	}{
		{"served", true, tgt.MethodDnvMirrorStop},
		{"not served", false, tgt.MethodDnvMirrorDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			st := lcServing(h, 5, tc.served)
			r := h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
			if got := r.GetCntlrInfo().GetReleased(); got != 6 {
				t.Fatalf("released %d, want 6 (reply %v)", got, r.GetAgentReply())
			}
			if tf := h.s.termOf(testKey); tf.GetTerm() != 6 || tf.GetServed() {
				t.Errorf("term file %v, want term 6 not served", tf)
			}
			muts := lcMutations(h)
			suspend := lcIndex(muts, tgt.MethodDnvGateSuspend)
			unload := lcIndex(muts, tgt.MethodBdevLvolUnloadLvstore)
			end := lcIndex(muts, tc.mirrors)
			detach := lcIndex(muts, tgt.MethodBdevNvmeDetachController)
			if suspend < 0 || unload < suspend || end < unload || detach < end {
				t.Errorf("release order %v", muts)
			}
			for _, m := range []string{tgt.MethodDnvMirrorFreeze,
				tgt.MethodDnvMirrorStop, tgt.MethodDnvMirrorDelete} {
				if m != tc.mirrors && lcIndex(muts, m) >= 0 {
					t.Errorf("the release called %s: %v", m, muts)
				}
			}
			for _, c := range lcCalls(h, tgt.MethodBdevLvolUnloadLvstore) {
				if lcParam(c, "abandon") == true {
					t.Errorf("a release abandoned the store: %s", c.Params)
				}
			}
			for _, c := range lcCalls(h, tgt.MethodDnvGateSuspend) {
				if lcParam(c, "deadline_ms") != float64(common.MaxGateSuspendMs) ||
					lcParam(c, "action") != tgt.GateActionFail {
					t.Errorf("the hold's suspend %s", c.Params)
				}
			}
			for _, c := range lcCalls(h, tgt.MethodDnvGateSetMode) {
				t.Errorf("the hold set a gate's mode: %s", c.Params)
			}
			if a := lcAna(h); a != anaOptimized {
				t.Errorf("listener %q during the hold, want optimized", a)
			}
			g := lcGate(h)
			if g.State != tgt.GateSuspended || g.Hold == nil ||
				g.Hold.Action != tgt.GateActionFail || g.Mode.Mode != tgt.GateModePass {
				t.Errorf("gate %s mode %s hold %+v, want suspended in pass, "+
					"failing at its deadline", g.State, g.Mode.Mode, g.Hold)
			}
			if left := lcLeft(h, st); slices.ContainsFunc(left, func(k string) bool {
				return k != "gate" && k != "subsystem"
			}) {
				t.Errorf("left after the release: %v", left)
			}
		})
	}
}

// A release that does not end keeps the old term: no released, the
// condition says so, the verdict asks for the request again, and the sweep
// leaves the stack to the release's own sequence; the same request sent
// again ends it.
func TestLifecycleHoldNotDoneKeepsTheTerm(t *testing.T) {
	h := lcHarness(t)
	st := lcServing(h, 5, true)
	fault := h.fake.AddFault(tgtfake.Fault{
		Method: tgt.MethodBdevLvolUnloadLvstore, Code: -22})
	req := lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD)
	r := h.syncupCntlr(req)
	if r.GetCntlrInfo().GetReleased() != 0 {
		t.Error("an unfinished release says released")
	}
	if h.s.termOf(testKey).GetTerm() != 5 {
		t.Error("the term moved before the release ended")
	}
	row := r.GetCntlrInfo().GetSsIdToSubsystem()[testSs]
	if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
		!strings.Contains(row.GetDetails(), "release is not done") {
		t.Errorf("subsystem row %v", row)
	}
	if code(r) != common.ReplyCodeLeftover {
		t.Errorf("code %d, want leftover", code(r))
	}
	if left := lcLeft(h, st); !slices.Contains(left, "mirror") ||
		!slices.Contains(left, "ctrlr") {
		t.Errorf("the sweep took the release's stack: %v", left)
	}
	if lcIndex(lcMutations(h), tgt.MethodDnvMirrorDelete) >= 0 {
		t.Error("a mirror was deleted under an unfinished release")
	}
	fault.Remove()
	r = h.syncupCntlr(req)
	if r.GetCntlrInfo().GetReleased() != 6 {
		t.Errorf("released %d after the fault went", r.GetCntlrInfo().GetReleased())
	}
}

// A HOLD whose stack lost its lease gets the deposed teardown, since
// nothing of it can stop in order; the release still ends.
func TestLifecycleHoldOfALostStack(t *testing.T) {
	h := lcHarness(t)
	st := lcServing(h, 5, true)
	if err := h.fake.LoseLease(st.mirrors[0]); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	r := h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
	if r.GetCntlrInfo().GetReleased() != 6 {
		t.Errorf("released %d", r.GetCntlrInfo().GetReleased())
	}
	muts := lcMutations(h)
	if lcIndex(muts, tgt.MethodDnvMirrorFreeze) < 0 ||
		lcIndex(muts, tgt.MethodDnvMirrorStop) >= 0 {
		t.Errorf("not a deposed teardown: %v", muts)
	}
}

// FLIP after the release: the listener goes inaccessible first, then the
// gate fails what it queued with the path status (mode fail_all) and ends
// with no base; nothing is torn down.
func TestLifecycleFlip(t *testing.T) {
	h := lcHarness(t)
	lcServing(h, 5, true)
	h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
	h.fake.ResetCalls()
	h.syncupCntlr(lcStandbyReq(4, 6, pb.ReleaseMode_RELEASE_MODE_FLIP))
	muts := lcMutations(h)
	ana := lcIndex(muts, tgt.MethodNvmfSubsystemListenerSetAnaState)
	mode := lcIndex(muts, tgt.MethodDnvGateSetMode)
	if ana < 0 || mode < ana {
		t.Errorf("flip order %v: the listener first, then the gate", muts)
	}
	for _, m := range []string{tgt.MethodDnvMirrorFreeze, tgt.MethodDnvMirrorStop,
		tgt.MethodDnvMirrorDelete, tgt.MethodBdevLvolUnloadLvstore} {
		if lcIndex(muts, m) >= 0 {
			t.Errorf("a flip tore something down: %v", muts)
		}
	}
	if a := lcAna(h); a != anaInaccessible {
		t.Errorf("listener %q after the flip", a)
	}
	g := lcGate(h)
	if g.Mode.Mode != tgt.GateModeFailAll || g.Base != nil {
		t.Errorf("gate %s mode %s base %v, want fail_all with no base", g.State,
			g.Mode.Mode, g.Base)
	}
}

// A takeover with no release (the crash or cut path): the old primary's
// standby request at the higher term gets the deposed teardown, then the
// standby shape: the gate with no base and the listener inaccessible.
func TestLifecycleStandbyShape(t *testing.T) {
	h := lcHarness(t)
	st := lcServing(h, 5, true)
	r := h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_NONE))
	if r.GetCntlrInfo().GetReleased() != 0 {
		t.Error("a standby with no release says released")
	}
	if lcIndex(lcMutations(h), tgt.MethodDnvMirrorFreeze) < 0 {
		t.Error("no freeze: not the deposed teardown")
	}
	if a := lcAna(h); a != anaInaccessible {
		t.Errorf("listener %q", a)
	}
	if g := lcGate(h); g == nil || g.Base != nil {
		t.Errorf("gate %+v, want one with no base", g)
	}
	if left := lcLeft(h, st); slices.ContainsFunc(left, func(k string) bool {
		return k != "gate" && k != "subsystem"
	}) {
		t.Errorf("a standby keeps %v", left)
	}
	if h.s.termOf(testKey).GetTerm() != 6 {
		t.Error("the term did not move")
	}
}

// After a restart of dnv_tgt nothing of the old term exists: the cntlr
// whose term file names its term under the old instance keeps the standby
// shape with every row in error (DATA_PLANE_RESTARTED) and builds nothing
// of its stack; a higher term is entered under the new instance with no
// teardown.
func TestLifecycleDataPlaneRestart(t *testing.T) {
	h := lcHarness(t)
	lcServing(h, 5, true)
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	r := h.syncupCntlr(lcPrimaryReq(3, 5))
	row := r.GetCntlrInfo().GetSsIdToSubsystem()[testSs]
	if row.GetReason() != pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("subsystem row %v", row)
	}
	for _, m := range lcMutations(h) {
		if strings.HasPrefix(m, "dnv_mirror") || strings.HasPrefix(m, "bdev_lvol") ||
			m == tgt.MethodBdevNvmeAttachController {
			t.Errorf("a lost term built %s", m)
		}
	}
	if a := lcAna(h); a == anaOptimized {
		t.Error("a lost term's listener is optimized")
	}
	h.fake.ResetCalls()
	h.syncupCntlr(lcPrimaryReq(4, 6))
	tf := h.s.termOf(testKey)
	if tf.GetTerm() != 6 || tf.GetInstance() != h.fake.Instance() {
		t.Errorf("term file %v, want term 6 under %s", tf, h.fake.Instance())
	}
	if lcIndex(lcMutations(h), tgt.MethodDnvMirrorFreeze) >= 0 {
		t.Error("a teardown ran with nothing of the old term on the node")
	}
}

// A gate in a snapshot barrier (suspended with the action resume) when the
// HOLD comes is resumed and held with the fail action, so that no deadline
// reopens its base under the store's unload.
func TestLifecycleHoldResumesABarrier(t *testing.T) {
	h := lcHarness(t)
	st := lcServing(h, 5, true)
	if _, err := h.client.DnvGateSuspend(h.ctx, tgt.DnvGateSuspendParams{
		Name: st.gate, DeadlineMs: 10000, Action: tgt.GateActionResume}); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	r := h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
	if r.GetCntlrInfo().GetReleased() != 6 {
		t.Fatalf("released %d (%v)", r.GetCntlrInfo().GetReleased(), r.GetAgentReply())
	}
	muts := lcMutations(h)
	if resume := lcIndex(muts, tgt.MethodDnvGateResume); resume < 0 ||
		lcIndex(muts, tgt.MethodDnvGateSuspend) < resume {
		t.Errorf("not resumed, then held: %v", muts)
	}
	if g := lcGate(h); g.Hold == nil || g.Hold.Action != tgt.GateActionFail {
		t.Errorf("gate hold %+v, want the fail action", g.Hold)
	}
}

// A FLIP that finds the stack still there (its HOLD never reached this
// agent) tears it down as an old stack, then takes the flipped shape.
func TestLifecycleFlipWithoutHold(t *testing.T) {
	h := lcHarness(t)
	st := lcServing(h, 5, true)
	h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_FLIP))
	if lcIndex(lcMutations(h), tgt.MethodDnvMirrorFreeze) < 0 {
		t.Error("the old stack was not torn down by the deposed teardown")
	}
	if left := lcLeft(h, st); slices.ContainsFunc(left, func(k string) bool {
		return k != "gate" && k != "subsystem"
	}) {
		t.Errorf("left %v", left)
	}
	if a := lcAna(h); a != anaInaccessible {
		t.Errorf("listener %q", a)
	}
	if h.s.termOf(testKey).GetTerm() != 6 {
		t.Error("the term did not move")
	}
}

// The end of a handover whose old primary did not answer: after HOLD at
// term t (released), or a FLIP at t that did not end, the worker's standby
// request at the same term with release NONE takes the standby shape: the
// gate fails what it queued at once with the path status (mode fail_all,
// ANA Inaccessible) and ends with no base, the listener goes inaccessible,
// nothing of the old stack stays, and the term file still holds t.
func TestLifecycleHoldThenNoneAtTheSameTerm(t *testing.T) {
	for _, tc := range []struct {
		name string
		flip bool
	}{
		{"after the hold", false},
		{"after a flip that did not end", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			st := lcServing(h, 5, true)
			r := h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
			if r.GetCntlrInfo().GetReleased() != 6 {
				t.Fatalf("released %d", r.GetCntlrInfo().GetReleased())
			}
			if tc.flip {
				fault := h.fake.AddFault(tgtfake.Fault{
					Method: tgt.MethodDnvGateSetMode, Code: -5})
				h.syncupCntlr(lcStandbyReq(4, 6, pb.ReleaseMode_RELEASE_MODE_FLIP))
				fault.Remove()
				if g := lcGate(h); g.Mode.Mode == tgt.GateModeFailAll {
					t.Fatal("the flip ended: no unfinished flip to test")
				}
			}
			h.fake.ResetCalls()
			h.syncupCntlr(lcStandbyReq(5, 6, pb.ReleaseMode_RELEASE_MODE_NONE))
			var failed bool
			for _, c := range lcCalls(h, tgt.MethodDnvGateSetMode) {
				if lcParam(c, "mode") == tgt.GateModeFailAll &&
					lcParam(c, "nvme_sct") == float64(anaSct) &&
					lcParam(c, "nvme_sc") == float64(anaSc) {
					failed = true
				}
			}
			if !failed {
				t.Errorf("the queue was not failed with the path status: %v",
					lcMutations(h))
			}
			g := lcGate(h)
			if g.Mode.Mode != tgt.GateModeFailAll || g.Base != nil {
				t.Errorf("gate %s mode %s base %v, want fail_all with no base",
					g.State, g.Mode.Mode, g.Base)
			}
			if a := lcAna(h); a != anaInaccessible {
				t.Errorf("listener %q, want inaccessible", a)
			}
			if left := lcLeft(h, st); slices.ContainsFunc(left, func(k string) bool {
				return k != "gate" && k != "subsystem"
			}) {
				t.Errorf("left of the old stack: %v", left)
			}
			if tf := h.s.termOf(testKey); tf.GetTerm() != 6 {
				t.Errorf("term file %v, want term 6", tf)
			}
		})
	}
}

// A cntlr promoted again after a HOLD that no FLIP followed (its new
// primary failed before serving): the gate the HOLD left suspended, with
// the host's IO queued under the old term's lease, and the listener left
// optimized are old stack. The read of the primary request already names
// the optimized group in its verdict; the converge fails the queue with the
// path status and turns the listener inaccessible, and no gate attaches or
// resumes before the new term is served.
func TestLifecycleHoldThenPrimaryAgain(t *testing.T) {
	h := lcHarness(t)
	lcServing(h, 5, true)
	if r := h.syncupCntlr(lcStandbyReq(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD)); r.GetCntlrInfo().GetReleased() != 6 {
		t.Fatalf("released %d", r.GetCntlrInfo().GetReleased())
	}
	if a := lcAna(h); a != anaOptimized {
		t.Fatalf("listener %q after the hold, want optimized", a)
	}
	req := lcPrimaryReq(4, 7)
	lcHold(h, req)
	_, verdict := lcRead(h)
	if reply := verdict.Reply(); reply.GetCode() == 0 ||
		!strings.Contains(reply.GetDetails(), "wanted inaccessible") {
		t.Errorf("the read's verdict %v, want the optimized group named", reply)
	}
	h.fake.ResetCalls()
	r := h.syncupCntlr(req)
	muts := lcMutations(h)
	mode := -1
	for i, c := range h.fake.Mutations() {
		if c.Method == tgt.MethodDnvGateSetMode &&
			lcParam(c, "mode") == tgt.GateModeFailAll {
			mode = i
			break
		}
	}
	ana := lcIndex(muts, tgt.MethodNvmfSubsystemListenerSetAnaState)
	if mode < 0 || ana < 0 {
		t.Errorf("the held gate's queue not failed, or the listener not "+
			"moved: %v", muts)
	}
	for _, m := range []string{tgt.MethodDnvGateAttach, tgt.MethodDnvGateResume} {
		if lcIndex(muts, m) >= 0 {
			t.Errorf("%s before the term is served: %v", m, muts)
		}
	}
	if a := lcAna(h); a != anaInaccessible {
		t.Errorf("listener %q before the term is served", a)
	}
	if ts := r.GetCntlrInfo().GetTermServed(); ts != 0 {
		t.Errorf("term_served %d", ts)
	}
	if tf := h.s.termOf(testKey); tf.GetTerm() != 7 || tf.GetServed() {
		t.Errorf("term file %v, want 7 not served", tf)
	}
}

// A standby lost nothing it serves when the node's dnv_tgt restarts: its
// next converge builds its host side under the new instance with no row in
// error, and a promotion comes at a higher term anyway.
func TestLifecycleStandbyAcrossADataPlaneRestart(t *testing.T) {
	h := lcHarness(t)
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(lcStandbyReq(2, 5, pb.ReleaseMode_RELEASE_MODE_NONE))
	if tf := h.s.termOf(testKey); tf.GetTerm() != 5 {
		t.Fatalf("term file %v", tf)
	}
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	r := h.syncupCntlr(lcStandbyReq(2, 5, pb.ReleaseMode_RELEASE_MODE_NONE))
	if !r.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("the stamp does not say the data plane restarted")
	}
	for key, row := range agentfake.RowsOf(r.GetCntlrInfo()) {
		if row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
			t.Errorf("row %s %v after the restart", key, row)
		}
	}
	if a := lcAna(h); a != anaInaccessible {
		t.Errorf("listener %q", a)
	}
	if g := lcGate(h); g == nil || g.Base != nil {
		t.Errorf("gate %+v, want one with no base", g)
	}
	info, verdict := lcRead(h)
	if verdict.Reply().GetCode() != 0 {
		t.Errorf("read verdict %v", verdict.Reply())
	}
	for key, row := range agentfake.RowsOf(info) {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("read row %s %v", key, row)
		}
	}
}

// A standby whose pool's objects do not list reports stack_left: the
// worker never elects a cntlr over a stack it cannot see.
func TestLifecycleStackLeftUnknownIsLeft(t *testing.T) {
	h := lcHarness(t)
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(lcStandbyReq(2, 5, pb.ReleaseMode_RELEASE_MODE_NONE))
	if info, _ := lcRead(h); info.GetStackLeft() {
		t.Fatal("stack_left with nothing on the node")
	}
	fault := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvConcatGet,
		Code: -5})
	defer fault.Remove()
	if info, _ := lcRead(h); !info.GetStackLeft() {
		t.Error("stack_left false while the concats did not list")
	}
}
