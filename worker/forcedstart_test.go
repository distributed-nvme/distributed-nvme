package worker

import (
	"errors"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// AR13 — the forced-start clear, and AR8's hold on a group with a mark
// ---------------------------------------------------------------------------

// reactMarkRevision is the revision the fixture's forced-start marks carry
// (withMark): the SpRev revision their write committed.
const reactMarkRevision = uint64(40)

// withMark gives grp an operator's forced-start mark naming legId, carrying
// reactMarkRevision.
func withMark(grp *pb.Group, legId uint64) *pb.ForcedStart {
	grp.ForcedStart = &pb.ForcedStart{
		LegId: legId, Revision: reactMarkRevision,
	}
	return grp.ForcedStart
}

// reportAt makes the primary's latest report one of an observation at
// revision rev, and the snapshot's SpRevision rev too, so AR8's gate reads
// the report as current.
func (h *reactHarness) reportAt(rev uint64) {
	h.t.Helper()
	if _, ok := h.w.cntlrs[reactCntlrA]; !ok {
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
	}
	h.w.cntlrs[reactCntlrA].driver.infoRev = rev
	h.state.SpRevision = rev
}

// setLegRow installs one leg's row (leg_id_to_leg) on the primary, which
// AR13 reads for every leg in a HEALTHY slot, the named one included.
func (h *reactHarness) setLegRow(legId uint64, status pb.ResStatus) {
	h.t.Helper()
	child, ok := h.w.cntlrs[reactCntlrA]
	if !ok {
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
		child = h.w.cntlrs[reactCntlrA]
	}
	info := child.driver.lastInfo
	if info.LegIdToLeg == nil {
		info.LegIdToLeg = map[uint64]*pb.ResInfo{}
	}
	info.LegIdToLeg[legId] = &pb.ResInfo{ResName: "leg", Status: status}
}

// wantMarkRecord asserts exactly one record msg, naming the data group's
// mark on legId: the slice, the group, the leg, the mark's revision, the
// primary and its report's revision, and the reason when one is given. It
// returns the record.
func (h *reactHarness) wantMarkRecord(
	msg string, legId uint64, reason string,
) map[string]any {
	h.t.Helper()
	recs := h.logs.withMsg(msg)
	if len(recs) != 1 {
		h.t.Fatalf("%q records = %v, want one", msg, recs)
	}
	rec := recs[0]
	if rec["slice_id"] != float64(reactSliceId) ||
		rec["grp_id"] != float64(reactDataGrp) ||
		rec["leg_id"] != float64(legId) ||
		rec["mark_revision"] != float64(reactMarkRevision) ||
		rec["cntlr_id"] != float64(reactCntlrA) ||
		rec["report_revision"] != float64(reactMarkRevision) {
		h.t.Fatalf("record %v does not name the mark on leg %d of group %d "+
			"at revision %d on cntlr %d's report", rec, legId, reactDataGrp,
			reactMarkRevision, reactCntlrA)
	}
	if reason != "" && rec["reason"] != reason {
		h.t.Fatalf("record %v, want reason %s", rec, reason)
	}
	return rec
}

// TestForcedStartClearedFromTheReport pins AR13's clear: a mark the current
// primary's latest report shows done — the primary reports that its node
// force-started the group at the mark's revision (grp_id_to_forced_term),
// in a report of an observation at the mark's revision or later — is
// cleared through the op, handed the group's slice and id, the mark's leg
// and revision and the reported term, and logged with the revision the
// op's own STM committed, whatever the mirror's reading says: running with
// no force, or no mirror at all. A report older than the mark, a report
// that names no forced term of the group or another term than the mark's,
// no report and a standby's report clear nothing and log nothing; an op
// that refuses or fails is logged as kept, and a mark the op skips, changed
// since the snapshot, logs nothing.
func TestForcedStartClearedFromTheReport(t *testing.T) {
	// due is the data group's mark on leg B in a report at the mark's
	// revision, which inSyncAll reads with the mirror running, forced, at
	// the mark's term, and the group force-started at that term.
	due := func(t *testing.T) *reactHarness {
		h := newReactHarness(t, reactFixture(t))
		withMark(h.dataGrp(), reactDataLegB)
		h.reportAt(reactMarkRevision)
		return h
	}
	want := model.ForcedStartRef{
		SliceId: reactSliceId, GrpId: reactDataGrp,
		LegId: reactDataLegB, Revision: reactMarkRevision,
		ActedTerm: reactMarkRevision,
	}

	t.Run("cleared", func(t *testing.T) {
		h := due(t)
		h.pass()
		calls := h.wantOps("clear_forced_start")
		if calls[0].mark != want {
			t.Fatalf("clear = %+v, want %+v", calls[0].mark, want)
		}
		rec := h.wantMarkRecord(msgForcedStartCleared, reactDataLegB, "")
		// The fake's STM commits at the snapshot's revision plus one.
		if rec["revision"] != float64(reactMarkRevision+1) {
			t.Fatalf("record %v, want the clear's own revision %d", rec,
				reactMarkRevision+1)
		}
		h.wantNoRecord(msgForcedStartKept)
		h.wantNoSkip()
	})

	// The reported term is what the clear reads, not the mirror: a mirror
	// restarted with no force since, or gone, still clears the mark.
	for _, tc := range []struct {
		name string
		arm  func(h *reactHarness)
	}{
		{"the mirror running with no force", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
			h.setActed(reactDataGrp, 0)
			h.setForcedTerm(reactDataGrp, reactMarkRevision)
		}},
		{"no mirror", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
			delete(h.w.cntlrs[reactCntlrA].driver.lastInfo.GrpIdToMirrorInfo,
				reactDataGrp)
			h.inSyncAll = false
			h.setForcedTerm(reactDataGrp, reactMarkRevision)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := due(t)
			tc.arm(h)
			h.pass()
			calls := h.wantOps("clear_forced_start")
			if calls[0].mark != want {
				t.Fatalf("clear = %+v, want %+v", calls[0].mark, want)
			}
			h.wantMarkRecord(msgForcedStartCleared, reactDataLegB, "")
		})
	}

	// A report of an observation at a revision after the mark's clears it
	// as well, whatever bumps the pool has seen since, and the op is still
	// handed the mark's own revision, the one ClearForcedStart matches the
	// stored mark by (MD6), never the report's or the snapshot's.
	t.Run("a later report", func(t *testing.T) {
		h := due(t)
		h.w.cntlrs[reactCntlrA].driver.infoRev = reactMarkRevision + 5
		h.state.SpRevision = reactMarkRevision + 9
		h.pass()
		calls := h.wantOps("clear_forced_start")
		if got := calls[0].mark.Revision; got != reactMarkRevision {
			t.Fatalf("clear = %+v, want the mark's revision %d", calls[0].mark,
				reactMarkRevision)
		}
	})

	for _, tc := range []struct {
		name string
		arm  func(h *reactHarness)
	}{
		// The group's forced_term already holds the mark's term, so that
		// nothing is to be recorded either.
		{"a report older than the mark", func(h *reactHarness) {
			h.w.cntlrs[reactCntlrA].driver.infoRev = reactMarkRevision - 1
			h.dataGrp().ForcedTerm = reactMarkRevision
		}},
		{"the mirror running forced, no forced term", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
		}},
		// Another term than the mark's, one the group's forced_term already
		// holds, so that nothing is to be recorded either.
		{"another term", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
			h.setActed(reactDataGrp, reactMarkRevision-3)
			h.dataGrp().ForcedTerm = reactMarkRevision - 3
		}},
		{"no report", func(h *reactHarness) {
			h.inSyncAll = false
			delete(h.w.cntlrs, reactCntlrA)
		}},
		// A cntlr whose child drives the standby plan is not the pass's
		// primary, so its report is never read (AR1).
		{"a standby's report", func(h *reactHarness) {
			h.inSyncAll = false
			mirror := runningMirrorOf([]*pb.Leg{
				{LegId: reactDataLegA}, {LegId: reactDataLegB},
			}, nil)
			mirror.Forced, mirror.Term = true, reactMarkRevision
			h.w.cntlrs[reactCntlrA] = &cntlrChild{
				plan: &cntlrPlan{cntlrId: reactCntlrA},
				driver: &cntlrDriver{
					infoRev: reactMarkRevision,
					lastInfo: &pb.CntlrInfo{
						GrpIdToMirror: map[uint64]*pb.ResInfo{
							reactDataGrp: resOk("mirror"),
						},
						GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
							reactDataGrp: mirror,
						},
						GrpIdToForcedTerm: map[uint64]uint64{
							reactDataGrp: reactMarkRevision,
						},
					},
				},
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := due(t)
			tc.arm(h)
			h.pass()
			h.wantOps()
			h.wantNoRecord(msgForcedStartCleared)
			h.wantNoRecord(msgForcedTermRecorded)
			h.wantNoRecord(msgForcedStartKept)
		})
	}

	t.Run("the op refuses", func(t *testing.T) {
		h := due(t)
		h.rops.markErr = &model.ErrPrecondition{
			Op: "ClearForcedStart", Reason: "sp not found",
		}
		h.pass()
		h.wantOps("clear_forced_start")
		rec := h.wantMarkRecord(msgForcedStartKept, reactDataLegB,
			"sp not found")
		if rec["op"] != "ClearForcedStart" {
			t.Fatalf("refusal record %v does not name the op", rec)
		}
	})

	t.Run("the op skips a changed mark", func(t *testing.T) {
		h := due(t)
		h.dataGrp().ForcedTerm = reactMarkRevision
		h.rops.markSkip = true
		h.pass()
		h.wantOps("clear_forced_start")
		h.wantNoRecord(msgForcedStartCleared)
		h.wantNoRecord(msgForcedTermRecorded)
		h.wantNoRecord(msgForcedStartKept)
	})
}

// TestForcedTermRecordedFromTheReport pins AR13's record of a group's forced
// term: a term the current primary's latest report says its node
// force-started the group at, above the group's forced_term and not above
// the snapshot's revision, is written through the op, with the mark when
// the report shows it done, and with no mark when it is withdrawn, handed a
// zero revision, and logged `forced term recorded` with the op's revision;
// a reported term at or below the group's forced_term, or above the
// snapshot's revision, writes nothing.
func TestForcedTermRecordedFromTheReport(t *testing.T) {
	t.Run("with the mark", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withMark(h.dataGrp(), reactDataLegB)
		h.reportAt(reactMarkRevision)
		h.pass()
		calls := h.wantOps("clear_forced_start")
		if got := calls[0].mark; got.Revision != reactMarkRevision ||
			got.ActedTerm != reactMarkRevision {
			t.Fatalf("op = %+v, want the mark and its term", got)
		}
		h.wantMarkRecord(msgForcedStartCleared, reactDataLegB, "")
		rec := h.wantMarkRecord(msgForcedTermRecorded, reactDataLegB, "")
		if rec["forced_term"] != float64(reactMarkRevision) {
			t.Fatalf("record %v, want the term %d", rec, reactMarkRevision)
		}
	})

	t.Run("the mark withdrawn", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.reportAt(reactMarkRevision)
		h.setForcedTerm(reactDataGrp, reactMarkRevision)
		h.pass()
		calls := h.wantOps("clear_forced_start")
		want := model.ForcedStartRef{
			SliceId: reactSliceId, GrpId: reactDataGrp,
			ActedTerm: reactMarkRevision,
		}
		if calls[0].mark != want {
			t.Fatalf("op = %+v, want %+v", calls[0].mark, want)
		}
		recs := h.logs.withMsg(msgForcedTermRecorded)
		if len(recs) != 1 || recs[0]["grp_id"] != float64(reactDataGrp) ||
			recs[0]["forced_term"] != float64(reactMarkRevision) {
			t.Fatalf("records = %v, want one naming the group and the term",
				recs)
		}
		h.wantNoRecord(msgForcedStartCleared)
	})

	for _, tc := range []struct {
		name string
		arm  func(h *reactHarness)
	}{
		{"the term recorded", func(h *reactHarness) {
			h.dataGrp().ForcedTerm = reactMarkRevision
		}},
		{"a term below the recorded one", func(h *reactHarness) {
			h.dataGrp().ForcedTerm = reactMarkRevision + 1
		}},
		{"a term above the pool's revision", func(h *reactHarness) {
			h.setForcedTerm(reactDataGrp, reactMarkRevision+1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.reportAt(reactMarkRevision)
			h.setForcedTerm(reactDataGrp, reactMarkRevision)
			tc.arm(h)
			h.pass()
			h.wantOps()
			h.wantNoRecord(msgForcedTermRecorded)
		})
	}
}

// TestForcedStartClearWalksEveryGroup pins AR13's walk: every due mark of the
// pool's groups is cleared in one pass, the meta groups before the data
// groups.
func TestForcedStartClearWalksEveryGroup(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	withMark(h.dataGrp(), reactDataLegA)
	withMark(h.metaGrp(), reactMetaLegB)
	h.reportAt(reactMarkRevision)
	h.pass()
	calls := h.wantOps("clear_forced_start", "clear_forced_start")
	for idx, want := range []model.ForcedStartRef{
		{SliceId: reactSliceId, GrpId: reactMetaGrp, LegId: reactMetaLegB,
			Revision: reactMarkRevision, ActedTerm: reactMarkRevision},
		{SliceId: reactSliceId, GrpId: reactDataGrp, LegId: reactDataLegA,
			Revision: reactMarkRevision, ActedTerm: reactMarkRevision},
	} {
		if calls[idx].mark != want {
			t.Fatalf("clear %d = %+v, want %+v", idx, calls[idx].mark, want)
		}
	}
	if recs := h.logs.withMsg(msgForcedStartCleared); len(recs) != 2 {
		t.Fatalf("cleared records = %v, want two", recs)
	}
}

// TestForcedStartClearedAtEveryLevel pins AR13's place in the pass: the
// clear runs at every sp_level, the levels where reactions are suppressed
// included (AR3), where no reaction runs; and a deleting pool runs its drain
// step and no clear.
func TestForcedStartClearedAtEveryLevel(t *testing.T) {
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_NO_STORE, pb.SpLevel_SP_LEVEL_DISABLE,
	} {
		t.Run(level.String(), func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.state.Conf.SpLevel = level
			withMark(h.dataGrp(), reactDataLegB)
			h.reportAt(reactMarkRevision)
			// The meta group's leg A due for a repair the reactions would
			// start: it does not run here.
			h.legOf(reactMetaLegA).ErrEpoch = h.ago(9000)
			h.dnCands(reactDnD)
			h.pass()
			h.wantOps("clear_forced_start")
			h.wantMarkRecord(msgForcedStartCleared, reactDataLegB, "")
			h.wantApplied()
		})
	}

	t.Run("a deleting pool", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.state.Conf.Deleting = true
		withMark(h.dataGrp(), reactDataLegB)
		h.reportAt(reactMarkRevision)
		h.pass()
		h.wantOps("drain_cntlrs")
		h.wantNoRecord(msgForcedStartCleared)
	})
}

// TestForcedStartClearIsNotTheOneAction pins AR2's count against AR13: a
// clear and a reaction commit in one pass, the clear being no reaction.
func TestForcedStartClearIsNotTheOneAction(t *testing.T) {
	t.Run("a clear and a reaction", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withMark(h.metaGrp(), reactMetaLegA)
		h.reportAt(reactMarkRevision)
		h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
		h.dnCands(reactDnD)
		h.pass()
		calls := h.wantOps("clear_forced_start", "create_repair")
		if calls[1].grpId != reactDataGrp {
			t.Fatalf("the create went to group %d, want %d",
				calls[1].grpId, reactDataGrp)
		}
		if recs := h.logs.withMsg(msgForcedStartCleared); len(recs) != 1 {
			t.Fatalf("cleared records = %v, want one", recs)
		}
		h.wantApplied(reactionRepairCreate)
	})

}

// TestLegRepairCreateHoldsWhileAForcedStartStands pins AR8's hold on a group
// with a forced-start mark, through to its release: with the data group's
// leg A due and leg B healthy, a mark naming leg B, while the primary's
// mirror of the group runs not started with force, keeps the mark standing
// and holds the create, the record naming the mark's leg; once the report
// shows the mirror started with force at the mark's term the clear runs and
// the snapshot's mark still holds the create that pass; and the pass after
// the clear's commit creates the repair. The drive step is not held: a
// worker's STARTED repair of a group with a mark is finished.
func TestLegRepairCreateHoldsWhileAForcedStartStands(t *testing.T) {
	t.Run("the hold and its release", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
		h.dnCands(reactDnD)
		withMark(h.dataGrp(), reactDataLegB)
		h.reportAt(reactMarkRevision)
		h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		h.setActed(reactDataGrp, 0)
		h.setLegRow(reactDataLegA, pb.ResStatus_RES_STATUS_ERROR)
		h.pass()
		h.wantOps()
		h.wantNoScan()
		rec := h.wantOneSkip(reactionRepairCreate, reasonGrpForcedStart,
			reactDataGrp, reactDataLegA)
		if rec["forced_leg_id"] != float64(reactDataLegB) {
			t.Fatalf("hold %v does not name the mark's leg %d", rec,
				reactDataLegB)
		}
		h.wantNoRecord(msgForcedStartCleared)

		// The primary's mirror runs started with force at the mark's term,
		// leg B HEALTHY, and the primary reports the group force-started at
		// that term: the clear runs, and this pass's snapshot still holds
		// the mark.
		h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
		h.setForcedTerm(reactDataGrp, reactMarkRevision)
		h.setLegRow(reactDataLegB, pb.ResStatus_RES_STATUS_OK)
		h.pass()
		h.wantOps("clear_forced_start")
		if recs := h.logs.withMsg(msgReactionSkipped); len(recs) != 2 ||
			recs[1]["reason"] != reasonGrpForcedStart {
			t.Fatalf("skips = %v, want the hold again", recs)
		}

		// The clear commits, with the group's forced term; the primary
		// reports an observation at its revision, and the create runs.
		h.dataGrp().ForcedStart = nil
		h.dataGrp().ForcedTerm = reactMarkRevision
		h.reportAt(reactMarkRevision + 1)
		h.pass()
		calls := h.wantOps("clear_forced_start", "create_repair")
		if calls[1].grpId != reactDataGrp || calls[1].badLegId != reactDataLegA {
			t.Fatalf("create = %+v, want leg %d of group %d", calls[1],
				reactDataLegA, reactDataGrp)
		}
		h.wantApplied(reactionRepairCreate)
	})

	t.Run("the drive step runs", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		repName, _ := withWorkerRepair(h, pb.RepStage_REP_STAGE_STARTED, false)
		withMark(h.dataGrp(), reactNewLeg)
		h.pass()
		calls := h.wantOps("finish_repair")
		if calls[0].repName != repName {
			t.Fatalf("finish = %+v, want %s", calls[0], repName)
		}
		h.wantApplied(reactionRepairFinish)
	})
}

// TestCreatedFlagsFromTheReport pins the flags the primary's report proves: a
// group whose flag is clear and whose mirror the primary's latest report
// shows running gets Group.created through one op naming every such group
// with its slice, and a slice whose store row reads OK with its typed
// fields gets Slice.store_created, each logged with the op's revision; a
// group whose mirror does not run is not named, nor one that carries the
// flag; an op that fails is logged as kept.
func TestCreatedFlagsFromTheReport(t *testing.T) {
	setup := func(t *testing.T) *reactHarness {
		h := newReactHarness(t, reactFixture(t))
		h.inSyncAll = false
		h.dataGrp().Created = false
		h.metaGrp().Created = false
		h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
		h.setGrpRow(reactDataGrp, pb.ResStatus_RES_STATUS_OK)
		h.setPool(reactSliceId, pb.ResStatus_RES_STATUS_OK,
			poolLine(1, 100, 1, 100))
		return h
	}
	t.Run("a group that carries the flag", func(t *testing.T) {
		h := setup(t)
		h.dataGrp().Created = true
		h.slice().StoreCreated = true
		h.pass()
		if len(h.rops.created) != 0 || len(h.rops.stores) != 0 {
			t.Fatalf("writes = %v %v, want none", h.rops.created,
				h.rops.stores)
		}
	})
	t.Run("marked", func(t *testing.T) {
		h := setup(t)
		h.pass()
		if len(h.rops.created) != 1 {
			t.Fatalf("writes = %v, want one", h.rops.created)
		}
		want := model.GrpRef{SliceId: reactSliceId, GrpId: reactDataGrp}
		if got := h.rops.created[0]; len(got) != 1 || got[0] != want {
			t.Fatalf("refs = %v, want %v", got, want)
		}
		if len(h.rops.stores) != 1 ||
			!slices.Equal(h.rops.stores[0], []uint64{reactSliceId}) {
			t.Fatalf("store writes = %v, want the slice", h.rops.stores)
		}
		recs := h.logs.withMsg(msgGroupsCreated)
		if len(recs) != 1 || recs[0]["set"] != float64(1) {
			t.Fatalf("records = %v, want one naming one group", recs)
		}
		if recs := h.logs.withMsg(msgStoresCreated); len(recs) != 1 {
			t.Fatalf("records = %v, want one store record", recs)
		}
		h.wantNoRecord(msgGroupsCreatedKept)
	})
	t.Run("the op fails", func(t *testing.T) {
		h := setup(t)
		h.rops.createdErr = errors.New("etcd down")
		h.pass()
		if recs := h.logs.withMsg(msgGroupsCreatedKept); len(recs) != 1 ||
			recs[0]["reason"] != reasonOpFailed {
			t.Fatalf("records = %v, want one kept with %s", recs,
				reasonOpFailed)
		}
		h.wantNoRecord(msgGroupsCreated)
	})
}
