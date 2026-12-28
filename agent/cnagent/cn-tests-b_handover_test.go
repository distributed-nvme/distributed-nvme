package cnagent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Two controller nodes of one pool, each a cn agent over its own CN-role
// fake, both reaching the same DN fake's legs: the planned handover from
// one to the other (HOLD, then FLIP), and a takeover.

// tbNode is one CN of a tbPair: its agent, its ids and its listener port.
type tbNode struct {
	*harness
	cn, cntlr uint64
	slot      uint32
	port      string
}

// key is the node's cntlr key.
func (n *tbNode) key() string { return cntlrKey(testCluster, n.cn, testSp, n.cntlr) }

// host is the node cntlr's host NQN of term.
func (n *tbNode) host(term uint64) string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, testSp, n.cntlr, term)
}

// tr is the node's host-facing listener.
func (n *tbNode) tr() *pb.NvmeTrConf {
	return &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4", TrAddr: "127.0.0.1",
		TrSvcId: n.port}
}

// req is the harness request as the node's cntlr's: a primary's with every
// leg confirmed at term for the node's host NQN of the term.
func (n *tbNode) req(rev, term uint64, primary bool) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, primary)
	req.CnId = n.cn
	req.CntlrPointer = testPtr(testSp, n.cntlr)
	req.Cntlr.CntlidSlot = n.slot
	req.Cntlr.NvmeTrConf = n.tr()
	if primary {
		req.LegIdToFence = map[uint64]*pb.Fence{}
		for _, l := range legsOf(req) {
			req.LegIdToFence[l.leg.GetLegId()] = &pb.Fence{Term: term,
				HostNqn: n.host(term)}
		}
	}
	return req
}

// standby is the node cntlr's standby request at term with release r.
func (n *tbNode) standby(rev, term uint64, r pb.ReleaseMode) *pb.SyncupCntlrRequest {
	req := n.req(rev, term, false)
	req.Release = r
	return req
}

// sync sends req and fails the test unless the code is 0.
func (n *tbNode) sync(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
	n.t.Helper()
	r := n.syncupCntlr(req)
	if code(r) != 0 {
		n.t.Fatalf("cn %x SyncupCntlr rev %d term %d: %v\n%s", n.cn,
			req.GetRevision(), req.GetTerm(), r.GetAgentReply(),
			tbRows(r.GetCntlrInfo()))
	}
	return r
}

// served reports whether the node's term file says term served.
func (n *tbNode) served(term uint64) bool {
	tf := n.s.termOf(n.key())
	return tf.GetTerm() == term && tf.GetServed()
}

// ana is the ANA state of the harness namespace's group at the node's
// listener ("" when not listed).
func (n *tbNode) ana() string {
	ls, err := n.client.NvmfSubsystemGetListeners(n.ctx, testNqn)
	if err != nil {
		return ""
	}
	for _, l := range ls {
		if l.Address.Trsvcid != n.port {
			continue
		}
		for _, a := range l.AnaStates {
			if a.AnaGroup == 1 {
				return a.AnaState
			}
		}
	}
	return ""
}

// gate is the node's gate of the harness namespace.
func (n *tbNode) gate() *tgt.GateStatus {
	n.t.Helper()
	g, err := n.client.GetGate(n.ctx, n.s.nf.GateName(testCluster, n.cn,
		testSp, testNs))
	if err != nil {
		n.t.Fatal(err)
	}
	return g
}

// calls are the node fake's calls of method.
func (n *tbNode) calls(method string) []tgtfake.Call {
	var out []tgtfake.Call
	for _, c := range n.fake.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// tbPair is a DN fake exporting the harness's legs and two CN nodes.
type tbPair struct {
	t      *testing.T
	net    *tgtfake.Network
	dn     *tgtfake.Fake
	dc     *tgt.Client
	n1, n2 *tbNode
}

// newTbPair starts the DN fake with the harness's legs exported, and two
// agents: n1 is the harness's CN and cntlr (slot 0, port 4420), n2 another
// CN and cntlr of the pool (slot 1, port 4422); each CN's request lists its
// cntlr.
func newTbPair(t *testing.T) *tbPair {
	t.Helper()
	n := tgtfake.NewNetwork()
	dn := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN, Network: n,
		Name: "dn"})
	if err := dn.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dn.Close() })
	dc := tgt.New(dn.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { dc.Close() })
	pr := &tbPair{t: t, net: n, dn: dn, dc: dc}
	lw := &legsWorld{dn: dn, dc: dc, harness: &harness{t: t}}
	for _, g := range []uint64{testMdGrp, testDataGrp} {
		for _, id := range testLegs[g] {
			lw.export(id)
		}
	}
	pr.n1 = pr.node(testCn, testCntlr, 0, "4420")
	pr.n2 = pr.node(testCn+1, testCntlr+1, 1, "4422")
	return pr
}

// node starts one CN's agent over a CN fake of the pair's network.
func (pr *tbPair) node(cn, cntlr uint64, slot uint32, port string) *tbNode {
	t := pr.t
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true, fake: tgtfake.Options{
		Role: tgtfake.RoleCN, Network: pr.net, Name: fmt.Sprintf("cn%x", cn)}})
	nd := &tbNode{harness: h, cn: cn, cntlr: cntlr, slot: slot, port: port}
	h.s.trConf = nd.tr()
	h.s.fenceInterval = time.Hour
	h.s.sleep = func(ctx context.Context, d time.Duration) error {
		if d < time.Minute {
			d = min(d, 2*time.Millisecond)
		}
		return agent.SleepCtx(ctx, d)
	}
	h.start()
	r, err := h.s.SyncupCn(h.ctx, &pb.SyncupCnRequest{ClusterId: testCluster,
		CnId: cn, Revision: 1, CntlrPointerList: []*pb.CntlrPointer{
			testPtr(testSp, cntlr)}})
	if err != nil || code(r) != 0 {
		t.Fatalf("SyncupCn of cn %x: %v %v", cn, r.GetAgentReply(), err)
	}
	return nd
}

// fence plays the DNs' fence round for a node's cntlr at term: every leg
// subsystem drops the host NQNs of the other node and admits this node's
// host of term.
func (pr *tbPair) fence(n *tbNode, term uint64) {
	pr.t.Helper()
	ctx := context.Background()
	for _, g := range []uint64{testMdGrp, testDataGrp} {
		for _, id := range testLegs[g] {
			nqn := legsNqn(id)
			sub, err := pr.dc.GetSubsystem(ctx, nqn)
			if err != nil || sub == nil {
				pr.t.Fatalf("leg subsystem %s: %v", nqn, err)
			}
			for _, h := range sub.Hosts {
				if err := pr.dc.NvmfSubsystemRemoveHost(ctx,
					tgt.NvmfSubsystemRemoveHostParams{NQN: nqn,
						Host: h.NQN}); err != nil {
					pr.t.Fatal(err)
				}
			}
			if err := pr.dc.NvmfSubsystemAddHost(ctx, nqn, n.host(term)); err != nil {
				pr.t.Fatal(err)
			}
		}
	}
}

// paths are the ANA states of the two nodes' listeners for the harness
// namespace.
func (pr *tbPair) paths() string { return pr.n1.ana() + "/" + pr.n2.ana() }

// accessible fails the test when no node's listener is optimized for the
// harness namespace at step what.
func (pr *tbPair) accessible(what string) {
	pr.t.Helper()
	if pr.n1.ana() != anaOptimized && pr.n2.ana() != anaOptimized {
		pr.t.Fatalf("%s: every path inaccessible (%s)", what, pr.paths())
	}
}

// A planned handover never has every path inaccessible: the old primary's
// HOLD at the new term releases its served stack in order (mirrors stopped,
// store unloaded clean, legs detached) with its listener optimized and its
// gate queueing the hosts' IO under the gate's longest deadline, whose
// action fails the queue with ANA Inaccessible; the new primary starts the
// stopped mirrors clean, so it skips the lease wait and serves in its
// first call; only then does FLIP make the old listener inaccessible, then
// fail the old gate's queue at once, leaving it with no base.
func TestTbHoldThenFlipKeepsAPath(t *testing.T) {
	pr := newTbPair(t)
	n1, n2 := pr.n1, pr.n2
	pr.fence(n1, 5)
	n1.sync(n1.req(2, 5, true))
	n1.clock.advance(tbLeaseWait())
	lcEventually(t, "term 5 served on cn1", func() bool { return n1.served(5) })
	n2.sync(n2.req(2, 5, false))
	if n2.ana() != anaInaccessible {
		t.Fatalf("the standby's listener %q", n2.ana())
	}
	pr.accessible("term 5 served")

	// HOLD: the old primary releases at the new term.
	n1.fake.ResetCalls()
	r := n1.sync(n1.standby(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
	if r.GetCntlrInfo().GetReleased() != 6 {
		t.Fatalf("released %d (%s)", r.GetCntlrInfo().GetReleased(),
			tbPoolDetails(r.GetCntlrInfo()))
	}
	if n1.ana() != anaOptimized {
		t.Errorf("the held listener %q", n1.ana())
	}
	g := n1.gate()
	if g.State != tgt.GateSuspended || g.Hold == nil ||
		g.Hold.Action != tgt.GateActionFail {
		t.Errorf("the held gate %s, hold %+v", g.State, g.Hold)
	}
	if s := n1.calls(tgt.MethodDnvGateSuspend); len(s) != 1 ||
		lcParam(s[0], "deadline_ms") != float64(common.MaxGateSuspendMs) ||
		lcParam(s[0], "nvme_sct") != 3.0 || lcParam(s[0], "nvme_sc") != 2.0 {
		t.Errorf("the hold's suspend %v", s)
	}
	if len(n1.calls(tgt.MethodDnvMirrorStop)) != 2 ||
		len(n1.calls(tgt.MethodDnvMirrorDelete)) != 0 {
		t.Error("a served term's mirrors not stopped in order")
	}
	for _, c := range n1.calls(tgt.MethodBdevLvolUnloadLvstore) {
		if lcParam(c, "abandon") == true {
			t.Errorf("the release abandoned its store: %s", c.Params)
		}
	}
	pr.accessible("after HOLD")

	// The fence round and the new primary at term 6.
	pr.fence(n2, 6)
	r = n2.sync(n2.req(3, 6, true))
	if r.GetCntlrInfo().GetTermServed() != 6 {
		t.Fatalf("the new primary did not serve in its first call (pool %q)",
			tbPoolDetails(r.GetCntlrInfo()))
	}
	if len(n2.calls(tgt.MethodDnvMirrorCreate)) != 0 ||
		len(n2.calls(tgt.MethodBdevLvolCreateLvstore)) != 0 ||
		len(n2.calls(tgt.MethodBdevLvolCreate)) != 0 {
		t.Error("the new primary made the stack anew")
	}
	if n2.ana() != anaOptimized {
		t.Errorf("the new primary's listener %q", n2.ana())
	}
	pr.accessible("the new primary serves")

	// FLIP.
	n1.fake.ResetCalls()
	n1.sync(n1.standby(4, 6, pb.ReleaseMode_RELEASE_MODE_FLIP))
	muts := tgtfake.Methods(n1.fake.Mutations())
	ana := lcIndex(muts, tgt.MethodNvmfSubsystemListenerSetAnaState)
	mode := lcIndex(muts, tgt.MethodDnvGateSetMode)
	if ana < 0 || mode < ana {
		t.Errorf("FLIP order %v: the listener first, then the gate", muts)
	}
	if n1.ana() != anaInaccessible {
		t.Errorf("the flipped listener %q", n1.ana())
	}
	pr.accessible("after FLIP")
	lcEventually(t, "the flipped gate has no base", func() bool {
		g := n1.gate()
		return g.Base == nil
	})
	for _, m := range muts {
		switch m {
		case tgt.MethodDnvMirrorDelete, tgt.MethodDnvMirrorStop,
			tgt.MethodBdevLvolUnloadLvstore:
			t.Errorf("FLIP tore down %s", m)
		}
	}
}

// A takeover with no release: the DNs fence the old primary's term host
// for the new primary's term; the new primary's mirrors start from legs
// whose last holder never stopped them in order, so it waits the whole
// lease plus margin from its own receipt before it serves, while the old
// primary's fence watch tears its stack down with no call from the worker.
func TestTbTakeoverWaitsTheWholeLease(t *testing.T) {
	pr := newTbPair(t)
	n1, n2 := pr.n1, pr.n2
	pr.fence(n1, 5)
	n1.sync(n1.req(2, 5, true))
	n1.clock.advance(tbLeaseWait())
	lcEventually(t, "term 5 served on cn1", func() bool { return n1.served(5) })
	n2.sync(n2.req(2, 5, false))

	pr.fence(n2, 6)
	n1.s.fenceRound(n1.ctx)
	if left := lcLeft(n1.harness, lcNames(n1.harness)); len(left) > 2 {
		t.Errorf("the deposed primary keeps %v", left)
	}
	if n1.ana() == anaOptimized {
		t.Error("the deposed primary's listener optimized")
	}
	anchor := n2.s.now()
	r := n2.sync(n2.req(3, 6, true))
	if r.GetCntlrInfo().GetTermServed() != 0 {
		t.Fatal("a takeover skipped the lease wait")
	}
	n2.clock.advance(tbLeaseWait() - 100*time.Millisecond)
	tbSettle()
	if n2.served(6) {
		t.Fatal("served before lease plus margin")
	}
	n2.clock.advance(200 * time.Millisecond)
	lcEventually(t, "term 6 served on cn2", func() bool { return n2.served(6) })
	if d := n2.s.now().Sub(anchor); d < tbLeaseWait() {
		t.Errorf("served %v after the receipt", d)
	}
	// The waiter writes served, then runs step 14.
	lcEventually(t, "the new primary's listener optimized", func() bool {
		return n2.ana() == anaOptimized
	})
}
