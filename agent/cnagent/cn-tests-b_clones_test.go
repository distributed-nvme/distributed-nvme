package cnagent

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Transfers and clones through the agent's RPC entry points (steps 4, 6b
// and 12b): the source pool's transfer serves its volume read-only to the
// clone-source hosts once its term is served, and a clone's hydration goes
// on across a failover of the destination pool with the clone-source host
// NQN, which carries no term.

// tbXferReq is the harness request with a transfer of its volume to the
// clone-source hosts cloneHosts.
func tbXferReq(req *pb.SyncupCntlrRequest, cloneHosts ...string) *pb.SyncupCntlrRequest {
	req.XferList = []*pb.Transfer{{XferId: clonesXfer, OriNqn: testNqn,
		OriNsIdx: 1, AllowedHosts: []string{clonesHost}}}
	req.XferIdToCloneHosts = map[uint64]*pb.HostNqnList{
		clonesXfer: {HostNqnList: cloneHosts}}
	return req
}

// tbSorted is its arguments, sorted.
func tbSorted(s ...string) []string {
	slices.Sort(s)
	return s
}

// xferState is the transfer's subsystem hosts, its group's ANA state at the
// agent's listener and its gate, as the node lists them.
func (w *tbWorld) xferState() (hosts []string, ana string, g *tgt.GateStatus) {
	w.t.Helper()
	nqn, gname := clonesXferNames(w.harness)
	sub, _ := w.client.GetSubsystem(w.ctx, nqn)
	if sub != nil {
		for _, h := range sub.Hosts {
			hosts = append(hosts, h.NQN)
		}
	}
	slices.Sort(hosts)
	g, _ = w.client.GetGate(w.ctx, gname)
	return hosts, w.ana(nqn, xferNsid), g
}

// The source pool's primary exports a transfer of its volume: its own
// subsystem admitting the transfer's allowed hosts and the destination
// cntlrs' clone-source hosts, its gate on the volume read-only in
// fail_writes, inaccessible until the term is served and optimized after;
// a clone-source host the worker adds at an equal revision is admitted; a
// standby of the source pool holds the transfer's host side alone,
// inaccessible, its gate with no base.
func TestTbTransferServesTheVolumeReadOnly(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	nf := w.s.nf
	hostA := nf.CloneSrcHostNqn(testCluster, 0x55, 0x56)
	hostB := nf.CloneSrcHostNqn(testCluster, 0x55, 0x57)
	w.sync(tbXferReq(tbPrimary(2, 5), hostA))
	hosts, ana, g := w.xferState()
	if want := tbSorted(clonesHost, hostA); !slices.Equal(hosts, want) {
		t.Errorf("hosts %v, want %v", hosts, want)
	}
	if ana != anaInaccessible {
		t.Errorf("transfer group %q before the term is served", ana)
	}
	if g == nil || g.Base == nil || !g.Base.ReadOnly ||
		g.Mode.Mode != tgt.GateModeFailWrites {
		t.Fatalf("transfer gate %+v", g)
	}
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	// The worker relays a second cntlr of the destination pool.
	r := w.sync(tbXferReq(tbPrimary(2, 5), hostA, hostB))
	hosts, ana, _ = w.xferState()
	if want := tbSorted(clonesHost, hostA, hostB); !slices.Equal(hosts, want) {
		t.Errorf("hosts %v, want %v", hosts, want)
	}
	if ana != anaOptimized {
		t.Errorf("transfer group %q once served", ana)
	}
	for what, row := range map[string]*pb.ResInfo{
		"subsystem": r.GetCntlrInfo().GetXferIdToSubsystem()[clonesXfer],
		"namespace": r.GetCntlrInfo().GetXferIdToNamespace()[clonesXfer],
		"gate":      r.GetCntlrInfo().GetXferIdToGate()[clonesXfer],
	} {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("transfer %s row %v", what, row)
		}
	}

	// The source pool fails over: this cntlr becomes a standby.
	w.sync(tbXferReq(cntlrReq(3, 6, false), hostA, hostB))
	hosts, ana, g = w.xferState()
	if want := tbSorted(clonesHost, hostA, hostB); !slices.Equal(hosts, want) {
		t.Errorf("a standby's transfer hosts %v", hosts)
	}
	if ana != anaInaccessible || g == nil || g.Base != nil {
		t.Errorf("a standby's transfer: ANA %q, gate %+v", ana, g)
	}
}

// tbNewSource starts a source pool's cntlr on the network: a fake serving
// the tests' transfer (clonesXferNqn) at 127.0.0.1:port over a volume of
// clonesVolSize, admitting hosts.
func tbNewSource(t *testing.T, n *tgtfake.Network, port string, hosts ...string) (*tgtfake.Fake, *tgt.Client) {
	t.Helper()
	f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN, Name: "src",
		Network: n})
	if err := f.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	c := tgt.New(f.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	f.Media().AddFile("/srcdisk", 256<<20, common.BlockSize)
	_, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "srcdisk",
		Filename: "/srcdisk"})
	must(err)
	_, err = c.BdevLvolCreateLvstore(ctx, tgt.BdevLvolCreateLvstoreParams{
		BdevName: "srcdisk", LvsName: "srcstore", ClusterSz: clonesMiB})
	must(err)
	vol, err := c.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{LvolName: "vol",
		SizeInMib: clonesVolSize >> 20, ThinProvision: true, LvsName: "srcstore"})
	must(err)
	nf := common.NewNameFmt("")
	gname := nf.XferGateName(testCluster, 0x2e, clonesSrcSp, clonesXfer)
	_, err = c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: gname,
		NumBlocks: clonesVolSize / common.BlockSize, BlockSize: common.BlockSize,
		UUID: common.XferGateUuid(testCluster, clonesSrcSp, clonesXfer)})
	must(err)
	must(c.DnvGateSetMode(ctx, tgt.DnvGateSetModeParams{Name: gname,
		Mode: tgt.GateModeFailWrites}))
	must(c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: gname, Base: vol,
		ReadOnly: true}))
	lo, hi, _ := common.CntlidRange(0)
	nqn := clonesXferNqn()
	must(c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nqn,
		SerialNumber: common.NvmeSerial(clonesXfer), ModelNumber: common.NvmeModel,
		AnaReporting: true, MinCntlid: lo, MaxCntlid: hi}))
	uuid, nguid := common.XferNsIdentity(testCluster, clonesSrcSp, clonesXfer)
	_, err = c.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn,
		Namespace: tgt.NvmfNamespaceParams{BdevName: gname, Nsid: 1, UUID: uuid,
			Nguid: nguid, Anagrpid: 1}})
	must(err)
	must(c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{
		NQN: nqn, ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPV4",
			Traddr: "127.0.0.1", Trsvcid: port}, AnaState: tgt.AnaOptimized}))
	for _, h := range hosts {
		must(c.NvmfSubsystemAddHost(ctx, nqn, h))
	}
	return f, c
}

// cloneReq is the node's request with its volume the destination of a
// clone of the tests' transfer, read at 127.0.0.1:port.
func (n *tbNode) cloneReq(rev, term uint64, created bool, port string) *pb.SyncupCntlrRequest {
	req := n.req(rev, term, true)
	req.TdList[0].Size = clonesVolSize
	req.TdList[0].Created = created
	req.CloneList = []*pb.Clone{{CloneId: clonesClone,
		SrcNqn: clonesXferNqn(), SrcNsIdx: 1, SrcSliceCnt: 1,
		SrcStripeUnit: clonesMiB, SrcClusterSize: clonesMiB, DstTdId: testTd,
		HydrateConf: &pb.HydrateConf{Batch: 4, PauseMs: 1}}}
	req.CloneIdToSrcPaths = map[uint64]*pb.NvmeTrConfList{
		clonesClone: {NvmeTrConfList: []*pb.NvmeTrConf{clonesPath(port)}}}
	return req
}

// hydrated reports how many hydrate calls the node's fake answered with no
// error.
func (n *tbNode) hydrated() int {
	k := 0
	for _, c := range n.calls(tgt.MethodBdevLvolHydrate) {
		if c.Answered && c.Code == 0 {
			k++
		}
	}
	return k
}

// The destination pool's failover leaves its clone's hydration going on:
// the new primary, on another CN, reads the source with its own
// clone-source host NQN (kind 7, no term), which the transfer admits
// already, so the source pool changes nothing; its store holds what the old
// primary hydrated, and it hydrates the rest, then detaches the clone.
func TestTbCloneHydrationGoesOnAcrossAFailover(t *testing.T) {
	pr := newTbPair(t)
	n1, n2 := pr.n1, pr.n2
	nf := common.NewNameFmt("")
	host1 := nf.CloneSrcHostNqn(testCluster, testSp, n1.cntlr)
	host2 := nf.CloneSrcHostNqn(testCluster, testSp, n2.cntlr)
	src, _ := tbNewSource(t, pr.net, "4440", host1, host2)

	// The old primary hydrates three calls' worth, then its source calls
	// fail.
	var passed atomic.Int32
	n1.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Code: -5,
		Match: func(json.RawMessage) bool { return passed.Add(1) > 3 }})
	pr.fence(n1, 5)
	n1.sync(n1.cloneReq(2, 5, false, "4440"))
	lcEventually(t, "the old primary hydrated a part", func() bool {
		return n1.hydrated() >= 3
	})
	for _, c := range n1.calls(tgt.MethodBdevNvmeAttachController) {
		if lcParam(c, "subnqn") == clonesXferNqn() && lcParam(c, "hostnqn") != host1 {
			t.Errorf("the old primary read the source as %v", lcParam(c, "hostnqn"))
		}
	}
	n1.clock.advance(tbLeaseWait())
	lcEventually(t, "term 5 served on cn1", func() bool { return n1.served(5) })
	n2.sync(n2.req(2, 5, false))
	src.ResetCalls()

	// A takeover: the DNs fence cn1's term; its fence watch tears down.
	pr.fence(n2, 6)
	n1.s.fenceRound(n1.ctx)
	if n := len(n1.s.bg.names(bgName(n1.key(), cloneHydratorWhat))); n != 0 {
		t.Errorf("%d hydrators run on the deposed primary", n)
	}
	r := n2.sync(n2.cloneReq(3, 6, true, "4440"))
	var srcAttach []tgtfake.Call
	for _, c := range n2.calls(tgt.MethodBdevNvmeAttachController) {
		if lcParam(c, "subnqn") == clonesXferNqn() {
			srcAttach = append(srcAttach, c)
		}
	}
	if len(srcAttach) == 0 || lcParam(srcAttach[0], "hostnqn") != host2 {
		t.Fatalf("the new primary's source attach %v, want host %s (rows %s)",
			srcAttach, host2, tbRows(r.GetCntlrInfo()))
	}
	if n := len(n2.calls(tgt.MethodBdevLvolCloneBdev)) +
		len(n2.calls(tgt.MethodBdevLvolCreate)); n != 0 {
		t.Errorf("the clone's lvol made anew on the new primary (%d)", n)
	}
	st := n2.s.getCntlr(n2.key())
	lcEventually(t, "the new primary hydrated the rest", func() bool {
		h := clonesHydrator(n2.harness, st)
		return h != nil && h.status().hydrated
	})
	if got, all := n2.hydrated(), int(clonesVolSize/clonesMiB/4); got >= all {
		t.Errorf("the new primary hydrated %d calls of %d: started over", got, all)
	}
	// The next converge detaches the clone.
	r = n2.sync(n2.cloneReq(4, 6, true, "4440"))
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; !ci.GetDetached() {
		t.Errorf("clone info %v after the hydration", ci)
	}
	for _, c := range src.Mutations() {
		if c.Method == tgt.MethodNvmfSubsystemAddHost ||
			c.Method == tgt.MethodNvmfSubsystemRemoveHost {
			t.Errorf("the source changed its hosts: %s %s", c.Method, c.Params)
		}
	}
}

// tbCloneReq is the harness primary's request with its volume the
// destination of a clone of the tests' transfer, read at 127.0.0.1:port.
func tbCloneReq(rev, term uint64, created bool, port string) *pb.SyncupCntlrRequest {
	n := &tbNode{cn: testCn, cntlr: testCntlr, port: "4420"}
	return n.cloneReq(rev, term, created, port)
}

// A clone's rows agree between a converge and a read: the source row and
// the typed clone state the reply carries are those the next check round
// reads; once hydrated, a converge detaches the clone, both say so, and
// when the worker drops the clone record the source controller goes while
// the volume stays, its gate on its lvol.
func TestTbCloneRowsAgreeBetweenConvergeAndRead(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	nf := w.s.nf
	tbNewSource(t, w.fake.Network(), "4441",
		nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
	// The source fails every hydrate call for now.
	ref := w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
		Code: -5})
	r := w.sync(tbCloneReq(2, 5, false, "4441"))
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	// agree compares a converge's clone rows with the next read's; it
	// reports whether the source rows agree, the typed state must.
	agree := func(what string) bool {
		t.Helper()
		r := w.sync(tbCloneReq(3, 5, true, "4441"), 0, 4)
		info, _ := w.read()
		ci, ri := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone],
			info.GetCloneIdToCloneInfo()[clonesClone]
		if ci.GetDetached() != ri.GetDetached() || ci.GetTotal() != ri.GetTotal() {
			t.Errorf("%s: converge clone info %v, read %v", what, ci, ri)
		}
		cr, rr := r.GetCntlrInfo().GetCloneIdToSource()[clonesClone],
			info.GetCloneIdToSource()[clonesClone]
		if cr.GetStatus() != rr.GetStatus() || cr.GetReason() != rr.GetReason() {
			t.Logf("%s: converge row %v, read row %v", what, cr, rr)
			return false
		}
		return true
	}
	refusedAgree := agree("hydration refused")
	if row := r.GetCntlrInfo().GetCloneIdToSource()[clonesClone]; row == nil {
		t.Error("no clone source row")
	}
	ref.Remove()
	st := w.held()
	lcEventually(t, "hydrated", func() bool {
		h := clonesHydrator(w.harness, st)
		return h != nil && h.status().hydrated
	})
	if !agree("hydrated") {
		t.Error("the rows of a hydrated clone disagree")
	}
	info, _ := w.read()
	if !info.GetCloneIdToCloneInfo()[clonesClone].GetDetached() {
		t.Fatalf("not detached: %v", info.GetCloneIdToCloneInfo()[clonesClone])
	}
	// The worker drops the clone record.
	req := tbPrimary(4, 5)
	req.TdList[0].Created = true
	w.fake.ResetCalls()
	w.sync(req)
	src := nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	if c, _ := w.probe().Ctrlr(src); c != nil {
		t.Error("the detached clone's source controller stays")
	}
	if n := len(w.calls(tgt.MethodBdevLvolDelete)); n != 0 {
		t.Errorf("%d lvol deletes when the clone record went", n)
	}
	if g := lcGate(w.harness); g.Base == nil {
		t.Error("the former clone's gate lost its base")
	}
	if !refusedAgree {
		t.Error("the rows of a clone whose hydration is refused disagree")
	}
}

// A level without hydration (NO_CLONE) stops the clone's hydrator but
// keeps the clone: its source stays read (the lvol's unhydrated clusters
// read through it), so its row is no level suppression, and the read
// agrees with the converge; its has-data chunks stay applied (the reply's
// bitmap info still lists them, an agent restart too), its lvol and gate
// stay, and READWRITE again starts the hydrator.
func TestTbCloneAtALevelWithoutHydration(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	nf := w.s.nf
	tbNewSource(t, w.fake.Network(), "4442",
		nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Code: -5})
	w.sync(tbCloneReq(2, 5, false, "4442"))
	push, err := w.s.PushCloneBitmap(w.ctx, &pb.PushCloneBitmapRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr), CloneId: clonesClone,
		SrcSliceIdx: 0, BmIdx: 0, Bitmap: []byte{0xff}})
	if err != nil || push.GetAgentReply().GetCode() != 0 {
		t.Fatalf("PushCloneBitmap: %v %v", push.GetAgentReply(), err)
	}
	hydrators := func(w *tbWorld) []string {
		return w.s.bg.names(bgName(testKey, cloneHydratorWhat))
	}
	if len(hydrators(w)) == 0 {
		t.Fatal("no hydrator at READWRITE")
	}
	req := tbCloneReq(3, 5, true, "4442")
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_CLONE
	r := w.sync(req, 0, 4)
	if h := hydrators(w); len(h) != 0 {
		t.Errorf("hydrators at NO_CLONE: %v", h)
	}
	row := r.GetCntlrInfo().GetCloneIdToSource()[clonesClone]
	if row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR ||
		row.GetReason() == pb.ResReason_RES_REASON_SP_LEVEL {
		t.Errorf("clone source row %v at NO_CLONE", row)
	}
	if c, _ := w.probe().Ctrlr(nf.CloneSrcCtrlrName(testCluster, testCn,
		testSp, testTd)); c == nil {
		t.Error("the clone's source controller went at NO_CLONE")
	}
	info, _ := w.read()
	readRow := info.GetCloneIdToSource()[clonesClone]
	bi := r.GetBmInfoList()
	if len(bi) != 1 || bi[0].GetResId() != clonesClone || len(bi[0].GetChunkIdList()) != 1 {
		t.Errorf("bitmap info %v at NO_CLONE", bi)
	}
	if !slices.Contains(w.kinds(), "lvol") {
		t.Error("the clone's lvol went at NO_CLONE")
	}
	if g := lcGate(w.harness); g.Base == nil || g.Mode.Mode != tgt.GateModeFailWrites {
		t.Errorf("the clone's gate at NO_CLONE: %+v", g)
	}
	w2 := w.restart()
	r = w2.sync(tbCloneReq(4, 5, true, "4442"), 0, 4)
	if bi := r.GetBmInfoList(); len(bi) != 1 || len(bi[0].GetChunkIdList()) != 1 {
		t.Errorf("bitmap info %v after a restart", bi)
	}
	if h := hydrators(w2); len(h) == 0 {
		t.Error("no hydrator back at READWRITE")
	}
	if readRow.GetStatus() != row.GetStatus() || readRow.GetReason() != row.GetReason() {
		t.Errorf("at NO_CLONE the read writes the source row %v, the "+
			"converge %v", readRow, row)
	}
}
