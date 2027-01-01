package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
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

// tbParented marks req's clones parented, as the worker does once the
// primary reported their lvols esnap clones (CloneInfo.parented): their
// detach needs it.
func tbParented(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	for _, c := range req.CloneList {
		c.Parented = true
	}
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
	n1.runFenceRound()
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
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; !ci.GetParented() {
		t.Errorf("clone info %v: its lvols are esnap clones", ci)
	}
	// The worker records the clone's start; the next converge detaches it.
	r = n2.sync(tbParented(n2.cloneReq(4, 6, true, "4440")))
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
// the volume stays, its gate on its lvol. A second clone into the volume,
// which holds the first one's copy, is refused with the same row in a
// converge and a read.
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
		r := w.sync(tbParented(tbCloneReq(3, 5, true, "4441")), 0, 4)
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
	second := tbCloneReq(5, 5, true, "4441")
	second.CloneList[0].CloneId = clonesClone + 1
	second.CloneIdToSrcPaths = map[uint64]*pb.NvmeTrConfList{
		clonesClone + 1: second.CloneIdToSrcPaths[clonesClone]}
	r = w.sync(second)
	info, _ = w.read()
	cr := r.GetCntlrInfo().GetCloneIdToSource()[clonesClone+1]
	rr := info.GetCloneIdToSource()[clonesClone+1]
	if cr.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		cr.GetReason() != pb.ResReason_RES_REASON_CLONE_REFUSED ||
		!strings.Contains(cr.GetDetails(), "destination holds data") {
		t.Errorf("the second clone's row %v", cr)
	}
	if rr.GetStatus() != cr.GetStatus() || rr.GetReason() != cr.GetReason() ||
		rr.GetDetails() != cr.GetDetails() {
		t.Errorf("the refusal: converge row %v, read row %v", cr, rr)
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

// tbForcedAfterFailover copies a part of a clone on n1 (three hydrate
// calls, then every call fails), then hands the pool to n2 by a takeover
// (n1 fenced at term 6) whose request latches the clone for deletion;
// srcGone ends the source before the takeover. It answers the pair and
// n2's reply, whatever its code.
func tbForcedAfterFailover(t *testing.T, srcGone bool) (*tbPair,
	*pb.SyncupCntlrReply) {
	t.Helper()
	pr := newTbPair(t)
	n1, n2 := pr.n1, pr.n2
	nf := common.NewNameFmt("")
	src, _ := tbNewSource(t, pr.net, "4452",
		nf.CloneSrcHostNqn(testCluster, testSp, n1.cntlr),
		nf.CloneSrcHostNqn(testCluster, testSp, n2.cntlr))
	var passed atomic.Int32
	n1.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Code: -5,
		Match: func(json.RawMessage) bool { return passed.Add(1) > 3 }})
	pr.fence(n1, 5)
	n1.sync(n1.cloneReq(2, 5, false, "4452"))
	lcEventually(t, "the old primary hydrated a part", func() bool {
		return n1.hydrated() >= 3
	})
	n1.clock.advance(tbLeaseWait())
	lcEventually(t, "term 5 served on cn1", func() bool { return n1.served(5) })
	n2.sync(n2.req(2, 5, false))
	if srcGone {
		src.Close()
	}
	pr.fence(n2, 6)
	n1.runFenceRound()
	req := n2.cloneReq(3, 6, true, "4452")
	req.CloneList[0].Deleting = true
	return pr, n2.syncupCntlr(req)
}

// A clone latched for deletion while its pool fails over: the new primary
// attaches the clone's source before its stores load, so the clone's lvol
// opens with its source, not degraded, and the same converge detaches it
// (the forced detach) and reports it detached, with no hydrate call.
func TestClonesForcedDeleteAfterAFailover(t *testing.T) {
	pr, r := tbForcedAfterFailover(t, false)
	n2 := pr.n2
	if code(r) != 0 {
		t.Fatalf("code %d: %v\n%s", code(r), r.GetAgentReply(),
			tbRows(r.GetCntlrInfo()))
	}
	var attach, load int = -1, -1
	for i, c := range n2.fake.Calls() {
		switch {
		case c.Method == tgt.MethodBdevNvmeAttachController &&
			lcParam(c, "subnqn") == clonesXferNqn() && attach < 0:
			attach = i
		case c.Method == tgt.MethodBdevLvolLoadLvstore && load < 0:
			load = i
		}
	}
	if attach < 0 || load < 0 || attach > load {
		t.Errorf("the source's attach (call %d) comes before the store's load "+
			"(call %d)", attach, load)
	}
	if n := len(n2.calls(tgt.MethodBdevLvolHydrate)); n != 0 {
		t.Errorf("%d hydrate calls on the new primary", n)
	}
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; !ci.GetDetached() ||
		ci.GetDegraded() {
		t.Errorf("clone info %v", ci)
	}
	if ds := n2.calls(tgt.MethodBdevLvolDetachParentBdev); len(ds) != 1 ||
		lcParam(ds[0], "parent") == "" {
		t.Errorf("detaches %v", ds)
	}
	lvs := n2.s.nf.SliceStoreName(testCluster, testSp, testSlice)
	lvols, err := n2.client.BdevLvolGetLvols(n2.ctx, tgt.BdevLvolGetLvolsParams{
		LvsName: lvs})
	if err != nil || len(lvols) != 1 || lvols[0].IsEsnapClone || lvols[0].IsDegraded {
		t.Errorf("lvols %+v %v", lvols, err)
	}
	cname := n2.s.nf.CloneSrcCtrlrName(testCluster, n2.cn, testSp, testTd)
	if c, _ := n2.client.GetNvmeController(n2.ctx, cname); c != nil {
		t.Errorf("the source controller stays: %+v", c)
	}
}

// A clone latched for deletion whose source is gone before its pool fails
// over: the new primary's store opens the clone's lvol degraded, which SPDK
// does not detach: the clone's source row reads MISSING with
// RES_REASON_SOURCE_FAULT and says the forced detach waits, the clone is not
// detached, and nothing is detached.
func TestClonesForcedDeleteWaitsOnADegradedLvol(t *testing.T) {
	pr, r := tbForcedAfterFailover(t, true)
	n2 := pr.n2
	info := r.GetCntlrInfo()
	row := info.GetCloneIdToSource()[clonesClone]
	if row.GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
		row.GetReason() != pb.ResReason_RES_REASON_SOURCE_FAULT ||
		!strings.Contains(row.GetDetails(), "forced detach waits") {
		t.Errorf("source row %v", row)
	}
	if ci := info.GetCloneIdToCloneInfo()[clonesClone]; ci.GetDetached() ||
		!ci.GetDegraded() {
		t.Errorf("clone info %v", ci)
	}
	if ds := n2.calls(tgt.MethodBdevLvolDetachParentBdev); len(ds) != 0 {
		t.Errorf("detaches %v", ds)
	}
	lvol := tbLvolRow(info, testTd, testSlice)
	if lvol.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
		lvol.GetReason() != pb.ResReason_RES_REASON_SOURCE_FAULT {
		t.Errorf("lvol row %v", lvol)
	}
}

// A clone into a volume that holds data is refused and starts nothing: its
// source row reads ERROR with RES_REASON_CLONE_REFUSED in every converge and
// in a read, no lvol gets a parent, no hydrator runs, its typed state shows
// neither parented nor detached, and the reply code stays 0; the volume is
// built as a volume with no clone, its gate on its lvol. So it is when no
// source answers at the clone's path either: a refused clone is named by
// nothing, its source's absence included, since no converge cures it.
func TestClonesRefusedCloneStartsNothing(t *testing.T) {
	for _, listens := range []bool{true, false} {
		name := "its source listens"
		if !listens {
			name = "no source listens"
		}
		t.Run(name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			if listens {
				tbNewSource(t, w.fake.Network(), "4453",
					w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			}
			plain := tbCloneReq(2, 5, false, "4453")
			plain.CloneList, plain.CloneIdToSrcPaths = nil, nil
			w.sync(plain)
			alias := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, testTd)
			if err := w.fake.WriteClusters(alias, 0, 1); err != nil {
				t.Fatal(err)
			}
			w.fake.ResetCalls()
			want := func(what string, info *pb.CntlrInfo) {
				t.Helper()
				row := info.GetCloneIdToSource()[clonesClone]
				if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
					row.GetReason() != pb.ResReason_RES_REASON_CLONE_REFUSED ||
					!strings.Contains(row.GetDetails(), "destination holds data") ||
					!strings.Contains(row.GetDetails(), "holds 2 cluster") {
					t.Errorf("%s: source row %v", what, row)
				}
				if ci := info.GetCloneIdToCloneInfo()[clonesClone]; ci.GetParented() ||
					ci.GetDetached() {
					t.Errorf("%s: clone info %v", what, ci)
				}
				if l := tbLvolRow(info, testTd, testSlice); l.GetStatus() !=
					pb.ResStatus_RES_STATUS_OK {
					t.Errorf("%s: lvol row %v", what, l)
				}
			}
			for rev := uint64(3); rev <= 5; rev++ {
				r := w.sync(tbCloneReq(rev, 5, true, "4453"))
				want(fmt.Sprintf("converge %d", rev), r.GetCntlrInfo())
				info, v := w.read()
				want(fmt.Sprintf("read %d", rev), info)
				if v.GetCode() != 0 {
					t.Errorf("read %d: %v", rev, v)
				}
			}
			if n := len(w.calls(tgt.MethodBdevLvolSetParentBdev)) +
				len(w.calls(tgt.MethodBdevLvolHydrate)); n != 0 {
				t.Errorf("%d parent sets and hydrate calls", n)
			}
			if h := w.s.bg.names(bgName(testKey, cloneHydratorWhat)); len(h) != 0 {
				t.Errorf("hydrators %v", h)
			}
			if g := lcGate(w.harness); g.Base == nil {
				t.Error("the refused clone's volume has no base")
			}
		})
	}
}

// A clone with auto_resume onto a suspended namespace takes its
// destination out of the park only once its copy starts: a clone the
// primary refuses, because its volume holds data or its source's size is not
// its volume's, fills nothing, so its namespace stays parked in every
// converge and in a read (its gate's row RES_REASON_PARKED, its gate in
// fail_all, its group inaccessible at the served term), and a clone the
// primary starts unparks its destination in the pass that gives its lvols
// their source, its group optimized once the term is served.
func TestTbRefusedCloneKeepsItsDestinationParked(t *testing.T) {
	for _, tc := range []struct {
		name, port, refused string
	}{
		{"destination holds data", "4454", "destination holds data"},
		{"source size differs", "4455", "source size differs"},
		{"not refused", "4456", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			tbNewSource(t, w.fake.Network(), tc.port,
				w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			clone := func(rev uint64, created bool) *pb.SyncupCntlrRequest {
				req := tbCloneReq(rev, 5, created, tc.port)
				req.CloneList[0].AutoResume = true
				req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
				if tc.refused == "source size differs" {
					req.TdList[0].Size = 2 * clonesVolSize
				}
				return req
			}
			first := clone(2, false)
			if tc.refused == "destination holds data" {
				plain := tbCloneReq(2, 5, false, tc.port)
				plain.CloneList, plain.CloneIdToSrcPaths = nil, nil
				plain.NqnToSubsystem[testNqn].NsList[0].Suspended = true
				first = plain
			}
			w.sync(first, 0, 4)
			w.clock.advance(tbLeaseWait())
			w.waitServed(5)
			if tc.refused == "destination holds data" {
				alias := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, testTd)
				if err := w.fake.WriteClusters(alias, 0, 1); err != nil {
					t.Fatal(err)
				}
			}
			want := func(what string, info *pb.CntlrInfo) {
				t.Helper()
				src := info.GetCloneIdToSource()[clonesClone]
				gate := info.GetNsIdToGate()[testNs]
				parked := gate.GetReason() == pb.ResReason_RES_REASON_PARKED
				if tc.refused == "" {
					if parked || src.GetReason() == pb.ResReason_RES_REASON_CLONE_REFUSED {
						t.Errorf("%s: a clone not refused: gate row %v, source "+
							"row %v", what, gate, src)
					}
					return
				}
				if src.GetReason() != pb.ResReason_RES_REASON_CLONE_REFUSED ||
					!strings.Contains(src.GetDetails(), tc.refused) {
					t.Errorf("%s: source row %v, want the refusal %q", what, src,
						tc.refused)
				}
				if !parked {
					t.Errorf("%s: gate row %v, want it parked", what, gate)
				}
			}
			for rev := uint64(3); rev <= 4; rev++ {
				r := w.sync(clone(rev, true), 0, 4)
				want(fmt.Sprintf("converge %d", rev), r.GetCntlrInfo())
				info, _ := w.read()
				want(fmt.Sprintf("read %d", rev), info)
			}
			g := lcGate(w.harness)
			ana := w.ana(testNqn, 1)
			if tc.refused != "" {
				if g == nil || g.Mode.Mode != tgt.GateModeFailAll ||
					ana != anaInaccessible {
					t.Errorf("the refused clone's destination: gate %+v, ANA %q",
						g, ana)
				}
				return
			}
			if g == nil || g.Mode.Mode != tgt.GateModePass || ana != anaOptimized {
				t.Errorf("the started clone's destination: gate %+v, ANA %q", g,
					ana)
			}
		})
	}
}

// A clone with auto_resume onto a suspended namespace whose copy has not
// started keeps its destination parked: while its source does not answer,
// the volume, created before the clone, gets no parent and holds nothing
// of the source, and the primary may yet refuse the clone, so its gate stays
// in fail_all with its group inaccessible at the served term, and a read
// names it parked (RES_REASON_PARKED) though the gate keeps its base. Once
// the source answers, the pass that makes the volume's lvol an esnap clone
// of it unparks the destination, its group optimized.
func TestTbUnstartedCloneKeepsItsDestinationParked(t *testing.T) {
	const port = "4457"
	w := newTbWorld(t, []uint64{5})
	clone := func(rev uint64) *pb.SyncupCntlrRequest {
		req := tbCloneReq(rev, 5, true, port)
		req.CloneList[0].AutoResume = true
		req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
		return req
	}
	plain := tbCloneReq(2, 5, false, port)
	plain.CloneList, plain.CloneIdToSrcPaths = nil, nil
	plain.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	w.sync(plain, 0, 4)
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	parked := func(info *pb.CntlrInfo) bool {
		return info.GetNsIdToGate()[testNs].GetReason() ==
			pb.ResReason_RES_REASON_PARKED
	}
	r := w.sync(clone(3), 0, 1, 4)
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; ci.GetParented() {
		t.Fatalf("premise: the clone started with no source: %v", ci)
	}
	if info, _ := w.read(); !parked(info) {
		t.Errorf("read: gate row %v, want it parked while the clone has not "+
			"started", info.GetNsIdToGate()[testNs])
	}
	if g, ana := lcGate(w.harness), w.ana(testNqn, 1); g == nil ||
		g.Mode.Mode != tgt.GateModeFailAll || ana != anaInaccessible {
		t.Errorf("the clone's destination before its copy: gate %+v, ANA %q",
			g, ana)
	}
	tbNewSource(t, w.fake.Network(), port,
		w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
	r = w.sync(clone(4), 0, 4)
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; !ci.GetParented() {
		t.Fatalf("the clone did not start once its source answers: %v (rows %s)",
			ci, tbRows(r.GetCntlrInfo()))
	}
	if parked(r.GetCntlrInfo()) {
		t.Errorf("converge: gate row %v, want it serving once the copy started",
			r.GetCntlrInfo().GetNsIdToGate()[testNs])
	}
	if g, ana := lcGate(w.harness), w.ana(testNqn, 1); g == nil ||
		g.Mode.Mode != tgt.GateModePass || ana != anaOptimized {
		t.Errorf("the started clone's destination: gate %+v, ANA %q", g, ana)
	}
}

// The fence watch round's screen (cnagent.md CN65) of a serving primary
// whose namespace an auto_resume clone not started yet keeps parked sends
// no call: it judges the park by the records alone (nsParked), which read
// no lvol of the clone's volume, as a lookup of the screen's probe would
// send a call for; the locked pass judges again by the pass's park.
func TestTbGateWatchScreenSendsNothing(t *testing.T) {
	const port = "4458"
	w := newTbWorld(t, []uint64{5})
	plain := tbCloneReq(2, 5, false, port)
	plain.CloneList, plain.CloneIdToSrcPaths = nil, nil
	plain.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	w.sync(plain, 0, 4)
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	req := tbCloneReq(3, 5, true, port)
	req.CloneList[0].AutoResume = true
	req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	w.sync(req, 0, 1, 4)
	if info, _ := w.read(); info.GetNsIdToGate()[testNs].GetReason() !=
		pb.ResReason_RES_REASON_PARKED {
		t.Fatalf("premise: the destination is not parked: %v",
			info.GetNsIdToGate()[testNs])
	}
	st := w.held()
	held := st.req.Load()
	if held.GetCloneList()[0].GetParented() {
		t.Fatal("premise: the clone's record carries parented")
	}
	screen := NewProbe(w.s.passCtx(w.ctx), w.s.tgt)
	names, err := poolMirrorNames(screen, held)
	if err != nil || !w.s.screenPass(testKey, st, held, screen).watchPoolOk(names) {
		t.Fatalf("premise: the screen does not reach test f: mirrors %v (%v)",
			names, err)
	}
	// The cntlr's tasks call the CN on their own (a store responder reads
	// its mirror every few milliseconds here): they stop first, and seq is
	// the CN's last call once a window many times their period shows no
	// other, since a call a task gave up on as it stopped may reach the CN
	// after the task ended. A call after seq is then the screen's.
	w.s.bg.stopPrefix(bgPrefixOf(testKey))
	seq := -1
	for tries := 0; ; tries++ {
		last := clonesLastSeq(w.fake)
		if last == seq {
			break
		}
		if tries == 100 {
			t.Fatal("premise: the CN gets calls with the cntlr's tasks stopped")
		}
		seq = last
		time.Sleep(50 * time.Millisecond)
	}
	if w.s.gateWatchDue(screen, testKey, st, held, names) {
		t.Error("a gate is due with nothing held")
	}
	for _, c := range w.fake.Calls() {
		if c.Seq > seq {
			t.Errorf("the screen sent %s %s", c.Method, c.Params)
		}
	}
}

// tbCloneUp serves term 5 over a clone of the tests' transfer read at
// 127.0.0.1:port, its volume not created yet, and answers the source.
func tbCloneUp(t *testing.T, w *tbWorld, port string) *tgtfake.Fake {
	t.Helper()
	src, _ := tbNewSource(t, w.fake.Network(), port,
		w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
	w.sync(tbCloneReq(2, 5, false, port), 0, 4)
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	return src
}

// A detach that answers an error is named by every read until the next
// converge (cnagent.md CN52, CN63), though the clone's hydrator stopped
// before the detach and is gone: a read that answered clean would end the
// worker's re-sends with the clone not detached, its source attached. Each
// such read reports the converge's source row, which names the slice and
// the error (CN30). The next converge starts the hydrator again, whose
// first round finds nothing left, and the converge after it sends the
// detach again and holds the clone detached. The hydrator's first copy is
// held through the converge whose request first carries parented, and the
// restarted hydrator's first round through the converge that restarts it:
// a round that ended before the converge read the hydrator's status would
// have that converge detach the clone.
func TestTbCloneReadNamesAFailedDetach(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	copying := tgtfake.NewHold()
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
		Hold: copying, Times: 1})
	t.Cleanup(copying.Release)
	tbCloneUp(t, w, "4456")
	req := func(rev uint64) *pb.SyncupCntlrRequest {
		return tbParented(tbCloneReq(rev, 5, true, "4456"))
	}
	w.sync(req(3), 0, 4)
	copying.Release()
	st := w.held()
	hydrated := func() bool {
		h := clonesHydrator(w.harness, st)
		return h != nil && h.status().hydrated
	}
	lcEventually(t, "hydrated", hydrated)
	lvs := w.s.nf.SliceStoreName(testCluster, testSp, testSlice)
	if err := w.fake.FailStoreWrites(lvs, 2); err != nil {
		t.Fatal(err)
	}
	r := w.sync(req(4), 4)
	if row := r.GetCntlrInfo().GetCloneIdToSource()[clonesClone]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "Input/output error") {
		t.Fatalf("the failed detach's row %v", row)
	}
	what := "clone " + idKey(clonesClone) + ": "
	alias := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, testTd)
	for i := range 2 {
		info, v := w.read()
		if v.GetCode() == 0 || !strings.Contains(v.GetDetails(), what) {
			t.Errorf("read %d after the failed detach: %v", i, v)
		}
		if info.GetCloneIdToCloneInfo()[clonesClone].GetDetached() {
			t.Fatalf("read %d: held detached", i)
		}
		if row := info.GetCloneIdToSource()[clonesClone]; row.GetStatus() !=
			pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(row.GetDetails(), "detach "+alias) ||
			!strings.Contains(row.GetDetails(), "Input/output error") {
			t.Errorf("read %d after the failed detach: source row %v", i, row)
		}
	}
	release := clonesHoldRound(w.fake, alias)
	w.sync(req(5), 0, 4)
	release()
	lcEventually(t, "hydrated again", hydrated)
	if _, v := w.read(); v.GetCode() == 0 || !strings.Contains(v.GetDetails(), what) {
		t.Errorf("a read once hydrated again: %v", v)
	}
	w.fake.ResetCalls()
	r = w.sync(req(6))
	if !r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone].GetDetached() {
		t.Errorf("not detached: %s", tbRows(r.GetCntlrInfo()))
	}
	if ds := w.calls(tgt.MethodBdevLvolDetachParentBdev); len(ds) != 1 {
		t.Errorf("detaches %v", ds)
	}
	// The confirming call alone: no gate is suspended around it.
	if s := w.calls(tgt.MethodDnvGateSuspend); len(s) != 0 {
		t.Errorf("the confirming call suspended gates %d times", len(s))
	}
	if c, _ := w.probe().Ctrlr(w.s.nf.CloneSrcCtrlrName(testCluster, testCn,
		testSp, testTd)); c != nil {
		t.Error("the source controller stays")
	}
	if _, v := w.read(); v.GetCode() != 0 {
		t.Errorf("a read once detached: %v", v)
	}
}

// At NO_CLONE a clone latched for deletion is detached by a whole converge
// (cnagent.md CN19, CN52), and a read names it while its detach waits: a
// detach that answers busy leaves it named by the next read, and the next
// converge detaches it, one detach per slice, its source dropped, with a
// clean reply.
func TestTbForcedDetachAtNoClone(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	// The source fails every hydrate call: a copy in part.
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Code: -5})
	tbCloneUp(t, w, "4457")
	req := func(rev uint64) *pb.SyncupCntlrRequest {
		r := tbCloneReq(rev, 5, true, "4457")
		r.SpLevel = pb.SpLevel_SP_LEVEL_NO_CLONE
		r.CloneList[0].Deleting = true
		return r
	}
	busy := w.fake.AddFault(tgtfake.Fault{
		Method: tgt.MethodBdevLvolDetachParentBdev, Code: -int(syscall.EBUSY)})
	r := w.sync(req(3), 4)
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; ci.GetDetached() {
		t.Fatalf("detached with every detach busy: %v", ci)
	}
	if _, v := w.read(); v.GetCode() == 0 ||
		!strings.Contains(v.GetDetails(), "clone "+idKey(clonesClone)+
			": latched for deletion") {
		t.Errorf("a read while the forced detach waits: %v", v)
	}
	busy.Remove()
	w.fake.ResetCalls()
	r = w.sync(req(4))
	if ci := r.GetCntlrInfo().GetCloneIdToCloneInfo()[clonesClone]; !ci.GetDetached() {
		t.Errorf("clone info %v: %s", ci, tbRows(r.GetCntlrInfo()))
	}
	if ds := w.calls(tgt.MethodBdevLvolDetachParentBdev); len(ds) != 1 ||
		lcParam(ds[0], "parent") == nil {
		t.Errorf("detaches %v", ds)
	}
	if n := len(w.calls(tgt.MethodBdevLvolHydrate)); n != 0 {
		t.Errorf("%d hydrate calls at NO_CLONE", n)
	}
	if c, _ := w.probe().Ctrlr(w.s.nf.CloneSrcCtrlrName(testCluster, testCn,
		testSp, testTd)); c != nil {
		t.Error("the source controller stays")
	}
	if _, v := w.read(); v.GetCode() != 0 {
		t.Errorf("a read once detached: %v", v)
	}
}

// A clone latched for deletion whose volume the request no longer names
// (the volume deleted): nothing of it is wanted on the node. A converge
// writes no source row for it and attaches nothing, the sweep removes its
// source controller, and a read writes no row for it and answers clean.
func TestTbDeletingCloneWithNoVolume(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Code: -5})
	tbCloneUp(t, w, "4458")
	cname := w.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	if c, _ := w.probe().Ctrlr(cname); c == nil {
		t.Fatal("no source controller")
	}
	gone := func(rev uint64) *pb.SyncupCntlrRequest {
		req := tbCloneReq(rev, 5, true, "4458")
		req.CloneList[0].Deleting = true
		req.TdList = nil
		req.NqnToSubsystem[testNqn].NsList = nil
		return req
	}
	w.fake.ResetCalls()
	var r *pb.SyncupCntlrReply
	for rev := uint64(3); rev <= 5; rev++ {
		r = w.sync(gone(rev), 0, 4)
		if row := r.GetCntlrInfo().GetCloneIdToSource()[clonesClone]; row != nil {
			t.Errorf("converge %d: source row %v", rev, row)
		}
	}
	if code(r) != 0 {
		t.Errorf("the last converge: %v\n%s", r.GetAgentReply(),
			tbRows(r.GetCntlrInfo()))
	}
	for _, c := range w.calls(tgt.MethodBdevNvmeAttachController) {
		if lcParam(c, "subnqn") == clonesXferNqn() {
			t.Errorf("the source attached again: %s", c.Params)
		}
	}
	if c, _ := w.probe().Ctrlr(cname); c != nil {
		t.Error("the source controller stays")
	}
	info, v := w.read()
	if row := info.GetCloneIdToSource()[clonesClone]; row != nil || v.GetCode() != 0 {
		t.Errorf("a read: source row %v, verdict %v", row, v)
	}
}
