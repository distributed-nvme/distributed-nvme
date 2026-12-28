package model

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The slice geometry of a stored bdev conf, in extents; the pure sizes it
// is built from have their cases in common's geometry tests.

const (
	geoMiB = uint64(1024 * 1024)
	geoGiB = 1024 * geoMiB
	// geoRS and geoPage are the lab's lane sizes: an 8 MiB mirror region, a
	// 4 KiB metadata page.
	geoRS   = 8 * geoMiB
	geoPage = uint64(common.MdPageSize)
)

// TestSliceGeometryOf: a slice's groups from a first data group of k
// extents and the pool's stored bdev_conf, the metadata group sized for
// max_data_groups data groups at the pool's metadata ratio.
func TestSliceGeometryOf(t *testing.T) {
	bdev := func(groups uint32, ratio uint32) *pb.BdevConf {
		conf := testBdevConf(2)
		conf.StoreConf.MaxDataGroups = groups
		conf.StoreConf.MdRatio = ratio
		return conf
	}
	for _, tc := range []struct {
		name      string
		k, extent uint64
		conf      *pb.BdevConf
		want      SliceGeometry
	}{
		{"one 1 GiB extent", 1, geoGiB, bdev(4, 10), SliceGeometry{
			MdExtCnt: 1, MdSize: 8 * geoMiB, DataExtCnt: 1,
			DataSize: 1016 * geoMiB, MaxGrowableSize: 4269801472}},
		{"four 1 GiB extents", 4, geoGiB, bdev(4, 10), SliceGeometry{
			MdExtCnt: 1, MdSize: 8 * geoMiB, DataExtCnt: 4,
			DataSize: 4088 * geoMiB, MaxGrowableSize: 17154703360}},
		{"one 64 MiB extent", 1, 64 * geoMiB, bdev(4, 10), SliceGeometry{
			MdExtCnt: 1, MdSize: 8 * geoMiB, DataExtCnt: 1,
			DataSize: 56 * geoMiB, MaxGrowableSize: 243269632}},
		{"128 GiB at ratio 10", 128, geoGiB, bdev(4, 10), SliceGeometry{
			MdExtCnt: 1, MdSize: 208 * geoMiB, DataExtCnt: 128,
			DataSize: 131064 * geoMiB, MaxGrowableSize: 549940363264}},
		{"128 GiB at ratio 100", 128, geoGiB, bdev(4, 100), SliceGeometry{
			MdExtCnt: 3, MdSize: 2064 * geoMiB, DataExtCnt: 128,
			DataSize: 131064 * geoMiB, MaxGrowableSize: 551886520320}},
		// At 255 data groups and ratio 100 the metadata outgrows one data
		// group: its group takes more extents than the data group's.
		{"255 groups at ratio 100", 16, 64 * geoMiB, bdev(255, 100),
			SliceGeometry{MdExtCnt: 17, MdSize: 1024 * geoMiB,
				DataExtCnt: 16, DataSize: 1016 * geoMiB,
				MaxGrowableSize: 272738811904}},
		{"one extent, 255 groups", 1, geoGiB, bdev(255, 100),
			SliceGeometry{MdExtCnt: 2, MdSize: 1024 * geoMiB,
				DataExtCnt: 1, DataSize: 1016 * geoMiB,
				MaxGrowableSize: 272738811904}},
	} {
		got, err := SliceGeometryOf(tc.k, tc.extent, tc.conf)
		if err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
		// The metadata group's side holds the data offset and md_size.
		side, err := common.MirrorSideSize(got.MdSize, geoRS)
		if err != nil || side > got.MdExtCnt*tc.extent ||
			side <= (got.MdExtCnt-1)*tc.extent {
			t.Errorf("%s: %d extents are not the least that hold a %d "+
				"byte side", tc.name, got.MdExtCnt, side)
		}
	}
	bad := testBdevConf(2)
	bad.StoreConf.ClusterSize = 0
	if _, err := SliceGeometryOf(1, geoGiB, bad); err == nil {
		t.Error("an invalid stored bdev_conf was accepted")
	}
	if _, err := SliceGeometryOf(0, geoGiB, testBdevConf(2)); err == nil {
		t.Error("an empty data group was accepted")
	}
	// A stored conf outside the request ranges meets the store's own
	// checks (NewSliceSizes): a cluster below the metadata page holds no
	// metadata page, though md_size settles for it.
	small := testBdevConf(2)
	small.StoreConf.ClusterSize = geoPage / 2
	dataSize, err := common.DataGroupSize(1, geoGiB, geoRS, geoPage/2)
	if err != nil {
		t.Fatalf("DataGroupSize: %v", err)
	}
	if _, err := common.MdSizeFor(dataSize,
		uint64(common.DefaultMaxDataGroups), uint64(common.DefaultMdRatio),
		1, geoPage/2, geoRS, geoPage); err != nil {
		t.Fatalf("MdSizeFor: %v", err)
	}
	if got, err := SliceGeometryOf(1, geoGiB, small); err == nil {
		t.Errorf("a cluster of %d bytes was accepted: %+v", geoPage/2, got)
	}
}

func TestStoreDataBytes(t *testing.T) {
	info := &pb.StoreInfo{ClusterSize: geoMiB, TotalDataClusters: 1016}
	if got := StoreDataBytes(info); got != 1016*geoMiB {
		t.Errorf("StoreDataBytes = %d, want %d", got, 1016*geoMiB)
	}
	if got := StoreDataBytes(nil); got != 0 {
		t.Errorf("StoreDataBytes(nil) = %d, want 0", got)
	}
	huge := &pb.StoreInfo{ClusterSize: 1 << 40, TotalDataClusters: 1 << 40}
	if got := StoreDataBytes(huge); got != ^uint64(0) {
		t.Errorf("StoreDataBytes saturates at %d, want the largest", got)
	}
}
