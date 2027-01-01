package tgtfake

import (
	"encoding/json"
	"math/bits"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The lvol family: the lvol stores and lvols of the fork under
// dataplane/blobstore (its module/bdev/lvol RPCs over its lib/lvol and
// lib/blob), with the fork's parameters, answers and error codes.
//
// A store is content on a Medium: the Medium its base bdev's offset 0 lands
// on (Fake.mediumOf), under lvsMediumKey, so that it outlives the instance
// and is found again by bdev_lvol_load_lvstore over the same stack (an
// adapter over a disk, a concat over mirrors over remote legs). The content
// is the store's geometry, its blobs (every lvol, snapshot and clone with
// its cluster map, parent and external snapshot) and the used-cluster set;
// each blob carries a Medium of its own, where data written to the lvol's
// bdev lands (a mirror's superblock on a DN's side lvol). Every acknowledged
// metadata change is on that content at once: a crash loses nothing that was
// answered, and the next load finds the store dirty, as SPDK does. A create
// is one step: what a create cut short before its last write leaves (a
// blobstore whose super blob carries no uuid and no name) is played by
// Fake.PlantCutShortStore, an image with no UUID and no name. The
// instance holds what a loaded store has in memory: its lvols, their bdevs,
// the snapshot list, the abandon switch and the claims on the base and on the
// external snapshots.
//
// The geometry follows lib/blob's spdk_bs_init: the metadata pages from
// num_md_pages_per_cluster_ratio, or as many as fit in md_size, the masks and
// the super block before them, the growth room of max_growable_size, and the
// metadata clusters taken before any data cluster. A blob's metadata pages
// are its root chain (its xattrs, flags and extent table, packed into pages)
// and one extent page per run of lvsExtentsPerPage clusters that holds an
// allocated cluster; the store's super blob takes one page. A cluster is
// allocated at the lowest free index, by a thick create, a write
// (Fake.WriteClusters: the IO itself is not modelled) or a hydrate. A thick
// create that needs more metadata pages than the store has left is refused
// with ENOSPC; the fork's resize checks for one free page only, and makes
// the lvol with the clusters it found no extent page for left unmapped (its
// num_allocated_clusters below its size).
//
// What a deleted lvol leaves on its clusters is modelled for its first
// cluster only, where a module keeps its metadata: when the lvol's clear
// method is none, its Medium stays with that store cluster, and a thick lvol
// made later whose first cluster lands there gets that Medium with what it
// holds (a mirror's superblock, a store); any other allocation of the
// cluster drops it. A new store finds no such content, whatever its clear
// method.
//
// An lvol is degraded when the external snapshot its chain ends in was
// missing when the lvol that holds it opened: the lvol has no bdev, and its
// hydrate and its detach are refused with -ENODEV. A clone of a degraded
// snapshot is degraded too, as the fork's degradation passes up the chain.
//
// A detach changes the lvol in memory first, then writes its metadata: the
// sync's write and, when that fails, the close's. When both fail the lvol is
// detached in memory alone (lvol.detachDirty) and the call answers -EIO;
// the next detach call, a snapshot of the lvol or a clean unload writes it,
// and the end of the instance loses it, so that the next load opens an
// esnap clone, as the fork's dirty blob does.
//
// A hydrate copies one cluster after the other and counts one read per
// cluster copied from the external snapshot on each bdev of the snapshot's
// stack. It runs, and keeps its lvol busy (the fork's operation lock), while
// a Fault delays or holds the call, and while a delay bdev of the snapshot's
// stack makes each copy from it last its read latency; such a hydrate looks
// at each cluster as its walk reaches it, as the fork's does, so that a
// cluster that a write mapped before the walk reached it gets no copy, and
// each copy takes its store cluster, and the metadata pages its mapping
// takes, before it reads.
//
// Simplifications. Every other call completes at once, so nothing else is
// "in progress" but what SetLvolBusy plays (a detach in flight); the only
// store cluster and metadata pages taken in flight are those of a slow
// hydrate's copy, and every load makes the clusters and the metadata pages
// in use again from the blobs' maps (lvsImage.rebuildUsed), so a dirty
// load's recovery finds the same state as a clean one. The removal of a
// store's base unloads the store at once (lvsBaseGone), also while a call
// runs on one of its lvols, where the fork refuses that unload and retries
// it until the call ends; a slow hydrate whose store went fails with -EIO.
// A snapshot's own Medium starts empty: the content a module wrote through
// the origin stays the origin's. A metadata change other than a detach that
// fails its write changes nothing, and a write of a cluster's data never
// writes a detach memory alone held. Examine never runs, so a store is
// loaded only by bdev_lvol_load_lvstore, and a missing external snapshot
// that appears later does not undegrade its clone. A load opens each
// snapshot before its clones and lists the lvols in the order they were
// made (SPDK's order follows their metadata pages), and an unmap never
// frees a cluster.
//
// The removal of an external snapshot's bdev. The fork's clone ignores the
// hot-remove event of its external snapshot and keeps its descriptor, so in
// SPDK the removal waits until the clone lets the bdev go (its detach, its
// delete, its store's unload): until then bdev_error_delete,
// bdev_aio_delete and bdev_delay_delete do not answer, and
// bdev_nvme_detach_controller answers -ETIMEDOUT after 10 s with the
// controller still listed. The fake's bdev registry completes every removal
// at once: the deleting call succeeds, the clone keeps its parent and its
// hydrate fails with -EIO until it is detached, and it is degraded from its
// next load on. A caller must let go of an external snapshot (detach or
// delete the lvols that hold it, or unload their store) before it removes
// the bdev; the fake does not catch a caller that does it the other way
// round.
//
// As in SPDK, an opener or a claimer of an lvol's bdev (a namespace, a gate,
// a stripe) does not hold off the lvol's delete or its store's unload: it
// gets its hot-remove event, and the call goes on.

// The lvol module's names and the fork's limits and defaults.
const (
	modLvol = "lvol"
	// lvsMediumKey is the key of a store's content on its Medium.
	lvsMediumKey = "lvstore"
	// lvsBstype is the blobstore type the lvol module writes and loads.
	lvsBstype = "LVOLSTORE"
	// lvsDefaultClusterSize is SPDK_LVS_OPTS_CLUSTER_SZ.
	lvsDefaultClusterSize = 4 << 20
	// lvsDefaultMdRatio is the default num_md_pages_per_cluster_ratio.
	lvsDefaultMdRatio = 100
	// lvsNameMax is SPDK_LVS_NAME_MAX and SPDK_LVOL_NAME_MAX: a name is
	// shorter.
	lvsNameMax = 64
	// lvsPageSize is SPDK_BS_PAGE_SIZE, the smallest metadata page.
	lvsPageSize = 4096
	// lvsMdPageSizeMax is the largest md_page_size the create takes.
	lvsMdPageSizeMax = 65536
	// lvsMaskHeader is the header of a metadata mask on disk.
	lvsMaskHeader = 5
	// lvsPagePayload is the room for descriptors in one metadata page.
	lvsPagePayload = 4072
	// lvsExtentsPerPage is the clusters one extent page maps.
	lvsExtentsPerPage = 512
	// lvsRangesDefault and lvsRangesMax bound a page of cluster ranges.
	lvsRangesDefault = 16384
	lvsRangesMax     = 65536
	// lvsU32Max bounds the blobstore's 32-bit counts.
	lvsU32Max = 1<<32 - 1
	// lvsUUIDLen is the length of a UUID string with its NUL, as the lvol
	// module stores it in xattrs.
	lvsUUIDLen = 37
)

// lvsMsgAutoExamine is bdev_lvol_load_lvstore's text for its refusal while
// auto examine is on.
const lvsMsgAutoExamine = "bdev_lvol_load_lvstore requires auto examine to be disabled " +
	"(bdev_set_options --no-auto-examine)"

// finiOrderLvol is the lvol module's shutdown: after the modules over the
// lvol bdevs (gates, stripes), before those under a store's base (adapter,
// concat, mirror), so that a clean stop unloads each store cleanly.
const finiOrderLvol = finiOrderBdevMiddle - 50

// The answers of the decoders the lvol RPCs share.
var (
	errLvolEINVAL = errno(syscall.EINVAL)
)

// lvBits is a bit array of n bits.
type lvBits struct {
	n uint64
	w []uint64
}

func newLvBits(n uint64) *lvBits { return &lvBits{n: n, w: make([]uint64, (n+63)/64)} }

func (b *lvBits) get(i uint64) bool { return i < b.n && b.w[i/64]&(1<<(i%64)) != 0 }

func (b *lvBits) set(i uint64, v bool) {
	if i >= b.n {
		return
	}
	if v {
		b.w[i/64] |= 1 << (i % 64)
	} else {
		b.w[i/64] &^= 1 << (i % 64)
	}
}

func (b *lvBits) count() uint64 {
	var n uint64
	for _, w := range b.w {
		n += uint64(bits.OnesCount64(w))
	}
	return n
}

// resize makes the array n bits long, the new bits clear.
func (b *lvBits) resize(n uint64) {
	for uint64(len(b.w)) < (n+63)/64 {
		b.w = append(b.w, 0)
	}
	for i := n; i < b.n; i++ {
		b.set(i, false)
	}
	b.n = n
}

// first is the first bit from from on that is v, and whether there is one.
func (b *lvBits) first(from uint64, v bool) (uint64, bool) {
	for i := from; i < b.n; {
		w := b.w[i/64]
		if !v {
			w = ^w
		}
		w >>= i % 64
		if w == 0 {
			i = (i/64 + 1) * 64
			continue
		}
		j := i + uint64(bits.TrailingZeros64(w))
		if j >= b.n {
			return 0, false
		}
		return j, true
	}
	return 0, false
}

// lvRanges is one page of the runs of set bits of b from start on, at most
// max of them, as vbdev_lvol_foreach_cluster_range writes it: the next
// page's start and whether a set bit is left from it.
func lvRanges(b *lvBits, start uint64, max uint32) (ranges [][2]uint64, next uint64, more bool) {
	ranges = [][2]uint64{}
	pos := start
	for n := uint32(0); n < max; n++ {
		first, ok := b.first(pos, true)
		if !ok {
			return ranges, b.n, false
		}
		end, ok := b.first(first, false)
		if !ok {
			end = b.n
		}
		ranges = append(ranges, [2]uint64{first, end - first})
		pos = end
	}
	if _, more = b.first(pos, true); more {
		return ranges, pos, true
	}
	return ranges, b.n, false
}

func lvDivUp(a, b uint64) uint64 { return (a + b - 1) / b }

// lvMaskPages is the metadata pages of a mask of bits bits.
func lvMaskPages(bits, pageSize uint64) uint64 {
	return lvDivUp(lvsMaskHeader+lvDivUp(bits, 8), pageSize)
}

// lvAreaPages is the metadata pages spdk_bs_init lays out for mdLen md
// pages: the super block, the used-page mask, the room for the used-cluster
// mask (for the larger of mdLen, the clusters at creation and the reserve),
// the used-blobid mask and the md pages.
func lvAreaPages(mdLen, total, reserve, pageSize uint64) uint64 {
	lenMask := lvMaskPages(mdLen, pageSize)
	return 1 + lenMask + lvRoom(mdLen, total, reserve, pageSize) + lenMask + mdLen
}

// lvRoom is the pages kept for the used-cluster mask.
func lvRoom(mdLen, total, reserve, pageSize uint64) uint64 {
	return max(lvMaskPages(mdLen, pageSize), lvMaskPages(total, pageSize),
		lvMaskPages(reserve, pageSize))
}

// lvMdLenForMdClusters is the md pages of a metadata region of mdClusters
// clusters (md_size): the most whose area fits in the region and ends in its
// last cluster; ok is false when there is none.
func lvMdLenForMdClusters(mdClusters, ppc, pageSize, total, reserve uint64) (uint64, bool) {
	limit := min(mdClusters*ppc, lvsU32Max)
	lo, hi := uint64(0), limit
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if lvAreaPages(mid, total, reserve, pageSize) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo == 0 || lvDivUp(lvAreaPages(lo, total, reserve, pageSize), ppc) != mdClusters {
		return 0, false
	}
	return lo, true
}

// lvsImage is a store as its base holds it. One with no uuid and no name is
// what a create cut short before its last write leaves, which loads as no
// valid store.
type lvsImage struct {
	bstype      string
	uuid        string
	name        string
	clusterSize uint64
	ioUnit      uint32
	mdPageSize  uint64
	mdStart     uint64
	mdLen       uint64
	// maxMaskLen is the pages kept for the used-cluster mask: the growth
	// limit.
	maxMaskLen    uint64
	size          uint64
	totalClusters uint64
	clean         bool
	clear         string
	nextID        uint64
	blobs         []*lvBlob
	used          *lvBits
	// mdHeld is the metadata pages that copies in flight took along with
	// their store clusters (lvolTakeCluster): in use, though no blob's
	// metadata holds them yet.
	mdHeld uint64
	// left is what deleted lvols whose clear method is none left on the
	// free store clusters that were their first: their Media.
	left map[uint64]*Medium
}

// lvBlob is one lvol, snapshot or clone of a store.
type lvBlob struct {
	id       uint64
	name     string
	uuid     string
	thin     bool
	readOnly bool
	// clusters maps each cluster of the lvol to the store cluster that
	// holds it, 0 for none: cluster 0 is always metadata.
	clusters []uint64
	// parent is the blob id of the snapshot it is a clone of, 0 for none;
	// esnap is the id of its external snapshot (its bdev's UUID), "" for
	// none.
	parent uint64
	esnap  string
	clear  string
	medium *Medium
}

func (i *lvsImage) ppc() uint64        { return i.clusterSize / i.mdPageSize }
func (i *lvsImage) mdClusters() uint64 { return lvDivUp(i.mdStart+i.mdLen, i.ppc()) }
func (i *lvsImage) dataClusters() uint64 {
	return i.totalClusters - i.mdClusters()
}
func (i *lvsImage) freeClusters() uint64 { return i.totalClusters - i.used.count() }

// maxGrowableSize is the size the used-cluster room lets the store grow to.
func (i *lvsImage) maxGrowableSize() uint64 {
	if i.maxMaskLen == 0 {
		return 0
	}
	n := min((i.maxMaskLen*i.mdPageSize-lvsMaskHeader)*8, lvsU32Max)
	return n * i.clusterSize
}

// usedMdPages is the metadata pages in use: the super blob's, every blob's
// and those that copies in flight hold (mdHeld).
func (i *lvsImage) usedMdPages() uint64 {
	n := 1 + i.mdHeld
	for _, b := range i.blobs {
		n += b.mdPages()
	}
	return n
}

func (i *lvsImage) blobByID(id uint64) *lvBlob {
	for _, b := range i.blobs {
		if b.id == id {
			return b
		}
	}
	return nil
}

func (i *lvsImage) blobByName(name string) *lvBlob {
	for _, b := range i.blobs {
		if b.name == name {
			return b
		}
	}
	return nil
}

// clonesOf are the blobs whose parent is id, in creation order.
func (i *lvsImage) clonesOf(id uint64) []*lvBlob {
	var out []*lvBlob
	for _, b := range i.blobs {
		if b.parent == id {
			out = append(out, b)
		}
	}
	return out
}

// alloc takes the lowest free cluster, and the Medium a deleted lvol left on
// it (nil: none), which the cluster no longer holds for anyone else.
func (i *lvsImage) alloc() (uint64, *Medium, bool) {
	c, ok := i.used.first(0, false)
	if !ok {
		return 0, nil, false
	}
	i.used.set(c, true)
	left := i.left[c]
	delete(i.left, c)
	return c, left, true
}

// free gives the blob's clusters back. When the blob's clear method is none,
// its first cluster keeps the blob's Medium for a thick lvol made over it.
func (i *lvsImage) free(b *lvBlob) {
	if len(b.clusters) > 0 && b.clusters[0] != 0 && b.clear == tgt.ClearMethodNone {
		if i.left == nil {
			i.left = map[uint64]*Medium{}
		}
		i.left[b.clusters[0]] = b.medium
	}
	for _, c := range b.clusters {
		if c != 0 {
			i.used.set(c, false)
		}
	}
}

// rebuildUsed makes the used set and the metadata pages in use again from
// the metadata clusters and the blobs' maps, as a load's recovery does: no
// copy holds a cluster or a metadata page.
func (i *lvsImage) rebuildUsed() {
	i.used = newLvBits(i.totalClusters)
	i.mdHeld = 0
	for c := uint64(0); c < i.mdClusters(); c++ {
		i.used.set(c, true)
	}
	for _, b := range i.blobs {
		for _, c := range b.clusters {
			if c != 0 {
				i.used.set(c, true)
			}
		}
	}
	for c := range i.left {
		if i.used.get(c) {
			delete(i.left, c)
		}
	}
}

func (b *lvBlob) allocated() uint64 {
	var n uint64
	for _, c := range b.clusters {
		if c != 0 {
			n++
		}
	}
	return n
}

// epAllocated says whether extent page ep maps an allocated cluster.
func (b *lvBlob) epAllocated(ep uint64) bool {
	end := min((ep+1)*lvsExtentsPerPage, uint64(len(b.clusters)))
	for i := ep * lvsExtentsPerPage; i < end; i++ {
		if b.clusters[i] != 0 {
			return true
		}
	}
	return false
}

// mdPages is the metadata pages the blob takes: its root chain, with its
// xattrs (name and uuid), its internal xattr (a clone's parent, an esnap
// clone's external snapshot), its flags and its extent table packed into
// pages as lib/blob serializes them, and its allocated extent pages.
func (b *lvBlob) mdPages() uint64 {
	descs := []uint64{9 + 4 + uint64(len(b.name)) + 1, 9 + 4 + lvsUUIDLen}
	switch {
	case b.parent != 0:
		descs = append(descs, 9+4+8)
	case b.esnap != "":
		descs = append(descs, 9+7+lvsUUIDLen)
	}
	descs = append(descs, 29)
	pages, rem := uint64(1), uint64(lvsPagePayload)
	for _, d := range descs {
		if d > rem {
			pages++
			rem = lvsPagePayload
		}
		rem -= d
	}
	slots := lvDivUp(uint64(len(b.clusters)), lvsExtentsPerPage)
	alloc := make([]bool, slots)
	for i, c := range b.clusters {
		if c != 0 {
			alloc[uint64(i)/lvsExtentsPerPage] = true
		}
	}
	var entries, eps uint64
	for ep := uint64(0); ep < slots; ep++ {
		switch {
		case alloc[ep]:
			eps++
			entries++
		case ep+1 < slots && !alloc[ep+1]:
		default:
			entries++
		}
	}
	const head, entry = 13, 8
	if entries == 0 && rem < head {
		pages++
	}
	for entries > 0 {
		if rem < head+entry {
			pages++
			rem = lvsPagePayload
		}
		n := min(entries, (rem-head)/entry)
		rem -= head + n*entry
		entries -= n
	}
	return pages + eps
}

// The instance's lvol module.
type lvolModule struct {
	stores []*lvstore
	byBdev map[*bdev]*lvol
}

// lvstore is a loaded store.
type lvstore struct {
	img  *lvsImage
	med  *Medium
	base string
	d    *desc
	// lvols are the store's open lvols in the order opened.
	lvols []*lvol
	// snaps are the blobs this process lists as snapshots: made by a
	// snapshot, or a parent when the store was loaded; one keeps the
	// mark when its last clone goes, until the next load.
	snaps     map[uint64]bool
	abandoned bool
	gone      bool
	// failWrites is how many of the store's next metadata writes answer
	// -EIO (Fake.FailStoreWrites).
	failWrites int
}

// lvol is an open lvol.
type lvol struct {
	s    *lvstore
	blob *lvBlob
	b    *bdev
	// esnapDesc is the claim on the external snapshot's bdev; esnapGone
	// says that bdev is being removed; esnapMissing says that the bdev
	// could not be opened and claimed, so that the lvol and every clone
	// below it are degraded (isDegraded).
	esnapDesc    *desc
	esnapGone    bool
	esnapMissing bool
	// leverBusy is the operation in progress SetLvolBusy plays; inFlight
	// counts the calls that run on the lvol: a bdev_lvol_hydrate that a
	// Fault delays or holds, or one that lasts through its source's read
	// latency. Either makes the lvol busy.
	leverBusy bool
	inFlight  int
	// detachDirty says the lvol is detached from its external snapshot in
	// memory alone: a detach whose metadata writes (the sync's and the
	// close's) both failed. The listing and the allocated clusters show no
	// external snapshot and the hold on it is released, while the blob on
	// the Medium keeps it: a later detach call or a clean unload writes it,
	// and the end of the instance or an abandoned unload loses the mark, so
	// that the next load opens an esnap clone.
	detachDirty bool
}

// esnap is the external snapshot the open lvol holds in memory: the blob's,
// none once a detach whose writes failed left it detached in memory
// (detachDirty).
func (l *lvol) esnap() string {
	if l.detachDirty {
		return ""
	}
	return l.blob.esnap
}

// writeDetach writes a detach that only memory holds (detachDirty): the
// blob on the Medium loses its external snapshot.
func (l *lvol) writeDetach() {
	if l.detachDirty {
		l.blob.esnap = ""
		l.detachDirty = false
	}
}

// parentLvol is the open lvol of the snapshot l is a clone of, or nil.
func (l *lvol) parentLvol() *lvol {
	if p := l.s.img.blobByID(l.blob.parent); p != nil {
		return l.s.lvolOf(p)
	}
	return nil
}

// isDegraded says whether the lvol is degraded: the external snapshot its
// chain ends in was missing when the lvol that holds it opened, as
// spdk_blob_is_degraded asks each parent in turn.
func (l *lvol) isDegraded() bool {
	for cur := l; cur != nil; cur = cur.parentLvol() {
		if cur.esnapMissing {
			return true
		}
	}
	return false
}

// busy says whether an operation is in progress on the lvol: the fork's
// blob holds its operation lock (locked_operation_in_progress).
func (l *lvol) busy() bool { return l.leverBusy || l.inFlight > 0 }

// chainBusy says whether an operation is in progress on the lvol or on a
// snapshot it descends from.
func (l *lvol) chainBusy() bool {
	for cur := l; cur != nil; cur = cur.parentLvol() {
		if cur.busy() {
			return true
		}
	}
	return false
}

// lvolPassEsnap passes from's hold on its external snapshot (its descriptor
// and claim, or the mark that it was missing) to l, as the blobstore moves
// the external snapshot's device with the blob that takes it over.
func lvolPassEsnap(l, from *lvol) {
	l.esnapDesc, l.esnapGone, l.esnapMissing = from.esnapDesc, from.esnapGone, from.esnapMissing
	from.esnapDesc, from.esnapGone, from.esnapMissing = nil, false, false
	if d := l.esnapDesc; d != nil {
		d.onRemove = func(*Fake) { l.esnapGone = true }
	}
}

func (f *Fake) lvolMod() *lvolModule { return moduleState[*lvolModule](f, modLvol) }

func init() {
	register(tgt.MethodBdevLvolCreateLvstore, bdevLvolCreateLvstore)
	register(tgt.MethodBdevLvolLoadLvstore, bdevLvolLoadLvstore)
	register(tgt.MethodBdevLvolUnloadLvstore, bdevLvolUnloadLvstore)
	register(tgt.MethodBdevLvolDeleteLvstore, bdevLvolDeleteLvstore)
	register(tgt.MethodBdevLvolGetLvstores, bdevLvolGetLvstores)
	register(tgt.MethodBdevLvolGrowLvstore, bdevLvolGrowLvstore)
	register(tgt.MethodBdevLvolGetLvstoreUsedClusters, bdevLvolGetLvstoreUsedClusters)
	register(tgt.MethodBdevLvolGetLvols, bdevLvolGetLvols)
	register(tgt.MethodBdevLvolCreate, bdevLvolCreate)
	register(tgt.MethodBdevLvolDelete, bdevLvolDelete)
	register(tgt.MethodBdevLvolSnapshot, bdevLvolSnapshot)
	register(tgt.MethodBdevLvolClone, bdevLvolClone)
	register(tgt.MethodBdevLvolCloneBdev, bdevLvolCloneBdev)
	register(tgt.MethodBdevLvolGetAllocatedClusters, bdevLvolGetAllocatedClusters)
	register(tgt.MethodBdevLvolHydrate, bdevLvolHydrate, whileHeld(lvolHydrateHeld))
	register(tgt.MethodBdevLvolDetachParentBdev, bdevLvolDetachParentBdev)
	register(tgt.MethodBdevLvolSetParentBdev, bdevLvolSetParentBdev)

	registerModule(modLvol, func(*Fake) any { return &lvolModule{byBdev: map[*bdev]*lvol{}} })
	registerGuard(guardLvstores, func(f *Fake) bool { return len(f.lvolMod().stores) > 0 })
	registerFini(finiOrderLvol, func(f *Fake, clean bool) {
		if !clean {
			return
		}
		// From the top: a store on an lvol of another loads after it.
		stores := f.lvolMod().stores
		for i := len(stores) - 1; i >= 0; i-- {
			if s := stores[i]; !s.gone {
				f.lvsUnload(s)
			}
		}
	})
}

// lvsInvalid is the answer of a call the blobstore refuses after the
// handler returned: CodeInvalidParams with the errno's text.
func lvsInvalid(e syscall.Errno) error { return errCode(codeInvalidParams, strerror(e)) }

// lvsInternal is bdev_lvol_delete's answer to a refusal: CodeInternalError
// with the errno's text.
func lvsInternal(e syscall.Errno) error { return errCode(codeInternalError, strerror(e)) }

// lvErrno is the errno of an error answer of the model, EIO for any other.
func lvErrno(err error) syscall.Errno {
	if e, ok := err.(*rpcErr); ok && e.code < 0 && e.code > -4096 {
		return syscall.Errno(-e.code)
	}
	return syscall.EIO
}

// lvsByName is the loaded store named name, or nil.
func (m *lvolModule) lvsByName(name string) *lvstore {
	for _, s := range m.stores {
		if s.img.name == name {
			return s
		}
	}
	return nil
}

// lvsOnBase is the loaded store whose base is b, or nil.
func (m *lvolModule) lvsOnBase(b *bdev) *lvstore {
	for _, s := range m.stores {
		if s.d.b == b {
			return s
		}
	}
	return nil
}

// lvsFind is the store that exactly one of uuid and name names, as the
// fork's lookup finds it: -EINVAL for neither or both, -ENODEV when none is
// loaded.
func (f *Fake) lvsFind(uuid, name *string) (*lvstore, error) {
	if (uuid == nil) == (name == nil) {
		return nil, errLvolEINVAL
	}
	m := f.lvolMod()
	if name != nil {
		if s := m.lvsByName(*name); s != nil {
			return s, nil
		}
		return nil, errno(syscall.ENODEV)
	}
	u, ok := canonUUID(*uuid)
	if ok {
		for _, s := range m.stores {
			if s.img.uuid == u {
				return s, nil
			}
		}
	}
	return nil, errno(syscall.ENODEV)
}

// lvolByBdev is the open lvol whose bdev is named or aliased name, as
// spdk_bdev_get_by_name and vbdev_lvol_get_from_bdev find it.
func (f *Fake) lvolByBdev(name string) *lvol {
	b := f.lookupBdev(name)
	if b == nil || b.removing {
		return nil
	}
	return f.lvolMod().byBdev[b]
}

// lvolByName is the open lvol name names as the fork's lookups that also
// find a degraded lvol do: by its bdev's name or alias, its UUID, or
// lvs_name/lvol_name.
func (f *Fake) lvolByName(name string) *lvol {
	if l := f.lvolByBdev(name); l != nil {
		return l
	}
	m := f.lvolMod()
	if u, ok := canonUUID(name); ok {
		for _, s := range m.stores {
			for _, l := range s.lvols {
				if l.blob.uuid == u {
					return l
				}
			}
		}
	}
	if lvs, lv, ok := strings.Cut(name, "/"); ok {
		if s := m.lvsByName(lvs); s != nil {
			for _, l := range s.lvols {
				if l.blob.name == lv {
					return l
				}
			}
		}
	}
	return nil
}

// lvolOf is the open lvol of blob in s, or nil.
func (s *lvstore) lvolOf(blob *lvBlob) *lvol {
	for _, l := range s.lvols {
		if l.blob == blob {
			return l
		}
	}
	return nil
}

// busy says whether an operation is in progress on one of its lvols.
func (s *lvstore) busy() bool {
	for _, l := range s.lvols {
		if l.busy() {
			return true
		}
	}
	return false
}

// lvsBaseMedium resolves the store's base for an abstract IO op, as
// Fake.mediumOf does, but from the base bdev itself: a base being removed
// serves IO until its removal completes, as in SPDK, so that the unload of
// its hot-remove event can still write the store's clean state.
func (f *Fake) lvsBaseMedium(s *lvstore, op ioOp) (*Medium, error) {
	b := s.d.b
	if !b.removing {
		return f.mediumOf(b.name, op)
	}
	for range 64 {
		switch {
		case b.backing != nil:
			return b.backing(f, op)
		case b.medium != nil:
			return b.medium, nil
		case b.under == "":
			return nil, errno(syscall.EIO)
		}
		if b = f.lookupBdev(b.under); b == nil {
			return nil, errno(syscall.EIO)
		}
	}
	return nil, errno(syscall.ELOOP)
}

// lvsWrite is a metadata write to the store's base: -EIO when the store is
// abandoned, when a FailStoreWrites lever arms it, or when the base fails it.
func (f *Fake) lvsWrite(s *lvstore) error {
	if s.abandoned || s.gone {
		return errno(syscall.EIO)
	}
	if s.failWrites > 0 {
		s.failWrites--
		return errno(syscall.EIO)
	}
	if _, err := f.lvsBaseMedium(s, ioWrite); err != nil {
		return errno(syscall.EIO)
	}
	return nil
}

// lvsCheckName is lib/lvol's check of a new lvol's name in s: -EINVAL for an
// empty or too long name, -EEXIST for a name taken.
func lvsCheckName(s *lvstore, name string) error {
	if name == "" || len(name) >= lvsNameMax {
		return errLvolEINVAL
	}
	for _, l := range s.lvols {
		if l.blob.name == name {
			return errno(syscall.EEXIST)
		}
	}
	return nil
}

// lvsMdRoom says whether the store has the metadata pages for blobs after
// in place of before.
func lvsMdRoom(img *lvsImage, before, after []*lvBlob) bool {
	used := img.usedMdPages()
	for _, b := range before {
		used -= b.mdPages()
	}
	for _, b := range after {
		used += b.mdPages()
	}
	return used <= img.mdLen
}

// lvolIoTypes are an lvol bdev's supported IO types.
func lvolIoTypes(readOnly bool) map[string]bool {
	m := map[string]bool{}
	for k := range defaultIoTypes {
		m[k] = false
	}
	for _, k := range []string{"read", "reset", "seek_data", "seek_hole"} {
		m[k] = true
	}
	for _, k := range []string{"write", "unmap", "write_zeroes"} {
		m[k] = !readOnly
	}
	return m
}

// lvolOpen opens blob of s: it takes from's hold on its external snapshot
// (a snapshot taking its origin's place), or opens it (the lvol is degraded
// when that bdev is absent or cannot be claimed), and registers its bdev
// unless it is degraded. The snapshot it is a clone of must be open already.
// An error leaves it closed.
func (f *Fake) lvolOpen(s *lvstore, blob *lvBlob, from *lvol) (*lvol, error) {
	l := &lvol{s: s, blob: blob}
	switch {
	case blob.esnap != "" && from != nil:
		lvolPassEsnap(l, from)
	case blob.esnap != "":
		f.lvolOpenEsnap(l)
	}
	if !l.isDegraded() {
		if err := f.lvolRegister(l); err != nil {
			if l.esnapDesc != nil {
				l.esnapDesc.close()
			}
			return nil, err
		}
	}
	s.lvols = append(s.lvols, l)
	return l, nil
}

// lvolOpenEsnap opens and claims the external snapshot's bdev by its UUID,
// read-only, as vbdev_lvol_esnap_dev_create does; the lvol is degraded when
// it cannot. Like the fork's, the descriptor's hot-remove event only marks
// the bdev as being removed.
func (f *Fake) lvolOpenEsnap(l *lvol) {
	d, err := f.openBdev(l.blob.esnap, false, modLvol, func(*Fake) { l.esnapGone = true })
	if err == nil {
		if err = d.claim(claimReadManyWriteNone, modLvol); err != nil {
			d.close()
		}
	}
	if err != nil {
		l.esnapMissing = true
		return
	}
	l.esnapDesc = d
}

// lvolRegister registers the lvol's bdev: named by its UUID, aliased
// lvs_name/lvol_name.
func (f *Fake) lvolRegister(l *lvol) error {
	s, blob := l.s, l.blob
	img := s.img
	owner := f
	b := &bdev{name: blob.uuid, uuid: blob.uuid, aliases: []string{img.name + "/" + blob.name},
		productName: "Logical Volume", module: modLvol, blockSize: img.ioUnit,
		numBlocks: uint64(len(blob.clusters)) * img.clusterSize / uint64(img.ioUnit),
		ioTypes:   lvolIoTypes(blob.readOnly)}
	b.info = func() any { return map[string]any{"lvol": owner.lvolInfo(l)} }
	b.backing = func(_ *Fake, op ioOp) (*Medium, error) {
		if op != ioRead && (blob.readOnly || s.abandoned) || s.gone {
			return nil, errno(syscall.EIO)
		}
		if _, err := owner.lvsBaseMedium(s, op); err != nil {
			return nil, errno(syscall.EIO)
		}
		return blob.medium, nil
	}
	b.destruct = func(f *Fake) {
		delete(f.lvolMod().byBdev, b)
		if l.b == b {
			l.b = nil
		}
	}
	if err := f.registerBdev(b); err != nil {
		return err
	}
	l.b = b
	f.lvolMod().byBdev[b] = l
	return nil
}

// lvolInfo is the lvol's driver_specific entry.
func (f *Fake) lvolInfo(l *lvol) map[string]any {
	s, blob := l.s, l.blob
	snap := s.snaps[blob.id]
	out := map[string]any{
		"lvol_store_uuid":        s.img.uuid,
		"base_bdev":              s.base,
		"thin_provision":         blob.thin,
		"num_allocated_clusters": blob.allocated(),
		"snapshot":               snap,
		"clone":                  blob.parent != 0,
	}
	if blob.parent != 0 {
		if p := s.img.blobByID(blob.parent); p != nil && s.lvolOf(p) != nil {
			out["base_snapshot"] = p.name
		}
	}
	if snap {
		var names []string
		for _, c := range s.img.clonesOf(blob.id) {
			if s.lvolOf(c) != nil {
				names = append(names, c.name)
			}
		}
		if len(names) > 0 {
			out["clones"] = names
		}
	}
	out["esnap_clone"] = l.esnap() != ""
	if l.esnap() != "" {
		out["external_snapshot_name"] = l.esnap()
	}
	return out
}

// lvolClose closes an lvol: its bdev is unregistered (every opener gets its
// hot-remove event) and its claim on an external snapshot released.
func (f *Fake) lvolClose(l *lvol) {
	if l.b != nil {
		f.unregisterBdev(l.b)
	}
	if l.esnapDesc != nil {
		l.esnapDesc.close()
		l.esnapDesc = nil
	}
}

// lvsForget drops a store from the loaded ones and releases its base.
func (f *Fake) lvsForget(s *lvstore) {
	s.gone = true
	m := f.lvolMod()
	for i, o := range m.stores {
		if o == s {
			m.stores = append(m.stores[:i:i], m.stores[i+1:]...)
			break
		}
	}
	s.d.close()
}

// lvsCloseAll closes every lvol of s.
func (f *Fake) lvsCloseAll(s *lvstore) {
	for _, l := range append([]*lvol(nil), s.lvols...) {
		f.lvolClose(l)
	}
	s.lvols = nil
}

// lvsUnload unloads s: its lvols closed, its clean state written unless it
// is abandoned, its base released. It answers -EIO when the clean state
// could not be written; the store is unloaded all the same.
func (f *Fake) lvsUnload(s *lvstore) error {
	dirty := slices.DeleteFunc(slices.Clone(s.lvols), func(l *lvol) bool {
		return !l.detachDirty
	})
	f.lvsCloseAll(s)
	var err error
	if !s.abandoned {
		if e := f.lvsWrite(s); e != nil {
			err = errno(syscall.EIO)
		} else {
			// The close of each blob writes a detach memory alone held.
			for _, l := range dirty {
				l.writeDetach()
			}
			s.img.clean = true
		}
	}
	f.lvsForget(s)
	return err
}

// lvsBaseGone is the store's hot-remove event of its base: the store is
// unloaded as bdev_lvol_unload_lvstore unloads it (the fork's
// vbdev_lvs_unload), its lvol bdevs go, and its clean state is written
// unless it is abandoned or the base being removed fails the write. It is
// unloaded at once, also while a call runs on one of its lvols, which the
// fork's unload refuses then retries until the call ends.
func (f *Fake) lvsBaseGone(s *lvstore) {
	if s.gone {
		return
	}
	_ = f.lvsUnload(s)
}

// lvsClearMethods are bdev_lvol_create_lvstore's clear methods.
var lvsClearMethods = []string{tgt.ClearMethodUnmap, tgt.ClearMethodWriteZeroes, tgt.ClearMethodNone}

// lvolClearMethods are bdev_lvol_create's.
var lvolClearMethods = []string{"default", tgt.ClearMethodNone, tgt.ClearMethodUnmap,
	tgt.ClearMethodWriteZeroes}

func lvOneOf(v string, set []string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// bdevLvolCreateLvstore makes a store on a bdev, over what it holds, and
// answers its UUID. The module's checks and the base's open answer the
// errno as the code; the blobstore's, once started, answer
// CodeInvalidParams with the errno's text.
func bdevLvolCreateLvstore(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		BdevName                  string `json:"bdev_name"`
		LvsName                   string `json:"lvs_name"`
		ClusterSz                 uint32 `json:"cluster_sz"`
		ClearMethod               string `json:"clear_method"`
		NumMdPagesPerClusterRatio uint32 `json:"num_md_pages_per_cluster_ratio"`
		MdPageSize                uint32 `json:"md_page_size"`
		MaxGrowableSize           uint64 `json:"max_growable_size"`
		MdSize                    uint64 `json:"md_size"`
	}
	if !decodeParams(params, &p, "bdev_name", "lvs_name") ||
		p.ClearMethod != "" && !lvOneOf(p.ClearMethod, lvsClearMethods) {
		return nil, errDecodeFailed
	}
	if p.ClearMethod == "" {
		p.ClearMethod = tgt.ClearMethodUnmap
	}
	cs := uint64(p.ClusterSz)
	if cs == 0 {
		cs = lvsDefaultClusterSize
	}
	ratio := uint64(p.NumMdPagesPerClusterRatio)
	if ratio == 0 {
		ratio = lvsDefaultMdRatio
	}
	switch {
	case p.LvsName == "" || len(p.LvsName) >= lvsNameMax:
		return nil, errLvolEINVAL
	case p.MdPageSize != 0 && (p.MdPageSize < lvsPageSize || p.MdPageSize > lvsMdPageSizeMax ||
		!isPow2(p.MdPageSize)):
		return nil, errLvolEINVAL
	case p.MdSize != 0 && p.NumMdPagesPerClusterRatio != 0:
		return nil, errLvolEINVAL
	}
	m := f.lvolMod()
	d, err := f.openBdev(p.BdevName, true, modLvol, nil)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (any, error) {
		d.close()
		return nil, err
	}
	base := d.b
	bl := uint64(base.blockSize)
	if cs < bl || cs%bl != 0 {
		return fail(errLvolEINVAL)
	}
	total := base.numBlocks / (cs / bl)
	if total > lvsU32Max {
		return fail(errLvolEINVAL)
	}
	var mdPages uint64
	if p.MdSize != 0 {
		if p.MdSize%cs != 0 || p.MdSize/cs > total {
			return fail(errLvolEINVAL)
		}
	} else if mdPages = ratio * total / 100; mdPages >= lvsU32Max {
		return fail(errLvolEINVAL)
	}
	reserve := lvDivUp(p.MaxGrowableSize, cs)
	if reserve > lvsU32Max {
		return fail(errLvolEINVAL)
	}
	if m.lvsByName(p.LvsName) != nil {
		return fail(errno(syscall.EEXIST))
	}
	// The blobstore's init.
	if p.MdSize == 0 && mdPages == 0 || cs%lvsPageSize != 0 {
		return fail(lvsInvalid(syscall.EINVAL))
	}
	if base.numBlocks*bl < cs {
		return fail(lvsInvalid(syscall.ENOSPC))
	}
	ps := max(uint64(lvsPageSize), bl, uint64(p.MdPageSize))
	if cs < ps {
		return fail(lvsInvalid(syscall.EINVAL))
	}
	ppc := cs / ps
	mdLen := mdPages
	if p.MdSize != 0 {
		var ok bool
		if mdLen, ok = lvMdLenForMdClusters(p.MdSize/cs, ppc, ps, total, reserve); !ok {
			return fail(lvsInvalid(syscall.EINVAL))
		}
	}
	room := lvRoom(mdLen, total, reserve, ps)
	mdStart := 1 + lvMaskPages(mdLen, ps) + room + lvMaskPages(mdLen, ps)
	if lvDivUp(mdStart+mdLen, ppc) > total {
		return fail(lvsInvalid(syscall.ENOMEM))
	}
	med, err := f.mediumOf(base.name, ioWrite)
	if err != nil {
		return fail(lvsInvalid(syscall.EIO))
	}
	if err := d.claim(claimReadManyWriteOne, modLvol); err != nil {
		return fail(lvsInvalid(lvErrno(err)))
	}
	img := &lvsImage{bstype: lvsBstype, uuid: newUUID(), name: p.LvsName, clusterSize: cs,
		ioUnit: base.blockSize, mdPageSize: ps, mdStart: mdStart, mdLen: mdLen, maxMaskLen: room,
		size: base.numBlocks * bl, totalClusters: total, clear: p.ClearMethod, nextID: 1}
	img.rebuildUsed()
	med.Put(lvsMediumKey, img)
	s := &lvstore{img: img, med: med, base: base.name, d: d, snaps: map[uint64]bool{}}
	d.onRemove = func(f *Fake) { f.lvsBaseGone(s) }
	m.stores = append(m.stores, s)
	return img.uuid, nil
}

// lvsLoadResult is bdev_lvol_load_lvstore's answer.
type lvsLoadResult struct {
	UUID        string `json:"uuid"`
	Name        string `json:"name"`
	BaseBdev    string `json:"base_bdev"`
	LvolsFound  int32  `json:"lvols_found"`
	LvolsOpened int32  `json:"lvols_opened"`
}

// bdevLvolLoadLvstore loads the store on a bdev and opens its lvols. Its
// errors are the errno as the code: -EPERM while auto examine is on, or
// when the bdev is claimed; -ENODEV, no such bdev; -EEXIST, the bdev holds
// a loaded store, or the store's name is taken; -EILSEQ, the bdev holds no
// valid store, or a store whose create never completed (an image with no
// UUID and no name: the blobstore names no super blob, or its super blob
// has no uuid), which is not loaded and leaves the bdev unclaimed; -ENXIO,
// a blobstore of another type; -EIO, the base fails.
func bdevLvolLoadLvstore(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		BdevName     string `json:"bdev_name"`
		ForceRecover bool   `json:"force_recover"`
	}
	if !decodeParams(params, &p, "bdev_name") {
		return nil, errLvolEINVAL
	}
	if f.st.set.bdev.boolean("bdev_auto_examine") {
		return nil, errnof(syscall.EPERM, "%s", lvsMsgAutoExamine)
	}
	m := f.lvolMod()
	b := f.lookupBdev(p.BdevName)
	if b == nil || b.removing {
		return nil, errno(syscall.ENODEV)
	}
	if m.lvsOnBase(b) != nil {
		return nil, errno(syscall.EEXIST)
	}
	d, err := f.openBdev(b.name, true, modLvol, nil)
	if err != nil {
		return nil, err
	}
	fail := func(e syscall.Errno) (any, error) {
		d.close()
		return nil, errno(e)
	}
	med, err := f.mediumOf(b.name, ioRead)
	if err != nil {
		return fail(syscall.EIO)
	}
	img, ok := mediumItem[*lvsImage](med, lvsMediumKey)
	switch {
	case !ok:
		return fail(syscall.EILSEQ)
	case img.bstype != lvsBstype:
		return fail(syscall.ENXIO)
	case img.size > b.numBlocks*uint64(b.blockSize):
		return fail(syscall.EILSEQ)
	case img.name == "":
		// What a create cut short before its last write leaves: no other
		// image has an empty name, since the create refuses one.
		return fail(syscall.EILSEQ)
	case m.lvsByName(img.name) != nil:
		return fail(syscall.EEXIST)
	}
	if _, err := f.mediumOf(b.name, ioWrite); err != nil {
		return fail(syscall.EIO)
	}
	if err := d.claim(claimReadManyWriteOne, modLvol); err != nil {
		return fail(lvErrno(err))
	}
	img.clean = false
	img.rebuildUsed()
	s := &lvstore{img: img, med: med, base: b.name, d: d, snaps: map[uint64]bool{}}
	d.onRemove = func(f *Fake) { f.lvsBaseGone(s) }
	for _, blob := range img.blobs {
		if blob.parent != 0 {
			s.snaps[blob.parent] = true
		}
	}
	m.stores = append(m.stores, s)
	res := lvsLoadResult{UUID: img.uuid, Name: img.name, BaseBdev: b.name,
		LvolsFound: int32(len(img.blobs))}
	// A snapshot opens before its clones, which inherit its degradation, as
	// the blobstore opens a clone's parent first.
	order := map[*lvBlob]int{}
	for i, blob := range img.blobs {
		order[blob] = i
	}
	tried := map[*lvBlob]bool{}
	var open func(blob *lvBlob)
	open = func(blob *lvBlob) {
		if tried[blob] {
			return
		}
		tried[blob] = true
		if p := img.blobByID(blob.parent); p != nil {
			open(p)
		}
		if _, err := f.lvolOpen(s, blob, nil); err == nil {
			res.LvolsOpened++
		}
	}
	for _, blob := range img.blobs {
		open(blob)
	}
	slices.SortStableFunc(s.lvols, func(a, b *lvol) int { return order[a.blob] - order[b.blob] })
	return res, nil
}

// bdevLvolUnloadLvstore unloads a store and releases its base: -ENODEV for
// no such store, -EBUSY while an operation runs on one of its lvols (with
// abandon, the store is abandoned all the same), -EIO when its clean state
// could not be written (it is unloaded).
func bdevLvolUnloadLvstore(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		UUID    *string `json:"uuid"`
		LvsName *string `json:"lvs_name"`
		Abandon bool    `json:"abandon"`
	}
	if !decodeParams(params, &p) {
		return nil, errLvolEINVAL
	}
	s, err := f.lvsFind(p.UUID, p.LvsName)
	if err != nil {
		return nil, err
	}
	if p.Abandon {
		s.abandoned = true
	}
	if s.busy() {
		return nil, errno(syscall.EBUSY)
	}
	if err := f.lvsUnload(s); err != nil {
		return nil, err
	}
	return true, nil
}

// bdevLvolDeleteLvstore destroys a store and every lvol in it; the store is
// gone from its base. Its refusals once it started are CodeInvalidParams
// with the errno's text.
func bdevLvolDeleteLvstore(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		UUID    *string `json:"uuid"`
		LvsName *string `json:"lvs_name"`
	}
	if !decodeParams(params, &p) {
		return nil, errDecodeFailed
	}
	s, err := f.lvsFind(p.UUID, p.LvsName)
	if err != nil {
		return nil, err
	}
	if s.busy() {
		return nil, lvsInvalid(syscall.EBUSY)
	}
	werr := f.lvsWrite(s)
	f.lvsCloseAll(s)
	if werr == nil && s.med.Get(lvsMediumKey) == s.img {
		s.med.Delete(lvsMediumKey)
	}
	f.lvsForget(s)
	if werr != nil {
		return nil, lvsInvalid(syscall.EIO)
	}
	return true, nil
}

// lvsInfo is one entry of bdev_lvol_get_lvstores.
type lvsInfo struct {
	UUID              string `json:"uuid"`
	Name              string `json:"name"`
	BaseBdev          string `json:"base_bdev"`
	TotalDataClusters uint64 `json:"total_data_clusters"`
	FreeClusters      uint64 `json:"free_clusters"`
	BlockSize         uint64 `json:"block_size"`
	ClusterSize       uint64 `json:"cluster_size"`
	MaxGrowableSize   uint64 `json:"max_growable_size"`
	TotalMdPages      uint64 `json:"total_md_pages"`
	UsedMdPages       uint64 `json:"used_md_pages"`
	MdSize            uint64 `json:"md_size"`
}

func (s *lvstore) info() lvsInfo {
	i := s.img
	return lvsInfo{UUID: i.uuid, Name: i.name, BaseBdev: s.base,
		TotalDataClusters: i.dataClusters(), FreeClusters: i.freeClusters(),
		BlockSize: uint64(i.ioUnit), ClusterSize: i.clusterSize, MaxGrowableSize: i.maxGrowableSize(),
		TotalMdPages: i.mdLen, UsedMdPages: i.usedMdPages(), MdSize: i.mdClusters() * i.clusterSize}
}

// bdevLvolGetLvstores lists every loaded store, or the one named.
func bdevLvolGetLvstores(f *Fake, params json.RawMessage) (any, error) {
	out := []lvsInfo{}
	if hasParams(params) {
		var p struct {
			UUID    *string `json:"uuid"`
			LvsName *string `json:"lvs_name"`
		}
		if !decodeParams(params, &p) {
			return nil, errDecodeFailed
		}
		s, err := f.lvsFind(p.UUID, p.LvsName)
		if err != nil {
			return nil, err
		}
		return append(out, s.info()), nil
	}
	for _, s := range f.lvolMod().stores {
		out = append(out, s.info())
	}
	return out, nil
}

// bdevLvolGrowLvstore grows a store to its base's size: nothing to do when
// the size is the same; CodeInvalidParams with ENOSPC's text for a base
// smaller than the store or beyond its growth room.
func bdevLvolGrowLvstore(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		UUID    *string `json:"uuid"`
		LvsName *string `json:"lvs_name"`
	}
	if !decodeParams(params, &p) {
		return nil, errDecodeFailed
	}
	s, err := f.lvsFind(p.UUID, p.LvsName)
	if err != nil {
		return nil, err
	}
	img, base := s.img, s.d.b
	size := base.numBlocks * uint64(base.blockSize)
	if size == img.size {
		return true, nil
	}
	total := size / img.clusterSize
	if size < img.size || total < img.totalClusters || total > lvsU32Max ||
		lvMaskPages(total, img.mdPageSize) > img.maxMaskLen {
		return nil, lvsInvalid(syscall.ENOSPC)
	}
	if err := f.lvsWrite(s); err != nil {
		return nil, lvsInvalid(syscall.EIO)
	}
	img.size, img.totalClusters = size, total
	img.used.resize(total)
	return true, nil
}

// lvsUsedResult is bdev_lvol_get_lvstore_used_clusters' answer.
type lvsUsedResult struct {
	UUID         string      `json:"uuid"`
	Name         string      `json:"name"`
	ClusterSize  uint64      `json:"cluster_size"`
	NumClusters  uint64      `json:"num_clusters"`
	UsedClusters uint64      `json:"used_clusters"`
	Ranges       [][2]uint64 `json:"ranges"`
	NextCluster  uint64      `json:"next_cluster"`
	More         bool        `json:"more"`
}

// lvsPageCheck is the check of a page of cluster ranges: -EINVAL for a
// start past the clusters or a page of no ranges or too many.
func lvsPageCheck(b *lvBits, start uint64, max uint32) error {
	if start > b.n || max == 0 || max > lvsRangesMax {
		return errLvolEINVAL
	}
	return nil
}

// bdevLvolGetLvstoreUsedClusters answers one page of the store's clusters
// in use: its metadata region and every cluster a blob maps.
func bdevLvolGetLvstoreUsedClusters(f *Fake, params json.RawMessage) (any, error) {
	p := struct {
		UUID         *string `json:"uuid"`
		LvsName      *string `json:"lvs_name"`
		StartCluster uint64  `json:"start_cluster"`
		MaxRanges    uint32  `json:"max_ranges"`
	}{MaxRanges: lvsRangesDefault}
	if !decodeParams(params, &p) {
		return nil, errLvolEINVAL
	}
	s, err := f.lvsFind(p.UUID, p.LvsName)
	if err != nil {
		return nil, err
	}
	img := s.img
	if err := lvsPageCheck(img.used, p.StartCluster, p.MaxRanges); err != nil {
		return nil, err
	}
	r, next, more := lvRanges(img.used, p.StartCluster, p.MaxRanges)
	return lvsUsedResult{UUID: img.uuid, Name: img.name, ClusterSize: img.clusterSize,
		NumClusters: img.used.n, UsedClusters: img.used.count(), Ranges: r, NextCluster: next,
		More: more}, nil
}

// lvolListing is one entry of bdev_lvol_get_lvols.
type lvolListing struct {
	Alias                string `json:"alias"`
	UUID                 string `json:"uuid"`
	Name                 string `json:"name"`
	IsThinProvisioned    bool   `json:"is_thin_provisioned"`
	IsSnapshot           bool   `json:"is_snapshot"`
	IsClone              bool   `json:"is_clone"`
	IsEsnapClone         bool   `json:"is_esnap_clone"`
	IsDegraded           bool   `json:"is_degraded"`
	NumAllocatedClusters uint64 `json:"num_allocated_clusters"`
	Lvs                  struct {
		Name string `json:"name"`
		UUID string `json:"uuid"`
	} `json:"lvs"`
}

func (l *lvol) listing() lvolListing {
	s, b := l.s, l.blob
	out := lvolListing{Alias: s.img.name + "/" + b.name, UUID: b.uuid, Name: b.name,
		IsThinProvisioned: b.thin, IsSnapshot: s.snaps[b.id], IsClone: b.parent != 0,
		IsEsnapClone: l.esnap() != "", IsDegraded: l.isDegraded(), NumAllocatedClusters: b.allocated()}
	out.Lvs.Name, out.Lvs.UUID = s.img.name, s.img.uuid
	return out
}

// bdevLvolGetLvols lists the open lvols of one store, or of every store.
func bdevLvolGetLvols(f *Fake, params json.RawMessage) (any, error) {
	stores := f.lvolMod().stores
	if hasParams(params) {
		var p struct {
			LvsUUID *string `json:"lvs_uuid"`
			LvsName *string `json:"lvs_name"`
		}
		if !decodeParams(params, &p) {
			return nil, errDecodeFailed
		}
		s, err := f.lvsFind(p.LvsUUID, p.LvsName)
		if err != nil {
			return nil, err
		}
		stores = []*lvstore{s}
	}
	out := []lvolListing{}
	for _, s := range stores {
		for _, l := range s.lvols {
			out = append(out, l.listing())
		}
	}
	return out, nil
}

// lvsNewBlob is a new blob of img, with a Medium of its own.
func lvsNewBlob(img *lvsImage, name string, clusters uint64) *lvBlob {
	b := &lvBlob{id: img.nextID, name: name, uuid: newUUID(), clusters: make([]uint64, clusters),
		medium: NewMedium("lvol " + img.name + "/" + name)}
	img.nextID++
	return b
}

// lvsAddBlob writes a new blob into s and opens it, with from's hold on its
// external snapshot (nil: its own): its UUID, or the error answered as
// CodeInvalidParams.
func (f *Fake) lvsAddBlob(s *lvstore, b *lvBlob, from *lvol) (any, error) {
	s.img.blobs = append(s.img.blobs, b)
	if _, err := f.lvolOpen(s, b, from); err != nil {
		return nil, lvsInvalid(lvErrno(err))
	}
	return b.uuid, nil
}

// bdevLvolCreate makes an lvol, thick (its clusters allocated now) or thin,
// and answers its UUID. The lookup of the store and the name's check answer
// the errno as the code; the blobstore's refusals (-ENOMEM, no metadata
// page; -ENOSPC, no cluster) come as CodeInvalidParams with the errno's text.
func bdevLvolCreate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		LvolName      string  `json:"lvol_name"`
		SizeInMib     uint64  `json:"size_in_mib"`
		ThinProvision bool    `json:"thin_provision"`
		UUID          *string `json:"uuid"`
		LvsName       *string `json:"lvs_name"`
		ClearMethod   string  `json:"clear_method"`
	}
	if !decodeParams(params, &p, "lvol_name", "size_in_mib") ||
		p.ClearMethod != "" && !lvOneOf(p.ClearMethod, lvolClearMethods) {
		return nil, errDecodeFailed
	}
	s, err := f.lvsFind(p.UUID, p.LvsName)
	if err != nil {
		return nil, err
	}
	if err := lvsCheckName(s, p.LvolName); err != nil {
		return nil, err
	}
	img := s.img
	n := lvDivUp(p.SizeInMib<<20, img.clusterSize)
	b := lvsNewBlob(img, p.LvolName, n)
	b.thin, b.clear = p.ThinProvision, p.ClearMethod
	if !lvsMdRoom(img, nil, []*lvBlob{{name: p.LvolName}}) {
		return nil, lvsInvalid(syscall.ENOMEM)
	}
	if !b.thin {
		if img.freeClusters() < n {
			return nil, lvsInvalid(syscall.ENOSPC)
		}
		full := &lvBlob{name: b.name, clusters: make([]uint64, n)}
		for i := range full.clusters {
			full.clusters[i] = 1
		}
		if !lvsMdRoom(img, nil, []*lvBlob{full}) {
			return nil, lvsInvalid(syscall.ENOSPC)
		}
	}
	if err := f.lvsWrite(s); err != nil {
		return nil, lvsInvalid(syscall.EIO)
	}
	if !b.thin {
		for i := range b.clusters {
			c, left, _ := img.alloc()
			b.clusters[i] = c
			if i == 0 && left != nil {
				// What a deleted lvol left there: this lvol reads it.
				b.medium = left
			}
		}
	}
	return f.lvsAddBlob(s, b, nil)
}

// lvolDelete deletes an open lvol's blob: a snapshot with one clone gives the
// clone the clusters it does not map, its parent, and its hold on its
// external snapshot; one with none frees its clusters. A snapshot whose one
// clone is busy (-EBUSY), or a metadata write that fails (-EIO), removes the
// lvol all the same, as lib/lvol's forced removal does: the blob stays on
// the base.
func (f *Fake) lvolDelete(l *lvol) error {
	s, b := l.s, l.blob
	// The hold on an external snapshot, kept aside for the clone that takes
	// the blob's place; let go otherwise.
	held := &lvol{s: s}
	lvolPassEsnap(held, l)
	defer f.lvolClose(held)
	f.lvolClose(l)
	for i, o := range s.lvols {
		if o == l {
			s.lvols = append(s.lvols[:i:i], s.lvols[i+1:]...)
			break
		}
	}
	img := s.img
	clones := img.clonesOf(b.id)
	if len(clones) == 1 {
		if cl := s.lvolOf(clones[0]); cl != nil && cl.busy() {
			// The blobstore refuses the delete of a snapshot whose clone
			// is busy after the lvol closed; lib/lvol removes the lvol
			// all the same, and its blob stays.
			return errno(syscall.EBUSY)
		}
	}
	if err := f.lvsWrite(s); err != nil {
		return err
	}
	if len(clones) == 1 {
		c := clones[0]
		for i := range min(len(c.clusters), len(b.clusters)) {
			if c.clusters[i] == 0 && b.clusters[i] != 0 {
				c.clusters[i], b.clusters[i] = b.clusters[i], 0
			}
		}
		c.parent, c.esnap = b.parent, b.esnap
		if cl := s.lvolOf(c); cl != nil && b.esnap != "" {
			lvolPassEsnap(cl, held)
		}
	}
	img.free(b)
	for i, o := range img.blobs {
		if o == b {
			img.blobs = append(img.blobs[:i:i], img.blobs[i+1:]...)
			break
		}
	}
	delete(s.snaps, b.id)
	return nil
}

// bdevLvolDelete deletes an lvol, found also when degraded. Its refusals
// come as CodeInternalError with the errno's text: EBUSY while an operation
// runs on it, or on the one clone of a snapshot (the lvol goes all the same,
// see lvolDelete), EPERM when it is a snapshot with more than one clone.
// Openers of its bdev get their hot-remove event.
func bdevLvolDelete(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errDecodeFailed
	}
	l := f.lvolByName(p.Name)
	switch {
	case l == nil:
		return nil, errno(syscall.ENODEV)
	case l.busy():
		return nil, lvsInternal(syscall.EBUSY)
	case len(l.s.img.clonesOf(l.blob.id)) > 1:
		return nil, lvsInternal(syscall.EPERM)
	}
	if err := f.lvolDelete(l); err != nil {
		return nil, lvsInternal(lvErrno(err))
	}
	return true, nil
}

// lvolLookupBdev is the lvol of the bdev that snapshot and clone name: by
// the bdev's name or alias only, -ENODEV otherwise.
func (f *Fake) lvolLookupBdev(name string) (*lvol, error) {
	if l := f.lvolByBdev(name); l != nil {
		return l, nil
	}
	return nil, errno(syscall.ENODEV)
}

// bdevLvolSnapshot snapshots an lvol: the snapshot, read-only, takes the
// lvol's clusters and parent; the lvol, now a thin clone of it, keeps its
// name, UUID and bdev. It answers the snapshot's UUID; its refusals come as
// CodeInvalidParams with the errno's text (EINVAL, EEXIST, EBUSY, ENOMEM).
func bdevLvolSnapshot(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		LvolName     string `json:"lvol_name"`
		SnapshotName string `json:"snapshot_name"`
	}
	if !decodeParams(params, &p, "lvol_name", "snapshot_name") {
		return nil, errDecodeFailed
	}
	o, err := f.lvolLookupBdev(p.LvolName)
	if err != nil {
		return nil, err
	}
	s, ob := o.s, o.blob
	if err := lvsCheckName(s, p.SnapshotName); err != nil {
		return nil, lvsInvalid(lvErrno(err))
	}
	switch {
	case ob.readOnly:
		return nil, lvsInvalid(syscall.EINVAL)
	case o.busy():
		return nil, lvsInvalid(syscall.EBUSY)
	}
	img := s.img
	snap := lvsNewBlob(img, p.SnapshotName, 0)
	snap.thin, snap.readOnly, snap.clear = true, true, ob.clear
	// The snapshot takes what the lvol holds in memory, and the take writes
	// the lvol's metadata: a detach memory alone held is written.
	snap.clusters, snap.parent, snap.esnap = ob.clusters, ob.parent, o.esnap()
	after := *ob
	after.clusters, after.parent, after.esnap = make([]uint64, len(ob.clusters)), snap.id, ""
	if !lvsMdRoom(img, []*lvBlob{ob}, []*lvBlob{snap, &after}) {
		return nil, lvsInvalid(syscall.ENOMEM)
	}
	if err := f.lvsWrite(s); err != nil {
		return nil, lvsInvalid(syscall.EIO)
	}
	ob.clusters, ob.parent, ob.esnap, ob.thin = after.clusters, snap.id, "", true
	o.detachDirty = false
	s.snaps[snap.id] = true
	// The hold on an external snapshot passes to the snapshot.
	return f.lvsAddBlob(s, snap, o)
}

// bdevLvolClone makes a thin clone of a snapshot and answers its UUID; a
// clone of an lvol that is not read-only is refused as CodeInvalidParams
// with EINVAL's text.
func bdevLvolClone(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		SnapshotName string `json:"snapshot_name"`
		CloneName    string `json:"clone_name"`
	}
	if !decodeParams(params, &p, "snapshot_name", "clone_name") {
		return nil, errDecodeFailed
	}
	sl, err := f.lvolLookupBdev(p.SnapshotName)
	if err != nil {
		return nil, err
	}
	s, sb := sl.s, sl.blob
	if err := lvsCheckName(s, p.CloneName); err != nil {
		return nil, lvsInvalid(lvErrno(err))
	}
	switch {
	case !sb.readOnly:
		return nil, lvsInvalid(syscall.EINVAL)
	case sl.busy():
		return nil, lvsInvalid(syscall.EBUSY)
	}
	img := s.img
	c := lvsNewBlob(img, p.CloneName, uint64(len(sb.clusters)))
	c.thin, c.parent, c.clear = true, sb.id, sb.clear
	if !lvsMdRoom(img, nil, []*lvBlob{c}) {
		return nil, lvsInvalid(syscall.ENOMEM)
	}
	if err := f.lvsWrite(s); err != nil {
		return nil, lvsInvalid(syscall.EIO)
	}
	s.snaps[sb.id] = true
	return f.lvsAddBlob(s, c, nil)
}

// bdevLvolCloneBdev makes a thin clone of an external bdev, read through
// its UUID, and answers the clone's UUID. The clone claims the bdev
// read-many-write-none; when it cannot, the clone is degraded and has no
// bdev.
func bdevLvolCloneBdev(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Bdev      string `json:"bdev"`
		LvsName   string `json:"lvs_name"`
		CloneName string `json:"clone_name"`
	}
	if !decodeParams(params, &p, "bdev", "lvs_name", "clone_name") {
		return nil, errDecodeFailed
	}
	s := f.lvolMod().lvsByName(p.LvsName)
	if s == nil {
		return nil, errCode(codeInvalidParams, "lvs does not exist")
	}
	eb := f.lookupBdev(p.Bdev)
	if eb == nil || eb.removing {
		return nil, errCode(codeInvalidParams, "bdev does not exist")
	}
	if l := f.lvolMod().byBdev[eb]; l != nil && l.s == s {
		return nil, errCode(codeInvalidParams,
			"bdev is an lvol in same lvs as clone; use bdev_lvol_clone instead")
	}
	img := s.img
	if err := lvsCheckName(s, p.CloneName); err != nil {
		return nil, lvsInvalid(lvErrno(err))
	}
	size := eb.numBlocks * uint64(eb.blockSize)
	if size%img.clusterSize != 0 {
		return nil, lvsInvalid(syscall.EINVAL)
	}
	c := lvsNewBlob(img, p.CloneName, size/img.clusterSize)
	c.thin, c.esnap = true, eb.uuid
	if !lvsMdRoom(img, nil, []*lvBlob{c}) {
		return nil, lvsInvalid(syscall.ENOMEM)
	}
	if err := f.lvsWrite(s); err != nil {
		return nil, lvsInvalid(syscall.EIO)
	}
	return f.lvsAddBlob(s, c, nil)
}

// lvolAllocatedResult is bdev_lvol_get_allocated_clusters' answer.
type lvolAllocatedResult struct {
	UUID              string      `json:"uuid"`
	Alias             string      `json:"alias"`
	ClusterSize       uint64      `json:"cluster_size"`
	NumClusters       uint64      `json:"num_clusters"`
	AllocatedClusters uint64      `json:"allocated_clusters"`
	ExternalSnapshot  *string     `json:"external_snapshot"`
	IsDegraded        bool        `json:"is_degraded"`
	Ranges            [][2]uint64 `json:"ranges"`
	NextCluster       uint64      `json:"next_cluster"`
	More              bool        `json:"more"`
}

// lvolHasData is the lvol's clusters that hold data in it or in an ancestor
// snapshot (an ancestor counts below the size of every lvol between), and
// the external snapshot its chain ends in ("" for none).
func (l *lvol) lvolHasData() (*lvBits, string) {
	img, b := l.s.img, l.blob
	out := newLvBits(uint64(len(b.clusters)))
	limit := uint64(len(b.clusters))
	for cur := b; cur != nil; {
		limit = min(limit, uint64(len(cur.clusters)))
		for i := uint64(0); i < limit; i++ {
			if cur.clusters[i] != 0 {
				out.set(i, true)
			}
		}
		esnap := cur.esnap
		if cur == b {
			esnap = l.esnap()
		}
		if esnap != "" {
			return out, esnap
		}
		if cur.parent == 0 {
			break
		}
		cur = img.blobByID(cur.parent)
	}
	return out, ""
}

// bdevLvolGetAllocatedClusters answers one page of the clusters that hold
// data in the lvol or its ancestors: -ENODEV for no such lvol, -EBUSY while
// an operation runs on it or on a snapshot it descends from, -EINVAL for a
// bad page.
func bdevLvolGetAllocatedClusters(f *Fake, params json.RawMessage) (any, error) {
	p := struct {
		Name         string `json:"name"`
		StartCluster uint64 `json:"start_cluster"`
		MaxRanges    uint32 `json:"max_ranges"`
	}{MaxRanges: lvsRangesDefault}
	if !decodeParams(params, &p, "name") {
		return nil, errLvolEINVAL
	}
	l := f.lvolByName(p.Name)
	if l == nil {
		return nil, errno(syscall.ENODEV)
	}
	if l.chainBusy() {
		return nil, errno(syscall.EBUSY)
	}
	has, esnap := l.lvolHasData()
	if err := lvsPageCheck(has, p.StartCluster, p.MaxRanges); err != nil {
		return nil, err
	}
	r, next, more := lvRanges(has, p.StartCluster, p.MaxRanges)
	out := lvolAllocatedResult{UUID: l.blob.uuid, Alias: l.s.img.name + "/" + l.blob.name,
		ClusterSize: l.s.img.clusterSize, NumClusters: has.n, AllocatedClusters: has.count(),
		IsDegraded: l.isDegraded(), Ranges: r, NextCluster: next, More: more}
	if esnap != "" {
		out.ExternalSnapshot = &esnap
	}
	return out, nil
}

// lvolAllocate maps cluster i of the lvol to a new store cluster: -ENOSPC,
// with nothing mapped, when the store has no free cluster, or not the
// metadata pages the mapping takes (lvolMdNeed). room is the metadata pages
// left, which the mapping takes from.
func (f *Fake) lvolAllocate(l *lvol, i uint64, room *uint64) error {
	img, b := l.s.img, l.blob
	need := lvolMdNeed(b, i)
	if need > *room {
		return errno(syscall.ENOSPC)
	}
	c, _, ok := img.alloc()
	if !ok {
		return errno(syscall.ENOSPC)
	}
	b.clusters[i] = c
	*room -= need
	return nil
}

// lvolMdNeed is the metadata pages that mapping cluster i of blob b, which
// b does not map, takes: a new extent page, and a root page more when the
// extent table outgrows the blob's root chain.
func lvolMdNeed(b *lvBlob, i uint64) uint64 {
	if b.epAllocated(i / lvsExtentsPerPage) {
		return 0
	}
	before := b.mdPages()
	// A stand-in store cluster: mdPages asks only whether one is mapped.
	b.clusters[i] = 1
	need := b.mdPages() - before
	b.clusters[i] = 0
	return need
}

// lvolTakeCluster takes what a copy into cluster i of the lvol fills and
// maps with, before the copy reads, as the fork's bs_allocate_cluster
// claims the store cluster and the metadata page of an extent page not yet
// allocated: store cluster c, and the md metadata pages that mapping i
// takes (lvolMdNeed, which also counts the root page the extent table's
// growth takes), held in the store's mdHeld until lvolHydrateInsert maps i
// or lvolCopyRelease gives them back. -ENOSPC, with nothing taken, when the
// store has no free cluster or not those pages.
func lvolTakeCluster(l *lvol, i uint64) (c, md uint64, err error) {
	img := l.s.img
	md = lvolMdNeed(l.blob, i)
	if md > lvsMdLeft(img) {
		return 0, 0, errno(syscall.ENOSPC)
	}
	c, _, ok := img.alloc()
	if !ok {
		return 0, 0, errno(syscall.ENOSPC)
	}
	img.mdHeld += md
	return c, md, nil
}

// lvolCopyRelease gives back store cluster c and the md metadata pages that
// a copy took (lvolTakeCluster) and maps nothing with.
func lvolCopyRelease(img *lvsImage, c, md uint64) {
	img.used.set(c, false)
	img.mdHeld -= md
}

// lvsMdLeft is the metadata pages the store has left.
func lvsMdLeft(img *lvsImage) uint64 {
	used := img.usedMdPages()
	if used > img.mdLen {
		return 0
	}
	return img.mdLen - used
}

// lvolParentSource says whether cluster i of the lvol reads data from its
// parent (a cluster an ancestor snapshot maps, or one below the size of the
// external snapshot the chain ends in), and, when it reads the external
// snapshot, the blob that holds it.
func (l *lvol) lvolParentSource(i uint64) (bool, *lvBlob) {
	img, b := l.s.img, l.blob
	limit := uint64(len(b.clusters))
	if l.esnap() != "" {
		return i < limit, b
	}
	for id := b.parent; id != 0; {
		p := img.blobByID(id)
		if p == nil {
			return false, nil
		}
		limit = min(limit, uint64(len(p.clusters)))
		if i >= limit {
			return false, nil
		}
		if p.clusters[i] != 0 {
			return true, nil
		}
		if p.esnap != "" {
			return true, p
		}
		id = p.parent
	}
	return false, nil
}

// lvolEsnapRead is a read of the external snapshot that blob holds: -EIO when
// its bdev is being removed or fails the read.
func (f *Fake) lvolEsnapRead(s *lvstore, blob *lvBlob) error {
	h := s.lvolOf(blob)
	if h == nil || h.esnapGone || h.esnapDesc == nil {
		return errno(syscall.EIO)
	}
	if _, err := f.mediumOf(h.esnapDesc.b.name, ioRead); err != nil {
		return errno(syscall.EIO)
	}
	return nil
}

// lvolHydrateResult is bdev_lvol_hydrate's answer.
type lvolHydrateResult struct {
	ClusterSize         uint64 `json:"cluster_size"`
	StartCluster        uint64 `json:"start_cluster"`
	NumClusters         uint64 `json:"num_clusters"`
	UnallocatedClusters uint64 `json:"unallocated_clusters"`
}

// bdevLvolHydrate allocates every cluster of the range that the lvol does
// not map and whose parent holds data there; a range with no such cluster
// answers at once, with no read and no write, as the fork's walk copies
// nothing and closes a blob that is not dirty. Each cluster copied from the
// external snapshot counts one read on every bdev of the snapshot's stack
// (lvolEsnapStack). When a delay bdev of that stack has a read latency the
// call lasts that latency per cluster it copies from the external snapshot,
// its lvol busy meanwhile, and looks at each cluster as its walk reaches it
// (lvolHydrateSlow). Its errors are the errno as the code: -ENODEV, no such
// lvol or a degraded one; -EBUSY, an operation runs on it; -EINVAL, no
// parent, an empty range or one past the end; -EPERM, a read-only lvol;
// -ENOSPC, the store is full (the clusters done stay); -EIO, a read of the
// external snapshot or a write failed.
func bdevLvolHydrate(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name         string `json:"name"`
		StartCluster uint64 `json:"start_cluster"`
		NumClusters  uint64 `json:"num_clusters"`
	}
	if !decodeParams(params, &p, "name", "start_cluster", "num_clusters") {
		return nil, errLvolEINVAL
	}
	l := f.lvolByName(p.Name)
	if l == nil {
		return nil, errno(syscall.ENODEV)
	}
	b := l.blob
	end := p.StartCluster + p.NumClusters
	switch {
	case l.isDegraded():
		return nil, errno(syscall.ENODEV)
	case l.busy():
		return nil, errno(syscall.EBUSY)
	case p.NumClusters == 0 || end < p.StartCluster:
		return nil, errLvolEINVAL
	case b.parent == 0 && l.esnap() == "":
		return nil, errLvolEINVAL
	case b.readOnly:
		return nil, errno(syscall.EPERM)
	case end > uint64(len(b.clusters)):
		return nil, errLvolEINVAL
	}
	var copies []lvolCopy
	var esnap *lvBlob
	for i := p.StartCluster; i < end; i++ {
		if b.clusters[i] != 0 {
			continue
		}
		has, from := l.lvolParentSource(i)
		if !has {
			continue
		}
		copies = append(copies, lvolCopy{cluster: i, external: from != nil})
		if from != nil {
			esnap = from
		}
	}
	answer := func() any {
		res := lvolHydrateResult{ClusterSize: l.s.img.clusterSize, StartCluster: p.StartCluster,
			NumClusters: p.NumClusters}
		for i := p.StartCluster; i < end; i++ {
			if b.clusters[i] == 0 {
				res.UnallocatedClusters++
			}
		}
		return res
	}
	if len(copies) == 0 {
		return answer(), nil
	}
	stack := f.lvolEsnapStack(l.s, esnap)
	if lat := f.readLatency(stack); lat > 0 {
		return f.lvolHydrateSlow(l, p.StartCluster, end, esnap, stack, lat, answer), nil
	}
	if esnap != nil {
		if err := f.lvolEsnapRead(l.s, esnap); err != nil {
			return nil, err
		}
	}
	if err := f.lvsWrite(l.s); err != nil {
		return nil, err
	}
	room := lvsMdLeft(l.s.img)
	for _, c := range copies {
		if err := f.lvolAllocate(l, c.cluster, &room); err != nil {
			return nil, err
		}
		if c.external {
			countReads(stack, 1, l.s.img.clusterSize)
		}
	}
	return answer(), nil
}

// lvolCopy is a cluster a hydrate copies, and whether it reads the external
// snapshot (else an ancestor snapshot of the store maps it).
type lvolCopy struct {
	cluster  uint64
	external bool
}

// lvolHydrateSlow is a hydrate of [start, end) whose external snapshot
// (held by esnap) reads with latency lat. The lvol is busy from the call's
// start, and the call walks the range as the fork's hydrate does, one
// cluster after the other, looking at each one when the walk reaches it. A
// cluster that needs no copy then (the lvol maps it, a write having mapped
// it meanwhile, or its parent holds no data there) is passed at once, with
// no read. A copy first takes its store cluster and the metadata pages its
// mapping takes (lvolTakeCluster), before it reads, as the fork's does:
// when the store has no free cluster or not those pages, the call fails
// with -ENOSPC there, with no read and no wait. A cluster that an ancestor
// snapshot of the store maps is copied at once, as the fork reads it from
// the store's own base, past the delay bdev. One that the external snapshot
// holds is copied once lat passed since the copy from the external snapshot
// before it ended (the first: since the call's start), its store cluster
// and metadata pages in use meanwhile: the external snapshot's read,
// counted on each bdev of stack, then the cluster mapped
// (lvolHydrateInsert); a read that fails gives the cluster and the pages
// back, as the fork's does, and fails the call with -EIO. A store unloaded
// while the call runs (its base removed) fails the call with -EIO at its
// next poll, with nothing given back: the store's next load makes the
// clusters and the metadata pages in use again from the blobs' maps. The
// call answers once the walk passed the range's end, or with the error of
// the copy that failed (the clusters done stay).
func (f *Fake) lvolHydrateSlow(l *lvol, start, end uint64, esnap *lvBlob, stack []*bdev,
	lat time.Duration, answer func() any) *await {
	l.inFlight++
	img := l.s.img
	// next is the cluster the walk looks at; held, when not 0 (a metadata
	// cluster), is the store cluster that its copy from the external
	// snapshot took, with heldMd metadata pages, the copy to end at
	// base+lat.
	next, base := start, time.Now()
	var held, heldMd uint64
	wrote := false
	var failed error
	step := func(f *Fake) bool {
		for failed == nil && next < end {
			if l.s.gone {
				failed = errno(syscall.EIO)
				break
			}
			if held == 0 {
				has, from := l.lvolParentSource(next)
				switch {
				case l.blob.clusters[next] != 0 || !has:
				case from == nil:
					var c, md uint64
					if c, md, failed = lvolTakeCluster(l, next); failed == nil {
						failed = f.lvolHydrateInsert(l, next, c, md, &wrote)
					}
				default:
					held, heldMd, failed = lvolTakeCluster(l, next)
					continue
				}
				next++
				continue
			}
			due := base.Add(lat)
			if time.Now().Before(due) {
				return false
			}
			c, md := held, heldMd
			held, heldMd, base = 0, 0, due
			if failed = f.lvolEsnapRead(l.s, esnap); failed != nil {
				lvolCopyRelease(img, c, md)
				break
			}
			countReads(stack, 1, img.clusterSize)
			failed = f.lvolHydrateInsert(l, next, c, md, &wrote)
			next++
		}
		return true
	}
	// The walk starts as the call is handled, so that the copy of the
	// range's first cluster runs from the call's start.
	step(f)
	return &await{cond: step, done: func(*Fake, bool) (any, error) {
		l.inFlight--
		if failed != nil {
			return nil, failed
		}
		return answer(), nil
	}}
}

// lvolHydrateInsert maps cluster i of the lvol to store cluster c, which a
// slow hydrate's copy took with md metadata pages (lvolTakeCluster) and
// filled: the pages held go to the mapping, or back with c. A write that
// mapped i while the copy ran keeps its mapping: c is given back, as the
// fork's conditional insert gives the loser's cluster back. Else the
// store's metadata write comes first, once per call (wrote): when it fails,
// c is given back and the copy fails with -EIO. -ENOSPC, c given back, when
// the mapping now takes more pages than the copy held (the root chain's
// growth depends on the extent pages the lvol maps, which a write may have
// changed meanwhile) and the store has no more.
func (f *Fake) lvolHydrateInsert(l *lvol, i, c, md uint64, wrote *bool) error {
	img, b := l.s.img, l.blob
	img.mdHeld -= md
	if b.clusters[i] != 0 {
		img.used.set(c, false)
		return nil
	}
	if !*wrote {
		if err := f.lvsWrite(l.s); err != nil {
			img.used.set(c, false)
			return err
		}
		*wrote = true
	}
	if lvolMdNeed(b, i) > lvsMdLeft(img) {
		img.used.set(c, false)
		return errno(syscall.ENOSPC)
	}
	b.clusters[i] = c
	return nil
}

// lvolHydrateHeld is bdev_lvol_hydrate's heldHook: a call that a Fault
// delays or holds runs in dnv_tgt, and keeps its lvol busy, from its
// receipt until it is applied or dropped.
func lvolHydrateHeld(f *Fake, params json.RawMessage) func() {
	v, _ := paramValue(params, "name")
	name, _ := v.(string)
	l := f.lvolByName(name)
	if l == nil {
		return nil
	}
	l.inFlight++
	return func() { l.inFlight-- }
}

// lvolEsnapStack is the read stack (Fake.readStack) of the external
// snapshot that blob holds open, nil when it holds none.
func (f *Fake) lvolEsnapStack(s *lvstore, blob *lvBlob) []*bdev {
	if blob == nil {
		return nil
	}
	h := s.lvolOf(blob)
	if h == nil || h.esnapDesc == nil {
		return nil
	}
	return f.readStack(h.esnapDesc.b)
}

// bdevLvolDetachParentBdev makes an esnap clone a thin lvol without a parent
// and releases its claim on the external snapshot. With parent, the clone's
// external snapshot must be that id (case ignored), else -EINVAL; a thin
// lvol without a parent is detached already: the call writes a detach that
// memory alone holds (detachDirty) and writes nothing otherwise. As the
// fork does, the detach changes the lvol in memory first, then makes the
// sync's metadata write and, when that fails, the close's: when the close's
// succeeds the blob on the Medium is detached, when both fail the lvol is
// detached in memory alone; either way the call answers -EIO. The call on an
// lvol detached in memory alone makes the same two writes (the fork's sync,
// then its close, which writes the blob again while it is dirty): either
// one that succeeds writes the detach, and a sync's write that failed is
// the answer, -EIO, whatever the close's did. Its errors are
// the errno as the code: -ENODEV, no such lvol or a degraded one; -EINVAL, a
// clone of a snapshot or a thick lvol; -EBUSY, an operation runs on it;
// -EIO, the metadata write failed.
func bdevLvolDetachParentBdev(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name   string  `json:"name"`
		Parent *string `json:"parent"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errLvolEINVAL
	}
	l := f.lvolByName(p.Name)
	if l == nil {
		return nil, errno(syscall.ENODEV)
	}
	b := l.blob
	if p.Parent != nil && !l.isDegraded() && l.esnap() != "" && !strings.EqualFold(l.esnap(), *p.Parent) {
		return nil, errLvolEINVAL
	}
	switch {
	case l.isDegraded():
		return nil, errno(syscall.ENODEV)
	case l.busy():
		return nil, errno(syscall.EBUSY)
	case l.detachDirty:
		if err := f.lvsWrite(l.s); err != nil {
			if f.lvsWrite(l.s) == nil {
				l.writeDetach()
			}
			return nil, err
		}
		l.writeDetach()
		return true, nil
	case b.esnap == "" && b.parent == 0 && b.thin:
		return true, nil
	case b.esnap == "":
		return nil, errLvolEINVAL
	}
	if l.esnapDesc != nil {
		l.esnapDesc.close()
		l.esnapDesc = nil
	}
	l.esnapGone = false
	if err := f.lvsWrite(l.s); err != nil {
		if f.lvsWrite(l.s) != nil {
			l.detachDirty = true
		} else {
			b.esnap = ""
		}
		return nil, err
	}
	b.esnap = ""
	return true, nil
}

// bdevLvolSetParentBdev makes a thin lvol an esnap clone of an external bdev,
// read through its UUID, claimed read-many-write-none, as
// vbdev_lvol_set_external_parent does; the clusters the lvol holds stay.
// The lvol is looked up by its bdev (name or alias): -ENODEV as the code
// when there is none, a degraded lvol included. The rest come as
// CodeInvalidParams with the errno's text: ENODEV, no such parent bdev;
// EEXIST, that bdev is its parent already; EINVAL, the lvol's own bdev, a
// parent whose size is not whole clusters, or a thick lvol; EBUSY, an
// operation runs on it; EIO, the metadata write failed; the claim's error.
// The fork replaces the parent of an esnap clone and drops the snapshot of
// a clone; the agents set a parent only on a thin lvol with none, and the
// fake refuses a clone of a snapshot and a snapshot with EINVAL.
func bdevLvolSetParentBdev(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Lvol   string `json:"lvol_name"`
		Parent string `json:"parent_name"`
	}
	if !decodeParams(params, &p, "lvol_name", "parent_name") {
		return nil, errDecodeFailed
	}
	l := f.lvolByBdev(p.Lvol)
	if l == nil {
		return nil, errno(syscall.ENODEV)
	}
	eb := f.lookupBdev(p.Parent)
	if eb == nil || eb.removing {
		return nil, lvsInvalid(syscall.ENODEV)
	}
	b, img := l.blob, l.s.img
	switch {
	case eb == l.b:
		return nil, lvsInvalid(syscall.EINVAL)
	case (eb.numBlocks*uint64(eb.blockSize))%img.clusterSize != 0:
		return nil, lvsInvalid(syscall.EINVAL)
	case strings.EqualFold(l.esnap(), eb.uuid):
		return nil, lvsInvalid(syscall.EEXIST)
	case !b.thin, b.parent != 0, l.s.snaps[b.id]:
		return nil, lvsInvalid(syscall.EINVAL)
	case l.busy():
		return nil, lvsInvalid(syscall.EBUSY)
	}
	d, err := f.openBdev(eb.uuid, false, modLvol, func(*Fake) { l.esnapGone = true })
	if err == nil {
		if err = d.claim(claimReadManyWriteNone, modLvol); err != nil {
			d.close()
		}
	}
	if err != nil {
		return nil, lvsInvalid(lvErrno(err))
	}
	if err := f.lvsWrite(l.s); err != nil {
		d.close()
		return nil, lvsInvalid(syscall.EIO)
	}
	if l.esnapDesc != nil {
		l.esnapDesc.close()
	}
	b.esnap, l.esnapDesc, l.esnapGone, l.esnapMissing = eb.uuid, d, false, false
	l.detachDirty = false
	return true, nil
}

// WriteClusters plays writes to clusters of lvol (by its bdev's name or
// alias, its UUID, or lvs_name/lvol_name), in order: each cluster the lvol
// does not map gets a store cluster, as a first write allocates it (the
// data is not modelled). An error stops at the cluster that failed, those
// before it allocated: ENODEV for no such lvol or one without a bdev, EPERM
// for a read-only one, EINVAL for a cluster past its end, ENOSPC when the
// store has no free cluster or metadata page, EIO when the store is
// abandoned or its base fails the write.
func (f *Fake) WriteClusters(lvol string, clusters ...uint64) error {
	return f.lever("WriteClusters", true, func() error {
		l := f.lvolByName(lvol)
		if l == nil || l.b == nil {
			return errno(syscall.ENODEV)
		}
		b := l.blob
		if b.readOnly {
			return errno(syscall.EPERM)
		}
		if err := f.lvsWrite(l.s); err != nil {
			return err
		}
		room := lvsMdLeft(l.s.img)
		for _, i := range clusters {
			if i >= uint64(len(b.clusters)) {
				return errLvolEINVAL
			}
			if b.clusters[i] != 0 {
				continue
			}
			if err := f.lvolAllocate(l, i, &room); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetLvolBusy plays an operation in progress on lvol (a detach in flight,
// or a hydrate the test did not send): while busy, its delete, its
// snapshot, its clone, its hydrate, its detach and the reading of its
// allocated clusters, the delete of the snapshot it is the one clone of,
// the reading of the allocated clusters of every clone below it, and the
// unload and the destroy of its store, are refused with EBUSY as the fork
// refuses them. A hydrate call in flight keeps the lvol busy on its own;
// the lever's mark is apart from it.
func (f *Fake) SetLvolBusy(lvol string, busy bool) error {
	return f.lever("SetLvolBusy", true, func() error {
		l := f.lvolByName(lvol)
		if l == nil {
			return errno(syscall.ENODEV)
		}
		l.leverBusy = busy
		return nil
	})
}

// FailStoreWrites makes the next n metadata writes of the loaded store
// lvsName answer EIO, as a base that fails them does: a change that writes
// the store's metadata (an lvol's create, delete, snapshot, clone,
// hydrate, detach or parent set, a grow, the unload's clean state) fails
// with EIO; a detach makes the fork's two writes (the sync's, then the
// close's). ENODEV when no such store is loaded.
func (f *Fake) FailStoreWrites(lvsName string, n int) error {
	return f.lever("FailStoreWrites", true, func() error {
		s := f.lvolMod().lvsByName(lvsName)
		if s == nil {
			return errno(syscall.ENODEV)
		}
		s.failWrites = n
		return nil
	})
}

// The answers of ClusterReads.
const (
	// ClusterOwn is a cluster the lvol maps.
	ClusterOwn = "own"
	// ClusterParent is a cluster an ancestor snapshot maps or the external
	// snapshot covers: a read returns the parent's data.
	ClusterParent = "parent"
	// ClusterZeros is a cluster nothing maps: a read returns zeros.
	ClusterZeros = "zeros"
)

// ClusterReads says where a read of cluster of lvol (by its bdev's name or
// alias, its UUID, or lvs_name/lvol_name) finds its data, as the lvol holds
// it in memory: ClusterOwn, ClusterParent or ClusterZeros (a detached lvol's
// unmapped cluster reads zeros). ENODEV for no such lvol, EINVAL for a
// cluster past its end.
func (f *Fake) ClusterReads(lvol string, cluster uint64) (string, error) {
	var out string
	err := f.lever("ClusterReads", true, func() error {
		l := f.lvolByName(lvol)
		if l == nil {
			return errno(syscall.ENODEV)
		}
		if cluster >= uint64(len(l.blob.clusters)) {
			return errLvolEINVAL
		}
		switch has, _ := l.lvolParentSource(cluster); {
		case l.blob.clusters[cluster] != 0:
			out = ClusterOwn
		case has:
			out = ClusterParent
		default:
			out = ClusterZeros
		}
		return nil
	})
	return out, err
}

// LvolStore describes a store as a Medium holds it, for tests that look at
// what survives a restart: its name and UUID, whether its clean state is
// written, and its lvols' names in order.
type LvolStore struct {
	Name  string
	UUID  string
	Clean bool
	Lvols []string
}

// StoreOn is the store m holds, its lvols in the order made, and whether it
// holds one.
func (f *Fake) StoreOn(m *Medium) (LvolStore, bool) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	img, ok := mediumItem[*lvsImage](m, lvsMediumKey)
	if !ok {
		return LvolStore{}, false
	}
	out := LvolStore{Name: img.name, UUID: img.uuid, Clean: img.clean}
	for _, b := range img.blobs {
		out.Lvols = append(out.Lvols, b.name)
	}
	return out, true
}
