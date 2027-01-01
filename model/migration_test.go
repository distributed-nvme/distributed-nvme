package model

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The migration operations on the MD6 fixture: a migration of the data
// group's leg B, by its side, to a new leg on dn-c that the mirror's replace
// fills; the finish puts the new leg in leg B's place once the record says
// WHOLE, and a cancel sets the abort flag on a COPYING migration and ends an
// ABORTED one. Every refusal is checked to have written nothing at all.

// opsMigrName is the fixture's migration's name.
const opsMigrName = "migr0"

// migration reads one Migration of the fixture SP.
func (e *opsEnv) migration(name string) *pb.Migration {
	e.t.Helper()
	migr := &pb.Migration{}
	e.get(MigrationKey(e.cid, opsSpId, name), migr)
	return migr
}

// createMigration creates opsMigrName for leg B (its side opsDataSideB) to a
// new leg on dn-c, failing the test on any error; it returns the migr_id
// and the new leg's id.
func (e *opsEnv) createMigration() (uint64, uint64) {
	e.t.Helper()
	migrId, legId, err := CreateMigration(e.ctx, e.cli, e.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, opsMigrName, opsDataSideB,
		e.freshLeg(opsDnC), e.cc)
	if err != nil {
		e.t.Fatalf("CreateMigration: %v", err)
	}
	return migrId, legId
}

// putMigration plants opsMigrName of the leg whose side is srcSideId, its
// new leg on addrPort, in state, bypassing the op: the record and its name,
// nothing charged.
func (e *opsEnv) putMigration(
	srcSideId uint64,
	addrPort string,
	state pb.MigrState,
) *pb.Migration {
	e.t.Helper()
	migr := &pb.Migration{
		MigrId:    901,
		SrcSideId: srcSideId,
		DstSideId: 903,
		NewLeg: &pb.Leg{LegId: 902, LegIdx: 2,
			SideList: []*pb.Side{opsSide(903, addrPort, false)}},
		State: state,
	}
	mustPut(e.t, e.cli, MigrationKey(e.cid, opsSpId, opsMigrName), migr)
	conf := e.spConf()
	conf.MigrNameList = append(conf.MigrNameList, opsMigrName)
	mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
	return migr
}

// setMigrState moves opsMigrName through the op: the abort flag first for
// ABORTED.
func (e *opsEnv) setMigrState(migrId uint64, state pb.MigrState) {
	e.t.Helper()
	if state == pb.MigrState_MIGR_STATE_ABORTED {
		if _, _, err := CancelMigration(e.ctx, e.cli, e.cid, opsShard, opsSpId,
			opsSpName, noExpectRev, opsMigrName, migrId, e.cc); err != nil {
			e.t.Fatalf("CancelMigration: %v", err)
		}
	}
	if err := SetMigrationState(e.ctx, e.cli, e.cid, opsShard, opsSpId,
		opsSpName, opsMigrName, migrId, state); err != nil {
		e.t.Fatalf("SetMigrationState %v: %v", state, err)
	}
}

// TestCreateMigration: three ids from next_id, migr_id, leg id and side id;
// the record COPYING with the new leg on dn-c (next free leg_idx, an
// unprovisioned side with its DN's dn_id), its src and dst sides; the name
// listed; dn-c charged the group's ext_cnt; one SpRev and one DnRev bump; the
// group itself untouched.
func TestCreateMigration(t *testing.T) {
	env := newOpsEnv(t)
	slice := env.slice()
	before := struct{ spRev, dnCRev uint64 }{env.spRev(), env.dnRev(opsDnC)}
	migrId, legId := env.createMigration()
	if migrId != opsNextId || legId != opsNextId+1 {
		t.Errorf("migr_id %d, new leg %d, want %d and %d", migrId, legId,
			opsNextId, opsNextId+1)
	}
	want := &pb.Migration{
		MigrId:    opsNextId,
		SrcSideId: opsDataSideB,
		DstSideId: opsNextId + 2,
		NewLeg: &pb.Leg{LegId: opsNextId + 1, LegIdx: 2,
			SideList: []*pb.Side{opsSide(opsNextId+2, opsDnC, false)}},
		State: pb.MigrState_MIGR_STATE_COPYING,
	}
	if got := env.migration(opsMigrName); !proto.Equal(got, want) {
		t.Errorf("migration: got %v, want %v", got, want)
	}
	if got := env.spConf(); !equalStrings(got.GetMigrNameList(),
		[]string{opsMigrName}) || got.GetNextId() != opsNextId+3 {
		t.Errorf("sp conf: names %v, next_id %d", got.GetMigrNameList(),
			got.GetNextId())
	}
	if got := env.slice(); !proto.Equal(got, slice) {
		t.Errorf("the slice moved at the create: %v", got)
	}
	dn := env.dn(opsDnC)
	if dn.GetFreeExtCnt() != opsDnFree-opsDataExtCnt ||
		len(dn.GetSidePtrList()) != 1 {
		t.Errorf("dn-c: free %d, pointers %v", dn.GetFreeExtCnt(),
			dn.GetSidePtrList())
	}
	if env.dnRev(opsDnC) != before.dnCRev+1 || env.spRev() != before.spRev+1 {
		t.Errorf("revisions: dn-c %d, sp %d", env.dnRev(opsDnC), env.spRev())
	}
}

// TestCreateMigrationPreconditions: every refusal writes nothing.
func TestCreateMigrationPreconditions(t *testing.T) {
	type call struct {
		name      string
		srcSide   uint64
		pick      NewLegPick
		expectRev uint64
	}
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv, c *call)
		reason string
	}{
		{"a listed name", func(env *opsEnv, _ *call) {
			conf := env.spConf()
			conf.MigrNameList = []string{opsMigrName}
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, ReasonMigrationExists},
		{"a key without its name", func(env *opsEnv, _ *call) {
			mustPut(env.t, env.cli, MigrationKey(env.cid, opsSpId,
				opsMigrName), &pb.Migration{MigrId: 1})
		}, ReasonMigrationExists},
		{"the ceiling", func(env *opsEnv, _ *call) {
			conf := env.spConf()
			for idx := range common.MaxMigrCntPerSp {
				conf.MigrNameList = append(conf.MigrNameList,
					"m"+idField(uint64(idx)))
			}
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, ReasonMigrationCeiling},
		{"a level that builds no mirror", func(env *opsEnv, _ *call) {
			env.setLevel(pb.SpLevel_SP_LEVEL_NO_MIRROR)
		}, reasonRepairLevelNoMirror},
		{"a level that builds no migration", func(env *opsEnv, _ *call) {
			env.setLevel(pb.SpLevel_SP_LEVEL_NO_MIGRATION)
		}, reasonRepairLevelNoMirror},
		{"side not found", func(_ *opsEnv, c *call) {
			c.srcSide = 9999
		}, "side not found"},
		{"a group with a repair", func(env *opsEnv, _ *call) {
			slice := env.slice()
			findGroup(slice, opsDataGrpId).RepName = "other"
			mustPut(env.t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId),
				slice)
		}, ReasonGrpHasRepair},
		{"dn already in the group", func(env *opsEnv, c *call) {
			c.pick = env.freshLeg(opsDnA)
		}, "dn already in the group"},
		{"a gain the plan did not hold", func(_ *opsEnv, c *call) {
			c.pick.GrpDnAddrs = []string{opsDnB}
		}, ReasonCandidateChanged},
		{"sp deleting", func(env *opsEnv, _ *call) {
			env.setDeleting()
		}, "sp deleting"},
		{"stale revision", func(_ *opsEnv, c *call) {
			c.expectRev = 99
		}, ReasonStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			c := &call{name: opsMigrName, srcSide: opsDataSideB,
				pick: env.freshLeg(opsDnC)}
			tc.setup(env, c)
			before := env.storeRev()
			_, _, err := CreateMigration(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, c.expectRev, c.name, c.srcSide, c.pick,
				env.cc)
			env.wantNoWrite(err, opCreateMigration, tc.reason, before)
		})
	}
	// One migration of the group at a time, whatever its name.
	env := newOpsEnv(t)
	env.putMigration(opsDataSideA, opsDnD, pb.MigrState_MIGR_STATE_COPYING)
	before := env.storeRev()
	_, _, err := CreateMigration(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, "migr1", opsDataSideB,
		env.freshLeg(opsDnC), env.cc)
	env.wantNoWrite(err, opCreateMigration, ReasonGrpHasMigration, before)
}

// TestCreateMigrationLevels: a create runs up to SP_LEVEL_NO_STORE, where
// the mirrors are still built, as an operator's repair does.
func TestCreateMigrationLevels(t *testing.T) {
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_READONLY, pb.SpLevel_SP_LEVEL_NO_CLONE,
		pb.SpLevel_SP_LEVEL_NO_STORE,
	} {
		env := newOpsEnv(t)
		env.setLevel(level)
		if _, _, err := CreateMigration(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, noExpectRev, opsMigrName, opsDataSideB,
			env.freshLeg(opsDnC), env.cc); err != nil {
			t.Errorf("a create at %v: %v", level, err)
		}
	}
}

// TestFinishMigration: refused until WHOLE; then the new leg takes leg B's
// place and leg_idx, leg B's side goes back to dn-b with one DnRev bump, a
// mark of leg B goes, and the record and its name go with one SpRev bump.
func TestFinishMigration(t *testing.T) {
	env := newOpsEnv(t)
	env.chargeFixture()
	migrId, legId := env.createMigration()
	before := env.storeRev()
	_, err := FinishMigration(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	env.wantNoWrite(err, opFinishMigration, ReasonMigrationNotWhole, before)
	env.setMigrState(migrId, pb.MigrState_MIGR_STATE_WHOLE)
	slice := env.slice()
	findGroup(slice, opsDataGrpId).ForcedStart = &pb.ForcedStart{
		LegId: opsDataLegA, ExtraLegIdList: []uint64{opsDataLegB},
		Revision: 3}
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	newLeg := env.migration(opsMigrName).GetNewLeg()
	dnB, dnBRev := env.dn(opsDnB), env.dnRev(opsDnB)
	revBefore := env.spRev()
	done, err := FinishMigration(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	if err != nil || done != migrId {
		t.Fatalf("FinishMigration: %d, %v", done, err)
	}
	grp := findGroup(env.slice(), opsDataGrpId)
	placed := proto.Clone(newLeg).(*pb.Leg)
	placed.LegIdx = 1
	if !proto.Equal(grp.GetLegList()[1], placed) ||
		grp.GetLegList()[1].GetLegId() != legId {
		t.Errorf("leg_list: %v, want leg A then %v", grp.GetLegList(), placed)
	}
	if grp.GetForcedStart() != nil {
		t.Errorf("a mark that names leg B survived its leaving")
	}
	if env.exists(MigrationKey(env.cid, opsSpId, opsMigrName)) ||
		len(env.spConf().GetMigrNameList()) != 0 {
		t.Errorf("the record or the name survived the finish")
	}
	if got := env.dn(opsDnB).GetFreeExtCnt(); got !=
		dnB.GetFreeExtCnt()+opsDataExtCnt {
		t.Errorf("dn-b free %d, want %d", got,
			dnB.GetFreeExtCnt()+opsDataExtCnt)
	}
	if env.dnRev(opsDnB) != dnBRev+1 || env.spRev() != revBefore+1 {
		t.Errorf("revisions: dn-b %d, sp %d", env.dnRev(opsDnB), env.spRev())
	}
	// A finish names a migration the pool lists, by its id when given.
	before = env.storeRev()
	_, err = FinishMigration(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	env.wantNoWrite(err, opFinishMigration, ReasonMigrationNotFound, before)
}

// migrCase is one precondition case of FinishMigration or CancelMigration:
// the fixture's migration moved to state, a setup, and the call's name,
// migr_id (the created one plus migrIdOff) and token.
type migrCase struct {
	name      string
	state     pb.MigrState
	setup     func(env *opsEnv)
	migrN     string
	migrIdOff uint64
	expect    uint64
	reason    string
}

// migrCommonCases are the refusals FinishMigration and CancelMigration share,
// each from a migration in state: the stored conf gated first, the token,
// the pool, and the record by its name and its migr_id.
func migrCommonCases(state pb.MigrState) []migrCase {
	return []migrCase{
		// The stored conf is gated ahead of everything, for the bins of
		// the capacity keys the release of a side maintains.
		{name: "an invalid stored conf", state: state,
			setup:  func(env *opsEnv) { env.cc.DnBinConf.ExtentSize = 0 },
			reason: "invalid stored conf: dn_bin_conf.extent_size is zero"},
		{name: "stale revision", state: state, expect: 99,
			reason: ReasonStaleRevision},
		{name: "sp deleting", state: state,
			setup:  func(env *opsEnv) { env.setDeleting() },
			reason: "sp deleting"},
		{name: "sp id changed", state: state, setup: func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, reason: "sp id changed"},
		{name: "migration not found", state: state, migrN: "none",
			reason: ReasonMigrationNotFound},
		{name: "migration record missing", state: state,
			setup: func(env *opsEnv) {
				env.delKey(MigrationKey(env.cid, opsSpId, opsMigrName))
			}, reason: "migration record missing"},
		{name: "another migr_id", state: state, migrIdOff: 1,
			reason: ReasonMigrationGone},
	}
}

// run is the case on a fresh fixture: the migration created and moved to
// the case's state, the setup, then call, which must be refused with the
// case's reason and write nothing.
func (tc migrCase) run(
	t *testing.T,
	op string,
	call func(env *opsEnv, name string, migrId, expect uint64) error,
) {
	t.Run(tc.name, func(t *testing.T) {
		env := newOpsEnv(t)
		migrId, _ := env.createMigration()
		if tc.state != pb.MigrState_MIGR_STATE_COPYING {
			env.setMigrState(migrId, tc.state)
		}
		if tc.setup != nil {
			tc.setup(env)
		}
		name := opsMigrName
		if tc.migrN != "" {
			name = tc.migrN
		}
		before := env.storeRev()
		err := call(env, name, migrId+tc.migrIdOff, tc.expect)
		env.wantNoWrite(err, op, tc.reason, before)
	})
}

// TestFinishMigrationPreconditions is every refusal of FinishMigration, each
// with nothing written: a migration that is not WHOLE, the shared refusals,
// and the lost invariants of a live migration.
func TestFinishMigrationPreconditions(t *testing.T) {
	whole := pb.MigrState_MIGR_STATE_WHOLE
	cases := append(migrCommonCases(whole),
		migrCase{name: "a COPYING migration",
			state:  pb.MigrState_MIGR_STATE_COPYING,
			reason: ReasonMigrationNotWhole},
		migrCase{name: "an ABORTED migration",
			state:  pb.MigrState_MIGR_STATE_ABORTED,
			reason: ReasonMigrationNotWhole},
		migrCase{name: "an old leg in no group", state: whole,
			setup: func(env *opsEnv) {
				migr := env.migration(opsMigrName)
				migr.SrcSideId = 9999
				mustPut(env.t, env.cli,
					MigrationKey(env.cid, opsSpId, opsMigrName), migr)
			}, reason: "migration's old leg is in no group"},
		migrCase{name: "a new leg with no side", state: whole,
			setup: func(env *opsEnv) {
				migr := env.migration(opsMigrName)
				migr.NewLeg.SideList = nil
				mustPut(env.t, env.cli,
					MigrationKey(env.cid, opsSpId, opsMigrName), migr)
			}, reason: "new leg has no single side"},
	)
	for _, tc := range cases {
		tc.run(t, opFinishMigration,
			func(env *opsEnv, name string, migrId, expect uint64) error {
				_, err := FinishMigration(env.ctx, env.cli, env.cid,
					opsShard, opsSpId, opsSpName, expect, name, migrId,
					env.cc)
				return err
			})
	}
}

// TestCancelMigrationPreconditions is every refusal of CancelMigration, each
// with nothing written, on the flag's step (COPYING) and on the end's
// (ABORTED): a WHOLE migration, the shared refusals, and an ABORTED one whose
// old leg no group holds.
func TestCancelMigrationPreconditions(t *testing.T) {
	cases := []migrCase{{name: "a WHOLE migration",
		state:  pb.MigrState_MIGR_STATE_WHOLE,
		reason: ReasonMigrationWhole}}
	for _, state := range []pb.MigrState{
		pb.MigrState_MIGR_STATE_COPYING, pb.MigrState_MIGR_STATE_ABORTED,
	} {
		for _, tc := range migrCommonCases(state) {
			tc.name = state.String() + ": " + tc.name
			cases = append(cases, tc)
		}
	}
	cases = append(cases, migrCase{name: "an old leg in no group",
		state: pb.MigrState_MIGR_STATE_ABORTED,
		setup: func(env *opsEnv) {
			migr := env.migration(opsMigrName)
			migr.SrcSideId = 9999
			mustPut(env.t, env.cli,
				MigrationKey(env.cid, opsSpId, opsMigrName), migr)
		}, reason: "migration's old leg is in no group"})
	for _, tc := range cases {
		tc.run(t, opCancelMigration,
			func(env *opsEnv, name string, migrId, expect uint64) error {
				_, _, err := CancelMigration(env.ctx, env.cli, env.cid,
					opsShard, opsSpId, opsSpName, expect, name, migrId,
					env.cc)
				return err
			})
	}
}

// TestMigrationOpsAtAnyLevel: every migration operation but the create
// takes a pool at every level, those where no mirror is built included
// (loadSpConfAnyLevel): the finish, both steps of the cancel, the state move
// and the provisioned flip each succeed at SP_LEVEL_DISABLE.
// TestCreateMigrationLevels holds the create's levels.
func TestMigrationOpsAtAnyLevel(t *testing.T) {
	disable := func(env *opsEnv) { env.setLevel(pb.SpLevel_SP_LEVEL_DISABLE) }
	for _, tc := range []struct {
		name string
		run  func(env *opsEnv, migrId, legId uint64) error
	}{
		{"FinishMigration", func(env *opsEnv, migrId, _ uint64) error {
			env.setMigrState(migrId, pb.MigrState_MIGR_STATE_WHOLE)
			disable(env)
			_, err := FinishMigration(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
			return err
		}},
		{"CancelMigration's flag", func(env *opsEnv, migrId, _ uint64) error {
			disable(env)
			_, _, err := CancelMigration(env.ctx, env.cli, env.cid,
				opsShard, opsSpId, opsSpName, noExpectRev, opsMigrName,
				migrId, env.cc)
			if err == nil && !env.migration(opsMigrName).GetTryToAbort() {
				env.t.Errorf("the abort flag is not set")
			}
			return err
		}},
		{"CancelMigration's end", func(env *opsEnv, migrId, _ uint64) error {
			env.setMigrState(migrId, pb.MigrState_MIGR_STATE_ABORTED)
			disable(env)
			_, deleted, err := CancelMigration(env.ctx, env.cli, env.cid,
				opsShard, opsSpId, opsSpName, noExpectRev, opsMigrName,
				migrId, env.cc)
			if err == nil && !deleted {
				env.t.Errorf("the end kept the record")
			}
			return err
		}},
		{"SetMigrationState", func(env *opsEnv, migrId, _ uint64) error {
			disable(env)
			return SetMigrationState(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, opsMigrName, migrId,
				pb.MigrState_MIGR_STATE_WHOLE)
		}},
		{"FlipMigrationProvisioned", func(env *opsEnv, migrId,
			legId uint64) error {
			disable(env)
			flipped, _, err := FlipMigrationProvisioned(env.ctx, env.cli,
				env.cid, opsShard, opsSpId, opsSpName, MigrationSideRef{
					MigrName: opsMigrName, MigrId: migrId, LegId: legId,
					SideId: legId + 1,
				})
			if err == nil && !flipped {
				env.t.Errorf("the flip skipped the side")
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			migrId, legId := env.createMigration()
			if err := tc.run(env, migrId, legId); err != nil {
				t.Fatalf("%s at SP_LEVEL_DISABLE: %v", tc.name, err)
			}
		})
	}
}

// TestCancelMigration: a COPYING migration takes the abort flag with one
// SpRev bump and writes nothing on a repeat; the sp worker's ABORTED move
// needs the flag; the cancel of an ABORTED migration gives the new side back
// and deletes the record; a WHOLE one is refused.
func TestCancelMigration(t *testing.T) {
	env := newOpsEnv(t)
	migrId, _ := env.createMigration()
	before := env.storeRev()
	err := SetMigrationState(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsMigrName, migrId, pb.MigrState_MIGR_STATE_ABORTED)
	env.wantNoWrite(err, opSetMigrationState, "abort flag not set", before)
	revBefore := env.spRev()
	done, deleted, err := CancelMigration(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	if err != nil || done != migrId || deleted {
		t.Fatalf("the flag: %d, %v, %v", done, deleted, err)
	}
	if !env.migration(opsMigrName).GetTryToAbort() ||
		env.spRev() != revBefore+1 {
		t.Errorf("the flag or its bump is missing")
	}
	before = env.storeRev()
	if _, deleted, err := CancelMigration(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, opsMigrName, migrId,
		env.cc); err != nil || deleted || env.storeRev() != before {
		t.Errorf("a repeat wrote: %v, %v", deleted, err)
	}
	if err := SetMigrationState(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsMigrName, migrId,
		pb.MigrState_MIGR_STATE_ABORTED); err != nil {
		t.Fatalf("to ABORTED: %v", err)
	}
	dnCRev := env.dnRev(opsDnC)
	done, deleted, err = CancelMigration(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	if err != nil || done != migrId || !deleted {
		t.Fatalf("the end of an ABORTED migration: %d, %v, %v", done,
			deleted, err)
	}
	if env.exists(MigrationKey(env.cid, opsSpId, opsMigrName)) ||
		len(env.spConf().GetMigrNameList()) != 0 {
		t.Errorf("the record or the name survived")
	}
	if dn := env.dn(opsDnC); dn.GetFreeExtCnt() != opsDnFree ||
		len(dn.GetSidePtrList()) != 0 || env.dnRev(opsDnC) != dnCRev+1 {
		t.Errorf("dn-c: free %d, pointers %v", dn.GetFreeExtCnt(),
			dn.GetSidePtrList())
	}
	if grp := findGroup(env.slice(), opsDataGrpId); legIdxIn(
		grp.GetLegList(), opsDataLegB) != 1 {
		t.Errorf("leg B left the group at the cancel")
	}

	env = newOpsEnv(t)
	migrId, _ = env.createMigration()
	env.setMigrState(migrId, pb.MigrState_MIGR_STATE_WHOLE)
	before = env.storeRev()
	_, _, err = CancelMigration(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	env.wantNoWrite(err, opCancelMigration, ReasonMigrationWhole, before)
	_, _, err = CancelMigration(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsMigrName, migrId+1, env.cc)
	env.wantNoWrite(err, opCancelMigration, ReasonMigrationGone, before)

	// The flag is refused while the group's mark names the new leg.
	env = newOpsEnv(t)
	migrId, legId := env.createMigration()
	slice := env.slice()
	findGroup(slice, opsDataGrpId).ForcedStart = &pb.ForcedStart{
		LegId: legId, Revision: 3}
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	before = env.storeRev()
	_, _, err = CancelMigration(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsMigrName, migrId, env.cc)
	env.wantNoWrite(err, opCancelMigration, reasonMarkNamesNewLeg, before)
}

// forceCancel runs ForceCancelMigration on the fixture's migration.
func (e *opsEnv) forceCancel(
	name string,
	migrId uint64,
	expectRev uint64,
) (uint64, error) {
	e.t.Helper()
	return ForceCancelMigration(e.ctx, e.cli, e.cid, opsShard, opsSpId,
		opsSpName, expectRev, name, migrId, e.cc)
}

// TestForceCancelMigration: a forced cancel ends a COPYING migration, its
// abort flag clear or set, and an ABORTED one, each in one write: the
// record and its name gone, the new side's disk node credited once with one
// DnRev bump, one SpRev bump, the group's legs untouched and a lineage
// confirmation of the new leg dropped, one of another leg kept.
func TestForceCancelMigration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *opsEnv, migrId uint64)
	}{
		{"COPYING with the flag clear", func(*opsEnv, uint64) {}},
		{"COPYING with the flag set", func(env *opsEnv, migrId uint64) {
			if _, _, err := CancelMigration(env.ctx, env.cli, env.cid,
				opsShard, opsSpId, opsSpName, noExpectRev, opsMigrName,
				migrId, env.cc); err != nil {
				env.t.Fatalf("CancelMigration: %v", err)
			}
		}},
		{"ABORTED", func(env *opsEnv, migrId uint64) {
			env.setMigrState(migrId, pb.MigrState_MIGR_STATE_ABORTED)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			migrId, legId := env.createMigration()
			tc.setup(env, migrId)
			slice := env.slice()
			grp := findGroup(slice, opsDataGrpId)
			grp.LineageOkList = []*pb.LineageOk{
				{LegId: legId, ForcedTerm: 5, ForcedGeneration: 1},
				{LegId: opsDataLegA, ForcedTerm: 5, ForcedGeneration: 1},
			}
			mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
			legsBefore := proto.Clone(grp).(*pb.Group).GetLegList()
			dnC, dnCRev, spRev := env.dn(opsDnC), env.dnRev(opsDnC),
				env.spRev()
			done, err := env.forceCancel(opsMigrName, migrId, spRev)
			if err != nil || done != migrId {
				t.Fatalf("ForceCancelMigration = %d, %v, want %d", done, err,
					migrId)
			}
			if env.exists(MigrationKey(env.cid, opsSpId, opsMigrName)) ||
				len(env.spConf().GetMigrNameList()) != 0 {
				t.Errorf("the record or the name survived")
			}
			dn := env.dn(opsDnC)
			if dn.GetFreeExtCnt() != dnC.GetFreeExtCnt()+opsDataExtCnt ||
				dn.GetFreeExtCnt() != opsDnFree ||
				len(dn.GetSidePtrList()) != 0 {
				t.Errorf("dn-c: free %d, pointers %v, want %d and none",
					dn.GetFreeExtCnt(), dn.GetSidePtrList(), opsDnFree)
			}
			if env.dnRev(opsDnC) != dnCRev+1 || env.spRev() != spRev+1 {
				t.Errorf("revisions: dn-c %d (want %d), sp %d (want %d)",
					env.dnRev(opsDnC), dnCRev+1, env.spRev(), spRev+1)
			}
			after := findGroup(env.slice(), opsDataGrpId)
			if len(after.GetLegList()) != len(legsBefore) {
				t.Fatalf("the group's legs: %v, want %v", after.GetLegList(),
					legsBefore)
			}
			for idx, leg := range after.GetLegList() {
				if !proto.Equal(leg, legsBefore[idx]) {
					t.Errorf("leg %d moved: %v, want %v", idx, leg,
						legsBefore[idx])
				}
			}
			oks := after.GetLineageOkList()
			if len(oks) != 1 || oks[0].GetLegId() != opsDataLegA {
				t.Errorf("lineage confirmations %v, want leg A's alone", oks)
			}
		})
	}
}

// TestForceCancelMigrationRefusals is every refusal of the forced cancel,
// each with nothing written: a WHOLE migration, a COPYING one whose group's
// mark names the new leg (as the extra leg too), another migr_id, a name
// the pool does not list, a moved SpRev, a latched pool, and an invalid
// stored conf. A mark of another leg lets it through.
func TestForceCancelMigrationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv, migrId, legId uint64)
		call   func(env *opsEnv, migrId uint64) error
		reason string
	}{
		{"a WHOLE migration", func(env *opsEnv, migrId, _ uint64) {
			env.setMigrState(migrId, pb.MigrState_MIGR_STATE_WHOLE)
		}, nil, ReasonMigrationWhole},
		{"a mark that names the new leg", func(env *opsEnv, _, legId uint64) {
			env.putMarkIn(opsSliceId, opsDataGrpId,
				&pb.ForcedStart{LegId: legId, Revision: 3})
		}, nil, reasonMarkNamesNewLeg},
		{"a mark that names the new leg as an extra leg",
			func(env *opsEnv, _, legId uint64) {
				env.putMarkIn(opsSliceId, opsDataGrpId, &pb.ForcedStart{
					LegId: opsDataLegA, ExtraLegIdList: []uint64{legId},
					Revision: 3})
			}, nil, reasonMarkNamesNewLeg},
		{"another migr_id", nil, func(env *opsEnv, migrId uint64) error {
			_, err := env.forceCancel(opsMigrName, migrId+1, noExpectRev)
			return err
		}, ReasonMigrationGone},
		{"a name not listed", nil, func(env *opsEnv, migrId uint64) error {
			_, err := env.forceCancel("none", migrId, noExpectRev)
			return err
		}, ReasonMigrationNotFound},
		{"a moved SpRev", nil, func(env *opsEnv, migrId uint64) error {
			_, err := env.forceCancel(opsMigrName, migrId, env.spRev()-1)
			return err
		}, ReasonStaleRevision},
		{"a latched pool", func(env *opsEnv, _, _ uint64) {
			env.setDeleting()
		}, nil, "sp deleting"},
		{"an invalid stored conf", func(env *opsEnv, _, _ uint64) {
			env.cc.DnBinConf.ExtentSize = 0
		}, nil, "invalid stored conf: dn_bin_conf.extent_size is zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			migrId, legId := env.createMigration()
			if tc.setup != nil {
				tc.setup(env, migrId, legId)
			}
			call := tc.call
			if call == nil {
				call = func(env *opsEnv, migrId uint64) error {
					_, err := env.forceCancel(opsMigrName, migrId,
						noExpectRev)
					return err
				}
			}
			before := env.storeRev()
			env.wantNoWrite(call(env, migrId), opForceCancelMigration,
				tc.reason, before)
		})
	}
	// A mark of another leg is no refusal, and the end leaves it standing.
	env := newOpsEnv(t)
	migrId, _ := env.createMigration()
	mark := env.putMarkIn(opsSliceId, opsDataGrpId,
		&pb.ForcedStart{LegId: opsDataLegA, Revision: 3})
	if _, err := env.forceCancel(opsMigrName, migrId, noExpectRev); err != nil {
		t.Fatalf("ForceCancelMigration under another leg's mark: %v", err)
	}
	if got := env.markIn(opsSliceId, opsDataGrpId); !proto.Equal(got, mark) {
		t.Errorf("the mark: %v, want %v", got, mark)
	}
}

// TestSetMigrationState: COPYING moves once, to WHOLE or, with the flag, to
// ABORTED; a moved migration, another id or no move is refused.
func TestSetMigrationState(t *testing.T) {
	env := newOpsEnv(t)
	migrId, _ := env.createMigration()
	set := func(id uint64, state pb.MigrState) error {
		return SetMigrationState(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, opsMigrName, id, state)
	}
	before := env.storeRev()
	env.wantNoWrite(set(migrId, pb.MigrState_MIGR_STATE_COPYING),
		opSetMigrationState, "not a state move", before)
	env.wantNoWrite(set(migrId+1, pb.MigrState_MIGR_STATE_WHOLE),
		opSetMigrationState, ReasonMigrationGone, before)
	revBefore := env.spRev()
	if err := set(migrId, pb.MigrState_MIGR_STATE_WHOLE); err != nil {
		t.Fatalf("to WHOLE: %v", err)
	}
	if env.migration(opsMigrName).GetState() !=
		pb.MigrState_MIGR_STATE_WHOLE || env.spRev() != revBefore+1 {
		t.Errorf("WHOLE did not land with one bump")
	}
	before = env.storeRev()
	env.wantNoWrite(set(migrId, pb.MigrState_MIGR_STATE_ABORTED),
		opSetMigrationState, "migration state is MIGR_STATE_WHOLE", before)
}

// TestMigrationEpochWritesAndFlip: the new leg's and its side's epochs and
// the side's provisioned flip, by the rules of the repair's.
func TestMigrationEpochWritesAndFlip(t *testing.T) {
	env := newOpsEnv(t)
	migrId, legId := env.createMigration()
	sideId := legId + 1
	if err := SetMigrationLegErrEpoch(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, opsMigrName, migrId, legId, 11); err != nil {
		t.Fatalf("SetMigrationLegErrEpoch: %v", err)
	}
	if err := SetMigrationSideErrEpoch(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, opsMigrName, migrId, sideId, 12); err != nil {
		t.Fatalf("SetMigrationSideErrEpoch: %v", err)
	}
	leg := env.migration(opsMigrName).GetNewLeg()
	if leg.GetErrEpoch() != 11 || leg.GetSideList()[0].GetErrEpoch() != 12 {
		t.Errorf("epochs %v", leg)
	}
	wantPrecondition(t, SetMigrationLegErrEpoch(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, opsMigrName, migrId, 9999, 1),
		opSetMigrationLegErrEpoch)
	wantPrecondition(t, SetMigrationSideErrEpoch(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, opsMigrName, migrId+1, sideId, 1),
		opSetMigrationSideErrEpoch)
	ref := MigrationSideRef{MigrName: opsMigrName, MigrId: migrId,
		LegId: legId, SideId: sideId}
	revBefore := env.spRev()
	flipped, revision, err := FlipMigrationProvisioned(env.ctx, env.cli,
		env.cid, opsShard, opsSpId, opsSpName, ref)
	if err != nil || !flipped || revision != revBefore+1 ||
		!env.migration(opsMigrName).GetNewLeg().GetSideList()[0].
			GetProvisioned() {
		t.Fatalf("FlipMigrationProvisioned: %v, %d, %v", flipped, revision,
			err)
	}
	before := env.storeRev()
	for _, stale := range []MigrationSideRef{ref,
		{MigrName: opsMigrName, MigrId: migrId + 1, LegId: legId,
			SideId: sideId}} {
		if flipped, _, err := FlipMigrationProvisioned(env.ctx, env.cli,
			env.cid, opsShard, opsSpId, opsSpName, stale); err != nil ||
			flipped || env.storeRev() != before {
			t.Errorf("a stale ref %+v wrote: %v", stale, err)
		}
	}
}

// TestALegChangeAtATime: a group with a migration takes no repair and no
// second migration, and one with a repair no migration; the group's
// disk-node set counts the migration's new leg in the next placement.
func TestALegChangeAtATime(t *testing.T) {
	env := newOpsEnv(t)
	env.createMigration()
	env.setLegErr(opsDataLegA, opsBadEpoch)
	before := env.storeRev()
	_, _, err := CreateRepair(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsRepName, opsSliceId, opsDataGrpId,
		opsDataLegA, env.freshLeg(opsDnD), env.cc)
	env.wantNoWrite(err, opCreateRepair, ReasonGrpHasMigration, before)
	// The meta group's legs are free to move.
	if _, _, err := CreateMigration(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, "migr1", opsMetaSideB,
		NewLegPick{Dn: env.dnCand(opsDnD),
			GrpDnAddrs: env.grpDnAddrs(opsMetaGrpId)}, env.cc); err != nil {
		t.Errorf("a migration of the other group: %v", err)
	}

	env = newOpsEnv(t)
	env.createRepair()
	before = env.storeRev()
	_, _, err = CreateMigration(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, noExpectRev, opsMigrName, opsDataSideA,
		env.freshLeg(opsDnD), env.cc)
	env.wantNoWrite(err, opCreateMigration, ReasonGrpHasRepair, before)
}
