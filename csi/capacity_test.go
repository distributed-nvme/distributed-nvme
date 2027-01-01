package csi

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

const (
	testMiB = uint64(1) << 20
	testGiB = uint64(1) << 30
)

// TestVolumeGroups pins the slice of csi.md, The volume model: the first
// data group one part in volumeSteps of the volume in whole extents, or
// the smallest larger one that holds data, and the max_data_groups whose
// data groups of the first one's data size cover the volume.
func TestVolumeGroups(t *testing.T) {
	for _, tc := range []struct {
		label                         string
		size, extent, region, cluster uint64
		wantExt                       uint64
		wantGroups                    uint32
	}{
		// A first data group of one extent holds 1016 MiB: four of them
		// fall short of 4 GiB.
		{"4 GiB on 1 GiB extents", 4 * testGiB, testGiB, 8 * testMiB,
			testMiB, 1, 5},
		{"32 GiB on 1 GiB extents", 32 * testGiB, testGiB, 8 * testMiB,
			testMiB, 4, 9},
		{"10 GiB on 64 MiB extents", 10 * testGiB, 64 * testMiB,
			8 * testMiB, testMiB, 20, 9},
		{"512 MiB on 64 MiB extents", 512 * testMiB, 64 * testMiB,
			8 * testMiB, testMiB, 1, 10},
		{"one cluster", testMiB, 64 * testMiB, 8 * testMiB, testMiB, 1, 1},
		// One 64 MiB extent holds no data under a 64 MiB region: the first
		// data group takes two.
		{"64 MiB extent and region", 64 * testMiB, 64 * testMiB,
			64 * testMiB, testMiB, 2, 1},
		{"twice volumeSteps", testGiB, 64 * testMiB, 64 * testMiB,
			32 * testMiB, 2, 2 * volumeSteps},
		{"1 TiB on 1 GiB extents", 1 << 40, testGiB, 64 * testMiB,
			32 * testMiB, 128, 9},
		{"3 GiB on 256 MiB extents", 3 * testGiB, 256 * testMiB,
			16 * testMiB, 4 * testMiB, 2, 7},
	} {
		ext, groups, err := volumeGroups(tc.size, tc.extent, tc.region,
			tc.cluster)
		if err != nil || ext != tc.wantExt || groups != tc.wantGroups {
			t.Errorf("%s: volumeGroups = %d extents, %d groups, %v; want "+
				"%d and %d", tc.label, ext, groups, err, tc.wantExt,
				tc.wantGroups)
		}
	}
	// A volume one cluster above what a store counts is out of range,
	// whatever data groups would cover it (common.CheckStoreClusters).
	for _, cluster := range []uint64{testMiB, 32 * testMiB} {
		size := (common.MaxStoreClusters + 1) * cluster
		if ext, groups, err := volumeGroups(size, testGiB, 64*testMiB,
			cluster); err == nil {
			t.Errorf("a volume of %d clusters of %d bytes: %d extents, %d "+
				"groups, want an error", uint64(common.MaxStoreClusters)+1,
				cluster, ext, groups)
		}
	}
}

// TestVolumeGroupsCoverTheVolume holds every volume, over sizes and
// extent, region and cluster sizes, to the volume model: its max_data_groups
// data groups of its first data group's size hold it, max_data_groups is
// within the schema's bound and at most twice volumeSteps, and the first
// data group is the volume's share unless that share holds no data.
func TestVolumeGroupsCoverTheVolume(t *testing.T) {
	sizes := []uint64{testMiB, 63 * testMiB, 64 * testMiB, 65 * testMiB,
		500 * testMiB, testGiB, 4 * testGiB, 4*testGiB + testMiB,
		10 * testGiB, 32 * testGiB, 100 * testGiB, 1 << 40, 3 << 40}
	geometries := []struct{ extent, region, cluster uint64 }{
		{64 * testMiB, 64 * testMiB, testMiB},
		{64 * testMiB, 64 * testMiB, 32 * testMiB},
		{64 * testMiB, 8 * testMiB, testMiB},
		{64 * testMiB, 2 * testMiB, testMiB},
		{128 * testMiB, 64 * testMiB, 32 * testMiB},
		{256 * testMiB, 16 * testMiB, 4 * testMiB},
		{testGiB, 8 * testMiB, testMiB},
		{testGiB, 64 * testMiB, 32 * testMiB},
	}
	for _, g := range geometries {
		for _, size := range sizes {
			ext, groups, err := volumeGroups(size, g.extent, g.region,
				g.cluster)
			if err != nil {
				t.Errorf("volumeGroups(%d, %+v): %v", size, g, err)
				continue
			}
			dataSize, err := common.DataGroupSize(ext, g.extent, g.region, g.cluster)
			if err != nil {
				t.Errorf("volumeGroups(%d, %+v): a first data group of %d "+
					"extents holds no data: %v", size, g, ext, err)
				continue
			}
			if uint64(groups)*dataSize < size {
				t.Errorf("volumeGroups(%d, %+v): %d data groups of %d bytes "+
					"do not cover the volume", size, g, groups, dataSize)
			}
			if groups < common.MinMaxDataGroups ||
				groups > common.MaxMaxDataGroups || groups > 2*volumeSteps {
				t.Errorf("volumeGroups(%d, %+v): max_data_groups %d", size,
					g, groups)
			}
			if share := initExtCnt(size, g.extent); ext != share {
				if _, err := common.DataGroupSize(share, g.extent, g.region,
					g.cluster); err == nil {
					t.Errorf("volumeGroups(%d, %+v): %d extents, not the "+
						"share %d, which holds data", size, g, ext, share)
				}
			}
		}
	}
}

// TestVolumeGroupsNeverPassTheBound holds volumeGroups to the bound the
// capacity read asks with (csi.md CSI11): over sizes, extent sizes and
// regions, a region as large as the extent among them, no volume's pool
// gets more than maxVolumeGroups data groups, and some volume reaches it.
func TestVolumeGroupsNeverPassTheBound(t *testing.T) {
	sizes := []uint64{testMiB, 7 * testMiB, 63 * testMiB, 64 * testMiB,
		65 * testMiB, 127 * testMiB, 129 * testMiB, 511 * testMiB,
		513 * testMiB, testGiB, testGiB + testMiB, 3 * testGiB,
		10 * testGiB, 100*testGiB + testMiB, 1 << 40}
	extents := []uint64{64 * testMiB, 128 * testMiB, 256 * testMiB,
		512 * testMiB, testGiB}
	reached := false
	for _, extent := range extents {
		for _, region := range []uint64{2 * testMiB, 8 * testMiB,
			16 * testMiB, 64 * testMiB, extent} {
			if region > common.MaxMirrorRegionSize {
				continue
			}
			for _, size := range sizes {
				_, groups, err := volumeGroups(size, extent, region, testMiB)
				if err != nil {
					t.Errorf("volumeGroups(%d, extent %d, region %d): %v",
						size, extent, region, err)
					continue
				}
				if groups > maxVolumeGroups {
					t.Errorf("volumeGroups(%d, extent %d, region %d): %d "+
						"data groups, above maxVolumeGroups %d", size,
						extent, region, groups, maxVolumeGroups)
				}
				reached = reached || groups == maxVolumeGroups
			}
		}
	}
	if !reached {
		t.Error("no volume of the table reaches maxVolumeGroups: the " +
			"table does not test the bound")
	}
}

// TestInitExtCnt pins a volume's share: one part in volumeSteps of the
// volume, rounded up to whole extents, at least one.
func TestInitExtCnt(t *testing.T) {
	for _, tc := range []struct{ size, want uint64 }{
		{1, 1},
		{volumeSteps * fakeExtent, 1},
		{volumeSteps*fakeExtent + 1, 2},
		{10 << 30, 20},
		{0, 1},
	} {
		if got := initExtCnt(tc.size, fakeExtent); got != tc.want {
			t.Errorf("initExtCnt(%d) = %d, want %d", tc.size, got, tc.want)
		}
	}
}

// TestCapacityOf pins the conversion of csi.md, Capacity: the available
// bytes are the placeable bytes, and the largest volume is volumeSteps times
// the largest first data group, never above them.
func TestCapacityOf(t *testing.T) {
	for _, tc := range []struct {
		label                string
		space                *pb.ClusterSpace
		wantAvail, wantLarge uint64
	}{
		{"the first data group bounds the volume",
			&pb.ClusterSpace{PlaceableBytes: 1 << 40, LargestInitExtCnt: 10},
			1 << 40, 10 * fakeExtent * volumeSteps},
		{"the placeable bytes bound the volume",
			&pb.ClusterSpace{PlaceableBytes: 30 * fakeExtent, LargestInitExtCnt: 10},
			30 * fakeExtent, 30 * fakeExtent},
		{"a product past uint64 is the placeable bytes",
			&pb.ClusterSpace{PlaceableBytes: 1 << 50, LargestInitExtCnt: 1 << 40},
			1 << 50, 1 << 50},
		{"nothing placeable", &pb.ClusterSpace{}, 0, 0},
	} {
		avail, large := capacityOf(tc.space, fakeExtent)
		if avail != tc.wantAvail || large != tc.wantLarge {
			t.Errorf("%s: available %d, largest %d, want %d and %d",
				tc.label, avail, large, tc.wantAvail, tc.wantLarge)
		}
	}
}
