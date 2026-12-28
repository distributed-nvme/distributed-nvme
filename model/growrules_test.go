package model

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// growRulesCluster is the store cluster the covered-rule cases count in.
const growRulesCluster = uint64(4 << 20)

// growRulesState is a pool of sliceCnt slices, stores of growRulesCluster
// clusters, whose td_name_list names one thin device per size, each held,
// so DataCovered sums the sizes.
func growRulesState(sliceCnt int, sizes ...uint64) *SpState {
	state := newSpState()
	state.Conf = &pb.SpConf{BdevConf: &pb.BdevConf{
		StoreConf: &pb.StoreConf{ClusterSize: growRulesCluster}}}
	for idx := 0; idx < sliceCnt; idx++ {
		state.Conf.SliceIdList = append(
			state.Conf.SliceIdList, uint64(100+idx))
	}
	for idx, size := range sizes {
		name := string(rune('a' + idx))
		state.Conf.TdNameList = append(state.Conf.TdNameList, name)
		state.Tds = append(state.Tds, &pb.ThinDevice{Size: size})
		state.TdNames = append(state.TdNames, name)
	}
	return state
}

// growRulesSlice is a slice whose data groups hold the given data sizes.
func growRulesSlice(dataSizes ...uint64) *pb.Slice {
	slice := &pb.Slice{}
	for _, size := range dataSizes {
		slice.DataGrpList = append(slice.DataGrpList,
			&pb.Group{ExtCnt: 4, DataSize: size})
	}
	return slice
}

// TestDataCovered pins AR6's covered rule as model holds it (dnv-worker.md
// AR6), the rule the sp worker's pass and the gateway's status read share:
// the data sizes of every data group of the slice against the bytes each
// thin device can use in one slice, rounded up to whole store clusters; a
// thin device listed but not held, a zero cluster and a pool of no slice
// hold the rule off.
func TestDataCovered(t *testing.T) {
	const mib = uint64(1 << 20)
	// Two slices: a 40 MiB td needs 20 MiB per slice, five 4 MiB clusters,
	// and a 6 MiB one 3 MiB per slice, rounded up to one cluster: 24 MiB in
	// all.
	state := growRulesState(2, 40*mib, 6*mib)
	for _, tc := range []struct {
		label string
		slice *pb.Slice
		want  bool
	}{
		{"short by one cluster", growRulesSlice(8*mib, 12*mib), false},
		{"exactly the need over two groups", growRulesSlice(8*mib, 16*mib),
			true},
		{"more than the need", growRulesSlice(36 * mib), true},
		{"no data group", growRulesSlice(), false},
	} {
		if got := DataCovered(state, tc.slice); got != tc.want {
			t.Errorf("%s: DataCovered = %v, want %v", tc.label, got, tc.want)
		}
	}

	whole := growRulesSlice(400 * mib)
	zero := growRulesState(2, 40*mib)
	zero.Conf.BdevConf.StoreConf.ClusterSize = 0
	if DataCovered(zero, whole) {
		t.Errorf("a zero cluster size: DataCovered = true, want false")
	}
	lost := growRulesState(2, 40*mib)
	lost.Conf.TdNameList = append(lost.Conf.TdNameList, "gone")
	if DataCovered(lost, whole) {
		t.Errorf("a listed td not held: DataCovered = true, want false")
	}
	if DataCovered(growRulesState(0, 40*mib), whole) {
		t.Errorf("a pool of no slice: DataCovered = true, want false")
	}
	if !DataCovered(growRulesState(2), growRulesSlice()) {
		t.Errorf("a pool of no td: DataCovered = false, want true")
	}
}

// TestGrowExtCnt pins the size and the refusals of the group a grow appends
// (architecture.md, GrowSlice) as GrowExtCnt gives them to the sp worker's
// pass and the gateway's status read: the first data group's ext_cnt, the
// pool's max_data_groups ceiling ahead of it, and the reason of a grow with
// nothing to size.
func TestGrowExtCnt(t *testing.T) {
	const max = uint32(4)
	full := &pb.Slice{}
	for range max {
		full.DataGrpList = append(full.DataGrpList,
			&pb.Group{ExtCnt: 1, DataSize: 1 << 20})
	}
	for _, tc := range []struct {
		label      string
		slice      *pb.Slice
		wantExt    uint64
		wantReason string
	}{
		{"the first group's size", &pb.Slice{DataGrpList: []*pb.Group{
			{ExtCnt: 6, DataSize: 1 << 20}, {ExtCnt: 2, DataSize: 1 << 20}}},
			6, ""},
		{"no group", &pb.Slice{}, 0, ReasonNoDataGroup},
		{"an empty first group",
			&pb.Slice{DataGrpList: []*pb.Group{{}}}, 0, ReasonNoDataGroup},
		{"a first group of no data size",
			&pb.Slice{DataGrpList: []*pb.Group{{ExtCnt: 6}}}, 0,
			ReasonNoDataGroup},
		{"the slice full", full, 0, ReasonGrpListFull},
	} {
		gotExt, gotReason := GrowExtCnt(tc.slice, max)
		if gotExt != tc.wantExt || gotReason != tc.wantReason {
			t.Errorf("%s: GrowExtCnt = (%d, %q), want (%d, %q)",
				tc.label, gotExt, gotReason, tc.wantExt, tc.wantReason)
		}
	}
}
