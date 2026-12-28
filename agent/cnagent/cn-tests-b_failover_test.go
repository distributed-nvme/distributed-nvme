package cnagent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The term's life through the agent's RPC entry points: the release under
// a served and an unserved term, the sweep's end of the mirrors, the
// fence watch of a deposed primary, a restart of the node's dnv_tgt and a
// restart of the agent.

// tbMirrorEnds are the mirror stops and deletes the CN fake received since
// the last reset.
func (w *tbWorld) mirrorEnds() (stops, deletes int) {
	return len(w.calls(tgt.MethodDnvMirrorStop)),
		len(w.calls(tgt.MethodDnvMirrorDelete))
}

// A mirror stops in order only under a served term. A release in HOLD
// of a served term stops the mirrors in order, and the next start of the
// pool skips the lease wait on that clean start; a release of a term not
// served yet deletes them, and the next start waits the whole lease.
func TestTbReleaseFollowsTheServedTerm(t *testing.T) {
	for _, served := range []bool{true, false} {
		name := "served"
		if !served {
			name = "not served"
		}
		t.Run(name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5, 7})
			w.sync(tbPrimary(2, 5))
			if served {
				w.clock.advance(tbLeaseWait())
				w.waitServed(5)
			}
			w.fake.ResetCalls()
			r := w.sync(tbStandby(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
			if r.GetCntlrInfo().GetReleased() != 6 {
				t.Fatalf("released %d (%s)", r.GetCntlrInfo().GetReleased(),
					tbPoolDetails(r.GetCntlrInfo()))
			}
			stops, deletes := w.mirrorEnds()
			switch {
			case served && (stops != 2 || deletes != 0):
				t.Errorf("served: %d stops, %d deletes", stops, deletes)
			case !served && (stops != 0 || deletes != 2):
				t.Errorf("not served: %d stops, %d deletes", stops, deletes)
			}
			for _, c := range w.calls(tgt.MethodBdevLvolUnloadLvstore) {
				if lcParam(c, "abandon") == true {
					t.Errorf("a release abandoned its store: %s", c.Params)
				}
			}
			if left := lcLeft(w.harness, w.names()); slices.ContainsFunc(left,
				func(k string) bool { return k != "gate" && k != "subsystem" }) {
				t.Errorf("left after the release: %v", left)
			}
			// The pool's next primary (this cntlr again, at term 7).
			r = w.sync(tbPrimary(4, 7))
			skipped := r.GetCntlrInfo().GetTermServed() == 7
			if skipped != served {
				t.Errorf("term_served %d (pool %q), want a skip %t",
					r.GetCntlrInfo().GetTermServed(),
					tbPoolDetails(r.GetCntlrInfo()), served)
			}
		})
	}
}

// The sweep ends the mirrors a level no longer keeps in order only under a
// served term, and deletes them under a term not served yet; the store
// unloads clean while the cntlr serves its term.
func TestTbSweepStopsMirrorsOnlyUnderAServedTerm(t *testing.T) {
	for _, served := range []bool{true, false} {
		name := "served"
		if !served {
			name = "not served"
		}
		t.Run(name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.sync(tbPrimary(2, 5))
			if served {
				w.clock.advance(tbLeaseWait())
				w.waitServed(5)
			}
			w.fake.ResetCalls()
			req := tbPrimary(3, 5)
			req.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
			w.sync(req, 0, 4)
			stops, deletes := w.mirrorEnds()
			switch {
			case served && (stops != 2 || deletes != 0):
				t.Errorf("served: %d stops, %d deletes", stops, deletes)
			case !served && (stops != 0 || deletes != 2):
				t.Errorf("not served: %d stops, %d deletes", stops, deletes)
			}
			unloads := w.calls(tgt.MethodBdevLvolUnloadLvstore)
			if len(unloads) != 1 || lcParam(unloads[0], "abandon") == true {
				t.Errorf("unloads %v, want one clean", unloads)
			}
			pr := w.probe()
			for _, c := range w.names().ctrlrs {
				if x, _ := pr.Ctrlr(c); x == nil {
					t.Errorf("leg %s gone at NO_MIRROR, which keeps the legs", c)
				}
			}
			if a := w.ana(testNqn, 1); a != anaInaccessible {
				t.Errorf("listener %q at NO_MIRROR", a)
			}
		})
	}
}

// The fence watch: once the DNs fence this primary's host NQN for another
// primary's term, its mirrors lose their lease, and the watch's next round
// tears the stack down as deposed (frozen, the listener inaccessible, the
// gates released, the mirrors deleted, never stopped, the legs detached)
// with no call from the worker; the term is never served on this node
// again.
func TestTbFenceWatchTearsDownADeposedPrimary(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	// The DNs fence the term's host: every leg subsystem drops it.
	for _, legs := range testLegs {
		for _, id := range legs {
			if err := w.dc.NvmfSubsystemRemoveHost(context.Background(),
				tgt.NvmfSubsystemRemoveHostParams{NQN: legsNqn(id),
					Host: tbHostNqn(5)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.fake.ResetCalls()
	w.s.fenceRound(w.ctx)
	muts := w.mutations()
	freeze := lcIndex(muts, tgt.MethodDnvMirrorFreeze)
	ana := lcIndex(muts, tgt.MethodNvmfSubsystemListenerSetAnaState)
	del := lcIndex(muts, tgt.MethodDnvMirrorDelete)
	detach := lcIndex(muts, tgt.MethodBdevNvmeDetachController)
	if freeze < 0 || ana < freeze || del < ana || detach < del {
		t.Errorf("deposed teardown order %v", muts)
	}
	if lcIndex(muts, tgt.MethodDnvMirrorStop) >= 0 {
		t.Error("a deposed primary stopped a mirror in order")
	}
	if left := lcLeft(w.harness, w.names()); slices.ContainsFunc(left,
		func(k string) bool { return k != "gate" && k != "subsystem" }) {
		t.Errorf("left after the watch: %v", left)
	}
	if a := w.ana(testNqn, 1); a != anaInaccessible {
		t.Errorf("listener %q after the watch", a)
	}
	// The worker still sends term 5: the legs refuse the fenced host, their
	// rows read unhealthy, and nothing of the stack comes back.
	w.fake.ResetCalls()
	r := w.sync(tbPrimary(3, 5), 0, 4)
	for _, id := range []uint64{0x21, 0x22, 0x23, 0x24} {
		if row := r.GetCntlrInfo().GetLegIdToLeg()[id]; row.GetStatus() ==
			pb.ResStatus_RES_STATUS_OK {
			t.Errorf("leg %x row %v after the fence", id, row)
		}
	}
	for _, m := range []string{tgt.MethodDnvMirrorCreate, tgt.MethodDnvMirrorStart,
		tgt.MethodBdevLvolCreateLvstore, tgt.MethodDnvGateAttach} {
		if lcIndex(w.mutations(), m) >= 0 {
			t.Errorf("a deposed term sent %s", m)
		}
	}
	if a := w.ana(testNqn, 1); a == anaOptimized {
		t.Error("a deposed term's listener optimized")
	}
	if ts := r.GetCntlrInfo().GetTermServed(); ts != 0 {
		t.Errorf("a deposed term reads served: term_served %d", ts)
	}
	if tf := w.s.termOf(testKey); tf.GetTerm() != 5 || tf.GetServed() {
		t.Errorf("term file %v after the deposed teardown", tf)
	}
}

// A restart of the node's dnv_tgt loses every stack: the cntlr's term,
// entered under the old instance, is never served again; every row reads
// DATA_PLANE_RESTARTED (the host side's, and the lost stack's mirrors,
// concat, store and lvol; no leg row) and the stamp says the data plane
// restarted, while nothing of the stack is built; the worker promotes the
// same cntlr at a new term, which builds the stack again from the legs
// (the volume found in the store, not made again) and waits the whole
// lease (no clean start).
func TestTbDataPlaneRestart(t *testing.T) {
	w := newTbWorld(t, []uint64{5, 6})
	w.bringUp(2, 5)
	if err := w.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	r := w.sync(tbPrimary(3, 5))
	info := r.GetCntlrInfo()
	if !r.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("the stamp does not say the data plane restarted")
	}
	// The standby shape built; the host side's rows and the lost stack's,
	// each an error.
	rows := map[string]*pb.ResInfo{
		"subsystem": info.GetSsIdToSubsystem()[testSs],
		"namespace": info.GetNsIdToNamespace()[testNs],
		"gate":      info.GetNsIdToGate()[testNs],
		"concat":    info.GetSliceIdToConcat()[testSlice],
		"store":     info.GetSliceIdToStore()[testSlice],
		"lvol":      tbLvolRow(info, testTd, testSlice),
	}
	for grpId, row := range info.GetGrpIdToMirror() {
		rows[fmt.Sprintf("mirror %d", grpId)] = row
	}
	if len(info.GetGrpIdToMirror()) == 0 {
		t.Errorf("no mirror row of a lost term: %s", tbRows(info))
	}
	for what, row := range rows {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			row.GetReason() != pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
			t.Errorf("%s row %v, want an error DATA_PLANE_RESTARTED", what, row)
		}
	}
	if len(info.GetLegIdToLeg()) != 0 {
		t.Errorf("leg rows of a lost term: %s", tbRows(info))
	}
	if info.GetTermServed() != 0 || len(info.GetGrpIdToMirrorInfo()) != 0 ||
		len(info.GetNsIdToGateInfo()) != 0 {
		t.Errorf("typed fields of a lost term: %s", tbRows(info))
	}
	for _, m := range w.mutations() {
		if strings.HasPrefix(m, "dnv_mirror") || strings.HasPrefix(m, "bdev_lvol") ||
			m == tgt.MethodBdevNvmeAttachController {
			t.Errorf("a lost term built: %s", m)
		}
	}
	if a := w.ana(testNqn, 1); a == anaOptimized {
		t.Error("a lost term's listener optimized")
	}
	// The read reports the same.
	rinfo, _ := w.read()
	if row := rinfo.GetSsIdToSubsystem()[testSs]; row.GetReason() !=
		pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("read subsystem row %v", row)
	}
	if row := rinfo.GetSliceIdToStore()[testSlice]; row.GetReason() !=
		pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("read store row %v", row)
	}

	// The same cntlr, promoted again at a new term.
	w.fake.ResetCalls()
	r = w.sync(tbPrimary(4, 6))
	if r.GetCntlrInfo().GetTermServed() == 6 {
		t.Error("a start after a dnv_tgt restart skipped the lease wait")
	}
	for _, c := range w.calls(tgt.MethodBdevNvmeAttachController) {
		if lcParam(c, "hostnqn") != tbHostNqn(6) {
			t.Errorf("leg attached by %v", lcParam(c, "hostnqn"))
		}
	}
	if n := len(w.calls(tgt.MethodBdevLvolCreate)); n != 0 {
		t.Errorf("the volume made again (%d creates)", n)
	}
	if n := len(w.calls(tgt.MethodBdevLvolCreateLvstore)); n != 0 {
		t.Errorf("the store made again (%d creates)", n)
	}
	if n := len(w.calls(tgt.MethodDnvMirrorCreate)); n != 0 {
		t.Errorf("a mirror made again (%d creates)", n)
	}
	w.clock.advance(tbLeaseWait())
	w.waitServed(6)
	if tf := w.s.termOf(testKey); tf.GetInstance() != w.fake.Instance() {
		t.Errorf("term file %v, want the new instance %s", tf, w.fake.Instance())
	}
	info, _ = w.read()
	if info.GetTermServed() != 6 ||
		tbLvolRow(info, testTd, testSlice).GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the new term: served %d, lvol %v", info.GetTermServed(),
			tbLvolRow(info, testTd, testSlice))
	}
}

// A pool with no host-facing subsystem (no volume exported) whose
// primary's dnv_tgt restarted reports its loss all the same: the lost
// stack's rows, each an error with DATA_PLANE_RESTARTED, so that the worker
// sees the cntlr unhealthy and its term lost (dnv-worker.md AR5).
func TestTbDataPlaneRestartWithNoHostSide(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	noHost := func(rev, term uint64) *pb.SyncupCntlrRequest {
		req := tbPrimary(rev, term)
		req.NqnToSubsystem = nil
		return req
	}
	w.sync(noHost(2, 5))
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	w.waitNoWaiter()
	if err := w.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	for _, info := range []*pb.CntlrInfo{w.sync(noHost(3, 5)).GetCntlrInfo(),
		func() *pb.CntlrInfo { i, _ := w.read(); return i }()} {
		n := 0
		for _, m := range []map[uint64]*pb.ResInfo{info.GetGrpIdToMirror(),
			info.GetSliceIdToConcat(), info.GetSliceIdToStore(),
			info.GetTdIdToVolume()[testTd].GetSliceIdToLvol()} {
			for _, row := range m {
				n++
				if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
					row.GetReason() != pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
					t.Errorf("row %v, want an error DATA_PLANE_RESTARTED", row)
				}
			}
		}
		if n == 0 || len(info.GetSsIdToSubsystem()) != 0 {
			t.Errorf("a lost cntlr with no host side: %d stack rows: %s", n,
				tbRows(info))
		}
	}
}

// An agent restart over a node whose stack serves its term changes
// nothing: the start's pass sends reads only, the term stays served under
// the same dnv_tgt instance with no new wait, and the stamp says no data
// plane restart.
func TestTbAgentRestartSendsReadsOnly(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	// A pass of its own settles what the first build left to a later pass.
	w.sync(tbPrimary(2, 5))
	w.fake.ResetCalls()
	w2 := w.restart()
	if muts := w2.mutations(); len(muts) != 0 {
		t.Errorf("the restart pass changed the node: %v", muts)
	}
	if !w2.served(5) || w2.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Errorf("after the restart: served %t, waiting %t", w2.served(5),
			w2.s.waiting(testKey, waitKeyLease(testKey)))
	}
	if a := w2.ana(testNqn, 1); a != anaOptimized {
		t.Errorf("listener %q after the restart", a)
	}
	reply, err := w2.s.GetCntlrInfo(w2.ctx, &pb.GetCntlrInfoRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr)})
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("an agent restart reads as a data plane restart")
	}
	if reply.GetCntlrInfo().GetTermServed() != 5 {
		t.Errorf("term_served %d after the restart",
			reply.GetCntlrInfo().GetTermServed())
	}
}

// An agent that restarts before its term is served loses the receipts of
// the confirmations: it waits a whole lease plus the margin from its own
// start, never from a receipt of the process before it.
func TestTbAgentRestartWaitsFromItsOwnStart(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.sync(tbPrimary(2, 5))
	w.clock.advance(tbLeaseWait() - time.Second)
	w2 := w.restart()
	if w2.served(5) {
		t.Fatal("served at the restart")
	}
	if !w2.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Fatal("no lease waiter after the restart")
	}
	// The first process's anchor plus lease and margin has passed on any
	// clock by now; the new process's has not.
	w2.clock.advance(2 * time.Second)
	tbSettle()
	if w2.served(5) {
		t.Fatal("served from the first process's receipt")
	}
	w2.clock.advance(tbLeaseWait())
	w2.waitServed(5)
}
