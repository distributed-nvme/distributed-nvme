package model

import (
	"math"
	"math/bits"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The slice geometry of a pool's stored bdev conf. The pure sizes it is
// built from — the mirror's on-leg layout, the store's metadata region, a
// data group's and the metadata group's sizes, a disk node's capacity — are
// common's (common.DataGroupSize, common.NewSliceSizes, ...), which the CSI
// plugin reads too.

// mulSat is a times b, or math.MaxUint64 when the product is past uint64.
func mulSat(a uint64, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return math.MaxUint64
	}
	return lo
}

// SliceGeometry is the groups a slice is created with, for a first data
// group of DataExtCnt extents: each group's ext_cnt and data_size, and the
// store's max_growable_size (Slice.max_growable_size).
type SliceGeometry struct {
	MdExtCnt        uint64
	MdSize          uint64
	DataExtCnt      uint64
	DataSize        uint64
	MaxGrowableSize uint64
}

// SliceGeometryOf is the geometry of a slice of the pool whose stored bdev
// conf is bdev, on extents of extentSize bytes, with a first data group of
// dataExtCnt extents: the data group's size (common.DataGroupSize), the
// slice's sizes for max_data_groups such data groups at the pool's metadata
// ratio, one at creation (common.NewSliceSizes, so that every check the
// store and the mirror make of them runs here too), and the metadata group
// that holds the metadata region (common.MdGroupExtCnt). Every slice of a pool has this one
// geometry, and a grown data group the first data group's sizes. Nothing is
// resolved here (architecture.md, Common validation): bdev passes
// ValidateBdevConf or this refuses it.
func SliceGeometryOf(
	dataExtCnt uint64,
	extentSize uint64,
	bdev *pb.BdevConf,
) (SliceGeometry, error) {
	if err := ValidateBdevConf(bdev); err != nil {
		return SliceGeometry{}, err
	}
	cluster := bdev.GetStoreConf().GetClusterSize()
	region := bdev.GetRedundConf().GetRedundMirror().GetRegionSize()
	dataSize, err := common.DataGroupSize(dataExtCnt, extentSize, region, cluster)
	if err != nil {
		return SliceGeometry{}, err
	}
	sizes, err := common.NewSliceSizes(dataSize,
		uint64(bdev.GetStoreConf().GetMaxDataGroups()),
		uint64(bdev.GetStoreConf().GetMdRatio()), 1, cluster, region,
		common.MdPageSize)
	if err != nil {
		return SliceGeometry{}, err
	}
	mdExtCnt, err := common.MdGroupExtCnt(sizes.MdSize, extentSize, region)
	if err != nil {
		return SliceGeometry{}, err
	}
	return SliceGeometry{
		MdExtCnt:        mdExtCnt,
		MdSize:          sizes.MdSize,
		DataExtCnt:      dataExtCnt,
		DataSize:        dataSize,
		MaxGrowableSize: sizes.MaxGrowableSize,
	}, nil
}

// PoolVolumeCeiling is the largest volume a pool can ever hold whole: its
// slice count times its max_data_groups times the data size of one data
// group, slice's first one (every slice of a pool has one geometry, and a
// grown group takes the first one's sizes: firstDataGroup, the rule
// GrowSlice sizes a grow by), saturating. dataSize is that first data
// group's data_size; ok is false for a slice with no data group.
func PoolVolumeCeiling(conf *pb.SpConf, slice *pb.Slice) (
	ceiling uint64, dataSize uint64, ok bool) {
	grp, reason := firstDataGroup(slice)
	if reason != "" {
		return 0, 0, false
	}
	dataSize = grp.GetDataSize()
	sliceCnt := uint64(len(conf.GetSliceIdList()))
	groups := uint64(conf.GetBdevConf().GetStoreConf().GetMaxDataGroups())
	return mulSat(mulSat(sliceCnt, groups), dataSize), dataSize, true
}

// PoolClusterSize is a pool's stored store cluster size, the unit of every
// slice store's data. It substitutes nothing — the value is concrete from
// CreateStoragePool on, and every caller sits behind a ValidateBdevConf gate
// — but it stays a named function so that every reader means the same
// field.
func PoolClusterSize(bdevConf *pb.BdevConf) uint64 {
	return bdevConf.GetStoreConf().GetClusterSize()
}

// PoolLegCnt is how many legs one group of a pool has: its mirror's
// leg_cnt, one to common.MaxLegCntPerGrp.
func PoolLegCnt(bdevConf *pb.BdevConf) int {
	return int(bdevConf.GetRedundConf().GetRedundMirror().GetLegCnt())
}

// StoreDataBytes is a store's data space as its typed fields report it:
// total_data_clusters × cluster_size, saturating.
func StoreDataBytes(info *pb.StoreInfo) uint64 {
	return mulSat(info.GetTotalDataClusters(), info.GetClusterSize())
}
