package worker

import (
	"errors"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// setSlot sets the state of one leg's slot in a group's mirror reading on
// the primary, which setGrpInfo installed.
func setSlot(
	h *reactHarness, grpId, legId uint64, state pb.MirrorSlotState,
) {
	h.t.Helper()
	mirror := h.w.cntlrs[reactCntlrA].driver.lastInfo.
		GetGrpIdToMirrorInfo()[grpId]
	if slot := mirrorSlotOf(mirror, legId); slot != nil {
		slot.State = state
		return
	}
	h.t.Fatalf("group %d's reading holds no slot of leg %d", grpId, legId)
}

// lineageWrites is every lineage clear the passes ran.
func lineageWrites(h *reactHarness) [][]model.LineageOkRef {
	h.rops.mu.Lock()
	defer h.rops.mu.Unlock()
	return slices.Clone(h.rops.lineage)
}

// TestClearLineageOks pins the lineage confirmations' clear, a step of the
// pass (AR13's neighbour, MD6's ClearLineageOks): a person's confirmation of
// a leg's wipe is cleared once a report of the primary at or past the
// confirmation's revision shows the leg in a FILLING or HEALTHY slot of the
// group's running mirror, the leg wiped and added back, or once the leg is
// no leg of the group; a report older than the confirmation, and a leg the
// mirror holds OUT, keep it. A clear the store refuses is logged as kept.
func TestClearLineageOks(t *testing.T) {
	const okRev = uint64(80)
	confirmation := func(legId uint64) *pb.LineageOk {
		return &pb.LineageOk{
			LegId: legId, ForcedTerm: 60, ForcedGeneration: 3,
			Revision: okRev,
		}
	}
	setup := func(t *testing.T, legId uint64, reportRev uint64,
		state pb.MirrorSlotState) *reactHarness {
		t.Helper()
		h := newReactHarness(t, reactFixture(t))
		h.dataGrp().LineageOkList = []*pb.LineageOk{confirmation(legId)}
		h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
		setSlot(h, reactDataGrp, reactDataLegA, state)
		h.reportAt(reportRev)
		return h
	}
	for _, tc := range []struct {
		name      string
		legId     uint64
		reportRev uint64
		state     pb.MirrorSlotState
		cleared   bool
	}{
		{"a report older than the confirmation", reactDataLegA, okRev - 1,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY, false},
		{"an OUT slot", reactDataLegA, okRev,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, false},
		{"a FILLING slot", reactDataLegA, okRev,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING, true},
		{"a HEALTHY slot", reactDataLegA, okRev + 1,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY, true},
		{"a leg no member of the group", 999, okRev,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t, tc.legId, tc.reportRev, tc.state)
			h.pass()
			writes := lineageWrites(h)
			if !tc.cleared {
				if len(writes) != 0 {
					t.Fatalf("cleared %v, want the confirmation kept",
						writes)
				}
				return
			}
			want := []model.LineageOkRef{{
				Grp: model.GrpRef{
					SliceId: reactSliceId, GrpId: reactDataGrp,
				},
				LegId: tc.legId, ForcedTerm: 60, ForcedGeneration: 3,
				Revision: okRev,
			}}
			if len(writes) != 1 || !slices.Equal(writes[0], want) {
				t.Fatalf("clears %+v, want one of %+v", writes, want)
			}
			recs := h.logs.withMsg(msgLineageOksCleared)
			if len(recs) != 1 || recs[0]["cleared"] != float64(1) {
				t.Fatalf("%q records %v, want one naming one cleared",
					msgLineageOksCleared, recs)
			}
		})
	}
	t.Run("a refused clear", func(t *testing.T) {
		h := setup(t, reactDataLegA, okRev,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY)
		h.rops.mu.Lock()
		h.rops.lineageErr = errors.New("etcd unavailable")
		h.rops.mu.Unlock()
		h.pass()
		if writes := lineageWrites(h); len(writes) != 1 {
			t.Fatalf("clears %v, want the one tried", writes)
		}
		if recs := h.logs.withMsg(msgLineageOksKept); len(recs) != 1 {
			t.Fatalf("%q records %v, want one", msgLineageOksKept, recs)
		}
		if recs := h.logs.withMsg(msgLineageOksCleared); len(recs) != 0 {
			t.Fatalf("%q records %v, want none", msgLineageOksCleared, recs)
		}
	})
}

// TestClearLineageOksOfANewLeg pins the lineage clear of a confirmation of
// a repair's or a migration's new leg, the other leg ConfirmLegWipe takes
// (MD6): the new leg counts as the group's while its repair or migration is
// not aborted, so its confirmation waits, as a member's does, for a report
// at or past its revision that shows the leg in a FILLING or HEALTHY slot;
// once the repair or the migration is aborted, the leg is no leg of the
// group and its confirmation goes.
func TestClearLineageOksOfANewLeg(t *testing.T) {
	const okRev = uint64(80)
	for _, tc := range []struct {
		name    string
		repair  bool
		stage   pb.RepStage
		migr    pb.MigrState
		slot    pb.MirrorSlotState
		cleared bool
	}{
		{"a created repair's new leg OUT", true, pb.RepStage_REP_STAGE_CREATED,
			0, pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, false},
		{"a started repair's new leg OUT", true, pb.RepStage_REP_STAGE_STARTED,
			0, pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, false},
		{"a repair's new leg FILLING", true, pb.RepStage_REP_STAGE_STARTED,
			0, pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING, true},
		{"an aborted repair's new leg", true, pb.RepStage_REP_STAGE_ABORTED,
			0, pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, true},
		{"a migration's new leg OUT", false, 0,
			pb.MigrState_MIGR_STATE_COPYING,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, false},
		{"a migration's new leg HEALTHY", false, 0,
			pb.MigrState_MIGR_STATE_COPYING,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY, true},
		{"an aborted migration's new leg", false, 0,
			pb.MigrState_MIGR_STATE_ABORTED,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			var newLeg uint64
			if tc.repair {
				rep := withRepair(h, "rep0", h.dataGrp(), reactDataLegA,
					tc.stage, false, 300)
				newLeg = rep.GetNewLegList()[0].GetLegId()
			} else {
				newLeg = withMigration(h, reactSideDataB, tc.migr).
					GetNewLeg().GetLegId()
			}
			h.dataGrp().LineageOkList = []*pb.LineageOk{{
				LegId: newLeg, ForcedTerm: 60, ForcedGeneration: 3,
				Revision: okRev,
			}}
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB,
				newLeg)
			setSlot(h, reactDataGrp, newLeg, tc.slot)
			h.reportAt(okRev)
			h.pass()
			writes := lineageWrites(h)
			if !tc.cleared {
				if len(writes) != 0 {
					t.Fatalf("cleared %v, want the confirmation of new "+
						"leg %d kept", writes, newLeg)
				}
				return
			}
			want := []model.LineageOkRef{{
				Grp: model.GrpRef{
					SliceId: reactSliceId, GrpId: reactDataGrp,
				},
				LegId: newLeg, ForcedTerm: 60, ForcedGeneration: 3,
				Revision: okRev,
			}}
			if len(writes) != 1 || !slices.Equal(writes[0], want) {
				t.Fatalf("clears %+v, want one of %+v", writes, want)
			}
		})
	}
}

// TestLogHeldLegsOncePerChange pins AR18's record: the legs the primary's
// latest report names held by the lineage rule are logged at Warn, one
// record per leg with its group and forced record, once per change of the
// set; a set that stands logs nothing more, and one that empties logs
// nothing. Nothing moves.
func TestLogHeldLegsOncePerChange(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
	info := h.w.cntlrs[reactCntlrA].driver.lastInfo
	heldA := &pb.CntlrInfo_HeldLeg{
		LegId: reactDataLegA, GrpId: reactDataGrp, ForcedTerm: 60,
		ForcedGeneration: 3,
	}
	heldB := &pb.CntlrInfo_HeldLeg{
		LegId: reactDataLegB, GrpId: reactDataGrp, ForcedTerm: 60,
		ForcedGeneration: 3,
	}
	records := func() []map[string]any {
		return h.logs.withMsg(msgLegsHeld)
	}
	info.HeldLegList = []*pb.CntlrInfo_HeldLeg{heldA}
	h.pass()
	recs := records()
	if len(recs) != 1 || recs[0]["level"] != "WARN" ||
		recs[0]["leg_id"] != float64(reactDataLegA) ||
		recs[0]["grp_id"] != float64(reactDataGrp) ||
		recs[0]["forced_term"] != float64(60) ||
		recs[0]["forced_generation"] != float64(3) {
		t.Fatalf("%q records %v, want one Warn naming leg A", msgLegsHeld,
			recs)
	}
	h.pass()
	if n := len(records()); n != 1 {
		t.Fatalf("%d records after a pass over the same set, want 1", n)
	}
	info.HeldLegList = []*pb.CntlrInfo_HeldLeg{heldB, heldA}
	h.pass()
	if n := len(records()); n != 3 {
		t.Fatalf("%d records after the set grew, want 3: one per held leg",
			n)
	}
	info.HeldLegList = nil
	h.pass()
	if n := len(records()); n != 3 {
		t.Fatalf("%d records after the set emptied, want 3", n)
	}
	info.HeldLegList = []*pb.CntlrInfo_HeldLeg{heldA}
	h.pass()
	if n := len(records()); n != 4 {
		t.Fatalf("%d records once leg A is held again, want 4", n)
	}
	h.wantOps()
}

// TestLogMdPagesLowOncePerChange pins AR6's record of the slice stores
// whose metadata pages in use reach common.MdPagesWarnPct of their pages:
// logged at Warn, naming the slices, once per change of the set; a store
// below the mark logs nothing, a set that stands logs nothing more, and one
// that empties logs nothing. No grow runs for it.
func TestLogMdPagesLowOncePerChange(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	set := func(used uint64) {
		h.setPool(reactSliceId, pb.ResStatus_RES_STATUS_OK,
			poolLine(used, 100, 0, 1000))
	}
	records := func() []map[string]any {
		return h.logs.withMsg(msgMdPagesLow)
	}
	set(79)
	h.pass()
	if recs := records(); len(recs) != 0 {
		t.Fatalf("%q records %v below the mark, want none", msgMdPagesLow,
			recs)
	}
	set(80)
	h.pass()
	recs := records()
	if len(recs) != 1 || recs[0]["level"] != "WARN" {
		t.Fatalf("%q records %v at the mark, want one at Warn",
			msgMdPagesLow, recs)
	}
	if ids, _ := recs[0]["slice_ids"].([]any); len(ids) != 1 ||
		ids[0] != float64(reactSliceId) {
		t.Fatalf("slice_ids %v, want [%d]", recs[0]["slice_ids"],
			reactSliceId)
	}
	set(90)
	h.pass()
	if n := len(records()); n != 1 {
		t.Fatalf("%d records over a standing set, want 1", n)
	}
	set(50)
	h.pass()
	if n := len(records()); n != 1 {
		t.Fatalf("%d records once the set emptied, want 1", n)
	}
	set(85)
	h.pass()
	if n := len(records()); n != 2 {
		t.Fatalf("%d records once the store is low again, want 2", n)
	}
	h.wantOps()
}

// TestLogScrubMismatchesOncePerChange pins AR16's record of a running
// mirror's scrub mismatches: logged at Warn with the count and the regions,
// once per change of the count per group; a count that stands logs
// nothing more, and a count back at zero logs nothing. The scrub repairs
// nothing, and no op runs for it.
func TestLogScrubMismatchesOncePerChange(t *testing.T) {
	h := scrubHarness(t, 0)
	h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
	mirror := h.w.cntlrs[reactCntlrA].driver.lastInfo.
		GetGrpIdToMirrorInfo()[reactDataGrp]
	set := func(cnt uint64) {
		mirror.Scrub = &pb.MirrorInfo_Scrub{
			Mismatches: cnt, MismatchRegionList: []uint64{4, 9}[:min(cnt, 2)],
		}
	}
	records := func() []map[string]any {
		return h.logs.withMsg(msgScrubMismatches)
	}
	set(2)
	h.pass()
	recs := records()
	if len(recs) != 1 || recs[0]["level"] != "WARN" ||
		recs[0]["grp_id"] != float64(reactDataGrp) ||
		recs[0]["mismatches"] != float64(2) {
		t.Fatalf("%q records %v, want one at Warn naming the group's two",
			msgScrubMismatches, recs)
	}
	if regions, _ := recs[0]["regions"].([]any); len(regions) != 2 {
		t.Fatalf("regions %v, want the two recorded", recs[0]["regions"])
	}
	h.pass()
	if n := len(records()); n != 1 {
		t.Fatalf("%d records over a standing count, want 1", n)
	}
	set(5)
	h.pass()
	if n := len(records()); n != 2 {
		t.Fatalf("%d records once the count changed, want 2", n)
	}
	set(0)
	h.pass()
	if n := len(records()); n != 2 {
		t.Fatalf("%d records once the count is back at zero, want 2", n)
	}
	set(5)
	h.pass()
	if n := len(records()); n != 3 {
		t.Fatalf("%d records once mismatches came back, want 3", n)
	}
	h.wantOps()
}
