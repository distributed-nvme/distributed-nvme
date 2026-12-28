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

// lcServePass is a pass of the harness cntlr whose build stands: its slice
// up, as step 9 leaves it.
func lcServePass(h *harness, st lcStack) *pass {
	h.t.Helper()
	p := h.pass()
	p.slices[testSlice] = &sliceBuild{id: testSlice, store: st.store}
	return p
}

// lcEventually polls cond for a few seconds of real time.
func lcEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// The lease skip: every leg of the pool confirmed at the
// term in the request being converged, and every mirror running at the term
// after a clean start and not forced: the term is served at once, the
// listener optimized, and no waiter runs.
func TestLifecycleLeaseSkip(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	inst, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, lcPrimaryReq(2, 5), 5, false, inst); err != nil {
		t.Fatal(err)
	}
	st := lcBuild(h, 5, anaInaccessible, true)
	p := lcServePass(h, st)
	p.serve()
	if tf := h.s.termOf(testKey); !tf.GetServed() {
		t.Fatalf("the term is not served: %s", lcPoolConds(p))
	}
	if h.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Error("a waiter runs after a skip")
	}
	if a := lcAna(h); a != anaOptimized {
		t.Errorf("listener %q after the skip", a)
	}
	// Served: every pass after sets the listener again, with no wait.
	if err := h.client.NvmfSubsystemListenerSetAnaState(h.ctx,
		tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: testNqn,
			ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4",
				Traddr: "127.0.0.1", Trsvcid: "4420"},
			AnaState: anaInaccessible, Anagrpid: 1}); err != nil {
		t.Fatal(err)
	}
	lcServePass(h, st).serve()
	if a := lcAna(h); a != anaOptimized {
		t.Errorf("listener %q in the pass after", a)
	}
}

// What makes the skip's evidence fail (over the request's confirmations).
func TestLifecycleSkipEvidence(t *testing.T) {
	h := lcHarness(t)
	run := func(term uint64) *tgt.MirrorStatus {
		return &tgt.MirrorStatus{State: tgt.MirrorRunning, Term: term, CleanStart: true}
	}
	for _, tc := range []struct {
		name    string
		unfence uint64
		mirrors map[string]*tgt.MirrorStatus
		want    string
	}{
		{"clean", 0, map[string]*tgt.MirrorStatus{"a": run(5), "b": run(5)}, ""},
		{"a leg not confirmed", 0x24, map[string]*tgt.MirrorStatus{"a": run(5)},
			"not confirmed in this request"},
		{"no mirror", 0, map[string]*tgt.MirrorStatus{}, "no mirror"},
		{"a mirror missing", 0, map[string]*tgt.MirrorStatus{"a": nil}, "not running"},
		{"another term", 0, map[string]*tgt.MirrorStatus{"a": run(4)}, "at term 4"},
		{"forced", 0, map[string]*tgt.MirrorStatus{"a": {State: tgt.MirrorRunning,
			Term: 5, CleanStart: true, Forced: true}}, "forced"},
		{"created or unclean", 0, map[string]*tgt.MirrorStatus{"a": {
			State: tgt.MirrorRunning, Term: 5}}, "not a clean start"},
		{"frozen", 0, map[string]*tgt.MirrorStatus{"a": {State: tgt.MirrorFrozen,
			Term: 5, CleanStart: true}}, "frozen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := lcPrimaryReq(2, 5)
			if tc.unfence != 0 {
				delete(req.LegIdToFence, tc.unfence)
			}
			lcHold(h, req)
			why := strings.Join(h.pass().skipEvidence(tc.mirrors), "; ")
			if tc.want == "" && why != "" || !strings.Contains(why, tc.want) {
				t.Errorf("why %q, want %q", why, tc.want)
			}
		})
	}
}

// The lease wait is timed from this agent's own receipt of the request
// that completed the confirmations of the legs given to a start or create
// at the term: the latest of their first receipts, plus lease and margin;
// with no given legs known, the legs of the mirrors' healthy slots; a
// needed leg with no confirmation at the term waits with no deadline.
func TestLifecycleLeaseAnchor(t *testing.T) {
	h := lcHarness(t)
	req := lcPrimaryReq(2, 5)
	delete(req.LegIdToFence, 0x24)
	st0 := lcHold(h, req)
	first := st0.receipt
	st := lcBuild(h, 5, anaInaccessible, false)
	p := lcServePass(h, st)
	mirrorsNow := func(p *pass) map[string]*tgt.MirrorStatus {
		t.Helper()
		m, err := p.poolMirrorsNow()
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if _, why := p.leaseUntil(mirrorsNow(p)); !strings.Contains(why,
		"not confirmed") {
		t.Errorf("a healthy slot's leg with no confirmation: %q", why)
	}
	h.clock.advance(3 * time.Second)
	st1 := lcHold(h, lcPrimaryReq(3, 5))
	second := st1.receipt
	p = lcServePass(h, st)
	until, why := p.leaseUntil(mirrorsNow(p))
	if why != "" || !until.Equal(second.Add(7*time.Second)) {
		t.Errorf("until %v (%q), want the second receipt + 7 s", until, why)
	}
	// Only the legs given to a start count when the agent knows them.
	p.noteGiven(0x21, 0x23)
	until, why = p.leaseUntil(mirrorsNow(p))
	if why != "" || !until.Equal(first.Add(7*time.Second)) {
		t.Errorf("until %v (%q), want the first receipt + 7 s", until, why)
	}
}

// Without the evidence the call answers at once with the wait pending; the
// waiter writes served and sets the listener optimized once lease and
// margin have passed since the receipt, never before.
func TestLifecycleLeaseWaitIsAsynchronous(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	inst, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, lcPrimaryReq(2, 5), 5, false, inst); err != nil {
		t.Fatal(err)
	}
	st := lcBuild(h, 5, anaInaccessible, false)
	p := lcServePass(h, st)
	begin := time.Now()
	p.serve()
	if time.Since(begin) > time.Second {
		t.Error("the serve step waited in the call")
	}
	if !strings.Contains(lcPoolConds(p), "waiting for the lease until") {
		t.Errorf("conditions %q", lcPoolConds(p))
	}
	if !h.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Fatal("no lease waiter")
	}
	h.clock.advance(6 * time.Second)
	time.Sleep(20 * time.Millisecond)
	if h.s.termOf(testKey).GetServed() || lcAna(h) == anaOptimized {
		t.Fatal("served before lease and margin passed")
	}
	h.clock.advance(1500 * time.Millisecond)
	lcEventually(t, "the waiter serves the term", func() bool {
		return h.s.termOf(testKey).GetServed() && lcAna(h) == anaOptimized
	})
	lcEventually(t, "the waiter ends", func() bool {
		return !h.s.waiting(testKey, waitKeyLease(testKey))
	})
}

// A waiter whose cntlr changed under it ends without writing: the request
// moved to another term, or made the cntlr a standby.
func TestLifecycleLeaseWaiterDropsOnChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(h *harness, st lcStack)
	}{
		{"another term", func(h *harness, st lcStack) {
			lcHold(h, lcPrimaryReq(3, 6))
		}},
		{"a standby now", func(h *harness, st lcStack) {
			lcHold(h, lcStandbyReq(3, 5, pb.ReleaseMode_RELEASE_MODE_NONE))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			lcHold(h, lcPrimaryReq(2, 5))
			inst, _ := h.s.dp.current()
			if err := h.s.saveTerm(h.ctx, lcPrimaryReq(2, 5), 5, false,
				inst); err != nil {
				t.Fatal(err)
			}
			st := lcBuild(h, 5, anaInaccessible, false)
			lcServePass(h, st).serve()
			if !h.s.waiting(testKey, waitKeyLease(testKey)) {
				t.Fatal("no lease waiter")
			}
			tc.change(h, st)
			h.clock.advance(10 * time.Second)
			lcEventually(t, "the waiter ends", func() bool {
				return !h.s.waiting(testKey, waitKeyLease(testKey))
			})
			if h.s.termOf(testKey).GetServed() {
				t.Error("a changed cntlr's waiter wrote served")
			}
			if lcAna(h) == anaOptimized {
				t.Error("a changed cntlr's waiter optimized the listener")
			}
		})
	}
}

// lcWaiting is a harness whose primary at term 5 waits for its lease: its
// stack built (lcBuild, no clean start), the term file at 5 not served, and
// the serve step run, which started the lease waiter.
func lcWaiting(t *testing.T) (*harness, lcStack) {
	t.Helper()
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	inst, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, lcPrimaryReq(2, 5), 5, false, inst); err != nil {
		t.Fatal(err)
	}
	st := lcBuild(h, 5, anaInaccessible, false)
	lcServePass(h, st).serve()
	if !h.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Fatal("no lease waiter")
	}
	return h, st
}

// lcStartMirror starts the harness pool's mirror i (0 the metadata group's)
// again at term over its legs.
func lcStartMirror(h *harness, st lcStack, i int, term uint64) {
	h.t.Helper()
	g := []uint64{testMdGrp, testDataGrp}[i]
	var legs []string
	for _, l := range testLegs[g] {
		legs = append(legs, h.s.nf.LegBdevName(testCluster, testCn, testSp, l))
	}
	if _, err := h.client.DnvMirrorStart(h.ctx, tgt.DnvMirrorStartParams{
		Name: st.mirrors[i], Legs: legs, Term: term, LeaseGroup: st.group,
		LeaseMs: 4000, DeadlineMs: 2000}); err != nil {
		h.t.Fatal(err)
	}
}

// A lease waiter judges the stack as it stands when it settles, not as it
// stood when the wait began: a mirror that does not run at the term makes
// it try again, writing nothing; once the mirror runs at the term again
// (started anew, so the stack differs while the wait's end is the same,
// and a converge leaves the running waiter), the waiter serves the term.
func TestLifecycleLeaseWaiterServesTheStackAsItStands(t *testing.T) {
	h, st := lcWaiting(t)
	if err := h.client.DnvMirrorDelete(h.ctx, st.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	h.clock.advance(10 * time.Second)
	time.Sleep(30 * time.Millisecond)
	if h.s.termOf(testKey).GetServed() {
		t.Fatal("served with a mirror not running")
	}
	if !h.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Fatal("the waiter gave up at once")
	}
	lcStartMirror(h, st, 1, 5)
	lcServePass(h, st).serve()
	lcEventually(t, "the waiter serves the changed stack", func() bool {
		return h.s.termOf(testKey).GetServed() && lcAna(h) == anaOptimized
	})
}

// A lease waiter that cannot settle tries again: dnv_tgt or a mirror's read
// that did not answer when the wait ended delays the serving until they
// answer. One that still cannot settle at its retry bound gives up without
// writing; the read's verdict then names the term not served with no lease
// wait running, so that the worker sends the request again, and the
// converge of that request serves the term.
func TestLifecycleLeaseWaiterTriesAgain(t *testing.T) {
	for _, method := range []string{tgt.MethodDnvTgtGetInfo,
		tgt.MethodDnvMirrorGet} {
		t.Run(method, func(t *testing.T) {
			h, _ := lcWaiting(t)
			ref := h.fake.AddFault(tgtfake.Fault{Method: method, Code: -5})
			h.clock.advance(10 * time.Second)
			lcEventually(t, "the waiter tries again", func() bool {
				return ref.Hits() >= 3
			})
			if h.s.termOf(testKey).GetServed() {
				t.Fatal("served with no answer")
			}
			ref.Remove()
			lcEventually(t, "the waiter serves the term", func() bool {
				return h.s.termOf(testKey).GetServed() && lcAna(h) == anaOptimized
			})
		})
	}
	t.Run("past the retry bound", func(t *testing.T) {
		h, st := lcWaiting(t)
		ref := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorGet,
			Code: -5})
		h.clock.advance(10*time.Second + common.InCallPollBound)
		lcEventually(t, "the waiter gives up", func() bool {
			return !h.s.waiting(testKey, waitKeyLease(testKey))
		})
		ref.Remove()
		if h.s.termOf(testKey).GetServed() {
			t.Fatal("a waiter that gave up wrote served")
		}
		_, verdict := lcRead(h)
		reply := verdict.Reply()
		if reply.GetCode() == 0 || !strings.Contains(reply.GetDetails(),
			"not served and no lease wait runs") {
			t.Errorf("the read's verdict %v", reply)
		}
		lcServePass(h, st).serve()
		lcEventually(t, "the next converge serves the term", func() bool {
			return h.s.termOf(testKey).GetServed() && lcAna(h) == anaOptimized
		})
	})
}

// A slice that is not up, or a needed leg with no confirmation, leaves the
// term unserved with a pending condition and no waiter.
func TestLifecycleServeWaitsForTheBuild(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	st := lcBuild(h, 5, anaInaccessible, false)
	p := h.pass()
	p.slices[testSlice] = &sliceBuild{id: testSlice}
	p.serve()
	if !strings.Contains(lcPoolConds(p), "a slice is not up") ||
		h.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Errorf("conditions %q", lcPoolConds(p))
	}
	req := lcPrimaryReq(3, 5)
	req.LegIdToFence = nil
	h.held().confirmAt = map[uint64]time.Time{}
	lcHold(h, req)
	p = lcServePass(h, st)
	p.serve()
	if !strings.Contains(lcPoolConds(p), "not confirmed at the term") ||
		h.s.waiting(testKey, waitKeyLease(testKey)) {
		t.Errorf("conditions %q", lcPoolConds(p))
	}
	if h.s.termOf(testKey).GetServed() {
		t.Error("served with the build not standing")
	}
}
