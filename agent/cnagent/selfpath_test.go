package cnagent

import (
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

// The namespace changes of a subsystem that a controller of the same
// process reads (cnagent.md CN16): the harness cntlr serves a transfer of
// its volume on the agent's own listener, and a clone-source controller of
// another pool of the node reads that transfer through two paths, one to
// a source cntlr of another node and one to the agent's own listener, as
// a clone does whose source pool has a cntlr on its node. SPDK's host
// answers a namespace-change notice with a Get Log Page it waits for on
// the reactor, which its own target never answers: the agent changes no
// namespace of such a subsystem with that path attached.

// The ids of the other pool whose clone reads the harness's transfer.
const selfSp, selfCntlr, selfTd = 0x95, 0x96, 0x97

// selfPathSetup is the harness, a standby of the source pool serving the
// transfer on the agent's own listener, a source cntlr of another node at
// port 4430 serving the same transfer, and the other pool's clone-source
// controller attached on both: it answers the controller's name, the
// transfer's subsystem and gate, and the source pool's request and state.
type selfPathSetup struct {
	h           *harness
	req         *pb.SyncupCntlrRequest
	st          *cntlrState
	ctrlr       string
	nqn, gname  string
	host, other string
}

func newSelfPathSetup(t *testing.T) *selfPathSetup {
	t.Helper()
	h := newHarness(t, harnessOpts{})
	host := h.s.nf.CloneSrcHostNqn(testCluster, selfSp, selfCntlr)
	req := clonesXferReq(false, host)
	st := newCntlrState(req)
	clonesPass(h, req, st).transferSide(false)
	nqn, gname := clonesXferNames(h)
	if sub, _ := h.client.GetSubsystem(h.ctx, nqn); sub == nil ||
		len(sub.Namespaces) != 1 {
		t.Fatalf("premise: the transfer's subsystem %+v", sub)
	}
	selfPathRemote(t, h, nqn, "4430", host)
	ctrlr := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, selfSp, selfTd)
	for _, port := range []string{"4430", testTr().GetTrSvcId()} {
		if _, err := h.client.BdevNvmeAttachController(h.ctx,
			tgt.BdevNvmeAttachControllerParams{Name: ctrlr, Trtype: "TCP",
				Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: port,
				Subnqn: nqn, Hostnqn: host,
				Multipath: tgt.NvmeMultipathMultipath}); err != nil {
			t.Fatalf("attach the path to %s: %v", port, err)
		}
	}
	if eps := selfPathEndpoints(t, h, ctrlr); !slices.Equal(eps,
		[]string{"127.0.0.1:4420", "127.0.0.1:4430"}) {
		t.Fatalf("premise: the clone-source controller's paths %v", eps)
	}
	return &selfPathSetup{h: h, req: req, st: st, ctrlr: ctrlr, nqn: nqn,
		gname: gname, host: host, other: "127.0.0.1:4430"}
}

// selfPathRemote starts a source cntlr of another node at 127.0.0.1:port
// that serves transfer subsystem nqn of the harness pool, over a gate of
// the transfer's identity, to host.
func selfPathRemote(t *testing.T, h *harness, nqn, port, host string) {
	t.Helper()
	f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN, Name: "peer" + port,
		Network: h.fake.Network()})
	if err := f.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	c := tgt.New(f.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { c.Close() })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := h.ctx
	f.Media().AddFile("/peerdisk", 128<<20, common.BlockSize)
	_, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "peerdisk",
		Filename: "/peerdisk"})
	must(err)
	gname := h.s.nf.XferGateName(testCluster, 0x2d, testSp, clonesXfer)
	_, err = c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: gname,
		NumBlocks: (64 << 20) / common.BlockSize, BlockSize: common.BlockSize,
		UUID: common.XferGateUuid(testCluster, testSp, clonesXfer)})
	must(err)
	lo, hi, _ := common.CntlidRange(1)
	must(c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nqn,
		SerialNumber: common.NvmeSerial(clonesXfer), ModelNumber: common.NvmeModel,
		AnaReporting: true, MinCntlid: lo, MaxCntlid: hi}))
	uuid, nguid := common.XferNsIdentity(testCluster, testSp, clonesXfer)
	_, err = c.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn,
		Namespace: tgt.NvmfNamespaceParams{BdevName: gname, Nsid: 1, UUID: uuid,
			Nguid: nguid, Anagrpid: 1}})
	must(err)
	must(c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{
		NQN: nqn, ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPV4",
			Traddr: "127.0.0.1", Trsvcid: port}, AnaState: tgt.AnaInaccessible}))
	must(c.NvmfSubsystemAddHost(ctx, nqn, host))
}

// selfPathEndpoints are the endpoints of controller name's paths, sorted.
func selfPathEndpoints(t *testing.T, h *harness, name string) []string {
	t.Helper()
	ctrl, err := h.client.GetNvmeController(h.ctx, name)
	if err != nil || ctrl == nil {
		t.Fatalf("controller %s: %+v %v", name, ctrl, err)
	}
	var out []string
	for ep := range cloneCtrlrPaths(ctrl) {
		out = append(out, ep)
	}
	slices.Sort(out)
	return out
}

// selfPathCalls are the harness fake's calls since seq of the methods
// named, each written "method" or, for a detach of one path,
// "method trsvcid".
func selfPathCalls(h *harness, seq int, methods ...string) []string {
	var out []string
	for _, c := range h.fake.Calls() {
		if c.Seq <= seq || !slices.Contains(methods, c.Method) {
			continue
		}
		var m map[string]any
		json.Unmarshal(c.Params, &m)
		if port, ok := m["trsvcid"].(string); ok &&
			c.Method == tgt.MethodBdevNvmeDetachController {
			out = append(out, c.Method+" "+port)
			continue
		}
		out = append(out, c.Method)
	}
	return out
}

// TestHostSideTransferGoesWhole: a transfer the request dropped goes by its
// subsystem's delete, which disconnects every controller before it drops
// the namespace, and no namespace of it is removed alone: the sweep
// releases the transfer's gate, deletes the subsystem, then deletes the
// gate. The clone-source controller that read the transfer through the
// agent's own listener is not touched: it keeps both paths (its path to
// the deleted subsystem reconnects on its own) and its namespace bdev.
func TestHostSideTransferGoesWhole(t *testing.T) {
	s := newSelfPathSetup(t)
	h := s.h
	dropped := cntlrReq(1, 1, false)
	p := clonesPass(h, dropped, s.st)
	h.s.notePrompt(map[string]struct{}{s.gname: {}, s.nqn: {}})
	seq := clonesLastSeq(h.fake)
	p.sweepRemove(sweepSet{gates: []string{s.gname},
		subsystems: []string{s.nqn}}, sweepHow{remove: true})
	got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemRemoveNs,
		tgt.MethodNvmfDeleteSubsystem, tgt.MethodDnvGateDelete,
		tgt.MethodBdevNvmeDetachController)
	want := []string{tgt.MethodNvmfDeleteSubsystem, tgt.MethodDnvGateDelete}
	if !slices.Equal(got, want) {
		t.Fatalf("the sweep of the dropped transfer sent %v, want %v "+
			"(verdict %v)", got, want, p.sweep.Reply())
	}
	if sub, _ := h.client.GetSubsystem(h.ctx, s.nqn); sub != nil {
		t.Errorf("the transfer's subsystem stays: %+v", sub)
	}
	if g, _ := h.client.GetGate(h.ctx, s.gname); g != nil {
		t.Errorf("the transfer's gate stays: %+v", g)
	}
	if eps := selfPathEndpoints(t, h, s.ctrlr); len(eps) != 2 {
		t.Errorf("the clone-source controller's paths %v, want both kept", eps)
	}
	if !p.sweep.Clean() {
		t.Errorf("the sweep left %v", p.sweep.Reply())
	}
}

// TestHostSideTransferKeptWhileWanted: a transfer gate the sweep removes
// whose subsystem a held request still wants (a request that names the
// transfer at the node) keeps its namespace: the gate is a leftover, and
// nothing is removed.
func TestHostSideTransferKeptWhileWanted(t *testing.T) {
	s := newSelfPathSetup(t)
	h := s.h
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	held := clonesXferReq(false, s.host)
	held.Revision = 1
	h.syncupCntlr(held)
	p := clonesPass(h, cntlrReq(2, 1, false), newCntlrState(held))
	h.s.notePrompt(map[string]struct{}{s.gname: {}})
	seq := clonesLastSeq(h.fake)
	p.sweepRemove(sweepSet{gates: []string{s.gname}}, sweepHow{remove: true})
	if got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemRemoveNs,
		tgt.MethodNvmfDeleteSubsystem, tgt.MethodDnvGateDelete); len(got) != 0 {
		t.Fatalf("a wanted transfer subsystem's gate removal sent %v", got)
	}
	if p.sweep.Clean() {
		t.Error("the gate kept is no leftover")
	}
}

// TestHostSideNamespaceChangeDropsSelfPaths: a namespace added to, or
// removed from, a subsystem of this process waits until no controller of
// the process reads it through the agent's own listener: that path is
// detached first, and both sides list it gone, before the change; the
// controller keeps its other path. The transfer's subsystem lost its
// namespace by a removal no pass of the agent makes, its listener and hosts
// standing; the host-facing subsystem is read by a clone of a source outside
// this cluster that names it.
func TestHostSideNamespaceChangeDropsSelfPaths(t *testing.T) {
	t.Run("add to a transfer subsystem", func(t *testing.T) {
		s := newSelfPathSetup(t)
		h := s.h
		if err := h.client.NvmfSubsystemRemoveNs(h.ctx, s.nqn, xferNsid); err != nil {
			t.Fatal(err)
		}
		seq := clonesLastSeq(h.fake)
		p := clonesPass(h, s.req, s.st)
		p.transferSide(false)
		got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemAddNs,
			tgt.MethodNvmfSubsystemRemoveNs, tgt.MethodBdevNvmeDetachController)
		want := []string{tgt.MethodBdevNvmeDetachController + " 4420",
			tgt.MethodNvmfSubsystemAddNs}
		if !slices.Equal(got, want) {
			t.Fatalf("the add sent %v, want %v (row %+v)", got, want,
				clonesRow(p, "xns", clonesXfer))
		}
		if sub, _ := h.client.GetSubsystem(h.ctx, s.nqn); sub == nil ||
			len(sub.Namespaces) != 1 {
			t.Errorf("the transfer's namespace is not back: %+v", sub)
		}
		if eps := selfPathEndpoints(t, h, s.ctrlr); !slices.Equal(eps,
			[]string{s.other}) {
			t.Errorf("the controller's paths %v, want %s alone", eps, s.other)
		}
	})

	t.Run("removal from a host-facing subsystem", func(t *testing.T) {
		h, pd, ctrlr, gname := selfPathHostFacing(t, testSp)
		seq := clonesLastSeq(h.fake)
		pd.sweepRemove(sweepSet{gates: []string{gname}}, sweepHow{remove: true})
		got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemRemoveNs,
			tgt.MethodBdevNvmeDetachController, tgt.MethodDnvGateDelete)
		want := []string{tgt.MethodBdevNvmeDetachController,
			tgt.MethodNvmfSubsystemRemoveNs, tgt.MethodDnvGateDelete}
		if !slices.Equal(got, want) {
			t.Fatalf("the removal sent %v, want %v (verdict %v)", got, want,
				pd.sweep.Reply())
		}
		if c, err := h.client.GetNvmeController(h.ctx, ctrlr); err != nil ||
			c != nil {
			t.Errorf("the controller that read the subsystem through the "+
				"agent's own listener alone stays: %+v %v", c, err)
		}
	})
}

// TestHostSideNamespaceChangeLeavesAnotherPoolsController: a clone-source
// controller of another pool of the node that reads the subsystem through
// the agent's own listener alone is not detached by this pool's pass, whose
// look and detach that pool's own esnap creates over the controller's bdev
// could fall between: the namespace's removal waits, nothing is sent, the
// gate is a leftover, and the controller stays.
func TestHostSideNamespaceChangeLeavesAnotherPoolsController(t *testing.T) {
	h, pd, ctrlr, gname := selfPathHostFacing(t, selfSp)
	seq := clonesLastSeq(h.fake)
	pd.sweepRemove(sweepSet{gates: []string{gname}}, sweepHow{remove: true})
	if got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemRemoveNs,
		tgt.MethodBdevNvmeDetachController, tgt.MethodDnvGateDelete); len(got) != 0 {
		t.Fatalf("the removal sent %v while another pool's controller reads "+
			"the subsystem", got)
	}
	if pd.sweep.Clean() {
		t.Error("the gate kept is no leftover")
	}
	if c, err := h.client.GetNvmeController(h.ctx, ctrlr); err != nil || c == nil {
		t.Errorf("the other pool's controller went: %v", err)
	}
	if sub, _ := h.client.GetSubsystem(h.ctx, testNqn); sub == nil ||
		len(sub.Namespaces) != 1 {
		t.Errorf("the namespace went: %+v", sub)
	}
}

// selfPathHostFacing is the harness's host-facing subsystem served on the
// agent's own listener, a clone-source controller of pool sp on the node
// that reads it through that listener alone, as a clone does whose source
// outside this cluster an operator named at this node, and a pass of a
// request that drops the subsystem's namespace: it answers the harness, the
// pass, the controller and the namespace's gate.
func selfPathHostFacing(t *testing.T, sp uint64) (*harness, *pass, string,
	string) {
	t.Helper()
	h := newHarness(t, harnessOpts{})
	host := h.s.nf.CloneSrcHostNqn(testCluster, sp, selfCntlr)
	req := cntlrReq(1, 1, false)
	st := newCntlrState(req)
	p := clonesPass(h, req, st)
	if ready := p.hostSide(false); len(ready) != 1 {
		t.Fatalf("premise: the namespace is not built: %+v",
			clonesRow(p, "ns", testNs))
	}
	if err := h.client.NvmfSubsystemAddHost(h.ctx, testNqn, host); err != nil {
		t.Fatal(err)
	}
	ctrlr := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, sp, selfTd)
	if _, err := h.client.BdevNvmeAttachController(h.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: ctrlr, Trtype: "TCP",
			Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4420",
			Subnqn: testNqn, Hostnqn: host,
			Multipath: tgt.NvmeMultipathMultipath}); err != nil {
		t.Fatal(err)
	}
	gname := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	dropped := cntlrReq(2, 1, false)
	dropped.NqnToSubsystem[testNqn].NsList = nil
	pd := clonesPass(h, dropped, st)
	h.s.notePrompt(map[string]struct{}{gname: {}})
	return h, pd, ctrlr, gname
}

// TestHostSideNamespaceChangeWaitsForAReader: a clone-source controller of
// the pass's own pool that reads the subsystem through the agent's own
// listener alone, and whose namespace bdev an lvol of the node reads, is
// not detached (its detach would wait on that lvol's hold): the
// namespace's removal waits, nothing is sent, and the gate is a leftover of
// the verdict. The namespace's NGUID is not its gate's UUID here, so that
// the controller's namespace bdev, which carries the NGUID, registers
// beside the gate.
func TestHostSideNamespaceChangeWaitsForAReader(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	host := h.s.nf.CloneSrcHostNqn(testCluster, testSp, selfCntlr)
	req := cntlrReq(1, 1, false)
	req.NqnToSubsystem[testNqn].NsList[0].DevNguid =
		"5a6b7c8d9e0f41a2b3c4d5e6f7a8b9c0"
	st := newCntlrState(req)
	if ready := clonesPass(h, req, st).hostSide(false); len(ready) != 1 {
		t.Fatal("premise: the namespace is not built")
	}
	if err := h.client.NvmfSubsystemAddHost(h.ctx, testNqn, host); err != nil {
		t.Fatal(err)
	}
	// The group optimized, so that the clone-source controller lists its
	// namespace bdev.
	if err := h.client.NvmfSubsystemListenerSetAnaState(h.ctx,
		tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: testNqn,
			ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPV4",
				Traddr: "127.0.0.1", Trsvcid: "4420"},
			AnaState: tgt.AnaOptimized, Anagrpid: 1}); err != nil {
		t.Fatal(err)
	}
	ctrlr := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, selfTd)
	if _, err := h.client.BdevNvmeAttachController(h.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: ctrlr, Trtype: "TCP",
			Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4420",
			Subnqn: testNqn, Hostnqn: host,
			Multipath: tgt.NvmeMultipathMultipath}); err != nil {
		t.Fatal(err)
	}
	bname := common.NvmeNsBdevName(ctrlr, 1)
	if b, err := h.client.GetBdev(h.ctx, bname); err != nil || b == nil {
		names, _ := h.client.BdevGetBdevs(h.ctx, "")
		var have []string
		for _, b := range names {
			have = append(have, b.Name)
		}
		t.Fatalf("premise: no bdev %s (%v); bdevs %v", bname, err, have)
	}
	lvs := clonesStore(t, h, testSlice)
	if _, err := h.client.BdevLvolCloneBdev(h.ctx, tgt.BdevLvolCloneBdevParams{
		Bdev: bname, LvsName: lvs,
		CloneName: h.s.nf.VolumeLvolName(selfTd)}); err != nil {
		t.Fatalf("premise: an esnap clone of %s: %v", bname, err)
	}
	gname := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	dropped := cntlrReq(2, 1, false)
	dropped.NqnToSubsystem[testNqn].NsList = nil
	p := clonesPass(h, dropped, st)
	h.s.notePrompt(map[string]struct{}{gname: {}})
	seq := clonesLastSeq(h.fake)
	p.sweepRemove(sweepSet{gates: []string{gname}}, sweepHow{remove: true})
	if got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemRemoveNs,
		tgt.MethodBdevNvmeDetachController, tgt.MethodDnvGateDelete); len(got) != 0 {
		t.Fatalf("the removal sent %v while the controller's bdev is read", got)
	}
	if p.sweep.Clean() {
		t.Error("the gate kept is no leftover")
	}
	if sub, _ := h.client.GetSubsystem(h.ctx, testNqn); sub == nil ||
		len(sub.Namespaces) != 1 {
		t.Errorf("the namespace went: %+v", sub)
	}
}

// TestHostSideTransferOpensOnceItsNamespaceStands: a transfer subsystem gets
// its listener and its hosts only once its namespace stands, so that no
// controller, of this node or another, is connected when its namespace is
// added: a pass that cannot make the transfer's gate leaves the subsystem
// with no listener and no host, and the pass that makes it adds the
// namespace before the listener and the hosts.
func TestHostSideTransferOpensOnceItsNamespaceStands(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	host := h.s.nf.CloneSrcHostNqn(testCluster, selfSp, selfCntlr)
	req := clonesXferReq(false, host)
	st := newCntlrState(req)
	ref := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateCreate,
		Code: -5})
	clonesPass(h, req, st).transferSide(false)
	nqn, _ := clonesXferNames(h)
	sub, err := h.client.GetSubsystem(h.ctx, nqn)
	if err != nil || sub == nil {
		t.Fatalf("premise: no transfer subsystem: %v", err)
	}
	ls, err := h.client.NvmfSubsystemGetListeners(h.ctx, nqn)
	if err != nil || len(ls) != 0 || len(sub.Hosts) != 0 ||
		len(sub.Namespaces) != 0 {
		t.Fatalf("a transfer with no namespace: listeners %+v (%v), hosts %+v, "+
			"namespaces %+v", ls, err, sub.Hosts, sub.Namespaces)
	}
	ref.Remove()
	seq := clonesLastSeq(h.fake)
	clonesPass(h, req, st).transferSide(false)
	got := selfPathCalls(h, seq, tgt.MethodNvmfSubsystemAddNs,
		tgt.MethodNvmfSubsystemAddListener, tgt.MethodNvmfSubsystemAddHost)
	want := []string{tgt.MethodNvmfSubsystemAddNs,
		tgt.MethodNvmfSubsystemAddListener, tgt.MethodNvmfSubsystemAddHost,
		tgt.MethodNvmfSubsystemAddHost}
	if !slices.Equal(got, want) {
		t.Fatalf("the pass that makes the gate sent %v, want %v", got, want)
	}
}

// TestHostSideNamespaceAddSkipsAPathThatCannotConnect: a path of a
// controller of this process to the agent's own listener counts as a reader
// of a namespace's add only while it can be connected: the subsystem has
// that listener, and admits the path's host or lists a controller of it.
// A clone-source controller of another pool whose one path goes to the
// agent's listener of the harness's transfer, and whose namespace bdev that
// clone's esnap lvol reads, keeps reconnecting when the transfer's
// subsystem is made again, as another cntlid range makes it; the new
// subsystem has no listener until its namespace stands, so the namespace is
// added with that path kept, then the listener and the hosts, and the path
// connects again. The same holds for a path whose host the subsystem no
// longer admits, its listener kept, when the transfer's namespace is added
// again.
func TestHostSideNamespaceAddSkipsAPathThatCannotConnect(t *testing.T) {
	for _, how := range []string{"made again", "host off the list"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			host := h.s.nf.CloneSrcHostNqn(testCluster, selfSp, selfCntlr)
			listed := host
			if how == "host off the list" {
				listed = h.s.nf.CloneSrcHostNqn(testCluster, selfSp+1, selfCntlr)
			}
			req := clonesXferReq(false, listed)
			st := newCntlrState(req)
			clonesPass(h, req, st).transferSide(false)
			nqn, _ := clonesXferNames(h)
			if err := h.client.NvmfSubsystemAddHost(h.ctx, nqn, host); err != nil &&
				how == "host off the list" {
				t.Fatal(err)
			}
			selfPathOptimize(t, h, nqn)
			ctrlr := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, selfSp, selfTd)
			if _, err := h.client.BdevNvmeAttachController(h.ctx,
				tgt.BdevNvmeAttachControllerParams{Name: ctrlr, Trtype: "TCP",
					Adrfam: "IPV4", Traddr: "127.0.0.1",
					Trsvcid: testTr().GetTrSvcId(), Subnqn: nqn, Hostnqn: host,
					Multipath:           tgt.NvmeMultipathMultipath,
					CtrlrLossTimeoutSec: tgt.Ptr(int32(cloneSrcCtrlrLossSec)),
					ReconnectDelaySec:   tgt.Ptr(uint32(cloneSrcReconnectSec)),
					FastIoFailTimeoutSec: tgt.Ptr(
						uint32(cloneSrcFastIoFailSec))}); err != nil {
				t.Fatal(err)
			}
			bname := common.NvmeNsBdevName(ctrlr, xferNsid)
			lvs := clonesStore(t, h, testSlice)
			if _, err := h.client.BdevLvolCloneBdev(h.ctx,
				tgt.BdevLvolCloneBdevParams{Bdev: bname, LvsName: lvs,
					CloneName: h.s.nf.VolumeLvolName(selfTd)}); err != nil {
				t.Fatalf("premise: an esnap clone of %s: %v", bname, err)
			}
			if how == "made again" {
				req = clonesXferReq(false, listed)
				req.Cntlr.CntlidSlot = 1
			} else {
				if err := h.client.NvmfSubsystemRemoveHost(h.ctx,
					tgt.NvmfSubsystemRemoveHostParams{NQN: nqn,
						Host: host}); err != nil {
					t.Fatal(err)
				}
				if err := h.client.NvmfSubsystemRemoveNs(h.ctx, nqn,
					xferNsid); err != nil {
					t.Fatal(err)
				}
			}
			// Connected while its subsystem stands, reconnecting once its
			// host is off the list.
			if c, _ := h.client.GetNvmeController(h.ctx, ctrlr); c == nil ||
				len(c.Ctrlrs) != 1 ||
				(c.Ctrlrs[0].State == tgt.NvmeCtrlrEnabled) != (how == "made again") {
				t.Fatalf("premise: the controller's path %+v", c)
			}
			seq := clonesLastSeq(h.fake)
			p := clonesPass(h, req, st)
			p.transferSide(false)
			got := selfPathCalls(h, seq, tgt.MethodNvmfDeleteSubsystem,
				tgt.MethodNvmfCreateSubsystem, tgt.MethodNvmfSubsystemAddNs,
				tgt.MethodNvmfSubsystemAddListener,
				tgt.MethodBdevNvmeDetachController)
			want := []string{tgt.MethodNvmfSubsystemAddNs}
			if how == "made again" {
				want = []string{tgt.MethodNvmfDeleteSubsystem,
					tgt.MethodNvmfCreateSubsystem, tgt.MethodNvmfSubsystemAddNs,
					tgt.MethodNvmfSubsystemAddListener}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("the pass sent %v, want %v (row %+v)", got, want,
					clonesRow(p, "xns", clonesXfer))
			}
			if sub, _ := h.client.GetSubsystem(h.ctx, nqn); sub == nil ||
				len(sub.Namespaces) != 1 {
				t.Fatalf("the transfer's namespace is not there: %+v", sub)
			}
			if how == "host off the list" {
				return
			}
			selfPathOptimize(t, h, nqn)
			if c, _ := h.client.GetNvmeController(h.ctx, ctrlr); c == nil ||
				len(c.Ctrlrs) != 1 || c.Ctrlrs[0].State != tgt.NvmeCtrlrEnabled {
				t.Errorf("the controller's path does not connect again: %+v", c)
			}
			if b, _ := h.client.GetBdev(h.ctx, bname); b == nil {
				t.Errorf("the controller's namespace bdev %s went", bname)
			}
		})
	}
}

// selfPathOptimize sets the transfer's group optimized at the agent's
// listener of nqn, so that a controller connected there lists the
// namespace's bdev.
func selfPathOptimize(t *testing.T, h *harness, nqn string) {
	t.Helper()
	if err := h.client.NvmfSubsystemListenerSetAnaState(h.ctx,
		tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: nqn,
			ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPV4",
				Traddr: "127.0.0.1", Trsvcid: testTr().GetTrSvcId()},
			AnaState: tgt.AnaOptimized, Anagrpid: xferNsid}); err != nil {
		t.Fatal(err)
	}
}

// TestHostSideSelfPathAttachWaitsForANamespaceChange: the attach of a
// clone source's path to the agent's own listener waits while a namespace
// change of that subsystem runs, from its look for such paths to the
// change's answer, so that no path it detached comes back before the
// change: the transfer's namespace is added again (its removal no pass of
// the agent makes) while the add is held, and the other pool's attach of
// its path to the agent's listener goes out only once the add answered.
func TestHostSideSelfPathAttachWaitsForANamespaceChange(t *testing.T) {
	s := newSelfPathSetup(t)
	h := s.h
	if err := h.client.NvmfSubsystemRemoveNs(h.ctx, s.nqn, xferNsid); err != nil {
		t.Fatal(err)
	}
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfSubsystemAddNs,
		Match: tgtfake.ParamIs("nqn", s.nqn), Times: 1, Hold: hold})
	seq := clonesLastSeq(h.fake)
	changed := make(chan struct{})
	go func() {
		defer close(changed)
		clonesPass(h, s.req, s.st).transferSide(false)
	}()
	<-hold.Reached()
	other := cntlrReq(1, 1, true)
	other.CntlrPointer = testPtr(selfSp, selfCntlr)
	q := clonesPass(h, other, newCntlrState(other))
	own := testTr()
	attached := make(chan error, 1)
	go func() {
		attached <- q.cloneAttach(own, tgt.BdevNvmeAttachControllerParams{
			Name: s.ctrlr, Trtype: "TCP", Adrfam: "IPV4", Traddr: own.GetTrAddr(),
			Trsvcid: own.GetTrSvcId(), Subnqn: s.nqn, Hostnqn: s.host,
			Multipath: tgt.NvmeMultipathMultipath})
	}()
	time.Sleep(100 * time.Millisecond)
	if got := selfPathCalls(h, seq,
		tgt.MethodBdevNvmeAttachController); len(got) != 0 {
		hold.Release()
		t.Fatalf("the path to the agent's own listener was attached while the "+
			"namespace change ran: %v", got)
	}
	hold.Release()
	<-changed
	if err := <-attached; err != nil {
		t.Fatalf("the attach after the change: %v", err)
	}
	got := selfPathCalls(h, seq, tgt.MethodBdevNvmeDetachController,
		tgt.MethodNvmfSubsystemAddNs, tgt.MethodBdevNvmeAttachController)
	want := []string{tgt.MethodBdevNvmeDetachController + " 4420",
		tgt.MethodNvmfSubsystemAddNs, tgt.MethodBdevNvmeAttachController}
	if !slices.Equal(got, want) {
		t.Fatalf("the calls %v, want %v", got, want)
	}
	if eps := selfPathEndpoints(t, h, s.ctrlr); !slices.Equal(eps,
		[]string{"127.0.0.1:4420", s.other}) {
		t.Errorf("the controller's paths %v, want both again", eps)
	}
}

// selfPathAddHeld is a serving primary of the harness pool whose
// host-facing subsystem admits the clone-source host of pool sp's cntlr, a
// namespace removed behind the agent, and that pool's clone-source
// controller attached to the subsystem through the agent's own listener
// alone, as a clone does whose source an operator named at this node: it
// answers the world, the request, the controller and the namespace's row
// name. The read before any converge names the namespace, which the last
// converge built.
func selfPathAddHeld(t *testing.T, sp uint64) (*legsWorld,
	*pb.SyncupCntlrRequest, string, string) {
	t.Helper()
	const term = 5
	w := ctaNew(t, term)
	host := w.s.nf.CloneSrcHostNqn(testCluster, sp, selfCntlr)
	req := fenceAll(cntlrReq(2, term, true))
	ss := req.NqnToSubsystem[testNqn]
	ss.AllowedHosts = append(ss.AllowedHosts, host)
	ctaUp(t, w.harness, req)
	if err := w.client.NvmfSubsystemRemoveNs(w.ctx, testNqn, 1); err != nil {
		t.Fatal(err)
	}
	ctrlr := w.s.nf.CloneSrcCtrlrName(testCluster, testCn, sp, selfTd)
	if _, err := w.client.BdevNvmeAttachController(w.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: ctrlr, Trtype: "TCP",
			Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4420",
			Subnqn: testNqn, Hostnqn: host,
			Multipath: tgt.NvmeMultipathMultipath}); err != nil {
		t.Fatal(err)
	}
	nsName := nsResName(testNqn, 1)
	_, v := ctaRead(t, w.harness)
	rdNamed(t, v, nsName)
	return w, req, ctrlr, nsName
}

// selfPathStepNamed fails the test unless verdict v names what as a step
// whose call failed or did not answer, a re-sent syncup's work.
func selfPathStepNamed(t *testing.T, v *pb.AgentReply, what string) {
	t.Helper()
	if v.GetCode() != common.ReplyCodeLeftover ||
		!strings.Contains(v.GetDetails(), "enumeration failed: "+what+": ") ||
		!strings.Contains(v.GetDetails(), "a re-sent syncup runs the step again") {
		t.Fatalf("the verdict %v, want %s named as a failed step", v, what)
	}
}

// TestHostSideHeldNamespaceAddIsDrivenAgain: a namespace add that a
// controller of this process holds (cnagent.md CN16) is driven again with
// no change of the request. A clone-source controller of another pool that
// reads the subsystem through the agent's own listener alone keeps the add
// waiting, a pending row whose wait a read tests on its probe (CN63): while
// the controller stays the read is clean; once that pool's pass detached
// it, which bumps this pool in no case, the read names the namespace, and
// the same request adds it. A call of the look that did not answer is a
// pending row the converge's verdict and every read's name, as a failed
// step's.
func TestHostSideHeldNamespaceAddIsDrivenAgain(t *testing.T) {
	t.Run("a controller of another pool goes", func(t *testing.T) {
		w, req, ctrlr, nsName := selfPathAddHeld(t, selfSp)
		r := ctaSyncup(t, w.harness, req)
		row := r.GetCntlrInfo().GetNsIdToNamespace()[testNs]
		if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), "outside that pool's pass") {
			t.Fatalf("the held add's row %v", row)
		}
		if sub, _ := w.client.GetSubsystem(w.ctx, testNqn); sub == nil ||
			len(sub.Namespaces) != 0 {
			t.Fatalf("the namespace was added beside the controller: %+v", sub)
		}
		_, v := ctaRead(t, w.harness)
		rdClean(t, v, "while the other pool's controller reads the subsystem")
		if err := w.client.BdevNvmeDetachController(w.ctx,
			tgt.BdevNvmeDetachControllerParams{Name: ctrlr}); err != nil {
			t.Fatal(err)
		}
		lcEventually(t, "the controller gone", func() bool {
			c, err := w.client.GetNvmeController(w.ctx, ctrlr)
			return err == nil && c == nil
		})
		_, v = ctaRead(t, w.harness)
		rdNamed(t, v, nsName)
		ctaSyncup(t, w.harness, req)
		if sub, _ := w.client.GetSubsystem(w.ctx, testNqn); sub == nil ||
			len(sub.Namespaces) != 1 {
			t.Fatalf("the re-send did not add the namespace: %+v", sub)
		}
		_, v = ctaRead(t, w.harness)
		rdClean(t, v, "once the namespace is added")
	})

	t.Run("a listing that did not answer", func(t *testing.T) {
		w, req, _, nsName := selfPathAddHeld(t, selfSp)
		w.fake.AddFault(tgtfake.Fault{
			Method: tgt.MethodNvmfSubsystemGetControllers,
			Match:  tgtfake.ParamIs("nqn", testNqn), Times: 1,
			Code: -int(syscall.EIO)})
		r := ctaSyncup(t, w.harness, req)
		row := r.GetCntlrInfo().GetNsIdToNamespace()[testNs]
		if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), "did not list") {
			t.Fatalf("premise: the add's row %v, want the listing's failure", row)
		}
		selfPathStepNamed(t, r.GetAgentReply(), nsName)
		for range 2 {
			_, v := ctaRead(t, w.harness)
			selfPathStepNamed(t, v, nsName)
		}
	})
}

// TestHostSideSelfPathListingNotAnsweredIsNoReader: a clone-source
// controller of the pass's own pool that reads the subsystem through the
// agent's own listener alone is detached before a namespace add only on a
// bdev listing read afresh (cloneSrcDetach); a listing that did not answer
// sends no detach and no add, and the namespace's row says that the
// listing did not answer, a failed step's pending row, never that the
// listing reads the controller.
func TestHostSideSelfPathListingNotAnsweredIsNoReader(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	host := h.s.nf.CloneSrcHostNqn(testCluster, testSp, selfCntlr)
	req := cntlrReq(1, 1, false)
	st := newCntlrState(req)
	if ready := clonesPass(h, req, st).hostSide(false); len(ready) != 1 {
		t.Fatal("premise: the namespace is not built")
	}
	if err := h.client.NvmfSubsystemAddHost(h.ctx, testNqn, host); err != nil {
		t.Fatal(err)
	}
	if err := h.client.NvmfSubsystemRemoveNs(h.ctx, testNqn, 1); err != nil {
		t.Fatal(err)
	}
	ctrlr := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, selfTd)
	if _, err := h.client.BdevNvmeAttachController(h.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: ctrlr, Trtype: "TCP",
			Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4420",
			Subnqn: testNqn, Hostnqn: host,
			Multipath: tgt.NvmeMultipathMultipath}); err != nil {
		t.Fatal(err)
	}
	p := clonesPass(h, req, st)
	// The detach's own look lists every bdev, with no name.
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetBdevs,
		Match: func(params json.RawMessage) bool {
			return !strings.Contains(string(params), `"name"`)
		}, Times: 1, Code: -int(syscall.EIO)})
	seq := clonesLastSeq(h.fake)
	p.hostSide(false)
	if got := selfPathCalls(h, seq, tgt.MethodBdevNvmeDetachController,
		tgt.MethodNvmfSubsystemAddNs); len(got) != 0 {
		t.Fatalf("the add sent %v with the bdevs not listed", got)
	}
	row := clonesRow(p, "ns", testNs)
	if row == nil || row.status != pb.ResStatus_RES_STATUS_PENDING ||
		!row.failed ||
		!strings.Contains(row.details, tgt.MethodBdevGetBdevs+" did not answer") ||
		strings.Contains(row.details, tgt.MethodBdevGetBdevs+" reads") {
		t.Fatalf("the add's row %+v, want a failed step's pending row that "+
			"names the listing that did not answer", row)
	}
	if c, _ := h.client.GetNvmeController(h.ctx, ctrlr); c == nil {
		t.Error("the controller went with the bdevs not listed")
	}
}
