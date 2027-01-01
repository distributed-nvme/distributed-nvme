package model

import (
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// reachGrp is a group of the given legs, one side each.
func reachGrp(id uint64, legs ...uint64) *pb.Group {
	g := &pb.Group{GrpId: id}
	for _, legId := range legs {
		g.LegList = append(g.LegList,
			&pb.Leg{LegId: legId, SideList: []*pb.Side{{SideId: legId}}})
	}
	return g
}

// TestUnreachedGroups pins the test the failover passes a standby over by
// (dnv-worker.md AR5): a group every leg of which the report lists
// unreached counts, one with one of two legs listed does not, nor one with
// none, a group of three legs counts only with all three listed, and an
// empty group never counts.
func TestUnreachedGroups(t *testing.T) {
	poolSlices := []*pb.Slice{{
		MetaGrpList: []*pb.Group{reachGrp(10, 1, 2)},
		DataGrpList: []*pb.Group{
			reachGrp(20, 3, 4),       // one of two listed
			reachGrp(30, 5, 6),       // none listed
			reachGrp(40, 7, 8, 9),    // all three listed
			reachGrp(50, 11, 12, 13), // two of three listed
			reachGrp(60),             // no leg
		},
	}}
	info := &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{1, 2, 3, 7, 8, 9, 11, 12},
	}
	got := UnreachedGroups(info, PoolGroups(poolSlices))
	if want := []uint64{10, 40}; !slices.Equal(got, want) {
		t.Fatalf("unreached groups %v, want %v", got, want)
	}
	if got := UnreachedGroups(nil, PoolGroups(poolSlices)); len(got) != 0 {
		t.Fatalf("a report with no info reads groups %v unreached", got)
	}
	if got := UnreachedGroups(&pb.CntlrInfo{},
		PoolGroups(poolSlices)); len(got) != 0 {
		t.Fatalf("a report that lists no leg reads groups %v unreached", got)
	}
}

// TestUnreachedLegs pins the count the failover compares standbys by
// (dnv-worker.md AR5): every leg of the pool's groups the report lists, of
// whichever group, each once and ascending; a listed leg no group of the
// pool holds is not counted.
func TestUnreachedLegs(t *testing.T) {
	poolSlices := []*pb.Slice{{
		MetaGrpList: []*pb.Group{reachGrp(10, 1, 2)},
		DataGrpList: []*pb.Group{reachGrp(20, 3, 4), reachGrp(30, 5, 6, 7),
			reachGrp(40)},
	}, {
		MetaGrpList: []*pb.Group{reachGrp(50, 8, 9)},
	}}
	info := &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{9, 1, 4, 4, 5, 7, 99},
	}
	got := UnreachedLegs(info, PoolGroups(poolSlices))
	if want := []uint64{1, 4, 5, 7, 9}; !slices.Equal(got, want) {
		t.Fatalf("unreached legs %v, want %v", got, want)
	}
	if got := UnreachedLegs(nil, PoolGroups(poolSlices)); len(got) != 0 {
		t.Fatalf("a report with no info reads legs %v unreached", got)
	}
}

// TestPoolGroups pins the groups the reach tests read: each slice's meta
// group, then its data groups, slice by slice.
func TestPoolGroups(t *testing.T) {
	poolSlices := []*pb.Slice{{
		MetaGrpList: []*pb.Group{reachGrp(10)},
		DataGrpList: []*pb.Group{reachGrp(20), reachGrp(30)},
	}, {
		MetaGrpList: []*pb.Group{reachGrp(40)},
		DataGrpList: []*pb.Group{reachGrp(50)},
	}}
	var got []uint64
	for _, g := range PoolGroups(poolSlices) {
		got = append(got, g.GetGrpId())
	}
	if want := []uint64{10, 20, 30, 40, 50}; !slices.Equal(got, want) {
		t.Fatalf("pool groups %v, want %v", got, want)
	}
}
