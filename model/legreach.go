package model

import (
	"slices"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// UnreachedGroups are the groups, by id and in ascending order, that hold at
// least one leg and every leg of whose leg_list a cntlr's report lists
// unreached (CntlrInfo.unreached_leg_id_list): a standby that reports so
// reaches no leg of the group and could start nothing of it as the primary,
// so the failover passes over it while another candidate stands
// (dnv-worker.md AR5). Some legs of a group listed but not all is not
// enough: with one disk node down every standby of a mirrored pool lists
// such legs and can still serve. grps are the pool's groups (PoolGroups).
func UnreachedGroups(info *pb.CntlrInfo, grps []*pb.Group) []uint64 {
	listed := unreachedSet(info)
	var out []uint64
	for _, grp := range grps {
		legs := grp.GetLegList()
		if len(legs) == 0 {
			continue
		}
		all := true
		for _, leg := range legs {
			if !listed[leg.GetLegId()] {
				all = false
				break
			}
		}
		if all {
			out = append(out, grp.GetGrpId())
		}
	}
	slices.Sort(out)
	return out
}

// UnreachedLegs are the legs of grps, by id, ascending and each once, that a
// cntlr's report lists unreached (CntlrInfo.unreached_leg_id_list). Of the
// standbys AR5 leaves, the failover passes over each whose reports list more
// of them than another's do (dnv-worker.md AR5): the mirror refuses a start
// while the newest superblock among the legs given calls a missing leg
// healthy, so a standby that reaches fewer legs of a group than another may
// start nothing of it. grps are the pool's groups (PoolGroups).
func UnreachedLegs(info *pb.CntlrInfo, grps []*pb.Group) []uint64 {
	listed := unreachedSet(info)
	var out []uint64
	for _, grp := range grps {
		for _, leg := range grp.GetLegList() {
			if listed[leg.GetLegId()] {
				out = append(out, leg.GetLegId())
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PoolGroups are the groups of a pool's slices, each slice's meta group and
// then its data groups, as UnreachedGroups and UnreachedLegs read them.
func PoolGroups(slices []*pb.Slice) []*pb.Group {
	var out []*pb.Group
	for _, slice := range slices {
		out = append(out, slice.GetMetaGrpList()...)
		out = append(out, slice.GetDataGrpList()...)
	}
	return out
}

// unreachedSet is a report's unreached legs as a set.
func unreachedSet(info *pb.CntlrInfo) map[uint64]bool {
	ids := info.GetUnreachedLegIdList()
	set := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}
