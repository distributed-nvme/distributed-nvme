package cnagent

import (
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// A gate created for a primary holds IO on an error of its base up to the
// pool's hold (hold_on_error, hold_deadline_ms = hold_ms, sct 3 sc 2 at the
// deadline, the queue limit) and carries the pool's lease group at the
// term; a primary of a later term moves the gate's lease to that term, the
// gate kept, never made again.
func TestCtaGateFollowsTheTermsLease(t *testing.T) {
	n := ctaNamesOf()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	gc := ctaCalls(t, w.harness, tgt.MethodDnvGateCreate, nil)
	if len(gc) != 1 {
		t.Fatalf("%d gate creates", len(gc))
	}
	want := map[string]any{"hold_on_error": true, "hold_deadline_ms": 10000.0,
		"hold_sc": 2.0, "queue_limit": 1024.0, "block_size": 4096.0,
		"num_blocks": float64(64 << 20 / 4096), "lease_group": lg,
		"lease_term": 5.0, "uuid": "6b7e2c1a-3f4d-4e5a-8b9c-0d1e2f3a4b5c"}
	for k, v := range want {
		if gc[0][k] != v {
			t.Fatalf("gate create %s %v, want %v", k, gc[0][k], v)
		}
	}
	w.admit(6)
	w.fake.ResetCalls()
	ctaUp(t, w.harness, fenceAll(cntlrReq(3, 6, true)))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvGateCreate, nil); len(c) != 0 {
		t.Fatalf("the gate made again at a new term: %v", c)
	}
	if c := ctaCalls(t, w.harness, tgt.MethodDnvGateDelete, nil); len(c) != 0 {
		t.Fatalf("the gate deleted at a new term: %v", c)
	}
	g := ctaGate(t, w.harness, n.gate)
	if g.Lease == nil || g.Lease.Group != lg || g.Lease.Term != 6 || g.Lease.Lost {
		t.Fatalf("gate lease %+v", g.Lease)
	}
	if g.State != "active" || g.Mode.Mode != "pass" {
		t.Fatalf("gate %+v", g)
	}
}

// The converge resumes a gate that holds IO for no step of its own: a gate
// held on an error of its base (a leg cut the mirror rode out), and a gate
// left suspended with its queue open (a barrier or a re-stack of an agent
// that restarted since); the gate ends active on its base, passing IO.
func TestCtaConvergeResumesAHeldGate(t *testing.T) {
	n := ctaNamesOf()
	for _, c := range []struct {
		name string
		hold func(t *testing.T, w *legsWorld)
	}{
		{"held on an error", func(t *testing.T, w *legsWorld) {
			if err := w.fake.FailGateIO(n.gate, 3, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"suspended", func(t *testing.T, w *legsWorld) {
			ctaHoldIO(t, w.harness, n.gate)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
			c.hold(t, w)
			if g := ctaGate(t, w.harness, n.gate); g.State == "active" {
				t.Fatalf("gate %+v not holding", g)
			}
			w.fake.ResetCalls()
			r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, 5, true)))
			if len(ctaCalls(t, w.harness, tgt.MethodDnvGateResume,
				map[string]any{"name": n.gate})) != 1 {
				t.Fatalf("not resumed: %v", ctaMuts(w.harness))
			}
			g := ctaGate(t, w.harness, n.gate)
			if g.State != "active" || g.Mode.Mode != "pass" || g.Base == nil {
				t.Fatalf("gate %+v", g)
			}
			gi := r.GetCntlrInfo().GetNsIdToGateInfo()[testNs]
			if gi.GetState() != pb.GateState_GATE_STATE_ACTIVE {
				t.Fatalf("gate info %v", gi)
			}
			if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" {
				t.Fatalf("ana %v", a)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The gate watch (cnagent.md CN65)
// ---------------------------------------------------------------------------

// ctaFailGate makes the fake's gate name fail one IO of its base with sct,
// sc, and fails the test unless the gate is then held.
func ctaFailGate(t *testing.T, w *legsWorld, name string, sct, sc uint32) {
	t.Helper()
	if err := w.fake.FailGateIO(name, sct, sc); err != nil {
		t.Fatal(err)
	}
	if g := ctaGate(t, w.harness, name); g.State != tgt.GateHeld {
		t.Fatalf("gate %+v not held", g)
	}
}

// ctaRound runs one round of the fence watch with the fake's calls reset
// first and answers the round's mutating calls.
func ctaRound(t *testing.T, w *legsWorld) []string {
	t.Helper()
	w.fake.ResetCalls()
	w.runFenceRound()
	return ctaMuts(w.harness)
}

// ctaGateCalls are the fake's calls of method naming gate name.
func ctaGateCalls(t *testing.T, h *harness, method, name string) []map[string]any {
	t.Helper()
	return ctaCalls(t, h, method, map[string]any{"name": name})
}

// A round of the fence watch resumes a gate held on an error of its base,
// with the name alone and nothing else, with no syncup: once per hold. The
// replayed IO failing again within the pool's gate hold is left to the
// check read, which names the gate, and to the re-sent request's converge,
// which resumes it; a round that lists the gate healthy keeps the watch's
// memo while it is younger than the gate hold; once it is that old, the
// watch resumes the next hold again.
func TestCtaWatchResumesAHeldGateOnce(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	// A round with nothing due sends nothing.
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round with nothing due: %v", m)
	}
	ctaFailGate(t, w, n.gate, 3, 0)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round's mutating calls %v, want one resume", m)
	}
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateResume, n.gate); len(c) != 1 ||
		len(c[0]) != 1 {
		t.Fatalf("resumes %v, want one with the name alone", c)
	}
	if g := ctaGate(t, w.harness, n.gate); g.State != tgt.GateActive ||
		g.Mode.Mode != tgt.GateModePass || g.Hold != nil {
		t.Fatalf("gate %+v", g)
	}
	// The replayed IO fails again at once: the watch leaves the hold.
	ctaFailGate(t, w, n.gate, 3, 0)
	for i := 0; i < 3; i++ {
		if m := ctaRound(t, w); len(m) != 0 {
			t.Fatalf("round %d after the watch's resume: %v", i, m)
		}
	}
	info, v := ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+n.gate)
	if row := info.GetNsIdToGate()[testNs]; row.GetDetails() != "state held, hold error" {
		t.Fatalf("gate row %v", row)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req)
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateResume, n.gate); len(c) != 1 {
		t.Fatalf("the converge's resumes %v, want one", c)
	}
	// The gate healthy, the memo younger than the gate hold: the next hold
	// is left too, and the converge resumes it.
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round with the gate healthy: %v", m)
	}
	ctaFailGate(t, w, n.gate, 3, 0)
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round within the gate hold of the watch's resume: %v", m)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req)
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateResume, n.gate); len(c) != 1 {
		t.Fatalf("the converge's resumes %v, want one", c)
	}
	// The gate hold later, a round with the gate healthy drops the memo.
	w.clock.advance(10 * time.Second)
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round with the gate healthy: %v", m)
	}
	ctaFailGate(t, w, n.gate, 3, 0)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round after the memo's end: %v, want one resume", m)
	}
}

// A resume of the watch that dnv_tgt accepted is the watch's resume though
// the gate's listing after it failed: the replayed IO failing again within
// the gate hold is left alone, as after a resume that read back well.
func TestCtaWatchKeepsItsMemoWhenTheListingAfterItsResumeFails(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	ctaFailGate(t, w, n.gate, 3, 0)
	fault := w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet,
		Match: tgtfake.ParamIs("name", n.gate), Times: 1, Code: -5})
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round's mutating calls %v, want one resume", m)
	}
	if fault.Hits() != 1 {
		t.Fatalf("the listing after the resume failed %d times, want 1",
			fault.Hits())
	}
	if g := ctaGate(t, w.harness, n.gate); g.State != tgt.GateActive {
		t.Fatalf("gate %+v", g)
	}
	ctaFailGate(t, w, n.gate, 3, 0)
	for i := 0; i < 3; i++ {
		if m := ctaRound(t, w); len(m) != 0 {
			t.Fatalf("round %d after the watch's resume: %v", i, m)
		}
	}
}

// A hold's deadline leaves the gate failing every IO in fail_all by the
// deadline: a round sets the level's mode once (no resume), told apart by
// counters.holds from the hold the watch resumed; a memo entry of another
// dnv_tgt instance counts as none, whatever its count.
func TestCtaWatchEndsADeadlinesFailAll(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	// byDeadline fails one IO of the gate's base and waits out the hold's
	// deadline; the gate is in fail_all by the deadline, its counters.holds
	// at holds. No check needs the gate still held before its deadline, so
	// the time a call takes never decides what the test sees.
	byDeadline := func(holds uint64) *tgt.GateStatus {
		t.Helper()
		if err := w.fake.FailGateIO(n.gate, 3, 0); err != nil {
			t.Fatal(err)
		}
		lcEventually(t, "the hold's deadline", func() bool {
			g := ctaGate(t, w.harness, n.gate)
			return g.State == tgt.GateActive && g.Mode.By == tgt.GateModeByDeadline
		})
		g := ctaGate(t, w.harness, n.gate)
		if g.Mode.Mode != tgt.GateModeFailAll || g.Counters.Holds != holds {
			t.Fatalf("after the deadline %+v, holds %d, want %d", g.Mode,
				g.Counters.Holds, holds)
		}
		return g
	}
	// The first hold has the pool's hold, 10 s, as its deadline, far beyond
	// the round that resumes it.
	ctaFailGate(t, w, n.gate, 3, 0)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the first round %v", m)
	}
	// The holds that start from here end at a short deadline.
	if err := w.client.DnvGateSetOptions(w.ctx, tgt.DnvGateSetOptionsParams{
		Name: n.gate, HoldDeadlineMs: 40}); err != nil {
		t.Fatal(err)
	}
	byDeadline(2)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateSetMode}) {
		t.Fatalf("the round after the deadline %v, want one set_mode", m)
	}
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateSetMode, n.gate); len(c) != 1 ||
		c[0]["mode"] != tgt.GateModePass {
		t.Fatalf("set_mode %v", c)
	}
	if g := ctaGate(t, w.harness, n.gate); g.Mode.Mode != tgt.GateModePass ||
		g.Mode.By != "rpc" {
		t.Fatalf("mode %+v", g.Mode)
	}
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a second round %v", m)
	}
	// An entry of another instance with the gate's count: the mode is set
	// all the same.
	g := byDeadline(3)
	st := w.held()
	st.bgMu.Lock()
	st.gateWatch[n.gate] = gateWatched{instance: "another", holds: g.Counters.Holds,
		at: w.s.now()}
	st.bgMu.Unlock()
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateSetMode}) {
		t.Fatalf("the round with another instance's entry %v, want one set_mode", m)
	}
}

// ctaOtherGate is a shape of the harness primary at term ctaOtherTerm whose
// gate fails one test of the gate watch (cnagent.md CN65): the request (nil:
// the harness primary's), whether its term is served, and what makes the
// shape once the request converged.
type ctaOtherGate struct {
	name   string
	served bool
	req    func() *pb.SyncupCntlrRequest
	make   func(t *testing.T, w *legsWorld)
}

// ctaOtherTerm is the term of the shapes of ctaOtherGates.
const ctaOtherTerm = 5

// ctaOtherGates are the shapes in which neither the gate watch nor a check
// read ends the harness gate's hold, each failing one test of the watch; in
// every shape but the suspended one the gate is held on an error of its
// base.
func ctaOtherGates() []ctaOtherGate {
	const term = ctaOtherTerm
	n := ctaNamesOf()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	return []ctaOtherGate{
		{"a parked namespace's gate", true, func() *pb.SyncupCntlrRequest {
			req := fenceAll(cntlrReq(2, term, true))
			req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
			return req
		}, func(t *testing.T, w *legsWorld) {
			if err := w.client.DnvGateSetMode(w.ctx, tgt.DnvGateSetModeParams{
				Name: n.gate, Mode: tgt.GateModePass}); err != nil {
				t.Fatal(err)
			}
			ctaFailGate(t, w, n.gate, 3, 0)
		}},
		{"a gate in the snapshot barrier", true, nil, func(t *testing.T, w *legsWorld) {
			ctaFailGate(t, w, n.gate, 3, 0)
			w.held().barriers[n.gate] = true
		}},
		{"a suspended gate", true, nil, func(t *testing.T, w *legsWorld) {
			ctaHoldIO(t, w.harness, n.gate)
		}},
		{"a primary whose term is not served", false, nil,
			func(t *testing.T, w *legsWorld) {
				if g := ctaGate(t, w.harness, n.gate); g.State == tgt.GateActive {
					ctaFailGate(t, w, n.gate, 3, 0)
				}
			}},
		{"a gate on another base", true, nil, func(t *testing.T, w *legsWorld) {
			hostsideBase(t, w.harness, "ctaother", 64<<20)
			ctaHoldIO(t, w.harness, n.gate)
			if _, err := w.client.DnvGateResume(w.ctx, tgt.DnvGateResumeParams{
				Name: n.gate, Base: "ctaother"}); err != nil {
				t.Fatal(err)
			}
			ctaFailGate(t, w, n.gate, 3, 0)
		}},
		{"a frozen mirror of the pool", true, nil, func(t *testing.T, w *legsWorld) {
			ctaFailGate(t, w, n.gate, 3, 0)
			if err := w.client.DnvMirrorFreeze(w.ctx, tgt.DnvMirrorFreezeParams{
				LeaseGroup: lg, Term: tgt.Ptr(uint64(term))}); err != nil {
				t.Fatal(err)
			}
		}},
		{"a mirror of the pool frozen alone, the lease kept", true, nil,
			func(t *testing.T, w *legsWorld) {
				ctaFailGate(t, w, n.gate, 3, 0)
				if err := w.client.DnvMirrorFreeze(w.ctx, tgt.DnvMirrorFreezeParams{
					Name: n.data}); err != nil {
					t.Fatal(err)
				}
				if g := ctaGate(t, w.harness, n.gate); g.Lease == nil || g.Lease.Lost {
					t.Fatalf("gate lease %+v", g.Lease)
				}
			}},
		{"a concat with a member gone", true, nil, func(t *testing.T, w *legsWorld) {
			ctaFailGate(t, w, n.gate, 3, 0)
			w.deleteMirrors(n.data)
		}},
		{"a listing of the node that does not answer", true, nil,
			func(t *testing.T, w *legsWorld) {
				ctaFailGate(t, w, n.gate, 3, 0)
				w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvStripeViewGet,
					Times: 1, Code: -int(syscall.EIO)})
			}},
		{"a gate whose lease reads lost", true, nil, func(t *testing.T, w *legsWorld) {
			ctaFailGate(t, w, n.gate, 3, 0)
			if err := w.client.DnvMirrorFreeze(w.ctx, tgt.DnvMirrorFreezeParams{
				LeaseGroup: lg, Term: tgt.Ptr(uint64(term + 1))}); err != nil {
				t.Fatal(err)
			}
			if res, err := w.client.DnvGateSetLease(w.ctx, tgt.DnvGateSetLeaseParams{
				Name: n.gate, LeaseGroup: lg, LeaseTerm: tgt.Ptr(uint64(term + 1))}); err != nil ||
				!res.Lost {
				t.Fatalf("set_lease %+v %v", res, err)
			}
		}},
	}
}

// ctaOtherGateWorld is a world of the harness primary in shape c.
func ctaOtherGateWorld(t *testing.T, c ctaOtherGate) *legsWorld {
	t.Helper()
	w := ctaNew(t, ctaOtherTerm)
	req := fenceAll(cntlrReq(2, ctaOtherTerm, true))
	if c.req != nil {
		req = c.req()
	}
	if c.served {
		ctaUp(t, w.harness, req)
	} else {
		ctaSyncup(t, w.harness, req)
	}
	c.make(t, w)
	return w
}

// The gate watch touches no gate that fails one of its tests: in each case
// a round sends no resume and no set_mode to the level's mode.
func TestCtaWatchLeavesOtherGates(t *testing.T) {
	const term = ctaOtherTerm
	n := ctaNamesOf()
	for _, c := range ctaOtherGates() {
		t.Run(c.name, func(t *testing.T) {
			w := ctaOtherGateWorld(t, c)
			w.fake.ResetCalls()
			w.runFenceRound()
			if r := ctaGateCalls(t, w.harness, tgt.MethodDnvGateResume, n.gate); len(r) != 0 {
				t.Fatalf("resumed: %v", r)
			}
			for _, m := range ctaGateCalls(t, w.harness, tgt.MethodDnvGateSetMode, n.gate) {
				if m["mode"] != tgt.GateModeFailAll {
					t.Fatalf("set_mode %v", m)
				}
			}
		})
	}
	// A standby: no round acts on its gates.
	h := ctaHarness(t)
	ctaSyncup(t, h, cntlrReq(2, term, false))
	h.fake.ResetCalls()
	h.runFenceRound()
	if m := ctaMuts(h); len(m) != 0 {
		t.Fatalf("a standby's round: %v", m)
	}
}

// A check read names, under the re-drive rule, a gate held on an error of
// its base and one failing every IO since its hold's deadline; it names
// neither a parked nor a suspended gate, nor a standby's.
func TestCtaReadNamesAHeldGate(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	ctaFailGate(t, w, n.gate, 3, 0)
	info, v := ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+n.gate)
	if d := info.GetNsIdToGate()[testNs].GetDetails(); d != "state held, hold error" {
		t.Fatalf("gate row %q", d)
	}
	if err := w.client.DnvGateSetOptions(w.ctx, tgt.DnvGateSetOptionsParams{
		Name: n.gate, HoldDeadlineMs: 40}); err != nil {
		t.Fatal(err)
	}
	ctaSyncup(t, w.harness, req)
	ctaFailGate(t, w, n.gate, 3, 0)
	lcEventually(t, "the hold's deadline", func() bool {
		return ctaGate(t, w.harness, n.gate).Mode.By == tgt.GateModeByDeadline
	})
	info, v = ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+n.gate)
	if d := info.GetNsIdToGate()[testNs].GetDetails(); d !=
		"state active, mode fail_all by hold_deadline" {
		t.Fatalf("gate row %q", d)
	}
	ctaSyncup(t, w.harness, req)
	_, v = ctaRead(t, w.harness)
	rdClean(t, v, "of a healthy gate")
	// Suspended: not named.
	ctaHoldIO(t, w.harness, n.gate)
	_, v = ctaRead(t, w.harness)
	if strings.Contains(v.GetDetails(), "gate "+n.gate) {
		t.Fatalf("a suspended gate named: %v", v)
	}
	ctaSyncup(t, w.harness, req)
	// Parked and held: not named.
	parked := fenceAll(cntlrReq(3, term, true))
	parked.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	ctaSyncup(t, w.harness, parked)
	if err := w.client.DnvGateSetMode(w.ctx, tgt.DnvGateSetModeParams{
		Name: n.gate, Mode: tgt.GateModePass}); err != nil {
		t.Fatal(err)
	}
	ctaFailGate(t, w, n.gate, 3, 0)
	_, v = ctaRead(t, w.harness)
	if strings.Contains(v.GetDetails(), "gate "+n.gate) {
		t.Fatalf("a parked gate named: %v", v)
	}
	// A standby's gate: not named.
	h := ctaHarness(t)
	ctaSyncup(t, h, cntlrReq(2, term, false))
	_, v = ctaRead(t, h)
	if strings.Contains(v.GetDetails(), "gate ") {
		t.Fatalf("a standby's gate named: %v", v)
	}
}

// A check read names no gate that fails one of the gate watch's tests a to
// j (ctaOtherGates): a probe with a listing that did not answer, a primary
// that does not serve its term, a pool with a frozen mirror or a concat that
// lost a member, a gate in the snapshot barrier, following a lost lease or
// on another base, a parked or a suspended gate; in each shape but the
// suspended one the gate is held on an error of its base.
func TestCtaReadLeavesOtherGates(t *testing.T) {
	n := ctaNamesOf()
	for _, c := range ctaOtherGates() {
		t.Run(c.name, func(t *testing.T) {
			w := ctaOtherGateWorld(t, c)
			if g := ctaGate(t, w.harness, n.gate); c.name != "a suspended gate" &&
				(g.State != tgt.GateHeld || g.Hold == nil ||
					g.Hold.Reason != tgt.GateHoldError) {
				t.Fatalf("gate %+v, want it held on an error", g)
			}
			_, v := ctaRead(t, w.harness)
			if strings.Contains(v.GetDetails(), "gate "+n.gate+": ") {
				t.Fatalf("the read names the gate: %v", v)
			}
		})
	}
}

// A transfer's gate held on an error of its base is resumed by the watch as
// a namespace's is (TestCtaWatchResumesAHeldGateOnce), once per hold: the
// replayed IO failing again within the gate hold is left to the check read
// and to the converge, and the memo ends once it is the gate hold old; the
// gate stays in fail_writes.
func TestCtaWatchResumesATransferGate(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	req.XferList = []*pb.Transfer{{XferId: clonesXfer, OriNqn: testNqn,
		OriNsIdx: 1, AllowedHosts: []string{clonesHost}}}
	ctaUp(t, w.harness, req)
	_, gate := clonesXferNames(w.harness)
	if g := ctaGate(t, w.harness, gate); g.State != tgt.GateActive ||
		g.Mode.Mode != tgt.GateModeFailWrites {
		t.Fatalf("transfer gate %+v", g)
	}
	ctaFailGate(t, w, gate, 3, 0)
	_, v := ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+gate)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round's mutating calls %v, want one resume", m)
	}
	if g := ctaGate(t, w.harness, gate); g.State != tgt.GateActive ||
		g.Mode.Mode != tgt.GateModeFailWrites || g.Mode.By != "rpc" {
		t.Fatalf("transfer gate %+v", g)
	}
	failWrites := func(what string) {
		t.Helper()
		if g := ctaGate(t, w.harness, gate); g.State != tgt.GateActive ||
			g.Mode.Mode != tgt.GateModeFailWrites || g.Hold != nil {
			t.Fatalf("transfer gate %s: %+v", what, g)
		}
	}
	converge := func() {
		t.Helper()
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req)
		if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateResume, gate); len(c) != 1 {
			t.Fatalf("the converge's resumes %v, want one", c)
		}
		failWrites("after the converge")
	}
	// The replayed IO fails again at once: the watch leaves the hold, the
	// read names it and the converge resumes it.
	ctaFailGate(t, w, gate, 3, 0)
	for i := 0; i < 3; i++ {
		if m := ctaRound(t, w); len(m) != 0 {
			t.Fatalf("round %d after the watch's resume: %v", i, m)
		}
	}
	info, v := ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+gate)
	if d := info.GetXferIdToGate()[clonesXfer].GetDetails(); d !=
		"state held, hold error" {
		t.Fatalf("transfer gate row %q", d)
	}
	converge()
	// The gate healthy, the memo younger than the gate hold: the next hold
	// is left too, and the converge resumes it.
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round with the gate healthy: %v", m)
	}
	ctaFailGate(t, w, gate, 3, 0)
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round within the gate hold of the watch's resume: %v", m)
	}
	converge()
	// The gate hold later, a round with the gate healthy drops the memo and
	// the watch resumes the next hold, the gate kept in fail_writes.
	w.clock.advance(10 * time.Second)
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round with the gate healthy: %v", m)
	}
	ctaFailGate(t, w, gate, 3, 0)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round after the memo's end: %v, want one resume", m)
	}
	failWrites("after the watch's second resume")
}

// The memo entry of a gate that left the node goes at the next round, though
// the request names the gate no more: a transfer's gate the watch resumed,
// the transfer dropped and its gate swept. An entry stays while its gate is
// listed: the sweep's first delete refused.
func TestCtaWatchForgetsAGateThatLeft(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	req.XferList = []*pb.Transfer{{XferId: clonesXfer, OriNqn: testNqn,
		OriNsIdx: 1, AllowedHosts: []string{clonesHost}}}
	ctaUp(t, w.harness, req)
	_, gate := clonesXferNames(w.harness)
	ctaFailGate(t, w, gate, 3, 0)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round's mutating calls %v, want one resume", m)
	}
	memo := func() bool {
		st := w.held()
		st.bgMu.Lock()
		defer st.bgMu.Unlock()
		_, ok := st.gateWatch[gate]
		return ok
	}
	if !memo() {
		t.Fatal("no memo entry after the watch's resume")
	}
	dropped := fenceAll(cntlrReq(3, term, true))
	fault := w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateDelete,
		Match: tgtfake.ParamIs("name", gate), Times: 1, Code: -int(syscall.EBUSY)})
	ctaSyncup(t, w.harness, dropped)
	if fault.Hits() != 1 || ctaGate(t, w.harness, gate) == nil {
		t.Fatalf("the sweep's delete refused %d times, the gate %+v", fault.Hits(),
			ctaGate(t, w.harness, gate))
	}
	ctaRound(t, w)
	if !memo() {
		t.Fatal("the memo entry of a gate still listed dropped")
	}
	ctaSyncup(t, w.harness, dropped)
	if g := ctaGate(t, w.harness, gate); g != nil {
		t.Fatalf("the dropped transfer's gate kept: %+v", g)
	}
	ctaRound(t, w)
	if memo() {
		t.Fatal("the memo entry of a gate that left the node kept")
	}
}

// ---------------------------------------------------------------------------
// The hold on no-space (cnagent.md CN66)
// ---------------------------------------------------------------------------

// ctaBigReq is the harness request of a primary at term with its volume of
// mib MiB over the one 64 MiB data group: not covered, so its slice can
// grow.
func ctaBigReq(rev, term, mib uint64) *pb.SyncupCntlrRequest {
	req := fenceAll(cntlrReq(rev, term, true))
	req.TdList[0].Size = mib << 20
	return req
}

// ctaGrownReq is ctaBigReq with a second data group of 64 MiB on legs 0x25
// and 0x26, confirmed.
func ctaGrownReq(rev, term, mib uint64) *pb.SyncupCntlrRequest {
	req := ctaBigReq(rev, term, mib)
	s := req.IdToSlice[idKey(testSlice)]
	s.DataGrpList = append(s.DataGrpList, &pb.Group{GrpId: 0x17, DataSize: 64 << 20,
		LegList: []*pb.Leg{mirrorsLeg(0x25), mirrorsLeg(0x26)}})
	return tbFenceAll(req)
}

// ctaFillStore writes every cluster of the harness volume's lvol in slice
// testSlice until its store has no free cluster.
func ctaFillStore(t *testing.T, w *legsWorld) {
	t.Helper()
	n := ctaNamesOf()
	clusters := make([]uint64, 512)
	for i := range clusters {
		clusters[i] = uint64(i)
	}
	// The store answers ENOSPC once full, or EINVAL past the lvol's end.
	_ = w.fake.WriteClusters(n.lvol, clusters...)
	if st, err := w.client.GetLvstore(w.ctx, n.store); err != nil || st == nil ||
		st.FreeClusters != 0 {
		t.Fatalf("store %+v %v, want it full", st, err)
	}
}

// The gate step sets the hold on no-space as the pool's rule wants it: on
// at the first converge of a pool whose slice can grow, left alone at the
// next, off once auto-grow is off; a parked namespace's gate never gets it.
func TestCtaGateStepSetsTheNoSpaceHold(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	sets := func(on bool) int {
		return len(ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions,
			map[string]any{"name": n.gate, "hold_on_no_space": on}))
	}
	ctaUp(t, w.harness, ctaBigReq(2, term, 128))
	if sets(true) != 1 || !ctaGate(t, w.harness, n.gate).HoldOnNoSpace {
		t.Fatalf("set_options %v", ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions, nil))
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaBigReq(3, term, 128))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions, nil); len(c) != 0 {
		t.Fatalf("set_options at the second converge: %v", c)
	}
	off := ctaBigReq(4, term, 128)
	off.BdevConf.StoreConf.LowWaterMarkPct = 101
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, off)
	if sets(false) != 1 || ctaGate(t, w.harness, n.gate).HoldOnNoSpace {
		t.Fatalf("auto-grow off: set_options %v",
			ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions, nil))
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaBigReq(5, term, 128))
	if sets(true) != 1 {
		t.Fatalf("auto-grow on again: set_options %v",
			ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions, nil))
	}
	parked := ctaBigReq(6, term, 128)
	parked.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, parked)
	ctaSyncup(t, w.harness, parked)
	if sets(true) != 0 || sets(false) != 1 || ctaGate(t, w.harness, n.gate).HoldOnNoSpace {
		t.Fatalf("parked: set_options %v",
			ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions, nil))
	}
}

// A gate held on no-space while its pool's store is full and can still
// grow waits: a converge of the same request leaves it held, its row OK,
// the reply clean; a round of the watch sends nothing; a read names
// nothing. The request that grows the slice, which can still grow after it,
// appends the group, grows the store, and resumes the gate, in that order,
// in one converge, for the room alone: the hold on no-space stays on.
func TestCtaNoSpaceHoldWaitsForRoom(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term, 0x25, 0x26)
	ctaUp(t, w.harness, ctaBigReq(2, term, 256))
	ctaFillStore(t, w)
	ctaFailGate(t, w, n.gate, 0, 0x81)
	if g := ctaGate(t, w.harness, n.gate); g.Hold.Reason != tgt.GateHoldNoSpace {
		t.Fatalf("hold %+v", g.Hold)
	}
	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, ctaBigReq(3, term, 256))
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateResume, n.gate); len(c) != 0 {
		t.Fatalf("resumed while the store is full: %v", c)
	}
	ctaStatus(t, "gate", r.GetCntlrInfo().GetNsIdToGate()[testNs],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
	if m := ctaRound(t, w); len(m) != 0 {
		t.Fatalf("a round while the store is full: %v", m)
	}
	_, v := ctaRead(t, w.harness)
	if strings.Contains(v.GetDetails(), "gate "+n.gate) {
		t.Fatalf("the read names the waiting gate: %v", v)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaGrownReq(4, term, 256))
	app := ctaSeq(t, w.harness, tgt.MethodDnvConcatAppend, nil)
	grow := ctaSeq(t, w.harness, tgt.MethodBdevLvolGrowLvstore, nil)
	res := ctaSeq(t, w.harness, tgt.MethodDnvGateResume, map[string]any{"name": n.gate})
	if app == 0 || grow < app || res < grow {
		t.Fatalf("append %d, grow %d, resume %d: %v", app, grow, res, ctaMuts(w.harness))
	}
	if c := ctaCalls(t, w.harness, tgt.MethodDnvGateSetOptions, nil); len(c) != 0 {
		t.Fatalf("set_options in the grown converge: %v", c)
	}
	if g := ctaGate(t, w.harness, n.gate); g.State != tgt.GateActive || g.Hold != nil ||
		!g.HoldOnNoSpace {
		t.Fatalf("gate %+v", g)
	}
}

// After the grow, with the converge's resume failing, the read names the
// gate held on no-space while every store has room, and a round of the
// watch resumes it; a second hold on no-space with room is resumed again,
// no memo in the way.
func TestCtaWatchResumesANoSpaceHoldWithRoom(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term, 0x25, 0x26)
	ctaUp(t, w.harness, ctaBigReq(2, term, 256))
	ctaFillStore(t, w)
	ctaFailGate(t, w, n.gate, 0, 0x81)
	fault := w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateResume, Times: 1,
		Code: -int(syscall.EIO)})
	ctaSyncup(t, w.harness, ctaGrownReq(3, term, 256))
	if fault.Hits() != 1 {
		t.Fatalf("the grown converge's resume failed %d times, want 1", fault.Hits())
	}
	g := ctaGate(t, w.harness, n.gate)
	if g.State != tgt.GateHeld || !g.HoldOnNoSpace {
		t.Fatalf("gate %+v after the failed resume", g)
	}
	_, v := ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+n.gate)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the round's mutating calls %v, want one resume", m)
	}
	if g := ctaGate(t, w.harness, n.gate); g.State != tgt.GateActive || g.Hold != nil ||
		!g.HoldOnNoSpace {
		t.Fatalf("gate %+v after the watch's resume", g)
	}
	ctaFailGate(t, w, n.gate, 0, 0x81)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateResume}) {
		t.Fatalf("the second round's mutating calls %v, want one resume", m)
	}
}

// Two slices, one at its ceiling and full, the other able to grow: a gate
// held on no-space waits for nothing. The read names it; a round of the
// watch switches its hold on no-space off and resumes it; so does a
// converge's gate step; with the full store's clusters freed, the next
// converge switches the hold on again.
func TestCtaNoSpaceHoldEndsAtAStuckStore(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term, append(slices.Clone(tbLegs2), 0x29, 0x2a)...)
	req := func(rev uint64, grown bool) *pb.SyncupCntlrRequest {
		r := tbTwoSlices(rev, term)
		r.TdList[0].Size = 256 << 20
		r.BdevConf.StoreConf.MaxDataGroups = 2
		if grown {
			s := r.IdToSlice[idKey(testSlice)]
			s.DataGrpList = append(s.DataGrpList, &pb.Group{GrpId: 0x17,
				DataSize: 64 << 20, LegList: []*pb.Leg{mirrorsLeg(0x29), mirrorsLeg(0x2a)}})
			tbFenceAll(r)
		}
		return r
	}
	ctaUp(t, w.harness, req(2, false))
	if !ctaGate(t, w.harness, n.gate).HoldOnNoSpace {
		t.Fatal("the hold on no-space off with both slices able to grow")
	}
	ctaSyncup(t, w.harness, req(3, true))
	st, err := w.client.GetLvstore(w.ctx, n.store)
	if err != nil || st == nil || st.TotalDataClusters*st.ClusterSize <= 64<<20 {
		t.Fatalf("store %+v %v, want it over both data groups", st, err)
	}
	if !ctaGate(t, w.harness, n.gate).HoldOnNoSpace {
		t.Fatal("the hold on no-space off while slice 1 can grow")
	}
	if _, err := w.client.BdevLvolCreate(w.ctx, tgt.BdevLvolCreateParams{
		LvolName: "filler", SizeInMib: st.FreeClusters, LvsName: n.store}); err != nil {
		t.Fatal(err)
	}
	ctaFailGate(t, w, n.gate, 0, 0x81)
	_, v := ctaRead(t, w.harness)
	rdNamed(t, v, "gate "+n.gate)
	if m := ctaRound(t, w); !slices.Equal(m, []string{tgt.MethodDnvGateSetOptions,
		tgt.MethodDnvGateResume}) {
		t.Fatalf("the round's mutating calls %v, want set_options then resume", m)
	}
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateSetOptions, n.gate); len(c) != 1 ||
		c[0]["hold_on_no_space"] != false {
		t.Fatalf("set_options %v", c)
	}
	if g := ctaGate(t, w.harness, n.gate); g.State != tgt.GateActive || g.HoldOnNoSpace {
		t.Fatalf("gate %+v", g)
	}
	// The same from a converge's gate step.
	if err := w.client.DnvGateSetOptions(w.ctx, tgt.DnvGateSetOptionsParams{
		Name: n.gate, HoldOnNoSpace: tgt.Ptr(true)}); err != nil {
		t.Fatal(err)
	}
	ctaFailGate(t, w, n.gate, 0, 0x81)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req(4, true))
	set := ctaSeq(t, w.harness, tgt.MethodDnvGateSetOptions,
		map[string]any{"name": n.gate, "hold_on_no_space": false})
	res := ctaSeq(t, w.harness, tgt.MethodDnvGateResume, map[string]any{"name": n.gate})
	if set == 0 || res < set {
		t.Fatalf("set_options %d, resume %d: %v", set, res, ctaMuts(w.harness))
	}
	// Room again: the next converge switches the hold on.
	if err := w.client.BdevLvolDelete(w.ctx, n.store+"/filler"); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req(5, true))
	if c := ctaGateCalls(t, w.harness, tgt.MethodDnvGateSetOptions, n.gate); len(c) != 1 ||
		c[0]["hold_on_no_space"] != true {
		t.Fatalf("set_options with room again %v", c)
	}
}

// ---------------------------------------------------------------------------
// Two namespaces on one volume (cnagent.md CN49)
// ---------------------------------------------------------------------------

// The second namespace of the harness volume, and a snapshot volume of it.
const (
	ctaSharedNs   = 0x57
	ctaSharedSnap = 0x48
)

// ctaSharedReq is the harness primary's request at rev and term whose
// subsystem carries a second namespace (index 2, an identity of its own) on
// the harness volume, created as said; snap adds a snapshot volume of it;
// parked parks namespace 1; drop1 drops namespace 1.
func ctaSharedReq(rev, term uint64, created, snap, parked, drop1 bool) *pb.SyncupCntlrRequest {
	req := fenceAll(cntlrReq(rev, term, true))
	req.TdList[0].Created = created
	ss := req.NqnToSubsystem[testNqn]
	ss.NsList[0].Suspended = parked
	ss.NsList = append(ss.NsList, &pb.Namespace{NsId: ctaSharedNs, NsIdx: 2, TdId: testTd,
		DevUuid:  "3e9a1f5c-2b7d-4c8e-9f0a-6d5c4b3a2918",
		DevNguid: "3e9a1f5c2b7d4c8e9f0a6d5c4b3a2918"})
	if drop1 {
		ss.NsList = ss.NsList[1:]
	}
	if snap {
		req.TdList = append(req.TdList, &pb.ThinDevice{TdId: ctaSharedSnap,
			Size: 64 << 20, OriginTdId: testTd})
	}
	return req
}

// ctaErrorRows are the reply's rows whose status is an error, as text.
func ctaErrorRows(t *testing.T, info *pb.CntlrInfo) []string {
	t.Helper()
	var out []string
	var walk func(m protoreflect.Message, path string)
	walk = func(m protoreflect.Message, path string) {
		if r, ok := m.Interface().(*pb.ResInfo); ok {
			if r.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
				out = append(out, path+": "+r.GetDetails())
			}
			return
		}
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			p := path + "/" + string(fd.Name())
			switch {
			case fd.IsMap() && fd.MapValue().Kind() == protoreflect.MessageKind:
				v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
					walk(mv.Message(), p+"["+k.String()+"]")
					return true
				})
			case fd.IsList() && fd.Kind() == protoreflect.MessageKind:
				for i := 0; i < v.List().Len(); i++ {
					walk(v.List().Get(i).Message(), p)
				}
			case fd.Kind() == protoreflect.MessageKind && !fd.IsList() && !fd.IsMap():
				walk(v.Message(), p)
			}
			return true
		})
	}
	walk(info.ProtoReflect(), "")
	return out
}

// Two namespaces of one volume serve at once: both gates attach read-write
// to the volume's one base and pass IO, both ANA groups optimized, no error
// row; a snapshot of the volume suspends both gates for its barrier and is
// noted; a park of namespace 1 fails its gate's IO and reports its drain
// while namespace 2's gate passes IO in an optimized group; namespace 1
// dropped from the request goes with its gate, and namespace 2 serves on.
func TestCtaTwoNamespacesOnOneVolume(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	g1 := n.gate
	g2 := common.NewNameFmt("").GateName(testCluster, testCn, testSp, ctaSharedNs)
	w := ctaNew(t, term)
	r := ctaUp(t, w.harness, ctaSharedReq(2, term, false, false, false, false))
	if bad := ctaErrorRows(t, r.GetCntlrInfo()); len(bad) != 0 {
		t.Fatalf("error rows: %v", bad)
	}
	base := ""
	for _, g := range []string{g1, g2} {
		st := ctaGate(t, w.harness, g)
		if st == nil || st.State != tgt.GateActive || st.Base == nil || st.Base.ReadOnly {
			t.Fatalf("gate %s %+v", g, st)
		}
		if base == "" {
			base = st.Base.Name
		} else if st.Base.Name != base {
			t.Fatalf("gate %s on %s, gate %s on %s", g1, base, g, st.Base.Name)
		}
		if err := w.fake.BdevPasses(g, true); err != nil {
			t.Fatalf("a write through %s: %v", g, err)
		}
	}
	if b, err := w.client.GetBdev(w.ctx, base); err != nil || b == nil || !b.Claimed ||
		b.ClaimType != "read_many_write_shared" {
		t.Fatalf("base %s: %+v %v", base, b, err)
	}
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" || a[2] != "optimized" {
		t.Fatalf("ana %v", a)
	}

	// A snapshot of the volume: the barrier suspends both gates.
	before := map[string]uint64{}
	for _, g := range []string{g1, g2} {
		before[g] = ctaGate(t, w.harness, g).Counters.Suspends
	}
	w.fake.ResetCalls()
	snapReq := ctaSharedReq(3, term, true, true, false, false)
	r = ctaSyncup(t, w.harness, snapReq)
	if bad := ctaErrorRows(t, r.GetCntlrInfo()); len(bad) != 0 {
		t.Fatalf("error rows after the take: %v", bad)
	}
	for _, g := range []string{g1, g2} {
		st := ctaGate(t, w.harness, g)
		if st.Counters.Suspends != before[g]+1 || st.State != tgt.GateActive {
			t.Fatalf("gate %s after the take: suspends %d (was %d), %s", g,
				st.Counters.Suspends, before[g], st.State)
		}
		if len(ctaCalls(t, w.harness, tgt.MethodDnvGateSuspend,
			map[string]any{"name": g, "action": "resume"})) != 1 {
			t.Fatalf("no barrier on %s: %v", g, ctaMuts(w.harness))
		}
	}
	if len(ctaCalls(t, w.harness, tgt.MethodBdevLvolSnapshot, nil)) != 1 {
		t.Fatalf("the take's calls %v", ctaMuts(w.harness))
	}
	if tm, ok := w.harness.s.madeOf(snapReq).SnapshotTerm(ctaSharedSnap); !ok || tm != term {
		t.Fatalf("the take noted %v under term %d", ok, tm)
	}

	// Namespace 1 parked: its gate fails IO and reports its drain;
	// namespace 2 serves in an optimized group.
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, ctaSharedReq(4, term, true, true, true, false))
	gi := r.GetCntlrInfo().GetNsIdToGateInfo()
	if !gi[testNs].GetParkedDrained() || gi[testNs].GetMode() != pb.GateMode_GATE_MODE_FAIL_ALL {
		t.Fatalf("parked namespace's gate info %v", gi[testNs])
	}
	if gi[ctaSharedNs].GetParkedDrained() || gi[ctaSharedNs].GetMode() != pb.GateMode_GATE_MODE_PASS {
		t.Fatalf("namespace 2's gate info %v", gi[ctaSharedNs])
	}
	if err := w.fake.BdevPasses(g1, true); err == nil {
		t.Fatal("a write passes the parked namespace's gate")
	}
	if err := w.fake.BdevPasses(g2, true); err != nil {
		t.Fatalf("a write through namespace 2's gate with namespace 1 parked: %v", err)
	}
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "inaccessible" || a[2] != "optimized" {
		t.Fatalf("ana %v with namespace 1 parked", a)
	}
	if c := ctaCalls(t, w.harness, tgt.MethodDnvGateSuspend, map[string]any{"name": g2}); len(c) != 0 {
		t.Fatalf("the park suspended namespace 2's gate: %v", c)
	}

	// Namespace 1 dropped: its gate goes, namespace 2 serves on the base.
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, ctaSharedReq(5, term, true, true, false, true))
	if bad := ctaErrorRows(t, r.GetCntlrInfo()); len(bad) != 0 {
		t.Fatalf("error rows after the drop: %v", bad)
	}
	if len(ctaCalls(t, w.harness, tgt.MethodDnvGateDelete, map[string]any{"name": g1})) != 1 ||
		ctaGate(t, w.harness, g1) != nil {
		t.Fatalf("namespace 1's gate not deleted: %v", ctaMuts(w.harness))
	}
	if c := ctaCalls(t, w.harness, tgt.MethodDnvGateDelete, map[string]any{"name": g2}); len(c) != 0 {
		t.Fatalf("namespace 2's gate deleted: %v", c)
	}
	st := ctaGate(t, w.harness, g2)
	if st == nil || st.State != tgt.GateActive || st.Base == nil || st.Base.Name != base {
		t.Fatalf("namespace 2's gate %+v", st)
	}
	if err := w.fake.BdevPasses(g2, true); err != nil {
		t.Fatalf("a write through namespace 2's gate: %v", err)
	}
	if b, err := w.client.GetBdev(w.ctx, base); err != nil || b == nil || !b.Claimed {
		t.Fatalf("base %s after the drop: %+v %v", base, b, err)
	}
	if a := ctaAnaGroups(t, w.harness, testNqn); a[2] != "optimized" {
		t.Fatalf("ana %v after the drop", a)
	}
}
