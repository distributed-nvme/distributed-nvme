package model

import (
	"fmt"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The sp drain's half of migrations (dnv-worker.md, The sp drain, SPD16):
// the migration batch, its refusals, its budget and its place between the
// repairs and the slices.

// The migrations of the batch fixture: one per group of the fixture pool,
// over its two slices, one in each state a migration can be in.
const (
	drainMigrCopying = "m-copying"
	drainMigrWhole   = "m-whole"
	drainMigrAborted = "m-aborted"
)

// createMigrationOf creates the migration name of the leg whose side is
// srcSide, in a group whose legs sit on grpAddrs, to a new leg on dst,
// through the op, failing the test on any error; it returns the migr_id.
func (e *opsEnv) createMigrationOf(
	name string,
	srcSide uint64,
	grpAddrs []string,
	dst string,
) uint64 {
	e.t.Helper()
	migrId, _, err := CreateMigration(e.ctx, e.cli, e.cid, opsShard,
		opsSpId, opsSpName, noExpectRev, name, srcSide,
		NewLegPick{Dn: e.dnCand(dst), GrpDnAddrs: grpAddrs}, e.cc)
	if err != nil {
		e.t.Fatalf("CreateMigration %s: %v", name, err)
	}
	return migrId
}

// moveMigration moves the COPYING migration name to state through the ops,
// as the sp worker's write from the primary's report does: the abort flag
// first for ABORTED.
func (e *opsEnv) moveMigration(name string, migrId uint64, state pb.MigrState) {
	e.t.Helper()
	if state == pb.MigrState_MIGR_STATE_ABORTED {
		if _, _, err := CancelMigration(e.ctx, e.cli, e.cid, opsShard, opsSpId,
			opsSpName, noExpectRev, name, migrId, e.cc); err != nil {
			e.t.Fatalf("CancelMigration %s: %v", name, err)
		}
	}
	if err := SetMigrationState(e.ctx, e.cli, e.cid, opsShard, opsSpId,
		opsSpName, name, migrId, state); err != nil {
		e.t.Fatalf("SetMigrationState %s %v: %v", name, state, err)
	}
}

// putDrainMigrations adds the fixture's second slice and creates the three
// migrations of the batch fixture through the ops: the data group's leg B
// to dn-c, left COPYING; the meta group's leg A to dn-d, moved to WHOLE;
// and the second slice's leg B to dn-c, moved to ABORTED. dn-c therefore
// carries two new sides of one batch.
func (e *opsEnv) putDrainMigrations() {
	e.t.Helper()
	e.putSliceB()
	pair := []string{opsDnA, opsDnB}
	e.createMigrationOf(drainMigrCopying, opsDataSideB, pair, opsDnC)
	whole := e.createMigrationOf(drainMigrWhole, opsMetaSideA, pair, opsDnD)
	e.moveMigration(drainMigrWhole, whole, pb.MigrState_MIGR_STATE_WHOLE)
	aborted := e.createMigrationOf(drainMigrAborted, opsSliceBSideB, pair,
		opsDnC)
	e.moveMigration(drainMigrAborted, aborted,
		pb.MigrState_MIGR_STATE_ABORTED)
}

// drainMigrations runs one migration batch of the fixture pool.
func (e *opsEnv) drainMigrations() (int, error) {
	e.t.Helper()
	return DrainSpMigrations(e.ctx, e.cli, e.cid, opsShard, opsSpId,
		opsSpName, e.cc)
}

// wantDnBack asserts that a DN is back at opsDnFree with no pointer, that
// its capacity key sits at that count and at no charged one, and that its
// revision is revBefore+bumps.
func (e *opsEnv) wantDnBack(
	addrPort string,
	revBefore uint64,
	bumps uint64,
	charged ...uint64,
) {
	e.t.Helper()
	dn := e.dn(addrPort)
	if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
		e.t.Errorf("%s: free %d with pointers %v, want %d and none",
			addrPort, dn.GetFreeExtCnt(), dn.GetSidePtrList(), opsDnFree)
	}
	if !e.exists(DnCapacityKey(e.cid, mustBin(e.t, e, opsDnFree), opsDnFree,
		addrPort)) {
		e.t.Errorf("%s: no capacity key at %d free", addrPort, opsDnFree)
	}
	for _, free := range charged {
		if e.exists(DnCapacityKey(e.cid, mustBin(e.t, e, free), free,
			addrPort)) {
			e.t.Errorf("%s: the capacity key at %d free survived", addrPort,
				free)
		}
	}
	if got := e.dnRev(addrPort); got != revBefore+bumps {
		e.t.Errorf("%s: revision %d, want %d", addrPort, got, revBefore+bumps)
	}
}

// TestDrainSpMigrations: one batch deletes every migration of a latched
// pool, COPYING, WHOLE and ABORTED alike, over two slices, in one
// transaction: each record and its name go, each new leg's side goes back to
// its disk node (the pointer out, the group's ext_cnt back, the capacity key
// moved, one DnRev bump per disk node), SpRev is bumped once, and no slice
// is written. The loser of an overlap finds nothing and writes nothing
// (dnv-worker.md SPD16).
func TestDrainSpMigrations(t *testing.T) {
	env := newOpsEnv(t)
	env.putDrainMigrations()
	env.latchForDrain()
	sliceKeys := []string{
		SliceKey(env.cid, opsSpId, opsSliceId),
		SliceKey(env.cid, opsSpId, opsSliceB),
	}
	slicesBefore := env.modRevs(sliceKeys...)
	dnCRev, dnDRev, spRev := env.dnRev(opsDnC), env.dnRev(opsDnD),
		env.spRev()
	removed, err := env.drainMigrations()
	if err != nil || removed != 3 {
		t.Fatalf("DrainSpMigrations = %d, %v, want 3", removed, err)
	}
	for _, name := range []string{
		drainMigrCopying, drainMigrWhole, drainMigrAborted,
	} {
		if env.exists(MigrationKey(env.cid, opsSpId, name)) {
			t.Errorf("migration %s survived the batch", name)
		}
	}
	if got := env.spConf().GetMigrNameList(); len(got) != 0 {
		t.Errorf("migr_name_list: got %v, want empty", got)
	}
	env.wantDnBack(opsDnC, dnCRev, 1, opsDnFree-opsDataExtCnt,
		opsDnFree-2*opsDataExtCnt)
	env.wantDnBack(opsDnD, dnDRev, 1, opsDnFree-opsMetaExtCnt)
	if got := env.spRev(); got != spRev+1 {
		t.Errorf("SpRev: got %d, want %d", got, spRev+1)
	}
	if got := env.modRevs(sliceKeys...); !equalInt64s(got, slicesBefore) {
		t.Errorf("the batch wrote a slice: mod revisions %v, want %v", got,
			slicesBefore)
	}
	before := env.storeRev()
	removed, err = env.drainMigrations()
	if err != nil || removed != 0 {
		t.Errorf("the loser's batch = %d, %v, want 0", removed, err)
	}
	if got := env.storeRev(); got != before {
		t.Errorf("the loser's batch wrote")
	}
}

// equalInt64s compares two lists element by element.
func equalInt64s(got []int64, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	for idx := range got {
		if got[idx] != want[idx] {
			return false
		}
	}
	return true
}

// TestDrainSpMigrationsRefusals is every refusal of the migration batch,
// each with nothing written: an unlatched pool, a cntlr left, a listed
// migration whose key is gone, a moved side no group holds, and an invalid
// stored cluster conf.
func TestDrainSpMigrationsRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv)
		reason string
	}{
		{"not latched", func(env *opsEnv) {
			conf := env.spConf()
			conf.Deleting = false
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "sp not deleting"},
		{"a cntlr left", func(env *opsEnv) {
			conf := env.spConf()
			conf.CntlrIdList = []uint64{opsCntlrA}
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "cntlrs not drained"},
		{"a listed key deleted", func(env *opsEnv) {
			env.delKey(MigrationKey(env.cid, opsSpId, drainMigrWhole))
		}, "migration record missing"},
		{"the moved side in no group", func(env *opsEnv) {
			migr := &pb.Migration{}
			env.get(MigrationKey(env.cid, opsSpId, drainMigrAborted), migr)
			migr.SrcSideId = 9999
			mustPut(env.t, env.cli,
				MigrationKey(env.cid, opsSpId, drainMigrAborted), migr)
		}, "migration's old leg is in no group"},
		{"an invalid stored conf", func(env *opsEnv) {
			env.cc.DnBinConf.ExtentSize = 0
		}, "invalid stored conf: dn_bin_conf.extent_size is zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.putDrainMigrations()
			env.latchForDrain()
			tc.setup(env)
			before := env.storeRev()
			_, err := env.drainMigrations()
			env.wantNoWrite(err, opDrainSpMigrations, tc.reason, before)
		})
	}
}

// TestDrainSpSliceRefusesWhileMigrationsRemain: the slice phase waits for
// the migration phase, a new leg's side going back by its group's ext_cnt.
func TestDrainSpSliceRefusesWhileMigrationsRemain(t *testing.T) {
	env := newOpsEnv(t)
	env.createMigration()
	env.latchForDrain()
	before := env.storeRev()
	_, _, err := DrainSpSlice(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsSliceId, env.cc)
	env.wantNoWrite(err, opDrainSpSlice, "migrations not drained", before)
}

// TestDrainSpMigrationsToleratesALostDn: a new side whose disk node record
// is gone is skipped, as every drain release skips a lost receiving
// ledger, and the migration's key is deleted all the same.
func TestDrainSpMigrationsToleratesALostDn(t *testing.T) {
	env := newOpsEnv(t)
	env.createMigration()
	env.latchForDrain()
	env.delKey(DnConfKey(env.cid, opsDnC))
	removed, err := env.drainMigrations()
	if err != nil || removed != 1 {
		t.Fatalf("DrainSpMigrations over a lost dn_conf = %d, %v, want 1",
			removed, err)
	}
	if env.exists(MigrationKey(env.cid, opsSpId, opsMigrName)) ||
		len(env.spConf().GetMigrNameList()) != 0 {
		t.Errorf("the migration or its name survived the batch")
	}
	if env.exists(DnConfKey(env.cid, opsDnC)) {
		t.Errorf("the batch wrote the lost dn_conf back")
	}
}

// TestDrainSpMigrationsAtTheCeiling is the proof of the migration batch's
// budget (SPD14's real-etcd half): MaxMigrCntPerSp migrations, each new
// leg's side on a DN of its own, their moved legs in the last slices of a
// pool of MaxSliceCntPerSp slices, so that the walk that finds each moved
// side reads every slice; committed against the real etcd this package runs
// with --max-txn-ops=common.EtcdMaxTxnOps.
func TestDrainSpMigrationsAtTheCeiling(t *testing.T) {
	env := newOpsEnv(t)
	env.latchForDrain()
	conf := env.spConf()
	conf.SliceIdList = nil
	for idx := 0; idx < common.MaxSliceCntPerSp; idx++ {
		sliceId := opsSliceId + uint64(idx)
		sideId := drainDataSideBase + uint64(idx)
		mustPut(t, env.cli, SliceKey(env.cid, opsSpId, sliceId), &pb.Slice{
			SliceIdx: uint32(idx),
			DataGrpList: []*pb.Group{
				drainGrp(drainDataGrpBase+uint64(idx), sideId, opsDnA),
			},
		})
		conf.SliceIdList = append(conf.SliceIdList, sliceId)
	}
	var addrs []string
	for idx := 0; idx < common.MaxMigrCntPerSp; idx++ {
		slot := common.MaxSliceCntPerSp - common.MaxMigrCntPerSp + idx
		srcSide := drainDataSideBase + uint64(slot)
		addrPort := fmt.Sprintf("migr-dn-%03d:9000", idx)
		env.putDn(addrPort, uint64(3000+idx), uint32(idx%256), opsDnFree)
		legId := uint64(40000 + 2*idx)
		env.chargeSide(addrPort, legId, legId+1, drainExtCnt)
		name := fmt.Sprintf("migr-%03d", idx)
		mustPut(t, env.cli, MigrationKey(env.cid, opsSpId, name),
			&pb.Migration{
				MigrId:    uint64(50000 + idx),
				SrcSideId: srcSide,
				DstSideId: legId + 1,
				NewLeg: &pb.Leg{
					LegId:    legId,
					LegIdx:   1,
					SideList: []*pb.Side{opsSide(legId+1, addrPort, true)},
				},
				State: pb.MigrState_MIGR_STATE_COPYING,
			})
		conf.MigrNameList = append(conf.MigrNameList, name)
		addrs = append(addrs, addrPort)
	}
	mustPut(t, env.cli, SpConfKey(env.cid, opsSpName), conf)

	removed, err := env.drainMigrations()
	if err != nil {
		t.Fatalf("a maximum-shape migration batch (%d migrations over %d "+
			"disk nodes, %d slices walked) did not commit: %v",
			common.MaxMigrCntPerSp, len(addrs), common.MaxSliceCntPerSp, err)
	}
	if removed != common.MaxMigrCntPerSp {
		t.Fatalf("removed %d, want %d", removed, common.MaxMigrCntPerSp)
	}
	for _, addrPort := range addrs {
		dn := env.dn(addrPort)
		if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
			t.Fatalf("%s: free %d with pointers %v", addrPort,
				dn.GetFreeExtCnt(), dn.GetSidePtrList())
		}
	}
}

// TestDrainSpTakesMigrationsBetweenRepairsAndSlices drives a latched pool
// with a repair and a migration through the phases in SPD8's order, each
// step derived from a fresh load, to the final step, and checks that every
// DN got back every extent the pool and its new legs held.
func TestDrainSpTakesMigrationsBetweenRepairsAndSlices(t *testing.T) {
	env := newOpsEnv(t)
	env.chargeFixture()
	env.createRepair()
	env.createMigrationOf(opsMigrName, opsMetaSideA,
		[]string{opsDnA, opsDnB}, opsDnD)
	env.setDeleting()
	var phases []string
	for step := 0; step < 10; step++ {
		state := env.loadFixture()
		conf := state.Conf
		var err error
		switch {
		case len(conf.GetCntlrIdList()) > 0:
			phases = append(phases, "cntlrs")
			_, err = DrainSpCntlrs(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName)
		case len(conf.GetRepairNameList()) > 0:
			phases = append(phases, "repairs")
			_, err = DrainSpRepairs(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, SpDrainRepairBatch(state), env.cc)
		case len(conf.GetMigrNameList()) > 0:
			phases = append(phases, "migrations")
			_, err = env.drainMigrations()
		case len(conf.GetSliceIdList()) > 0:
			phases = append(phases, "slice")
			_, _, err = DrainSpSlice(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, conf.GetSliceIdList()[0], env.cc)
		default:
			phases = append(phases, "final")
			err = FinishSpDelete(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName)
		}
		if err != nil {
			t.Fatalf("phase %s: %v", phases[len(phases)-1], err)
		}
		if phases[len(phases)-1] == "final" {
			break
		}
	}
	want := []string{"cntlrs", "repairs", "migrations", "slice", "final"}
	if !equalStrings(phases, want) {
		t.Errorf("phases: got %v, want %v", phases, want)
	}
	for _, addrPort := range []string{opsDnA, opsDnB, opsDnC, opsDnD} {
		dn := env.dn(addrPort)
		if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
			t.Errorf("%s: free %d with pointers %v, want %d and none",
				addrPort, dn.GetFreeExtCnt(), dn.GetSidePtrList(), opsDnFree)
		}
	}
	if env.exists(MigrationKey(env.cid, opsSpId, opsMigrName)) {
		t.Errorf("the migration survived the drain")
	}
}
