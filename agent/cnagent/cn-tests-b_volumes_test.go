package cnagent

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Step 11 through the agent's RPC entry points: a created volume must be
// listed (VOLUME_LOST), an uncreated one adopts only what this agent's own
// create leaves (VOLUME_NOT_ADOPTED), a volume over several slices is a
// stripe of its lvols in slice-index order, and a dropped volume goes at
// once.

// The second slice the tests add, its groups and legs.
const (
	tbSlice2   = 0x20
	tbMdGrp2   = 0x13
	tbDataGrp2 = 0x14
	// tbTd2 is a second volume.
	tbTd2 = 0x45
	tbNs2 = 0x52
)

// tbLegs2 are the second slice's legs, exported by the DN as extra legs.
var tbLegs2 = []uint64{0x25, 0x26, 0x27, 0x28}

// tbFenceAll confirms every leg the request names (legsOf) at its term for
// the cntlr's host NQN of the term.
func tbFenceAll(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	req.LegIdToFence = map[uint64]*pb.Fence{}
	for _, l := range legsOf(req) {
		req.LegIdToFence[l.leg.GetLegId()] = &pb.Fence{Term: req.GetTerm(),
			HostNqn: tbHostNqn(req.GetTerm())}
	}
	return req
}

// tbTwoSlices is the harness request of a primary with a second slice (slice
// index 1) of its own groups and legs, every leg confirmed.
func tbTwoSlices(rev, term uint64) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, true)
	first := sliceOf(req, testSlice)
	leg := func(id uint64) *pb.Leg {
		side := first.GetMetaGrpList()[0].GetLegList()[0].GetSideList()[0]
		return &pb.Leg{LegId: id, SideList: []*pb.Side{{SideId: id + 0x100,
			DnId: side.GetDnId(), Provisioned: true,
			NvmeTrConf: side.GetNvmeTrConf()}}}
	}
	req.IdToSlice[idKey(tbSlice2)] = &pb.Slice{SliceIdx: 1,
		MetaGrpList: []*pb.Group{{GrpId: tbMdGrp2, DataSize: 16 << 20,
			LegList: []*pb.Leg{leg(tbLegs2[0]), leg(tbLegs2[1])}}},
		DataGrpList: []*pb.Group{{GrpId: tbDataGrp2, DataSize: 64 << 20,
			LegList: []*pb.Leg{leg(tbLegs2[2]), leg(tbLegs2[3])}}},
		MaxGrowableSize: 1 << 30}
	return tbFenceAll(req)
}

// releaseByHand releases a gate's base with the agent's own primitive under
// the cntlr's locks, as an operator's tool would before it touches the
// volume below.
func (w *tbWorld) releaseByHand(gate string) {
	w.t.Helper()
	w.s.locks.Node().RLock()
	defer w.s.locks.Node().RUnlock()
	lock := w.s.locks.Obj(testKey)
	lock.Lock()
	defer lock.Unlock()
	if !w.pass().releaseGate(gate, 0) {
		w.t.Fatalf("gate %s not released", gate)
	}
}

// A created volume whose lvol the store no longer lists (deleted by hand)
// is an error with RES_REASON_VOLUME_LOST in the converge and in the read,
// and is never made again, whether the request says it created or only
// this node's made file does (created before the report reached the
// worker); its namespace gets no base.
func TestTbVolumeLost(t *testing.T) {
	for _, inRequest := range []bool{true, false} {
		name := "created in the request"
		if !inRequest {
			name = "created in the made file only"
		}
		t.Run(name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			st := w.names()
			w.releaseByHand(st.gate)
			if err := w.client.BdevLvolDelete(w.ctx, st.lvol); err != nil {
				t.Fatal(err)
			}
			w.fake.ResetCalls()
			req := tbPrimary(3, 5)
			req.TdList[0].Created = inRequest
			r := w.sync(req, 0, 4)
			row := tbLvolRow(r.GetCntlrInfo(), testTd, testSlice)
			if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
				row.GetReason() != pb.ResReason_RES_REASON_VOLUME_LOST {
				t.Errorf("lvol row %v, want VOLUME_LOST", row)
			}
			if n := len(w.calls(tgt.MethodBdevLvolCreate)); n != 0 {
				t.Errorf("a lost volume made again (%d creates)", n)
			}
			if g := lcGate(w.harness); g.Base != nil {
				t.Errorf("the lost volume's gate has a base %+v", g.Base)
			}
			info, _ := w.read()
			if row := tbLvolRow(info, testTd, testSlice); row.GetReason() !=
				pb.ResReason_RES_REASON_VOLUME_LOST {
				t.Errorf("read lvol row %v", row)
			}
		})
	}
}

// An uncreated volume whose lvol name the store already lists is adopted
// only when it is what this agent's create leaves, an empty thin lvol of
// the volume's size (a create whose report was lost); an lvol with data,
// or of another size, is RES_REASON_VOLUME_NOT_ADOPTED and left as it is.
// A read after the converge reports the same: the refusal stands (a read
// that called a listed lvol OK let the worker mark the refused volume
// created), and with no converge row to carry, a listed lvol that neither
// the request nor the made file says created is PENDING, never OK.
func TestTbVolumeAdoption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mib     uint64
		write   bool
		adopted bool
	}{
		{"an empty lvol of the size", 32, false, true},
		{"an lvol holding data", 32, true, false},
		{"an lvol of another size", 16, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			st := w.names()
			lvol := w.s.nf.VolumeLvolName(tbTd2)
			alias := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, tbTd2)
			if _, err := w.client.BdevLvolCreate(w.ctx, tgt.BdevLvolCreateParams{
				LvolName: lvol, SizeInMib: tc.mib, ThinProvision: true,
				LvsName: st.store}); err != nil {
				t.Fatal(err)
			}
			if tc.write {
				if err := w.fake.WriteClusters(alias, 0, 3); err != nil {
					t.Fatal(err)
				}
			}
			w.fake.ResetCalls()
			req := tbPrimary(3, 5)
			req.TdList = append(req.TdList, &pb.ThinDevice{TdId: tbTd2,
				Size: 32 << 20})
			r := w.sync(req, 0, 4)
			row := tbLvolRow(r.GetCntlrInfo(), tbTd2, testSlice)
			if n := len(w.calls(tgt.MethodBdevLvolCreate)); n != 0 {
				t.Errorf("%d creates over an existing lvol", n)
			}
			if n := len(w.calls(tgt.MethodBdevLvolDelete)); n != 0 {
				t.Errorf("%d deletes of an lvol of a volume", n)
			}
			info, _ := w.read()
			read := tbLvolRow(info, tbTd2, testSlice)
			if tc.adopted {
				if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
					t.Errorf("adopted lvol row %v", row)
				}
				if !w.s.madeOf(req).HasLvol(testSlice, tbTd2) {
					t.Error("an adopted lvol not in the made file")
				}
				if read.GetStatus() != pb.ResStatus_RES_STATUS_OK {
					t.Errorf("read lvol row of an adopted lvol %v", read)
				}
				return
			}
			if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
				row.GetReason() != pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED {
				t.Errorf("lvol row %v, want VOLUME_NOT_ADOPTED", row)
			}
			if w.s.madeOf(req).HasLvol(testSlice, tbTd2) {
				t.Error("a refused lvol in the made file")
			}
			if read.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
				read.GetReason() != pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED {
				t.Errorf("read lvol row %v, want the converge's "+
					"VOLUME_NOT_ADOPTED", read)
			}
			// no converge row to carry: the read alone never says OK
			held := w.held()
			lock := w.s.locks.Obj(testKey)
			lock.Lock()
			held.lastInfo = nil
			lock.Unlock()
			info, _ = w.read()
			if read := tbLvolRow(info, tbTd2, testSlice); read.GetStatus() !=
				pb.ResStatus_RES_STATUS_PENDING {
				t.Errorf("read lvol row with no converge row %v, want "+
					"PENDING", read)
			}
		})
	}
}

// A volume over two slices is an lvol of half its size in each slice's
// store and a dnv_stripe over them in slice-index order, with the pool's
// stripe unit and the volume's stripe UUID; the namespace's gate sits on
// the stripe. A dropped volume (its namespace dropped with it) goes at
// once, gate and namespace first, then the stripe, then the lvols.
func TestTbStripeOverTwoSlices(t *testing.T) {
	w := newTbWorld(t, []uint64{5}, tbLegs2...)
	w.fake.ResetCalls()
	r := w.sync(tbTwoSlices(2, 5))
	creates := w.calls(tgt.MethodBdevLvolCreate)
	if len(creates) != 2 {
		t.Fatalf("%d lvol creates, want one per slice", len(creates))
	}
	for _, c := range creates {
		if lcParam(c, "size_in_mib") != 32.0 || lcParam(c, "thin_provision") != true {
			t.Errorf("lvol create %s", c.Params)
		}
	}
	stripes := w.calls(tgt.MethodDnvStripeCreate)
	if len(stripes) != 1 {
		t.Fatalf("%d stripe creates", len(stripes))
	}
	nf := w.s.nf
	stripe := nf.StripeName(testCluster, testCn, testSp, testTd)
	p := legsParams(t, stripes[0])
	members, _ := p["members"].([]any)
	want := []any{nf.VolumeAlias(testCluster, testSp, testSlice, testTd),
		nf.VolumeAlias(testCluster, testSp, tbSlice2, testTd)}
	if p["name"] != stripe || len(members) != 2 || members[0] != want[0] ||
		members[1] != want[1] || p["unit"] != float64(1<<20) ||
		p["uuid"] != common.StripeUuid(testCluster, testSp, testTd) {
		t.Errorf("stripe create %s, want members %v", stripes[0].Params, want)
	}
	if g := lcGate(w.harness); g.Base == nil || g.Base.Name != stripe {
		t.Errorf("gate base %+v, want the stripe", g.Base)
	}
	vol := r.GetCntlrInfo().GetTdIdToVolume()[testTd]
	if vol.GetStripeInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK ||
		len(vol.GetSliceIdToLvol()) != 2 {
		t.Errorf("volume rows %v", vol)
	}
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)

	// The volume and its namespace dropped.
	w.fake.ResetCalls()
	req := tbTwoSlices(3, 5)
	req.TdList = nil
	req.NqnToSubsystem[testNqn].NsList = nil
	r = w.sync(req)
	muts := w.mutations()
	ns := lcIndex(muts, tgt.MethodNvmfSubsystemRemoveNs)
	gate := lcIndex(muts, tgt.MethodDnvGateDelete)
	del := lcIndex(muts, tgt.MethodDnvStripeDelete)
	lvol := lcIndex(muts, tgt.MethodBdevLvolDelete)
	if ns < 0 || gate < ns || del < gate || lvol < del {
		t.Errorf("drop order %v", muts)
	}
	if n := len(w.calls(tgt.MethodBdevLvolDelete)); n != 2 {
		t.Errorf("%d lvol deletes", n)
	}
	pr := w.probe()
	if x, _ := pr.Stripe(stripe); x != nil {
		t.Error("the stripe stays")
	}
	for _, sid := range []uint64{testSlice, tbSlice2} {
		lv, err := pr.Lvols(nf.SliceStoreName(testCluster, testSp, sid))
		if err != nil || lv[nf.VolumeAlias(testCluster, testSp, sid, testTd)] != nil {
			t.Errorf("slice %x lvol stays (%v)", sid, err)
		}
	}
}

// The stripe holds nothing on disk: a release deletes it with the stack,
// and the pool's next bring-up makes it again with the same name, UUID and
// members over the lvols the stores keep (no lvol made anew).
func TestTbStripeMadeAgainAtEachBringUp(t *testing.T) {
	w := newTbWorld(t, []uint64{5, 7}, tbLegs2...)
	w.sync(tbTwoSlices(2, 5))
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	first := w.calls(tgt.MethodDnvStripeCreate)
	if len(first) != 1 {
		t.Fatalf("%d stripe creates", len(first))
	}
	r := w.sync(tbStandby(3, 6, pb.ReleaseMode_RELEASE_MODE_HOLD))
	if r.GetCntlrInfo().GetReleased() != 6 {
		t.Fatalf("released %d", r.GetCntlrInfo().GetReleased())
	}
	stripe := w.s.nf.StripeName(testCluster, testCn, testSp, testTd)
	if x, _ := w.probe().Stripe(stripe); x != nil {
		t.Fatal("the stripe stays after the release")
	}
	w.fake.ResetCalls()
	req := tbTwoSlices(4, 7)
	req.TdList[0].Created = true
	w.sync(req)
	again := w.calls(tgt.MethodDnvStripeCreate)
	if len(again) != 1 || string(again[0].Params) != string(first[0].Params) {
		t.Errorf("stripe made again with %v, first %s", again, first[0].Params)
	}
	if n := len(w.calls(tgt.MethodBdevLvolCreate)); n != 0 {
		t.Errorf("%d lvols made anew", n)
	}
	if g := lcGate(w.harness); g.Base == nil || g.Base.Name != stripe {
		t.Errorf("gate base %+v after the bring-up", g.Base)
	}
}
