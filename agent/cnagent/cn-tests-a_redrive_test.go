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
)

// The re-drive rule (cnagent.md CN63) through the agent's RPC entry points:
// a cntlr's read names what a converge sent now advances — a wanted object
// the node does not list though the last converge reported it OK, and a wait
// the last converge left once the read sees its condition cleared — and
// never a wait that is still blocked. Each test brings a cntlr up, makes the
// state by a direct call of the fake, reads, and sends the same request at
// the same revision again, as the worker does on a read that is not clean.

// rdNamed fails the test unless the read's verdict names what under the
// re-drive rule (errRedrive).
func rdNamed(t *testing.T, v *pb.AgentReply, what string) {
	t.Helper()
	if v.GetCode() != common.ReplyCodeLeftover ||
		!strings.Contains(v.GetDetails(), "enumeration failed: "+what+": ") ||
		!strings.Contains(v.GetDetails(), "a new converge advances it") {
		t.Fatalf("the read: %v, want %s named under the re-drive rule", v, what)
	}
}

// rdClean fails the test unless the read's verdict is clean.
func rdClean(t *testing.T, v *pb.AgentReply, what string) {
	t.Helper()
	if v.GetCode() != 0 {
		t.Fatalf("a read %s: %v, want a clean one", what, v)
	}
}

// rdReadOf is the background read of the cntlr key, as a check round starts
// it.
func rdReadOf(t *testing.T, h *harness, key string) *pb.AgentReply {
	t.Helper()
	st := h.s.getCntlr(key)
	if st == nil {
		t.Fatalf("the agent holds no cntlr %s", key)
	}
	h.s.locks.Node().RLock()
	defer h.s.locks.Node().RUnlock()
	lock := h.s.locks.Obj(key)
	lock.Lock()
	defer lock.Unlock()
	_, verdict := h.s.readCntlr(h.s.passCtx(h.ctx), key, st)
	return verdict.Reply()
}

// The host side's objects, each removed behind a serving primary: the
// subsystem (its namespace goes with it), the namespace, the gate (its
// namespace first), the agent's listener, an allowed host. Each read names
// what is gone, the re-send at the same revision builds it again, and the
// next read is clean.
func TestRedriveGoneHostSide(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	host := req.NqnToSubsystem[testNqn].AllowedHosts[0]
	ctaUp(t, w.harness, req)
	_, v := ctaRead(t, w.harness)
	rdClean(t, v, "of a serving primary")
	nsName := nsResName(testNqn, 1)
	cases := []struct {
		name   string
		remove func() error
		named  []string
	}{
		{"the subsystem", func() error {
			return w.client.NvmfDeleteSubsystem(w.ctx, testNqn)
		}, []string{testNqn, nsName}},
		{"the namespace", func() error {
			return w.client.NvmfSubsystemRemoveNs(w.ctx, testNqn, 1)
		}, []string{nsName}},
		{"the gate", func() error {
			if err := w.client.NvmfSubsystemRemoveNs(w.ctx, testNqn, 1); err != nil {
				return err
			}
			return w.client.DnvGateDelete(w.ctx, n.gate)
		}, []string{nsName, n.gate}},
		{"the listener", func() error {
			return w.client.NvmfSubsystemRemoveListener(w.ctx, testNqn,
				tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4",
					Traddr: "127.0.0.1", Trsvcid: "4420"})
		}, []string{testNqn + " listener"}},
		{"an allowed host", func() error {
			return w.client.NvmfSubsystemRemoveHost(w.ctx,
				tgt.NvmfSubsystemRemoveHostParams{NQN: testNqn, Host: host})
		}, []string{testNqn + " hosts"}},
	}
	for _, c := range cases {
		if err := c.remove(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, v := ctaRead(t, w.harness)
		for _, what := range c.named {
			rdNamed(t, v, what)
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req)
		if len(ctaMuts(w.harness)) == 0 {
			t.Fatalf("%s: the re-send built nothing", c.name)
		}
		_, v = ctaRead(t, w.harness)
		rdClean(t, v, "once "+c.name+" is built again")
		if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != anaOptimized {
			t.Fatalf("%s: ana %v once built again", c.name, a)
		}
	}
	sub, err := w.client.GetSubsystem(w.ctx, testNqn)
	if err != nil || sub == nil || !slices.ContainsFunc(sub.Hosts,
		func(h tgt.NvmfHost) bool { return h.NQN == host }) {
		t.Fatalf("subsystem %+v (%v) once its host is added again", sub, err)
	}
}

// A transfer's subsystem of a serving primary, its agent's listener and then
// a clone-source host removed behind the agent: each read names what is
// gone, the re-send at the same revision puts it back, and the next read is
// clean.
func TestRedriveGoneTransferHostSide(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	hostA := w.s.nf.CloneSrcHostNqn(testCluster, 0x55, 0x56)
	req := tbXferReq(tbPrimary(2, 5), hostA)
	w.sync(req)
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	w.sync(req)
	_, v := w.read()
	rdClean(t, v, "of a serving primary with a transfer")
	nqn, _ := clonesXferNames(w.harness)
	cases := []struct {
		name   string
		remove func() error
		named  string
	}{
		{"the listener", func() error {
			return w.client.NvmfSubsystemRemoveListener(w.ctx, nqn,
				tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4",
					Traddr: "127.0.0.1", Trsvcid: "4420"})
		}, nqn + " listener"},
		{"a clone-source host", func() error {
			return w.client.NvmfSubsystemRemoveHost(w.ctx,
				tgt.NvmfSubsystemRemoveHostParams{NQN: nqn, Host: hostA})
		}, nqn + " hosts"},
	}
	for _, c := range cases {
		if err := c.remove(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, v := w.read()
		rdNamed(t, v, c.named)
		w.fake.ResetCalls()
		w.sync(req)
		if len(w.mutations()) == 0 {
			t.Fatalf("%s: the re-send built nothing", c.name)
		}
		_, v = w.read()
		rdClean(t, v, "once "+c.name+" is back")
	}
	if hosts, _, _ := w.xferState(); !slices.Equal(hosts,
		tbSorted(clonesHost, hostA)) {
		t.Fatalf("transfer hosts %v once put back", hosts)
	}
}

// The stack above the legs, removed behind a serving primary: the store
// unloaded and the concat deleted below it (the gate released by hand
// first, as an operator's tool would), then, in a pool of two slices, the
// stripe. The read names each, the re-send builds it again, and the next
// read is clean; a volume's lvol whose store is not loaded is not named, it
// follows its store.
func TestRedriveGoneStack(t *testing.T) {
	t.Run("the store and the concat", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5})
		w.bringUp(2, 5)
		req := tbPrimary(2, 5)
		_, v := w.read()
		rdClean(t, v, "of a serving primary")
		n := w.names()
		w.releaseByHand(n.gate)
		if err := w.client.BdevLvolUnloadLvstore(w.ctx,
			tgt.BdevLvolUnloadLvstoreParams{LvsName: n.store}); err != nil {
			t.Fatal(err)
		}
		if err := w.client.DnvConcatDelete(w.ctx, n.concat); err != nil {
			t.Fatal(err)
		}
		_, v = w.read()
		rdNamed(t, v, n.store)
		rdNamed(t, v, n.concat)
		if strings.Contains(v.GetDetails(), n.lvol) {
			t.Fatalf("the read names the lvol of a store not loaded: %v", v)
		}
		w.fake.ResetCalls()
		w.sync(req, 0, 4)
		_, v = w.read()
		rdClean(t, v, "once the store and the concat are back")
		if g := lcGate(w.harness); g.State != tgt.GateActive || g.Base == nil {
			t.Fatalf("gate %+v once the store is back", g)
		}
	})
	t.Run("the stripe", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5}, tbLegs2...)
		w.sync(tbTwoSlices(2, 5))
		w.clock.advance(tbLeaseWait())
		w.waitServed(5)
		req := tbTwoSlices(2, 5)
		_, v := w.read()
		rdClean(t, v, "of a serving primary over two slices")
		stripe := w.s.nf.StripeName(testCluster, testCn, testSp, testTd)
		w.releaseByHand(w.names().gate)
		if err := w.client.DnvStripeDelete(w.ctx, stripe); err != nil {
			t.Fatal(err)
		}
		_, v = w.read()
		rdNamed(t, v, stripe)
		w.fake.ResetCalls()
		w.sync(req, 0, 4)
		if len(w.calls(tgt.MethodDnvStripeCreate)) != 1 {
			t.Fatalf("the re-send: %v", w.mutations())
		}
		_, v = w.read()
		rdClean(t, v, "once the stripe is back")
	})
}

// Two cntlrs of the node name one host-facing NQN. The one that built it
// alone (its row OK then) is not the builder once the subsystem is away: the
// first by (sp, cntlr) builds it then. Its read is clean while the subsystem
// is away. Neither cntlr names it: the builder's last row, written while the
// other's subsystem stood, is not OK.
func TestRedriveGoneIsNotNamedByAnotherCntlr(t *testing.T) {
	h := ctaHarness(t)
	a := cntlrReq(2, 5, false)
	b := cntlrReq(2, 5, false)
	b.CntlrPointer = testPtr(testSp+1, testCntlr+1)
	ssB := b.NqnToSubsystem[testNqn]
	ssB.SsId = 0x99
	ssB.Serial = common.NvmeSerial(0x99)
	ssB.NsList[0].NsId = 0x98
	ssB.NsList[0].NsIdx = 2
	ssB.NsList[0].DevUuid = "7c8f3d2b-4a5e-4f6b-9cad-1e2f3a4b5c6d"
	ssB.NsList[0].DevNguid = "7c8f3d2b4a5e4f6b9cad1e2f3a4b5c6d"
	keyB := cntlrKey(testCluster, testCn, testSp+1, testCntlr+1)
	h.syncupCn(cnReq(1, b.CntlrPointer))
	rb := h.syncupCntlr(b)
	ctaStatus(t, "b alone", rb.GetCntlrInfo().GetSsIdToSubsystem()[0x99],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	h.syncupCn(cnReq(2, a.CntlrPointer, b.CntlrPointer))
	h.syncupCntlr(a)
	if err := h.client.NvmfDeleteSubsystem(h.ctx, testNqn); err != nil {
		t.Fatal(err)
	}
	rdClean(t, rdReadOf(t, h, keyB), "of the cntlr that does not build the NQN")
}

// After a restart of dnv_tgt the primary's term is lost: its read names no
// stack object under the rule, since a lost term builds no stack again.
func TestRedriveNothingOnALostTerm(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	if err := w.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	_, v := ctaRead(t, w.harness)
	for _, what := range []string{n.md, n.data, n.concat, n.store} {
		if strings.Contains(v.GetDetails(), "enumeration failed: "+what+": ") {
			t.Fatalf("the lost primary's read names %s: %v", what, v)
		}
	}
	if strings.Contains(v.GetDetails(), "leg ") {
		t.Fatalf("the lost primary's read names a leg: %v", v)
	}
}

// rdBusyGate puts gate in a transition: an IO stays in flight below it and
// a suspend (the longest deadline, action) waits for it, in a goroutine of
// its own, until it returns. The returned func lets the IO end and waits for
// the suspend's answer.
func rdBusyGate(t *testing.T, h *harness, gate, action string) func() {
	t.Helper()
	if err := h.fake.SetGateInFlight(gate, 1); err != nil {
		t.Fatal(err)
	}
	params := tgt.DnvGateSuspendParams{Name: gate,
		DeadlineMs: common.MaxGateSuspendMs, Action: action}
	if action == tgt.GateActionFail {
		params.NvmeSct, params.NvmeSc = tgt.Ptr(uint32(anaSct)),
			tgt.Ptr(uint32(anaSc))
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.client.DnvGateSuspend(h.ctx, params)
		done <- err
	}()
	lcEventually(t, "gate "+gate+" suspending", func() bool {
		select {
		case err := <-done:
			t.Fatalf("the suspend of %s answered at once: %v", gate, err)
		default:
		}
		g, err := h.client.GetGate(h.ctx, gate)
		return err == nil && g != nil && g.State == tgt.GateSuspending
	})
	ended := false
	end := func() {
		t.Helper()
		if ended {
			return
		}
		ended = true
		if err := h.fake.SetGateInFlight(gate, 0); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("the suspend of %s: %v", gate, err)
		}
	}
	t.Cleanup(func() {
		if !ended {
			_ = h.fake.SetGateInFlight(gate, 0)
			<-done
		}
	})
	return end
}

// rdFailAll sets gate's mode fail_all by hand, as the agent sets it.
func rdFailAll(t *testing.T, h *harness, gate string) {
	t.Helper()
	if err := h.client.DnvGateSetMode(h.ctx, tgt.DnvGateSetModeParams{
		Name: gate, Mode: tgt.GateModeFailAll,
		NvmeSct: tgt.Ptr(uint32(anaSct)), NvmeSc: tgt.Ptr(uint32(anaSc))}); err != nil {
		t.Fatal(err)
	}
}

// rdCleanReads fails the test unless each of n reads is clean.
func rdCleanReads(t *testing.T, read func() *pb.AgentReply, n int, what string) {
	t.Helper()
	for i := range n {
		if v := read(); v.GetCode() != 0 {
			t.Fatalf("read %d %s: %v, want a clean one", i+1, what, v)
		}
	}
}

// A snapshot take that waits is named once its condition clears, never
// before: (i) a gate of the origin in a transition holds the take back;
// once it ends, the read names the snapshot volume and the re-send takes
// it. (ii) A refused lvol snapshot calls the take off: no read names it
// within snapRetry, the first after it does, and the re-send takes it.
// (iii) An origin not created, a suspect store, and a suspect store that
// holds a torn piece of the volume are never named, however far the clock
// moves.
func TestRedriveSnapshotTake(t *testing.T) {
	snap := "snapshot volume " + idKey(tbSnapTd)
	taken := func(w *tbWorld) int { return len(w.calls(tgt.MethodBdevLvolSnapshot)) }
	t.Run("a gate of the origin in a transition", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5})
		w.bringUp(2, 5)
		end := rdBusyGate(t, w.harness, w.names().gate, tgt.GateActionFail)
		w.fake.ResetCalls()
		r := w.sync(tbSnapReq(3, 5, false))
		if taken(w) != 0 {
			t.Fatal("a take while a gate of the origin is suspending")
		}
		ctaStatus(t, "the snapshot volume's lvol",
			tbLvolRow(r.GetCntlrInfo(), tbSnapTd, testSlice),
			pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
		read := func() *pb.AgentReply { _, v := w.read(); return v }
		rdCleanReads(t, read, 3, "while the take waits")
		end()
		rdNamed(t, read(), snap)
		w.fake.ResetCalls()
		w.sync(tbSnapReq(3, 5, false), 0, 4)
		if taken(w) != 1 {
			t.Fatalf("the re-send: %v", w.mutations())
		}
	})
	t.Run("a refused try", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5})
		w.bringUp(2, 5)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSnapshot,
			Times: 1, Code: -int(syscall.EBUSY)})
		w.sync(tbSnapReq(3, 5, false), 0, 4)
		read := func() *pb.AgentReply { _, v := w.read(); return v }
		rdCleanReads(t, read, 3, "within snapRetry")
		w.clock.advance(snapRetry + time.Second)
		rdNamed(t, read(), snap)
		w.fake.ResetCalls()
		w.sync(tbSnapReq(3, 5, false), 0, 4)
		if taken(w) != 1 {
			t.Fatalf("the re-send: %v", w.mutations())
		}
	})
	t.Run("never named", func(t *testing.T) {
		never := func(t *testing.T, w *tbWorld, req *pb.SyncupCntlrRequest) {
			t.Helper()
			read := func() *pb.AgentReply { _, v := w.read(); return v }
			for range 3 {
				if v := read(); strings.Contains(v.GetDetails(), snap) {
					t.Fatalf("the read names the take: %v", v)
				}
				w.clock.advance(snapRetry + time.Second)
			}
			w.sync(req, 0, 4)
			for range 2 {
				w.clock.advance(snapRetry + time.Second)
				if v := read(); strings.Contains(v.GetDetails(), snap) {
					t.Fatalf("the read names the take after a re-send: %v", v)
				}
			}
		}
		t.Run("an origin not created", func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			req := tbSnapReq(3, 5, false)
			req.TdList[0].Created = false
			w.sync(req, 0, 4)
			never(t, w, req)
		})
		t.Run("a suspect store", func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSnapshot,
				Code: -int(syscall.EIO)})
			req := tbSnapReq(3, 5, false)
			w.sync(req, 0, 4)
			never(t, w, req)
		})
		t.Run("a suspect store with a torn piece", func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolClone,
				Code: -int(syscall.EIO)})
			req := tbSnapReq(3, 5, false)
			w.sync(req, 0, 4)
			hidden := w.s.nf.SnapshotAlias(testCluster, testSp, testSlice,
				tbSnapTd)
			if lv, err := w.probe().Lvols(w.names().store); err != nil ||
				lv[hidden] == nil {
				t.Fatalf("no torn piece left: %v", err)
			}
			never(t, w, req)
		})
	})
}

// A host's removal waits while a gate of its subsystem holds IO: its row
// reads PENDING, the host stays, and reads are clean; once the gate is idle
// the read names the subsystem, and the re-send removes the host.
func TestRedriveHostRemovalBehindABusyGate(t *testing.T) {
	const term = 5
	const other = "nqn.2026-12.io.test:other"
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	req.NqnToSubsystem[testNqn].AllowedHosts = append(
		req.NqnToSubsystem[testNqn].AllowedHosts, other)
	ctaUp(t, w.harness, req)
	// The gate fails new IO (fail_all), so that it is idle once the IO in
	// flight drains.
	rdFailAll(t, w.harness, n.gate)
	end := rdBusyGate(t, w.harness, n.gate, tgt.GateActionResume)
	req = fenceAll(cntlrReq(3, term, true))
	r := ctaSyncup(t, w.harness, req)
	if s := ctaSs(r.GetCntlrInfo()); s.GetStatus() != pb.ResStatus_RES_STATUS_PENDING {
		t.Fatalf("subsystem %v while its removal waits", s)
	}
	hasOther := func() bool {
		subs, err := w.client.NvmfGetSubsystems(w.ctx, testNqn)
		if err != nil || len(subs) != 1 {
			t.Fatal(subs, err)
		}
		for _, h := range subs[0].Hosts {
			if h.NQN == other {
				return true
			}
		}
		return false
	}
	if !hasOther() {
		t.Fatal("the host removed behind a busy gate")
	}
	read := func() *pb.AgentReply { _, v := ctaRead(t, w.harness); return v }
	rdCleanReads(t, read, 3, "while the gate holds IO")
	end()
	rdNamed(t, read(), testNqn)
	ctaSyncup(t, w.harness, req)
	if hasOther() {
		t.Fatal("the re-send kept the host")
	}
}

// A gate in a transition: the gate step leaves its row PENDING and reads
// are clean; once the transition ends, the read names the gate, and the
// re-send resumes it.
func TestRedriveGateTransition(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	end := rdBusyGate(t, w.harness, n.gate, tgt.GateActionResume)
	r := ctaSyncup(t, w.harness, req)
	ctaStatus(t, "gate", r.GetCntlrInfo().GetNsIdToGate()[testNs],
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
	read := func() *pb.AgentReply { _, v := ctaRead(t, w.harness); return v }
	rdCleanReads(t, read, 3, "while the gate is suspending")
	end()
	rdNamed(t, read(), n.gate)
	ctaSyncup(t, w.harness, req)
	if g := ctaGate(t, w.harness, n.gate); g.State != tgt.GateActive {
		t.Fatalf("gate %+v after the re-send", g)
	}
	rdCleanReads(t, read, 1, "once the gate is active")
}

// A park's drain that waits on a gate in a transition: reads are clean;
// once the transition ends, the read names the gate, and the re-send
// drains it.
func TestRedriveParkDrain(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	rdFailAll(t, w.harness, n.gate)
	end := rdBusyGate(t, w.harness, n.gate, tgt.GateActionResume)
	req := fenceAll(cntlrReq(3, term, true))
	req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	ctaSyncup(t, w.harness, req)
	if w.held().drained[testNs] != 0 {
		t.Fatal("drained while the gate is suspending")
	}
	read := func() *pb.AgentReply { _, v := ctaRead(t, w.harness); return v }
	rdCleanReads(t, read, 3, "while the drain waits")
	end()
	rdNamed(t, read(), n.gate)
	ctaSyncup(t, w.harness, req)
	if w.held().drained[testNs] != 3 {
		t.Fatalf("drained %v after the re-send", w.held().drained)
	}
	rdCleanReads(t, read, 1, "once parked and drained")
}

// A stripe listed in a state other than online is not adopted and its row
// reads PENDING: reads are clean; once it lists online, the read names it
// and the re-send adopts it.
func TestRedriveStripeNotOnline(t *testing.T) {
	w := newTbWorld(t, []uint64{5}, tbLegs2...)
	w.sync(tbTwoSlices(2, 5))
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	req := tbTwoSlices(2, 5)
	stripe := w.s.nf.StripeName(testCluster, testCn, testSp, testTd)
	if err := w.fake.SetStripeDeleting(stripe, true); err != nil {
		t.Fatal(err)
	}
	r := w.sync(req, 0, 4)
	ctaStatus(t, "stripe", r.GetCntlrInfo().GetTdIdToVolume()[testTd].GetStripeInfo(),
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
	read := func() *pb.AgentReply { _, v := w.read(); return v }
	rdCleanReads(t, read, 3, "while the stripe is deleting")
	if err := w.fake.SetStripeDeleting(stripe, false); err != nil {
		t.Fatal(err)
	}
	rdNamed(t, read(), stripe)
	r = w.sync(req, 0, 4)
	ctaStatus(t, "stripe", r.GetCntlrInfo().GetTdIdToVolume()[testTd].GetStripeInfo(),
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	rdCleanReads(t, read, 1, "once the stripe is adopted")
}

// A mirror listed in another state (stopping) is left PENDING and reads are
// clean; once it runs at the request's term again, the read names it and
// the re-send takes it up.
func TestRedriveMirrorOtherState(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	if err := w.fake.SetMirrorListedState(n.data, tgt.MirrorStopping); err != nil {
		t.Fatal(err)
	}
	r := ctaSyncup(t, w.harness, req)
	ctaStatus(t, "mirror", r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp],
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
	read := func() *pb.AgentReply { _, v := ctaRead(t, w.harness); return v }
	rdCleanReads(t, read, 3, "while the mirror is listed stopping")
	if err := w.fake.SetMirrorListedState(n.data, ""); err != nil {
		t.Fatal(err)
	}
	rdNamed(t, read(), n.data)
	r = ctaSyncup(t, w.harness, req)
	ctaStatus(t, "mirror", r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	rdCleanReads(t, read, 1, "once the mirror runs")
}

// A leg whose controller is listed but whose namespace bdev is not (its
// disk node took the namespace away) is PENDING and reads do not name it;
// once the namespace is back the read names the leg, and the re-send puts
// it back in its mirror.
func TestRedriveLegBdevLate(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	ctrlr := w.pass().legCtrl(0x24)
	if err := w.dc.NvmfSubsystemRemoveNs(w.ctx, legsNqn(0x24), 1); err != nil {
		t.Fatal(err)
	}
	lcEventually(t, "the leg's namespace bdev gone", func() bool {
		b, err := w.client.BdevGetBdevs(w.ctx, legsBdev(0x24))
		return err != nil || len(b) == 0
	})
	r := ctaSyncup(t, w.harness, req)
	ctaStatus(t, "leg", legRow(r.GetCntlrInfo(), 0x24),
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
	read := func() *pb.AgentReply { _, v := ctaRead(t, w.harness); return v }
	for range 3 {
		if v := read(); strings.Contains(v.GetDetails(), ctrlr+": ") ||
			strings.Contains(v.GetDetails(), "leg "+idKey(0x24)) {
			t.Fatalf("a read names the leg with no namespace bdev: %v", v)
		}
	}
	if _, err := w.dc.NvmfSubsystemAddNs(w.ctx, tgt.NvmfSubsystemAddNsParams{
		NQN: legsNqn(0x24), Namespace: tgt.NvmfNamespaceParams{
			BdevName: "dk" + idKey(0x24), Nsid: 1}}); err != nil {
		t.Fatal(err)
	}
	lcEventually(t, "the leg's namespace bdev back", func() bool {
		b, err := w.client.BdevGetBdevs(w.ctx, legsBdev(0x24))
		return err == nil && len(b) == 1
	})
	rdNamed(t, read(), ctrlr)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req)
	back := len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorReaddLeg,
		map[string]any{"bdev": legsBdev(0x24)})) +
		len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24)}))
	if back != 1 {
		t.Fatalf("the leg not put back: %v", ctaMuts(w.harness))
	}
}

// A wait that never clears costs nothing: ten reads of a cntlr whose gate
// stays in a transition are ten clean ones.
func TestRedriveBlockedWaitCostsNothing(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	rdBusyGate(t, w.harness, n.gate, tgt.GateActionResume)
	ctaSyncup(t, w.harness, req)
	read := func() *pb.AgentReply { _, v := ctaRead(t, w.harness); return v }
	rdCleanReads(t, read, 10, "of a wait that stays blocked")
}

// A converge that follows a named row and fails writes a failed step's
// row: the next reads name it as a failed step, not under the re-drive
// rule.
func TestRedriveFailedConvergeIsNamedAsAFailedStep(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	if err := w.client.NvmfDeleteSubsystem(w.ctx, testNqn); err != nil {
		t.Fatal(err)
	}
	_, v := ctaRead(t, w.harness)
	rdNamed(t, v, testNqn)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfCreateSubsystem,
		Code: -int(syscall.EIO)})
	ctaSyncup(t, w.harness, req)
	for range 3 {
		_, v := ctaRead(t, w.harness)
		if v.GetCode() != common.ReplyCodeLeftover ||
			!strings.Contains(v.GetDetails(), "enumeration failed: "+testNqn+": create: ") ||
			!strings.Contains(v.GetDetails(), "a re-sent syncup runs the step again") ||
			strings.Contains(v.GetDetails(), "a new converge advances it") {
			t.Fatalf("the read after a failed converge: %v", v)
		}
	}
}

// A read that names under the rule changes nothing on the node and reads
// no more than the probe's listings: with a wait cleared and an object
// gone, the fake records no mutating call and no method beyond the
// listings between the read's start and its end.
func TestRedriveReadChangesNothing(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	end := rdBusyGate(t, w.harness, n.gate, tgt.GateActionResume)
	ctaSyncup(t, w.harness, req)
	end()
	if err := w.client.NvmfSubsystemRemoveListener(w.ctx, testNqn,
		tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4", Traddr: "127.0.0.1",
			Trsvcid: "4420"}); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	_, v := ctaRead(t, w.harness)
	rdNamed(t, v, n.gate)
	rdNamed(t, v, testNqn+" listener")
	if m := ctaMuts(w.harness); len(m) != 0 {
		t.Fatalf("a read made mutating calls: %v", m)
	}
	listings := []string{tgt.MethodDnvTgtGetInfo, tgt.MethodBdevGetBdevs,
		tgt.MethodBdevNvmeGetControllers, tgt.MethodDnvMirrorGet,
		tgt.MethodDnvConcatGet, tgt.MethodBdevLvolGetLvstores,
		tgt.MethodDnvGateGet, tgt.MethodNvmfGetSubsystems,
		tgt.MethodDnvStripeGet, tgt.MethodDnvStripeViewGet,
		tgt.MethodBdevLvolGetLvols, tgt.MethodNvmfSubsystemGetListeners}
	for _, c := range w.fake.Calls() {
		if !slices.Contains(listings, c.Method) {
			t.Fatalf("a read called %s %s", c.Method, c.Params)
		}
	}
}
