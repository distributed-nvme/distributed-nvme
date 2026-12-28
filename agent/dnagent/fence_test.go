package dnagent

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The fence's decisions on the record and the request's fence: a lower
// term, or the record's term with another host, is refused; the record's
// term and host hold when confirmed and resume when not; a higher term, or
// no record, is a new fence.
func TestFenceDecisions(t *testing.T) {
	rec := func(term uint64, host string, confirmed bool) *pb.PoolFence {
		return &pb.PoolFence{Term: term, HostNqn: host, Confirmed: confirmed}
	}
	want := func(term uint64, host string) *pb.Fence {
		return &pb.Fence{Term: term, HostNqn: host}
	}
	for _, tc := range []struct {
		name string
		rec  *pb.PoolFence
		want *pb.Fence
		got  fenceDecision
	}{
		{"no record", nil, want(1, "a"), fenceNew},
		{"higher term, same host", rec(1, "a", true), want(2, "a"), fenceNew},
		{"higher term", rec(1, "a", false), want(2, "b"), fenceNew},
		{"lower term", rec(3, "a", true), want(2, "a"), fenceRefuseLower},
		{"same term, other host", rec(2, "a", true), want(2, "b"),
			fenceRefuseOther},
		{"same term, other host, unconfirmed", rec(2, "a", false),
			want(2, "b"), fenceRefuseOther},
		{"confirmed", rec(2, "a", true), want(2, "a"), fenceHolds},
		{"unconfirmed", rec(2, "a", false), want(2, "a"), fenceResume},
	} {
		if got := decideFence(tc.rec, tc.want); got != tc.got {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.got)
		}
	}
}

// connect plays the host of term connecting to leg n's subsystem.
func (h *harness) connect(n int, term uint64, sticky bool) uint16 {
	h.t.Helper()
	cntlid, err := h.fake.ConnectHost(h.ids().legNqn(testSp, legId(n)),
		tgtfake.HostConn{HostNQN: hostNqn(term), Sticky: sticky})
	if err != nil {
		h.t.Fatal(err)
	}
	return cntlid
}

// controllers lists leg n's controllers.
func (h *harness) controllers(n int) []tgt.NvmfController {
	h.t.Helper()
	ctrls, err := h.opts.Tgt.NvmfSubsystemGetControllers(
		context.Background(), h.ids().legNqn(testSp, legId(n)))
	if err != nil {
		h.t.Fatal(err)
	}
	return ctrls
}

// A higher term fences the pool's legs on the disk node: the record of the
// new term is written unconfirmed before any call, every host is taken off,
// the old host's controllers go, the new host is admitted, and the record
// is confirmed; the reply carries the typed fence.
func TestFenceNewTerm(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, false)
	mark := h.callMark()
	side := h.syncupSide(h.sideReq(1, true, 0, 2), 0).GetSideInfo()
	if f := side.GetFence(); f.GetTerm() != 2 || !f.GetConfirmed() ||
		f.GetHostNqn() != hostNqn(2) ||
		rowStatus(side.GetExportInfo()) != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the fence of term 2: %v", side)
	}
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(2)}) {
		t.Errorf("hosts %v", hosts)
	}
	if ctrls := h.controllers(1); len(ctrls) != 0 {
		t.Errorf("controllers %v", ctrls)
	}
	methods := h.mutationsSince(mark)
	remove := slices.Index(methods, tgt.MethodNvmfSubsystemRemoveHost)
	add := slices.Index(methods, tgt.MethodNvmfSubsystemAddHost)
	if remove < 0 || add < remove {
		t.Errorf("calls %v", methods)
	}
	if rec := h.fenceRec(); rec.GetTerm() != 2 || !rec.GetConfirmed() {
		t.Errorf("record %v", rec)
	}
}

// The record of a new fence is written before any call of the fence: with
// the removal of the old host held, the record already holds the new term,
// unconfirmed.
func TestFenceRecordBeforeAnyCall(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfSubsystemRemoveHost,
		Times: 1, Hold: hold})
	done := make(chan *pb.SyncupSideReply, 1)
	go func() {
		reply, _ := h.srv.SyncupSide(context.Background(),
			h.sideReq(1, true, 0, 2))
		done <- reply
	}()
	<-hold.Reached()
	if rec := h.fenceRec(); rec.GetTerm() != 2 || rec.GetConfirmed() {
		t.Errorf("record while the first removal is held: %v", rec)
	}
	hold.Release()
	reply := <-done
	if !reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("after the release: %v", reply.GetSideInfo())
	}
}

// The agent never confirms a fence on a timeout: while a controller of the
// old host stays listed, the call ends PENDING with the record unconfirmed
// and the new host not admitted; the waiter goes on, and confirms once the
// controller is gone.
func TestFenceWaitsAndNeverConfirmsOnTimeout(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	start := time.Now()
	side := h.syncupSide(h.sideReq(1, true, 0, 2), 0).GetSideInfo()
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the call took %v", took)
	}
	if rowStatus(side.GetExportInfo()) != pb.ResStatus_RES_STATUS_PENDING ||
		side.GetFence().GetConfirmed() || side.GetFence().GetTerm() != 2 {
		t.Errorf("with a stuck controller: %v", side)
	}
	if hosts := hostsOf(h.sub(1)); len(hosts) != 0 {
		t.Errorf("hosts %v while the old controller stays", hosts)
	}
	if !h.srv.waiterRuns(poolKey(testCluster, testDn, testSp)) {
		t.Error("no waiter goes on")
	}
	time.Sleep(50 * time.Millisecond)
	if h.fenceRec().GetConfirmed() {
		t.Fatal("confirmed while the old controller is listed")
	}
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the waiter's confirmation", func() bool {
		return h.fenceRec().GetConfirmed()
	})
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(2)}) {
		t.Errorf("hosts %v", hosts)
	}
}

// A waiter that reaches its bound ends without confirming; the side's
// verdict then names the fence, so that the worker sends the SyncupSide
// again, which resumes it.
func TestFenceWaiterBound(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.srv.backgroundBound = 400 * time.Millisecond
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	eventually(t, "the waiter's end", func() bool {
		return !h.srv.waiterRuns(poolKey(testCluster, testDn, testSp))
	})
	if h.fenceRec().GetConfirmed() {
		t.Fatal("confirmed at the waiter's bound")
	}
	h.srv.backgroundBound = 0
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), 4)
	if reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Fatal("confirmed with the old controller listed")
	}
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	reply = h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if !reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("the resume: %v", reply.GetSideInfo())
	}
}

// A waiter whose fence was superseded writes nothing: a higher term arrives
// while it waits, and once the old controllers go, the record holds the
// higher term.
func TestFenceWaiterSuperseded(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	reply := h.syncupSide(h.sideReq(1, true, 0, 3), 0)
	if f := reply.GetSideInfo().GetFence(); f.GetTerm() != 3 ||
		f.GetConfirmed() {
		t.Errorf("term 3 over a waiting term 2: %v", f)
	}
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a confirmation", func() bool {
		return h.fenceRec().GetConfirmed()
	})
	if rec := h.fenceRec(); rec.GetTerm() != 3 ||
		rec.GetHostNqn() != hostNqn(3) {
		t.Errorf("record %v", rec)
	}
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(3)}) {
		t.Errorf("hosts %v", hosts)
	}
}

// A lower term than the record's, and the record's term with another host,
// are refused: the export row names the refusal, and nothing changes. The
// highest term among the held sides of the pool is what the record is
// compared with, so both requests here are the pool's only side's.
func TestFenceRefusals(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 2)
	for _, tc := range []struct {
		name string
		req  func() *pb.SyncupSideRequest
	}{
		{"a lower term", func() *pb.SyncupSideRequest {
			return h.sideReq(1, true, 0, 1)
		}},
		{"another host at the same term", func() *pb.SyncupSideRequest {
			req := h.sideReq(1, true, 0, 2)
			req.SideConf.Fence.HostNqn = common.NewNameFmt("").CntlrHostNqn(
				testCluster, testSp, 2, 2)
			return req
		}},
	} {
		name, req := tc.name, tc.req()
		mark := h.callMark()
		side := h.syncupSide(req, 0).GetSideInfo()
		if rowStatus(side.GetExportInfo()) != pb.ResStatus_RES_STATUS_ERROR ||
			side.GetFence().GetTerm() != 2 {
			t.Errorf("%s: %v", name, side)
		}
		if m := h.mutationsSince(mark); len(m) > 0 {
			t.Errorf("%s: a refused fence changed %v", name, m)
		}
		if rec := h.fenceRec(); rec.GetTerm() != 2 || !rec.GetConfirmed() ||
			rec.GetHostNqn() != hostNqn(2) {
			t.Errorf("%s: record %v", name, rec)
		}
		if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts,
			[]string{hostNqn(2)}) {
			t.Errorf("%s: hosts %v", name, hosts)
		}
	}
}

// The highest term among the held sides of a pool applies to all of them:
// a side whose request carries an older term exports with the newer term's
// host.
func TestFenceHighestTermApplies(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	h.addSides(2)
	h.syncupDn(true, 0)
	h.syncupSide(h.sideReq(2, false, 0, 0), 0)
	side := h.syncupSide(h.sideReq(2, true, 0, 0), 0).GetSideInfo()
	if side.GetFence().GetTerm() != 2 ||
		!slices.Equal(hostsOf(h.sub(2)), []string{hostNqn(2)}) {
		t.Errorf("side 2 with no fence of its own: %v, hosts %v", side,
			hostsOf(h.sub(2)))
	}
}

// Two concurrent SyncupSide calls of one pool on the disk node fence once:
// the second waits for the pool's fence lock and finds the record
// confirmed, so each leg's old host is taken off once.
func TestFenceLockOnePoolTwoSides(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	h.connect(1, 1, false)
	h.connect(2, 1, false)
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfSubsystemRemoveHost,
		Times: 1, Hold: hold})
	mark := h.callMark()
	var wg sync.WaitGroup
	replies := make([]*pb.SyncupSideReply, 2)
	reqs := []*pb.SyncupSideRequest{h.sideReq(1, true, 0, 2),
		h.sideReq(2, true, 0, 2)}
	wg.Add(1)
	go func() {
		defer wg.Done()
		replies[0], _ = h.srv.SyncupSide(context.Background(), reqs[0])
	}()
	<-hold.Reached()
	wg.Add(1)
	go func() {
		defer wg.Done()
		replies[1], _ = h.srv.SyncupSide(context.Background(), reqs[1])
	}()
	time.Sleep(50 * time.Millisecond)
	hold.Release()
	wg.Wait()
	removals := 0
	for _, m := range h.mutationsSince(mark) {
		if m == tgt.MethodNvmfSubsystemRemoveHost {
			removals++
		}
	}
	if removals != 2 {
		t.Errorf("%d removals of a host, want 2: %v", removals,
			h.mutationsSince(mark))
	}
	for i, reply := range replies {
		if !reply.GetSideInfo().GetFence().GetConfirmed() {
			t.Errorf("reply %d: %v", i, reply.GetSideInfo())
		}
	}
	for _, n := range []int{1, 2} {
		if hosts := hostsOf(h.sub(n)); !slices.Equal(hosts,
			[]string{hostNqn(2)}) {
			t.Errorf("leg %d hosts %v", n, hosts)
		}
	}
}

// With the local store lost, a pool whose leg subsystems list no other host
// and have no controller takes the request's fence as confirmed; one with a
// controller listed is fenced anew, the host's own earlier controllers
// included, and waits.
func TestFenceLostFiles(t *testing.T) {
	for _, connected := range []bool{false, true} {
		h := newHarness(t, harnessOpts{})
		h.ready(1, 1)
		if connected {
			h.connect(1, 1, true)
		}
		h.shutdown()
		files := h.storeFiles()
		for _, name := range files {
			if err := removeFile(h.opts.LocalStore, name); err != nil {
				t.Fatal(err)
			}
		}
		h.start()
		// The disk node's list names the side: its lvol and its leg
		// subsystem are wanted, though no file names them, and the sweep
		// leaves them for the side's request.
		h.dnReq = nil
		h.syncupDn(true, 0)
		side := h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
		confirmed := side.GetFence().GetConfirmed()
		if confirmed == connected {
			t.Errorf("connected %v: fence %v, export %v", connected,
				side.GetFence(), side.GetExportInfo())
		}
		if connected {
			if hosts := hostsOf(h.sub(1)); len(hosts) != 0 {
				t.Errorf("hosts %v while the earlier controller stays", hosts)
			}
		}
	}
}
