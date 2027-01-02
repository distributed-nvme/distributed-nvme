package model

import (
	"cmp"
	"math"
	"math/bits"
	"slices"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ClusterSpaceOf is the space answer of architecture.md, Clusters,
// GetClusterCapacity: what pools of legCnt legs a group, cntlrCnt cntlrs and
// sliceCnt slices, each slice holding at most maxDataGroups data groups, can
// still place, computed from a cluster's disk node and controller node
// records, its stored conf and its pool count. The counts arrive resolved,
// each at least one (maxDataGroups the request's, or the cluster's stored
// bdev_conf's for its zero), and cc has passed
// ValidateClusterConf: the gateway runs the validator before it reads a
// node record, and resolves the counts once it has read them all, before
// this call.
//
// A disk node counts when DnAllocatable holds, a controller node when
// CnAllocatable does: those are the nodes a scan can offer (architecture.md,
// Capacity index keys). Raw space is every record's extents, charged space
// what its pointers hold, its total less its free, and free space the free
// extents of the nodes that count; what the nodes that do not count hold
// free is raw less charged less free.
//
// A pool takes 2*sliceCnt groups, each with legCnt legs in distinct
// locations, every leg of the pool on a disk node of its own, and cntlrCnt
// cntlrs on controller nodes of their own, each charged the pool's whole
// footprint (architecture.md, Per-operation allocation). The limits are
// judged in CapacityLimit's order, each setting a placeable size and a
// largest first data group of zero: the pool ceiling; fewer controller
// nodes that count than cntlrs; fewer disk nodes that count than the
// pool's legs; and disk nodes in too few locations, where a location gives
// a pool at most one leg of each group, so at most min(its disk nodes,
// 2*sliceCnt) legs. Otherwise the placeable group space is the smaller of
// two shares (spread): on the disk side the free extents per location, a
// location holding at most one leg of each group, and on the controller side
// the free extents per controller node, a node holding at most one cntlr of
// each pool. The disk side wins a tie (CAPACITY_LIMIT_DN_SPACE), else the
// budgets limit (CAPACITY_LIMIT_CN_BUDGET).
//
// The largest first data group is the smaller of two bounds, each the
// largest data group size k whose slice geometry (SliceGeometryOf, with the
// cluster's stored bdev_conf as the pool's, its max_data_groups replaced by
// maxDataGroups, which the answer echoes) fits; a slice's metadata group
// takes mdExt(k) extents, which grows with k and with maxDataGroups. On the
// disk side every group of the pool, k and mdExt(k), must fit the disk
// nodes with at least that many free extents that pass the location count
// above (largestDnGroup).
// With every disk node in a location of its own this is the worst case over
// the gateway's draws, where its earlier groups take the fullest disk
// nodes; where a location holds several, a draw can still leave a data
// group short of locations and the create refuses, so a repeat can build
// it. On the controller side the cntlrCnt-th fullest controller node must
// hold the footprint, sliceCnt times k plus mdExt(k). When either bound is
// zero no pool of the shape fits at all, so the placeable size is zero too
// and the limit names that side, the disk side first.
func ClusterSpaceOf(
	cc *pb.ClusterConf,
	dns []*pb.DnConf,
	cns []*pb.CnConf,
	poolCnt uint64,
	legCnt uint32,
	cntlrCnt uint32,
	sliceCnt uint32,
	maxDataGroups uint32,
) *pb.ClusterSpace {
	extent := cc.GetDnBinConf().GetExtentSize()
	space := &pb.ClusterSpace{
		LegCnt:        legCnt,
		CntlrCnt:      cntlrCnt,
		SliceCnt:      sliceCnt,
		PoolCnt:       uint32(min(poolCnt, uint64(^uint32(0)))),
		MaxDataGroups: maxDataGroups,
	}
	var dnRaw, dnCharged, dnFree uint64
	locFree := map[string]uint64{}
	locFrees := map[string][]uint64{}
	dnCnt := 0
	for _, dn := range dns {
		dnRaw += dn.GetTotalExtCnt()
		dnCharged += dn.GetTotalExtCnt() - min(dn.GetFreeExtCnt(),
			dn.GetTotalExtCnt())
		if !DnAllocatable(dn, cc.GetDnBinConf()) {
			continue
		}
		dnCnt++
		dnFree += dn.GetFreeExtCnt()
		locFree[dn.GetLocation()] += dn.GetFreeExtCnt()
		locFrees[dn.GetLocation()] = append(locFrees[dn.GetLocation()],
			dn.GetFreeExtCnt())
	}
	var cnRaw, cnCharged, cnFree uint64
	var cnFrees []uint64
	for _, cn := range cns {
		cnRaw += cn.GetTotalExtCnt()
		cnCharged += cn.GetTotalExtCnt() - min(cn.GetFreeExtCnt(),
			cn.GetTotalExtCnt())
		if !CnAllocatable(cn) {
			continue
		}
		cnFree += cn.GetFreeExtCnt()
		cnFrees = append(cnFrees, cn.GetFreeExtCnt())
	}
	space.DnRawBytes = mulSat(dnRaw, extent)
	space.DnChargedBytes = mulSat(dnCharged, extent)
	space.DnFreeBytes = mulSat(dnFree, extent)
	space.CnRawBytes = mulSat(cnRaw, extent)
	space.CnChargedBytes = mulSat(cnCharged, extent)
	space.CnFreeBytes = mulSat(cnFree, extent)

	grpCnt := 2 * int(sliceCnt)
	legs := int(legCnt)
	switch {
	case poolCnt >= common.MaxSpCntPerCluster:
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_POOL_CEILING
		return space
	case len(cnFrees) < int(cntlrCnt):
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_CN_COUNT
		return space
	case dnCnt < legs*grpCnt:
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_DN_COUNT
		return space
	case locLegs(locFrees, 0, grpCnt) < legs*grpCnt:
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_DN_LOCATIONS
		return space
	}
	locShares := make([]uint64, 0, len(locFree))
	for _, free := range locFree {
		locShares = append(locShares, free)
	}
	dnShare := spread(locShares, legs)
	cnShare := spread(slices.Clone(cnFrees), int(cntlrCnt))
	if dnShare <= cnShare {
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_DN_SPACE
		space.PlaceableBytes = mulSat(dnShare, extent)
	} else {
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_CN_BUDGET
		space.PlaceableBytes = mulSat(cnShare, extent)
	}
	slices.SortFunc(cnFrees, func(a, b uint64) int { return cmp.Compare(b, a) })
	bdev := ResolveBdevConf(cc.GetBdevConf())
	bdev.StoreConf.MaxDataGroups = maxDataGroups
	mdExt := func(k uint64) (uint64, bool) {
		geom, err := SliceGeometryOf(k, extent, bdev)
		if err != nil {
			return 0, false
		}
		return geom.MdExtCnt, true
	}
	// The smallest data group that holds any data: one extent, or a few
	// when the region is as large as an extent.
	least := uint64(0)
	for k := uint64(1); k <= smallestGroupTries && least == 0; k++ {
		if _, ok := mdExt(k); ok {
			least = k
		}
	}
	perCn := cnFrees[cntlrCnt-1]
	cnGroup := largestFit(least, perCn, func(k uint64) bool {
		md, ok := mdExt(k)
		return ok && mulSat(uint64(sliceCnt), addSat(k, md)) <= perCn
	})
	dnFit := largestDnGroup(locFrees, legs, grpCnt)
	dnGroup := largestFit(least, dnFit, func(k uint64) bool {
		md, ok := mdExt(k)
		return ok && max(k, md) <= dnFit
	})
	space.LargestInitExtCnt = min(dnGroup, cnGroup)
	// No first data group fits: no pool of the shape does either, whatever
	// the shares say, and the limit is the side with no room, the disk
	// side first as on a tie.
	switch {
	case dnGroup == 0:
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_DN_SPACE
		space.PlaceableBytes = 0
	case cnGroup == 0:
		space.Limit = pb.CapacityLimit_CAPACITY_LIMIT_CN_BUDGET
		space.PlaceableBytes = 0
	}
	return space
}

// smallestGroupTries bounds the search for the smallest data group that
// holds data: a valid conf's region is at most an extent of the smallest
// size, so two extents always hold one.
const smallestGroupTries = 4

// largestFit is the largest k in [lo, hi] for which fits holds, or zero when
// lo is zero or it holds for none; fits must hold for a prefix of the range.
func largestFit(lo uint64, hi uint64, fits func(uint64) bool) uint64 {
	if lo == 0 || hi < lo || !fits(lo) {
		return 0
	}
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if fits(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// locLegs is the legs that the disk nodes with at least atLeast free
// extents can give one pool of grpCnt groups: a location gives at most one
// leg of each group, so at most min(its such disk nodes, grpCnt).
func locLegs(locFrees map[string][]uint64, atLeast uint64, grpCnt int) int {
	legs := 0
	for _, frees := range locFrees {
		cnt := 0
		for _, free := range frees {
			if free >= atLeast {
				cnt++
			}
		}
		legs += min(cnt, grpCnt)
	}
	return legs
}

// largestDnGroup is the largest free extent count v such that the disk
// nodes with at least v free give a pool of grpCnt groups legs*grpCnt legs
// under the location count of locLegs: the (legs*grpCnt)-th largest free
// count once each location keeps its grpCnt fullest disk nodes. Zero when
// there is none.
func largestDnGroup(locFrees map[string][]uint64, legs int, grpCnt int) uint64 {
	var kept []uint64
	for _, frees := range locFrees {
		sorted := slices.Clone(frees)
		slices.SortFunc(sorted, func(a, b uint64) int { return cmp.Compare(b, a) })
		kept = append(kept, sorted[:min(len(sorted), grpCnt)]...)
	}
	need := legs * grpCnt
	if need == 0 || len(kept) < need {
		return 0
	}
	slices.SortFunc(kept, func(a, b uint64) int { return cmp.Compare(b, a) })
	return kept[need-1]
}

// spread is the largest x with sum(min(v, x)) >= k*x over values: the most
// each of k parts can take when no value gives more than x to the parts
// together, as a location gives one leg of each group and a controller node
// one cntlr of each pool. It is the least, over j from 0 to k-1, of the
// values' sum less the j largest, over k-j; zero for fewer than k non-zero
// values. It sorts values in place.
func spread(values []uint64, k int) uint64 {
	if k <= 0 {
		return 0
	}
	slices.SortFunc(values, func(a, b uint64) int { return cmp.Compare(b, a) })
	rest := uint64(0)
	for _, value := range values {
		rest += value
	}
	best := ^uint64(0)
	for j := range k {
		if j > 0 {
			if j-1 < len(values) {
				rest -= values[j-1]
			}
		}
		best = min(best, rest/uint64(k-j))
	}
	return best
}

// PoolSpaceOf is the space answer of architecture.md, Storage pools,
// InspectStoragePool: per slice, the data space its data groups give its
// store, their data sizes summed, and, from the primary's report, the
// store's data and metadata sizes and use, read off the typed store fields
// of the slice (CntlrInfo.slice_id_to_store_info): the data in clusters of
// the store's cluster size, the metadata in pages of common.MdPageSize. For
// the pool: its thin devices and their summed size, its data space, the
// data in use of the slices the report gives, the first over the second as a
// whole percent, and the extents its groups hold, which each cntlr takes
// from its controller node's budget. slices are the pool's in slice_id_list
// order, tds its thin devices, and info the primary's report, nil when it
// holds none; a slice the report gives no store fields leaves its slice
// unread.
func PoolSpaceOf(
	conf *pb.SpConf,
	slices []*pb.Slice,
	tds []*pb.ThinDevice,
	info *pb.CntlrInfo,
) *pb.PoolSpace {
	space := &pb.PoolSpace{TdCnt: uint32(len(tds))}
	for _, td := range tds {
		space.VirtualBytes = addSat(space.VirtualBytes, td.GetSize())
	}
	for idx, slice := range slices {
		sliceSpace := &pb.SliceSpace{
			SliceIdx:   slice.GetSliceIdx(),
			DataGrpCnt: uint32(len(slice.GetDataGrpList())),
		}
		if idx < len(conf.GetSliceIdList()) {
			sliceSpace.SliceId = conf.GetSliceIdList()[idx]
		}
		for _, grp := range slice.GetDataGrpList() {
			sliceSpace.DataBytes = addSat(sliceSpace.DataBytes, grp.GetDataSize())
			space.FootprintExtCnt = addSat(space.FootprintExtCnt, grp.GetExtCnt())
		}
		for _, grp := range slice.GetMetaGrpList() {
			space.FootprintExtCnt = addSat(space.FootprintExtCnt, grp.GetExtCnt())
		}
		if store, ok := info.GetSliceIdToStoreInfo()[sliceSpace.GetSliceId()]; ok {
			cluster := store.GetClusterSize()
			total := store.GetTotalDataClusters()
			used := total - min(store.GetFreeClusters(), total)
			sliceSpace.Read = true
			sliceSpace.StoreDataBytes = mulSat(total, cluster)
			sliceSpace.UsedDataBytes = mulSat(used, cluster)
			sliceSpace.StoreMetaBytes = mulSat(store.GetTotalMdPages(),
				common.MdPageSize)
			sliceSpace.UsedMetaBytes = mulSat(store.GetUsedMdPages(),
				common.MdPageSize)
		}
		space.DataBytes = addSat(space.DataBytes, sliceSpace.GetDataBytes())
		space.UsedDataBytes = addSat(space.UsedDataBytes,
			sliceSpace.GetUsedDataBytes())
		space.SliceList = append(space.SliceList, sliceSpace)
	}
	if space.GetDataBytes() != 0 {
		hi, lo := bits.Mul64(space.GetVirtualBytes(), 100)
		if hi >= space.GetDataBytes() {
			space.OvercommitPct = math.MaxUint64
		} else {
			space.OvercommitPct, _ = bits.Div64(hi, lo, space.GetDataBytes())
		}
	}
	return space
}

// addSat is a plus b, or math.MaxUint64 when the sum is past uint64.
func addSat(a uint64, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return math.MaxUint64
	}
	return sum
}
