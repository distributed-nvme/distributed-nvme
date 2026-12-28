package cnagent

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Step 11b through the agent's RPC entry points: the take under the barrier
// of the origin's serving gate, the snapshot volume attached only once the
// request says it is created, a created snapshot volume that goes missing
// is VOLUME_LOST, and a take another term left uncreated is torn and taken
// again.

// The snapshot volume of the tests, of the harness's volume, and its
// namespace.
const (
	tbSnapTd = 0x46
	tbSnapNs = 0x53
)

// tbSnapReq is the harness primary's request at term with the snapshot
// volume of the harness volume (created as said) exported as namespace 2 of
// the subsystem; the harness volume itself is created.
func tbSnapReq(rev, term uint64, created bool) *pb.SyncupCntlrRequest {
	req := tbPrimary(rev, term)
	req.TdList[0].Created = true
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: tbSnapTd,
		Size: 64 << 20, OriginTdId: testTd, Created: created})
	ss := req.NqnToSubsystem[testNqn]
	ss.NsList = append(ss.NsList, &pb.Namespace{NsId: tbSnapNs, NsIdx: 2,
		TdId: tbSnapTd, DevUuid: "7c8d9e0f-1a2b-4c3d-8e4f-5a6b7c8d9e0f",
		DevNguid: "7c8d9e0f1a2b4c3d8e4f5a6b7c8d9e0f"})
	return req
}

// snapGate is the snapshot volume's namespace's gate as the node lists it.
func (w *tbWorld) snapGate() *tgt.GateStatus {
	w.t.Helper()
	g, err := w.client.GetGate(w.ctx, w.s.nf.GateName(testCluster, testCn,
		testSp, tbSnapNs))
	if err != nil {
		w.t.Fatal(err)
	}
	return g
}

// A serving primary takes a snapshot inside the barrier of the origin's
// gate (suspended with the action resume, then resumed: the hosts' IO
// waits, never fails), the hidden snapshot then its clone; the snapshot
// volume's rows read OK but its namespace has no base until the request
// says it is created, and then it is attached and optimized with no new
// take. A created snapshot volume whose lvol goes is VOLUME_LOST, never
// taken again.
func TestTbSnapshotAttachedOnlyOnceCreated(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	w.fake.ResetCalls()
	r := w.sync(tbSnapReq(3, 5, false))
	muts := w.mutations()
	suspend := lcIndex(muts, tgt.MethodDnvGateSuspend)
	snap := lcIndex(muts, tgt.MethodBdevLvolSnapshot)
	resume := lcIndex(muts, tgt.MethodDnvGateResume)
	clone := lcIndex(muts, tgt.MethodBdevLvolClone)
	if suspend < 0 || snap < suspend || resume < snap || clone < resume {
		t.Fatalf("take order %v", muts)
	}
	if c := w.calls(tgt.MethodDnvGateSuspend)[0]; lcParam(c, "action") != "resume" ||
		lcParam(c, "name") != w.names().gate {
		t.Errorf("barrier %s", c.Params)
	}
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("snapshot lvol row %v", row)
	}
	if g := w.snapGate(); g.Base != nil {
		t.Errorf("an uncreated snapshot volume's gate has a base %+v", g.Base)
	}
	if g := lcGate(w.harness); g.State != tgt.GateActive || g.Hold != nil {
		t.Errorf("origin's gate after the take: %s, hold %+v", g.State, g.Hold)
	}
	if a := w.ana(testNqn, 2); a == anaOptimized {
		t.Error("an uncreated snapshot volume's group optimized")
	}

	// The worker records it created.
	w.fake.ResetCalls()
	w.sync(tbSnapReq(4, 5, true))
	for _, m := range []string{tgt.MethodBdevLvolSnapshot, tgt.MethodBdevLvolClone,
		tgt.MethodDnvGateSuspend} {
		if lcIndex(w.mutations(), m) >= 0 {
			t.Errorf("a created snapshot volume sent %s", m)
		}
	}
	alias := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, tbSnapTd)
	lv, err := w.probe().Lvols(w.names().store)
	if err != nil || lv[alias] == nil {
		t.Fatalf("snapshot lvol %s: %v", alias, err)
	}
	if g := w.snapGate(); g.Base == nil || g.Base.Name != lv[alias].UUID {
		t.Errorf("created snapshot volume's gate base %+v, want %s", g.Base,
			lv[alias].UUID)
	}
	if a := w.ana(testNqn, 2); a != anaOptimized {
		t.Errorf("created snapshot volume's group %q", a)
	}

	// Its lvol goes by hand.
	w.releaseByHand(w.s.nf.GateName(testCluster, testCn, testSp, tbSnapNs))
	if err := w.client.BdevLvolDelete(w.ctx, alias); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	r = w.sync(tbSnapReq(5, 5, true), 0, 4)
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetReason() !=
		pb.ResReason_RES_REASON_VOLUME_LOST {
		t.Errorf("lost snapshot lvol row %v", row)
	}
	for _, m := range []string{tgt.MethodBdevLvolSnapshot, tgt.MethodBdevLvolClone} {
		if lcIndex(w.mutations(), m) >= 0 {
			t.Errorf("a lost snapshot volume taken again: %s", m)
		}
	}
}

// A take noted under one term that the request still says not created when
// the pool's next term builds is torn: another primary may have found it
// torn already, so every piece goes and the take runs again under the new
// term. On the same node the new term's build finds the origin's gate as
// the deposed teardown left it (suspended by a release, which fails its
// queue at its deadline and never resumes by itself): no write passes it,
// so the take runs in that same converge, and the next one adopts it.
func TestTbSnapshotTornAtANewTerm(t *testing.T) {
	w := newTbWorld(t, []uint64{5, 6})
	w.bringUp(2, 5)
	w.sync(tbSnapReq(3, 5, false))
	w.fake.ResetCalls()
	r := w.sync(tbSnapReq(4, 6, false))
	nf := w.s.nf
	c3 := nf.VolumeAlias(testCluster, testSp, testSlice, tbSnapTd)
	muts := w.mutations()
	del, take := -1, -1
	for i, c := range w.fake.Mutations() {
		switch c.Method {
		case tgt.MethodBdevLvolDelete:
			if n, _ := lcParam(c, "name").(string); n == c3 && del < 0 {
				del = i
			}
		case tgt.MethodBdevLvolSnapshot:
			take = i
		}
	}
	if del < 0 {
		t.Errorf("the torn take's volume not deleted: %v", muts)
	}
	if take < del {
		t.Errorf("not taken again after the delete: %v", muts)
	}
	made := w.s.madeOf(tbSnapReq(4, 6, false))
	if term, ok := made.SnapshotTerm(tbSnapTd); !ok || term != 6 {
		t.Errorf("made note %d %t, want term 6", term, ok)
	}
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("retaken snapshot lvol row %v", row)
	}
	if g := w.snapGate(); g.Base != nil {
		t.Errorf("a retaken, uncreated snapshot volume's gate has a base %+v", g.Base)
	}
	w.fake.ResetCalls()
	r = w.sync(tbSnapReq(5, 6, false))
	for _, m := range []string{tgt.MethodBdevLvolDelete, tgt.MethodBdevLvolSnapshot} {
		if lcIndex(w.mutations(), m) >= 0 {
			t.Errorf("the take under the term not adopted: %s", m)
		}
	}
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("adopted snapshot lvol row %v", row)
	}
}

// A take noted in the made file under the request's term survives an agent
// restart: the new process adopts its pieces (no delete, no new take), and
// attaches the snapshot volume once the request says it is created.
func TestTbSnapshotTakeSurvivesAnAgentRestart(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	w.sync(tbSnapReq(3, 5, false))
	w.fake.ResetCalls()
	w2 := w.restart()
	for _, m := range []string{tgt.MethodBdevLvolDelete, tgt.MethodBdevLvolSnapshot,
		tgt.MethodBdevLvolClone, tgt.MethodDnvGateSuspend} {
		if lcIndex(w2.mutations(), m) >= 0 {
			t.Errorf("the restart pass sent %s", m)
		}
	}
	w2.fake.ResetCalls()
	r := w2.sync(tbSnapReq(4, 5, false))
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("adopted snapshot lvol row %v", row)
	}
	for _, m := range []string{tgt.MethodBdevLvolDelete, tgt.MethodBdevLvolSnapshot} {
		if lcIndex(w2.mutations(), m) >= 0 {
			t.Errorf("a take noted under the term sent %s after a restart", m)
		}
	}
	w2.sync(tbSnapReq(5, 5, true))
	if g := w2.snapGate(); g.Base == nil {
		t.Error("the created snapshot volume has no base after the restart")
	}
}

// A take that fails is called off cleanly (the origin's gate resumed,
// nothing of it left) and is not tried again in every converge: the next
// try comes once the retry delay has passed.
func TestTbFailedTakeWaitsItsRetry(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSnapshot, Times: 1,
		Code: -22})
	w.fake.ResetCalls()
	r := w.sync(tbSnapReq(3, 5, false), 0, 4)
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() ==
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("a failed take's row %v", row)
	}
	if g := lcGate(w.harness); g.State != tgt.GateActive {
		t.Errorf("origin's gate %s after the failed take", g.State)
	}
	if lv, _ := w.probe().Lvols(w.names().store); lv[w.s.nf.VolumeAlias(
		testCluster, testSp, testSlice, tbSnapTd)] != nil {
		t.Error("a piece of the failed take stays")
	}
	w.fake.ResetCalls()
	w.sync(tbSnapReq(4, 5, false), 0, 4)
	for _, m := range []string{tgt.MethodDnvGateSuspend, tgt.MethodBdevLvolSnapshot} {
		if lcIndex(w.mutations(), m) >= 0 {
			t.Errorf("tried again at once: %s", m)
		}
	}
	w.clock.advance(snapRetry)
	w.fake.ResetCalls()
	r = w.sync(tbSnapReq(5, 5, false))
	if lcIndex(w.mutations(), tgt.MethodBdevLvolSnapshot) < 0 {
		t.Errorf("not tried after the retry delay: %v", w.mutations())
	}
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("taken snapshot lvol row %v", row)
	}
}

// The read of a snapshot volume the request does not say created reads its
// lvols OK only when the made file notes the take under the request's term:
// a torn take whose delete did not end is never OK from presence alone, so
// that the worker never records it created.
func TestTbUncreatedSnapshotNeverReadsOkFromPresence(t *testing.T) {
	w := newTbWorld(t, []uint64{5, 6})
	w.bringUp(2, 5)
	w.sync(tbSnapReq(3, 5, false))
	// Term 6 finds the take torn; its deletes are refused.
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolDelete, Code: -16})
	r := w.sync(tbSnapReq(4, 6, false), 0, 4)
	if row := tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice); row.GetStatus() ==
		pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("converge: a torn take's row %v", row)
	}
	info, _ := w.read()
	if row := tbLvolRow(info, tbSnapTd, testSlice); row.GetStatus() ==
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("read: a torn take's row %v", row)
	}
}
