package model

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The repair operations on the MD6 fixture: a repair of the data group's leg
// B by a new leg on dn-c, which the mirror's replace fills from the group's
// healthy leg; the finish puts the new leg in leg B's place and gives leg B's
// side back. Every refusal is checked to have written nothing at all, by the
// store's revision.

// The repair fixture's names and times.
const (
	opsRepName = "rep0"
	// opsBadEpoch is the err_epoch that makes leg B a bad leg.
	opsBadEpoch = uint64(4000)
	// opsWorkerEpoch is the time in the name of the sp worker's repair.
	opsWorkerEpoch = uint64(8000)
	// opsDnE is a fifth DN, outside the fixture.
	opsDnE = "dn-e:9000"
)

// opsWorkerRepName is the name of the sp worker's repair of the data group,
// which carries the reserved prefix.
var opsWorkerRepName = common.WorkerRepName(
	opsSpId, opsDataGrpId, opsWorkerEpoch)

// setLegErr stamps one slice leg's err_epoch directly, bypassing the op.
func (e *opsEnv) setLegErr(legId uint64, epoch uint64) {
	e.t.Helper()
	slice := e.slice()
	findLeg(slice, legId).ErrEpoch = epoch
	mustPut(e.t, e.cli, SliceKey(e.cid, opsSpId, opsSliceId), slice)
}

// repair reads one Repair of the fixture SP.
func (e *opsEnv) repair(name string) *pb.Repair {
	e.t.Helper()
	rep := &pb.Repair{}
	e.get(RepairKey(e.cid, opsSpId, name), rep)
	return rep
}

// freshLeg is a new leg on addrPort for the data group, planned now.
func (e *opsEnv) freshLeg(addrPort string) NewLegPick {
	e.t.Helper()
	return NewLegPick{
		Dn:         e.dnCand(addrPort),
		GrpDnAddrs: e.grpDnAddrs(opsDataGrpId),
	}
}

// createRepair marks leg B bad and creates opsRepName for it on the data
// group with a new leg on dn-c, failing the test on any error; it returns
// the rep_id and the new leg's id.
func (e *opsEnv) createRepair() (uint64, uint64) {
	e.t.Helper()
	return e.createRepairNamed(opsRepName)
}

// createRepairNamed is createRepair under the name repName.
func (e *opsEnv) createRepairNamed(repName string) (uint64, uint64) {
	e.t.Helper()
	e.setLegErr(opsDataLegB, opsBadEpoch)
	repId, legId, err := CreateRepair(
		e.ctx, e.cli, e.cid, opsShard, opsSpId, opsSpName, noExpectRev,
		repName, opsSliceId, opsDataGrpId, opsDataLegB, e.freshLeg(opsDnC),
		e.cc,
	)
	if err != nil {
		e.t.Fatalf("CreateRepair %s: %v", repName, err)
	}
	return repId, legId
}

// toStage moves the repair name to stage through the ops: the abort flag
// first for ABORTED.
func (e *opsEnv) toStage(name string, repId uint64, stage pb.RepStage) {
	e.t.Helper()
	if stage == pb.RepStage_REP_STAGE_ABORTED {
		if _, err := SetRepairAbort(e.ctx, e.cli, e.cid, opsShard, opsSpId,
			opsSpName, noExpectRev, name); err != nil {
			e.t.Fatalf("SetRepairAbort: %v", err)
		}
	}
	if err := SetRepairStage(e.ctx, e.cli, e.cid, opsShard, opsSpId,
		opsSpName, name, repId, stage); err != nil {
		e.t.Fatalf("SetRepairStage %v: %v", stage, err)
	}
}

// wantNoWrite asserts that err is a precondition of op with reason and that
// the store's revision has not moved from before: the op wrote nothing.
func (e *opsEnv) wantNoWrite(err error, op string, reason string, before int64) {
	e.t.Helper()
	precondition := wantPrecondition(e.t, err, op)
	if precondition.Reason != reason {
		e.t.Errorf("Reason: got %q, want %q", precondition.Reason, reason)
	}
	if got := e.storeRev(); got != before {
		e.t.Errorf("the refusal wrote: store revision %d, want %d",
			got, before)
	}
}

// TestCreateRepair is a repair's create: three ids from next_id in the order
// rep_id, leg id, side id; the new leg on the pick, with the next free
// leg_idx and an unprovisioned side carrying its DN's dn_id; the group's
// rep_name and the pool's list; the pick charged the group's ext_cnt and
// pointed at the new leg; one SpRev bump and one DnRev bump; the group's
// legs untouched until the finish.
func TestCreateRepair(t *testing.T) {
	env := newOpsEnv(t)
	before := struct{ spRev, dnCRev uint64 }{env.spRev(), env.dnRev(opsDnC)}
	repId, legId := env.createRepair()
	if repId != opsNextId || legId != opsNextId+1 {
		t.Errorf("rep_id %d, new leg %d, want %d and %d from next_id",
			repId, legId, opsNextId, opsNextId+1)
	}
	if got := env.spConf().GetNextId(); got != opsNextId+3 {
		t.Errorf("next_id: got %d, want %d", got, opsNextId+3)
	}
	want := &pb.Repair{
		RepId:    opsNextId,
		GrpId:    opsDataGrpId,
		RepStage: pb.RepStage_REP_STAGE_CREATED,
		NewLegList: []*pb.Leg{{
			LegId:    opsNextId + 1,
			LegIdx:   2,
			SideList: []*pb.Side{opsSide(opsNextId+2, opsDnC, false)},
		}},
		BadLegIdList: []uint64{opsDataLegB},
		SliceId:      opsSliceId,
	}
	if got := env.repair(opsRepName); !proto.Equal(got, want) {
		t.Errorf("repair: got %v, want %v", got, want)
	}
	grp := findGroup(env.slice(), opsDataGrpId)
	if grp.GetRepName() != opsRepName {
		t.Errorf("rep_name: got %q, want %q", grp.GetRepName(), opsRepName)
	}
	if len(grp.GetLegList()) != 2 ||
		grp.GetLegList()[1].GetLegId() != opsDataLegB {
		t.Errorf("leg_list moved before the finish: %v", grp.GetLegList())
	}
	if got := env.spConf().GetRepairNameList(); !equalStrings(
		got, []string{opsRepName}) {
		t.Errorf("repair_name_list: got %v", got)
	}
	dn := env.dn(opsDnC)
	if dn.GetFreeExtCnt() != opsDnFree-opsDataExtCnt {
		t.Errorf("dn-c free_ext_cnt: got %d, want %d",
			dn.GetFreeExtCnt(), opsDnFree-opsDataExtCnt)
	}
	wantPtr := &pb.SidePointer{
		SpId: opsSpId, LegId: opsNextId + 1, SideId: opsNextId + 2,
	}
	if len(dn.GetSidePtrList()) != 1 ||
		!proto.Equal(dn.GetSidePtrList()[0], wantPtr) {
		t.Errorf("dn-c side_ptr_list: got %v, want %v",
			dn.GetSidePtrList(), wantPtr)
	}
	if got := env.dnRev(opsDnC); got != before.dnCRev+1 {
		t.Errorf("dn-c rev: got %d, want %d", got, before.dnCRev+1)
	}
	if got := env.spRev(); got != before.spRev+1 {
		t.Errorf("SpRev: got %d, want %d", got, before.spRev+1)
	}
}

// repairCall is one CreateRepair call of a precondition case.
type repairCall struct {
	name      string
	sliceId   uint64
	grpId     uint64
	badLeg    uint64
	newLeg    NewLegPick
	expectRev uint64
}

func (c *repairCall) run(env *opsEnv) error {
	_, _, err := CreateRepair(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, c.expectRev,
		c.name, c.sliceId, c.grpId, c.badLeg, c.newLeg, env.cc,
	)
	return err
}

// TestCreateRepairPreconditions is every refusal of CreateRepair, each with
// nothing written: the call is leg B of the data group, marked bad, with a
// new leg on dn-c planned before the case's setup, which changes the store
// or the call.
func TestCreateRepairPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv, call *repairCall)
		reason string
	}{
		{"a listed name", func(env *opsEnv, _ *repairCall) {
			conf := env.spConf()
			conf.RepairNameList = []string{opsRepName}
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, ReasonRepairExists},
		{"a key without its name", func(env *opsEnv, _ *repairCall) {
			mustPut(env.t, env.cli, RepairKey(env.cid, opsSpId, opsRepName),
				&pb.Repair{RepId: 1})
		}, ReasonRepairExists},
		{"slice not found", func(_ *opsEnv, call *repairCall) {
			call.sliceId = 9999
		}, "slice not found"},
		{"group not found", func(_ *opsEnv, call *repairCall) {
			call.grpId = 9999
		}, "group not found"},
		{"a group with a repair", func(env *opsEnv, _ *repairCall) {
			slice := env.slice()
			findGroup(slice, opsDataGrpId).RepName = "other"
			mustPut(env.t, env.cli,
				SliceKey(env.cid, opsSpId, opsSliceId), slice)
		}, ReasonGrpHasRepair},
		{"a group with a migration", func(env *opsEnv, _ *repairCall) {
			env.putMigration(opsDataSideA, opsDnD,
				pb.MigrState_MIGR_STATE_COPYING)
		}, ReasonGrpHasMigration},
		{"a reserved name under the operator-in-charge flag",
			func(env *opsEnv, call *repairCall) {
				env.putOperatorInCharge(opsDataGrpId, "")
				call.name = opsWorkerRepName
			}, ReasonGrpOperatorInCharge},
		// The flag is the lasting cause, so it is named ahead of the
		// group's repair; an operator's name is never refused for it.
		{"a reserved name under the flag, with a repair",
			func(env *opsEnv, call *repairCall) {
				env.putOperatorInCharge(opsDataGrpId, "other")
				call.name = opsWorkerRepName
			}, ReasonGrpOperatorInCharge},
		{"an operator's name under the flag, with a repair",
			func(env *opsEnv, _ *repairCall) {
				env.putOperatorInCharge(opsDataGrpId, "other")
			}, ReasonGrpHasRepair},
		{"a reserved name under the flag where reactions stop",
			func(env *opsEnv, call *repairCall) {
				env.putOperatorInCharge(opsDataGrpId, "")
				env.setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
				call.name = opsWorkerRepName
			}, reasonRepairLevelReactions},
		{"bad leg not found", func(_ *opsEnv, call *repairCall) {
			call.badLeg = opsMetaLegB
		}, "bad leg not found"},
		{"a bad leg with two sides", func(env *opsEnv, _ *repairCall) {
			slice := env.slice()
			leg := findLeg(slice, opsDataLegB)
			leg.SideList = append(leg.SideList,
				opsSide(opsDataSideB+100, opsDnD, false))
			mustPut(env.t, env.cli,
				SliceKey(env.cid, opsSpId, opsSliceId), slice)
		}, "bad leg has no single side"},
		{"a healthy bad leg", func(env *opsEnv, _ *repairCall) {
			env.setLegErr(opsDataLegB, 0)
		}, "bad leg is healthy: use a migration"},
		{"a gain the plan did not hold", func(env *opsEnv, call *repairCall) {
			call.newLeg.GrpDnAddrs = []string{opsDnA}
		}, ReasonCandidateChanged},
		{"dn already in the group", func(env *opsEnv, call *repairCall) {
			call.newLeg = env.freshLeg(opsDnA)
		}, "dn already in the group"},
		{"group is empty", func(env *opsEnv, _ *repairCall) {
			slice := env.slice()
			findGroup(slice, opsDataGrpId).ExtCnt = 0
			mustPut(env.t, env.cli,
				SliceKey(env.cid, opsSpId, opsSliceId), slice)
		}, "group is empty"},
		{"the pick's dn_conf deleted", func(env *opsEnv, _ *repairCall) {
			env.delKey(DnConfKey(env.cid, opsDnC))
		}, ReasonCandidateChanged},
		{"the pick's dn not formatted", func(env *opsEnv, _ *repairCall) {
			dn := env.dn(opsDnC)
			dn.Formatted = false
			mustPut(env.t, env.cli, DnConfKey(env.cid, opsDnC), dn)
		}, ReasonCandidateChanged},
		{"an operator's name where no mirror is built",
			func(env *opsEnv, _ *repairCall) {
				env.setLevel(pb.SpLevel_SP_LEVEL_NO_MIRROR)
			}, reasonRepairLevelNoMirror},
		{"a reserved name where reactions stop",
			func(env *opsEnv, call *repairCall) {
				env.setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
				call.name = opsWorkerRepName
			}, reasonRepairLevelReactions},
		{"sp deleting", func(env *opsEnv, _ *repairCall) {
			env.setDeleting()
		}, "sp deleting"},
		// The deleting gate (loadSpConfAnyLevel) comes before the level
		// gate (checkCreateRepairLevel).
		{"sp deleting at a level that refuses", func(env *opsEnv, _ *repairCall) {
			env.setLevel(pb.SpLevel_SP_LEVEL_DISABLE)
			env.setDeleting()
		}, "sp deleting"},
		{"stale revision", func(_ *opsEnv, call *repairCall) {
			call.expectRev = 99
		}, ReasonStaleRevision},
		{"an invalid stored cluster conf", func(env *opsEnv, _ *repairCall) {
			env.cc.DnBinConf.ExtentSize = 0
		}, "invalid stored conf: dn_bin_conf.extent_size is zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.setLegErr(opsDataLegB, opsBadEpoch)
			call := &repairCall{
				name:    opsRepName,
				sliceId: opsSliceId,
				grpId:   opsDataGrpId,
				badLeg:  opsDataLegB,
				newLeg:  env.freshLeg(opsDnC),
			}
			tc.setup(env, call)
			before := env.storeRev()
			env.wantNoWrite(call.run(env), opCreateRepair, tc.reason, before)
		})
	}
}

// TestCreateRepairLevelGate pins the level each kind of name is refused
// from: the worker's where reactions stop, an operator's where no mirror is
// built, so an operator still repairs a group at NO_STORE.
func TestCreateRepairLevelGate(t *testing.T) {
	if got := CreateRepairLevelGate(opsWorkerRepName); got !=
		pb.SpLevel_SP_LEVEL_NO_STORE {
		t.Errorf("the worker's gate: %v", got)
	}
	if got := CreateRepairLevelGate(opsRepName); got !=
		pb.SpLevel_SP_LEVEL_NO_MIRROR {
		t.Errorf("an operator's gate: %v", got)
	}
	env := newOpsEnv(t)
	env.setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
	if _, legId := env.createRepair(); legId == 0 {
		t.Error("an operator's repair at NO_STORE took no leg")
	}
}

// TestFinishRepair: the new leg takes leg B's place and leg_idx in
// leg_list, keeping its id, side and health; leg B's side goes back to dn-b,
// its pointer out and the group's ext_cnt in, with one DnRev bump; a
// forced-start mark and the lineage confirmations of leg B go; the record,
// its list entry and the group's rep_name go; SpRev is bumped once.
func TestFinishRepair(t *testing.T) {
	env := newOpsEnv(t)
	env.chargeFixture()
	repId, legId := env.createRepair()
	env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_STARTED)
	slice := env.slice()
	grp := findGroup(slice, opsDataGrpId)
	grp.ForcedStart = &pb.ForcedStart{LegId: opsDataLegB, Revision: 3}
	grp.LineageOkList = []*pb.LineageOk{
		{LegId: opsDataLegB, ForcedTerm: 3, ForcedGeneration: 9, Revision: 4},
		{LegId: opsDataLegA, ForcedTerm: 3, ForcedGeneration: 9, Revision: 5},
	}
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	newLeg := env.repair(opsRepName).GetNewLegList()[0]
	dnB, dnBRev := env.dn(opsDnB), env.dnRev(opsDnB)
	revBefore := env.spRev()

	done, err := FinishRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, repId, env.cc)
	if err != nil {
		t.Fatalf("FinishRepair: %v", err)
	}
	if done != repId {
		t.Errorf("rep_id %d, want %d", done, repId)
	}
	grp = findGroup(env.slice(), opsDataGrpId)
	placed := proto.Clone(newLeg).(*pb.Leg)
	placed.LegIdx = 1
	if len(grp.GetLegList()) != 2 ||
		!proto.Equal(grp.GetLegList()[1], placed) ||
		grp.GetLegList()[1].GetLegId() != legId {
		t.Errorf("leg_list: got %v, want leg A then %v", grp.GetLegList(),
			placed)
	}
	if grp.GetRepName() != "" || grp.GetForcedStart() != nil {
		t.Errorf("rep_name %q, mark %v: want both gone", grp.GetRepName(),
			grp.GetForcedStart())
	}
	if len(grp.GetLineageOkList()) != 1 ||
		grp.GetLineageOkList()[0].GetLegId() != opsDataLegA {
		t.Errorf("lineage confirmations: %v, want leg A's alone",
			grp.GetLineageOkList())
	}
	if env.exists(RepairKey(env.cid, opsSpId, opsRepName)) ||
		len(env.spConf().GetRepairNameList()) != 0 {
		t.Errorf("the repair's record or name survived the finish")
	}
	dn := env.dn(opsDnB)
	if dn.GetFreeExtCnt() != dnB.GetFreeExtCnt()+opsDataExtCnt {
		t.Errorf("dn-b free_ext_cnt %d, want %d", dn.GetFreeExtCnt(),
			dnB.GetFreeExtCnt()+opsDataExtCnt)
	}
	for _, ptr := range dn.GetSidePtrList() {
		if ptr.GetSideId() == opsDataSideB {
			t.Errorf("leg B's side pointer survived the finish")
		}
	}
	if got := env.dnRev(opsDnB); got != dnBRev+1 {
		t.Errorf("dn-b rev %d, want %d", got, dnBRev+1)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev %d, want %d", got, revBefore+1)
	}
}

// TestFinishRepairPreconditions: every refusal of the finish writes nothing.
func TestFinishRepairPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stage  pb.RepStage
		setup  func(env *opsEnv)
		repN   string
		expect uint64
		reason string
	}{
		{name: "a CREATED repair", stage: pb.RepStage_REP_STAGE_CREATED,
			reason: "repair stage is REP_STAGE_CREATED"},
		{name: "an ABORTED repair", stage: pb.RepStage_REP_STAGE_ABORTED,
			reason: "repair stage is REP_STAGE_ABORTED"},
		{name: "repair not found", stage: pb.RepStage_REP_STAGE_STARTED,
			repN: "none", reason: ReasonRepairNotFound},
		{name: "repair record missing", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				env.delKey(RepairKey(env.cid, opsSpId, opsRepName))
			}, reason: "repair record missing"},
		{name: "a group that names another repair",
			stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				slice := env.slice()
				findGroup(slice, opsDataGrpId).RepName = "other"
				mustPut(env.t, env.cli,
					SliceKey(env.cid, opsSpId, opsSliceId), slice)
			}, reason: "group does not name the repair"},
		{name: "group not found", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				rep := env.repair(opsRepName)
				rep.GrpId = 9999
				mustPut(env.t, env.cli,
					RepairKey(env.cid, opsSpId, opsRepName), rep)
			}, reason: "group not found"},
		{name: "two bad legs", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				rep := env.repair(opsRepName)
				rep.BadLegIdList = append(rep.BadLegIdList, opsDataLegA)
				mustPut(env.t, env.cli,
					RepairKey(env.cid, opsSpId, opsRepName), rep)
			}, reason: "repair has no single bad leg"},
		{name: "no new leg", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				rep := env.repair(opsRepName)
				rep.NewLegList = nil
				mustPut(env.t, env.cli,
					RepairKey(env.cid, opsSpId, opsRepName), rep)
			}, reason: "repair has no single new leg"},
		{name: "bad leg gone", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				rep := env.repair(opsRepName)
				rep.BadLegIdList = []uint64{9999}
				mustPut(env.t, env.cli,
					RepairKey(env.cid, opsSpId, opsRepName), rep)
			}, reason: "old leg not found"},
		{name: "a bad leg with two sides", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				slice := env.slice()
				leg := findLeg(slice, opsDataLegB)
				leg.SideList = append(leg.SideList,
					opsSide(opsDataSideB+100, opsDnD, false))
				mustPut(env.t, env.cli,
					SliceKey(env.cid, opsSpId, opsSliceId), slice)
			}, reason: "old leg has no single side"},
		{name: "sp deleting", stage: pb.RepStage_REP_STAGE_STARTED,
			setup:  func(env *opsEnv) { env.setDeleting() },
			reason: "sp deleting"},
		{name: "sp id changed", stage: pb.RepStage_REP_STAGE_STARTED,
			setup: func(env *opsEnv) {
				conf := env.spConf()
				conf.SpId = opsSpId + 1
				mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			}, reason: "sp id changed"},
		// The stored conf is gated ahead of everything, for the bins of
		// the capacity keys the release of the bad leg's side maintains.
		{name: "an invalid stored conf", stage: pb.RepStage_REP_STAGE_STARTED,
			setup:  func(env *opsEnv) { env.cc.DnBinConf.ExtentSize = 0 },
			reason: "invalid stored conf: dn_bin_conf.extent_size is zero"},
		{name: "stale revision", stage: pb.RepStage_REP_STAGE_STARTED,
			expect: 99, reason: ReasonStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			repId, _ := env.createRepair()
			if tc.stage != pb.RepStage_REP_STAGE_CREATED {
				env.toStage(opsRepName, repId, tc.stage)
			}
			if tc.setup != nil {
				tc.setup(env)
			}
			name := opsRepName
			if tc.repN != "" {
				name = tc.repN
			}
			before := env.storeRev()
			_, err := FinishRepair(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, tc.expect, name, repId, env.cc)
			env.wantNoWrite(err, opFinishRepair, tc.reason, before)
		})
	}
}

// TestFinishRepairPinsTheRepairId: the finish takes the rep_id its caller
// read. A repair cancelled and created again under its name between the
// caller's read and the finish is another record, so the finish with the
// first rep_id is refused with "repair id changed", ahead of the stage, and
// writes nothing; with the new rep_id, once the new repair is STARTED, it is
// taken.
func TestFinishRepairPinsTheRepairId(t *testing.T) {
	env := newOpsEnv(t)
	env.chargeFixture()
	firstId, _ := env.createRepair()
	env.toStage(opsRepName, firstId, pb.RepStage_REP_STAGE_ABORTED)
	if _, err := CancelRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, env.cc); err != nil {
		t.Fatalf("CancelRepair: %v", err)
	}
	secondId, _ := env.createRepair()
	if secondId == firstId {
		t.Fatalf("the repair made again kept rep_id %d", firstId)
	}

	// The new repair is CREATED: the changed id is refused ahead of the
	// stage.
	before := env.storeRev()
	_, err := FinishRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, firstId, env.cc)
	env.wantNoWrite(err, opFinishRepair, "repair id changed", before)

	env.toStage(opsRepName, secondId, pb.RepStage_REP_STAGE_STARTED)
	before = env.storeRev()
	_, err = FinishRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, firstId, env.cc)
	env.wantNoWrite(err, opFinishRepair, "repair id changed", before)

	done, err := FinishRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, secondId, env.cc)
	if err != nil {
		t.Fatalf("FinishRepair with the new rep_id: %v", err)
	}
	if done != secondId {
		t.Errorf("rep_id %d, want %d", done, secondId)
	}
	if env.exists(RepairKey(env.cid, opsSpId, opsRepName)) {
		t.Errorf("the repair's record survived the finish")
	}
}

// TestRepairOpsAtAnyLevel: every repair operation but the create takes a
// pool at every level, those where reactions stop and no mirror is built
// included (loadSpConfAnyLevel): the finish, the cancel, the abort, the
// stage move, the provisioned flip, the forced start's cancel and clear, and
// a person's confirmation of a wipe each succeed at SP_LEVEL_DISABLE.
// TestForceStartGroupLevels holds the levels of the forced start's write,
// TestCreateRepairLevelGate the create's, and TestMigrationOpsAtAnyLevel
// the migration operations'.
func TestRepairOpsAtAnyLevel(t *testing.T) {
	disable := func(env *opsEnv) { env.setLevel(pb.SpLevel_SP_LEVEL_DISABLE) }
	for _, tc := range []struct {
		name string
		run  func(env *opsEnv) error
	}{
		{"FinishRepair", func(env *opsEnv) error {
			repId, _ := env.createRepair()
			env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_STARTED)
			disable(env)
			_, err := FinishRepair(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, noExpectRev, opsRepName, repId, env.cc)
			return err
		}},
		{"CancelRepair", func(env *opsEnv) error {
			repId, _ := env.createRepair()
			env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_ABORTED)
			disable(env)
			_, err := CancelRepair(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, noExpectRev, opsRepName, env.cc)
			return err
		}},
		{"SetRepairAbort", func(env *opsEnv) error {
			env.createRepair()
			disable(env)
			_, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, noExpectRev, opsRepName)
			if err == nil && !env.repair(opsRepName).GetTryToAbort() {
				env.t.Errorf("the abort flag is not set")
			}
			return err
		}},
		{"SetRepairStage", func(env *opsEnv) error {
			repId, _ := env.createRepair()
			disable(env)
			return SetRepairStage(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, opsRepName, repId,
				pb.RepStage_REP_STAGE_STARTED)
		}},
		{"FlipRepairProvisioned", func(env *opsEnv) error {
			repId, legId := env.createRepair()
			disable(env)
			flipped, _, err := FlipRepairProvisioned(env.ctx, env.cli,
				env.cid, opsShard, opsSpId, opsSpName, RepairSideRef{
					RepName: opsRepName, RepId: repId, LegId: legId,
					SideId: legId + 1,
				})
			if err == nil && !flipped {
				env.t.Errorf("the flip skipped the side")
			}
			return err
		}},
		{"ForceStartGroup's cancel", func(env *opsEnv) error {
			env.mustForceStart(opsDataGrpId, opsDataLegA)
			disable(env)
			_, err := env.forceStartLegs(opsDataGrpId, 0, nil, true, nil)
			if err == nil && env.mark(opsDataGrpId) != nil {
				env.t.Errorf("the cancel left the mark")
			}
			return err
		}},
		{"ClearForcedStart", func(env *opsEnv) error {
			revision := env.mustForceStart(opsDataGrpId, opsDataLegA)
			disable(env)
			cleared, _, err := ClearForcedStart(env.ctx, env.cli, env.cid,
				opsShard, opsSpId, opsSpName, ForcedStartRef{
					SliceId: opsSliceId, GrpId: opsDataGrpId,
					LegId: opsDataLegA, Revision: revision,
					ActedTerm: revision,
				})
			if err == nil && !cleared {
				env.t.Errorf("the clear skipped the mark")
			}
			return err
		}},
		{"ConfirmLegWipe", func(env *opsEnv) error {
			disable(env)
			_, err := env.confirmWipe(opsDataLegB, 5, 7)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			if err := tc.run(env); err != nil {
				t.Fatalf("%s at SP_LEVEL_DISABLE: %v", tc.name, err)
			}
		})
	}
}

// TestCancelRepair: the ABORTED repair's new leg goes back to dn-c, its
// pointer out and the group's ext_cnt in, a lineage confirmation of it goes,
// the record and its name go, the group's rep_name is cleared, and leg B
// stays in the group.
func TestCancelRepair(t *testing.T) {
	env := newOpsEnv(t)
	repId, legId := env.createRepair()
	env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_ABORTED)
	slice := env.slice()
	findGroup(slice, opsDataGrpId).LineageOkList = []*pb.LineageOk{
		{LegId: legId, ForcedTerm: 3, ForcedGeneration: 9, Revision: 4}}
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	dnCRev := env.dnRev(opsDnC)
	revBefore := env.spRev()
	done, err := CancelRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, env.cc)
	if err != nil || done != repId {
		t.Fatalf("CancelRepair: %d, %v", done, err)
	}
	dn := env.dn(opsDnC)
	if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
		t.Errorf("dn-c: free %d, pointers %v; want all back",
			dn.GetFreeExtCnt(), dn.GetSidePtrList())
	}
	if got := env.dnRev(opsDnC); got != dnCRev+1 {
		t.Errorf("dn-c rev %d, want %d", got, dnCRev+1)
	}
	grp := findGroup(env.slice(), opsDataGrpId)
	if grp.GetRepName() != "" || len(grp.GetLineageOkList()) != 0 ||
		legIdxIn(grp.GetLegList(), opsDataLegB) != 1 {
		t.Errorf("group after the cancel: %v", grp)
	}
	if env.exists(RepairKey(env.cid, opsSpId, opsRepName)) ||
		len(env.spConf().GetRepairNameList()) != 0 {
		t.Errorf("the repair's record or name survived the cancel")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev %d, want %d", got, revBefore+1)
	}
}

// TestCancelRepairPreconditions is every refusal of CancelRepair, each with
// nothing written: a repair that is not ABORTED is refused with its stage.
func TestCancelRepairPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stage  pb.RepStage
		setup  func(env *opsEnv)
		repN   string
		expect uint64
		reason string
	}{
		{name: "a CREATED repair", stage: pb.RepStage_REP_STAGE_CREATED,
			reason: "repair stage is REP_STAGE_CREATED"},
		{name: "a STARTED repair", stage: pb.RepStage_REP_STAGE_STARTED,
			reason: "repair stage is REP_STAGE_STARTED"},
		// The stored conf is gated ahead of everything, for the bins of
		// the capacity keys the release of the new leg's side maintains.
		{name: "an invalid stored conf", stage: pb.RepStage_REP_STAGE_ABORTED,
			setup:  func(env *opsEnv) { env.cc.DnBinConf.ExtentSize = 0 },
			reason: "invalid stored conf: dn_bin_conf.extent_size is zero"},
		{name: "sp deleting", stage: pb.RepStage_REP_STAGE_ABORTED,
			setup:  func(env *opsEnv) { env.setDeleting() },
			reason: "sp deleting"},
		{name: "sp id changed", stage: pb.RepStage_REP_STAGE_ABORTED,
			setup: func(env *opsEnv) {
				conf := env.spConf()
				conf.SpId = opsSpId + 1
				mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			}, reason: "sp id changed"},
		{name: "repair not found", stage: pb.RepStage_REP_STAGE_ABORTED,
			repN: "none", reason: ReasonRepairNotFound},
		{name: "a name the pool does not list",
			stage: pb.RepStage_REP_STAGE_ABORTED,
			setup: func(env *opsEnv) {
				conf := env.spConf()
				conf.RepairNameList = nil
				mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			}, reason: ReasonRepairNotFound},
		{name: "repair record missing", stage: pb.RepStage_REP_STAGE_ABORTED,
			setup: func(env *opsEnv) {
				env.delKey(RepairKey(env.cid, opsSpId, opsRepName))
			}, reason: "repair record missing"},
		{name: "a group that names another repair",
			stage: pb.RepStage_REP_STAGE_ABORTED,
			setup: func(env *opsEnv) {
				slice := env.slice()
				findGroup(slice, opsDataGrpId).RepName = "other"
				mustPut(env.t, env.cli,
					SliceKey(env.cid, opsSpId, opsSliceId), slice)
			}, reason: "group does not name the repair"},
		{name: "slice not found", stage: pb.RepStage_REP_STAGE_ABORTED,
			setup: func(env *opsEnv) {
				rep := env.repair(opsRepName)
				rep.SliceId = 9999
				mustPut(env.t, env.cli,
					RepairKey(env.cid, opsSpId, opsRepName), rep)
			}, reason: "slice not found"},
		{name: "stale revision", stage: pb.RepStage_REP_STAGE_ABORTED,
			expect: 99, reason: ReasonStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			repId, _ := env.createRepair()
			if tc.stage != pb.RepStage_REP_STAGE_CREATED {
				env.toStage(opsRepName, repId, tc.stage)
			}
			if tc.setup != nil {
				tc.setup(env)
			}
			name := opsRepName
			if tc.repN != "" {
				name = tc.repN
			}
			before := env.storeRev()
			_, err := CancelRepair(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, tc.expect, name, env.cc)
			env.wantNoWrite(err, opCancelRepair, tc.reason, before)
		})
	}
}

// TestSetRepairAbort: the flag goes on a CREATED or a STARTED repair with
// one SpRev bump, a repeat writes nothing, an ABORTED repair is refused, and
// a flag is refused while the group's forced-start mark names the new leg,
// as its leg or as a further leg.
func TestSetRepairAbort(t *testing.T) {
	for _, stage := range []pb.RepStage{
		pb.RepStage_REP_STAGE_CREATED, pb.RepStage_REP_STAGE_STARTED,
	} {
		env := newOpsEnv(t)
		repId, _ := env.createRepair()
		if stage == pb.RepStage_REP_STAGE_STARTED {
			env.toStage(opsRepName, repId, stage)
		}
		revBefore := env.spRev()
		got, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, noExpectRev, opsRepName)
		if err != nil || got != repId {
			t.Fatalf("%v: SetRepairAbort: %d, %v", stage, got, err)
		}
		if !env.repair(opsRepName).GetTryToAbort() ||
			env.spRev() != revBefore+1 {
			t.Errorf("%v: the flag or the bump is missing", stage)
		}
		before := env.storeRev()
		if _, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, noExpectRev, opsRepName); err != nil ||
			env.storeRev() != before {
			t.Errorf("%v: a repeat wrote: %v", stage, err)
		}
	}
	env := newOpsEnv(t)
	repId, _ := env.createRepair()
	env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_ABORTED)
	before := env.storeRev()
	_, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName)
	env.wantNoWrite(err, opSetRepairAbort, "repair stage is REP_STAGE_ABORTED",
		before)

	for _, mark := range []func(legId uint64) *pb.ForcedStart{
		func(legId uint64) *pb.ForcedStart {
			return &pb.ForcedStart{LegId: legId, Revision: 3}
		},
		func(legId uint64) *pb.ForcedStart {
			return &pb.ForcedStart{LegId: opsDataLegA, Revision: 3,
				ExtraLegIdList: []uint64{legId}}
		},
	} {
		env := newOpsEnv(t)
		_, legId := env.createRepair()
		slice := env.slice()
		findGroup(slice, opsDataGrpId).ForcedStart = mark(legId)
		mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
		before := env.storeRev()
		_, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, noExpectRev, opsRepName)
		env.wantNoWrite(err, opSetRepairAbort, reasonMarkNamesNewLeg, before)
	}
}

// TestSetRepairAbortPreconditions is every other refusal of SetRepairAbort,
// each with nothing written.
func TestSetRepairAbortPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv)
		repN   string
		expect uint64
		reason string
	}{
		{name: "repair not found", repN: "none",
			reason: ReasonRepairNotFound},
		{name: "repair record missing", setup: func(env *opsEnv) {
			env.delKey(RepairKey(env.cid, opsSpId, opsRepName))
		}, reason: "repair record missing"},
		{name: "group not found", setup: func(env *opsEnv) {
			rep := env.repair(opsRepName)
			rep.GrpId = 9999
			mustPut(env.t, env.cli, RepairKey(env.cid, opsSpId, opsRepName),
				rep)
		}, reason: "group not found"},
		{name: "sp deleting", setup: func(env *opsEnv) { env.setDeleting() },
			reason: "sp deleting"},
		{name: "sp id changed", setup: func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, reason: "sp id changed"},
		{name: "stale revision", expect: 99, reason: ReasonStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.createRepair()
			if tc.setup != nil {
				tc.setup(env)
			}
			name := opsRepName
			if tc.repN != "" {
				name = tc.repN
			}
			before := env.storeRev()
			_, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, tc.expect, name)
			env.wantNoWrite(err, opSetRepairAbort, tc.reason, before)
		})
	}
}

// TestSetRepairStage: CREATED moves to STARTED; CREATED and STARTED move to
// ABORTED only with the flag set; a repeat, another rep_id or another move
// is refused; each move bumps SpRev once.
func TestSetRepairStage(t *testing.T) {
	env := newOpsEnv(t)
	repId, _ := env.createRepair()
	stage := func(id uint64, to pb.RepStage) error {
		return SetRepairStage(env.ctx, env.cli, env.cid, opsShard, opsSpId,
			opsSpName, opsRepName, id, to)
	}
	before := env.storeRev()
	env.wantNoWrite(stage(repId, pb.RepStage_REP_STAGE_ABORTED),
		opSetRepairStage, "abort flag not set", before)
	env.wantNoWrite(stage(repId+1, pb.RepStage_REP_STAGE_STARTED),
		opSetRepairStage, "repair id changed", before)
	env.wantNoWrite(stage(repId, pb.RepStage_REP_STAGE_CREATED),
		opSetRepairStage, "not a stage move", before)
	revBefore := env.spRev()
	if err := stage(repId, pb.RepStage_REP_STAGE_STARTED); err != nil {
		t.Fatalf("to STARTED: %v", err)
	}
	if env.repair(opsRepName).GetRepStage() !=
		pb.RepStage_REP_STAGE_STARTED || env.spRev() != revBefore+1 {
		t.Errorf("the move to STARTED did not land with one bump")
	}
	before = env.storeRev()
	env.wantNoWrite(stage(repId, pb.RepStage_REP_STAGE_STARTED),
		opSetRepairStage, "repair stage is REP_STAGE_STARTED", before)
	// A STARTED repair aborts once its flag is set: the primary fails a new
	// leg while it fills.
	if _, err := SetRepairAbort(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName); err != nil {
		t.Fatalf("SetRepairAbort: %v", err)
	}
	if err := stage(repId, pb.RepStage_REP_STAGE_ABORTED); err != nil {
		t.Fatalf("STARTED to ABORTED: %v", err)
	}
	before = env.storeRev()
	env.wantNoWrite(stage(repId, pb.RepStage_REP_STAGE_ABORTED),
		opSetRepairStage, "repair stage is REP_STAGE_ABORTED", before)
}

// TestRepairWaitReason: nothing once started; the verdict's refusal; while
// no verdict is given, the group's mirror row when it is not OK.
func TestRepairWaitReason(t *testing.T) {
	rep := &pb.Repair{RepId: 7, GrpId: opsDataGrpId}
	info := func(verdict *pb.CntlrInfo_RepairInfo,
		row *pb.ResInfo) *pb.CntlrInfo {
		got := &pb.CntlrInfo{}
		if verdict != nil {
			got.RepIdToRepairInfo = map[uint64]*pb.CntlrInfo_RepairInfo{
				7: verdict}
		}
		if row != nil {
			got.GrpIdToMirror = map[uint64]*pb.ResInfo{opsDataGrpId: row}
		}
		return got
	}
	failed := &pb.ResInfo{Status: pb.ResStatus_RES_STATUS_ERROR,
		Details: "no lease"}
	for _, tc := range []struct {
		name string
		info *pb.CntlrInfo
		want string
	}{
		{"no report", nil, ""},
		{"started", info(&pb.CntlrInfo_RepairInfo{Started: true,
			Refusal: "x"}, failed), ""},
		{"a refusal", info(&pb.CntlrInfo_RepairInfo{
			Refusal: "no slot"}, nil), "no slot"},
		{"a verdict with no refusal", info(&pb.CntlrInfo_RepairInfo{},
			failed), ""},
		{"no verdict, the mirror failed", info(nil, failed),
			"the group's mirror row reads RES_STATUS_ERROR: no lease"},
		{"no verdict, the mirror OK", info(nil,
			&pb.ResInfo{Status: pb.ResStatus_RES_STATUS_OK}), ""},
	} {
		if got := RepairWaitReason(tc.info, rep); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRepairEpochWrites: the new leg's and its side's err_epoch follow the
// rule every epoch write shares, with no revision bump, and a stale rep_id
// or an unknown leg or side is refused.
func TestRepairEpochWrites(t *testing.T) {
	env := newOpsEnv(t)
	repId, legId := env.createRepair()
	sideId := env.repair(opsRepName).GetNewLegList()[0].GetSideList()[0].
		GetSideId()
	revBefore := env.spRev()
	if err := SetRepairLegErrEpoch(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, opsRepName, repId, legId, 11); err != nil {
		t.Fatalf("SetRepairLegErrEpoch: %v", err)
	}
	if err := SetRepairSideErrEpoch(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, opsRepName, repId, sideId, 12); err != nil {
		t.Fatalf("SetRepairSideErrEpoch: %v", err)
	}
	leg := env.repair(opsRepName).GetNewLegList()[0]
	if leg.GetErrEpoch() != 11 || leg.GetSideList()[0].GetErrEpoch() != 12 {
		t.Errorf("epochs %d, %d; want 11, 12", leg.GetErrEpoch(),
			leg.GetSideList()[0].GetErrEpoch())
	}
	// The clock never restarts: a second epoch keeps the first.
	if err := SetRepairLegErrEpoch(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, opsRepName, repId, legId, 99); err != nil ||
		env.repair(opsRepName).GetNewLegList()[0].GetErrEpoch() != 11 {
		t.Errorf("a second epoch moved the first: %v", err)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("an epoch write bumped SpRev to %d", got)
	}
	wantPrecondition(t, SetRepairLegErrEpoch(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, opsRepName, repId+1, legId, 1),
		opSetRepairLegErrEpoch)
	wantPrecondition(t, SetRepairLegErrEpoch(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, opsRepName, repId, 9999, 1),
		opSetRepairLegErrEpoch)
	wantPrecondition(t, SetRepairSideErrEpoch(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, opsRepName, repId, 9999, 1),
		opSetRepairSideErrEpoch)
}

// TestFlipRepairProvisioned: the new leg's side flips once with one SpRev
// bump, the revision returned; a repeat or a stale ref writes nothing.
func TestFlipRepairProvisioned(t *testing.T) {
	env := newOpsEnv(t)
	repId, legId := env.createRepair()
	sideId := legId + 1
	ref := RepairSideRef{RepName: opsRepName, RepId: repId, LegId: legId,
		SideId: sideId}
	revBefore := env.spRev()
	flipped, revision, err := FlipRepairProvisioned(env.ctx, env.cli,
		env.cid, opsShard, opsSpId, opsSpName, ref)
	if err != nil || !flipped || revision != revBefore+1 {
		t.Fatalf("FlipRepairProvisioned: %v, %d, %v", flipped, revision, err)
	}
	if !env.repair(opsRepName).GetNewLegList()[0].GetSideList()[0].
		GetProvisioned() {
		t.Errorf("the side is not provisioned")
	}
	for _, stale := range []RepairSideRef{
		ref,
		{RepName: opsRepName, RepId: repId + 1, LegId: legId, SideId: sideId},
		{RepName: opsRepName, RepId: repId, LegId: 9999, SideId: sideId},
		{RepName: opsRepName, RepId: repId, LegId: legId, SideId: 9999},
		{RepName: "none", RepId: repId, LegId: legId, SideId: sideId},
	} {
		before := env.storeRev()
		flipped, revision, err := FlipRepairProvisioned(env.ctx, env.cli,
			env.cid, opsShard, opsSpId, opsSpName, stale)
		if err != nil || flipped || revision != 0 ||
			env.storeRev() != before {
			t.Errorf("stale ref %+v: %v, %d, %v", stale, flipped, revision,
				err)
		}
	}
}

// TestGrpDnLegsCountTheNewLeg: a group's disk-node set holds its legs' DNs
// and the new leg's of its open repair or migration.
func TestGrpDnLegsCountTheNewLeg(t *testing.T) {
	grp := findGroup(opsSlice(), opsDataGrpId)
	newLeg := &pb.Leg{LegId: 9, SideList: []*pb.Side{
		opsSide(10, opsDnC, false)}}
	if grpHostsAddr(grp, nil, opsDnC) || !grpHostsAddr(grp, newLeg, opsDnC) {
		t.Errorf("the new leg's DN is counted wrong")
	}
	planned := map[string]struct{}{opsDnA: {}, opsDnB: {}}
	if grpGainedDn(grp, nil, planned) || !grpGainedDn(grp, newLeg, planned) {
		t.Errorf("a gain is judged wrong")
	}
}

// TestRepairReasonsAreDistinct: the reasons a caller tells apart by string
// are distinct.
func TestRepairReasonsAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for _, reason := range []string{
		ReasonRepairExists, ReasonRepairNotFound, ReasonGrpHasRepair,
		ReasonGrpHasMigration, ReasonGrpOperatorInCharge,
		ReasonCandidateChanged, ReasonStaleRevision, ReasonNoIdLeft,
		ReasonMigrationExists, ReasonMigrationNotFound, ReasonMigrationGone,
		ReasonMigrationCeiling, ReasonMigrationNotWhole,
		ReasonMigrationWhole, ReasonLegNotNamable, ReasonCopyTarget,
		ReasonNoPrimary,
	} {
		if seen[reason] {
			t.Errorf("reason %q is not distinct", reason)
		}
		seen[reason] = true
	}
}

// TestCancelAndCreateRepair: the cancel of an ABORTED repair and the create
// of the next in one transaction; a create's refusal commits neither, and
// CreateRefused tells it apart.
func TestCancelAndCreateRepair(t *testing.T) {
	env := newOpsEnv(t)
	repId, _ := env.createRepairNamed(opsWorkerRepName)
	env.toStage(opsWorkerRepName, repId, pb.RepStage_REP_STAGE_ABORTED)
	nextName := common.WorkerRepName(opsSpId, opsDataGrpId, opsWorkerEpoch+1)
	next := RepairCreate{
		RepName: nextName, SliceId: opsSliceId, GrpId: opsDataGrpId,
		BadLegId: opsDataLegB,
		NewLeg: NewLegPick{Dn: env.dnCand(opsDnD),
			GrpDnAddrs: env.grpDnAddrs(opsDataGrpId)},
	}
	// The new leg's DN is refused first: dn-c still holds the cancelled
	// repair's leg until the cancel commits, so a pick of dn-d is planned.
	bad := next
	bad.BadLegId = 9999
	before := env.storeRev()
	_, _, _, err := CancelAndCreateRepair(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsWorkerRepName, bad, env.cc)
	if !CreateRefused(err) || env.storeRev() != before {
		t.Fatalf("a refused create: %v, or it wrote", err)
	}
	cancelled, newRepId, newLegId, err := CancelAndCreateRepair(env.ctx,
		env.cli, env.cid, opsShard, opsSpId, opsSpName, opsWorkerRepName,
		next, env.cc)
	if err != nil || cancelled != repId || newRepId == 0 || newLegId == 0 {
		t.Fatalf("CancelAndCreateRepair: %d, %d, %d, %v", cancelled,
			newRepId, newLegId, err)
	}
	if env.exists(RepairKey(env.cid, opsSpId, opsWorkerRepName)) {
		t.Errorf("the cancelled repair survived")
	}
	if got := env.repair(nextName).GetNewLegList()[0].GetSideList()[0].
		GetAddrPort(); got != opsDnD {
		t.Errorf("the next repair's new leg on %s, want dn-d", got)
	}
	if CreateRefused(nil) || CreateRefused(fail(opCancelRepair, "x")) {
		t.Errorf("CreateRefused takes another error for the create's")
	}
}
