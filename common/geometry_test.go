package common

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// The geometry's cases: every case of the lab's sizes tests (the lane
// defaults at metadata ratio 10, the metadata pages of the kit's data group
// sizes at ratios 100, 25 and 10, and the store's examples of a store
// created with md_size), then the product's own sizes in extents. The
// expected numbers are written out, computed independently of the code
// under test where a closed form exists.

const (
	geoKiB = uint64(1024)
	geoMiB = 1024 * geoKiB
	geoGiB = 1024 * geoMiB
	// geoCS, geoRS and geoPage are the lab's lane sizes: a 1 MiB store
	// cluster, an 8 MiB mirror region, a 4 KiB metadata page.
	geoCS   = geoMiB
	geoRS   = 8 * geoMiB
	geoPage = uint64(MdPageSize)
)

func TestMirrorDataOffset(t *testing.T) {
	// roundup(8192 + 4096 × (5 × ceil(n / 32256) + 1), 1 MiB)
	for _, n := range []uint64{1, 32, 32256, 32257, 1612800} {
		if got := MirrorDataOffset(n); got != geoMiB {
			t.Errorf("MirrorDataOffset(%d) = %d, want 1 MiB", n, got)
		}
	}
	if got := MirrorDataOffset(1612801); got != 2*geoMiB {
		t.Errorf("MirrorDataOffset(1612801) = %d, want 2 MiB", got)
	}
	if got := MirrorMapAreaBlocks(1); got != 6 {
		t.Errorf("MirrorMapAreaBlocks(1) = %d, want 6", got)
	}
	if got := MirrorMapAreaBlocks(32257); got != 11 {
		t.Errorf("MirrorMapAreaBlocks(32257) = %d, want 11", got)
	}
}

func TestMirrorSideSize(t *testing.T) {
	for _, tc := range []struct{ data, want uint64 }{
		{256 * geoMiB, 257 * geoMiB},
		{8 * geoMiB, 9 * geoMiB},
	} {
		got, err := MirrorSideSize(tc.data, geoRS)
		if err != nil || got != tc.want {
			t.Errorf("MirrorSideSize(%d) = %d, %v; want %d", tc.data, got,
				err, tc.want)
		}
		if got%geoMiB != 0 {
			t.Errorf("MirrorSideSize(%d) = %d is no whole MiB", tc.data, got)
		}
	}
	for _, bad := range []uint64{0, 4 * geoMiB, 12 * geoMiB} {
		if _, err := MirrorSideSize(bad, geoRS); err == nil {
			t.Errorf("MirrorSideSize(%d) accepted", bad)
		}
	}
}

func TestMirrorLayoutOfASide(t *testing.T) {
	// The mirror computes exactly D on a side of data offset + D, given D or
	// not.
	for _, d := range []uint64{8 * geoMiB, 64 * geoMiB, 256 * geoMiB,
		4 * geoGiB} {
		leg, err := MirrorSideSize(d, geoRS)
		if err != nil {
			t.Fatalf("MirrorSideSize(%d): %v", d, err)
		}
		for _, want := range []uint64{d, 0} {
			n, off, size, err := MirrorLayout(leg, geoRS, want)
			if err != nil || n != d/geoRS || off != geoMiB || size != d {
				t.Errorf("MirrorLayout(%d, want %d) = %d, %d, %d, %v; "+
					"want %d, 1 MiB, %d", leg, want, n, off, size, err,
					d/geoRS, d)
			}
		}
	}
	// One block less does not fit D any more.
	leg, _ := MirrorSideSize(256*geoMiB, geoRS)
	if _, _, _, err := MirrorLayout(leg-4096, geoRS, 256*geoMiB); err == nil {
		t.Error("a side one block short took 256 MiB")
	}
	if n, _, _, err := MirrorLayout(leg-4096, geoRS, 0); err != nil ||
		n != 31 {
		t.Errorf("a side one block short: %d regions, %v; want 31", n, err)
	}
	if _, _, _, err := MirrorLayout(9*geoMiB, geoRS, 12*geoMiB); err == nil {
		t.Error("12 MiB, no whole number of regions, was taken")
	}
	if _, _, _, err := MirrorLayout(geoMiB, geoRS, 0); err == nil {
		t.Error("a 1 MiB leg took a region")
	}
	if _, _, _, err := MirrorLayout(geoMiB, 1000, 0); err == nil {
		t.Error("a region of no whole number of blocks was taken")
	}
}

func TestMdMaskPages(t *testing.T) {
	for _, tc := range []struct{ maskBits, want uint64 }{
		{0, 1},
		{(4096 - 5) * 8, 1},
		{(4096-5)*8 + 1, 2},
	} {
		if got := MdMaskPages(tc.maskBits, geoPage); got != tc.want {
			t.Errorf("MdMaskPages(%d) = %d, want %d", tc.maskBits, got,
				tc.want)
		}
	}
}

func TestMdLenOfAStoreDevice(t *testing.T) {
	// A 64 MiB device, 1 MiB clusters, no reserve: md_start 4, md_len
	// K × 256 − 4.
	for _, tc := range []struct{ k, want uint64 }{
		{1, 252}, {2, 508}, {3, 764}, {8, 2044}, {63, 16124}, {64, 16380},
	} {
		got, err := MdLenFor(tc.k*geoMiB, 64, 0, geoCS, geoPage)
		if err != nil || got != tc.want {
			t.Errorf("MdLenFor(%d MiB) = %d, %v; want %d", tc.k, got, err,
				tc.want)
		}
		start, err := MdStartFor(tc.k*geoMiB, 64, 0, geoCS, geoPage)
		if err != nil || start != 4 {
			t.Errorf("MdStartFor(%d MiB) = %d, %v; want 4", tc.k, start, err)
		}
	}
	// 16 KiB pages: K × 64 − 4.
	for _, tc := range []struct{ k, want uint64 }{
		{1, 60}, {2, 124}, {8, 508}, {64, 4092},
	} {
		got, err := MdLenFor(tc.k*geoMiB, 64, 0, geoCS, 16384)
		if err != nil || got != tc.want {
			t.Errorf("MdLenFor(%d MiB, 16 KiB pages) = %d, %v; want %d",
				tc.k, got, err, tc.want)
		}
	}
	// A reserve whose mask takes two pages: md_start 5.
	if got, err := MdLenFor(8*geoMiB, 64, 40000, geoCS, geoPage); err != nil ||
		got != 8*256-5 {
		t.Errorf("MdLenFor with a 2-page reserve = %d, %v; want %d", got,
			err, 8*256-5)
	}
	if got, err := MdStartFor(8*geoMiB, 64, 40000, geoCS, geoPage); err != nil ||
		got != 5 {
		t.Errorf("MdStartFor with a 2-page reserve = %d, %v; want 5", got,
			err)
	}
}

func TestMdLenOfADnvStore(t *testing.T) {
	for _, tc := range []struct {
		mdSize, total, reserve, wantLen, wantStart uint64
	}{
		{8 * geoMiB, 10240, 0, 2044, 4},
		{8 * geoMiB, 10240, 1 << 20, 2012, 36},
		{geoGiB, 1 << 20, 1 << 20, 262094, 50},
	} {
		got, err := MdLenFor(tc.mdSize, tc.total, tc.reserve, geoCS, geoPage)
		if err != nil || got != tc.wantLen {
			t.Errorf("MdLenFor(%d, %d, %d) = %d, %v; want %d", tc.mdSize,
				tc.total, tc.reserve, got, err, tc.wantLen)
		}
		start, err := MdStartFor(
			tc.mdSize, tc.total, tc.reserve, geoCS, geoPage)
		if err != nil || start != tc.wantStart {
			t.Errorf("MdStartFor(%d, %d, %d) = %d, %v; want %d", tc.mdSize,
				tc.total, tc.reserve, start, err, tc.wantStart)
		}
	}
}

func TestMdLenRefusals(t *testing.T) {
	// wantLen 0 is a refusal.
	for _, tc := range []struct {
		name                            string
		mdSize, total, reserve, cluster uint64
		wantLen                         uint64
	}{
		// The reserve boundary at one cluster: md_len 1, then refused.
		{"reserve boundary", geoMiB, 1, 8257496, geoCS, 1},
		{"past the reserve boundary", geoMiB, 1, 8257497, geoCS, 0},
		// Four pages per cluster: K=1 refused, K=2 -> 4, K=3 -> 8.
		{"4 pages, 1 cluster", 16384, 1, 0, 16384, 0},
		{"4 pages, 2 clusters", 2 * 16384, 2, 0, 16384, 4},
		{"4 pages, 3 clusters", 3 * 16384, 3, 0, 16384, 8},
		// One page per cluster: the area skips the last cluster at an f
		// boundary.
		{"1 page, 32733", 32733 * 4096, 32733, 0, 4096, 32728},
		{"1 page, 32734", 32734 * 4096, 32734, 0, 4096, 0},
		{"1 page, 32735", 32735 * 4096, 32735, 0, 4096, 0},
		{"1 page, 32736", 32736 * 4096, 32736, 0, 4096, 32729},
		// Two pages per cluster.
		{"2 pages, 16366", 16366 * 8192, 16366, 0, 8192, 32728},
		{"2 pages, 16367", 16367 * 8192, 16367, 0, 8192, 0},
		{"2 pages, 16368", 16368 * 8192, 16368, 0, 8192, 32729},
		// Not whole clusters.
		{"zero", 0, 64, 0, geoCS, 0},
		{"no whole cluster", geoMiB + 4096, 64, 0, geoCS, 0},
	} {
		got, err := MdLenFor(tc.mdSize, tc.total, tc.reserve, tc.cluster,
			geoPage)
		switch {
		case tc.wantLen == 0 && err == nil:
			t.Errorf("%s: MdLenFor = %d, want a refusal", tc.name, got)
		case tc.wantLen != 0 && (err != nil || got != tc.wantLen):
			t.Errorf("%s: MdLenFor = %d, %v; want %d", tc.name, got, err,
				tc.wantLen)
		}
	}
}

func TestReportedMaxGrowableSize(t *testing.T) {
	// One mask page: (4096 − 5) × 8 clusters.
	for _, tc := range []struct{ mdSize, total, reserve, want uint64 }{
		{8 * geoMiB, 264, 1032, 32728 * geoMiB},
		{8 * geoMiB, 10240, 1 << 20, (33*4096 - 5) * 8 * geoMiB},
	} {
		got, err := ReportedMaxGrowableSize(
			tc.mdSize, tc.total, tc.reserve, geoCS, geoPage)
		if err != nil || got != tc.want {
			t.Errorf("ReportedMaxGrowableSize(%d, %d, %d) = %d, %v; want %d",
				tc.mdSize, tc.total, tc.reserve, got, err, tc.want)
		}
	}
}

// laneSizes is the lab's NewSliceSizes call: data groups of dataSize, at
// most groups of them, at ratio, one at creation, lane cluster and region.
func laneSizes(t *testing.T, dataSize, groups, ratio uint64) *SliceSizes {
	t.Helper()
	z, err := NewSliceSizes(dataSize, groups, ratio, 1, geoCS, geoRS, geoPage)
	if err != nil {
		t.Fatalf("NewSliceSizes(%d, %d, %d): %v", dataSize, groups, ratio,
			err)
	}
	return z
}

func TestSliceSizesAtTheLaneDefaults(t *testing.T) {
	z := laneSizes(t, 256*geoMiB, 4, DefaultMdRatio)
	checks := []struct {
		name      string
		got, want uint64
	}{
		{"ratio", z.Ratio, 10},
		{"alignment", z.Alignment, 8 * geoMiB},
		{"md_size", z.MdSize, 8 * geoMiB},
		{"max_growable_size", z.MaxGrowableSize, 1032 * geoMiB},
		{"max_growable_size in bytes", z.MaxGrowableSize, 1082130432},
		{"reserve clusters", z.ReserveClusters, 1032},
		{"creation clusters", z.CreationClusters, 264},
		// ceil(10 × 1032 / 100); the 8 MiB alignment holds 2044 pages,
		// more than wanted.
		{"md pages wanted", z.MdPagesWanted, 104},
		{"md_len", z.MdLen, 2044},
		{"md_start", z.MdStart, 4},
		{"reported max_growable_size", z.ReportedMaxGrowableSize,
			34317795328},
		{"md side", z.MdSideSize, 9 * geoMiB},
		{"data side", z.DataSideSize, 257 * geoMiB},
		{"md regions", z.MdRegions, 1},
		{"data regions", z.DataRegions, 32},
		{"total data clusters at 1", z.TotalDataClusters(1), 256},
		{"total data clusters at 2", z.TotalDataClusters(2), 512},
		{"store size at 1", z.StoreSize(1), 264 * geoMiB},
		{"md clusters", z.MdClusters(), 8},
		{"side sizes at 1", z.SideSizes(1), 266 * geoMiB},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	wantMembers := [][2]uint64{
		{0, 8 * geoMiB}, {8 * geoMiB, 256 * geoMiB},
		{264 * geoMiB, 256 * geoMiB},
	}
	if got := z.MemberOffsets(2); !slices.Equal(got, wantMembers) {
		t.Errorf("MemberOffsets(2) = %v, want %v", got, wantMembers)
	}
	if !z.MayGrow(3) || z.MayGrow(4) {
		t.Errorf("MayGrow(3) = %v, MayGrow(4) = %v; want true, false",
			z.MayGrow(3), z.MayGrow(4))
	}
	// At ratio 100 the store is the same: only the pages wanted differ.
	z100 := laneSizes(t, 256*geoMiB, 4, 100)
	if z100.MdPagesWanted != 1032 {
		t.Errorf("ratio 100: md pages wanted %d, want 1032",
			z100.MdPagesWanted)
	}
	same := *z
	same.Ratio, same.MdPagesWanted = 100, 1032
	if *z100 != same {
		t.Errorf("ratio 100: %+v, want %+v", *z100, same)
	}
}

func TestDefaultMdRatio(t *testing.T) {
	if DefaultMdRatio != 10 {
		t.Fatalf("DefaultMdRatio = %d, the lab's ratio is 10",
			DefaultMdRatio)
	}
	if laneSizes(t, geoGiB, 4, DefaultMdRatio).Ratio != 10 {
		t.Error("NewSliceSizes did not keep the default ratio")
	}
}

// TestMdPagesByRatio: md_len (total_md_pages) and md_size at 4 data groups,
// the table of the sizes' rules; the area fills md_size, so md_len =
// md_size / 4096 − md_start, and md_start is the super block and the three
// masks: 1 + 2 f(md_len) + max(f(md_len), f(C0), f(R)).
func TestMdPagesByRatio(t *testing.T) {
	f := func(maskBits uint64) uint64 {
		return (5 + (maskBits+7)/8 + 4095) / 4096
	}
	type want struct{ mdMiB, mdLen, mdStart uint64 }
	table := []struct {
		data    uint64
		byRatio map[uint64]want
	}{
		{256 * geoMiB, map[uint64]want{
			100: {8, 2044, 4}, 25: {8, 2044, 4}, 10: {8, 2044, 4}}},
		{geoGiB, map[uint64]want{
			100: {24, 6140, 4}, 25: {8, 2044, 4}, 10: {8, 2044, 4}}},
		{2 * geoGiB, map[uint64]want{
			100: {40, 10236, 4}, 25: {16, 4092, 4}, 10: {8, 2044, 4}}},
		{128 * geoGiB, map[uint64]want{
			100: {2064, 528332, 52}, 25: {520, 133092, 28},
			10: {208, 53226, 22}}},
	}
	for _, row := range table {
		for ratio, w := range row.byRatio {
			z := laneSizes(t, row.data, 4, ratio)
			got := want{z.MdSize / geoMiB, z.MdLen, z.MdStart}
			if got != w {
				t.Errorf("data %d MiB, ratio %d: %+v, want %+v",
					row.data/geoMiB, ratio, got, w)
			}
			if w.mdLen+w.mdStart != w.mdMiB*geoMiB/4096 {
				t.Errorf("data %d MiB, ratio %d: md_len + md_start is not "+
					"md_size in pages", row.data/geoMiB, ratio)
			}
			c0 := w.mdMiB + row.data/geoMiB
			r := w.mdMiB + 4*row.data/geoMiB
			if w.mdStart != 1+2*f(w.mdLen)+max(f(w.mdLen), f(c0), f(r)) {
				t.Errorf("data %d MiB, ratio %d: md_start %d is not the "+
					"super block and masks", row.data/geoMiB, ratio,
					w.mdStart)
			}
			if w.mdLen < (ratio*z.ReserveClusters+99)/100 {
				t.Errorf("data %d MiB, ratio %d: md_len %d below the "+
					"ratio's", row.data/geoMiB, ratio, w.mdLen)
			}
		}
	}
	if z := laneSizes(t, geoGiB, 4, DefaultMdRatio); z.MdLen != 2044 {
		t.Errorf("1 GiB data groups at the default ratio: md_len %d, "+
			"want 2044", z.MdLen)
	}
}

func TestMdSizeIsTheLeastFixedPoint(t *testing.T) {
	a := 8 * geoMiB
	for _, tc := range []struct{ dataMiB, groups, ratio uint64 }{
		{64, 4, 100}, {256, 4, 100}, {256, 64, 100}, {1024, 4, 100},
		{1024, 1024, 100}, {256, 4, 10}, {256, 4, 25}, {8, 1, 100},
		{2048, 32, 400}, {1024, 4, 10}, {2048, 4, 10}, {131072, 4, 10},
	} {
		d := tc.dataMiB * geoMiB
		md, err := MdSizeFor(d, tc.groups, tc.ratio, 1, geoCS, geoRS, geoPage)
		if err != nil {
			t.Fatalf("%+v: MdSizeFor: %v", tc, err)
		}
		if md%a != 0 {
			t.Errorf("%+v: md_size %d is no multiple of %d", tc, md, a)
		}
		need := func(m uint64) uint64 {
			r := (m + tc.groups*d + geoMiB - 1) / geoMiB
			want := (tc.ratio*r + 99) / 100
			return roundUp(MdAreaPages(want, (m+d)/geoMiB, r, geoPage)*4096,
				a)
		}
		if need(md) > md {
			t.Errorf("%+v: md_size %d does not hold its need %d", tc, md,
				need(md))
		}
		if md > a && need(md-a) <= md-a {
			t.Errorf("%+v: md_size %d is not the least: %d holds", tc, md,
				md-a)
		}
		z := laneSizes(t, d, tc.groups, tc.ratio)
		if z.MdLen < z.MdPagesWanted {
			t.Errorf("%+v: md_len %d below the %d wanted", tc, z.MdLen,
				z.MdPagesWanted)
		}
		if z.ReportedMaxGrowableSize < z.MaxGrowableSize {
			t.Errorf("%+v: reported max_growable_size %d below %d", tc,
				z.ReportedMaxGrowableSize, z.MaxGrowableSize)
		}
		if z.MdSideSize%geoMiB != 0 || z.DataSideSize%geoMiB != 0 {
			t.Errorf("%+v: sides %d, %d are no whole MiB", tc, z.MdSideSize,
				z.DataSideSize)
		}
	}
}

func TestSliceSizesRefusals(t *testing.T) {
	for _, d := range []uint64{0, 4 * geoMiB, 12 * geoMiB} {
		if _, err := NewSliceSizes(d, 4, 10, 1, geoCS, geoRS,
			geoPage); err == nil {
			t.Errorf("NewSliceSizes(%d) accepted", d)
		}
	}
	if _, err := MdSizeFor(256*geoMiB, 4, 10, 5, geoCS, geoRS,
		geoPage); err == nil {
		t.Error("five initial data groups of four were accepted")
	}
	if _, err := MdSizeFor(256*geoMiB, 4, 0, 1, geoCS, geoRS,
		geoPage); err == nil {
		t.Error("ratio 0 was accepted")
	}
	if _, err := MdSizeFor(256*geoMiB, 4, 10, 0, geoCS, geoRS,
		geoPage); err == nil {
		t.Error("zero initial data groups were accepted")
	}
	// A store above the clusters it counts: 255 data groups of 2^45 bytes
	// are 255 × 2^25 clusters of 1 MiB, above the store's count before the
	// metadata region is added; 255 data groups of 16843008 MiB are
	// 4294967040 clusters, within it, and the metadata region takes the
	// store above it.
	for _, tc := range []struct {
		dataSize  uint64
		groupsFit bool
	}{{1 << 45, false}, {16843008 * geoMiB, true}} {
		groups := CheckStoreClusters(255*tc.dataSize, geoCS)
		if (groups == nil) != tc.groupsFit {
			t.Errorf("255 data groups of %d bytes alone: %v, want fit %v",
				tc.dataSize, groups, tc.groupsFit)
		}
		z, err := NewSliceSizes(tc.dataSize, 255, 10, 1, geoCS, geoRS,
			geoPage)
		if err == nil {
			t.Errorf("255 data groups of %d bytes were accepted: "+
				"max_growable_size %d", tc.dataSize, z.MaxGrowableSize)
		} else if !strings.Contains(err.Error(),
			"store's limit of 4294967295") {
			t.Errorf("255 data groups of %d bytes: %v does not name the "+
				"store's limit", tc.dataSize, err)
		}
	}
	// No product wraps for a shape that is accepted: 127 data groups of
	// 8 MiB and the 8 MiB metadata region are 1024 clusters, which times a
	// ratio of 2^54 is 2^64.
	if z, err := NewSliceSizes(8*geoMiB, 127, 1<<54, 1, geoCS, geoRS,
		geoPage); err == nil {
		t.Errorf("a ratio of 2^54 over 1024 clusters was accepted: %d "+
			"metadata pages wanted", z.MdPagesWanted)
	}
}

// TestStoreClustersLimit: a store counts its clusters in 32 bits, so a
// max_growable_size of 4294967295 clusters passes and one byte more, a
// cluster more once rounded up, is refused with the limit in the text.
func TestStoreClustersLimit(t *testing.T) {
	if MaxStoreClusters != 4294967295 {
		t.Fatalf("MaxStoreClusters = %d, want the store's 4294967295",
			uint64(MaxStoreClusters))
	}
	for _, cluster := range []uint64{geoMiB, 64 * geoMiB} {
		top := MaxStoreClusters * cluster
		for _, size := range []uint64{cluster, top - 1, top} {
			if err := CheckStoreClusters(size, cluster); err != nil {
				t.Errorf("CheckStoreClusters(%d, %d): %v", size, cluster, err)
			}
		}
		for _, size := range []uint64{top + 1, top + cluster} {
			err := CheckStoreClusters(size, cluster)
			if err == nil {
				t.Errorf("CheckStoreClusters(%d, %d) accepted", size, cluster)
				continue
			}
			if !strings.Contains(err.Error(), "store's limit of 4294967295") {
				t.Errorf("CheckStoreClusters(%d, %d): %v does not name the "+
					"limit", size, cluster, err)
			}
		}
	}
	if CheckStoreClusters(geoMiB, 0) == nil {
		t.Error("a zero cluster size was accepted")
	}
}

func TestMembersAndVolumes(t *testing.T) {
	a := Alignment(geoCS, geoRS)
	if a != 8*geoMiB {
		t.Fatalf("Alignment(1 MiB, 8 MiB) = %d, want 8 MiB", a)
	}
	if err := CheckMember(16*geoMiB, a); err != nil {
		t.Errorf("CheckMember(16 MiB): %v", err)
	}
	for _, bad := range []uint64{0, geoMiB, 12 * geoMiB} {
		if CheckMember(bad, a) == nil {
			t.Errorf("CheckMember(%d) accepted", bad)
		}
	}
	// One slice: a whole number of clusters; several: of sliceCnt ×
	// max(unit, cluster).
	for _, tc := range []struct {
		sliceCnt      uint32
		unit, cluster uint64
		want          uint64
	}{
		{1, geoMiB, geoMiB, geoMiB},
		{1, geoMiB, 4 * geoMiB, 4 * geoMiB},
		{4, geoMiB, geoMiB, 4 * geoMiB},
		{8, 512 * geoKiB, geoMiB, 8 * geoMiB},
		{2, 1 * geoMiB, 4 * geoMiB, 8 * geoMiB},
		{32, 128 * geoKiB, geoMiB, 32 * geoMiB},
	} {
		if got := VolumeQuantum(tc.sliceCnt, tc.unit, tc.cluster); got !=
			tc.want {
			t.Errorf("VolumeQuantum(%d, %d, %d) = %d, want %d", tc.sliceCnt,
				tc.unit, tc.cluster, got, tc.want)
		}
	}
	if err := CheckVolumeSize(geoGiB, 1, geoMiB, geoMiB); err != nil {
		t.Errorf("CheckVolumeSize(1 GiB): %v", err)
	}
	for _, bad := range []uint64{0, geoGiB + 4096} {
		if CheckVolumeSize(bad, 1, geoMiB, geoMiB) == nil {
			t.Errorf("CheckVolumeSize(%d) accepted", bad)
		}
	}
	if CheckVolumeSize(5*geoMiB, 4, geoMiB, geoMiB) == nil {
		t.Error("5 MiB over 4 slices accepted")
	}
}

func TestLegOffsetOfCluster(t *testing.T) {
	z := laneSizes(t, 256*geoMiB, 4, 10)
	for _, tc := range []struct {
		name                  string
		cluster, offset, size uint64
		dataOffset, want      uint64
	}{
		// Store cluster 8 is the first of the first data group (the member
		// at md_size): mirror byte 0, leg byte 1 MiB.
		{"first data cluster", 8, z.MdSize, z.DataSize, z.DataDataOffset,
			geoMiB},
		{"second data cluster", 9, z.MdSize, z.DataSize, z.DataDataOffset,
			2 * geoMiB},
		// Cluster 3 is in the metadata mirror.
		{"metadata cluster", 3, 0, z.MdSize, z.MdDataOffset, 4 * geoMiB},
	} {
		got, err := LegOffsetOfCluster(tc.cluster, tc.offset, tc.size,
			tc.dataOffset, geoCS)
		if err != nil || got != tc.want {
			t.Errorf("%s: %d, %v; want %d", tc.name, got, err, tc.want)
		}
	}
	for _, cluster := range []uint64{3, 264} {
		if _, err := LegOffsetOfCluster(cluster, z.MdSize, z.DataSize,
			z.DataDataOffset, geoCS); err == nil {
			t.Errorf("cluster %d outside the first data member accepted",
				cluster)
		}
	}
	if got := StoreClusterOf(8*geoMiB+5, geoCS); got != 8 {
		t.Errorf("StoreClusterOf(8 MiB + 5) = %d, want 8", got)
	}
}

// TestDnTotalExtCnt: a DN holds floor(disk / extent) − 1 extents, its
// store's metadata taking the first, and none below two extents.
func TestDnTotalExtCnt(t *testing.T) {
	for _, tc := range []struct{ disk, extent, want uint64 }{
		{100 * geoGiB, geoGiB, 99},
		{100*geoGiB + geoGiB - 1, geoGiB, 99},
		{2 * geoGiB, geoGiB, 1},
		{2*geoGiB - 1, geoGiB, 0},
		{geoGiB, geoGiB, 0},
		{0, geoGiB, 0},
		{geoGiB, 64 * geoMiB, 15},
		{geoGiB, 0, 0},
	} {
		if got := DnTotalExtCnt(tc.disk, tc.extent); got != tc.want {
			t.Errorf("DnTotalExtCnt(%d, %d) = %d, want %d", tc.disk,
				tc.extent, got, tc.want)
		}
	}
}

// TestDataGroupSize: the largest multiple of the alignment that fits a side
// of k extents after the mirror's data offset, the offset taken for the
// whole side's region count. The values are the lab's sizes rules applied
// to whole extents.
func TestDataGroupSize(t *testing.T) {
	for _, tc := range []struct {
		k, extent, region, cluster, want uint64
	}{
		{1, geoGiB, geoRS, geoCS, 1016 * geoMiB},
		{1, 64 * geoMiB, geoRS, geoCS, 56 * geoMiB},
		{4, geoGiB, geoRS, geoCS, 4088 * geoMiB},
		{2, 64 * geoMiB, 64 * geoMiB, 32 * geoMiB, 64 * geoMiB},
		{3, 256 * geoMiB, 16 * geoMiB, 4 * geoMiB, 752 * geoMiB},
		// Past 1612800 regions the data offset is 2 MiB.
		{12601, geoGiB, geoRS, geoCS, 12903416 * geoMiB},
	} {
		got, err := DataGroupSize(tc.k, tc.extent, tc.region, tc.cluster)
		if err != nil || got != tc.want {
			t.Errorf("DataGroupSize(%d, %d, %d, %d) = %d, %v; want %d",
				tc.k, tc.extent, tc.region, tc.cluster, got, err, tc.want)
		}
		// The mirror takes exactly that size on such a side.
		if _, _, size, err := MirrorLayout(tc.k*tc.extent, tc.region,
			got); err != nil || size != got {
			t.Errorf("DataGroupSize(%d, %d): the mirror does not take %d: "+
				"%v", tc.k, tc.extent, got, err)
		}
	}
	for _, tc := range []struct{ k, extent, region, cluster uint64 }{
		{0, geoGiB, geoRS, geoCS},
		{1, 0, geoRS, geoCS},
		{1, geoGiB, 0, geoCS},
		{1, geoGiB, geoRS, 0},
		// One 64 MiB extent holds no 64 MiB-aligned data after its offset.
		{1, 64 * geoMiB, 64 * geoMiB, 32 * geoMiB},
		{^uint64(0), geoGiB, geoRS, geoCS},
	} {
		if got, err := DataGroupSize(tc.k, tc.extent, tc.region,
			tc.cluster); err == nil {
			t.Errorf("DataGroupSize(%d, %d, %d, %d) = %d, want a refusal",
				tc.k, tc.extent, tc.region, tc.cluster, got)
		}
	}
}

func TestMdGroupExtCnt(t *testing.T) {
	for _, tc := range []struct{ md, extent, want uint64 }{
		{8 * geoMiB, geoGiB, 1},
		{208 * geoMiB, 64 * geoMiB, 4},
		{1016 * geoMiB, geoGiB, 1},
		{1024 * geoMiB, geoGiB, 2},
	} {
		got, err := MdGroupExtCnt(tc.md, tc.extent, geoRS)
		if err != nil || got != tc.want {
			t.Errorf("MdGroupExtCnt(%d, %d) = %d, %v; want %d", tc.md,
				tc.extent, got, err, tc.want)
		}
	}
	if _, err := MdGroupExtCnt(12*geoMiB, geoGiB, geoRS); err == nil {
		t.Error("an md_size of no whole number of regions was accepted")
	}
	if _, err := MdGroupExtCnt(8*geoMiB, 0, geoRS); err == nil {
		t.Error("a zero extent was accepted")
	}
}

// SliceDataNeed sums each thin device's share of a slice, rounded up to
// whole clusters, and each snapshot volume's share once more, rounded alike;
// it saturates; no slice or no cluster size needs nothing.
func TestSliceDataNeed(t *testing.T) {
	const mib = uint64(1) << 20
	for _, c := range []struct {
		name    string
		sizes   []uint64
		snaps   []uint64
		slices  uint64
		cluster uint64
		want    uint64
	}{
		{"one volume, one slice", []uint64{64 * mib}, nil, 1, mib, 64 * mib},
		{"two volumes over four slices", []uint64{64 * mib, 128 * mib}, nil,
			4, mib, 16*mib + 32*mib},
		{"a share rounded up to a cluster", []uint64{3 * mib}, nil, 2, mib,
			2 * mib},
		{"a share rounded up twice", []uint64{5}, nil, 2, 4, 4},
		{"saturated", []uint64{math.MaxUint64, math.MaxUint64}, nil, 1, mib,
			math.MaxUint64},
		{"no volume", nil, nil, 1, mib, 0},
		{"no slice", []uint64{64 * mib}, nil, 0, mib, 0},
		{"no cluster size", []uint64{64 * mib}, nil, 1, 0, 0},
		{"an origin and its snapshot over four slices",
			[]uint64{64 * mib, 64 * mib}, []uint64{64 * mib}, 4, mib,
			3 * 16 * mib},
		{"a snapshot's share rounded up as a volume's",
			[]uint64{3 * mib, 3 * mib}, []uint64{3 * mib}, 2, mib, 3 * 2 * mib},
		{"a snapshot's share rounded up twice", []uint64{5, 5}, []uint64{5},
			2, 4, 3 * 4},
		{"saturated by a snapshot", []uint64{math.MaxUint64 / 2},
			[]uint64{math.MaxUint64 / 2, math.MaxUint64 / 2}, 1, 1,
			math.MaxUint64},
		{"a snapshot of no slice", []uint64{64 * mib}, []uint64{64 * mib},
			0, mib, 0},
		{"a snapshot of no cluster size", []uint64{64 * mib},
			[]uint64{64 * mib}, 1, 0, 0},
	} {
		got := SliceDataNeed(c.sizes, c.snaps, c.slices, c.cluster)
		if got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// GrowUncounted holds while the store's data space is no more than the
// groups but the newest; under two groups it never holds.
func TestGrowUncounted(t *testing.T) {
	const mib = uint64(1) << 20
	for _, c := range []struct {
		name  string
		sizes []uint64
		store uint64
		want  bool
	}{
		{"no group", nil, 0, false},
		{"one group, empty store", []uint64{64 * mib}, 0, false},
		{"two groups, the store spans one", []uint64{64 * mib, 64 * mib},
			64 * mib, true},
		{"two groups, the store a little less", []uint64{64 * mib, 64 * mib},
			63 * mib, true},
		{"two groups, the store spans both", []uint64{64 * mib, 64 * mib},
			128 * mib, false},
		{"three groups, the store spans two and more", []uint64{mib, mib, mib},
			2*mib + 1, false},
		{"saturated sum", []uint64{math.MaxUint64, 1, 1}, math.MaxUint64, true},
	} {
		if got := GrowUncounted(c.sizes, c.store); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}
}
