package cnagent

import (
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The serving of a term, through the agent's RPC entry points (step 13):
// the lease wait counted from this agent's own receipt of the request that
// completed the confirmations relayed by the worker, the skip on a clean
// start's evidence, and the waiter that writes only when the role, the term
// and the stack are those it began under.

// tbSettle waits a little real time, so that a waiter that would end now
// has had its chance.
func tbSettle() { time.Sleep(30 * time.Millisecond) }

// The lease wait counts one lease plus the margin from this agent's receipt
// of the request that completed the confirmations of every leg given to a
// start or create at the term: a leg confirmed in a later request moves the
// anchor to that request's receipt; a request sent again with the same
// confirmations does not move it; the call never waits for the lease.
func TestTbLeaseWaitCountsFromTheRelayReceipt(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	// The first request confirms three legs: the metadata group's mirror is
	// created, the data group's waits for its second leg.
	r := w.sync(fenceLegs(cntlrReq(2, 5, true), 0x21, 0x22, 0x23))
	if w.served(5) || w.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Fatal("a term served or waited for with a slice not up")
	}
	if d := tbPoolDetails(r.GetCntlrInfo()); !strings.Contains(d, "not served yet") {
		t.Errorf("pool condition %q, want the term not served yet", d)
	}
	w.clock.advance(3 * time.Second)
	// The worker relays the fourth confirmation: this receipt is the anchor.
	anchor := w.s.now()
	r = w.sync(tbPrimary(2, 5))
	if d := tbPoolDetails(r.GetCntlrInfo()); !strings.Contains(d, "waiting for the lease until") {
		t.Fatalf("pool condition %q, want the lease wait", d)
	}
	if r.GetCntlrInfo().GetTermServed() != 0 {
		t.Fatal("term_served before the wait")
	}
	if !w.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Fatal("no lease waiter after the reply")
	}
	// The same confirmations sent again a second later: no new anchor.
	w.clock.advance(time.Second)
	w.sync(tbPrimary(2, 5))
	// Lease plus margin after the first request's receipt (the anchor's
	// three seconds before): not yet.
	w.clock.advance(tbLeaseWait() - 3*time.Second - time.Second)
	tbSettle()
	if w.served(5) {
		t.Fatalf("served %v after the first receipt's lease, before the anchor's",
			w.s.now().Sub(anchor))
	}
	// Just short of the anchor's lease plus margin: not yet.
	w.clock.advance(tbLeaseWait() - w.s.now().Sub(anchor) - 50*time.Millisecond)
	tbSettle()
	if w.served(5) {
		t.Fatal("served before lease plus margin after the anchor")
	}
	w.clock.advance(100 * time.Millisecond)
	w.waitServed(5)
	w.waitNoWaiter()
	if a := w.ana(testNqn, 1); a != anaOptimized {
		t.Errorf("listener %q once served", a)
	}
	info, _ := w.read()
	if info.GetTermServed() != 5 {
		t.Errorf("read term_served %d", info.GetTermServed())
	}
}

// The lease skip: a primary whose every leg the request confirms at the
// term, and whose every mirror starts clean (the previous term stopped it
// in order) and not forced, serves in the call that starts it; a leg not
// confirmed in the request, or a mirror created now (a first bring-up),
// waits the whole lease.
func TestTbLeaseSkipOnACleanStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		allLegs  bool
		skipWant bool
	}{
		{"every leg confirmed", true, true},
		{"a leg not confirmed in the request", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5, 7})
			// A first bring-up creates its mirrors: never a skip.
			r := w.sync(tbPrimary(2, 5))
			if r.GetCntlrInfo().GetTermServed() != 0 || w.served(5) {
				t.Fatal("a first bring-up skipped the lease wait")
			}
			w.clock.advance(tbLeaseWait())
			w.waitServed(5)
			w.waitNoWaiter()
			// A planned handover's HOLD stops the served stack in order.
			r = w.sync(tbStandby(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
			if r.GetCntlrInfo().GetReleased() != 6 {
				t.Fatalf("released %d", r.GetCntlrInfo().GetReleased())
			}
			w.fake.ResetCalls()
			req := tbPrimary(4, 7)
			if !tc.allLegs {
				// The data group's second leg confirmed in no request: its
				// mirror starts from the leg the request does confirm.
				req = fenceLegs(cntlrReq(4, 7, true), 0x21, 0x22, 0x23)
			}
			r = w.sync(req)
			skipped := r.GetCntlrInfo().GetTermServed() == 7
			if skipped != tc.skipWant {
				t.Fatalf("term_served %d (pool %q), want skip %t",
					r.GetCntlrInfo().GetTermServed(),
					tbPoolDetails(r.GetCntlrInfo()), tc.skipWant)
			}
			if !tc.skipWant {
				if !w.s.waiting(testKey, waitKeyLease(testKey)) &&
					!strings.Contains(tbPoolDetails(r.GetCntlrInfo()), "not served") {
					t.Errorf("no wait: %q", tbPoolDetails(r.GetCntlrInfo()))
				}
				return
			}
			if w.s.waiting(testKey, waitKeyLease(testKey)) {
				t.Error("a waiter runs after the skip")
			}
			for _, c := range w.calls(tgt.MethodDnvMirrorCreate) {
				t.Errorf("a clean start created a mirror: %s", c.Params)
			}
			if a := w.ana(testNqn, 1); a != anaOptimized {
				t.Errorf("listener %q after the skip", a)
			}
		})
	}
}

// A lease waiter commits only while the role, the term and the stack are
// those it began under: a request that moves the cntlr to a standby, or to
// a higher term, before the wait ends leaves the old term unserved; the
// higher term's own wait serves it.
func TestTbLeaseWaiterWritesOnlyWhenUnchanged(t *testing.T) {
	t.Run("demoted", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5})
		w.sync(tbPrimary(2, 5))
		if !w.s.waiting(testKey, waitKeyLease(testKey)) {
			t.Fatal("no waiter")
		}
		w.sync(cntlrReq(3, 6, false))
		w.clock.advance(tbLeaseWait())
		w.waitNoWaiter()
		if tf := w.s.termOf(testKey); tf.GetServed() {
			t.Errorf("term file %v served after a demotion", tf)
		}
		if a := w.ana(testNqn, 1); a == anaOptimized {
			t.Error("a standby's listener optimized by a stale waiter")
		}
	})
	t.Run("a higher term", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5, 6})
		w.sync(tbPrimary(2, 5))
		w.clock.advance(time.Second)
		r := w.sync(tbPrimary(3, 6))
		if d := tbPoolDetails(r.GetCntlrInfo()); !strings.Contains(d, "term 6") {
			t.Errorf("pool condition %q, want term 6's wait", d)
		}
		// Term 5's wait ends: nothing is written for it.
		w.clock.advance(tbLeaseWait() - time.Second)
		tbSettle()
		if tf := w.s.termOf(testKey); tf.GetTerm() != 6 || tf.GetServed() {
			t.Fatalf("term file %v when term 5's wait ended", tf)
		}
		// Term 6's wait, counted from its own receipt, serves term 6 with no
		// further call.
		w.clock.advance(time.Second)
		w.waitServed(6)
	})
}

// A data group the pool grows by while the lease wait runs moves the
// wait's anchor to the receipt of the request that confirmed its legs: the
// wait begun under the earlier anchor serves nothing, the later one serves
// the term with no further call.
func TestTbLeaseWaitFollowsAGrowth(t *testing.T) {
	w := newTbWorld(t, []uint64{5}, 0x29, 0x2a)
	w.sync(tbPrimary(2, 5))
	first := w.s.now()
	w.clock.advance(2 * time.Second)
	req := tbPrimary(3, 5)
	slice := sliceOf(req, testSlice)
	side := slice.GetMetaGrpList()[0].GetLegList()[0].GetSideList()[0]
	grp := &pb.Group{GrpId: 0x15, DataSize: 64 << 20}
	for _, id := range []uint64{0x29, 0x2a} {
		grp.LegList = append(grp.LegList, &pb.Leg{LegId: id,
			SideList: []*pb.Side{{SideId: id + 0x100, DnId: side.GetDnId(),
				Provisioned: true, NvmeTrConf: side.GetNvmeTrConf()}}})
	}
	slice.DataGrpList = append(slice.DataGrpList, grp)
	anchor := w.s.now()
	r := w.sync(tbFenceAll(req))
	if mi := r.GetCntlrInfo().GetGrpIdToMirrorInfo()[0x15]; mi.GetTerm() != 5 {
		t.Fatalf("the new group's mirror %v (rows %s)", mi, tbRows(r.GetCntlrInfo()))
	}
	// The first anchor's lease plus margin: not served.
	w.clock.advance(tbLeaseWait() - w.s.now().Sub(first))
	tbSettle()
	if w.served(5) {
		t.Fatal("served on the anchor before the growth")
	}
	w.clock.advance(tbLeaseWait() - w.s.now().Sub(anchor))
	w.waitServed(5)
}

// Waits inside a call: the lease wait never holds the call (it
// answers at once with the wait pending); a host removal whose controllers
// outlive 30 s in the call leaves its row pending and hands the rest to a
// waiter, so that no call nears the worker's 60 s deadline.
func TestTbWaitsInsideACall(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	t0 := w.s.now()
	r := w.sync(tbPrimary(2, 5))
	if took := w.s.now().Sub(t0); took > time.Second {
		t.Fatalf("the call took %v of the agent's clock", took)
	}
	if !strings.Contains(tbPoolDetails(r.GetCntlrInfo()), "waiting for the lease") {
		t.Fatalf("pool %q", tbPoolDetails(r.GetCntlrInfo()))
	}
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	w.waitNoWaiter()

	// A second host connects and hangs on an IO; the request drops it.
	const other = "nqn.2026-12.io.test:other"
	req := tbPrimary(3, 5)
	req.NqnToSubsystem[testNqn].AllowedHosts = append(
		req.NqnToSubsystem[testNqn].AllowedHosts, other)
	w.sync(req)
	if _, err := w.fake.ConnectHost(testNqn, tgtfake.HostConn{HostNQN: other,
		Traddr: "127.0.0.1", Trsvcid: "4420", Sticky: true}); err != nil {
		t.Fatal(err)
	}
	// dnv_tgt answers the removal's timeout once the poll in the call has
	// used its time.
	hold := tgtfake.NewHold()
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfSubsystemRemoveHost,
		Times: 1, Hold: hold, Code: tgt.CodeInternalError,
		Message: tgtfake.MsgRemoveHostTimeout})
	done := make(chan *pb.SyncupCntlrReply)
	t1 := w.s.now()
	go func() { done <- w.syncupCntlr(tbPrimary(4, 5)) }()
	<-hold.Reached()
	w.clock.advance(common.InCallPollBound)
	hold.Release()
	r = <-done
	if took := w.s.now().Sub(t1); took > common.InCallPollBound+time.Second {
		t.Errorf("the call took %v of the agent's clock", took)
	}
	row := r.GetCntlrInfo().GetSsIdToSubsystem()[testSs]
	if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
		!strings.Contains(row.GetDetails(), other) {
		t.Fatalf("subsystem row %v, want pending on %s", row, other)
	}
	key := waitKeyRemoveHost(testNqn, other)
	if !w.s.waiting(testKey, key) {
		t.Fatal("no waiter of the removal")
	}
	// The host is off the list and its controller drains: the waiter ends,
	// and the next converge reads the subsystem as it is.
	if err := w.client.NvmfSubsystemRemoveHost(w.ctx,
		tgt.NvmfSubsystemRemoveHostParams{NQN: testNqn, Host: other,
			TimeoutMs: 1}); !tgt.IsRemoveHostTimeout(err) {
		t.Fatalf("remove host: %v", err)
	}
	if err := w.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	lcEventually(t, "the removal's waiter ends", func() bool {
		return !w.s.waiting(testKey, key)
	})
	r = w.sync(tbPrimary(5, 5))
	if row := r.GetCntlrInfo().GetSsIdToSubsystem()[testSs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("subsystem row %v after the removal", row)
	}
}
