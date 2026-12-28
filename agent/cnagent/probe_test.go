package cnagent

import (
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// makeHostSide makes the harness cntlr's subsystem and its namespace's
// gate on the fake, as a standby's step 4 leaves them, with the listener's
// ANA group of the namespace in state.
func (h *harness) makeHostSide(state string) {
	h.t.Helper()
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
		Name: gate, NumBlocks: (64 << 20) / 4096, BlockSize: 4096,
		UUID: "6b7e2c1a-3f4d-4e5a-8b9c-0d1e2f3a4b5c",
	}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.client.NvmfCreateSubsystem(h.ctx, tgt.NvmfCreateSubsystemParams{
		NQN: testNqn, SerialNumber: common.NvmeSerial(testSs),
		ModelNumber: common.NvmeModel, MaxNamespaces: 4, AnaReporting: true,
		MinCntlid: 10000, MaxCntlid: 14999,
	}); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.client.NvmfSubsystemAddNs(h.ctx, tgt.NvmfSubsystemAddNsParams{
		NQN: testNqn, Namespace: tgt.NvmfNamespaceParams{BdevName: gate,
			Nsid: 1, Anagrpid: 1},
	}); err != nil {
		h.t.Fatal(err)
	}
	addr := tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4",
		Traddr: "127.0.0.1", Trsvcid: "4420"}
	if err := h.client.NvmfSubsystemAddListener(h.ctx,
		tgt.NvmfSubsystemAddListenerParams{NQN: testNqn,
			ListenAddress: addr, AnaState: state}); err != nil {
		h.t.Fatal(err)
	}
}

// A probe lists what the node holds, finds a bdev by its alias too, and
// reads the listeners of a subsystem as a step asks.
func TestProbeListsTheNode(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.makeHostSide(anaInaccessible)
	p := NewProbe(h.ctx, h.client)
	if !p.ok() || p.Info.Instance != h.fake.Instance() {
		t.Fatalf("info %v %v", p.Info, p.InfoErr)
	}
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if g, known := p.Gate(gate); !known || g == nil || g.State != tgt.GateNoBase {
		t.Errorf("gate %v %t", g, known)
	}
	if b, known := p.Bdev(gate); !known || b == nil {
		t.Errorf("bdev %v %t", b, known)
	}
	if sub, known := p.Subsystem(testNqn); !known || sub == nil ||
		len(sub.Namespaces) != 1 {
		t.Errorf("subsystem %v %t", sub, known)
	}
	if m, known := p.Mirror("dnv-none"); !known || m != nil {
		t.Errorf("an absent mirror: %v %t", m, known)
	}
	ls, err := p.Listeners(testNqn)
	if err != nil || len(ls) != 1 || len(ls[0].AnaStates) == 0 {
		t.Fatalf("listeners %v %v", ls, err)
	}
	if len(p.Failures()) != 0 {
		t.Errorf("failures %v", p.Failures())
	}
}

// A listing that did not answer is recorded and never read as empty: its
// lookups say unknown, its names an error, the pool's objects an error,
// and the failures name it; the reading keeps the last converge's row of
// an object it cannot see, or an error naming the listing.
func TestUnansweredListingIsNeverEmpty(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 1, true))
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet, Code: -5})
	p := h.pass()
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if _, known := p.probe.Gate(gate); known {
		t.Error("a gate of an unanswered listing is known")
	}
	if names, err := p.probe.GateNames(); err == nil {
		t.Errorf("names %v of an unanswered listing", names)
	}
	if o := p.poolObjectsOf(); o.err == nil {
		t.Error("the pool's objects of an unanswered listing")
	}
	fails := p.probe.Failures()
	if len(fails) != 1 || fails[0].What != ListingGates {
		t.Errorf("failures %v", fails)
	}
	last := h.held().lastInfo.GetNsIdToGate()[testNs]
	info := p.finish()
	if row := info.GetNsIdToGate()[testNs]; row.GetStatus() !=
		last.GetStatus() || row.GetDetails() != last.GetDetails() {
		t.Errorf("gate row %v, want the last converge's %v", row, last)
	}
	h.held().lastInfo = nil
	p = h.pass()
	info = p.finish()
	if row := info.GetNsIdToGate()[testNs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("gate row %v with no converge before", row)
	}
}

// A probe follows the pass: a refresh reads one object again, a note and a
// forget change the listing with no call, and a store the listing does not
// hold has no lvols with no call.
func TestProbeFollowsThePass(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	p := NewProbe(h.ctx, h.client)
	h.makeHostSide(anaOptimized)
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if g, _ := p.Gate(gate); g != nil {
		t.Fatal("the probe saw a gate made after it")
	}
	if g, err := p.RefreshGate(gate); err != nil || g == nil {
		t.Fatalf("refresh %v %v", g, err)
	}
	if g, _ := p.Gate(gate); g == nil {
		t.Error("the refreshed gate is not in the listing")
	}
	p.Forget(ListingGates, gate)
	if g, known := p.Gate(gate); g != nil || !known {
		t.Error("a forgotten gate is listed")
	}
	p.NoteMirror("m", &tgt.MirrorStatus{Name: "m"})
	if m, _ := p.Mirror("m"); m == nil {
		t.Error("a noted mirror is not listed")
	}
	h.fake.ResetCalls()
	lvols, err := p.Lvols("dnv-0-0-0")
	if err != nil || len(lvols) != 0 {
		t.Errorf("lvols %v %v", lvols, err)
	}
	if slices.Contains(tgtfake.Methods(h.fake.Calls()),
		tgt.MethodBdevLvolGetLvols) {
		t.Error("the lvols of a store not listed were read")
	}
	p.Refresh()
	if g, _ := p.Gate(gate); g == nil {
		t.Error("a refresh of every listing lost the gate")
	}
}
