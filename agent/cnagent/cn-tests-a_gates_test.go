package cnagent

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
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
