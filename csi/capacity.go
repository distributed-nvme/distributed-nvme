package csi

import (
	"fmt"
	"math"
	"math/bits"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// volumeSteps is the first data group's share of a volume (csi.md, The
// volume model): one part in volumeSteps, rounded up to whole extents;
// auto-grow adds data groups of the first one's size until the slice's data
// covers the volume, and the pool's max_data_groups lets it.
const volumeSteps = 8

// maxVolumeGroups is the most data groups volumeGroups gives any volume's
// pool: a data group that holds data holds at least half its extents, so at
// most twice volumeSteps of them cover the volume. The capacity read asks
// for pools of that many (csi.md CSI11), so the metadata group of the pool
// of every volume up to the largest it reports is no larger than the
// answer assumed.
const maxVolumeGroups = 2 * volumeSteps

// initExtCnt is the extents of one part in volumeSteps of a volume of size
// bytes, rounded up to whole extents, at least one.
func initExtCnt(size uint64, extentSize uint64) uint64 {
	part := (size + volumeSteps - 1) / volumeSteps
	ext := (part + extentSize - 1) / extentSize
	if ext == 0 {
		ext = 1
	}
	return ext
}

// volumeGroups is the slice a volume of size bytes is created with (csi.md,
// The volume model): the extents of its first data group and its pool's
// max_data_groups. The first data group is one part in volumeSteps of the
// volume rounded up to whole extents (initExtCnt), or the smallest larger
// one that holds data and whose data size covers the volume in at most
// common.MaxMaxDataGroups data groups; max_data_groups is the number of data
// groups of that data size (common.DataGroupSize) that cover the volume,
// since every grown data group takes the first one's size and a data group
// holds less than its extents. The bound on the number never moves the first
// data group: a data group that holds data holds at least half its extents,
// so at most maxVolumeGroups of them cover the volume. An error is a
// volume of more clusters than a slice's store counts
// (common.CheckStoreClusters; the gateway judges the store's whole
// max_growable_size), or one no data group of extents of extentSize covers
// within uint64.
func volumeGroups(
	size uint64,
	extentSize uint64,
	regionSize uint64,
	clusterSize uint64,
) (uint64, uint32, error) {
	if err := common.CheckStoreClusters(size, clusterSize); err != nil {
		return 0, 0, fmt.Errorf("a volume of %d bytes: %w", size, err)
	}
	groupsOf := func(ext uint64) (uint32, bool) {
		dataSize, err := common.DataGroupSize(ext, extentSize, regionSize,
			clusterSize)
		if err != nil {
			return 0, false
		}
		groups := ceilDiv(size, dataSize)
		if groups > common.MaxMaxDataGroups {
			return 0, false
		}
		return uint32(max(groups, common.MinMaxDataGroups)), true
	}
	// A doubling search from the volume's share finds a first data group
	// that covers it, and a bisection the smallest, since a group of more
	// extents holds no less data.
	ext := initExtCnt(size, extentSize)
	short := ext - 1
	for {
		if _, ok := groupsOf(ext); ok {
			break
		}
		if ext > math.MaxUint64/2 {
			return 0, 0, fmt.Errorf("no data group of %d-byte extents "+
				"covers a volume of %d bytes", extentSize, size)
		}
		short, ext = ext, 2*ext
	}
	for ext-short > 1 {
		mid := short + (ext-short)/2
		if _, ok := groupsOf(mid); ok {
			ext = mid
		} else {
			short = mid
		}
	}
	groups, _ := groupsOf(ext)
	return ext, groups, nil
}

// capacityOf turns the gateway's space answer for a pool of the class's
// shape into the two numbers Kubernetes asks for (csi.md, Capacity): the
// available bytes are the answer's placeable bytes, and the largest volume is
// the one whose first data group, one part in volumeSteps of it, is the
// largest first data group the answer names, never above the available
// bytes. Such a volume gets that first data group and the max_data_groups
// that hold it (volumeGroups): the answer names only a first data group
// that holds data. The arithmetic is the gateway's alone (architecture.md,
// Clusters, GetClusterCapacity); this only converts it to the volume model.
func capacityOf(space *pb.ClusterSpace, extentSize uint64) (uint64, uint64) {
	available := space.GetPlaceableBytes()
	hi, maxVolume := bits.Mul64(space.GetLargestInitExtCnt(),
		extentSize*volumeSteps)
	if hi != 0 || maxVolume > available {
		maxVolume = available
	}
	return available, maxVolume
}

// ceilDiv is ceil(a / b); b is never 0 at a call site.
func ceilDiv(a uint64, b uint64) uint64 {
	return a/b + min(a%b, 1)
}
