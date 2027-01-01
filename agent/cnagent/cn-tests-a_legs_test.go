package cnagent

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Late legs: a primary whose data legs are not confirmed yet builds what the
// confirmed legs carry (the metadata mirror) and nothing over the slice: no
// concat, no store, no volume, the gate with no base, the group
// inaccessible, the legs PENDING. The re-send that relays the missing
// confirmations (an equal revision) builds the rest, and the term is served
// once the lease wait ends.
func TestCtaLateLegs(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	r := ctaSyncup(t, w.harness, fenceLegs(cntlrReq(2, term, true), 0x21, 0x22))
	info := r.GetCntlrInfo()
	ctaStatus(t, "md mirror", info.GetGrpIdToMirror()[testMdGrp],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	for _, id := range testLegs[testDataGrp] {
		ctaStatus(t, "late leg", legRow(info, id), pb.ResStatus_RES_STATUS_PENDING,
			pb.ResReason_RES_REASON_NONE)
	}
	if s := info.GetGrpIdToMirror()[testDataGrp].GetStatus(); s ==
		pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("data mirror %v with no leg attached",
			info.GetGrpIdToMirror()[testDataGrp])
	}
	muts := ctaMuts(w.harness)
	for _, m := range []string{tgt.MethodDnvConcatCreate,
		tgt.MethodBdevLvolCreateLvstore, tgt.MethodBdevLvolCreate,
		tgt.MethodDnvGateAttach} {
		if slices.Contains(muts, m) {
			t.Fatalf("%s over a slice whose data group does not run", m)
		}
	}
	if n := len(ctaCalls(t, w.harness, tgt.MethodBdevNvmeAttachController,
		nil)); n != 2 {
		t.Fatalf("%d legs attached", n)
	}
	if g := ctaGate(t, w.harness, n.gate); g.Base != nil {
		t.Fatalf("gate %+v", g)
	}
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "inaccessible" {
		t.Fatalf("ana %v", a)
	}
	if ss := ctaSs(info); ss.GetStatus() != pb.ResStatus_RES_STATUS_PENDING {
		t.Fatalf("subsystem %v while a slice is not up", ss)
	}

	r = ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	info = r.GetCntlrInfo()
	for _, id := range testLegs[testDataGrp] {
		ctaStatus(t, "leg", legRow(info, id), pb.ResStatus_RES_STATUS_OK,
			pb.ResReason_RES_REASON_NONE)
	}
	ctaStatus(t, "store", info.GetSliceIdToStore()[testSlice],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	ctaStatus(t, "lvol", info.GetTdIdToVolume()[testTd].GetSliceIdToLvol()[testSlice],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" {
		t.Fatalf("ana %v once served", a)
	}
}

// A repair's or a migration's new leg whose side is not provisioned yet
// holds back only itself: its row reads PROVISIONING, nothing attaches it,
// and the pool builds and serves over the legs of the groups' leg lists.
func TestCtaUnprovisionedNewLegDefersOnlyItself(t *testing.T) {
	const term = 5
	newLeg := func() *pb.Leg {
		l := mirrorsLeg(0x25)
		l.SideList[0].Provisioned = false
		return l
	}
	cases := []struct {
		name string
		set  func(req *pb.SyncupCntlrRequest)
	}{
		{"repair", func(req *pb.SyncupCntlrRequest) {
			mirrorsGrp(req, testDataGrp).RepName = "r1"
			req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
				GrpId: testDataGrp, SliceId: testSlice,
				NewLegList: []*pb.Leg{newLeg()}, BadLegIdList: []uint64{0x24}}}
		}},
		{"migration", func(req *pb.SyncupCntlrRequest) {
			req.NameToMigration = map[string]*pb.Migration{"m1": {MigrId: 0x71,
				SrcSideId: 0x24 + 0x100, DstSideId: 0x25 + 0x100,
				NewLeg: newLeg()}}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, term, 0x25)
			req := fenceAll(cntlrReq(2, term, true))
			c.set(req)
			r := ctaUp(t, w.harness, req)
			info := r.GetCntlrInfo()
			ctaStatus(t, "new leg", legRow(info, 0x25),
				pb.ResStatus_RES_STATUS_PROVISIONING, pb.ResReason_RES_REASON_NONE)
			if n := len(ctaCalls(t, w.harness, tgt.MethodBdevNvmeAttachController,
				map[string]any{"subnqn": legsNqn(0x25)})); n != 0 {
				t.Fatalf("%d attaches of a leg not provisioned", n)
			}
			for _, id := range []uint64{0x21, 0x22, 0x23, 0x24} {
				ctaStatus(t, "leg", legRow(info, id), pb.ResStatus_RES_STATUS_OK,
					pb.ResReason_RES_REASON_NONE)
			}
			if info.GetTermServed() != term {
				t.Fatalf("term served %d", info.GetTermServed())
			}
			if rp := info.GetRepIdToRepairInfo()[0x61]; rp.GetStarted() {
				t.Fatalf("repair info %v", rp)
			}
		})
	}
}

// The legs of a new term attach with that term's host NQN alone: the term
// step detaches the controllers of the old term's host before the build,
// and a disk node that does not admit the new host gives an error row and
// nothing built over the leg.
func TestCtaLegsAttachUnderTheTermsHostNqn(t *testing.T) {
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	w.admit(6)
	w.fake.ResetCalls()
	r := ctaUp(t, w.harness, fenceAll(cntlrReq(3, 6, true)))
	attaches := ctaCalls(t, w.harness, tgt.MethodBdevNvmeAttachController, nil)
	if len(attaches) != 4 {
		t.Fatalf("%d attaches at the new term", len(attaches))
	}
	firstAttach := ctaSeq(t, w.harness, tgt.MethodBdevNvmeAttachController, nil)
	for _, a := range attaches {
		if a["hostnqn"] != legsHost(6) {
			t.Fatalf("attach %v not under the term's host", a)
		}
	}
	for _, c := range w.fake.Calls() {
		if c.Method == tgt.MethodBdevNvmeDetachController && c.Seq > firstAttach {
			t.Fatal("a detach after the new term's attach")
		}
	}
	if n := len(ctaCalls(t, w.harness, tgt.MethodBdevNvmeDetachController,
		nil)); n != 4 {
		t.Fatalf("%d detaches of the old term's legs", n)
	}
	if r.GetCntlrInfo().GetTermServed() != 6 {
		t.Fatalf("term served %d", r.GetCntlrInfo().GetTermServed())
	}

	// Term 7: the disk node of leg 0x24 never admits the new host (its
	// confirmation is relayed all the same): the attach fails, and the
	// data mirror starts from 0x23 alone, its other leg out.
	for _, id := range []uint64{0x21, 0x22, 0x23} {
		if err := w.dc.NvmfSubsystemAddHost(w.ctx, legsNqn(id),
			legsHost(7)); err != nil {
			t.Fatal(err)
		}
	}
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, fenceAll(cntlrReq(4, 7, true)))
	ctaStatus(t, "leg not admitted", legRow(r.GetCntlrInfo(), 0x24),
		pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_NONE)
	for _, c := range ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart, nil) {
		for _, l := range c["legs"].([]any) {
			if l == legsBdev(0x24) {
				t.Fatalf("a start given a leg not attached: %v", c)
			}
		}
	}
}

// A controller of the leg's name whose path is another subsystem or another
// host is an error row and is left alone: not detached, and its namespace
// never given to the mirror, while the other legs serve.
func TestCtaLegOfAnotherHostIsLeftAlone(t *testing.T) {
	const term = 5
	w := ctaNew(t, term, 0x25)
	n := ctaNamesOf()
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	// Leg 0x24's controller goes, and a controller of its name attaches to
	// leg 0x25's subsystem.
	p := w.pass()
	if !p.detachCtrlr(p.legCtrl(0x24)) {
		t.Fatal("not detached")
	}
	if _, err := w.client.BdevNvmeAttachController(w.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: p.legCtrl(0x24),
			Trtype: "tcp", Adrfam: "ipv4", Traddr: "127.0.0.1", Trsvcid: "4421",
			Subnqn: legsNqn(0x25), Hostnqn: legsHost(term)}); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	ctaStatus(t, "foreign controller", legRow(r.GetCntlrInfo(), 0x24),
		pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_NONE)
	for _, m := range []string{tgt.MethodBdevNvmeDetachController,
		tgt.MethodDnvMirrorReaddLeg, tgt.MethodDnvMirrorAddLeg,
		tgt.MethodDnvMirrorReplaceLeg} {
		for _, c := range ctaCalls(t, w.harness, m, nil) {
			if c["name"] == p.legCtrl(0x24) || c["bdev"] == legsBdev(0x24) ||
				c["new_bdev"] == legsBdev(0x24) {
				t.Fatalf("%s on the foreign controller: %v", m, c)
			}
		}
	}
	ctaStatus(t, "the other legs serve", legRow(r.GetCntlrInfo(), 0x23),
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if g := ctaGate(t, w.harness, n.gate); g.State != "active" {
		t.Fatalf("gate %+v", g)
	}
}

// A leg whose controller bdev_nvme gave up (its disk node refused the
// reconnects past ctrlr_loss_timeout_sec) is attached again by the worker's
// re-send of the same request once its disk node answers, with no change of
// the pool: the cntlr's read dials the listener of the leg's side and, while
// the dial is refused, writes the row MISSING ("does not answer") and names
// nothing; once the dial answers, the read names the leg under the re-drive
// rule (ReplyCodeLeftover), and the re-send at the same revision attaches the
// leg and puts it back in its mirror, where it fills until healthy.
func TestCtaLostLegControllerIsAttachedAgain(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	ctrlr := w.pass().legCtrl(0x24)
	addr := "127.0.0.1:4421"
	w.dial.Set(addr, common.DialRefused)
	if err := w.dc.NvmfSubsystemRemoveHost(w.ctx,
		tgt.NvmfSubsystemRemoveHostParams{NQN: legsNqn(0x24),
			Host: legsHost(term)}); err != nil {
		t.Fatal(err)
	}
	if err := w.fake.LoseController(ctrlr); err != nil {
		t.Fatal(err)
	}
	w.dial.Reset()
	info, v := ctaRead(t, w.harness)
	if v.GetCode() != 0 {
		t.Fatalf("a read while the disk node does not answer: %v", v)
	}
	if r := legRow(info, 0x24); r.GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
		!strings.Contains(r.GetDetails(), "does not answer") {
		t.Fatalf("the lost leg's row %v", r)
	}
	if c := w.dial.Count(addr); c != 1 {
		t.Fatalf("%d dials of %s", c, addr)
	}

	w.dial.Set(addr, common.DialAnswers)
	if err := w.dc.NvmfSubsystemAddHost(w.ctx, legsNqn(0x24),
		legsHost(term)); err != nil {
		t.Fatal(err)
	}
	w.clock.advance(legDialFresh + time.Second)
	info, v = ctaRead(t, w.harness)
	rdNamed(t, v, "leg "+idKey(0x24))
	if r := legRow(info, 0x24); r.GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
		!strings.Contains(r.GetDetails(), "answers") ||
		strings.Contains(r.GetDetails(), "does not answer") {
		t.Fatalf("the lost leg's row %v once its disk node answers", r)
	}

	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req)
	if c := ctaCalls(t, w.harness, tgt.MethodBdevNvmeAttachController,
		map[string]any{"name": ctrlr, "hostnqn": legsHost(term)}); len(c) != 1 {
		t.Fatalf("attaches %v", c)
	}
	back := len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorReaddLeg,
		map[string]any{"bdev": legsBdev(0x24)})) +
		len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24)}))
	if back != 1 {
		t.Fatalf("the leg not put back: %v", ctaMuts(w.harness))
	}
	lcEventually(t, "leg 0x24 healthy", func() bool {
		_ = w.fake.FinishMirrorWork(n.data)
		s := mirrorsSlotOf(w.status(n.data), 0x24)
		return s != nil && s.State == tgt.LegHealthy
	})
	info, v = ctaRead(t, w.harness)
	if v.GetCode() != 0 {
		t.Fatalf("a read once the leg is back: %v", v)
	}
	ctaStatus(t, "leg back", legRow(info, 0x24), pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE)
}

// The leg step's work a mirror makes between converges brings a converge:
// the cntlr's read names it in its verdict (ReplyCodeLeftover), which
// brings the worker's re-send of the same request. A leg its mirror holds
// out (an IO error, the leg deadline, a fail) while it stays attached and
// reachable is re-added, and once healthy the read is clean again; a
// repair's new leg added beside an old leg that is out (no replace) fills
// to healthy, and the old leg's remove that ends the repair is done.
func TestCtaOutLegBringsAConverge(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	due := func(t *testing.T, w *legsWorld, leg uint64, text string) {
		t.Helper()
		_, v := ctaRead(t, w.harness)
		if v.GetCode() != common.ReplyCodeLeftover ||
			!strings.Contains(v.GetDetails(), "leg "+idKey(leg)) ||
			!strings.Contains(v.GetDetails(), text) {
			t.Fatalf("the read: %v, want leg %s: %q", v, idKey(leg), text)
		}
	}
	clean := func(t *testing.T, w *legsWorld, what string) {
		t.Helper()
		if _, v := ctaRead(t, w.harness); v.GetCode() != 0 {
			t.Fatalf("a read %s: %v", what, v)
		}
	}
	t.Run("an out leg re-added", func(t *testing.T) {
		w := ctaNew(t, term)
		req := fenceAll(cntlrReq(2, term, true))
		ctaUp(t, w.harness, req)
		clean(t, w, "before the fail")
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		due(t, w, 0x24, "re-adds it")
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req)
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorReaddLeg,
			map[string]any{"bdev": legsBdev(0x24)}); len(c) != 1 {
			t.Fatalf("re-adds %v", ctaMuts(w.harness))
		}
		lcEventually(t, "leg 0x24 healthy", func() bool {
			_ = w.fake.FinishMirrorWork(n.data)
			s := mirrorsSlotOf(w.status(n.data), 0x24)
			return s != nil && s.State == tgt.LegHealthy
		})
		clean(t, w, "once the leg is back")
	})
	t.Run("the old leg removed", func(t *testing.T) {
		w := ctaNew(t, term, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		req := fenceAll(cntlrReq(3, term, true))
		req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
		mirrorsGrp(req, testDataGrp).RepName = "r1"
		req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
			GrpId: testDataGrp, SliceId: testSlice,
			NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req)
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x25)}); len(c) != 1 {
			t.Fatalf("adds %v", ctaMuts(w.harness))
		}
		lcEventually(t, "leg 0x25 healthy", func() bool {
			_ = w.fake.FinishMirrorWork(n.data)
			s := mirrorsSlotOf(w.status(n.data), 0x25)
			return s != nil && s.State == tgt.LegHealthy
		})
		due(t, w, 0x25, "removes leg "+idKey(0x24))
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req)
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg,
			map[string]any{"name": n.data}); len(c) != 1 {
			t.Fatalf("removes %v", ctaMuts(w.harness))
		}
		if s := mirrorsSlotOf(w.status(n.data), 0x24); s != nil {
			t.Fatalf("the old leg keeps its slot: %+v", s)
		}
		clean(t, w, "once the old leg is removed")
	})
}

// A leg the level does not keep reads MISSING with RES_REASON_SP_LEVEL,
// whatever else holds it back: an unprovisioned new leg, an unconfirmed
// one; the operator's level outranks "it is coming". Nothing is attached.
func TestCtaSpLevelBeatsProvisioning(t *testing.T) {
	const term = 5
	w := ctaNew(t, term, 0x25)
	req := fenceLegs(cntlrReq(2, term, true), 0x21, 0x22)
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_SIDE
	l := mirrorsLeg(0x25)
	l.SideList[0].Provisioned = false
	mirrorsGrp(req, testDataGrp).RepName = "r1"
	req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
		GrpId: testDataGrp, SliceId: testSlice, NewLegList: []*pb.Leg{l},
		BadLegIdList: []uint64{0x24}}}
	r := ctaSyncup(t, w.harness, req)
	for _, id := range []uint64{0x21, 0x23, 0x25} {
		ctaStatus(t, "leg below the level", legRow(r.GetCntlrInfo(), id),
			pb.ResStatus_RES_STATUS_MISSING, pb.ResReason_RES_REASON_SP_LEVEL)
	}
	if c := ctaCalls(t, w.harness, tgt.MethodBdevNvmeAttachController,
		nil); len(c) != 0 {
		t.Fatalf("attaches at a level with no legs: %v", c)
	}
	ctaStatus(t, "subsystem", ctaSs(r.GetCntlrInfo()), pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE)
}

// ctaLoseLeg takes leg id's controller the way a disk node away past
// ctrlr_loss_timeout_sec does: its host removed on the disk node, then the
// controller's reconnects given up.
func ctaLoseLeg(t *testing.T, w *legsWorld, term, id uint64) {
	t.Helper()
	if err := w.dc.NvmfSubsystemRemoveHost(w.ctx,
		tgt.NvmfSubsystemRemoveHostParams{NQN: legsNqn(id),
			Host: legsHost(term)}); err != nil {
		t.Fatal(err)
	}
	if err := w.fake.LoseController(w.pass().legCtrl(id)); err != nil {
		t.Fatal(err)
	}
}

// One read dials each distinct listener once, whatever the number of legs
// with no controller behind it: two legs on one address and one on another
// make two dials.
func TestLegGoneDialsOncePerAddress(t *testing.T) {
	const term = 5
	w := ctaNew(t, term, tbLegs2...)
	ctaUp(t, w.harness, tbTwoSlices(2, term))
	for _, id := range []uint64{0x22, 0x24, 0x26} {
		ctaLoseLeg(t, w, term, id)
	}
	// The request held gives leg 0x26's side another listener.
	req := tbTwoSlices(2, term)
	for _, l := range legsOf(req) {
		if l.leg.GetLegId() == 0x26 {
			l.leg.GetSideList()[0].NvmeTrConf.TrAddr = "127.0.0.2"
		}
	}
	w.hold(req)
	w.dial.Reset()
	ctaRead(t, w.harness)
	calls := w.dial.Calls()
	if len(calls) != 2 || w.dial.Count("127.0.0.1:4421") != 1 ||
		w.dial.Count("127.0.0.2:4421") != 1 {
		t.Fatalf("dials %v, want one per address", calls)
	}
	for _, c := range calls {
		if c.Timeout != common.LegDialTimeoutMs*time.Millisecond {
			t.Fatalf("dial %v, want the bound %d ms", c, common.LegDialTimeoutMs)
		}
	}
}

// A read of a primary whose legs are all attached dials nothing.
func TestLegGoneNoDialWhenAttached(t *testing.T) {
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	w.dial.Reset()
	if _, v := ctaRead(t, w.harness); v.GetCode() != 0 {
		t.Fatalf("the read: %v", v)
	}
	if c := w.dial.Calls(); len(c) != 0 {
		t.Fatalf("dials %v of a primary with every leg attached", c)
	}
}

// A dial that times out names nothing: the row says the disk node does not
// answer, and the verdict is clean.
func TestLegGoneDialTimesOut(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	w.dial.SetDefault(common.DialTimesOut)
	ctaLoseLeg(t, w, term, 0x24)
	info, v := ctaRead(t, w.harness)
	if v.GetCode() != 0 {
		t.Fatalf("the read: %v", v)
	}
	if r := legRow(info, 0x24); r.GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
		!strings.Contains(r.GetDetails(), "does not answer at 127.0.0.1:4421") {
		t.Fatalf("the lost leg's row %v", r)
	}
}

// A leg whose last converge's attach failed keeps that row in a read, which
// names it as a failed step, and is not dialled.
func TestLegGoneKeepsAFailedAttachRow(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	ctaLoseLeg(t, w, term, 0x24)
	r := ctaSyncup(t, w.harness, req)
	if lr := legRow(r.GetCntlrInfo(), 0x24); lr.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || !strings.Contains(lr.GetDetails(), "attach: ") {
		t.Fatalf("the refused attach's row %v", lr)
	}
	w.dial.Reset()
	info, v := ctaRead(t, w.harness)
	if lr := legRow(info, 0x24); lr.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(lr.GetDetails(), "attach: ") {
		t.Fatalf("the read's row %v", lr)
	}
	if v.GetCode() != common.ReplyCodeLeftover ||
		!strings.Contains(v.GetDetails(), "a re-sent syncup runs the step again") ||
		strings.Contains(v.GetDetails(), "a new converge advances it") {
		t.Fatalf("the read: %v", v)
	}
	if c := w.dial.Calls(); len(c) != 0 {
		t.Fatalf("dials %v for a failed attach's row", c)
	}
}

// A converge that ran while the leg's controller still reconnected wrote the
// leg's row PENDING (out, unreachable); once the controller is given up, the
// read does not carry that row over: it names the leg when the dial
// answers.
func TestLegGoneAfterAPendingRowIsNamed(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	ctaUp(t, w.harness, req)
	if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
		t.Fatal(err)
	}
	if err := w.dc.NvmfSubsystemRemoveHost(w.ctx,
		tgt.NvmfSubsystemRemoveHostParams{NQN: legsNqn(0x24),
			Host: legsHost(term)}); err != nil {
		t.Fatal(err)
	}
	r := ctaSyncup(t, w.harness, req)
	ctaStatus(t, "the reconnecting leg", legRow(r.GetCntlrInfo(), 0x24),
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
	if err := w.fake.LoseController(w.pass().legCtrl(0x24)); err != nil {
		t.Fatal(err)
	}
	info, v := ctaRead(t, w.harness)
	rdNamed(t, v, "leg "+idKey(0x24))
	ctaStatus(t, "the lost leg", legRow(info, 0x24),
		pb.ResStatus_RES_STATUS_MISSING, pb.ResReason_RES_REASON_NONE)
}

// A leaving leg, a leg the lineage rule holds and the legs of a deposed
// primary are never dialled, whatever their controllers.
func TestLegGoneLeavingHeldAndDeposedAreNotDialled(t *testing.T) {
	const term = 5
	t.Run("leaving", func(t *testing.T) {
		w := ctaNew(t, term, 0x25)
		w.fake.HoldMirrorProgress(true)
		req := fenceAll(cntlrReq(2, term, true))
		req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
		mirrorsGrp(req, testDataGrp).RepName = "r1"
		req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
			GrpId: testDataGrp, SliceId: testSlice,
			NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
		ctaUp(t, w.harness, req)
		req.NameToRepair["r1"].TryToAbort = true
		w.hold(req)
		ctaLoseLeg(t, w, term, 0x25)
		w.dial.Reset()
		info, _ := ctaRead(t, w.harness)
		if c := w.dial.Calls(); len(c) != 0 {
			t.Fatalf("dials %v of a leaving leg", c)
		}
		if lr := legRow(info, 0x25); strings.Contains(lr.GetDetails(), "answer") {
			t.Fatalf("the leaving leg's row %v", lr)
		}
	})
	t.Run("held", func(t *testing.T) {
		w := ctaNew(t, term)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		w.held().held[0x24] = &pb.CntlrInfo_HeldLeg{LegId: 0x24,
			GrpId: testDataGrp, ForcedTerm: 6, ForcedGeneration: 1}
		ctaLoseLeg(t, w, term, 0x24)
		w.dial.Reset()
		info, _ := ctaRead(t, w.harness)
		if c := w.dial.Calls(); len(c) != 0 {
			t.Fatalf("dials %v of a held leg", c)
		}
		ctaStatus(t, "the held leg", legRow(info, 0x24),
			pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_LINEAGE_HELD)
	})
	t.Run("deposed", func(t *testing.T) {
		w := ctaNew(t, term)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		if err := w.fake.LoseMirrorLease(
			common.NewNameFmt("").LeaseGroupName(testCluster, testSp),
			term); err != nil {
			t.Fatal(err)
		}
		w.runFenceRound()
		if w.held().deposed != term {
			t.Fatalf("not deposed: %d", w.held().deposed)
		}
		w.dial.Reset()
		ctaRead(t, w.harness)
		if c := w.dial.Calls(); len(c) != 0 {
			t.Fatalf("dials %v of a deposed primary", c)
		}
	})
}

// A repair's new leg (joining) whose controller is given up is named once
// its disk node answers, as a member is: nothing else brings the converge
// that attaches it, and its copy would never go on.
func TestLegGoneJoiningLegIsNamed(t *testing.T) {
	const term = 5
	w := ctaNew(t, term, 0x25)
	w.fake.HoldMirrorProgress(true)
	req := fenceAll(cntlrReq(2, term, true))
	req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
	mirrorsGrp(req, testDataGrp).RepName = "r1"
	req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
		GrpId: testDataGrp, SliceId: testSlice,
		NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
	ctaUp(t, w.harness, req)
	ctaLoseLeg(t, w, term, 0x25)
	info, v := ctaRead(t, w.harness)
	rdNamed(t, v, "leg "+idKey(0x25))
	if lr := legRow(info, 0x25); lr.GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
		!strings.Contains(lr.GetDetails(), "answers at 127.0.0.1:4421") {
		t.Fatalf("the joining leg's row %v", lr)
	}
}
