package model

import (
	"fmt"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The sp drain's half of repairs (dnv-worker.md, The sp drain): the repair
// phase, its batches and its order before the slices.

// loadFixture is LoadSp of the fixture SP.
func (e *opsEnv) loadFixture() *SpState {
	e.t.Helper()
	state, err := LoadSp(e.ctx, e.cli, e.cid, opsSpName)
	if err != nil {
		e.t.Fatalf("LoadSp: %v", err)
	}
	return state
}

// TestDrainSpRepairs: one batch gives every new leg's side back, clears the
// group's rep_name, deletes the Repair key with its list entry and bumps
// SpRev once; the loser of an overlap finds nothing and writes nothing
// (dnv-worker.md SPD15).
func TestDrainSpRepairs(t *testing.T) {
	env := newOpsEnv(t)
	env.createRepair()
	env.latchForDrain()
	batch := SpDrainRepairBatch(env.loadFixture())
	if !equalStrings(batch, []string{opsRepName}) {
		t.Fatalf("batch: got %v, want [%s]", batch, opsRepName)
	}
	dnCRev, revBefore := env.dnRev(opsDnC), env.spRev()
	removed, err := DrainSpRepairs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, batch, env.cc)
	if err != nil || removed != 1 {
		t.Fatalf("DrainSpRepairs = %d, %v, want 1", removed, err)
	}
	dn := env.dn(opsDnC)
	if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
		t.Errorf("dn-c: free %d with pointers %v, want %d and none",
			dn.GetFreeExtCnt(), dn.GetSidePtrList(), opsDnFree)
	}
	if got := env.dnRev(opsDnC); got != dnCRev+1 {
		t.Errorf("dn-c rev: got %d, want %d", got, dnCRev+1)
	}
	if env.exists(RepairKey(env.cid, opsSpId, opsRepName)) ||
		len(env.spConf().GetRepairNameList()) != 0 {
		t.Errorf("the repair or its name survived the batch")
	}
	if got := findGroup(env.slice(), opsDataGrpId).GetRepName(); got != "" {
		t.Errorf("rep_name: got %q, want it cleared", got)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d", got, revBefore+1)
	}
	before := env.storeRev()
	removed, err = DrainSpRepairs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, batch, env.cc)
	if err != nil || removed != 0 {
		t.Errorf("the loser's batch = %d, %v, want 0", removed, err)
	}
	if got := env.storeRev(); got != before {
		t.Errorf("the loser's batch wrote")
	}
}

// TestDrainSpRepairsCountsANameOnce: a batch that names one repair twice
// deletes it once and gives its new leg's side back once, so the DN's free
// extents come back to exactly what they were, never above.
func TestDrainSpRepairsCountsANameOnce(t *testing.T) {
	env := newOpsEnv(t)
	env.createRepair()
	env.latchForDrain()
	removed, err := DrainSpRepairs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []string{opsRepName, opsRepName}, env.cc)
	if err != nil || removed != 1 {
		t.Fatalf("DrainSpRepairs = %d, %v, want 1", removed, err)
	}
	dn := env.dn(opsDnC)
	if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
		t.Errorf("dn-c: free %d with pointers %v, want exactly %d and none",
			dn.GetFreeExtCnt(), dn.GetSidePtrList(), opsDnFree)
	}
}

// TestDrainSpRepairsRefusals is every refusal of the repair phase, each with
// nothing written: the batch is the fixture's one repair of the data group.
func TestDrainSpRepairsRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv) []string
		reason string
	}{
		{"cntlrs not drained", func(env *opsEnv) []string {
			conf := env.spConf()
			conf.CntlrIdList = []uint64{opsCntlrA}
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			return []string{opsRepName}
		}, "cntlrs not drained"},
		{"batch too large", func(env *opsEnv) []string {
			names := make([]string, common.MaxDelRepPerTxn+1)
			for idx := range names {
				names[idx] = opsRepName
			}
			return names
		}, "batch too large"},
		{"repair record missing", func(env *opsEnv) []string {
			env.delKey(RepairKey(env.cid, opsSpId, opsRepName))
			return []string{opsRepName}
		}, "repair record missing"},
		{"a group the slice does not hold", func(env *opsEnv) []string {
			rep := env.repair(opsRepName)
			rep.GrpId = 9999
			mustPut(env.t, env.cli, RepairKey(env.cid, opsSpId, opsRepName),
				rep)
			return []string{opsRepName}
		}, "group not found"},
		// A lost slice key wedges the batch rather than letting it report
		// success with nothing removed (dnv-worker.md, The sp drain).
		{"slice not found", func(env *opsEnv) []string {
			env.delKey(SliceKey(env.cid, opsSpId, opsSliceId))
			return []string{opsRepName}
		}, "slice not found"},
		{"batch spans two slices", func(env *opsEnv) []string {
			conf := env.spConf()
			conf.RepairNameList = append(conf.RepairNameList, "rep1")
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			mustPut(env.t, env.cli, RepairKey(env.cid, opsSpId, "rep1"),
				&pb.Repair{RepId: 2000, GrpId: opsDataGrpId, SliceId: 9999})
			return []string{opsRepName, "rep1"}
		}, "batch spans two slices"},
		{"an invalid stored conf", func(env *opsEnv) []string {
			env.cc.DnBinConf.ExtentSize = 0
			return []string{opsRepName}
		}, "invalid stored conf: dn_bin_conf.extent_size is zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.createRepair()
			env.latchForDrain()
			batch := tc.setup(env)
			before := env.storeRev()
			_, err := DrainSpRepairs(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, batch, env.cc)
			env.wantNoWrite(err, opDrainSpRepairs, tc.reason, before)
		})
	}
}

// TestDrainSpSliceRefusesWhileRepairsRemain: the slice phase waits for the
// repair phase, a new leg's side going back by its group's ext_cnt.
func TestDrainSpSliceRefusesWhileRepairsRemain(t *testing.T) {
	env := newOpsEnv(t)
	env.createRepair()
	env.latchForDrain()
	before := env.storeRev()
	_, _, err := DrainSpSlice(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsSliceId, env.cc)
	env.wantNoWrite(err, opDrainSpSlice, "repairs not drained", before)
}

// TestSpDrainBatches pins the derivation of one batch from a snapshot: the
// repairs of the first listed one's slice, in list order, at most the batch
// constant of them; a first listed repair the snapshot lacks is a batch of
// its own, so the drain names its lost key.
func TestSpDrainBatches(t *testing.T) {
	state := newSpState()
	state.Conf = &pb.SpConf{}
	add := func(name string, sliceId uint64) {
		state.Conf.RepairNameList = append(state.Conf.RepairNameList, name)
		state.Repairs[name] = &pb.Repair{SliceId: sliceId}
	}
	if SpDrainRepairBatch(state) != nil {
		t.Fatalf("an empty pool has a batch")
	}
	add("a", 8)
	add("b", 7)
	add("c", 8)
	if got := SpDrainRepairBatch(state); !equalStrings(got,
		[]string{"a", "c"}) {
		t.Errorf("repair batch: got %v, want [a c]", got)
	}
	delete(state.Repairs, "a")
	if got := SpDrainRepairBatch(state); !equalStrings(got, []string{"a"}) {
		t.Errorf("a lost first repair: got %v, want [a]", got)
	}
	full := newSpState()
	full.Conf = &pb.SpConf{}
	for idx := 0; idx < common.MaxDelRepPerTxn+3; idx++ {
		name := fmt.Sprintf("r%03d", idx)
		full.Conf.RepairNameList = append(full.Conf.RepairNameList, name)
		full.Repairs[name] = &pb.Repair{SliceId: 7}
	}
	if got := len(SpDrainRepairBatch(full)); got != common.MaxDelRepPerTxn {
		t.Errorf("a full repair batch holds %d, want %d", got,
			common.MaxDelRepPerTxn)
	}
}

// TestDrainSpRunsRepairsBeforeTheSlices drives a latched pool with a repair
// through the phases in SPD8's order, each batch derived from a fresh load,
// to the final step, and checks that every DN got back every extent the
// pool held.
func TestDrainSpRunsRepairsBeforeTheSlices(t *testing.T) {
	env := newOpsEnv(t)
	env.chargeFixture()
	env.createRepair()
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
	want := []string{"cntlrs", "repairs", "slice", "final"}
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
}

// TestDrainSpRepairsAtTheCeiling is the proof of the repair phase's budget
// (SPD14's real-etcd half): one batch of MaxDelRepPerTxn repairs of one
// slice, each new leg's side on a DN of its own, committed against the real
// etcd this package runs with --max-txn-ops=common.EtcdMaxTxnOps.
func TestDrainSpRepairsAtTheCeiling(t *testing.T) {
	env := newOpsEnv(t)
	env.latchForDrain()
	conf := env.spConf()
	slice := &pb.Slice{SliceIdx: 0}
	var names, addrs []string
	for idx := 0; idx < common.MaxDelRepPerTxn; idx++ {
		sideId := drainDataSideBase + uint64(idx)
		grp := drainGrp(drainDataGrpBase+uint64(idx), sideId, opsDnA)
		name := fmt.Sprintf("rep-%03d", idx)
		grp.RepName = name
		slice.DataGrpList = append(slice.DataGrpList, grp)
		addrPort := fmt.Sprintf("rep-dn-%03d:9000", idx)
		env.putDn(addrPort, uint64(2000+idx), uint32(idx%256), opsDnFree)
		legId := uint64(20000 + 2*idx)
		env.chargeSide(addrPort, legId, legId+1, drainExtCnt)
		mustPut(t, env.cli, RepairKey(env.cid, opsSpId, name), &pb.Repair{
			RepId: uint64(30000 + idx),
			GrpId: grp.GetGrpId(),
			NewLegList: []*pb.Leg{{
				LegId:    legId,
				LegIdx:   1,
				SideList: []*pb.Side{opsSide(legId+1, addrPort, true)},
			}},
			BadLegIdList: []uint64{drainLegBase + sideId},
			SliceId:      opsSliceId,
		})
		names = append(names, name)
		addrs = append(addrs, addrPort)
	}
	conf.RepairNameList = names
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	mustPut(t, env.cli, SpConfKey(env.cid, opsSpName), conf)

	batch := SpDrainRepairBatch(env.loadFixture())
	if len(batch) != common.MaxDelRepPerTxn {
		t.Fatalf("batch of %d, want %d", len(batch), common.MaxDelRepPerTxn)
	}
	removed, err := DrainSpRepairs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, batch, env.cc)
	if err != nil {
		t.Fatalf("a maximum-shape repair batch (%d repairs over %d disk "+
			"nodes) did not commit: %v", len(batch), len(addrs), err)
	}
	if removed != common.MaxDelRepPerTxn {
		t.Fatalf("removed %d, want %d", removed, common.MaxDelRepPerTxn)
	}
	for _, addrPort := range addrs {
		dn := env.dn(addrPort)
		if dn.GetFreeExtCnt() != opsDnFree || len(dn.GetSidePtrList()) != 0 {
			t.Fatalf("%s: free %d with pointers %v", addrPort,
				dn.GetFreeExtCnt(), dn.GetSidePtrList())
		}
	}
}

// chargeSide charges one side to its DN as the create that placed it would
// have: its pointer appended to side_ptr_list, extCnt out of free_ext_cnt
// and the capacity key moved with the free count it embeds.
func (e *opsEnv) chargeSide(
	addrPort string,
	legId uint64,
	sideId uint64,
	extCnt uint64,
) {
	e.t.Helper()
	dn := e.dn(addrPort)
	oldFree := dn.GetFreeExtCnt()
	e.delKey(DnCapacityKey(e.cid, mustBin(e.t, e, oldFree), oldFree, addrPort))
	dn.SidePtrList = append(dn.GetSidePtrList(), &pb.SidePointer{
		SpId: opsSpId, LegId: legId, SideId: sideId,
	})
	dn.FreeExtCnt = oldFree - extCnt
	mustPut(e.t, e.cli, DnConfKey(e.cid, addrPort), dn)
	newFree := dn.GetFreeExtCnt()
	mustPut(e.t, e.cli,
		DnCapacityKey(e.cid, mustBin(e.t, e, newFree), newFree, addrPort),
		&pb.DnCapacity{Location: addrPort})
}
