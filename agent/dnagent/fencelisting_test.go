package dnagent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// failListings makes the next n bdev and lvstore listings fail: the leg
// subsystems of the pool are then told by nothing but their NQN.
func (h *harness) failListings(n int) {
	for _, method := range []string{tgt.MethodBdevGetBdevs,
		tgt.MethodBdevLvolGetLvstores} {
		h.fake.AddFault(tgtfake.Fault{Method: method, Times: n,
			Code: -int(syscall.EIO)})
	}
}

// unchangedFence checks that a fence step judged on a listing that did not
// answer changed nothing: no call that changes something since mark, leg
// 1 still admitting the term-1 host with its controller still listed, and
// the pool's record want (nil for none).
func (h *harness) unchangedFence(mark int, cntlid uint16, want *pb.PoolFence) {
	h.t.Helper()
	if m := h.mutationsSince(mark); len(m) > 0 {
		h.t.Errorf("calls that change something: %v", m)
	}
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(1)}) {
		h.t.Errorf("leg 1 admits %v", hosts)
	}
	listed := false
	for _, c := range h.controllers(1) {
		listed = listed || c.Cntlid == uint32(cntlid)
	}
	if !listed {
		h.t.Errorf("controller %d is gone", cntlid)
	}
	rec := h.fenceRec()
	if want == nil && rec != nil || want != nil &&
		(rec.GetTerm() != want.GetTerm() ||
			rec.GetConfirmed() != want.GetConfirmed()) {
		h.t.Errorf("record %v, want %v", rec, want)
	}
}

// The fence is judged on a whole listing alone. With the local files lost
// and the bdev and lvstore listings failing once, the term-1 host still
// admitted and connected, the side's request of term 2 writes no record,
// takes nothing as confirmed and changes nothing; the converge names the
// fence; the re-send, on a whole listing, begins the fence and waits for
// the controller.
func TestNoFenceIsTakenOnAListingThatDidNotAnswer(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	cntlid := h.connect(1, 1, true)
	h.shutdown()
	for _, name := range h.storeFiles() {
		if err := removeFile(h.opts.LocalStore, name); err != nil {
			t.Fatal(err)
		}
	}
	h.start()
	h.dnReq = nil
	h.syncupDn(true, 0)
	h.failListings(1)
	mark := h.callMark()
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	if reply.GetSideInfo().GetFence().GetConfirmed() ||
		!strings.Contains(reply.GetAgentReply().GetDetails(),
			"whole listing") {
		t.Errorf("the side %v, %v", reply.GetAgentReply(), reply.GetSideInfo())
	}
	h.unchangedFence(mark, cntlid, nil)

	reply = h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if fence := reply.GetSideInfo().GetFence(); fence.GetTerm() != 2 ||
		fence.GetConfirmed() || rowStatus(reply.GetSideInfo().
		GetExportInfo()) != pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("the re-send %v", reply.GetSideInfo())
	}
	if hosts := hostsOf(h.sub(1)); len(hosts) != 0 {
		t.Errorf("leg 1 admits %v while the term-1 controller stays", hosts)
	}
}

// A confirmed term-1 fence, its host connected, and a side's request of
// term 2 while the bdev and lvstore listings fail as often as the fence
// lists dnv_tgt: no record of term 2 is written, nothing is confirmed and
// nothing changes.
func TestANewFenceWaitsForAWholeListing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	cntlid := h.connect(1, 1, true)
	h.failListings(3)
	mark := h.callMark()
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	if fence := reply.GetSideInfo().GetFence(); fence.GetTerm() != 1 ||
		!fence.GetConfirmed() {
		t.Errorf("fence %v", fence)
	}
	h.unchangedFence(mark, cntlid, &pb.PoolFence{Term: 1, Confirmed: true})
}

// A fence whose record of the new term was never written is named by the
// read that follows: the read finds the record at the old term, reports
// the export PENDING and answers the leftover code, so that the worker
// sends the request again; the re-send runs the fence and confirms it.
func TestAReadNamesAFenceNoConvergeBegan(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	oc.failWrites("fence-", errNoSpace)
	h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	oc.failWrites("fence-", nil)
	h.srv.refreshSide(traceCtx("read"), h.skey(1), h.srv.getSide(h.skey(1)))
	read := h.sideInfo(1)
	if read.GetAgentReply().GetCode() != common.ReplyCodeLeftover ||
		rowStatus(read.GetSideInfo().GetExportInfo()) !=
			pb.ResStatus_RES_STATUS_PENDING ||
		read.GetSideInfo().GetFence().GetTerm() != 1 {
		t.Errorf("the read %v, %v", read.GetAgentReply(), read.GetSideInfo())
	}
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if fence := reply.GetSideInfo().GetFence(); fence.GetTerm() != 2 ||
		!fence.GetConfirmed() {
		t.Errorf("the re-send %v", reply.GetSideInfo())
	}
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(2)}) {
		t.Errorf("leg 1 admits %v", hosts)
	}
}

// A confirmed fence holds within the call: a host the fence does not name,
// admitted and connected with controllers that stay on two leg
// subsystems, is taken off each with a timeout_ms within the call's bound,
// and the call ends within about that bound. On the leg that admits the
// fence's host the removal is all the pass does; on the leg the fence's
// host is missing from, the export is PENDING and the verdict names it,
// since no waiter goes on; once the controllers go, the re-send admits the
// fence's host there.
func TestTheHoldsRemovalsFitTheCall(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	if err := h.opts.Tgt.NvmfSubsystemRemoveHost(context.Background(),
		tgt.NvmfSubsystemRemoveHostParams{
			NQN:  h.ids().legNqn(testSp, legId(2)),
			Host: hostNqn(1)}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{1, 2} {
		h.addHostByHand(n, strangerNqn())
		if _, err := h.fake.ConnectHost(h.ids().legNqn(testSp, legId(n)),
			tgtfake.HostConn{HostNQN: strangerNqn(), Sticky: true}); err != nil {
			t.Fatal(err)
		}
	}
	mark := h.callMark()
	began := time.Now()
	reply := h.syncupSide(h.sideReq(1, true, 0, 1), common.ReplyCodeLeftover)
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("the hold took %v", took)
	}
	if rowStatus(reply.GetSideInfo().GetExportInfo()) !=
		pb.ResStatus_RES_STATUS_PENDING ||
		!reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("the hold %v", reply.GetSideInfo())
	}
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(1)}) {
		t.Errorf("leg 1 admits %v", hosts)
	}
	if hosts := hostsOf(h.sub(2)); len(hosts) != 0 {
		t.Errorf("leg 2 admits %v while another host's controller stays",
			hosts)
	}
	removals := 0
	for _, c := range h.fake.Calls()[mark:] {
		if c.Method != tgt.MethodNvmfSubsystemRemoveHost {
			continue
		}
		removals++
		var p tgt.NvmfSubsystemRemoveHostParams
		if err := json.Unmarshal(c.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p.TimeoutMs > uint64(h.srv.inCallBound.Milliseconds()) {
			t.Errorf("timeout_ms %d past the bound %v", p.TimeoutMs,
				h.srv.inCallBound)
		}
	}
	if removals != 2 {
		t.Errorf("%d removals", removals)
	}
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	for _, n := range []int{1, 2} {
		if hosts := hostsOf(h.sub(n)); !slices.Equal(hosts,
			[]string{hostNqn(1)}) {
			t.Errorf("leg %d admits %v", n, hosts)
		}
	}
}

// A host found on a leg subsystem once the poll saw the old controllers
// gone is taken off, and the fence's host is admitted on no leg in that
// pass: the fence confirms only once a poll has seen that host's
// controllers gone too.
func TestAHostFoundAtTheEndIsTakenOffBeforeAnyAdmit(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	// The fence lists leg 1's controllers once under the lock, then polls
	// them: its second listing is the poll's first.
	hold := h.holdNth(tgt.MethodNvmfSubsystemGetControllers, 2)
	mark := h.callMark()
	var reply *pb.SyncupSideReply
	done := within(func() {
		reply, _ = h.srv.SyncupSide(traceCtx("fence"),
			h.sideReq(1, true, 0, 2))
	})
	reached(t, hold)
	h.addHostByHand(1, strangerNqn())
	hold.Release()
	mustEnd(t, done, "the fence")
	if reply.GetSideInfo().GetFence().GetConfirmed() ||
		rowStatus(reply.GetSideInfo().GetExportInfo()) !=
			pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("confirmed in the pass that took a host off: %v",
			reply.GetSideInfo())
	}
	eventually(t, "the waiter's confirmation", func() bool {
		return h.fenceRec().GetConfirmed()
	})
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(2)}) {
		t.Errorf("leg 1 admits %v", hosts)
	}
	removed, admitted := -1, -1
	for i, c := range h.fake.Calls()[mark:] {
		switch {
		case c.Method == tgt.MethodNvmfSubsystemRemoveHost &&
			strings.Contains(string(c.Params), strangerNqn()):
			removed = i
		case c.Method == tgt.MethodNvmfSubsystemAddHost && admitted < 0 &&
			strings.Contains(string(c.Params), hostNqn(2)):
			admitted = i
		}
	}
	if removed < 0 || admitted < removed {
		t.Errorf("the stranger taken off at call %d, the host admitted at "+
			"call %d", removed, admitted)
	}
}

// A fence the held requests no longer carry, its record unconfirmed, keeps
// the export PENDING: the converge that finds it superseded answers the
// same as the read after it, naming it while no waiter goes on with it.
func TestASupersededFenceStaysPending(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.srv.backgroundBound = 0
	h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	reply := h.syncupSide(h.sideReq(1, true, 0, 0), common.ReplyCodeLeftover)
	if rowStatus(reply.GetSideInfo().GetExportInfo()) !=
		pb.ResStatus_RES_STATUS_PENDING ||
		reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("the converge %v", reply.GetSideInfo())
	}
	h.srv.refreshSide(traceCtx("read"), h.skey(1), h.srv.getSide(h.skey(1)))
	read := h.sideInfo(1)
	if read.GetAgentReply().GetCode() != common.ReplyCodeLeftover ||
		rowStatus(read.GetSideInfo().GetExportInfo()) !=
			pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("the read %v, %v", read.GetAgentReply(), read.GetSideInfo())
	}
}

// A waiter counts only for its own fence: a term-3 record ends the
// term-2 fence's waiter at once, and when the term-3 fence's removals fail
// before it gets a waiter of its own, the read names it.
func TestAWaiterCountsForItsOwnFenceAlone(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.srv.backgroundBound = time.Hour
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	pk := poolKey(testCluster, testDn, testSp)
	if !h.srv.waiterOf(pk, h.fenceRec()) {
		t.Fatal("no waiter of term 2")
	}
	// The term-2 waiter polls the controllers alone while the term-1
	// controller stays; the term-3 fence's removal of a host admitted by
	// hand fails once its record is written.
	h.addHostByHand(1, strangerNqn())
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfSubsystemRemoveHost,
		Times: 1, Code: -int(syscall.EIO)})
	h.syncupSide(h.sideReq(1, true, 0, 3), common.ReplyCodeLeftover)
	if rec := h.fenceRec(); rec.GetTerm() != 3 || rec.GetConfirmed() {
		t.Fatalf("record %v", rec)
	}
	eventually(t, "the term-2 waiter's end", func() bool {
		return !h.srv.waiterRuns(pk)
	})
	h.srv.refreshSide(traceCtx("read"), h.skey(1), h.srv.getSide(h.skey(1)))
	if read := h.sideInfo(1); read.GetAgentReply().GetCode() !=
		common.ReplyCodeLeftover || rowStatus(read.GetSideInfo().
		GetExportInfo()) != pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("the read %v, %v", read.GetAgentReply(), read.GetSideInfo())
	}
}
