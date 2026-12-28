package cnagent

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The sink: a later write of a row replaces an earlier one; a condition of
// the cntlr shows on the subsystem rows whose own status is not as bad,
// and on no other row; a lost cntlr's rows are all errors with
// RES_REASON_DATA_PLANE_RESTARTED and its info carries no typed field.
func TestRowSink(t *testing.T) {
	tr := agent.NewResTracker()
	s := newRowSink()
	s.Subsystem(1).Err("nqn-a", "first")
	s.Subsystem(1).Ok("nqn-a", "")
	s.Subsystem(2).Err("nqn-b", "broken")
	s.Gate(3).Ok("gate", "")
	s.Pool(pb.ResStatus_RES_STATUS_PENDING, "waiting for the lease",
		pb.ResReason_RES_REASON_NONE)
	s.SetTermServed(4)
	info := s.finish(tr)
	if r := info.GetSsIdToSubsystem()[1]; r.GetStatus() !=
		pb.ResStatus_RES_STATUS_PENDING || r.GetDetails() !=
		"waiting for the lease" {
		t.Errorf("an OK subsystem row under a pending condition: %v", r)
	}
	if r := info.GetSsIdToSubsystem()[2]; r.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || r.GetDetails() != "broken" {
		t.Errorf("an error row under a pending condition: %v", r)
	}
	if r := info.GetNsIdToGate()[3]; r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("a gate row took the condition: %v", r)
	}
	if info.GetTermServed() != 4 {
		t.Errorf("term_served %d", info.GetTermServed())
	}

	lost := newRowSink()
	lost.lost = true
	lost.Gate(3).Ok("gate", "")
	lost.SetTermServed(4)
	info = lost.finish(tr)
	if r := info.GetNsIdToGate()[3]; r.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || r.GetReason() !=
		pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("a lost cntlr's row %v", r)
	}
	if info.GetTermServed() != 0 {
		t.Error("a lost cntlr carries a typed field")
	}
}

// A row keeps its epoch over passes while its status does not change, and
// a row the pass does not write leaves the tracker.
func TestRowEpochs(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	r1 := h.syncupCntlr(cntlrReq(2, 1, false))
	e1 := r1.GetCntlrInfo().GetSsIdToSubsystem()[testSs].GetEpoch()
	h.clock.advance(5e9)
	r2 := h.syncupCntlr(cntlrReq(3, 1, false))
	if e2 := r2.GetCntlrInfo().GetSsIdToSubsystem()[testSs].GetEpoch(); e2 != e1 {
		t.Errorf("epoch moved %d -> %d with no status change", e1, e2)
	}
}

// The reading of a standby: its subsystem, namespace and gate OK as the
// node holds them, the gate's typed state with no base, no row of a
// primary's stack, no term served; a gate not there is MISSING; a read
// keeps the last converge's pending row of an object it does not see.
func TestReadingOfAStandby(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 1, false))
	if err := h.client.NvmfSubsystemRemoveNs(h.ctx, testNqn, 1); err != nil {
		t.Fatal(err)
	}
	if err := h.client.DnvGateDelete(h.ctx, h.s.nf.GateName(testCluster,
		testCn, testSp, testNs)); err != nil {
		t.Fatal(err)
	}
	h.s.locks.Node().RLock()
	gone, _ := h.s.readCntlr(h.ctx, testKey, h.held())
	h.s.locks.Node().RUnlock()
	if row := gone.GetNsIdToGate()[testNs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_MISSING {
		t.Fatalf("a gate not there: %v", row)
	}
	r := h.syncupCntlr(cntlrReq(3, 1, false))
	info := r.GetCntlrInfo()
	for name, row := range map[string]*pb.ResInfo{
		"subsystem": info.GetSsIdToSubsystem()[testSs],
		"namespace": info.GetNsIdToNamespace()[testNs],
		"gate":      info.GetNsIdToGate()[testNs],
	} {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("%s row %v", name, row)
		}
	}
	if gi := info.GetNsIdToGateInfo()[testNs]; gi.GetState() !=
		pb.GateState_GATE_STATE_NO_BASE {
		t.Errorf("gate info %v", gi)
	}
	if len(info.GetLegIdToLeg()) != 0 || info.GetTermServed() != 0 ||
		info.GetStackLeft() {
		t.Errorf("a standby's info %v", info)
	}

	st := h.held()
	st.lastInfo = &pb.CntlrInfo{NsIdToGate: map[uint64]*pb.ResInfo{
		testNs: {Status: pb.ResStatus_RES_STATUS_PENDING, Details: "busy"}}}
	if err := h.client.NvmfSubsystemRemoveNs(h.ctx, testNqn, 1); err != nil {
		t.Fatal(err)
	}
	if err := h.client.DnvGateDelete(h.ctx, h.s.nf.GateName(testCluster,
		testCn, testSp, testNs)); err != nil {
		t.Fatal(err)
	}
	h.s.locks.Node().RLock()
	info, _ = h.s.readCntlr(h.ctx, testKey, st)
	h.s.locks.Node().RUnlock()
	if row := info.GetNsIdToGate()[testNs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_PENDING || row.GetDetails() != "busy" {
		t.Errorf("a read of an absent gate: %v", row)
	}
}

// The reading of a primary whose stack is not there: its legs not
// provisioned, not confirmed, or whose attach the DN does not answer (an
// error row), its metadata mirror waiting for its legs and its volume's
// lvol for the store, the concat and the store MISSING, a created
// volume's lvol in a loaded store's listing VOLUME_LOST (not here: no
// store), the level's suppressed layers MISSING with RES_REASON_SP_LEVEL.
func TestReadingOfAPrimaryWithNoStack(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(2, 1, true)
	req.IdToSlice[idKey(testSlice)].MetaGrpList[0].LegList[0].
		SideList[0].Provisioned = false
	host := h.s.nf.CntlrHostNqn(testCluster, testSp, testCntlr, 1)
	req.LegIdToFence = map[uint64]*pb.Fence{0x23: {Term: 1, HostNqn: host}}
	info := h.syncupCntlr(req).GetCntlrInfo()
	for leg, want := range map[uint64]pb.ResStatus{
		0x21: pb.ResStatus_RES_STATUS_PROVISIONING,
		0x22: pb.ResStatus_RES_STATUS_PENDING,
		0x23: pb.ResStatus_RES_STATUS_ERROR,
	} {
		if row := info.GetLegIdToLeg()[leg]; row.GetStatus() != want {
			t.Errorf("leg %x: %v, want %v", leg, row, want)
		}
	}
	for name, want := range map[string]struct {
		row    *pb.ResInfo
		status pb.ResStatus
	}{
		"mirror": {info.GetGrpIdToMirror()[testMdGrp],
			pb.ResStatus_RES_STATUS_PENDING},
		"concat": {info.GetSliceIdToConcat()[testSlice],
			pb.ResStatus_RES_STATUS_MISSING},
		"store": {info.GetSliceIdToStore()[testSlice],
			pb.ResStatus_RES_STATUS_MISSING},
		"lvol": {info.GetTdIdToVolume()[testTd].GetSliceIdToLvol()[testSlice],
			pb.ResStatus_RES_STATUS_PENDING},
	} {
		if want.row.GetStatus() != want.status {
			t.Errorf("%s row %v, want %v", name, want.row, want.status)
		}
	}
	req = cntlrReq(3, 1, true)
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
	info = h.syncupCntlr(req).GetCntlrInfo()
	if row := info.GetGrpIdToMirror()[testMdGrp]; row.GetReason() !=
		pb.ResReason_RES_REASON_SP_LEVEL {
		t.Errorf("a suppressed mirror %v", row)
	}
	if row := info.GetLegIdToLeg()[0x22]; row.GetReason() ==
		pb.ResReason_RES_REASON_SP_LEVEL {
		t.Errorf("a leg NO_MIRROR keeps is suppressed: %v", row)
	}
}

// released is the request's term for a request in HOLD whose term the term
// file holds (a HOLD with nothing to release writes it at once);
// term_served needs the term file served at the request's term under the
// current instance and the listener optimized for every attached, unparked
// namespace.
func TestReleasedAndServed(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	hold := cntlrReq(2, 6, false)
	hold.Release = pb.ReleaseMode_RELEASE_MODE_HOLD
	if r := h.syncupCntlr(hold); r.GetCntlrInfo().GetReleased() != 6 {
		t.Errorf("released %d with nothing to release, want 6",
			r.GetCntlrInfo().GetReleased())
	}
	if err := h.s.saveTerm(h.ctx, hold, 6, false, ""); err != nil {
		t.Fatal(err)
	}
	if r := h.syncupCntlr(hold); r.GetCntlrInfo().GetReleased() != 6 {
		t.Errorf("released %d, want 6", r.GetCntlrInfo().GetReleased())
	}

	primary := cntlrReq(3, 7, true)
	inst, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, primary, 7, true, inst); err != nil {
		t.Fatal(err)
	}
	if r := h.syncupCntlr(primary); r.GetCntlrInfo().GetTermServed() != 7 {
		t.Errorf("served with no attached namespace: %d",
			r.GetCntlrInfo().GetTermServed())
	}
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	served := func() uint64 {
		p := h.pass()
		p.reading = true
		g, _ := p.probe.Gate(gate)
		withBase := *g
		withBase.Base = &tgt.GateBase{Name: "volume"}
		p.probe.NoteGate(gate, &withBase)
		return p.finish().GetTermServed()
	}
	if got := served(); got != 0 {
		t.Errorf("served %d with an attached namespace inaccessible", got)
	}
	if err := h.client.NvmfSubsystemListenerSetAnaState(h.ctx,
		tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: testNqn,
			ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4",
				Traddr: "127.0.0.1", Trsvcid: "4420"},
			AnaState: anaOptimized, Anagrpid: 1}); err != nil {
		t.Fatal(err)
	}
	if got := served(); got != 7 {
		t.Errorf("served %d with every attached namespace optimized", got)
	}
	if err := h.s.saveTerm(h.ctx, primary, 7, true, "another"); err != nil {
		t.Fatal(err)
	}
	if got := h.syncupCntlr(primary).GetCntlrInfo().GetTermServed(); got != 0 {
		t.Errorf("served %d under another instance", got)
	}
}

// The typed fields of dnv_tgt's objects.
func TestTypedFields(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(2, 1, true)
	req.IdToSlice[idKey(testSlice)].MetaGrpList[0].Scrub =
		&pb.ScrubSchedule{RequestEpoch: 77}
	req.IdToSlice[idKey(testSlice)].MetaGrpList[0].LegList[1].Uuid =
		"AAAA0000-0000-4000-8000-000000000022"
	h.syncupCntlr(req)
	p := h.pass()
	p.st.scrubDone[testMdGrp] = 77
	st := &tgt.MirrorStatus{
		Name:       h.s.nf.MirrorName(testCluster, testCn, testSp, testMdGrp),
		State:      tgt.MirrorRunning,
		Term:       1,
		Generation: 3,
		CleanStart: true,
		Lease:      tgt.MirrorLease{Held: true, Serving: true},
		Resync:     tgt.MirrorResync{Active: true, Unverified: 3, Total: 10},
		Scrub:      tgt.MirrorScrub{Mismatches: 2, Regions: []uint64{4, 9}},
		Legs: []tgt.MirrorLeg{
			{Slot: 1, UUID: "aaaa0000-0000-4000-8000-000000000022",
				State: tgt.LegOut, MissedRegions: tgt.MissedRegions{Unknown: true},
				Failure: &tgt.MirrorLegFailure{Reason: "mystery"}},
			{Slot: 0, Bdev: h.s.nf.LegBdevName(testCluster, testCn, testSp,
				0x21), State: tgt.LegFilling,
				Fill: &tgt.MirrorFill{Mode: tgt.FillCopy, Done: 1, Total: 8}},
			{Slot: 2, State: tgt.LegEmpty},
		},
	}
	mi := p.mirrorInfoOf(st)
	if mi.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING ||
		mi.GetResync().GetDone() != 7 || !mi.GetCleanStart() ||
		mi.GetScrub().GetDoneEpoch() != 77 ||
		len(mi.GetScrub().GetMismatchRegionList()) != 2 {
		t.Errorf("mirror info %v", mi)
	}
	if len(mi.GetSlotList()) != 2 {
		t.Fatalf("slots %v", mi.GetSlotList())
	}
	s0, s1 := mi.GetSlotList()[0], mi.GetSlotList()[1]
	if s0.GetLegId() != 0x21 || s0.GetState() !=
		pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING ||
		s0.GetFill().GetMode() != pb.FillMode_FILL_MODE_COPY {
		t.Errorf("slot 0 %v", s0)
	}
	if s1.GetLegId() != 0x22 || !s1.GetMissedUnknown() ||
		s1.GetFailure().GetReason() != pb.LegFailReason_LEG_FAIL_REASON_OTHER {
		t.Errorf("slot 1 %v", s1)
	}

	for _, tc := range []struct {
		si   *pb.StoreInfo
		want pb.ResReason
	}{
		{&pb.StoreInfo{TotalDataClusters: 10, FreeClusters: 0},
			pb.ResReason_RES_REASON_NO_SPACE},
		{&pb.StoreInfo{TotalDataClusters: 10, FreeClusters: 1,
			TotalMdPages: 100, UsedMdPages: 80},
			pb.ResReason_RES_REASON_MD_PAGES_LOW},
		{&pb.StoreInfo{TotalDataClusters: 10, FreeClusters: 1,
			TotalMdPages: 100, UsedMdPages: 79}, pb.ResReason_RES_REASON_NONE},
	} {
		if got := storeReason(tc.si); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.si, got, tc.want)
		}
	}
	gi := gateInfoOf(&tgt.GateStatus{State: tgt.GateSuspended,
		Mode: tgt.GateMode{Mode: tgt.GateModeFailAll}}, true)
	if gi.GetState() != pb.GateState_GATE_STATE_SUSPENDED ||
		gi.GetMode() != pb.GateMode_GATE_MODE_FAIL_ALL || !gi.GetParkedDrained() {
		t.Errorf("gate info %v", gi)
	}
	sb := legSuperblockOf(&tgt.MirrorSuperblocks{Slots: []tgt.MirrorSbSlot{
		{Slot: 0, Valid: true, Term: 3, Generation: 9, ArrayUUID: "a"},
		{Slot: 1, Valid: true, Term: 4, Generation: 1, ArrayUUID: "b",
			ForcedStart: tgt.MirrorSbForcedStart{Term: 4, Generation: 1},
			Members: []tgt.MirrorSbMember{{Slot: 0, UUID: "u",
				State: tgt.LegHealthy}, {Slot: 1}}},
	}})
	if sb.GetArrayUuid() != "b" || sb.GetForcedTerm() != 4 ||
		len(sb.GetMemberList()) != 1 {
		t.Errorf("superblock %v", sb)
	}
	if legSuperblockOf(&tgt.MirrorSuperblocks{Slots: []tgt.MirrorSbSlot{
		{Valid: false}}}) != nil {
		t.Error("a superblock with no valid slot decodes")
	}
}
