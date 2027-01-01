package model

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// growRulesCluster is the store cluster the covered-rule cases count in.
const growRulesCluster = uint64(4 << 20)

// growRulesState is a pool of sliceCnt slices, stores of growRulesCluster
// clusters, whose td_name_list names one thin device per size, each held,
// so DataCovered sums the sizes. The thin device of index idx has the id
// idx+1 and no origin.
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
		state.Tds = append(state.Tds,
			&pb.ThinDevice{TdId: uint64(idx + 1), Size: size})
		state.TdNames = append(state.TdNames, name)
	}
	return state
}

// growRulesSnapshot makes the thin device of index snap of state a snapshot
// volume whose origin_td_id is originId, which need not be a thin device the
// state holds.
func growRulesSnapshot(state *SpState, snap int, originId uint64) *SpState {
	state.Tds[snap].OriginTdId = originId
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
// thin device can use in one slice, rounded up to whole store clusters, and
// the same once more for each snapshot volume; a thin device listed but not
// held, a zero cluster and a pool of no slice hold the rule off.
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

	// A snapshot volume counts twice: its own lvol and the hidden snapshot
	// its take leaves in each slice. Its origin is read from its own
	// origin_td_id, so one the pool no longer holds changes nothing. One
	// slice of 64 MiB volumes; the origin and one snapshot are the paired
	// rows of the cn agent's TestNoSpaceHold.
	const s = 64 * mib
	for _, tc := range []struct {
		label string
		state *SpState
		held  []uint64
		want  bool
	}{
		{"an origin and its snapshot, two sizes held",
			growRulesSnapshot(growRulesState(1, s, s), 1, 1),
			[]uint64{s, s}, false},
		{"an origin and its snapshot, three sizes held",
			growRulesSnapshot(growRulesState(1, s, s), 1, 1),
			[]uint64{s, s, s}, true},
		{"an origin and two snapshots of it, four sizes held",
			growRulesSnapshot(growRulesSnapshot(
				growRulesState(1, s, s, s), 1, 1), 2, 1),
			[]uint64{s, s, s, s}, false},
		{"an origin and two snapshots of it, five sizes held",
			growRulesSnapshot(growRulesSnapshot(
				growRulesState(1, s, s, s), 1, 1), 2, 1),
			[]uint64{s, s, s, s, s}, true},
		{"a snapshot of a snapshot, four sizes held",
			growRulesSnapshot(growRulesSnapshot(
				growRulesState(1, s, s, s), 1, 1), 2, 2),
			[]uint64{s, s, s, s}, false},
		{"a snapshot of a snapshot, five sizes held",
			growRulesSnapshot(growRulesSnapshot(
				growRulesState(1, s, s, s), 1, 1), 2, 2),
			[]uint64{s, s, s, s, s}, true},
		{"a snapshot whose origin is not listed, one size held",
			growRulesSnapshot(growRulesState(1, s), 0, 99),
			[]uint64{s}, false},
		{"a snapshot whose origin is not listed, two sizes held",
			growRulesSnapshot(growRulesState(1, s), 0, 99),
			[]uint64{s, s}, true},
	} {
		if got := DataCovered(tc.state, growRulesSlice(tc.held...)); got != tc.want {
			t.Errorf("%s: DataCovered = %v, want %v", tc.label, got, tc.want)
		}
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
