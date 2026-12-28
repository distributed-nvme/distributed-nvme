package worker

import (
	"errors"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The migration of a leg of the fixture's data group that the tests below
// plant: its record's name and id, and its new leg and that leg's side, on
// dn D.
const (
	migrEndName = "migr0"
	migrEndId   = uint64(77)
	migrNewLeg  = uint64(998)
	migrNewSide = uint64(999)
)

// withMigration gives the fixture a migration in state of the leg whose
// side is srcSide to a new leg on dn D.
func withMigration(
	h *reactHarness, srcSide uint64, state pb.MigrState,
) *pb.Migration {
	h.t.Helper()
	migr := &pb.Migration{
		MigrId: migrEndId, SrcSideId: srcSide, DstSideId: migrNewSide,
		State: state,
		NewLeg: &pb.Leg{LegId: migrNewLeg, SideList: []*pb.Side{{
			SideId: migrNewSide, AddrPort: reactDnD, Provisioned: true,
		}}},
	}
	h.state.Migrs = map[string]*pb.Migration{migrEndName: migr}
	h.state.Conf.MigrNameList = []string{migrEndName}
	return migr
}

// TestLegRepairEndsAGroupsMigration pins AR8's end of the migration of a
// group a bad leg is in, in its safe direction, before the leg's repair: a
// finish of a migration the mirror made whole, a cancel of one that copies,
// and nothing, with a record why, while the migration moves the bad leg
// itself or its abort runs; an aborted one is left to the drive step; the
// operator's holds come first; a refusal holds this group alone, the pass
// going on, and another failure ends the pass, its transaction maybe
// committed.
func TestLegRepairEndsAGroupsMigration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  pb.MigrState
		src    uint64
		abort  bool
		op     string
		kind   string
		reason string
	}{
		{"a copy running", pb.MigrState_MIGR_STATE_COPYING, reactSideDataB,
			false, "cancel_migration", reactionMigrationCancel, ""},
		{"a copy whole", pb.MigrState_MIGR_STATE_WHOLE, reactSideDataB,
			false, "finish_migration", reactionMigrationFinish, ""},
		{"the migration moves the bad leg", pb.MigrState_MIGR_STATE_COPYING,
			reactSideDataA, false, "", "", reasonMigrationMovesLeg},
		{"the migration's abort runs", pb.MigrState_MIGR_STATE_COPYING,
			reactSideDataB, true, "", "", reasonMigrationAborting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
			withMigration(h, tc.src, tc.state).TryToAbort = tc.abort
			if tc.abort {
				// The new leg still holds a slot: the abort has not
				// run to its end, so the state does not move yet.
				h.setGrpInfo(reactDataGrp, true, reactDataLegA,
					reactDataLegB, migrNewLeg)
			}
			h.dnCands(reactDnC)
			h.pass()
			if tc.op == "" {
				h.wantOps()
				h.wantOneSkip(reactionRepairCreate, tc.reason,
					reactDataGrp, reactDataLegA)
				return
			}
			calls := h.wantOps(tc.op)
			if calls[0].repName != migrEndName || calls[0].repId != migrEndId {
				t.Fatalf("%s %+v, want %s at %d", tc.op, calls[0],
					migrEndName, migrEndId)
			}
			rec := h.wantApplied(tc.kind)[0]
			if rec["migr_name"] != migrEndName ||
				rec["leg_id"] != float64(reactDataLegA) {
				t.Fatalf("the record %v", rec)
			}
		})
	}
	t.Run("the operator in charge", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
		withMigration(h, reactSideDataB, pb.MigrState_MIGR_STATE_COPYING)
		h.dataGrp().OperatorInCharge = true
		h.pass()
		h.wantOps()
		h.wantOneSkip(reactionRepairCreate, reasonGrpOperatorInCharge,
			reactDataGrp, reactDataLegA)
	})
	// The meta group's migration, of leg B, with the meta group's leg A bad,
	// whose id is the smaller, and data leg A bad beside it.
	metaCase := func(t *testing.T, err error) *reactHarness {
		h := newReactHarness(t, reactFixture(t))
		h.legOf(reactMetaLegA).ErrEpoch = h.ago(9000)
		withMigration(h, reactSideMetaB, pb.MigrState_MIGR_STATE_COPYING)
		h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
		h.rops.repairErr = map[string]error{migrEndName: err}
		h.dnCands(reactDnC, reactDnD)
		h.pass()
		return h
	}
	t.Run("a failure ends the pass", func(t *testing.T) {
		h := metaCase(t, errors.New("etcd down"))
		h.wantOps("cancel_migration")
	})
	t.Run("a refusal goes on to the next leg", func(t *testing.T) {
		h := metaCase(t, &model.ErrPrecondition{
			Op: "CancelMigration", Reason: model.ReasonMigrationGone})
		ops := h.rops.allCalls()
		if len(ops) != 2 || ops[0].op != "cancel_migration" ||
			ops[1].op != "create_repair" ||
			ops[1].badLegId != reactDataLegA {
			t.Fatalf("ops %+v, want the refused cancel, then data leg A's "+
				"create", ops)
		}
	})
}

// TestMigrationStateMovedFromTheMirror pins the migration's state move: a
// COPYING migration whose group's mirror the primary's latest report shows
// running with the new leg HEALTHY and the moved leg in no slot moves to
// WHOLE; one whose new leg holds no slot while its abort flag is set, by a
// report that answers a request carrying the flag, moves to ABORTED; a
// new leg that fills, a moved leg still in a slot, a flag the report does not
// answer and no report move nothing; a failed write logs `migration state
// kept`.
func TestMigrationStateMovedFromTheMirror(t *testing.T) {
	// mirror installs the data group's reading: leg A and the slots given.
	mirror := func(h *reactHarness, slots ...*pb.MirrorInfo_Slot) {
		h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		info := h.w.cntlrs[reactCntlrA].driver.lastInfo.
			GrpIdToMirrorInfo[reactDataGrp]
		info.SlotList = info.SlotList[:1]
		info.SlotList[0].State = pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
		info.SlotList = append(info.SlotList, slots...)
	}
	slot := func(legId uint64, state pb.MirrorSlotState) *pb.MirrorInfo_Slot {
		return &pb.MirrorInfo_Slot{Slot: 2, LegId: legId, State: state}
	}
	healthy := pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
	filling := pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING
	t.Run("whole", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withMigration(h, reactSideDataB, pb.MigrState_MIGR_STATE_COPYING)
		mirror(h, slot(migrNewLeg, healthy))
		h.pass()
		calls := h.wantOps("set_migration_state")
		if calls[0].repName != migrEndName ||
			calls[0].migrState != pb.MigrState_MIGR_STATE_WHOLE {
			t.Fatalf("move %+v, want %s to WHOLE", calls[0], migrEndName)
		}
		if recs := h.logs.withMsg(msgMigrationStateMoved); len(recs) != 1 ||
			recs[0]["state"] != pb.MigrState_MIGR_STATE_WHOLE.String() {
			t.Fatalf("records %v", recs)
		}
	})
	t.Run("aborted", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withMigration(h, reactSideDataB,
			pb.MigrState_MIGR_STATE_COPYING).TryToAbort = true
		mirror(h, slot(reactDataLegB, healthy))
		h.pass()
		calls := h.wantOps("set_migration_state")
		if calls[0].migrState != pb.MigrState_MIGR_STATE_ABORTED {
			t.Fatalf("move %+v, want ABORTED", calls[0])
		}
	})
	for _, tc := range []struct {
		name string
		arm  func(h *reactHarness, migr *pb.Migration)
	}{
		{"the new leg filling", func(h *reactHarness, _ *pb.Migration) {
			mirror(h, slot(migrNewLeg, filling))
		}},
		{"the moved leg still in a slot", func(h *reactHarness,
			_ *pb.Migration) {
			mirror(h, slot(reactDataLegB, healthy),
				&pb.MirrorInfo_Slot{Slot: 3, LegId: migrNewLeg,
					State: healthy})
		}},
		{"no slot, no flag", func(h *reactHarness, _ *pb.Migration) {
			mirror(h, slot(reactDataLegB, healthy))
		}},
		{"no slot, a report older than the flag", func(h *reactHarness,
			migr *pb.Migration) {
			migr.TryToAbort = true
			mirror(h, slot(reactDataLegB, healthy))
			h.state.SpRevision = reactMarkRevision
			h.w.cntlrs[reactCntlrA].driver.infoRev = reactMarkRevision - 1
		}},
		{"no report", func(h *reactHarness, _ *pb.Migration) {
			h.inSyncAll = false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			migr := withMigration(h, reactSideDataB,
				pb.MigrState_MIGR_STATE_COPYING)
			tc.arm(h, migr)
			h.pass()
			h.wantOps()
			h.wantNoRecord(msgMigrationStateMoved)
		})
	}
	t.Run("the write fails", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		withMigration(h, reactSideDataB, pb.MigrState_MIGR_STATE_COPYING)
		mirror(h, slot(migrNewLeg, healthy))
		h.rops.stageErr = errors.New("etcd down")
		h.pass()
		h.wantOps("set_migration_state")
		if recs := h.logs.withMsg(msgMigrationStateKept); len(recs) != 1 ||
			recs[0]["reason"] != reasonOpFailed {
			t.Fatalf("records %v, want one kept with %s", recs,
				reasonOpFailed)
		}
	})
}

// TestAbortedMigrationDeleted pins the drive step's delete of an ABORTED
// migration: model.CancelMigration gives its new leg's extents back, with a
// `reaction applied` record that names it, and it is the pass's one action.
func TestAbortedMigrationDeleted(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	withMigration(h, reactSideDataB, pb.MigrState_MIGR_STATE_ABORTED)
	h.pass()
	calls := h.wantOps("cancel_migration")
	if calls[0].repName != migrEndName || calls[0].repId != migrEndId {
		t.Fatalf("cancel %+v, want %s", calls[0], migrEndName)
	}
	rec := h.wantApplied(reactionMigrationCancel)[0]
	if rec["migr_name"] != migrEndName {
		t.Fatalf("the record %v", rec)
	}
}
