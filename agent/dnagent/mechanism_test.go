package dnagent

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A request whose save to the local store fails is refused with the save's
// code and the revision the agent holds; nothing is converged.
func TestSaveFailedRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a folder of no write permission")
	}
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	held := h.dnReq.GetRevision()
	if err := os.Chmod(h.opts.LocalStore, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(h.opts.LocalStore, 0o755) })
	mark := h.callMark()
	h.dropSide(1)
	reply := h.syncupDn(true, common.ReplyCodeSaveFailed)
	if reply.GetRevision() != held || reply.GetSaveTime() != nil {
		t.Errorf("refused save: %v", reply)
	}
	side := h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeSaveFailed)
	if side.GetSideInfo() != nil {
		t.Errorf("refused side save carries info: %v", side)
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("a refused request changed %v", m)
	}
	if h.sub(1) == nil {
		t.Error("a refused request removed the side")
	}
}

// A request is saved before its converge: with the converge's first call
// held, the local store already holds the request.
func TestSavedBeforeConverge(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevAioCreate, Times: 1,
		Hold: hold})
	done := make(chan struct{})
	req := h.dnRequest(false)
	go func() {
		defer close(done)
		h.srv.SyncupDn(context.Background(), req)
	}()
	<-hold.Reached()
	saved := &pb.SyncupDnRequest{}
	if err := h.srv.store.Load(context.Background(),
		h.srv.nf.LocalDnPath(testCluster, testDn), saved); err != nil ||
		saved.GetRevision() != req.GetRevision() {
		t.Errorf("while the converge runs: %v, %v", saved, err)
	}
	hold.Release()
	<-done
}

// A call refused for an object the agent does not hold leaves no lock entry
// behind.
func TestRefusalLeavesNoLock(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	before := h.srv.locks.ObjCount()
	h.syncupSide(h.sideReq(1, false, 0, 0), common.ReplyCodeUnknownObject)
	if _, err := h.srv.GetSideInfo(context.Background(),
		&pb.GetSideInfoRequest{ClusterId: testCluster, DnId: testDn,
			SidePointer: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	if after := h.srv.locks.ObjCount(); after != before {
		t.Errorf("lock entries %d, were %d", after, before)
	}
}

// The agent's stop joins its background work: a fence waiter that waits
// for a stuck controller ends with the stop, and writes nothing.
func TestStopJoinsTheWaiter(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.srv.backgroundBound = time.Hour
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if !h.srv.waiterRuns(poolKey(testCluster, testDn, testSp)) {
		t.Fatal("no waiter")
	}
	stopped := make(chan struct{})
	go func() {
		h.shutdown()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop does not end")
	}
	if h.fenceRec().GetConfirmed() {
		t.Error("the waiter confirmed at the stop")
	}
}

// The local store row: OK while saves hold; once a save is refused by the
// disk, a read's probe that holds clears the refusal (SH35).
func TestLocalStoreRow(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a folder of no write permission")
	}
	h := newHarness(t, harnessOpts{})
	info := h.syncupDn(false, 0).GetDnInfo()
	if rowStatus(info.GetLocalStoreInfo()) != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("store row %v", info.GetLocalStoreInfo())
	}
	if err := os.Chmod(h.opts.LocalStore, 0o500); err != nil {
		t.Fatal(err)
	}
	h.syncupDn(false, common.ReplyCodeSaveFailed)
	if err := os.Chmod(h.opts.LocalStore, 0o755); err != nil {
		t.Fatal(err)
	}
	st := h.srv.getDn(dnKey(testCluster, testDn))
	info, _, _ = h.srv.convergeDn(context.Background(), st, false, sweepReport)
	if rowStatus(info.GetLocalStoreInfo()) != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after a read's probe: %v", info.GetLocalStoreInfo())
	}
}

// The agent's calls to dnv_tgt never run on the gRPC call's context: a
// SyncupSide whose call ends while its converge is held still converges to
// its end, and the side is exported.
func TestCancelledCallConvergesToItsEnd(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.syncupDn(false, 0)
	h.syncupSide(h.sideReq(1, false, 0, 0), 0)
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfCreateSubsystem,
		Times: 1, Hold: hold})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *pb.SyncupSideReply, 1)
	go func() {
		reply, _ := h.srv.SyncupSide(ctx, h.sideReq(1, true, 0, 1))
		done <- reply
	}()
	<-hold.Reached()
	cancel()
	hold.Release()
	reply := <-done
	if rowStatus(reply.GetSideInfo().GetExportInfo()) !=
		pb.ResStatus_RES_STATUS_OK || h.sub(1) == nil ||
		len(hostsOf(h.sub(1))) != 1 {
		t.Errorf("after the call's end: %v, %v", reply.GetSideInfo(),
			h.sub(1))
	}
}
