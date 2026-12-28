package model

import (
	"fmt"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The reader's clock in the tests below, in unix seconds.
const futureNow = 1000

// futureSlice is the ops fixture's slice with a meta leg and a data side
// ahead of futureNow, a meta side behind it and the rest unset.
func futureSlice() *pb.Slice {
	slice := opsSlice()
	slice.MetaGrpList[0].LegList[0].ErrEpoch = 3000
	slice.MetaGrpList[0].LegList[1].SideList[0].ErrEpoch = 900
	slice.DataGrpList[0].LegList[1].SideList[0].ErrEpoch = 1500
	return slice
}

// futureMigration is a migration whose new leg is ahead of futureNow and
// whose side is at it.
func futureMigration() *pb.Migration {
	return &pb.Migration{NewLeg: &pb.Leg{
		LegId:    2002,
		ErrEpoch: 5000,
		SideList: []*pb.Side{{SideId: 2003, ErrEpoch: futureNow}},
	}}
}

// futureRepair is a repair whose new leg is ahead of futureNow and whose
// side is behind it.
func futureRepair() *pb.Repair {
	return &pb.Repair{NewLegList: []*pb.Leg{{
		LegId:    3001,
		ErrEpoch: 1200,
		SideList: []*pb.Side{{SideId: 3002, ErrEpoch: 900}},
	}}}
}

// TestLowerFutureErrEpochs: the op writes its time over every health epoch
// later than it, in a cntlr, a slice's groups, a repair's new leg and a
// migration's new leg, in one STM that bumps no revision; it leaves a zero, a
// past epoch and one equal to its time; a record that is gone is skipped; a
// second call writes nothing.
func TestLowerFutureErrEpochs(t *testing.T) {
	env := newOpsEnv(t)
	cid := env.cid
	cntlrA := env.cntlr(opsCntlrA)
	cntlrA.ErrEpoch = 2000
	mustPut(t, env.cli, CntlrKey(cid, opsSpId, opsCntlrA), cntlrA)
	cntlrB := env.cntlr(opsCntlrB)
	cntlrB.ErrEpoch = 500
	mustPut(t, env.cli, CntlrKey(cid, opsSpId, opsCntlrB), cntlrB)
	mustPut(t, env.cli, SliceKey(cid, opsSpId, opsSliceId), futureSlice())
	mustPut(t, env.cli, MigrationKey(cid, opsSpId, "fmigr"),
		futureMigration())
	mustPut(t, env.cli, RepairKey(cid, opsSpId, "frep"), futureRepair())
	refs := []EpochRecordRef{
		{Record: EpochRecordCntlr, Id: opsCntlrA},
		{Record: EpochRecordCntlr, Id: opsCntlrB},
		{Record: EpochRecordSlice, Id: opsSliceId},
		{Record: EpochRecordMigration, Name: "fmigr"},
		{Record: EpochRecordRepair, Name: "frep"},
		{Record: EpochRecordCntlr, Id: 999},
		{Record: EpochRecordMigration, Name: "gone"},
		{Record: EpochRecordSlice, Id: opsSliceId},
	}
	spRev := env.spRev()
	lowered, err := LowerFutureErrEpochs(env.ctx, env.cli, cid, opsSpId,
		futureNow, refs)
	if err != nil || lowered != 5 {
		t.Fatalf("the write: lowered %d, err %v; want 5", lowered, err)
	}
	if env.spRev() != spRev {
		t.Errorf("SpRev moved to %d from %d: the write bumps nothing",
			env.spRev(), spRev)
	}
	if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != futureNow {
		t.Errorf("cntlr A's epoch %d, want %d", got, futureNow)
	}
	if got := env.cntlr(opsCntlrB).GetErrEpoch(); got != 500 {
		t.Errorf("cntlr B's past epoch %d, want 500 kept", got)
	}
	slice := env.slice()
	meta, data := slice.GetMetaGrpList()[0], slice.GetDataGrpList()[0]
	for name, got := range map[string]uint64{
		"meta leg A":  meta.GetLegList()[0].GetErrEpoch(),
		"data side B": data.GetLegList()[1].GetSideList()[0].GetErrEpoch(),
	} {
		if got != futureNow {
			t.Errorf("%s's epoch %d, want %d", name, got, futureNow)
		}
	}
	if got := meta.GetLegList()[1].GetSideList()[0].GetErrEpoch(); got != 900 {
		t.Errorf("meta side B's past epoch %d, want 900 kept", got)
	}
	if got := data.GetLegList()[0].GetErrEpoch(); got != 0 {
		t.Errorf("data leg A's epoch %d, want 0 kept", got)
	}
	migrLeg := env.migration("fmigr").GetNewLeg()
	if got := migrLeg.GetErrEpoch(); got != futureNow {
		t.Errorf("migration leg's epoch %d, want %d", got, futureNow)
	}
	if got := migrLeg.GetSideList()[0].GetErrEpoch(); got != futureNow {
		t.Errorf("migration side at the reader's time %d, want it kept", got)
	}
	newLeg := env.repair("frep").GetNewLegList()[0]
	if newLeg.GetErrEpoch() != futureNow ||
		newLeg.GetSideList()[0].GetErrEpoch() != 900 {
		t.Errorf("repair's new leg %d and side %d, want %d and 900",
			newLeg.GetErrEpoch(), newLeg.GetSideList()[0].GetErrEpoch(),
			futureNow)
	}

	store := env.storeRev()
	lowered, err = LowerFutureErrEpochs(env.ctx, env.cli, cid, opsSpId,
		futureNow, refs)
	if err != nil || lowered != 0 || env.storeRev() != store {
		t.Fatalf("the second write: lowered %d, err %v; want no write",
			lowered, err)
	}
}

// TestFutureEpochRecords: the scan names each record of a loaded SP that
// holds a health epoch later than the reader's clock, once, in a stable
// order, with the largest step; a record whose epochs are all at or behind
// the clock and a node record are not named.
func TestFutureEpochRecords(t *testing.T) {
	state := &SpState{
		Cntlrs: map[uint64]*pb.Cntlr{
			7: {ErrEpoch: 2000},
			3: {ErrEpoch: futureNow},
			5: {ErrEpoch: 500},
		},
		Slices: map[uint64]*pb.Slice{
			opsSliceId: futureSlice(),
			99:         opsSlice(),
		},
		Migrs:    map[string]*pb.Migration{"fmigr": futureMigration()},
		Repairs:  map[string]*pb.Repair{"frep": futureRepair()},
		DnByAddr: map[string]*pb.DnConf{opsDnA: {ErrEpoch: 9000}},
	}
	refs, step := FutureEpochRecords(state, futureNow)
	want := []EpochRecordRef{
		{Record: EpochRecordCntlr, Id: 7},
		{Record: EpochRecordSlice, Id: opsSliceId},
		{Record: EpochRecordRepair, Name: "frep"},
		{Record: EpochRecordMigration, Name: "fmigr"},
	}
	if !slices.Equal(refs, want) {
		t.Errorf("refs %v, want %v", refs, want)
	}
	if step != 4000 {
		t.Errorf("step %d, want 4000 (the migration leg's 5000)", step)
	}
	if refs, step := FutureEpochRecords(state, 9000); len(refs) != 0 ||
		step != 0 {
		t.Errorf("at a clock past every epoch: refs %v, step %d; want none",
			refs, step)
	}
}

// TestLowerFutureErrEpochsAtTheCeiling commits the write at its widest shape
// against the real etcd this package runs with
// --max-txn-ops=common.EtcdMaxTxnOps: every cntlr, every one of
// MaxSliceCntPerSp slices and MaxMigrCntPerSp migrations in its first
// transaction, and repairs past one transaction's worth after them, each
// with an epoch ahead of the clock.
func TestLowerFutureErrEpochsAtTheCeiling(t *testing.T) {
	sliceCnt, migrCnt := common.MaxSliceCntPerSp, common.MaxMigrCntPerSp
	// Repairs enough that the whole list in one transaction would pass
	// EtcdMaxTxnOps, so the test fails if the write is not split.
	repCnt := 2*LowerRecordsPerTxn + 100
	if 2*LowerRecordsPerTxn > common.EtcdMaxTxnOps {
		t.Fatalf("%d records need %d operations, over EtcdMaxTxnOps %d",
			LowerRecordsPerTxn, 2*LowerRecordsPerTxn, common.EtcdMaxTxnOps)
	}
	env := newOpsEnv(t)
	cid := env.cid
	refs := []EpochRecordRef{}
	var firstKeys []string
	for _, id := range []uint64{opsCntlrA, opsCntlrB} {
		cntlr := env.cntlr(id)
		cntlr.ErrEpoch = futureNow + 1
		mustPut(t, env.cli, CntlrKey(cid, opsSpId, id), cntlr)
		refs = append(refs, EpochRecordRef{Record: EpochRecordCntlr, Id: id})
		firstKeys = append(firstKeys, CntlrKey(cid, opsSpId, id))
	}
	for idx := 0; idx < sliceCnt; idx++ {
		sliceId := opsSliceId + uint64(idx)
		mustPut(t, env.cli, SliceKey(cid, opsSpId, sliceId), futureSlice())
		refs = append(refs, EpochRecordRef{Record: EpochRecordSlice, Id: sliceId})
		firstKeys = append(firstKeys, SliceKey(cid, opsSpId, sliceId))
	}
	for idx := 0; idx < migrCnt; idx++ {
		name := fmt.Sprintf("ceil-migr-%02d", idx)
		mustPut(t, env.cli, MigrationKey(cid, opsSpId, name),
			&pb.Migration{NewLeg: &pb.Leg{LegId: 2000 + uint64(idx),
				ErrEpoch: futureNow + 2}})
		refs = append(refs,
			EpochRecordRef{Record: EpochRecordMigration, Name: name})
		firstKeys = append(firstKeys, MigrationKey(cid, opsSpId, name))
	}
	if len(refs) > LowerRecordsPerTxn {
		t.Fatalf("%d cntlrs, slices and migrations, over one "+
			"transaction's %d", len(refs), LowerRecordsPerTxn)
	}
	for idx := 0; idx < repCnt; idx++ {
		name := fmt.Sprintf("ceil-rep-%04d", idx)
		mustPut(t, env.cli, RepairKey(cid, opsSpId, name), &pb.Repair{
			NewLegList: []*pb.Leg{{LegId: 5000 + uint64(idx),
				ErrEpoch: futureNow + 3}},
		})
		refs = append(refs, EpochRecordRef{Record: EpochRecordRepair, Name: name})
	}
	want := 2 + 2*sliceCnt + migrCnt + repCnt
	lowered, err := LowerFutureErrEpochs(env.ctx, env.cli, cid, opsSpId,
		futureNow, refs)
	if err != nil || lowered != want {
		t.Fatalf("the write: lowered %d, err %v; want %d", lowered, err, want)
	}
	first := env.modRev(firstKeys[0])
	for _, key := range firstKeys {
		if got := env.modRev(key); got != first {
			t.Errorf("%s at mod revision %d, want %d: the cntlrs, slices and "+
				"migrations took more than one transaction", key, got, first)
		}
	}
	if got := env.repair(fmt.Sprintf("ceil-rep-%04d", repCnt-1)).
		GetNewLegList()[0].GetErrEpoch(); got != futureNow {
		t.Errorf("the last repair's epoch %d, want %d", got, futureNow)
	}
}
