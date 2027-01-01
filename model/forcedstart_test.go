package model

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The forced start's operations on the MD6 fixture: the mark ForceStartGroup
// writes, replaces and withdraws on the data group in the transaction that
// promotes the pool's primary under a new term, the sp worker's clear
// (ClearForcedStart, dnv-worker.md AR13), and the copy-target rule of the
// legs a start is given. Every refusal and every skip is checked to have
// written nothing at all, by the store's revision.

// copyTarget is the override that lets a start be given a new leg.
var copyTarget = []pb.ForcedStartOverride{
	pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
}

// forceStartLegs is ForceStartGroup on a group of the fixture slice with no
// expected revision.
func (e *opsEnv) forceStartLegs(
	grpId uint64,
	legId uint64,
	extra []uint64,
	cancel bool,
	overrides []pb.ForcedStartOverride,
) (uint64, error) {
	e.t.Helper()
	revision, _, err := ForceStartGroup(e.ctx, e.cli, e.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, opsSliceId, grpId, legId, extra,
		cancel, overrides, opsPrimaryEpoch)
	return revision, err
}

// mustForceStart is a start of grpId from legId alone, failing the test on
// an error.
func (e *opsEnv) mustForceStart(grpId, legId uint64) uint64 {
	e.t.Helper()
	revision, err := e.forceStartLegs(grpId, legId, nil, false, nil)
	if err != nil {
		e.t.Fatalf("ForceStartGroup group %d leg %d: %v", grpId, legId, err)
	}
	return revision
}

// mark is the forced-start mark of a group of the fixture slice, nil when
// none stands.
func (e *opsEnv) mark(grpId uint64) *pb.ForcedStart {
	e.t.Helper()
	return findGroup(e.slice(), grpId).GetForcedStart()
}

// TestForceStartGroup: the write puts the mark on the group with the named
// leg and the revision its own transaction commits, which it returns and
// which becomes the primary's term, the primary settling; nothing else of
// the slice changes; a second call replaces the mark under a newer term;
// the cancel withdraws it in one bump, promotes nothing and returns zero;
// and a cancel of a group with no mark writes nothing at all.
func TestForceStartGroup(t *testing.T) {
	env := newOpsEnv(t)
	want := env.slice()
	revBefore := env.spRev()
	revision := env.mustForceStart(opsDataGrpId, opsDataLegA)
	if revision != revBefore+1 || env.spRev() != revision {
		t.Fatalf("ForceStartGroup = revision %d, SpRev %d, want both %d",
			revision, env.spRev(), revBefore+1)
	}
	findGroup(want, opsDataGrpId).ForcedStart = &pb.ForcedStart{
		LegId: opsDataLegA, Revision: revision,
	}
	if got := env.slice(); !proto.Equal(got, want) {
		t.Errorf("slice: got %v, want %v", got, want)
	}
	primary := env.cntlr(opsCntlrA)
	if primary.GetPrimaryRevision() != revision || !primary.GetSettling() ||
		!primary.GetPrimary() {
		t.Errorf("the primary: %v, want promoted again under %d", primary,
			revision)
	}
	if got := env.cntlr(opsCntlrB); got.GetPrimary() ||
		got.GetPrimaryRevision() != 0 {
		t.Errorf("the standby moved: %v", got)
	}
	before := env.spRev()
	got := env.mustForceStart(opsDataGrpId, opsDataLegB)
	if mark := env.mark(opsDataGrpId); got != before+1 ||
		mark.GetLegId() != opsDataLegB || mark.GetRevision() != got ||
		env.cntlr(opsCntlrA).GetPrimaryRevision() != got {
		t.Errorf("the replace: revision %d, mark %v, want leg B at %d", got,
			mark, before+1)
	}
	term := env.cntlr(opsCntlrA).GetPrimaryRevision()
	before = env.spRev()
	got, err := env.forceStartLegs(opsDataGrpId, 0, nil, true, nil)
	if err != nil || got != 0 || env.mark(opsDataGrpId) != nil ||
		env.spRev() != before+1 {
		t.Fatalf("the cancel = %d, %v, mark %v", got, err,
			env.mark(opsDataGrpId))
	}
	if env.cntlr(opsCntlrA).GetPrimaryRevision() != term {
		t.Errorf("the cancel promoted the primary again")
	}
	store := env.storeRev()
	if got, err := env.forceStartLegs(opsDataGrpId, 0, nil, true,
		nil); err != nil || got != 0 || env.storeRev() != store {
		t.Errorf("a cancel with no mark: %d, %v, or it wrote", got, err)
	}
}

// TestForceStartGroupTakesTheToken: a stale token is refused first; the
// token of the pool's revision writes.
func TestForceStartGroupTakesTheToken(t *testing.T) {
	env := newOpsEnv(t)
	token := env.spRev()
	before := env.storeRev()
	_, _, err := ForceStartGroup(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, token+1, opsSliceId, opsDataGrpId, opsDataLegA,
		nil, false, nil, opsPrimaryEpoch)
	env.wantNoWrite(err, opForceStartGroup, ReasonStaleRevision, before)
	if _, _, err := ForceStartGroup(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, token, opsSliceId, opsDataGrpId, opsDataLegA,
		nil, false, nil, opsPrimaryEpoch); err != nil {
		t.Errorf("the write with the token: %v", err)
	}
}

// TestForceStartGroupJudgesTheNewTermAfresh: the write's re-promotion
// clears the primary's err_epoch, as RepromotePrimary does, and marks it
// settling, so that an epoch the broken group stamped before the start
// cannot fail the primary over, to a term past the mark's, before its agent
// acts on the mark; a cancel promotes nothing and leaves the epoch as it is.
func TestForceStartGroupJudgesTheNewTermAfresh(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, opsBadEpoch)
	env.setCntlrSettling(opsCntlrA, false)
	revision := env.mustForceStart(opsDataGrpId, opsDataLegA)
	primary := env.cntlr(opsCntlrA)
	if primary.GetErrEpoch() != 0 || !primary.GetSettling() ||
		primary.GetPrimaryRevision() != revision || !primary.GetPrimary() {
		t.Errorf("the primary after the start: %v, want err_epoch 0, "+
			"settling, primary_revision %d", primary, revision)
	}
	env.setCntlrErr(opsCntlrA, opsBadEpoch)
	if _, err := env.forceStartLegs(opsDataGrpId, 0, nil, true,
		nil); err != nil {
		t.Fatalf("the cancel: %v", err)
	}
	if got := env.cntlr(opsCntlrA); got.GetErrEpoch() != opsBadEpoch ||
		got.GetPrimaryRevision() != revision {
		t.Errorf("the cancel moved the primary: %v", got)
	}
}

// TestForceStartGroupGivesFurtherLegs: the start is given the named leg and
// the further legs, which the mark carries with the overrides as given.
func TestForceStartGroupGivesFurtherLegs(t *testing.T) {
	env := newOpsEnv(t)
	overrides := []pb.ForcedStartOverride{
		pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
	}
	revision, err := env.forceStartLegs(opsDataGrpId, opsDataLegA,
		[]uint64{opsDataLegB}, false, overrides)
	if err != nil {
		t.Fatalf("ForceStartGroup: %v", err)
	}
	want := &pb.ForcedStart{LegId: opsDataLegA, Revision: revision,
		OverrideList: overrides, ExtraLegIdList: []uint64{opsDataLegB}}
	if got := env.mark(opsDataGrpId); !proto.Equal(got, want) {
		t.Errorf("mark %v, want %v", got, want)
	}
	if !forcedStartNames(findGroup(env.slice(), opsDataGrpId), opsDataLegB) {
		t.Errorf("forcedStartNames misses a further leg")
	}
}

// TestForceStartGroupNamesANewLeg: a new leg of the group's open repair or
// migration may be given to the start, a copy target, only with the
// override COPY_TARGET; an ABORTED repair's or migration's is no leg of the
// group.
func TestForceStartGroupNamesANewLeg(t *testing.T) {
	env := newOpsEnv(t)
	repId, legId := env.createRepair()
	before := env.storeRev()
	_, err := env.forceStartLegs(opsDataGrpId, legId, nil, false, nil)
	env.wantNoWrite(err, opForceStartGroup, ReasonCopyTarget, before)
	_, err = env.forceStartLegs(opsDataGrpId, opsDataLegA,
		[]uint64{legId}, false, nil)
	env.wantNoWrite(err, opForceStartGroup, ReasonCopyTarget, before)
	if _, err := env.forceStartLegs(opsDataGrpId, legId, nil, false,
		copyTarget); err != nil {
		t.Errorf("a new leg with COPY_TARGET: %v", err)
	}
	if _, err := env.forceStartLegs(opsDataGrpId, 0, nil, true,
		nil); err != nil {
		t.Fatalf("the cancel: %v", err)
	}
	env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_ABORTED)
	before = env.storeRev()
	_, err = env.forceStartLegs(opsDataGrpId, legId, nil, false, copyTarget)
	env.wantNoWrite(err, opForceStartGroup, ReasonLegNotNamable, before)

	env = newOpsEnv(t)
	migrId, migrLeg := env.createMigration()
	if _, err := env.forceStartLegs(opsDataGrpId, opsDataLegA,
		[]uint64{migrLeg}, false, copyTarget); err != nil {
		t.Errorf("a migration's new leg with COPY_TARGET: %v", err)
	}
	if _, err := env.forceStartLegs(opsDataGrpId, 0, nil, true,
		nil); err != nil {
		t.Fatalf("the cancel: %v", err)
	}
	env.setMigrState(migrId, pb.MigrState_MIGR_STATE_ABORTED)
	before = env.storeRev()
	_, err = env.forceStartLegs(opsDataGrpId, migrLeg, nil, false,
		copyTarget)
	env.wantNoWrite(err, opForceStartGroup, ReasonLegNotNamable, before)
}

// TestForceStartGroupPreconditions: every refusal of a write.
func TestForceStartGroupPreconditions(t *testing.T) {
	type call struct {
		sliceId, grpId, legId uint64
		extra                 []uint64
	}
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv, c *call)
		reason string
	}{
		{"a leg of another group", func(_ *opsEnv, c *call) {
			c.legId = opsMetaLegA
		}, ReasonLegNotNamable},
		{"a further leg of another group", func(_ *opsEnv, c *call) {
			c.extra = []uint64{opsMetaLegA}
		}, ReasonLegNotNamable},
		{"a leg named twice", func(_ *opsEnv, c *call) {
			c.extra = []uint64{opsDataLegA}
		}, ReasonLegNotNamable},
		{"a further leg named twice", func(_ *opsEnv, c *call) {
			c.extra = []uint64{opsDataLegB, opsDataLegB}
		}, ReasonLegNotNamable},
		{"more legs than a mirror holds", func(_ *opsEnv, c *call) {
			c.extra = []uint64{opsDataLegB, 9001, 9002}
		}, ReasonLegNotNamable},
		{"no primary", func(env *opsEnv, _ *call) {
			cntlr := env.cntlr(opsCntlrA)
			cntlr.Primary = false
			mustPut(env.t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA),
				cntlr)
		}, ReasonNoPrimary},
		{"a disabled primary", func(env *opsEnv, _ *call) {
			cntlr := env.cntlr(opsCntlrA)
			cntlr.Disabled = true
			mustPut(env.t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA),
				cntlr)
		}, ReasonPrimaryDisabled},
		// A leg outside leg_list is looked up in the group's repair and
		// migration, whose lost records are refused as their loads refuse
		// them.
		{"repair record missing", func(env *opsEnv, c *call) {
			_, c.legId = env.createRepair()
			env.delKey(RepairKey(env.cid, opsSpId, opsRepName))
		}, "repair record missing"},
		{"migration record missing", func(env *opsEnv, c *call) {
			conf := env.spConf()
			conf.MigrNameList = []string{opsMigrName}
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			c.legId = 9001
		}, "migration record missing"},
		// A leg of leg_list the finish of the group's repair or migration
		// frees: the bad leg of a STARTED repair and the leg a WHOLE
		// migration moved, named or further.
		{"the bad leg of a started repair", func(env *opsEnv, c *call) {
			repId, _ := env.createRepair()
			env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_STARTED)
			c.legId = opsDataLegB
		}, ReasonLegNotNamable},
		{"the bad leg of a started repair as a further leg",
			func(env *opsEnv, c *call) {
				repId, _ := env.createRepair()
				env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_STARTED)
				c.extra = []uint64{opsDataLegB}
			}, ReasonLegNotNamable},
		{"the leg a whole migration moved", func(env *opsEnv, c *call) {
			migrId, _ := env.createMigration()
			env.setMigrState(migrId, pb.MigrState_MIGR_STATE_WHOLE)
			c.legId = opsDataLegB
		}, ReasonLegNotNamable},
		{"the leg a whole migration moved as a further leg",
			func(env *opsEnv, c *call) {
				migrId, _ := env.createMigration()
				env.setMigrState(migrId, pb.MigrState_MIGR_STATE_WHOLE)
				c.extra = []uint64{opsDataLegB}
			}, ReasonLegNotNamable},
		{"a level that builds no mirror", func(env *opsEnv, _ *call) {
			env.setLevel(pb.SpLevel_SP_LEVEL_NO_MIRROR)
		}, reasonRepairLevelNoMirror},
		{"group not found", func(_ *opsEnv, c *call) {
			c.grpId = 9999
		}, "group not found"},
		{"slice not found", func(_ *opsEnv, c *call) {
			c.sliceId = 9999
		}, "slice not found"},
		{"sp deleting", func(env *opsEnv, _ *call) {
			env.setDeleting()
		}, "sp deleting"},
		{"sp id changed", func(env *opsEnv, _ *call) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "sp id changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			c := &call{sliceId: opsSliceId, grpId: opsDataGrpId,
				legId: opsDataLegA}
			tc.setup(env, c)
			before := env.storeRev()
			_, _, err := ForceStartGroup(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, noExpectRev, c.sliceId, c.grpId, c.legId,
				c.extra, false, nil, opsPrimaryEpoch)
			env.wantNoWrite(err, opForceStartGroup, tc.reason, before)
		})
	}
}

// TestForceStartGroupLevels: a write is refused from NO_MIRROR up, and a
// cancel runs at every level, a mark that stands acting once the level is
// lowered.
func TestForceStartGroupLevels(t *testing.T) {
	env := newOpsEnv(t)
	env.mustForceStart(opsDataGrpId, opsDataLegA)
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_READONLY, pb.SpLevel_SP_LEVEL_NO_STORE,
	} {
		env.setLevel(level)
		if _, err := env.forceStartLegs(opsDataGrpId, opsDataLegB, nil,
			false, nil); err != nil {
			t.Errorf("a write at %v: %v", level, err)
		}
	}
	env.setLevel(pb.SpLevel_SP_LEVEL_DISABLE)
	if _, err := env.forceStartLegs(opsDataGrpId, 0, nil, true,
		nil); err != nil || env.mark(opsDataGrpId) != nil {
		t.Errorf("a cancel at DISABLE: %v", err)
	}
}

// TestForceStartGroupCancelPreconditions: the cancel makes the write's
// checks but the level's, the legs' and the primary's, each refusal with
// nothing written: the token first, then the pool and the group.
func TestForceStartGroupCancelPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(env *opsEnv)
		sliceId   uint64
		grpId     uint64
		expectRev uint64
		reason    string
	}{
		{name: "stale revision", expectRev: 99, reason: ReasonStaleRevision},
		{name: "sp deleting", setup: func(env *opsEnv) { env.setDeleting() },
			reason: "sp deleting"},
		{name: "sp id changed", setup: func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, reason: "sp id changed"},
		{name: "group not found", grpId: 9999, reason: "group not found"},
		{name: "slice not found", sliceId: 9999, reason: "slice not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.mustForceStart(opsDataGrpId, opsDataLegA)
			if tc.setup != nil {
				tc.setup(env)
			}
			sliceId, grpId := opsSliceId, opsDataGrpId
			if tc.sliceId != 0 {
				sliceId = tc.sliceId
			}
			if tc.grpId != 0 {
				grpId = tc.grpId
			}
			before := env.storeRev()
			_, _, err := ForceStartGroup(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, tc.expectRev, sliceId, grpId, 0, nil,
				true, nil, opsPrimaryEpoch)
			env.wantNoWrite(err, opForceStartGroup, tc.reason, before)
		})
	}
}

// TestClearForcedStart: the sp worker's clear withdraws the mark its ref
// names, once the ref's acted term, the term the primary reports it
// force-started the group at, is the mark's revision, with one SpRev bump,
// and reports the revision; a stale ref — a mark replaced or withdrawn since,
// a group or a slice that is gone — is skipped with nothing written, and so
// is a ref whose acted term is not the mark's revision and not above the
// group's forced term.
func TestClearForcedStart(t *testing.T) {
	env := newOpsEnv(t)
	revision := env.mustForceStart(opsDataGrpId, opsDataLegA)
	ref := ForcedStartRef{SliceId: opsSliceId, GrpId: opsDataGrpId,
		LegId: opsDataLegA, Revision: revision, ActedTerm: revision}
	for _, stale := range []ForcedStartRef{
		{SliceId: opsSliceId, GrpId: opsDataGrpId, LegId: opsDataLegA,
			Revision: revision},
		{SliceId: opsSliceId, GrpId: opsDataGrpId, LegId: opsDataLegB,
			Revision: revision},
		{SliceId: opsSliceId, GrpId: opsDataGrpId, LegId: opsDataLegA,
			Revision: revision - 1},
		{SliceId: opsSliceId, GrpId: 9999, LegId: opsDataLegA,
			Revision: revision},
		{SliceId: 9999, GrpId: opsDataGrpId, LegId: opsDataLegA,
			Revision: revision},
	} {
		before := env.storeRev()
		cleared, rev, err := ClearForcedStart(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, stale)
		if err != nil || cleared || rev != 0 || env.storeRev() != before {
			t.Errorf("stale ref %+v: %v, %d, %v", stale, cleared, rev, err)
		}
	}
	before := env.spRev()
	cleared, rev, err := ClearForcedStart(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, ref)
	if err != nil || !cleared || rev != before+1 ||
		env.mark(opsDataGrpId) != nil {
		t.Fatalf("the clear: %v, %d, %v", cleared, rev, err)
	}
	env.setDeleting()
	_, _, err = ClearForcedStart(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, ref)
	wantPrecondition(t, err, opClearForcedStart)
}

// TestClearForcedStartRefusesAnotherPool: a pool recreated under the name
// with another sp id is refused, as every repair operation refuses it, and
// so is a pool being deleted, each with nothing written.
func TestClearForcedStartRefusesAnotherPool(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv)
		reason string
	}{
		{"sp id changed", func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "sp id changed"},
		{"sp deleting", func(env *opsEnv) { env.setDeleting() },
			"sp deleting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			revision := env.mustForceStart(opsDataGrpId, opsDataLegA)
			tc.setup(env)
			before := env.storeRev()
			_, _, err := ClearForcedStart(env.ctx, env.cli, env.cid,
				opsShard, opsSpId, opsSpName, ForcedStartRef{
					SliceId: opsSliceId, GrpId: opsDataGrpId,
					LegId: opsDataLegA, Revision: revision,
				})
			env.wantNoWrite(err, opClearForcedStart, tc.reason, before)
		})
	}
}

// TestTheMarkLeavesWithItsLeg: a finish takes a mark that names the leg it
// takes out of the group, as the named leg or a further leg, and keeps one
// that names only legs that stay.
func TestTheMarkLeavesWithItsLeg(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark *pb.ForcedStart
		gone bool
	}{
		{"the named leg", &pb.ForcedStart{LegId: opsDataLegB, Revision: 2},
			true},
		{"a further leg", &pb.ForcedStart{LegId: opsDataLegA, Revision: 2,
			ExtraLegIdList: []uint64{opsDataLegB}}, true},
		{"another leg", &pb.ForcedStart{LegId: opsDataLegA, Revision: 2},
			false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			repId, _ := env.createRepair()
			env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_STARTED)
			slice := env.slice()
			findGroup(slice, opsDataGrpId).ForcedStart = tc.mark
			mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId),
				slice)
			if _, err := FinishRepair(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, noExpectRev, opsRepName, repId,
				env.cc); err != nil {
				t.Fatalf("FinishRepair: %v", err)
			}
			if got := env.mark(opsDataGrpId); (got == nil) != tc.gone ||
				(!tc.gone && !proto.Equal(got, tc.mark)) {
				t.Errorf("mark after the finish: %v", got)
			}
		})
	}
}

// TestForceStartGroupNamesALegItsFinishKeeps: the bad leg of a repair may be
// named while the repair is CREATED, before its replace runs, and once it is
// ABORTED, its replace undone; the leg a migration moves may be named while
// it copies. Only the STARTED repair's and the WHOLE migration's leg, which
// their finish frees, are refused (TestForceStartGroupPreconditions).
func TestForceStartGroupNamesALegItsFinishKeeps(t *testing.T) {
	env := newOpsEnv(t)
	repId, _ := env.createRepair()
	if _, err := env.forceStartLegs(opsDataGrpId, opsDataLegB, nil, false,
		nil); err != nil {
		t.Errorf("the bad leg of a CREATED repair: %v", err)
	}
	env.toStage(opsRepName, repId, pb.RepStage_REP_STAGE_ABORTED)
	if _, err := env.forceStartLegs(opsDataGrpId, opsDataLegA,
		[]uint64{opsDataLegB}, false, nil); err != nil {
		t.Errorf("the bad leg of an ABORTED repair: %v", err)
	}

	env = newOpsEnv(t)
	env.createMigration()
	if _, err := env.forceStartLegs(opsDataGrpId, opsDataLegB, nil, false,
		nil); err != nil {
		t.Errorf("the leg a COPYING migration moves: %v", err)
	}
}

// TestClearForcedStartRecordsTheForcedTerm: the clear raises the group's
// forced_term to the acted term the report names, with or without a mark,
// and never lowers it; a raise with no mark to clear writes the group and
// bumps SpRev all the same, and reports no clear.
func TestClearForcedStartRecordsTheForcedTerm(t *testing.T) {
	env := newOpsEnv(t)
	forcedTerm := func() uint64 {
		return findGroup(env.slice(), opsDataGrpId).GetForcedTerm()
	}
	revision := env.mustForceStart(opsDataGrpId, opsDataLegA)
	before := env.spRev()
	cleared, rev, err := ClearForcedStart(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, ForcedStartRef{
			SliceId: opsSliceId, GrpId: opsDataGrpId, LegId: opsDataLegA,
			Revision: revision, ActedTerm: revision,
		})
	if err != nil || !cleared || rev != before+1 || forcedTerm() != revision {
		t.Fatalf("the clear: %v, %d, %v, forced_term %d, want %d", cleared,
			rev, err, forcedTerm(), revision)
	}

	// No mark, a larger acted term: the term alone, one bump.
	before = env.spRev()
	cleared, rev, err = ClearForcedStart(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, ForcedStartRef{
			SliceId: opsSliceId, GrpId: opsDataGrpId, ActedTerm: revision + 5,
		})
	if err != nil || cleared || rev != before+1 ||
		forcedTerm() != revision+5 {
		t.Fatalf("the raise alone: %v, %d, %v, forced_term %d", cleared, rev,
			err, forcedTerm())
	}

	// A smaller acted term, and the same: nothing written.
	for _, acted := range []uint64{revision, revision + 5} {
		store := env.storeRev()
		cleared, rev, err = ClearForcedStart(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, ForcedStartRef{
				SliceId: opsSliceId, GrpId: opsDataGrpId, ActedTerm: acted,
			})
		if err != nil || cleared || rev != 0 || env.storeRev() != store ||
			forcedTerm() != revision+5 {
			t.Errorf("acted term %d: %v, %d, %v, forced_term %d", acted,
				cleared, rev, err, forcedTerm())
		}
	}

	// A mark the report did not act on at its revision, on a group of
	// forced term zero: the term is raised, the mark stays.
	env = newOpsEnv(t)
	mark := env.mustForceStart(opsDataGrpId, opsDataLegB)
	cleared, _, err = ClearForcedStart(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, ForcedStartRef{
			SliceId: opsSliceId, GrpId: opsDataGrpId, LegId: opsDataLegB,
			Revision: mark, ActedTerm: mark - 1,
		})
	if err != nil || cleared || env.mark(opsDataGrpId) == nil ||
		forcedTerm() != mark-1 {
		t.Errorf("a mark not acted on: %v, %v, mark %v, forced_term %d",
			cleared, err, env.mark(opsDataGrpId), forcedTerm())
	}
}

// opsSliceB and its data group's ids: a second slice of the fixture pool,
// for the marks a forced start carries.
const (
	opsSliceB      = uint64(302)
	opsSliceBGrp   = uint64(403)
	opsSliceBLegA  = uint64(423)
	opsSliceBLegB  = uint64(424)
	opsSliceBSideA = uint64(443)
	opsSliceBSideB = uint64(444)
)

// putSliceB adds a second slice to the fixture pool: one data group of two
// legs on dn-a and dn-b, listed after the fixture's slice.
func (e *opsEnv) putSliceB() {
	e.t.Helper()
	mustPut(e.t, e.cli, SliceKey(e.cid, opsSpId, opsSliceB), &pb.Slice{
		SliceIdx: 1,
		DataGrpList: []*pb.Group{{
			GrpId:    opsSliceBGrp,
			ExtCnt:   opsDataExtCnt,
			DataSize: opsDataSize,
			Created:  true,
			LegList: []*pb.Leg{
				{LegId: opsSliceBLegA, LegIdx: 0, SideList: []*pb.Side{
					opsSide(opsSliceBSideA, opsDnA, true)}},
				{LegId: opsSliceBLegB, LegIdx: 1, SideList: []*pb.Side{
					opsSide(opsSliceBSideB, opsDnB, true)}},
			},
		}},
	})
	conf := e.spConf()
	conf.SliceIdList = append(conf.SliceIdList, opsSliceB)
	mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
}

// putMarkIn plants a mark on a group of a slice, as a write of one leaves
// it, and returns it.
func (e *opsEnv) putMarkIn(
	sliceId, grpId uint64, mark *pb.ForcedStart,
) *pb.ForcedStart {
	e.t.Helper()
	slice := &pb.Slice{}
	e.get(SliceKey(e.cid, opsSpId, sliceId), slice)
	findGroup(slice, grpId).ForcedStart = mark
	mustPut(e.t, e.cli, SliceKey(e.cid, opsSpId, sliceId), slice)
	return mark
}

// markIn is the mark of a group of a slice, nil when none stands.
func (e *opsEnv) markIn(sliceId, grpId uint64) *pb.ForcedStart {
	e.t.Helper()
	slice := &pb.Slice{}
	e.get(SliceKey(e.cid, opsSpId, sliceId), slice)
	return findGroup(slice, grpId).GetForcedStart()
}

// TestForceStartGroupCarriesStandingMarks: a write carries every other
// standing mark of the pool, in every slice, to its own revision, with one
// bump of the pool and nothing else of the marks changed, and returns the
// carried groups; a carried mark that names a leg it may no longer name
// refuses the whole call with ReasonCarriedMark, with nothing written; a
// cancel carries nothing.
func TestForceStartGroupCarriesStandingMarks(t *testing.T) {
	setup := func(t *testing.T) (*opsEnv, *pb.ForcedStart, *pb.ForcedStart) {
		env := newOpsEnv(t)
		env.putSliceB()
		old := env.spRev()
		meta := env.putMarkIn(opsSliceId, opsMetaGrpId, &pb.ForcedStart{
			LegId: opsMetaLegA, Revision: old,
			ExtraLegIdList: []uint64{opsMetaLegB},
			OverrideList: []pb.ForcedStartOverride{
				pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG},
		})
		other := env.putMarkIn(opsSliceB, opsSliceBGrp, &pb.ForcedStart{
			LegId: opsSliceBLegB, Revision: old - 1,
		})
		return env, meta, other
	}

	t.Run("carried", func(t *testing.T) {
		env, meta, other := setup(t)
		before := env.spRev()
		revision, carried, err := ForceStartGroup(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, noExpectRev, opsSliceId,
			opsDataGrpId, opsDataLegA, nil, false, nil, opsPrimaryEpoch)
		if err != nil {
			t.Fatalf("ForceStartGroup: %v", err)
		}
		if revision != before+1 || env.spRev() != revision {
			t.Fatalf("revision %d, SpRev %d, want both %d", revision,
				env.spRev(), before+1)
		}
		if want := []uint64{opsMetaGrpId, opsSliceBGrp}; !slices.Equal(
			carried, want) {
			t.Errorf("carried %v, want %v", carried, want)
		}
		meta.Revision, other.Revision = revision, revision
		if got := env.markIn(opsSliceId, opsMetaGrpId); !proto.Equal(got,
			meta) {
			t.Errorf("the meta group's mark %v, want %v", got, meta)
		}
		if got := env.markIn(opsSliceB, opsSliceBGrp); !proto.Equal(got,
			other) {
			t.Errorf("the other slice's mark %v, want %v", got, other)
		}
		if got := env.mark(opsDataGrpId); got.GetRevision() != revision {
			t.Errorf("the call's own mark %v", got)
		}
	})

	t.Run("a mark that may not be carried", func(t *testing.T) {
		env, _, _ := setup(t)
		env.putMarkIn(opsSliceB, opsSliceBGrp, &pb.ForcedStart{
			LegId: opsMetaLegA, Revision: env.spRev(),
		})
		before := env.storeRev()
		_, carried, err := ForceStartGroup(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, noExpectRev, opsSliceId,
			opsDataGrpId, opsDataLegA, nil, false, nil, opsPrimaryEpoch)
		env.wantNoWrite(err, opForceStartGroup, ReasonCarriedMark, before)
		if carried != nil {
			t.Errorf("a refusal returned carried %v", carried)
		}
	})

	t.Run("a cancel carries nothing", func(t *testing.T) {
		env, meta, other := setup(t)
		env.putMarkIn(opsSliceId, opsDataGrpId, &pb.ForcedStart{
			LegId: opsDataLegA, Revision: env.spRev(),
		})
		_, carried, err := ForceStartGroup(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, noExpectRev, opsSliceId,
			opsDataGrpId, 0, nil, true, nil, opsPrimaryEpoch)
		if err != nil || carried != nil {
			t.Fatalf("the cancel: %v, carried %v", err, carried)
		}
		if got := env.markIn(opsSliceId, opsMetaGrpId); !proto.Equal(got,
			meta) {
			t.Errorf("the cancel moved the meta group's mark: %v", got)
		}
		if got := env.markIn(opsSliceB, opsSliceBGrp); !proto.Equal(got,
			other) {
			t.Errorf("the cancel moved the other slice's mark: %v", got)
		}
	})
}
