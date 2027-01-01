package common

import (
	"fmt"
	"math"
	"math/bits"
)

// The sizes that must agree across the stack: a mirror's on-leg layout, a
// slice store's metadata region, the groups a pool is built from, and a disk
// node's capacity (architecture.md, Storage pools). Every function here is
// pure and every size is in bytes unless its name says otherwise.
//
//   - A mirror of data size D keeps its superblocks and saved maps ahead of
//     its data: the data offset for n regions of the mirror is
//     roundup(8192 + 4096 × (5 × ceil(n / 32256) + 1), 1 MiB) (the mirror's
//     dnv_data_offset_for, dataplane/mirror/design/DESIGN.md). A leg is a
//     side of the group, and holds the data offset plus D.
//   - Every member of a slice's concat, hence every mirror's data size, is a
//     multiple of the alignment A = lcm(store cluster, mirror region), so it
//     is a whole number of clusters and of regions.
//   - The store on a slice's concat keeps its metadata region exactly on
//     concat member 0, the metadata group's mirror: the store is created
//     with md_size = that member's size. For md_len = L metadata pages the
//     store lays out T(L) = 1 + f(L) + max(f(L), f(C0), f(R)) + f(L) + L
//     pages, with f(n) = ceil((5 + ceil(n / 8)) / page) (the super block, the
//     used-page mask, the used-cluster mask with its growth room, the
//     used-blobid mask, the metadata pages; C0 is the store's clusters at
//     creation, R its growth reserve in clusters), and takes the largest L
//     whose area fits in md_size.
//   - md_size follows from the metadata ratio: L = ceil(ratio × R / 100) with
//     R = max_growable_size / cluster and max_growable_size = md_size +
//     max_data_groups × D; md_size = roundup(T(L) × page, A), iterated from
//     md_size = A until stable (MdSizeFor).
//   - A data group of k extents has a side of k × extent bytes and the
//     largest data size, a multiple of A, that fits after the data offset
//     (DataGroupSize). The metadata group's data size is md_size and its side
//     the smallest whole number of extents that holds the data offset plus
//     md_size (MdGroupExtCnt).
//   - A disk node holds floor(disk / extent) − 1 extents: its store keeps its
//     own metadata in the first extent (DnTotalExtCnt).

// The mirror's on-leg format.
const (
	// mirrorMapAreaOffset is the leg offset of the saved-map area, after the
	// two superblocks.
	mirrorMapAreaOffset = 8192
	// mirrorMapBitsPerBlock is the regions one map block covers:
	// (4096 − 64) × 8.
	mirrorMapBitsPerBlock = 32256
	// mirrorMapCount is the saved maps: one per slot and the unverified one.
	mirrorMapCount = 5
	// mirrorDataAlign is what the data offset is rounded up to.
	mirrorDataAlign = 1 << 20
	// mirrorMaxRegions is the most regions the format addresses.
	mirrorMaxRegions = math.MaxUint32 * mirrorMapBitsPerBlock
)

// mdMaskHeader is the header of each of the store's three masks, in bytes.
const mdMaskHeader = 5

// mdSizeRounds bounds MdSizeFor's iteration; it settles in a few rounds,
// each growing md_size by less than the one before.
const mdSizeRounds = 64

// MaxStoreClusters is the most clusters a store counts: spdk_lvs_init, the
// fork's store create, refuses a max_growable_size of more than UINT32_MAX
// clusters with -EINVAL, its cluster counts being 32-bit.
const MaxStoreClusters = math.MaxUint32

// CheckStoreClusters refuses a max_growable_size whose clusters of
// clusterSize bytes, rounded up, are more than MaxStoreClusters, as the
// store's create refuses it; it is the one statement of that limit. A zero
// clusterSize is refused too.
func CheckStoreClusters(maxGrowableSize uint64, clusterSize uint64) error {
	if clusterSize == 0 {
		return fmt.Errorf("store cluster size is zero")
	}
	clusters := ceilDiv(maxGrowableSize, clusterSize)
	if clusters > MaxStoreClusters {
		return fmt.Errorf("max_growable_size %d is %d clusters of %d bytes, "+
			"above the store's limit of %d", maxGrowableSize, clusters,
			clusterSize, uint64(MaxStoreClusters))
	}
	return nil
}

// ceilDiv is ceil(a / b) on unsigned integers; b is never 0 at a call site.
func ceilDiv(a uint64, b uint64) uint64 {
	return a/b + min(a%b, 1)
}

// roundUp is a rounded up to a multiple of b; b is never 0 at a call site.
func roundUp(a uint64, b uint64) uint64 {
	return ceilDiv(a, b) * b
}

// gcd is the greatest common divisor of a and b.
func gcd(a uint64, b uint64) uint64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// mulSat is a times b, or math.MaxUint64 when the product is past uint64.
func mulSat(a uint64, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return math.MaxUint64
	}
	return lo
}

// Alignment is A = lcm(clusterSize, regionSize): every concat member, and so
// every mirror's data size, is a multiple of it. A zero size gives zero.
func Alignment(clusterSize uint64, regionSize uint64) uint64 {
	if clusterSize == 0 || regionSize == 0 {
		return 0
	}
	return mulSat(clusterSize/gcd(clusterSize, regionSize), regionSize)
}

// MirrorMapAreaBlocks is the blocks of a mirror's saved-map area for
// regionCnt regions: 5 × ceil(n / 32256) + 1.
func MirrorMapAreaBlocks(regionCnt uint64) uint64 {
	return mirrorMapCount*ceilDiv(regionCnt, mirrorMapBitsPerBlock) + 1
}

// MirrorDataOffset is the leg offset of a mirror's data for regionCnt
// regions: the saved-map area's end rounded up to 1 MiB.
func MirrorDataOffset(regionCnt uint64) uint64 {
	end := mirrorMapAreaOffset + BlockSize*MirrorMapAreaBlocks(regionCnt)
	return roundUp(end, mirrorDataAlign)
}

// MirrorRegionCount is the regions of a mirror of dataSize bytes, which must
// be a positive whole number of regions within the format.
func MirrorRegionCount(dataSize uint64, regionSize uint64) (uint64, error) {
	if regionSize == 0 || dataSize == 0 || dataSize%regionSize != 0 {
		return 0, fmt.Errorf(
			"mirror data size %d is not a positive multiple of the region %d",
			dataSize, regionSize)
	}
	n := dataSize / regionSize
	if n > mirrorMaxRegions {
		return 0, fmt.Errorf("mirror of %d regions is beyond the format", n)
	}
	return n, nil
}

// MirrorSideSize is the leg a mirror of dataSize bytes needs: its data offset
// plus dataSize.
func MirrorSideSize(dataSize uint64, regionSize uint64) (uint64, error) {
	n, err := MirrorRegionCount(dataSize, regionSize)
	if err != nil {
		return 0, err
	}
	off := MirrorDataOffset(n)
	if dataSize > math.MaxUint64-off {
		return 0, fmt.Errorf("mirror side of %d bytes of data overflows",
			dataSize)
	}
	return off + dataSize, nil
}

// MirrorLayout is what the mirror computes for legs of legSize bytes: its
// region count, data offset and data size. wantDataSize 0 takes the largest
// whole number of regions that fits; otherwise it must be a whole number of
// regions and fit. An error stands for the mirror's refusal: no fit
// (-ENOSPC) or not a whole number of regions (-EINVAL).
func MirrorLayout(
	legSize uint64,
	regionSize uint64,
	wantDataSize uint64,
) (regions uint64, offset uint64, dataSize uint64, err error) {
	if regionSize == 0 || regionSize%BlockSize != 0 {
		return 0, 0, 0, fmt.Errorf(
			"region size %d is not a multiple of %d", regionSize,
			BlockSize)
	}
	fits := func(n uint64) bool {
		off := MirrorDataOffset(n)
		return off <= legSize && n <= (legSize-off)/regionSize
	}
	var n uint64
	if wantDataSize != 0 {
		n, err = MirrorRegionCount(wantDataSize, regionSize)
		if err != nil {
			return 0, 0, 0, err
		}
		if !fits(n) {
			return 0, 0, 0, fmt.Errorf(
				"%d bytes of data do not fit legs of %d bytes",
				wantDataSize, legSize)
		}
	} else {
		hi := min(legSize/regionSize, uint64(mirrorMaxRegions))
		if hi == 0 || !fits(1) {
			return 0, 0, 0, fmt.Errorf("no region fits legs of %d bytes",
				legSize)
		}
		lo := uint64(1)
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			if fits(mid) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		n = lo
	}
	return n, MirrorDataOffset(n), n * regionSize, nil
}

// MdMaskPages is f(n): the pages of a store mask of n bits, its header and
// its bits.
func MdMaskPages(maskBits uint64, page uint64) uint64 {
	return ceilDiv(mdMaskHeader+ceilDiv(maskBits, 8), page)
}

// MdAreaPages is T(L): the metadata area in pages a store lays out for
// mdLen metadata pages, totalClusters clusters at creation and a growth
// reserve of reserveClusters clusters.
func MdAreaPages(
	mdLen uint64,
	totalClusters uint64,
	reserveClusters uint64,
	page uint64,
) uint64 {
	lenMask := MdMaskPages(mdLen, page)
	room := max(lenMask, MdMaskPages(totalClusters, page),
		MdMaskPages(reserveClusters, page))
	return 1 + lenMask + room + lenMask + mdLen
}

// MdLenFor is the md_len, the store's total_md_pages, that a store created
// with mdSize bytes of metadata region gets: the largest L whose area fits in
// mdSize, which must also end in mdSize's last cluster. An error stands for
// the store's refusal of mdSize (-EINVAL).
func MdLenFor(
	mdSize uint64,
	totalClusters uint64,
	reserveClusters uint64,
	clusterSize uint64,
	page uint64,
) (uint64, error) {
	if clusterSize == 0 || page == 0 || mdSize == 0 ||
		mdSize%clusterSize != 0 {
		return 0, fmt.Errorf(
			"md_size %d is not a positive multiple of the cluster %d",
			mdSize, clusterSize)
	}
	mdClusters := mdSize / clusterSize
	ppc := clusterSize / page
	limit := min(mulSat(mdClusters, ppc), math.MaxUint32)
	lo, hi := uint64(0), limit
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if MdAreaPages(mid, totalClusters, reserveClusters, page) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo == 0 {
		return 0, fmt.Errorf("md_size %d holds no metadata page", mdSize)
	}
	area := MdAreaPages(lo, totalClusters, reserveClusters, page)
	if ppc == 0 || ceilDiv(area, ppc) != mdClusters {
		return 0, fmt.Errorf(
			"md_size %d: the metadata area ends before its last cluster",
			mdSize)
	}
	return lo, nil
}

// MdStartFor is the first metadata page, md_start, of a store created with
// mdSize bytes of metadata region.
func MdStartFor(
	mdSize uint64,
	totalClusters uint64,
	reserveClusters uint64,
	clusterSize uint64,
	page uint64,
) (uint64, error) {
	mdLen, err := MdLenFor(
		mdSize, totalClusters, reserveClusters, clusterSize, page)
	if err != nil {
		return 0, err
	}
	return MdAreaPages(mdLen, totalClusters, reserveClusters, page) - mdLen,
		nil
}

// ReportedMaxGrowableSize is what a store created with mdSize reports as its
// max_growable_size: the room of the used-cluster mask reserved at creation,
// (mask pages × page − 5) × 8 clusters.
func ReportedMaxGrowableSize(
	mdSize uint64,
	totalClusters uint64,
	reserveClusters uint64,
	clusterSize uint64,
	page uint64,
) (uint64, error) {
	mdLen, err := MdLenFor(
		mdSize, totalClusters, reserveClusters, clusterSize, page)
	if err != nil {
		return 0, err
	}
	room := max(MdMaskPages(mdLen, page), MdMaskPages(totalClusters, page),
		MdMaskPages(reserveClusters, page))
	clusters := min((room*page-mdMaskHeader)*8, math.MaxUint32)
	return mulSat(clusters, clusterSize), nil
}

// MdSizeFor is the md_size of a slice whose data groups are dataSize bytes
// each, from initialDataGroups at creation up to maxDataGroups: the
// metadata ratio applied to the largest store, the masks added, rounded up
// to the alignment, and iterated from the alignment until stable.
func MdSizeFor(
	dataSize uint64,
	maxDataGroups uint64,
	ratio uint64,
	initialDataGroups uint64,
	clusterSize uint64,
	regionSize uint64,
	page uint64,
) (uint64, error) {
	a := Alignment(clusterSize, regionSize)
	if a == 0 || page == 0 {
		return 0, fmt.Errorf("cluster %d, region %d or page %d is zero",
			clusterSize, regionSize, page)
	}
	if dataSize == 0 || dataSize%a != 0 {
		return 0, fmt.Errorf("data size %d is not a positive multiple of %d",
			dataSize, a)
	}
	if initialDataGroups < 1 || initialDataGroups > maxDataGroups {
		return 0, fmt.Errorf("initial data groups %d outside 1..%d",
			initialDataGroups, maxDataGroups)
	}
	if ratio == 0 {
		return 0, fmt.Errorf("metadata ratio must be positive")
	}
	if mulSat(maxDataGroups, dataSize) > math.MaxUint64/2 {
		return 0, fmt.Errorf("%d data groups of %d bytes overflow",
			maxDataGroups, dataSize)
	}
	mdSize := a
	for range mdSizeRounds {
		reserve := ceilDiv(mdSize+maxDataGroups*dataSize, clusterSize)
		atCreation := (mdSize + initialDataGroups*dataSize) / clusterSize
		want := ceilDiv(mulSat(ratio, reserve), 100)
		area := mulSat(MdAreaPages(want, atCreation, reserve, page), page)
		if area > math.MaxUint64/4 {
			break
		}
		need := roundUp(area, a)
		if need <= mdSize {
			return mdSize, nil
		}
		if need > math.MaxUint64/4 {
			break
		}
		mdSize = need
	}
	return 0, fmt.Errorf("md_size did not settle")
}

// SliceSizes is every size of one slice, from the pool's parameters
// (NewSliceSizes): the sizes the stack agrees on, from the mirror's layout
// to the store's metadata region.
type SliceSizes struct {
	ClusterSize       uint64
	RegionSize        uint64
	Page              uint64
	Alignment         uint64
	DataSize          uint64
	MaxDataGroups     uint64
	Ratio             uint64
	InitialDataGroups uint64
	// MdSize is the metadata group's mirror's data size, concat member 0.
	MdSize uint64
	// MaxGrowableSize is what the store is created with: MdSize +
	// MaxDataGroups × DataSize.
	MaxGrowableSize uint64
	// ReserveClusters is MaxGrowableSize in clusters; CreationClusters the
	// store's clusters at creation.
	ReserveClusters  uint64
	CreationClusters uint64
	// MdPagesWanted is the ratio's L; MdLen the store's total_md_pages and
	// MdStart its first metadata page.
	MdPagesWanted uint64
	MdLen         uint64
	MdStart       uint64
	// ReportedMaxGrowableSize is what the store reports as its
	// max_growable_size.
	ReportedMaxGrowableSize uint64
	// MdRegions and DataRegions are the region counts of each mirror;
	// MdDataOffset and DataDataOffset their data offsets.
	MdRegions      uint64
	DataRegions    uint64
	MdDataOffset   uint64
	DataDataOffset uint64
	// MdSideSize and DataSideSize are the bytes each leg of a mirror needs.
	MdSideSize   uint64
	DataSideSize uint64
}

// NewSliceSizes computes every size of a slice whose data groups are
// dataSize bytes each, from initialDataGroups data groups at creation up to
// maxDataGroups, with ratio metadata pages per 100 clusters of the largest
// store. An error is a size the stack refuses, a store that would grow to
// more clusters than it counts among them (CheckStoreClusters): the data
// groups alone are checked first, so no sum below wraps, and the whole
// max_growable_size once the metadata region is added.
func NewSliceSizes(
	dataSize uint64,
	maxDataGroups uint64,
	ratio uint64,
	initialDataGroups uint64,
	clusterSize uint64,
	regionSize uint64,
	page uint64,
) (*SliceSizes, error) {
	if err := CheckStoreClusters(mulSat(maxDataGroups, dataSize),
		clusterSize); err != nil {
		return nil, err
	}
	mdSize, err := MdSizeFor(dataSize, maxDataGroups, ratio,
		initialDataGroups, clusterSize, regionSize, page)
	if err != nil {
		return nil, err
	}
	z := &SliceSizes{
		ClusterSize:       clusterSize,
		RegionSize:        regionSize,
		Page:              page,
		Alignment:         Alignment(clusterSize, regionSize),
		DataSize:          dataSize,
		MaxDataGroups:     maxDataGroups,
		Ratio:             ratio,
		InitialDataGroups: initialDataGroups,
		MdSize:            mdSize,
		MaxGrowableSize:   mdSize + maxDataGroups*dataSize,
	}
	z.ReserveClusters = ceilDiv(z.MaxGrowableSize, clusterSize)
	if err := CheckStoreClusters(z.MaxGrowableSize, clusterSize); err != nil {
		return nil, err
	}
	z.CreationClusters = z.StoreSize(initialDataGroups) / clusterSize
	z.MdPagesWanted = ceilDiv(mulSat(ratio, z.ReserveClusters), 100)
	if z.MdLen, err = MdLenFor(mdSize, z.CreationClusters, z.ReserveClusters,
		clusterSize, page); err != nil {
		return nil, err
	}
	if z.MdStart, err = MdStartFor(mdSize, z.CreationClusters,
		z.ReserveClusters, clusterSize, page); err != nil {
		return nil, err
	}
	if z.MdLen < z.MdPagesWanted {
		return nil, fmt.Errorf(
			"md_size %d gives %d metadata pages, below the %d wanted",
			mdSize, z.MdLen, z.MdPagesWanted)
	}
	if z.ReportedMaxGrowableSize, err = ReportedMaxGrowableSize(mdSize,
		z.CreationClusters, z.ReserveClusters, clusterSize, page); err != nil {
		return nil, err
	}
	if z.MdRegions, err = MirrorRegionCount(mdSize, regionSize); err != nil {
		return nil, err
	}
	if z.DataRegions, err = MirrorRegionCount(dataSize, regionSize); err != nil {
		return nil, err
	}
	z.MdDataOffset = MirrorDataOffset(z.MdRegions)
	z.DataDataOffset = MirrorDataOffset(z.DataRegions)
	if z.MdSideSize, err = MirrorSideSize(mdSize, regionSize); err != nil {
		return nil, err
	}
	if z.DataSideSize, err = MirrorSideSize(dataSize, regionSize); err != nil {
		return nil, err
	}
	return z, nil
}

// StoreSize is the concat's, the store bdev's, size with dataGroups data
// mirrors.
func (z *SliceSizes) StoreSize(dataGroups uint64) uint64 {
	return z.MdSize + dataGroups*z.DataSize
}

// TotalDataClusters is the store's total_data_clusters once it spans
// dataGroups data mirrors.
func (z *SliceSizes) TotalDataClusters(dataGroups uint64) uint64 {
	return dataGroups * z.DataSize / z.ClusterSize
}

// MdClusters is the clusters of the metadata region, which the store's used
// clusters always list.
func (z *SliceSizes) MdClusters() uint64 {
	return z.MdSize / z.ClusterSize
}

// MayGrow reports whether a slice of dataGroups data mirrors may take one
// more.
func (z *SliceSizes) MayGrow(dataGroups uint64) bool {
	return dataGroups+1 <= z.MaxDataGroups
}

// SideSizes is the bytes a slice of dataGroups data groups takes on each disk
// node that holds one leg of every group of it, a side of each.
func (z *SliceSizes) SideSizes(dataGroups uint64) uint64 {
	return z.MdSideSize + dataGroups*z.DataSideSize
}

// MemberOffsets is the (offset, size) of each member of the concat of
// dataGroups data mirrors: the metadata mirror, then the data mirrors.
func (z *SliceSizes) MemberOffsets(dataGroups uint64) [][2]uint64 {
	out := [][2]uint64{{0, z.MdSize}}
	for idx := range dataGroups {
		out = append(out, [2]uint64{z.MdSize + idx*z.DataSize, z.DataSize})
	}
	return out
}

// CheckMember refuses a concat member that is not a positive multiple of
// the alignment, as the concat refuses it.
func CheckMember(size uint64, align uint64) error {
	if align == 0 || size == 0 || size%align != 0 {
		return fmt.Errorf(
			"concat member of %d bytes is not a positive multiple of %d",
			size, align)
	}
	return nil
}

// VolumeQuantum is what a volume's size must be a whole number of
// (architecture.md, Common validation): sliceCnt × max(unit, clusterSize)
// over several slices, so that each slice's lvol is a whole number of stripe
// units and of clusters, and clusterSize over one slice, which has no
// stripe.
func VolumeQuantum(sliceCnt uint32, unit uint64, clusterSize uint64) uint64 {
	if sliceCnt <= 1 {
		return clusterSize
	}
	return mulSat(uint64(sliceCnt), max(unit, clusterSize))
}

// CheckVolumeSize refuses a volume size that is not a positive whole number
// of VolumeQuantum.
func CheckVolumeSize(
	size uint64,
	sliceCnt uint32,
	unit uint64,
	clusterSize uint64,
) error {
	q := VolumeQuantum(sliceCnt, unit, clusterSize)
	if q == 0 || size == 0 || size%q != 0 {
		return fmt.Errorf(
			"volume size %d over %d slices is not a positive whole number "+
				"of %d bytes", size, sliceCnt, q)
	}
	return nil
}

// StoreClusterOf is the store cluster that holds a concat byte offset.
func StoreClusterOf(concatOffset uint64, clusterSize uint64) uint64 {
	return concatOffset / clusterSize
}

// LegOffsetOfCluster is the leg byte offset of store cluster cluster in the
// mirror that is the concat member at memberOffset of memberSize bytes,
// dataOffset being that mirror's data offset. An error is a cluster outside
// the member.
func LegOffsetOfCluster(
	cluster uint64,
	memberOffset uint64,
	memberSize uint64,
	dataOffset uint64,
	clusterSize uint64,
) (uint64, error) {
	b := cluster * clusterSize
	if b < memberOffset || b-memberOffset >= memberSize {
		return 0, fmt.Errorf("cluster %d is not in the member at %d (+%d)",
			cluster, memberOffset, memberSize)
	}
	return dataOffset + b - memberOffset, nil
}

// DnTotalExtCnt is a disk node's capacity in extents for a disk of
// diskBytes (architecture.md, Size → extents): floor(diskBytes / extentSize)
// − 1, the first extent holding the node's store metadata, and zero when the
// disk holds fewer than two extents.
func DnTotalExtCnt(diskBytes uint64, extentSize uint64) uint64 {
	if extentSize == 0 {
		return 0
	}
	whole := diskBytes / extentSize
	if whole < 1 {
		return 0
	}
	return whole - 1
}

// DataGroupSize is the data size of a group of extCnt extents of extentSize
// bytes: the largest multiple of the alignment that fits in the side after
// the mirror's data offset, the offset taken for the region count of the
// whole side, an upper bound of the mirror's. An error is a side that holds
// no aligned data.
func DataGroupSize(
	extCnt uint64,
	extentSize uint64,
	regionSize uint64,
	clusterSize uint64,
) (uint64, error) {
	a := Alignment(clusterSize, regionSize)
	if extCnt == 0 || extentSize == 0 || a == 0 {
		return 0, fmt.Errorf(
			"group of %d extents of %d bytes, region %d, cluster %d",
			extCnt, extentSize, regionSize, clusterSize)
	}
	if extCnt > math.MaxUint64/extentSize {
		return 0, fmt.Errorf("ext_cnt %d × extent_size %d overflows",
			extCnt, extentSize)
	}
	side := extCnt * extentSize
	off := MirrorDataOffset(side / regionSize)
	if off >= side {
		return 0, fmt.Errorf("a side of %d bytes holds no data", side)
	}
	dataSize := (side - off) / a * a
	if dataSize == 0 {
		return 0, fmt.Errorf("a side of %d bytes holds no multiple of %d",
			side, a)
	}
	return dataSize, nil
}

// MdGroupExtCnt is the metadata group's ext_cnt: the smallest whole number of
// extents that holds the mirror's data offset plus mdSize.
func MdGroupExtCnt(
	mdSize uint64,
	extentSize uint64,
	regionSize uint64,
) (uint64, error) {
	if extentSize == 0 {
		return 0, fmt.Errorf("extent size is zero")
	}
	side, err := MirrorSideSize(mdSize, regionSize)
	if err != nil {
		return 0, err
	}
	return ceilDiv(side, extentSize), nil
}

// SliceDataNeed is the most data space one slice's store can come to hold
// for a pool's thin devices, in each of sliceCnt slices of a pool with store
// clusters of clusterSize bytes: the sum over the devices of each one's
// share of a slice, its size divided by the slice count rounded up, rounded
// up to whole clusters, and the same share once more for each snapshot
// volume, whose take leaves a hidden snapshot in each slice. tdSizes holds
// every thin device's size; snapSizes holds the sizes of those that are
// snapshot volumes, which each caller picks by the thin device's own origin.
// It saturates at math.MaxUint64, and is 0 for no slice or a zero cluster
// size. It is the covered rule's need, which the worker's auto-grow
// (model.DataCovered) and the cn agent's hold on no-space share.
func SliceDataNeed(tdSizes []uint64, snapSizes []uint64, sliceCnt uint64,
	clusterSize uint64) uint64 {
	if sliceCnt == 0 || clusterSize == 0 {
		return 0
	}
	need := uint64(0)
	for _, sizes := range [][]uint64{tdSizes, snapSizes} {
		for _, size := range sizes {
			need = addSat(need, mulSat(ceilDiv(ceilDiv(size, sliceCnt),
				clusterSize), clusterSize))
		}
	}
	return need
}

// GrowUncounted reports whether a store of storeDataBytes of data space does
// not count its slice's newest data group yet, of groupDataSizes in order:
// it holds no more than all the groups but the newest. Under two groups it
// is false: a slice's first group is never pending. It is the pending rule,
// which the worker's auto-grow (model.GrowUncounted) and the cn agent's
// hold on no-space share.
func GrowUncounted(groupDataSizes []uint64, storeDataBytes uint64) bool {
	if len(groupDataSizes) < 2 {
		return false
	}
	total := uint64(0)
	for _, size := range groupDataSizes[:len(groupDataSizes)-1] {
		total = addSat(total, size)
	}
	return storeDataBytes <= total
}

// addSat is a plus b, or math.MaxUint64 when the sum is past uint64.
func addSat(a uint64, b uint64) uint64 {
	if s := a + b; s >= a {
		return s
	}
	return math.MaxUint64
}
