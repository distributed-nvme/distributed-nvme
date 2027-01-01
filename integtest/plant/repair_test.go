package plant

import (
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The etcd-backed tests of the repairs the library plants: each read back
// through model as the worker reads it, the setters, the ids the records
// hold kept apart from later plants, and the drain giving back what the
// records charged.

// TestPutRepairReadBack plants a repair of the small pool's metadata group
// and reads it back, then drives every setter on it.
func TestPutRepairReadBack(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	cid, ref := c.cl.Id, c.sp.Ref
	revBefore := c.spRev(t, ctx)
	extCnt := c.sp.Groups[0].ExtCnt

	rep, err := PutRepair(ctx, c.cli, c.cl, ref, RepairSpec{
		Name: "rep0", GrpId: 2, BadLegId: 4, Dn: 5,
	})
	if err != nil {
		t.Fatalf("PutRepair: %v", err)
	}
	if rep.Id != 12 || rep.LegId != 13 || rep.SideId != 14 ||
		rep.SliceId != 1 || rep.Addr != dnAddr(5) || rep.ExtCnt != extCnt ||
		rep.SpRev != revBefore+1 {
		t.Errorf("PutRepair = %+v, want ids 12, 13 and 14 on dn 5, one bump",
			rep)
	}
	c.dnHolds(t, ctx, 5, nodeFree-extCnt, nodeFree, []*pb.SidePointer{
		{SpId: ref.Id, LegId: 13, SideId: 14},
	}, rep.DnRevision)

	state := c.load(t, ctx)
	gotRep := state.Repairs["rep0"]
	newSide := gotRep.GetNewLegList()[0].GetSideList()[0]
	if gotRep.GetRepId() != 12 ||
		gotRep.GetRepStage() != pb.RepStage_REP_STAGE_CREATED ||
		len(gotRep.GetNewLegList()) != 1 ||
		gotRep.GetNewLegList()[0].GetLegIdx() != 2 ||
		newSide.GetProvisioned() || newSide.GetDnId() != 5 ||
		!equalU64(gotRep.GetBadLegIdList(), 4) {
		t.Errorf("repair rep0 = %v", gotRep)
	}
	grp := state.Slices[1].GetMetaGrpList()[0]
	if grp.GetRepName() != "rep0" {
		t.Errorf("group 2 = %v", grp)
	}

	// The ids the records hold are claimed, a group holds one repair, and a
	// name is one repair's.
	for _, tc := range []struct {
		name string
		put  func() error
		want string
	}{
		{"a side id the repair holds", func() error {
			_, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
				Name: "m0", SrcSide: 10, DstSide: 14, DstDn: 4,
			})
			return err
		}, "side id 0xe is already used"},
		{"a leg id the repair holds", func() error {
			_, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
				Name: "m0", SrcSide: 10, NewLeg: 13, DstDn: 4,
			})
			return err
		}, "leg id 0xd is already used"},
		{"a second repair of the group", func() error {
			_, err := PutRepair(ctx, c.cli, c.cl, ref, RepairSpec{
				Name: "rep1", GrpId: 2, BadLegId: 3, Dn: 4,
			})
			return err
		}, "has the repair"},
		{"a name in use", func() error {
			_, err := PutRepair(ctx, c.cli, c.cl, ref, RepairSpec{
				Name: "rep0", GrpId: 5, BadLegId: 6, Dn: 4,
			})
			return err
		}, "already exists"},
		{"a bad leg the group does not hold", func() error {
			_, err := PutRepair(ctx, c.cli, c.cl, ref, RepairSpec{
				Name: "rep1", GrpId: 5, BadLegId: 3, Dn: 4,
			})
			return err
		}, "no leg 0x3 in its leg_list"},
	} {
		err := tc.put()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error with %q", tc.name, err, tc.want)
		}
	}

	if old, err := SetRepairLegEpoch(ctx, c.cli, c.cl, ref, "rep0", 13,
		7); err != nil || old != 0 {
		t.Errorf("SetRepairLegEpoch = %d, %v", old, err)
	}
	if old, err := SetRepairSideEpoch(ctx, c.cli, c.cl, ref, "rep0", 14,
		8); err != nil || old != 0 {
		t.Errorf("SetRepairSideEpoch = %d, %v", old, err)
	}
	if _, err := SetRepairSideEpoch(ctx, c.cli, c.cl, ref, "rep0", 13,
		9); err == nil {
		t.Errorf("SetRepairSideEpoch of a side the repair does not hold " +
			"succeeded")
	}
	flipped, spRev, err := SetRepairProvisioned(ctx, c.cli, c.cl, ref,
		"rep0", 13, 14)
	if err != nil || !flipped || spRev != c.spRev(t, ctx) {
		t.Errorf("SetRepairProvisioned = %v, %d, %v", flipped, spRev, err)
	}
	if again, _, err := SetRepairProvisioned(ctx, c.cli, c.cl, ref, "rep0",
		13, 14); err != nil || again {
		t.Errorf("a second SetRepairProvisioned = %v, %v", again, err)
	}
	repId, _, err := SetRepairAbort(ctx, c.cli, c.cl, ref, "rep0")
	if err != nil || repId != 12 {
		t.Errorf("SetRepairAbort = %d, %v", repId, err)
	}
	repId, spRev, err = SetRepairStage(ctx, c.cli, c.cl, ref, "rep0",
		pb.RepStage_REP_STAGE_ABORTED)
	if err != nil || repId != 12 || spRev != c.spRev(t, ctx) {
		t.Errorf("SetRepairStage = %d, %d, %v", repId, spRev, err)
	}
	state = c.load(t, ctx)
	gotRep = state.Repairs["rep0"]
	newLeg := gotRep.GetNewLegList()[0]
	if gotRep.GetRepStage() != pb.RepStage_REP_STAGE_ABORTED ||
		!gotRep.GetTryToAbort() || newLeg.GetErrEpoch() != 7 ||
		newLeg.GetSideList()[0].GetErrEpoch() != 8 ||
		!newLeg.GetSideList()[0].GetProvisioned() {
		t.Errorf("repair rep0 after the setters = %v", gotRep)
	}
	mustGet(t, ctx, c.cli, model.RepairKey(cid, ref.Id, "rep0"), &pb.Repair{})
}

// TestDrainGivesBackRepairs plants a repair on one of a slice's groups and
// a migration of a leg of the other, drains the pool through DrainSp, and
// checks that every DN got back every extent and pointer the records took.
func TestDrainGivesBackRepairs(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	cid, ref := c.cl.Id, c.sp.Ref
	if _, err := PutRepair(ctx, c.cli, c.cl, ref, RepairSpec{
		Name: "rep0", GrpId: 2, BadLegId: 4, Dn: 5,
	}); err != nil {
		t.Fatalf("PutRepair: %v", err)
	}
	if _, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m0", SrcSide: 10, DstDn: 4,
		State: pb.MigrState_MIGR_STATE_WHOLE,
	}); err != nil {
		t.Fatalf("PutMigr: %v", err)
	}
	if _, err := SetDeleting(ctx, c.cli, c.cl, ref); err != nil {
		t.Fatalf("SetDeleting: %v", err)
	}
	drain, err := DrainSp(ctx, c.cli, c.cl, ref, 4096)
	if err != nil || !drain.Deleted || drain.RepairCnt != 1 ||
		drain.MigrCnt != 1 {
		t.Fatalf("DrainSp = %+v, %v, want one repair and one migration",
			drain, err)
	}
	mustAbsent(t, ctx, c.cli, model.RepairKey(cid, ref.Id, "rep0"),
		&pb.Repair{})
	mustAbsent(t, ctx, c.cli, model.MigrationKey(cid, ref.Id, "m0"),
		&pb.Migration{})
	for dnId := uint64(1); dnId <= 5; dnId++ {
		dn := c.dnConf(t, ctx, dnId)
		if dn.GetFreeExtCnt() != nodeFree || len(dn.GetSidePtrList()) != 0 {
			t.Errorf("dn %d after the drain = %v, want %d free and no side",
				dnId, dn, nodeFree)
		}
	}
}

// TestForceStartGroup drives the forced-start mark through ForceStartGroup:
// a mark on a slice's group carries the revision its own write committed,
// which the primary takes as its new term, with the further legs and the
// overrides the start was given; a second call replaces it; a repair's new
// leg needs the copy-target override; a cancel withdraws the mark with one
// bump and a second cancel writes nothing; an unknown group and a leg the
// mark may not name are refused.
func TestForceStartGroup(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	ref := c.sp.Ref
	revBefore := c.spRev(t, ctx)
	dataMark := func() *pb.ForcedStart {
		return c.load(t, ctx).Slices[1].GetDataGrpList()[0].GetForcedStart()
	}

	revision, spRev, err := ForceStartGroup(ctx, c.cli, c.cl, ref,
		ForceStart{GrpId: 5, LegId: 7, ExtraLegs: []uint64{6},
			Overrides: []pb.ForcedStartOverride{
				pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG}})
	if err != nil || revision != revBefore+1 || spRev != revision {
		t.Fatalf("ForceStartGroup = %d, %d, %v; want the mark at %d, the "+
			"pool there too", revision, spRev, err, revBefore+1)
	}
	if got := dataMark(); got.GetLegId() != 7 ||
		got.GetRevision() != revision ||
		!equalU64(got.GetExtraLegIdList(), 6) ||
		len(got.GetOverrideList()) != 1 {
		t.Fatalf("group 5's mark = %v, want leg 7 and 6 at %d", got,
			revision)
	}
	if term := c.load(t, ctx).Cntlrs[1].GetPrimaryRevision(); term !=
		revision {
		t.Fatalf("the primary's term = %d, want the mark's %d", term,
			revision)
	}
	revision, _, err = ForceStartGroup(ctx, c.cli, c.cl, ref,
		ForceStart{GrpId: 5, LegId: 6})
	if err != nil || revision != revBefore+2 {
		t.Fatalf("a second ForceStartGroup = %d, %v", revision, err)
	}
	if got := dataMark(); got.GetLegId() != 6 || got.GetRevision() != revision ||
		len(got.GetExtraLegIdList()) != 0 {
		t.Fatalf("group 5's mark = %v, want leg 6 alone at %d, replaced",
			got, revision)
	}

	rep, err := PutRepair(ctx, c.cli, c.cl, ref, RepairSpec{
		Name: "rep0", GrpId: 5, BadLegId: 7, Dn: 4,
	})
	if err != nil {
		t.Fatalf("PutRepair: %v", err)
	}
	if _, _, err := ForceStartGroup(ctx, c.cli, c.cl, ref, ForceStart{
		GrpId: 5, LegId: 6, ExtraLegs: []uint64{rep.LegId},
	}); err == nil || !strings.Contains(err.Error(), model.ReasonCopyTarget) {
		t.Errorf("a repair's new leg with no override: %v", err)
	}
	if _, _, err := ForceStartGroup(ctx, c.cli, c.cl, ref, ForceStart{
		GrpId: 5, LegId: 6, ExtraLegs: []uint64{rep.LegId},
		Overrides: []pb.ForcedStartOverride{
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET},
	}); err != nil {
		t.Errorf("a repair's new leg with the override: %v", err)
	}

	revBefore = c.spRev(t, ctx)
	revision, spRev, err = ForceStartGroup(ctx, c.cli, c.cl, ref,
		ForceStart{GrpId: 5, Cancel: true})
	if err != nil || revision != 0 || spRev != revBefore+1 {
		t.Fatalf("a cancel = %d, %d, %v; want no mark and one bump",
			revision, spRev, err)
	}
	if got := dataMark(); got != nil {
		t.Fatalf("group 5's mark %v outlived its cancel", got)
	}
	if revision, spRev, err = ForceStartGroup(ctx, c.cli, c.cl, ref,
		ForceStart{GrpId: 5, Cancel: true}); err != nil || revision != 0 ||
		spRev != revBefore+1 {
		t.Fatalf("a second cancel = %d, %d, %v; want no write", revision,
			spRev, err)
	}

	if _, _, err := ForceStartGroup(ctx, c.cli, c.cl, ref,
		ForceStart{GrpId: 99, LegId: 7}); err == nil ||
		!strings.Contains(err.Error(), "no group") {
		t.Errorf("an unknown group: %v", err)
	}
	if _, _, err := ForceStartGroup(ctx, c.cli, c.cl, ref,
		ForceStart{GrpId: 5, LegId: 3}); err == nil ||
		!strings.Contains(err.Error(), model.ReasonLegNotNamable) {
		t.Errorf("a leg of another group: %v", err)
	}
}

// TestSetOperatorInCharge drives a group's operator_in_charge flag through
// SetOperatorInCharge: the flag of a slice's group is set and cleared, each
// write raising the pool's revision by one, a second set writes nothing and
// leaves the revision, and an unknown group is refused.
func TestSetOperatorInCharge(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	ref := c.sp.Ref
	revBefore := c.spRev(t, ctx)
	dataFlag := func() bool {
		return c.load(t, ctx).Slices[1].GetDataGrpList()[0].
			GetOperatorInCharge()
	}
	storeRev := func() int64 {
		_, rev, err := c.cli.RangeKeys(ctx, model.SpConfKey(c.cl.Id, ref.Name))
		if err != nil {
			t.Fatalf("RangeKeys: %v", err)
		}
		return rev
	}

	for i, on := range []bool{true, true, false} {
		storeBefore := storeRev()
		spRev, err := SetOperatorInCharge(ctx, c.cli, c.cl, ref, 5, on)
		want := revBefore + 1
		if i == 2 {
			want = revBefore + 2
		}
		if err != nil || spRev != want {
			t.Fatalf("SetOperatorInCharge(%t) = %d, %v; want the pool at %d",
				on, spRev, err, want)
		}
		if got := dataFlag(); got != on {
			t.Fatalf("group 5's flag = %t, want %t", got, on)
		}
		if i == 1 && storeRev() != storeBefore {
			t.Fatalf("the second set wrote")
		}
	}

	if _, err := SetOperatorInCharge(ctx, c.cli, c.cl, ref, 99,
		true); err == nil || !strings.Contains(err.Error(), "no group") {
		t.Errorf("an unknown group: %v", err)
	}
}

// TestConfirmLegWipe writes a person's confirmation of a held leg's wipe
// through ConfirmLegWipe: the group's lineage_ok_list holds the record at
// the revision the write committed.
func TestConfirmLegWipe(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	ref := c.sp.Ref
	revBefore := c.spRev(t, ctx)
	revision, spRev, err := ConfirmLegWipe(ctx, c.cli, c.cl, ref, 5, 7, 3, 9)
	if err != nil || revision != revBefore+1 || spRev != revision {
		t.Fatalf("ConfirmLegWipe = %d, %d, %v; want one write at %d",
			revision, spRev, err, revBefore+1)
	}
	got := c.load(t, ctx).Slices[1].GetDataGrpList()[0].GetLineageOkList()
	if len(got) != 1 || got[0].GetLegId() != 7 ||
		got[0].GetForcedTerm() != 3 || got[0].GetForcedGeneration() != 9 ||
		got[0].GetRevision() != revision {
		t.Errorf("group 5's confirmations = %v", got)
	}
}
