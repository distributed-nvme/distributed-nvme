package dnagent

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/bits"
	"sort"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// DiskMeta owns the dnv on-disk format of architecture.md [D13]: the 4 KiB
// header block, the two alternating volume-table slots, and the allocators
// derived from the table. It replaces LVM on the DN entirely — the on-disk
// table, not the agent's local store, is authoritative for extent placement,
// so a node that loses --local-store but keeps its disk recovers exactly the
// same layout.
//
// Every method loads lazily on first use and is safe for concurrent callers;
// every raw-device read, the load's and the check round's header read
// (ProbeHeader), goes through OsClient.ReadBlockDirect, so that no page cache
// answers it (DN18), and every write through OsClient.WriteBlock, which ends
// with a sync ([D13]).
type DiskMeta struct {
	oc   common.OsClient
	disk string

	// mu guards everything below. It is a leaf lock: the OS calls it covers
	// all carry the SH15 soft timeout, which bounds a block read or write
	// only until its syscall starts (readBlockDirect, writeBlock).
	mu sync.Mutex
	// loaded is set once a load succeeded; a load that fails is simply not
	// remembered, so the next call retries it and a transient read error
	// never latches. A header probe that finds the header changed clears it
	// (forgetLocked), so the next call reads the disk again.
	loaded bool
	// formatted distinguishes "the header magic is absent" (a blank disk,
	// which EnsureFormatted may format) from "the header is valid". A header
	// whose magic matches but whose version or CRC does not is neither: it
	// makes every method return an error, and is never overwritten.
	formatted bool
	// wants are the identities this agent serves the disk for, one per
	// disk node it converges: the (cluster_id, dn_id, extent_size) each DN
	// converge handed EnsureFormatted, keyed by its cluster and dn ids, none
	// until one has. They are desired state, not a result — EnsureFormatted
	// sets its DN's before it reads anything, so a converge whose header
	// read did not answer sets it all the same — and confirmedForLocked
	// compares the loaded header with the identity of the disk node a call
	// is made for at every hand-out of a record and every mutation. One per
	// disk node, so a converge of one disk node never changes what another's
	// sides may use (DN5).
	wants map[[2]uint64]diskIdentity
	hdr   *pb.DnDiskHeader
	table *pb.DnDiskTable
	seq   uint64
	// newestSlot is the slot the current table came from (-1 when the table
	// is the empty fresh-format one); the next save goes to the other slot.
	newestSlot int
	// diskSize is the raw byte size of the device, the only input to the
	// allocator the disk format itself does not carry; 0 until a DN converge
	// or probe has read it. The extent count is derived from it and the
	// *header's* extent_size, which is the authority ([D13]).
	diskSize uint64
}

// Envelope layout (the [D13] blocks of architecture.md, Disk node; all integers
// little-endian).
const (
	dnHeaderMagic = "DNVDISK1"
	dnTableMagic  = "DNVTABL1"
	// dnHeaderVersion is the format version this agent writes, and the one
	// version it reads. By the rule of the disk format (architecture.md,
	// [D13]), a disk keeps the version it was formatted with, since only the
	// format writes the header, so a build that writes a new version reads
	// every version a disk the build before it served can carry, and writes
	// a disk's table in that disk's version, or its release notes say that
	// disks are made again; a header whose magic matches but whose version
	// this build does not read is refused, never formatted over.
	dnHeaderVersion = 2

	// Header block: magic[0:8] version[8:12] len[12:16] proto[16:16+N]
	// crc[4092:4096] over bytes 0..4091.
	dnHeaderProtoOff = 16
	dnHeaderCrcOff   = common.DnHeaderSize - 4

	// Table slot: magic[0:8] uuid[8:16] seq[16:24] len[24:28] crc[28:32]
	// proto[32:32+N]. The CRC covers bytes 0..27 **and** the N proto bytes —
	// everything but the CRC field itself. Covering only the body would
	// leave `seq` unprotected, and a single flipped bit there could make the
	// stale slot outrank the live one and roll the whole volume table back.
	dnSlotProtoOff = 32
	dnSlotCrcOff   = 28
	dnSlotBlock    = 4096
)

func NewDiskMeta(oc common.OsClient, disk string) *DiskMeta {
	return &DiskMeta{oc: oc, disk: disk, newestSlot: -1,
		wants: make(map[[2]uint64]diskIdentity)}
}

// readBlockDirect / writeBlock bound every raw-device call by the soft
// timeout (architecture.md, Common validation; SH15), taken from
// agent.CmdCtx, the same bound the osBase wrappers put on their calls. Like
// that of any in-process OsClient call, the bound holds only until the
// syscall starts (SH15): it ends a wait for an OsClient slot, which would
// otherwise hold the DiskMeta mutex — and, through it, a converge pass — for
// as long as the slots stay taken, but a read or write the kernel holds
// returns only when the kernel does.
//
// readBlockDirect reads with O_DIRECT (OsClient.ReadBlockDirect): no page
// cache answers it, so it reads what the device holds now, which takes
// whole 4 KiB blocks at 4 KiB offsets. The kernel keeps the disk's cache
// while a side device holds the disk open, so a buffered read of a disk
// that fails every read can still answer, and one of a disk changed under
// the agent can answer with the old disk's blocks (DN18). The table's own
// writes end with a sync (writeBlock), so a direct read after them reads
// them. It reads only immutable fields, so a caller need not hold d.mu.
func (d *DiskMeta) readBlockDirect(
	ctx context.Context,
	offset uint64,
	length uint64,
) ([]byte, error) {
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	return d.oc.ReadBlockDirect(cctx, d.disk, offset, length)
}

func (d *DiskMeta) writeBlock(
	ctx context.Context,
	offset uint64,
	data []byte,
) error {
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	return d.oc.WriteBlock(cctx, d.disk, offset, data)
}

// ---------------------------------------------------------------------------
// Load
// ---------------------------------------------------------------------------

// load reads the header and, when it is valid, the newer of the two table
// slots, past the page cache (readBlockDirect): after ProbeHeader dropped a
// table for a header that changed, the cache can still hold the old disk's
// header and table, which a buffered read would load again (DN18). Rule 1: a
// header whose magic is absent means "unformatted"; a header whose magic
// matches but whose version or CRC does not is an error and is never
// overwritten.
func (d *DiskMeta) load(ctx context.Context) error {
	if d.loaded {
		return nil
	}
	raw, err := d.readBlockDirect(ctx, common.DnHeaderOffset,
		common.DnHeaderSize)
	if err != nil {
		return fmt.Errorf("reading the disk header: %w", err)
	}
	hdr, ok, err := parseDnHeader(raw)
	if err != nil {
		return err
	}
	if !ok {
		d.formatted = false
		d.hdr = nil
		d.table = &pb.DnDiskTable{}
		d.seq = 0
		d.newestSlot = -1
		d.loaded = true
		return nil
	}
	table, seq, slot, err := d.loadTable(ctx, hdr.GetFormatUuid())
	if err != nil {
		return err
	}
	d.formatted = true
	d.hdr = hdr
	d.table = table
	d.seq = seq
	d.newestSlot = slot
	d.loaded = true
	return nil
}

// loadTable returns the valid slot with the higher seq. Because the format
// writes slot A before the header, a valid header guarantees a valid slot:
// finding none means the table area is damaged, and that is an error, never a
// silently empty table — presenting one would hand out extents a live side
// still owns.
func (d *DiskMeta) loadTable(
	ctx context.Context,
	formatUuid uint64,
) (*pb.DnDiskTable, uint64, int, error) {
	best := (*pb.DnDiskTable)(nil)
	var bestSeq uint64
	bestSlot := -1
	for slot, offset := range dnSlotOffsets {
		table, seq, ok, err := d.readSlot(ctx, offset, formatUuid)
		if err != nil {
			return nil, 0, 0, err
		}
		if !ok {
			continue
		}
		if bestSlot < 0 || seq > bestSeq {
			best, bestSeq, bestSlot = table, seq, slot
		}
	}
	if bestSlot < 0 {
		return nil, 0, 0, fmt.Errorf(
			"corrupt volume table: neither slot is valid for format %016x",
			formatUuid)
	}
	return best, bestSeq, bestSlot, nil
}

var dnSlotOffsets = [2]uint64{
	common.DnTableSlotAOffset, common.DnTableSlotBOffset,
}

// readSlot fetches a slot's first block, validates the envelope, then pulls
// the remainder the length field asks for, in whole blocks, both past the
// page cache as load reads the header. ok is false for any slot that
// fails magic, format_uuid, CRC or the size bound — a torn or stale slot is
// simply not a candidate.
func (d *DiskMeta) readSlot(
	ctx context.Context,
	offset uint64,
	formatUuid uint64,
) (*pb.DnDiskTable, uint64, bool, error) {
	head, err := d.readBlockDirect(ctx, offset, dnSlotBlock)
	if err != nil {
		return nil, 0, false, fmt.Errorf(
			"reading the table slot at %d: %w", offset, err)
	}
	if string(head[0:8]) != dnTableMagic {
		return nil, 0, false, nil
	}
	if binary.LittleEndian.Uint64(head[8:16]) != formatUuid {
		// A slot from a previous format of this disk. The uuid is what makes
		// a stale slot with a higher seq lose.
		return nil, 0, false, nil
	}
	seq := binary.LittleEndian.Uint64(head[16:24])
	size := uint64(binary.LittleEndian.Uint32(head[24:28]))
	want := binary.LittleEndian.Uint32(head[28:32])
	if dnSlotProtoOff+size > common.DnTableSlotSize {
		return nil, 0, false, nil
	}

	body := head[dnSlotProtoOff:]
	if dnSlotProtoOff+size > uint64(len(head)) {
		rest, err := d.readBlockDirect(ctx, offset+dnSlotBlock,
			dnSlotRoundUp(dnSlotProtoOff+size)-dnSlotBlock)
		if err != nil {
			return nil, 0, false, fmt.Errorf(
				"reading the table slot at %d: %w", offset, err)
		}
		body = append(append([]byte{}, body...), rest...)
	}
	body = body[:size]
	if dnSlotCrc(head[:dnSlotCrcOff], body) != want {
		return nil, 0, false, nil
	}
	// A plain Unmarshal keeps every field this build does not know, and every
	// mutation writes a clone of the table it read, so a rewrite keeps them
	// as they were (DN5).
	table := &pb.DnDiskTable{}
	if err := proto.Unmarshal(body, table); err != nil {
		return nil, 0, false, nil
	}
	return table, seq, true, nil
}

// parseDnHeader validates the header block. ok is false — with no error —
// only when the magic is absent, i.e. the disk is unformatted. A header whose
// three layout fields — data_offset, clone_meta_offset and clone_meta_size —
// are not this build's constants is refused like one of a format version
// this build does not read (DN5; architecture.md, [D13]): every reader of the
// disk takes the layout from the constants, so a disk laid out otherwise
// would be read and written at the wrong places. It is never formatted over.
func parseDnHeader(raw []byte) (*pb.DnDiskHeader, bool, error) {
	if len(raw) < common.DnHeaderSize {
		return nil, false, fmt.Errorf(
			"short disk header: %d bytes", len(raw))
	}
	if string(raw[0:8]) != dnHeaderMagic {
		return nil, false, nil
	}
	version := binary.LittleEndian.Uint32(raw[8:12])
	if version != dnHeaderVersion {
		return nil, false, fmt.Errorf(
			"unsupported disk header: version is %d, want %d",
			version, dnHeaderVersion)
	}
	want := binary.LittleEndian.Uint32(raw[dnHeaderCrcOff:])
	if crc32.ChecksumIEEE(raw[:dnHeaderCrcOff]) != want {
		return nil, false, fmt.Errorf("corrupt header: crc mismatch")
	}
	size := uint64(binary.LittleEndian.Uint32(raw[12:16]))
	if dnHeaderProtoOff+size > uint64(dnHeaderCrcOff) {
		return nil, false, fmt.Errorf(
			"corrupt header: proto length %d out of range", size)
	}
	hdr := &pb.DnDiskHeader{}
	if err := proto.Unmarshal(
		raw[dnHeaderProtoOff:dnHeaderProtoOff+size], hdr); err != nil {
		return nil, false, fmt.Errorf("corrupt header: %w", err)
	}
	for _, field := range []struct {
		name      string
		got, want uint64
	}{
		{"data_offset", hdr.GetDataOffset(), common.DnDataOffset},
		{"clone_meta_offset", hdr.GetCloneMetaOffset(),
			common.DnCloneMetaOffset},
		{"clone_meta_size", hdr.GetCloneMetaSize(), common.DnCloneMetaSize},
	} {
		if field.got != field.want {
			return nil, false, fmt.Errorf(
				"unsupported disk header: %s is %d, want %d",
				field.name, field.got, field.want)
		}
	}
	return hdr, true, nil
}

// dnSlotCrc is the slot checksum: the envelope's leading fields followed by
// the serialized table.
func dnSlotCrc(envelope []byte, body []byte) uint32 {
	sum := crc32.NewIEEE()
	sum.Write(envelope)
	sum.Write(body)
	return sum.Sum32()
}

func dnSlotRoundUp(n uint64) uint64 {
	return ((n + dnSlotBlock - 1) / dnSlotBlock) * dnSlotBlock
}

// ---------------------------------------------------------------------------
// Format
// ---------------------------------------------------------------------------

// EnsureFormatted is the DN5 replacement: probe first, format only an
// unformatted disk, and never overwrite a foreign one. On a converged disk it
// issues zero writes (SH16).
//
// It records (clusterId, dnId, extentSize) as the identity this agent serves
// the disk for before it reads anything, so every later use of the table can
// be checked against it even when this call's own read did not answer
// (confirmedForLocked).
//
// mayFormat is asked only when the header is blank, before anything is
// written, and the disk is formatted only when it answers nil. The DN
// converge passes formatGate: a header can go blank under live side
// devices, or under sides the local store still holds once a reboot has
// taken their devices, and a fresh, empty table would hand their extents to
// the next side (DN5).
func (d *DiskMeta) EnsureFormatted(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	extentSize uint64,
	mayFormat func(context.Context) error,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wants[[2]uint64{clusterId, dnId}] = diskIdentity{
		clusterId: clusterId, dnId: dnId, extentSize: extentSize,
	}
	if err := d.load(ctx); err != nil {
		return err
	}
	if d.formatted {
		return d.confirmedForLocked(clusterId, dnId)
	}
	if extentSize == 0 {
		return fmt.Errorf("extent_size is 0")
	}
	if err := mayFormat(ctx); err != nil {
		return err
	}
	formatUuid, err := newFormatUuid()
	if err != nil {
		return err
	}
	hdr := &pb.DnDiskHeader{
		ClusterId:       clusterId,
		DnId:            dnId,
		ExtentSize:      extentSize,
		FormatUuid:      formatUuid,
		DataOffset:      common.DnDataOffset,
		CloneMetaOffset: common.DnCloneMetaOffset,
		CloneMetaSize:   common.DnCloneMetaSize,
	}
	block, err := buildDnHeader(hdr)
	if err != nil {
		return err
	}
	// **Slot A first, header second.** That ordering makes "a valid header
	// implies at least one valid table slot" an invariant of the format, so
	// a later load that finds a valid header and *no* valid slot knows it is
	// looking at corruption rather than at a fresh-format crash window — and
	// can refuse instead of silently presenting an empty table and handing
	// out extents that are already in use. A crash between the two writes
	// leaves a slot with no header: the disk reads as unformatted, and the
	// next format stamps a new uuid that makes the orphan slot inert.
	table := &pb.DnDiskTable{}
	if err := d.writeSlot(ctx, 0, formatUuid, 1, table); err != nil {
		return err
	}
	if err := d.writeBlock(ctx, common.DnHeaderOffset, block); err != nil {
		return fmt.Errorf("writing the disk header: %w", err)
	}
	d.formatted = true
	d.hdr = hdr
	d.table = table
	d.seq = 1
	d.newestSlot = 0
	return nil
}

func newFormatUuid() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, fmt.Errorf("generating a format uuid: %w", err)
	}
	// 0 is reserved: it is what an all-zero slot reads back as, so a slot
	// left over from a wiped header must never match a live format.
	value := binary.LittleEndian.Uint64(b[:])
	if value == 0 {
		value = 1
	}
	return value, nil
}

func buildDnHeader(hdr *pb.DnDiskHeader) ([]byte, error) {
	body, err := proto.Marshal(hdr)
	if err != nil {
		return nil, err
	}
	if dnHeaderProtoOff+len(body) > dnHeaderCrcOff {
		return nil, fmt.Errorf("disk header proto is %d bytes, too large",
			len(body))
	}
	block := make([]byte, common.DnHeaderSize)
	copy(block[0:8], dnHeaderMagic)
	binary.LittleEndian.PutUint32(block[8:12], dnHeaderVersion)
	binary.LittleEndian.PutUint32(block[12:16], uint32(len(body)))
	copy(block[dnHeaderProtoOff:], body)
	binary.LittleEndian.PutUint32(
		block[dnHeaderCrcOff:], crc32.ChecksumIEEE(block[:dnHeaderCrcOff]))
	return block, nil
}

// ---------------------------------------------------------------------------
// Save protocol (rule 3)
// ---------------------------------------------------------------------------

// diskIdentity is whose disk a [D13] header says this is.
type diskIdentity struct {
	clusterId  uint64
	dnId       uint64
	extentSize uint64
}

func headerIdentity(hdr *pb.DnDiskHeader) diskIdentity {
	return diskIdentity{
		clusterId:  hdr.GetClusterId(),
		dnId:       hdr.GetDnId(),
		extentSize: hdr.GetExtentSize(),
	}
}

func foreignDiskError(got diskIdentity, want diskIdentity) error {
	return fmt.Errorf(
		"foreign disk: cluster/dn/extent is %d/%d/%d, want %d/%d/%d",
		got.clusterId, got.dnId, got.extentSize,
		want.clusterId, want.dnId, want.extentSize)
}

// confirmedForLocked is DN5's identity check, and the gate of every use of
// the volume table as the disk node (clusterId, dnId)'s: handing out a record
// it already holds as much as every mutation, because an existing record's
// extents are that node's only if its table is. It compares the header the
// table was loaded under with the identity that disk node's converge asked
// for (wants), so it needs no read of its own: one header read that did not
// answer leaves the disk unconfirmed only until a later read of it — any
// call's — has answered, and a disk whose header names another cluster, dn
// or extent size is refused whether or not a check has answered. Each call
// names its own disk node — a side's, a migration's, a DN's — so the check
// holds whichever disk node converged last when an agent holds two (DN5).
// The caller has loaded the table.
//
// The gate lives here rather than in the caller because a failed DN converge
// does not stop the side converges that follow (DN19): without it a node
// pointed at another node's disk would report meta_info = RES_STATUS_ERROR
// and then build its devices over that disk's records anyway.
func (d *DiskMeta) confirmedForLocked(clusterId, dnId uint64) error {
	want, asked := d.wants[[2]uint64{clusterId, dnId}]
	switch {
	case !d.formatted:
		return fmt.Errorf("disk is not formatted")
	case !asked:
		return fmt.Errorf(
			"disk identity is not confirmed for disk node %d/%d; "+
				"refusing to use its volume table", clusterId, dnId)
	case headerIdentity(d.hdr) != want:
		return foreignDiskError(headerIdentity(d.hdr), want)
	}
	return nil
}

// confirmedOwnerLocked is the disk node the header names, when that disk
// node's converge asked for this disk (confirmedForLocked); ok is false on
// an unformatted disk or one no converge asked for. The caller has loaded
// the table.
func (d *DiskMeta) confirmedOwnerLocked() (uint64, uint64, bool) {
	if !d.formatted {
		return 0, 0, false
	}
	c, n := d.hdr.GetClusterId(), d.hdr.GetDnId()
	if d.confirmedForLocked(c, n) != nil {
		return 0, 0, false
	}
	return c, n, true
}

// forgetLocked drops the loaded table, so the next call re-reads the disk
// instead of serving a table the device may no longer hold (DN18). Until that
// read has answered, nothing is handed out or written: every gate runs after
// a load.
func (d *DiskMeta) forgetLocked() {
	d.loaded = false
	d.formatted = false
	d.hdr = nil
	d.table = &pb.DnDiskTable{}
	d.seq = 0
	d.newestSlot = -1
}

// save persists next into the slot that is *not* the newest valid one, at
// seq+1, and commits it in memory only once the write succeeded. A torn write
// can therefore only damage the older slot; the newest valid table is never
// touched. On failure the in-memory state stays at the old table.
func (d *DiskMeta) save(ctx context.Context, next *pb.DnDiskTable) error {
	slot := 0
	if d.newestSlot == 0 {
		slot = 1
	}
	seq := d.seq + 1
	if err := d.writeSlot(
		ctx, slot, d.hdr.GetFormatUuid(), seq, next); err != nil {
		return err
	}
	d.table = next
	d.seq = seq
	d.newestSlot = slot
	return nil
}

func (d *DiskMeta) writeSlot(
	ctx context.Context,
	slot int,
	formatUuid uint64,
	seq uint64,
	table *pb.DnDiskTable,
) error {
	body, err := proto.Marshal(table)
	if err != nil {
		return err
	}
	if uint64(dnSlotProtoOff+len(body)) > common.DnTableSlotSize {
		return fmt.Errorf("volume table is %d bytes, over the %d slot size",
			dnSlotProtoOff+len(body), common.DnTableSlotSize)
	}
	block := make([]byte, dnSlotRoundUp(uint64(dnSlotProtoOff+len(body))))
	copy(block[0:8], dnTableMagic)
	binary.LittleEndian.PutUint64(block[8:16], formatUuid)
	binary.LittleEndian.PutUint64(block[16:24], seq)
	binary.LittleEndian.PutUint32(block[24:28], uint32(len(body)))
	binary.LittleEndian.PutUint32(
		block[dnSlotCrcOff:], dnSlotCrc(block[:dnSlotCrcOff], body))
	copy(block[dnSlotProtoOff:], body)
	if err := d.writeBlock(ctx, dnSlotOffsets[slot], block); err != nil {
		return fmt.Errorf("writing table slot %d: %w", slot, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Queries
// ---------------------------------------------------------------------------

// Describe is the meta_info details string (architecture.md,
// Live-state reporting).
func (d *DiskMeta) Describe() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.describeLocked()
}

func (d *DiskMeta) describeLocked() string {
	if !d.formatted {
		return "unformatted"
	}
	counts := d.countsLocked()
	return fmt.Sprintf(
		"seq=%d sides=%d clone_metas=%d free_ext=%d free_meta_units=%d"+
			" provisioning=%d",
		d.seq, counts.sideRecs, len(d.table.GetCloneMetaList()),
		counts.freeExt, counts.freeUnits, d.provisioningSideCntLocked())
}

// tableCounts is the numbers of the table in memory. The meta row's text
// (describeLocked) and the disk counts (Counts) both read them through
// countsLocked, so the text and the numbers are one computation.
type tableCounts struct {
	// totalExt is the data area's extents (extentCntLocked).
	totalExt uint64
	// freeExt is the extents of the data area no side record holds.
	freeExt uint64
	// sideRecs is the side records the table holds.
	sideRecs uint64
	// freeUnits is the clone-metadata units no record holds.
	freeUnits uint64
}

func (d *DiskMeta) countsLocked() tableCounts {
	return tableCounts{
		totalExt:  d.extentCntLocked(),
		freeExt:   d.freeExtCnt(),
		sideRecs:  uint64(len(d.table.GetSideList())),
		freeUnits: d.freeUnitCnt(),
	}
}

// Counts is the disk counts (DN18) of the dn (clusterId, dnId) whose request
// names ptrs, read from memory: nil unless the table in memory was loaded
// under a header this node has confirmed for exactly that dn (confirmedForLocked)
// and a read of the disk's size has answered (SetDiskSize). Without the
// confirmation the numbers would not be this dn's, and without the size the
// extent counts would read as zero rather than as unknown. side_recs_match
// compares the side records with ptrs by sp and side id (sideRecsMatch). It
// reads nothing: the caller sends the counts beside the meta row of the read
// it has just made.
func (d *DiskMeta) Counts(
	clusterId uint64,
	dnId uint64,
	ptrs []*pb.SidePointer,
) *pb.DnInfo_DiskCounts {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.confirmedForLocked(clusterId, dnId) != nil || d.diskSize == 0 {
		return nil
	}
	counts := d.countsLocked()
	return &pb.DnInfo_DiskCounts{
		TotalExtCnt:   counts.totalExt,
		FreeExtCnt:    counts.freeExt,
		SideRecCnt:    counts.sideRecs,
		FreeMetaUnits: counts.freeUnits,
		SideRecsMatch: sideRecsMatch(d.table.GetSideList(), ptrs),
	}
}

// sideRecsMatch reports whether the side records name exactly the sides ptrs
// names, keyed as the sweep keys a side (knownSides): by sp id and side id,
// whatever the leg id.
func sideRecsMatch(
	recs []*pb.DnDiskTable_SideRecord,
	ptrs []*pb.SidePointer,
) bool {
	want := make(map[[2]uint64]struct{}, len(ptrs))
	for _, ptr := range ptrs {
		want[[2]uint64{ptr.GetSpId(), ptr.GetSideId()}] = struct{}{}
	}
	have := make(map[[2]uint64]struct{}, len(recs))
	for _, rec := range recs {
		key := [2]uint64{rec.GetSpId(), rec.GetSideId()}
		if _, ok := want[key]; !ok {
			return false
		}
		have[key] = struct{}{}
	}
	return len(have) == len(want)
}

// provisioningSideCntLocked counts the sides whose DN9 zeroing has not
// finished — the meta_info half of the per-side "zeroing k/n MiB" detail
// (DN18). It is appended to Describe rather than folded into
// sides=%d so an operator can tell "this DN carries 12 sides" from "3 of them
// are still being provisioned" at a glance.
func (d *DiskMeta) provisioningSideCntLocked() uint64 {
	var cnt uint64
	for _, rec := range d.table.GetSideList() {
		if !sideFullyZeroed(rec) {
			cnt++
		}
	}
	return cnt
}

// ProbeHeader re-reads only the 4 KiB header — cheap enough for the reads the
// health rounds start, at any interval — and verifies magic, version, CRC,
// the three layout fields against this build's constants (parseDnHeader)
// and identity.
//
// What it reads is also this cache's view of the disk (DN18). A header that
// is not the one the table in memory was loaded under — blank, corrupt, of
// another layout, or valid with another identity or another format — drops
// that table, so the next call re-reads the disk rather than serving the old
// extent map. A read that did not answer changes nothing: it says nothing
// about what the disk holds. The probe confirms nothing itself; its lazy load
// is one more read that confirmedForLocked can compare.
func (d *DiskMeta) ProbeHeader(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	extentSize uint64,
) (string, error) {
	// With O_DIRECT: the check round reads the disk itself, not the page
	// cache a side device keeps alive, so a disk that fails its reads reads
	// in error here (DN18). The read comes before d.mu: once started it
	// waits for as long as the disk holds the IO, and a lookup of the table
	// in memory need not wait with it.
	raw, err := d.readBlockDirect(ctx, common.DnHeaderOffset,
		common.DnHeaderSize)
	if err != nil {
		return "", fmt.Errorf("reading the disk header: %w", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// The lazy load populates the table counts Describe reports. It writes
	// nothing, so the read a round starts mutates no object of the node
	// (DN16, SH29); what it can change is this cache (below).
	if err := d.load(ctx); err != nil {
		return "", err
	}
	hdr, ok, err := parseDnHeader(raw)
	if err != nil {
		d.forgetLocked()
		return "", err
	}
	if !ok {
		if d.formatted {
			d.forgetLocked()
		}
		return "", fmt.Errorf("unformatted disk")
	}
	changed := !d.formatted || !proto.Equal(hdr, d.hdr)
	if changed {
		d.forgetLocked()
	}
	want := diskIdentity{
		clusterId: clusterId, dnId: dnId, extentSize: extentSize,
	}
	if got := headerIdentity(hdr); got != want {
		return "", foreignDiskError(got, want)
	}
	if changed {
		return "", fmt.Errorf(
			"disk re-formatted under the agent (format %016x); "+
				"its volume table is re-read on the next call",
			hdr.GetFormatUuid())
	}
	return d.describeLocked(), nil
}

// LookupSide / LookupCloneMeta return the live record, whoever's disk it is;
// no path of the agent hands a side's record out through LookupSide: the
// converge, the probe, the zeroing loop and a read's verdicts
// (zeroingVerdict, rowVerdict) read the record through LookupConfirmedSide
// (DN5). A load failure is
// reported as an error and never collapsed into "absent" — a caller must be
// able to tell an unreadable disk from a side that was never allocated.
// Records are never mutated in place — every mutator saves a clone — so a
// returned pointer is safe to read but goes stale after the next write;
// re-look-up rather than caching one across a mutation.
func (d *DiskMeta) LookupSide(
	ctx context.Context,
	spId uint64,
	sideId uint64,
) (*pb.DnDiskTable_SideRecord, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return nil, false, err
	}
	rec := findSide(d.table, spId, sideId)
	if rec == nil {
		return nil, false, nil
	}
	return rec, true, nil
}

// LookupConfirmedSide is LookupSide for a caller that acts on the record as
// this node's: a record is handed out only from a table whose header this
// node has confirmed (confirmedForLocked), and one the table holds on a disk it
// has not is an error, exactly as AllocSide's hand-out is. A table that holds
// no such record answers "absent", whoever's disk it is: there is nothing to
// hand out. The side converge's first look at the record and the side probe
// read the counts they report through it, so another node's record fills no
// count the worker's flip reads; DN9's zeroing loop reads its batches through
// it, so a header that turns into another node's under a running loop stops
// the batches instead of zeroing from that node's count; the side verdict
// reads it to judge whether zeroing should be running at all.
func (d *DiskMeta) LookupConfirmedSide(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
) (*pb.DnDiskTable_SideRecord, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return nil, false, err
	}
	rec := findSide(d.table, spId, sideId)
	if rec == nil {
		return nil, false, nil
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return nil, false, err
	}
	return rec, true, nil
}

func (d *DiskMeta) LookupCloneMeta(
	ctx context.Context,
	spId uint64,
	migrId uint64,
) (*pb.DnDiskTable_CloneMetaRecord, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return nil, false, err
	}
	rec := findCloneMeta(d.table, spId, migrId)
	if rec == nil {
		return nil, false, nil
	}
	return rec, true, nil
}

// SideRecords / CloneMetaRecords are snapshots for the DN6 orphan sweep.
func (d *DiskMeta) SideRecords(
	ctx context.Context,
) ([]*pb.DnDiskTable_SideRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return nil, err
	}
	out := make([]*pb.DnDiskTable_SideRecord, 0,
		len(d.table.GetSideList()))
	out = append(out, d.table.GetSideList()...)
	return out, nil
}

func (d *DiskMeta) CloneMetaRecords(
	ctx context.Context,
) ([]*pb.DnDiskTable_CloneMetaRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return nil, err
	}
	out := make([]*pb.DnDiskTable_CloneMetaRecord, 0,
		len(d.table.GetCloneMetaList()))
	out = append(out, d.table.GetCloneMetaList()...)
	return out, nil
}

// Identity is the (cluster_id, dn_id) of a **confirmed** disk; ok is false on
// an unloaded, unformatted or foreign one, or before any DN converge has said
// whose disk this is (confirmedForLocked). It reads nothing: a table no read has
// loaded yet is unconfirmed. It is what lets a record found by the orphan
// sweep be turned back into a dm device name — and, because the sweep both
// removes dm devices and frees records, requiring the confirmation here is
// what keeps the sweep off a foreign disk.
func (d *DiskMeta) Identity() (uint64, uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.loaded {
		return 0, 0, false
	}
	return d.confirmedOwnerLocked()
}

// SetDiskSize tells the allocator how big the raw device is; the DN converge
// and probe pass it the size they already read (Dm.DiskSizes). An allocation
// attempted before it is an error rather than a silent overrun.
func (d *DiskMeta) SetDiskSize(diskSize uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.diskSize = diskSize
}

// extentCntLocked is the number of extents the data area holds: the raw size
// minus the fixed prefix, divided by the header's extent_size.
func (d *DiskMeta) extentCntLocked() uint64 {
	extentSize := d.hdr.GetExtentSize()
	if !d.formatted || extentSize == 0 || d.diskSize <= common.DnDataOffset {
		return 0
	}
	return (d.diskSize - common.DnDataOffset) / extentSize
}

func findSide(
	table *pb.DnDiskTable,
	spId uint64,
	sideId uint64,
) *pb.DnDiskTable_SideRecord {
	for _, rec := range table.GetSideList() {
		if rec.GetSpId() == spId && rec.GetSideId() == sideId {
			return rec
		}
	}
	return nil
}

func findCloneMeta(
	table *pb.DnDiskTable,
	spId uint64,
	migrId uint64,
) *pb.DnDiskTable_CloneMetaRecord {
	for _, rec := range table.GetCloneMetaList() {
		if rec.GetSpId() == spId && rec.GetMigrId() == migrId {
			return rec
		}
	}
	return nil
}

func runTotal(rec *pb.DnDiskTable_SideRecord) uint64 {
	var total uint64
	for _, run := range rec.GetRunList() {
		total += run.GetCount()
	}
	return total
}

// ---------------------------------------------------------------------------
// The zeroed prefix — the side-provisioning record of architecture.md,
// Side provisioning protocol ([D15])
//
// A side zeroes a prefix of itself: its first zero_bytes bytes, the length to
// zero the sp worker sends in side_conf.zero_bytes and AllocSide writes into
// the record. Byte i of the side is byte i of its DnSideName dm-linear, a
// gap-free concatenation of the record's run_list in order (sideRunSectors +
// sideDmConverged), so one `blkdiscard --zeroout` covers a whole batch however
// fragmented the physical placement is.
//
// zeroed_bytes counts the bytes zeroed from the side's start. Every batch
// starts at that count and SetSideZeroed advances it only from where it
// stands, so what is zeroed is always the prefix [0, zeroed_bytes) and the
// stored count is the zeroing loop's cursor.
//
// The helpers are free functions on the record rather than DiskMeta methods so
// the converge, the probe and the zeroing loop can all work off one
// LookupConfirmedSide snapshot without re-taking d.mu.
// ---------------------------------------------------------------------------

// sideZeroBytes is the record's length to zero, fixed at allocation —
// SideInfo.zero_bytes once a record exists.
func sideZeroBytes(rec *pb.DnDiskTable_SideRecord) uint64 {
	return rec.GetZeroBytes()
}

// sideZeroedBytes is SideInfo.zeroed_bytes: how many bytes from the side's
// start are already zeroed.
func sideZeroedBytes(rec *pb.DnDiskTable_SideRecord) uint64 {
	return rec.GetZeroedBytes()
}

// sideFullyZeroed is the export gate's local half (architecture.md,
// Side provisioning protocol; the gate step of dnagent.md DN9): the record's
// whole length to zero is zeroed. The agent trusts its own count over the
// request's provisioned flag, because the disk is authoritative ([D13]) and
// the etcd flag is a gate, never evidence of zeroing still to do; the one
// exception, a short count under the flag, is written up to the length
// before this gate is read (ensureSideDev; dnagent.md DN9, row 5). A length
// of zero never reads as done: AllocSide writes none, and zero of zero must
// not open the gate.
func sideFullyZeroed(rec *pb.DnDiskTable_SideRecord) bool {
	zero := sideZeroBytes(rec)
	return zero > 0 && sideZeroedBytes(rec) == zero
}

// sideNextZeroBatch is the zeroing loop's cursor: the next batch starts at the
// stored count and covers at most batch bytes, never past the record's length
// to zero. ok is false when nothing is left to zero, a record whose length is
// zero included.
func sideNextZeroBatch(
	rec *pb.DnDiskTable_SideRecord,
	batch uint64,
) (from uint64, count uint64, ok bool) {
	zero := sideZeroBytes(rec)
	from = sideZeroedBytes(rec)
	if from >= zero {
		return 0, 0, false
	}
	return from, min(batch, zero-from), true
}

// ---------------------------------------------------------------------------
// Allocation (rule 4). The free maps are derived from the table on load and
// never persisted.
// ---------------------------------------------------------------------------

// AllocSide returns the side's existing record, or allocates one. Resize is
// out of scope: an existing record whose extent total disagrees with the
// request is an error, and so is one whose length to zero disagrees with
// zeroBytes — the length is fixed at allocation, like the extents. The
// existing record passes the same identity gate as a new one
// (confirmedForLocked): its extents are this node's only if its table is.
func (d *DiskMeta) AllocSide(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
	extCnt uint64,
	zeroBytes uint64,
) (*pb.DnDiskTable_SideRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return nil, err
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return nil, err
	}
	if rec := findSide(d.table, spId, sideId); rec != nil {
		if err := sideRecordAgrees(rec, extCnt, zeroBytes); err != nil {
			return nil, err
		}
		return rec, nil
	}
	runs, err := d.planSideLocked(extCnt, zeroBytes)
	if err != nil {
		return nil, err
	}
	// zeroed_bytes is left 0 (the allocation step of dnagent.md DN9), which
	// proto3 does not serialize, so "nothing zeroed yet" costs nothing in
	// every slot write that follows.
	//
	// This literal is also where the [D15] invariant is enforced: **zeroed is a
	// property of the side's ALLOCATION, not of the disk extent**. Extents
	// freed and reallocated to a new side start with nothing zeroed again,
	// whatever happened to them before, because this constructor is the only
	// code that can put extents into a record (an existing record's runs are
	// never changed — a resize is rejected above) and FreeSide deletes
	// records whole rather than blanking fields. A recycled extent therefore
	// cannot inherit a previous side's zeroed count.
	rec := &pb.DnDiskTable_SideRecord{
		SpId:      spId,
		SideId:    sideId,
		RunList:   runs,
		ZeroBytes: zeroBytes,
	}
	next := proto.Clone(d.table).(*pb.DnDiskTable)
	next.SideList = append(next.SideList, rec)
	if err := d.save(ctx, next); err != nil {
		return nil, err
	}
	// The saved copy is the one the table now holds.
	return findSide(d.table, spId, sideId), nil
}

// sideRecordAgrees is AllocSide's check of an existing record against the
// request: its extent total and its length to zero are both fixed at
// allocation (DN9).
func sideRecordAgrees(
	rec *pb.DnDiskTable_SideRecord,
	extCnt uint64,
	zeroBytes uint64,
) error {
	if got := runTotal(rec); got != extCnt {
		return fmt.Errorf("allocated %d extents, want %d", got, extCnt)
	}
	if got := sideZeroBytes(rec); got != zeroBytes {
		return fmt.Errorf(
			"allocated with zero_bytes %d, want %d", got, zeroBytes)
	}
	return nil
}

// planSideLocked is AllocSide's decision for a side with no record: the runs
// a new record would take, or why there is none. It writes nothing.
func (d *DiskMeta) planSideLocked(
	extCnt uint64,
	zeroBytes uint64,
) ([]*pb.DnDiskTable_ExtentRun, error) {
	if extCnt == 0 {
		return nil, fmt.Errorf("ext_cnt is 0")
	}
	// The side conf gate (DN8) refuses both before a request is stored; these
	// keep a record that could never finish, or that zeroes past its own
	// extents, off the disk whatever the caller checked.
	if zeroBytes == 0 {
		return nil, fmt.Errorf("zero_bytes is 0")
	}
	if hi, sideBytes := bits.Mul64(
		extCnt, d.hdr.GetExtentSize()); hi == 0 && zeroBytes > sideBytes {
		return nil, fmt.Errorf(
			"zero_bytes %d exceeds the side's %d bytes", zeroBytes, sideBytes)
	}
	runs, err := allocRuns(d.freeExtentMap(), d.extentCntLocked(), extCnt)
	if err != nil {
		return nil, fmt.Errorf("allocating %d extents: %w", extCnt, err)
	}
	return runs, nil
}

// SideAllocRefusal is AllocSide's answer for a side, read without the
// allocation: nil when AllocSide would return a record — the side's existing
// one, whose extents and length to zero agree, or a new one it can allocate
// — and the error AllocSide would return otherwise, an unreadable or
// unconfirmed disk included. The side's verdict reads it to name a side whose
// record a re-sent request would build, and no side a re-send cannot cure
// (DN16).
func (d *DiskMeta) SideAllocRefusal(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
	extCnt uint64,
	zeroBytes uint64,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return err
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return err
	}
	if rec := findSide(d.table, spId, sideId); rec != nil {
		return sideRecordAgrees(rec, extCnt, zeroBytes)
	}
	_, err := d.planSideLocked(extCnt, zeroBytes)
	return err
}

// SetSideZeroed advances a side's zeroed count to `to` once the batch of bytes
// [from, to) is zeroed — the zeroing step of dnagent.md DN9, run once per
// completed batch. Persisting it *after* the `blkdiscard --zeroout` returned
// is what makes an interrupted batch simply re-run: the count stays where it
// was, so the next pass redoes the batch rather than leaving a hole nobody
// knows about.
//
// The zeroed bytes stay a prefix of the side. A batch that ends past the
// record's length to zero, or that starts above the count and so would leave
// a gap of bytes no batch zeroed, is one the caller computed against a stale
// record — one whose side was freed and reallocated meanwhile, say — and is
// refused before any write. An empty batch, or one that ends at or below the
// count, is a no-op that issues no write, which is what makes a restart's
// replay free (SH16).
func (d *DiskMeta) SetSideZeroed(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
	from uint64,
	to uint64,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return err
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return err
	}
	rec := findSide(d.table, spId, sideId)
	if rec == nil {
		return fmt.Errorf("no allocation record for side %016x-%016x",
			spId, sideId)
	}
	zero, zeroed := sideZeroBytes(rec), sideZeroedBytes(rec)
	if from > to || to > zero {
		return fmt.Errorf(
			"zeroed range [%d,%d) is outside the side's %d bytes to zero",
			from, to, zero)
	}
	if from == to || to <= zeroed {
		return nil
	}
	if from > zeroed {
		return fmt.Errorf(
			"zeroed range [%d,%d) leaves a gap after the %d bytes "+
				"already zeroed", from, to, zeroed)
	}
	next := proto.Clone(d.table).(*pb.DnDiskTable)
	findSide(next, spId, sideId).ZeroedBytes = to
	return d.save(ctx, next)
}

// FreeSide is idempotent: an absent record issues no write.
func (d *DiskMeta) FreeSide(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return err
	}
	if !d.formatted || findSide(d.table, spId, sideId) == nil {
		return nil
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return err
	}
	next := proto.Clone(d.table).(*pb.DnDiskTable)
	kept := next.SideList[:0]
	for _, rec := range next.GetSideList() {
		if rec.GetSpId() == spId && rec.GetSideId() == sideId {
			continue
		}
		kept = append(kept, rec)
	}
	next.SideList = kept
	return d.save(ctx, next)
}

// AllocCloneMeta reserves a contiguous run of DnCloneMetaUnit units for one
// migration's dm-clone metadata, as many units as the caller asks: the
// migration's count by the shared formula (migrMetaUnits; architecture.md,
// Metadata units). The first 8 KiB of a freshly chosen slot is zeroed
// **before** the record is persisted (DN13): without it stale bytes in those
// units would be misparsed as a valid dm-clone superblock. A crash after the
// zeroing but before the record leaves the units free and re-zeroed next
// time; a crash after the record means the slot is already clean.
//
// An area with no free run long enough for the request answers with a
// wrapped noFreeRunError (isNoFreeRun): the units are held by other
// migrations, or free only in runs too short, which is a wait the caller
// reports as provisioning (DN13). Every other refusal is a plain error.
//
// An existing record passes the same identity gate as a new one, exactly as
// AllocSide's does (confirmedForLocked): its slot is this node's only if its
// table is. Gated differently from the side record, it could be refused in
// a converge that got past the side record: that pass would stop at its run,
// before the side zeroes or at DN13 step 2, and a destination whose dm-clone
// is not built yet could not build while the refusal lasts. A dm-clone that
// serves keeps serving either way (migrDstStopped).
func (d *DiskMeta) AllocCloneMeta(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
	units uint64,
) (*pb.DnDiskTable_CloneMetaRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	have, start, err := d.gateCloneMetaLocked(ctx, clusterId, dnId, spId, migrId, units)
	if err != nil || have != nil {
		return have, err
	}
	if err := d.zeroCloneMetaHead(ctx, start); err != nil {
		return nil, err
	}
	rec := &pb.DnDiskTable_CloneMetaRecord{
		SpId:      spId,
		MigrId:    migrId,
		UnitStart: start,
		UnitCount: units,
	}
	next := proto.Clone(d.table).(*pb.DnDiskTable)
	next.CloneMetaList = append(next.CloneMetaList, rec)
	if err := d.save(ctx, next); err != nil {
		return nil, err
	}
	return findCloneMeta(d.table, spId, migrId), nil
}

// HeldCloneMeta is AllocCloneMeta with nothing allocated, zeroed or saved:
// the record AllocCloneMeta hands back, behind the gates it applies first, in
// their order and texts (gateCloneMetaLocked), and, where it would take a new
// run, an error saying that no run is held for this migration. A read-only
// pass reads DN13 step (2) through it (migrMetaRead), so it refuses where the
// converge's step refuses.
func (d *DiskMeta) HeldCloneMeta(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
	units uint64,
) (*pb.DnDiskTable_CloneMetaRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	have, _, err := d.gateCloneMetaLocked(ctx, clusterId, dnId, spId, migrId, units)
	switch {
	case err != nil:
		return nil, err
	case have == nil:
		return nil, fmt.Errorf(
			"no clone-metadata run is held for migration %d", migrId)
	}
	return have, nil
}

// gateCloneMetaLocked is every decision AllocCloneMeta takes before it
// writes, in its order: the table loaded, the identity gate
// (confirmedForLocked), a count above zero, then the plan (planCloneMetaLocked).
func (d *DiskMeta) gateCloneMetaLocked(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
	units uint64,
) (*pb.DnDiskTable_CloneMetaRecord, uint64, error) {
	if err := d.load(ctx); err != nil {
		return nil, 0, err
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return nil, 0, err
	}
	if units == 0 {
		return nil, 0, fmt.Errorf("clone metadata size is 0 units")
	}
	return d.planCloneMetaLocked(spId, migrId, units)
}

// planCloneMetaLocked is the decision half of AllocCloneMeta, with nothing
// written: the record when the slot is already there and big enough, the
// start of the run a new one would take, or the refusal. AllocCloneMeta,
// HeldCloneMeta and CloneMetaRefusal share it so that all three report one
// refusal in one text. Of
// its refusals only the area's "no free run" is typed (noFreeRunError, kept
// through the wrap): a record smaller than the request, and a request larger
// than the whole area, can never be met by waiting.
func (d *DiskMeta) planCloneMetaLocked(
	spId uint64,
	migrId uint64,
	units uint64,
) (*pb.DnDiskTable_CloneMetaRecord, uint64, error) {
	if rec := findCloneMeta(d.table, spId, migrId); rec != nil {
		// The slot is fixed once allocated, like a side's extents: report a
		// request that no longer fits rather than silently under-sizing the
		// dm-clone's metadata device.
		if rec.GetUnitCount() < units {
			return nil, 0, fmt.Errorf(
				"allocated %d clone-metadata units, want %d",
				rec.GetUnitCount(), units)
		}
		return rec, 0, nil
	}
	start, err := allocContiguous(
		d.freeUnitMap(), common.DnCloneMetaUnitCnt, units)
	if err != nil {
		return nil, 0, fmt.Errorf(
			"allocating %d clone-metadata units: %w", units, err)
	}
	return nil, start, nil
}

// CloneMetaRefusal is AllocCloneMeta's refusal by the clone-metadata area,
// computed without allocating, zeroing or saving anything: the error
// planCloneMetaLocked gives for this slot of units units — a record smaller
// than the request, a request larger than the whole area, or no free run that
// fits it, the one typed refusal (isNoFreeRun) — and nil when the area would
// supply one. Nothing else AllocCloneMeta refuses is checked: not the
// identity gate it applies first (confirmedForLocked), and a table that cannot
// be read, an unformatted disk and a zero count (no caller passes one) read
// as nil.
func (d *DiskMeta) CloneMetaRefusal(
	ctx context.Context,
	spId uint64,
	migrId uint64,
	units uint64,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil || !d.formatted || units == 0 {
		return nil
	}
	_, _, err := d.planCloneMetaLocked(spId, migrId, units)
	return err
}

// dnCloneMetaZero is the prefix a fresh dm-clone metadata slot must read as
// zeros: the dm-clone superblock lives in the first block, and 8 KiB clears
// it under every block size the target uses.
const dnCloneMetaZero = 8 * 1024

func (d *DiskMeta) zeroCloneMetaHead(ctx context.Context, start uint64) error {
	offset := common.DnCloneMetaOffset + start*common.DnCloneMetaUnit
	if err := d.writeBlock(ctx, offset, make([]byte, dnCloneMetaZero)); err != nil {
		return fmt.Errorf("zeroing the clone-metadata slot at %d: %w",
			offset, err)
	}
	return nil
}

// FreeCloneMeta is idempotent.
func (d *DiskMeta) FreeCloneMeta(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.load(ctx); err != nil {
		return err
	}
	if !d.formatted || findCloneMeta(d.table, spId, migrId) == nil {
		return nil
	}
	if err := d.confirmedForLocked(clusterId, dnId); err != nil {
		return err
	}
	next := proto.Clone(d.table).(*pb.DnDiskTable)
	kept := next.CloneMetaList[:0]
	for _, rec := range next.GetCloneMetaList() {
		if rec.GetSpId() == spId && rec.GetMigrId() == migrId {
			continue
		}
		kept = append(kept, rec)
	}
	next.CloneMetaList = kept
	return d.save(ctx, next)
}

// freeExtentMap marks every extent index the table already hands out.
func (d *DiskMeta) freeExtentMap() map[uint64]struct{} {
	used := make(map[uint64]struct{})
	for _, rec := range d.table.GetSideList() {
		for _, run := range rec.GetRunList() {
			for i := uint64(0); i < run.GetCount(); i++ {
				used[run.GetStart()+i] = struct{}{}
			}
		}
	}
	return used
}

func (d *DiskMeta) freeUnitMap() map[uint64]struct{} {
	used := make(map[uint64]struct{})
	for _, rec := range d.table.GetCloneMetaList() {
		for i := uint64(0); i < rec.GetUnitCount(); i++ {
			used[rec.GetUnitStart()+i] = struct{}{}
		}
	}
	return used
}

func (d *DiskMeta) freeExtCnt() uint64 {
	total := d.extentCntLocked()
	used := uint64(len(d.freeExtentMap()))
	if total <= used {
		return 0
	}
	return total - used
}

func (d *DiskMeta) freeUnitCnt() uint64 {
	return common.DnCloneMetaUnitCnt - uint64(len(d.freeUnitMap()))
}

// allocRuns is the deterministic side allocator: first fit one contiguous run
// of want extents; failing that, take free runs largest-first (ties broken by
// the lower start) until the request is satisfied. The result is ordered by
// the order it was taken, and concatenating the runs gives the side device.
func allocRuns(
	used map[uint64]struct{},
	total uint64,
	want uint64,
) ([]*pb.DnDiskTable_ExtentRun, error) {
	if total == 0 {
		return nil, fmt.Errorf("the data area holds no extents")
	}
	free := freeRuns(used, total)
	for _, run := range free {
		if run.count >= want {
			return []*pb.DnDiskTable_ExtentRun{
				{Start: run.start, Count: want},
			}, nil
		}
	}
	var have uint64
	for _, run := range free {
		have += run.count
	}
	if have < want {
		return nil, fmt.Errorf("only %d of %d extents are free", have, total)
	}
	bySize := append([]extentRun(nil), free...)
	sort.Slice(bySize, func(i, j int) bool {
		if bySize[i].count != bySize[j].count {
			return bySize[i].count > bySize[j].count
		}
		return bySize[i].start < bySize[j].start
	})
	var out []*pb.DnDiskTable_ExtentRun
	left := want
	for _, run := range bySize {
		if left == 0 {
			break
		}
		take := run.count
		if take > left {
			take = left
		}
		out = append(out, &pb.DnDiskTable_ExtentRun{
			Start: run.start, Count: take,
		})
		left -= take
	}
	return out, nil
}

// allocContiguous is the clone-metadata allocator: first fit, contiguous
// only — the wrapper dm device is a single linear line. A request the area
// could hold but no free run fits is noFreeRunError, a wait; one larger than
// the whole area can never fit, and is a plain error.
func allocContiguous(
	used map[uint64]struct{},
	total uint64,
	want uint64,
) (uint64, error) {
	if want > total {
		return 0, fmt.Errorf(
			"a run of %d units exceeds the whole %d-unit area", want, total)
	}
	for _, run := range freeRuns(used, total) {
		if run.count >= want {
			return run.start, nil
		}
	}
	return 0, &noFreeRunError{want: want, total: total}
}

// noFreeRunError is the clone-metadata area's answer when no free run is long
// enough for a request the area could hold: other migrations hold the units,
// or the free ones lie in runs too short, since a run is never split
// (architecture.md, Metadata units). The control plane's count of the node's
// units makes it rare, and it is a wait, not a fault: units come free as
// other migrations end. A migration destination that meets it reports
// provisioning, and its read names it once the area could supply the run
// (DN13). It has a type of its own so that a
// caller tells it from every other refusal without reading its text, which
// stays the allocator's.
type noFreeRunError struct {
	want  uint64
	total uint64
}

func (e *noFreeRunError) Error() string {
	return fmt.Sprintf(
		"no contiguous run of %d units in the %d-unit area", e.want, e.total)
}

// isNoFreeRun reports whether err is, or wraps, the area's noFreeRunError.
func isNoFreeRun(err error) bool {
	var noRun *noFreeRunError
	return errors.As(err, &noRun)
}

type extentRun struct {
	start uint64
	count uint64
}

// freeRuns lists the maximal free runs of [0, total), ascending by start.
func freeRuns(used map[uint64]struct{}, total uint64) []extentRun {
	var out []extentRun
	var start uint64
	inRun := false
	for i := uint64(0); i < total; i++ {
		if _, taken := used[i]; taken {
			if inRun {
				out = append(out, extentRun{start, i - start})
				inRun = false
			}
			continue
		}
		if !inRun {
			start, inRun = i, true
		}
	}
	if inRun {
		out = append(out, extentRun{start, total - start})
	}
	return out
}
