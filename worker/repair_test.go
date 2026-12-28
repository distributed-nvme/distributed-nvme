package worker

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The pass steps of a repair (AR11; architecture.md, Repair), and AR8
// beside a repair
// ---------------------------------------------------------------------------

const (
	// The reaction fixture's repair (withReactRepair): an operator's repair
	// of the data group whose bad leg is its first leg, with a fresh new leg
	// on a third DN.
	reactRepName = "r0"
	reactRepId   = uint64(900)
	reactNewLeg  = uint64(901)
	reactNewSide = uint64(902)

	// reactRepSpRevision is the snapshot's SpRevision in the cases whose
	// ops take it, so a delete's expected revision names its source.
	reactRepSpRevision = uint64(31)
)

// withReactRepair gives the fixture's data group the repair r0 at stage, its
// abort flag as asked: bad leg A, unhealthy, and a fresh, provisioned new leg
// on dn C. It returns the repair.
func withReactRepair(
	h *reactHarness,
	stage pb.RepStage,
	tryToAbort bool,
) *pb.Repair {
	h.t.Helper()
	return withReactRepairOf(h, h.dataGrp(), reactDataLegA, stage, tryToAbort)
}

// withReactRepairOf is withReactRepair on a group of the fixture's slice,
// with badLegId as its bad leg.
func withReactRepairOf(
	h *reactHarness,
	grp *pb.Group,
	badLegId uint64,
	stage pb.RepStage,
	tryToAbort bool,
) *pb.Repair {
	h.t.Helper()
	rep := &pb.Repair{
		RepId:    reactRepId,
		GrpId:    grp.GetGrpId(),
		RepStage: stage,
		NewLegList: []*pb.Leg{{
			LegId:  reactNewLeg,
			LegIdx: 2,
			SideList: []*pb.Side{{
				SideId: reactNewSide, AddrPort: reactDnC, Provisioned: true,
			}},
		}},
		BadLegIdList: []uint64{badLegId},
		TryToAbort:   tryToAbort,
		SliceId:      reactSliceId,
	}
	if h.state.Repairs == nil {
		h.state.Repairs = map[string]*pb.Repair{}
	}
	h.state.Repairs[reactRepName] = rep
	h.state.Conf.RepairNameList = append(
		h.state.Conf.RepairNameList, reactRepName)
	grp.RepName = reactRepName
	h.legOf(badLegId).ErrEpoch = h.ago(9000)
	return rep
}

// setVerdict installs the primary's verdict on the repair repId
// (rep_id_to_repair_info), given only while the group's mirror runs: whether
// the new leg holds a slot (started) and whether the replace is whole.
func (h *reactHarness) setVerdict(repId uint64, started, whole bool) {
	h.t.Helper()
	child, ok := h.w.cntlrs[reactCntlrA]
	if !ok {
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
		child = h.w.cntlrs[reactCntlrA]
	}
	info := child.driver.lastInfo
	if info.RepIdToRepairInfo == nil {
		info.RepIdToRepairInfo = map[uint64]*pb.CntlrInfo_RepairInfo{}
	}
	info.RepIdToRepairInfo[repId] = &pb.CntlrInfo_RepairInfo{
		Started: started, Whole: whole,
	}
}

// setRefusal installs the primary's verdict on the repair repId that carries
// its refusal of the add of the new leg, as text, and says not started.
func (h *reactHarness) setRefusal(repId uint64, text string) {
	h.t.Helper()
	h.setVerdict(repId, false, false)
	h.w.cntlrs[reactCntlrA].driver.lastInfo.RepIdToRepairInfo[repId].Refusal =
		text
}

// wantStageRecord asserts one record msg that names the fixture repair and
// stage, and the reason when one is given.
func (h *reactHarness) wantStageRecord(
	msg string, stage pb.RepStage, reason string,
) {
	h.t.Helper()
	recs := h.logs.withMsg(msg)
	if len(recs) != 1 {
		h.t.Fatalf("%q records = %v, want one", msg, recs)
	}
	rec := recs[0]
	if rec["rep_name"] != reactRepName ||
		rec["rep_id"] != float64(reactRepId) ||
		rec["grp_id"] != float64(reactDataGrp) ||
		rec["stage"] != stage.String() ||
		rec["cntlr_id"] != float64(reactCntlrA) {
		h.t.Fatalf("record %v does not name repair %s (%d) of group %d "+
			"moving to %s on cntlr %d's report", rec, reactRepName,
			reactRepId, reactDataGrp, stage, reactCntlrA)
	}
	if reason != "" && rec["reason"] != reason {
		h.t.Fatalf("record %v, want reason %s", rec, reason)
	}
}

// wantNoRecord asserts that no record msg was logged.
func (h *reactHarness) wantNoRecord(msg string) {
	h.t.Helper()
	if recs := h.logs.withMsg(msg); len(recs) != 0 {
		h.t.Fatalf("unexpected %q records: %v", msg, recs)
	}
}

// TestRepairStageMovedFromTheVerdict pins AR11's stage move: a CREATED
// repair moves to STARTED on the current primary's verdict started, and to
// ABORTED on abort confirmed while the snapshot's record carries the abort
// flag, through the op that checks the rep_id the verdict named; a verdict
// that says neither, a repair past CREATED, a verdict under another rep_id
// and a primary that reported none move nothing, and an op's refusal is
// logged with the op.
func TestRepairStageMovedFromTheVerdict(t *testing.T) {
	t.Run("started", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setVerdict(reactRepId, true, false)
		h.pass()
		calls := h.wantOps("set_repair_stage")
		if calls[0].repName != reactRepName || calls[0].repId != reactRepId ||
			calls[0].stage != pb.RepStage_REP_STAGE_STARTED {
			t.Fatalf("stage move = %+v, want %s (%d) to STARTED",
				calls[0], reactRepName, reactRepId)
		}
		h.wantStageRecord(msgRepairStageMoved,
			pb.RepStage_REP_STAGE_STARTED, "")
		h.wantNoRecord(msgRepairStageSkipped)
	})

	t.Run("no slot with the flag", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, true)
		h.setVerdict(reactRepId, false, false)
		h.pass()
		calls := h.wantOps("set_repair_stage")
		if calls[0].stage != pb.RepStage_REP_STAGE_ABORTED ||
			calls[0].repId != reactRepId {
			t.Fatalf("stage move = %+v, want ABORTED", calls[0])
		}
		h.wantStageRecord(msgRepairStageMoved,
			pb.RepStage_REP_STAGE_ABORTED, "")
	})

	// The flag set in the snapshot, but the report answers a request of an
	// older revision, which did not carry it: the primary may still add
	// the new leg, so nothing moves.
	t.Run("no slot with the flag, the report older", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, true)
		h.setVerdict(reactRepId, false, false)
		h.state.SpRevision = reactMarkRevision
		h.w.cntlrs[reactCntlrA].driver.infoRev = reactMarkRevision - 1
		h.pass()
		h.wantOps()
		h.wantNoRecord(msgRepairStageMoved)
	})

	t.Run("no slot without the flag", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setVerdict(reactRepId, false, false)
		h.pass()
		h.wantOps()
		h.wantNoRecord(msgRepairStageMoved)
		h.wantNoRecord(msgRepairStageSkipped)
	})

	t.Run("the add refused", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setRefusal(reactRepId, "new leg too small")
		h.pass()
		h.pass()
		h.wantOps()
		recs := h.logs.withMsg(msgRepairStageSkipped)
		if len(recs) != 2 || recs[0]["reason"] != reasonAddRefused ||
			recs[0]["refusal"] != "new leg too small" ||
			recs[0]["rep_name"] != reactRepName {
			t.Fatalf("skip records %v, want one %s per pass", recs,
				reasonAddRefused)
		}
	})

	for _, stage := range []pb.RepStage{
		pb.RepStage_REP_STAGE_STARTED, pb.RepStage_REP_STAGE_ABORTED,
	} {
		t.Run("a repair at "+stage.String(), func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			withReactRepair(h, stage, true)
			h.setVerdict(reactRepId, true, true)
			h.pass()
			h.wantOps()
			h.wantNoRecord(msgRepairStageMoved)
		})
	}

	// A repair finished, or cancelled, and created again under the name has
	// another rep_id: the row the primary still reports for the old one
	// moves nothing, whatever it says.
	t.Run("a stale row of another rep_id", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, true)
		h.setVerdict(reactRepId-1, true, true)
		h.pass()
		h.wantOps()
		h.wantNoRecord(msgRepairStageMoved)
		h.wantNoRecord(msgRepairStageSkipped)
	})

	t.Run("no report", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.inSyncAll = false
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.pass()
		h.wantOps()
		h.wantNoRecord(msgRepairStageMoved)
	})

	// A cntlr whose child drives the standby plan is not the pass's primary,
	// so its verdict is never read (AR1).
	t.Run("a standby's report", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.inSyncAll = false
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.w.cntlrs[reactCntlrA] = &cntlrChild{
			plan: &cntlrPlan{cntlrId: reactCntlrA},
			driver: &cntlrDriver{lastInfo: &pb.CntlrInfo{
				RepIdToRepairInfo: map[uint64]*pb.CntlrInfo_RepairInfo{
					reactRepId: {Started: true},
				},
			}},
		}
		h.pass()
		h.wantOps()
		h.wantNoRecord(msgRepairStageMoved)
	})

	t.Run("the op refuses", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setVerdict(reactRepId, true, false)
		h.rops.stageErr = &model.ErrPrecondition{
			Op: "SetRepairStage", Reason: "repair id changed",
		}
		h.pass()
		h.wantOps("set_repair_stage")
		h.wantStageRecord(msgRepairStageSkipped,
			pb.RepStage_REP_STAGE_STARTED, "repair id changed")
		if rec := h.logs.withMsg(msgRepairStageSkipped)[0]; rec["op"] !=
			"SetRepairStage" {
			t.Fatalf("refusal record %v does not name the op", rec)
		}
		h.wantNoRecord(msgRepairStageMoved)
	})

	t.Run("the op fails", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setVerdict(reactRepId, true, false)
		h.rops.stageErr = errors.New("etcd unavailable")
		h.pass()
		h.wantOps("set_repair_stage")
		h.wantStageRecord(msgRepairStageSkipped,
			pb.RepStage_REP_STAGE_STARTED, reasonOpFailed)
	})
}

// TestRepairStageSkippedOnATakeBackRefusal pins AR11 on a verdict that
// carries the primary's refusal of a take-back: the repair moves no stage,
// and every pass while the verdict stands logs `repair stage skipped` with
// take_back_refused, naming the repair, the primary and its report, and
// carrying the refusal's text; a verdict that says started beside a
// refusal moves as any started does.
func TestRepairStageSkippedOnATakeBackRefusal(t *testing.T) {
	const refusal = "leg 0x385's superblock names a newer term than the " +
		"mirror's"

	t.Run("refused", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setRefusal(reactRepId, refusal)
		h.pass()
		h.pass()
		h.wantOps()
		recs := h.logs.withMsg(msgRepairStageSkipped)
		if len(recs) != 2 {
			t.Fatalf("skips = %v, want one a pass", recs)
		}
		for _, rec := range recs {
			if rec["reason"] != reasonAddRefused ||
				rec["refusal"] != refusal ||
				rec["rep_name"] != reactRepName ||
				rec["rep_id"] != float64(reactRepId) ||
				rec["grp_id"] != float64(reactDataGrp) ||
				rec["cntlr_id"] != float64(reactCntlrA) {
				t.Fatalf("skip %v, want %s of repair %s carrying %q", rec,
					reasonAddRefused, reactRepName, refusal)
			}
			if _, ok := rec["stage"]; ok {
				t.Fatalf("skip %v names a stage no verdict asked for", rec)
			}
		}
		h.wantNoRecord(msgRepairStageMoved)
	})

	t.Run("started beside a refusal", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setRefusal(reactRepId, refusal)
		h.w.cntlrs[reactCntlrA].driver.lastInfo.
			RepIdToRepairInfo[reactRepId].Started = true
		h.pass()
		calls := h.wantOps("set_repair_stage")
		if calls[0].stage != pb.RepStage_REP_STAGE_STARTED {
			t.Fatalf("moved to %s, want STARTED", calls[0].stage)
		}
		h.wantNoRecord(msgRepairStageSkipped)
	})
}

// TestRepairAbortRaceBothOrders pins the two orders of the abort race
// (architecture.md, Repair): the primary added the new leg in the round the
// abort flag was set, so it reports started for a repair whose flag is set,
// and the worker moves it to STARTED, the started verdict winning over the
// flag even when the row says abort confirmed as well; or the flag reached
// the primary first, which never adds that new leg and confirms the abort,
// and the worker moves it to ABORTED.
func TestRepairAbortRaceBothOrders(t *testing.T) {
	cases := []struct {
		name                    string
		started, abortConfirmed bool
		want                    pb.RepStage
	}{
		{"the add first", true, false, pb.RepStage_REP_STAGE_STARTED},
		{"started wins over abort confirmed", true, true,
			pb.RepStage_REP_STAGE_STARTED},
		{"the flag first", false, true, pb.RepStage_REP_STAGE_ABORTED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, true)
			h.setVerdict(reactRepId, tc.started, tc.abortConfirmed)
			h.pass()
			calls := h.wantOps("set_repair_stage")
			if calls[0].stage != tc.want {
				t.Fatalf("moved to %s, want %s", calls[0].stage, tc.want)
			}
			h.wantStageRecord(msgRepairStageMoved, tc.want, "")
		})
	}
}

// TestRepairStageMovesAtEveryLevel pins AR11's placement in the pass: a stage
// move runs at every sp_level, the levels where reactions are suppressed
// included (AR3), where neither the retire timer nor a reaction runs; and a
// deleting pool runs its drain step and no stage move.
func TestRepairStageMovesAtEveryLevel(t *testing.T) {
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_NO_STORE, pb.SpLevel_SP_LEVEL_DISABLE,
	} {
		t.Run(level.String(), func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.state.Conf.SpLevel = level
			withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
			h.setVerdict(reactRepId, true, false)
			// Leg B due for a repair the reactions would start: it does
			// not run here.
			h.setGrpRow(reactMetaGrp, pb.ResStatus_RES_STATUS_OK)
			h.dnCands(reactDnD)
			h.pass()
			h.wantOps("set_repair_stage")
			h.wantStageRecord(msgRepairStageMoved,
				pb.RepStage_REP_STAGE_STARTED, "")
		})
	}

	t.Run("a deleting pool", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.state.Conf.Deleting = true
		withReactRepair(h, pb.RepStage_REP_STAGE_CREATED, false)
		h.setVerdict(reactRepId, true, false)
		h.pass()
		h.wantOps("drain_cntlrs")
		h.wantNoRecord(msgRepairStageMoved)
	})
}

// TestVerdictMemoKeepsRepairObjects pins AR10's memo against a repair's
// objects (architecture.md, Repair): a verdict on a repair's new leg, on its
// side or on a migration's new side is kept while the pass's snapshot lists
// the object, and dropped once the snapshot no longer does.
func TestVerdictMemoKeepsRepairObjects(t *testing.T) {
	state := spFixture()
	withSpRepair(state, false)
	memo := newVerdictMemo()
	newSide := sideKey{legId: spRepNewLeg, sideId: spRepNewSide}
	migrSide := sideKey{legId: spLegNew, sideId: spSideDst}
	memo.noteLeg(spRepNewLeg, true)
	memo.noteSide(newSide, true)
	memo.noteSide(migrSide, true)
	got := memo.snapshot(state)
	if !got.legs[spRepNewLeg] || !got.sides[newSide] || !got.sides[migrSide] {
		t.Fatalf("snapshot %+v lost a listed repair object's verdict", got)
	}
	bare := spFixture()
	bare.Migrs = nil
	got = memo.snapshot(bare)
	if got.legs[spRepNewLeg] || got.sides[newSide] || got.sides[migrSide] {
		t.Fatalf("snapshot %+v kept the verdicts of objects gone", got)
	}
}

// TestReseedHealthCoversRepairObjects pins the pass's half of HL3 on a
// repair's objects: the load's err_epoch of a new leg seeds the coordinator's
// monitor of it, and that of the new leg's side is offered to its child, so
// another observer's stamp is corrected at the owner's next clean verdict.
func TestReseedHealthCoversRepairObjects(t *testing.T) {
	captureLogs(t)
	ctx := context.Background()
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	hw := &fakeHealthWriter{}
	d.health = hw
	w := spTestWorker(d)
	newSideMon := newRepairSideMonitor(d, testCid, testSpId, testSpName,
		spRepName, spRepId, spRepNewSide)
	w.sides[sideKey{legId: spRepNewLeg, sideId: spRepNewSide}] =
		&sideChild{driver: &sideDriver{health: newSideMon}}
	legMon := newRepairLegMonitor(d, testCid, testSpId, testSpName,
		spRepName, spRepId, spRepNewLeg)
	w.legs[spRepNewLeg] = legMon
	for _, mon := range []*healthMonitor{newSideMon, legMon} {
		mon.observe(ctx, healthClean, "")
	}
	state := spFixture()
	withSpRepair(state, false)
	state.Repairs[spRepName].NewLegList[0].ErrEpoch = 1
	state.Repairs[spRepName].NewLegList[0].SideList[0].ErrEpoch = 1
	w.reseedHealth(state, w.healthSeqs())
	for _, mon := range []*healthMonitor{newSideMon, legMon} {
		mon.observe(ctx, healthClean, "")
	}
	clears := map[string]int{}
	for _, write := range hw.all() {
		if write.epoch != 0 {
			continue
		}
		switch {
		case write.record == healthRecordSide && write.repName == spRepName:
			clears["new side"]++
		case write.record == healthRecordLeg && write.repName == spRepName:
			clears["new leg"]++
		}
	}
	for _, kind := range []string{"new side", "new leg"} {
		if clears[kind] != 2 {
			t.Errorf("%d %s clears, want 2: the stamp was not offered",
				clears[kind], kind)
		}
	}
}

// TestHealthRepairMonitorsWriteToTheirRecords pins the HL2 monitors of a
// repair's new leg and its side, and of a migration's: each writes through
// the epoch write of the record that owns it, the repair by its name and
// rep_id or the migration by its name and migr_id, with the pool's name, a
// set and a clear alike, and its record names that owner.
func TestHealthRepairMonitorsWriteToTheirRecords(t *testing.T) {
	logs := captureLogs(t)
	d, writer := healthTestDeps(t)
	ctx := context.Background()
	monitors := []*healthMonitor{
		newRepairLegMonitor(d, 1, 2, "sp", "r", 9, 5),
		newRepairSideMonitor(d, 1, 2, "sp", "r", 9, 6),
		newMigrLegMonitor(d, 1, 2, "sp", "m", 7, 8),
		newMigrSideMonitor(d, 1, 2, "sp", "m", 7, 10),
	}
	for _, mon := range monitors {
		mon.observe(ctx, healthErrorRow, "row")
	}
	for _, mon := range monitors {
		mon.observe(ctx, healthClean, "")
	}
	writes := writer.all()
	if len(writes) != 8 {
		t.Fatalf("writes = %+v, want a set and a clear of each", writes)
	}
	for i, want := range []healthWrite{
		{record: healthRecordLeg, repName: "r", repId: 9, objId: 5},
		{record: healthRecordSide, repName: "r", repId: 9, objId: 6},
		{record: healthRecordLeg, migrName: "m", migrId: 7, objId: 8},
		{record: healthRecordSide, migrName: "m", migrId: 7, objId: 10},
	} {
		for j, got := range []healthWrite{writes[i], writes[i+4]} {
			want.cid, want.spId, want.spName = 1, 2, "sp"
			epoch := got.epoch
			got.epoch = 0
			if got != want || (epoch != 0) != (j == 0) {
				t.Fatalf("write %+v (epoch %d), want %+v, set %v",
					got, epoch, want, j == 0)
			}
		}
	}
	for _, rec := range logs.withMsg(msgHealthChanged) {
		_, rep := rec["rep_name"]
		_, migr := rec["migr_name"]
		if !rep && !migr {
			t.Fatalf("record without its owner: %v", rec)
		}
		if _, ok := rec["slice_id"]; ok {
			t.Fatalf("a repair object's record names a slice: %v", rec)
		}
	}
}

// ---------------------------------------------------------------------------
// A repair's sides and legs in the sp role (RW14-RW18, HL2, HL3)
// ---------------------------------------------------------------------------

const (
	// The sp fixture's repair (withSpRepair): an operator's repair of slice
	// B's data group, whose bad leg is spLegB, with a fresh new leg on dn C.
	spRepName    = "r0"
	spRepId      = uint64(3000)
	spRepNewLeg  = uint64(3001)
	spRepNewSide = uint64(3002)
)

// withSpRepair gives slice B's data group the repair r0, CREATED, with a
// fresh new leg on dn C whose side is provisioned as asked.
func withSpRepair(state *model.SpState, provisioned bool) *pb.Repair {
	rep := &pb.Repair{
		RepId:    spRepId,
		GrpId:    110,
		RepStage: pb.RepStage_REP_STAGE_CREATED,
		NewLegList: []*pb.Leg{{
			LegId:  spRepNewLeg,
			LegIdx: 1,
			SideList: []*pb.Side{{
				SideId:      spRepNewSide,
				AddrPort:    spDnC,
				Provisioned: provisioned,
			}},
		}},
		BadLegIdList: []uint64{spLegB},
		SliceId:      spSliceB,
	}
	if state.Repairs == nil {
		state.Repairs = map[string]*pb.Repair{}
	}
	state.Repairs[spRepName] = rep
	state.Conf.RepairNameList = append(state.Conf.RepairNameList, spRepName)
	state.Slices[spSliceB].DataGrpList[0].RepName = spRepName
	return rep
}

// TestSpRepairSidePlans pins RW14, RW15 and RW16 for a repair (architecture.md,
// Repair): the side of the repair's new leg gets a side request of its
// group's shape — the group's ext_cnt and id, the pool's fence, its own
// provisioned flag — and a plan that names the repair, which the sides-first
// hold waits for; the new leg is indexed to the repair for its HL2 rows and
// is among the primary's legs; every cntlr request carries the repair.
func TestSpRepairSidePlans(t *testing.T) {
	captureLogs(t)
	state := spFixture()
	withSpRepair(state, false)
	plan := spTestWorker(nil).buildPlan(context.Background(), state, nil)
	key := sideKey{legId: spRepNewLeg, sideId: spRepNewSide}
	newPlan := plan.sides[key]
	if newPlan == nil {
		t.Fatalf("no plan for the new leg's side")
	}
	want := spSideRequest(spDnIdC, spRepNewLeg, spRepNewSide, 110, 8, false)
	if !proto.Equal(newPlan.req, want) {
		t.Fatalf("new side request =\n%v\nwant\n%v", newPlan.req, want)
	}
	if newPlan.repair == nil || *newPlan.repair != (model.RepairSideRef{
		RepName: spRepName, RepId: spRepId,
		LegId: spRepNewLeg, SideId: spRepNewSide,
	}) || newPlan.migr != nil {
		t.Fatalf("new side owner = %+v", newPlan.repair)
	}
	if newPlan.owner() != (sideOwner{repName: spRepName, repId: spRepId}) {
		t.Fatalf("owner = %+v", newPlan.owner())
	}
	if !awaitedSides(plan.sides)[key] {
		t.Fatalf("the sides-first hold does not wait for the new side")
	}
	if plan.legRepair[spRepNewLeg] != (repairOwner{name: spRepName,
		id: spRepId}) {
		t.Fatalf("new leg owner = %+v", plan.legRepair[spRepNewLeg])
	}
	primary := plan.cntlrs[spCntlrPrimary]
	if primary.legs[spRepNewLeg] != (planLeg{side: key, grpId: 110}) {
		t.Fatalf("primary legs = %+v", primary.legs)
	}
	for cntlrId, cp := range plan.cntlrs {
		if !proto.Equal(cp.req.GetNameToRepair()[spRepName],
			state.Repairs[spRepName]) {
			t.Fatalf("cntlr %d carries repairs %v", cntlrId,
				cp.req.GetNameToRepair())
		}
	}
}

// TestSpRepairGroupMissing pins the fan-out's answer to a repair or a
// migration whose group the load does not hold: its side gets no request, a
// record names it, and the record is left out of the cntlr requests; its new
// leg is still mapped to its record for the leg rows. A side whose disk
// node the load cannot resolve is left idle and counted for the
// re-resolution, as any side is (RW14).
func TestSpRepairGroupMissing(t *testing.T) {
	logs := captureLogs(t)
	state := spFixture()
	withSpRepair(state, false).SliceId = 99
	state.Migrs[spMigrName].SrcSideId = 9999
	w := spTestWorker(newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	))
	plan := w.buildPlan(context.Background(), state, nil)
	for _, key := range []sideKey{
		{legId: spRepNewLeg, sideId: spRepNewSide},
		{legId: spLegNew, sideId: spSideDst},
	} {
		if _, ok := plan.sides[key]; ok {
			t.Errorf("side %+v planned with no group", key)
		}
	}
	for cntlrId, cp := range plan.cntlrs {
		if len(cp.req.GetNameToRepair()) != 0 ||
			len(cp.req.GetNameToMigration()) != 0 {
			t.Errorf("cntlr %d carries a record with no group", cntlrId)
		}
	}
	if _, ok := plan.legRepair[spRepNewLeg]; !ok {
		t.Errorf("the new leg is not mapped to its repair")
	}
	if recs := logs.withMsg(msgSpGrpMissing); len(recs) != 2 {
		t.Fatalf("%q records = %v, want one each", msgSpGrpMissing, recs)
	}

	unresolved := spFixture()
	withSpRepair(unresolved, false).NewLegList[0].SideList[0].AddrPort =
		"spdn9:9520"
	plan = w.buildPlan(context.Background(), unresolved, nil)
	if plan.unresolved != 1 {
		t.Fatalf("unresolved = %d, want the new side's disk node",
			plan.unresolved)
	}
}

// TestReportProvisionedRepairSide pins RW18 for the sides of new legs: a
// side whose disk node reports its lvol ready is reported for the repair
// flip naming the repair, or for the migration flip naming the migration; a
// side not ready, or whose request says provisioned already, is not.
func TestReportProvisionedRepairSide(t *testing.T) {
	ref := model.RepairSideRef{
		RepName: spRepName, RepId: spRepId,
		LegId: spRepNewLeg, SideId: spRepNewSide,
	}
	migr := model.MigrationSideRef{
		MigrName: spMigrName, MigrId: spMigrId,
		LegId: spLegNew, SideId: spSideDst,
	}
	cases := []struct {
		name        string
		plan        *sidePlan
		ready       bool
		provisioned bool
		want        bool
	}{
		{"a repair's new side", &sidePlan{repair: &ref}, true, false, true},
		{"a migration's new side", &sidePlan{migr: &migr}, true, false, true},
		{"a side not ready", &sidePlan{repair: &ref}, false, false, false},
		{"a side provisioned", &sidePlan{repair: &ref}, true, true, false},
	}
	for _, tc := range cases {
		d := &sideDriver{report: make(chan spReport, 1)}
		info := &pb.SideInfo{Ready: tc.ready}
		tc.plan.req = &pb.SyncupSideRequest{
			SideConf: &pb.SyncupSideRequest_SideConf{
				Provisioned: tc.provisioned,
			},
		}
		d.reportProvisioned(context.Background(),
			&replyState{code: 0, info: info, infoPresent: true}, tc.plan)
		if got := len(d.report) == 1; got != tc.want {
			t.Errorf("%s: reported %v, want %v", tc.name, got, tc.want)
			continue
		}
		if !tc.want {
			continue
		}
		rep := <-d.report
		switch {
		case tc.plan.repair != nil:
			if rep.repairProvisioned == nil || *rep.repairProvisioned != ref ||
				rep.provisioned != nil || rep.migrProvisioned != nil {
				t.Errorf("%s: report = %+v", tc.name, rep)
			}
		default:
			if rep.migrProvisioned == nil || *rep.migrProvisioned != migr ||
				rep.provisioned != nil || rep.repairProvisioned != nil {
				t.Errorf("%s: report = %+v", tc.name, rep)
			}
		}
	}
}

// sideInfos answers a side stub's rounds and syncups with each side's info
// by side id, and with no rows for a side it does not list, at the request's
// revision; each carries the fence its disk node holds (heldFence).
func sideInfos(
	stub *stubSideAgent,
	infos map[uint64]func() *pb.SideInfo,
) {
	info := func(sideId uint64) *pb.SideInfo {
		out := &pb.SideInfo{}
		if build, ok := infos[sideId]; ok {
			out = build()
		}
		out.Fence = stub.heldFence(sideId)
		return out
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	stub.checkReply = func(req *pb.CheckSideRequest) *pb.CheckSideReply {
		return &pb.CheckSideReply{
			Revision: req.GetRevision(),
			SideInfo: info(req.GetSidePointer().GetSideId()),
		}
	}
	stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
		return &pb.SyncupSideReply{
			Revision: req.GetRevision(),
			SideInfo: info(req.GetSidePointer().GetSideId()),
		}
	}
}

// sideDevError is a SideInfo whose side device reads ERROR (HL2).
func sideDevError() *pb.SideInfo {
	return &pb.SideInfo{SideInfo: resErr("side-dev", "io error")}
}

// TestSpRepairSideFlip pins RW18's repair flip end to end over a side child:
// the side of a repair's new leg whose disk node reports it ready is
// flipped through model.FlipRepairProvisioned, one side per call, naming the
// repair by its name and rep_id, and the flip's record names the repair.
func TestSpRepairSideFlip(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := spFixture()
	withSpRepair(state, false)
	h.ops.setState(state)
	h.ops.provisionedRev = testSpRev + 1
	sideInfos(h.sides[spDnC], map[uint64]func() *pb.SideInfo{
		spRepNewSide: func() *pb.SideInfo {
			return &pb.SideInfo{Ready: true}
		},
	})
	h.start()
	waitFor(t, "the repair flip", func() bool {
		return len(h.ops.repairProvisionedCalls()) > 0
	})
	want := model.RepairSideRef{
		RepName: spRepName, RepId: spRepId,
		LegId: spRepNewLeg, SideId: spRepNewSide,
	}
	for _, ref := range h.ops.repairProvisionedCalls() {
		if ref != want {
			t.Fatalf("flipped %+v, want %+v", ref, want)
		}
	}
	waitFor(t, "the flip's record", func() bool {
		for _, rec := range h.logs.withMsg(msgFlipApplied) {
			if rec["rep_name"] == spRepName &&
				rec["rep_id"] == float64(spRepId) &&
				rec["side_id"] == float64(spRepNewSide) &&
				rec["revision"] == float64(testSpRev+1) {
				return true
			}
		}
		return false
	})
	if calls := h.ops.provisionedCalls(); len(calls) != 0 {
		for _, call := range calls {
			for _, ref := range call {
				if ref.SideId == spRepNewSide {
					t.Fatalf("the new side went through the slice flip")
				}
			}
		}
	}
}

// healthWriteOf reports whether the fake writer holds a write of record on
// object objId that pick accepts.
func healthWriteOf(
	hw *fakeHealthWriter,
	record string,
	objId uint64,
	pick func(healthWrite) bool,
) bool {
	for _, write := range hw.all() {
		if write.record == record && write.objId == objId && pick(write) {
			return true
		}
	}
	return false
}

// TestSpSideMovesBetweenRecords pins RW14's restart of a side child whose
// side moved to another record (architecture.md, Repair): a side keeps its leg id and side id
// when a finish moves it to another record, so the diff compares the record
// that owns it, and a side whose owner changed is restarted with a fresh
// monitor that writes to the new record. Before the finish the new leg's
// side writes its health into the repair and the new leg's row into the
// repair too; after it the same side writes into its slice, the new leg's
// row into the slice, and the bad leg's side, freed, loses its child; the
// sides whose owner did not change keep their children.
func TestSpSideMovesBetweenRecords(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := spFixture()
	withSpRepair(state, true)
	h.ops.setState(state)
	sideInfos(h.sides[spDnC], map[uint64]func() *pb.SideInfo{
		spRepNewSide: sideDevError,
	})
	sideInfos(h.sides[spDnA], map[uint64]func() *pb.SideInfo{
		spSideB: sideDevError,
	})
	legRows := func() *pb.CntlrInfo {
		return &pb.CntlrInfo{LegIdToLeg: map[uint64]*pb.ResInfo{
			spRepNewLeg: resErr("leg-new", "probe io error"),
		}}
	}
	primary := h.cntlrs[spCnA]
	primary.mu.Lock()
	primary.checkReply = func(req *pb.CheckCntlrRequest) *pb.CheckCntlrReply {
		return &pb.CheckCntlrReply{
			Revision: req.GetRevision(), CntlrInfo: legRows(),
		}
	}
	primary.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
		return &pb.SyncupCntlrReply{
			Revision: req.GetRevision(), CntlrInfo: legRows(),
		}
	}
	primary.mu.Unlock()
	w := h.start()

	inRepair := func(write healthWrite) bool {
		return write.repName == spRepName && write.repId == spRepId &&
			write.epoch != 0
	}
	waitFor(t, "the repair's side and leg written in the repair", func() bool {
		return healthWriteOf(h.hw, healthRecordSide, spRepNewSide, inRepair) &&
			healthWriteOf(h.hw, healthRecordLeg, spRepNewLeg, inRepair)
	})

	// The finish: the new leg takes the bad leg's place in leg_list, and the
	// bad leg's side goes.
	finished := spFixture()
	grp := finished.Slices[spSliceB].DataGrpList[0]
	bad := grp.LegList[0]
	newLeg := proto.Clone(state.Repairs[spRepName].NewLegList[0]).(*pb.Leg)
	newLeg.LegIdx = bad.GetLegIdx()
	grp.LegList[0] = newLeg
	finished.SpRevision = testSpRev + 1
	h.ops.setState(finished)
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})

	inSlice := func(write healthWrite) bool {
		return write.sliceId == spSliceB && write.repName == "" &&
			write.epoch != 0
	}
	waitFor(t, "the moved side and leg written in their new records",
		func() bool {
			return healthWriteOf(h.hw, healthRecordSide, spRepNewSide,
				inSlice) &&
				healthWriteOf(h.hw, healthRecordLeg, spRepNewLeg, inSlice)
		})
	for _, sideId := range []uint64{spRepNewSide, spSideB} {
		if n := sideRecords(h.logs, msgRevisionWorkerStopped, sideId); n != 1 {
			t.Errorf("side %d: %d children stopped, want the one its move "+
				"restarted", sideId, n)
		}
	}
	for _, sideId := range []uint64{spSideMeta, spSideSrc, spSideDst} {
		if n := sideRecords(h.logs, msgRevisionWorkerStopped, sideId); n != 0 {
			t.Errorf("side %d: %d children stopped, want its child kept",
				sideId, n)
		}
	}
}
