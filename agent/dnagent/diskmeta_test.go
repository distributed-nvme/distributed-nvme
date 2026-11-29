package dnagent

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The [D13] on-disk format (dnagent.md DN5), exercised against the fakeNode
// segment store.

const (
	metaDisk       = "/dev/meta-disk"
	metaDiskSize   = uint64(512 << 20) // 256 data extents at 1 MiB
	metaExtentSize = uint64(1 << 20)
	metaExtCnt     = (metaDiskSize - common.DnDataOffset) / metaExtentSize
)

func newTestMeta(t *testing.T) (*DiskMeta, *fakeNode) {
	t.Helper()
	node := newFakeNode()
	node.devSize[metaDisk] = metaDiskSize
	node.devNo[metaDisk] = "253:0"
	meta := NewDiskMeta(node.osClient(), metaDisk)
	meta.SetDiskSize(metaDiskSize)
	return meta, node
}

func formatted(t *testing.T) (*DiskMeta, *fakeNode) {
	t.Helper()
	meta, node := newTestMeta(t)
	if err := meta.EnsureFormatted(context.Background(),
		testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	node.Reset()
	return meta, node
}

// reopen builds a second DiskMeta over the same fake disk — the "agent
// restarted, --local-store is gone, the disk is authoritative" case ([D13]).
func reopen(node *fakeNode) *DiskMeta {
	meta := NewDiskMeta(node.osClient(), metaDisk)
	meta.SetDiskSize(metaDiskSize)
	return meta
}

// mayFormat is the format gate these tests hand EnsureFormatted: they build
// no dm device, so a blank disk may always be formatted. The DN converge's
// own gate, formatGate, is tested through the server
// (TestABlankHeaderUnderLiveSidesIsNeverFormatted, formatguard_test.go).
func mayFormat(context.Context) error { return nil }

// ---------------------------------------------------------------------------
// Rule 1/2 — lazy load, format, probe-first idempotency
// ---------------------------------------------------------------------------

func TestDiskMetaFormatRoundTrip(t *testing.T) {
	meta, node := newTestMeta(t)
	ctx := context.Background()

	if err := meta.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	// Slot A with the first (empty) table, and only then the header: a valid
	// header must imply a valid table slot.
	assertOrder(t, node,
		fmt.Sprintf("readblockdirect %s off=%d len=%d",
			metaDisk, common.DnHeaderOffset, common.DnHeaderSize),
		fmt.Sprintf("writeblock %s off=%d", metaDisk, common.DnTableSlotAOffset),
		fmt.Sprintf("writeblock %s off=%d", metaDisk, common.DnHeaderOffset),
	)
	if got := meta.Describe(); !strings.HasPrefix(got, "seq=1 sides=0") {
		t.Errorf("Describe = %q", got)
	}

	// A second DiskMeta over the same bytes reads the same state back.
	again := reopen(node)
	if got := again.Describe(); got != "unformatted" {
		t.Errorf("Describe before any load = %q, want unformatted", got)
	}
	if err := again.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("re-open EnsureFormatted: %v", err)
	}
	if got := again.Describe(); !strings.HasPrefix(got, "seq=1 sides=0") {
		t.Errorf("re-opened Describe = %q", got)
	}
	if got := again.Describe(); !strings.Contains(
		got, fmt.Sprintf("free_ext=%d", metaExtCnt)) {
		t.Errorf("Describe = %q, want free_ext=%d", got, metaExtCnt)
	}
}

// SH16: re-calling EnsureFormatted on a converged disk issues zero writes.
// Integration case D's mutation-free reconcile depends on it.
func TestDiskMetaFormatIsIdempotent(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if err := meta.EnsureFormatted(
			ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
			t.Fatalf("EnsureFormatted #%d: %v", i, err)
		}
	}
	// A fresh DiskMeta must load from disk and still write nothing.
	if err := reopen(node).EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("re-opened EnsureFormatted: %v", err)
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("a converged disk was written: %s", call)
		}
	}
}

// Rule 2: a disk belonging to another cluster/dn, or formatted at a different
// extent size, is refused — never overwritten (parity with pvcreate).
func TestDiskMetaForeignDiskRefused(t *testing.T) {
	_, node := formatted(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name                string
		cluster, dn, extent uint64
	}{
		{"other cluster", testCluster + 1, testDn, metaExtentSize},
		{"other dn", testCluster, testDn + 1, metaExtentSize},
		{"other extent size", testCluster, testDn, metaExtentSize * 2},
	} {
		meta := reopen(node)
		err := meta.EnsureFormatted(
			ctx, tc.cluster, tc.dn, tc.extent, mayFormat)
		if err == nil {
			t.Fatalf("%s: EnsureFormatted succeeded", tc.name)
		}
		if !strings.Contains(err.Error(), "foreign disk") {
			t.Errorf("%s: error = %v, want a foreign-disk error", tc.name, err)
		}
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("a foreign disk was written: %s", call)
		}
	}
}

// A DiskMeta that has NOT confirmed the disk's identity — because
// EnsureFormatted was never called, or was refused as foreign — must refuse
// every mutation. A failed DN converge does not stop the side converges that
// follow (DN19), so without this guard a node pointed at another node's disk
// would allocate extents in that disk's volume table.
func TestDiskMetaUnverifiedRefusesMutation(t *testing.T) {
	_, node := formatted(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		// cluster is the cluster of the disk node the uses are made for:
		// the one whose converge asked for this disk, if any.
		cluster uint64
		build   func() *DiskMeta
	}{
		{"never verified", testCluster, func() *DiskMeta { return reopen(node) }},
		{"refused as foreign", testCluster + 1, func() *DiskMeta {
			m := reopen(node)
			if err := m.EnsureFormatted(ctx,
				testCluster+1, testDn, metaExtentSize, mayFormat); err == nil {
				t.Fatal("EnsureFormatted accepted a foreign disk")
			}
			return m
		}},
	} {
		meta := tc.build()
		if _, err := meta.AllocSide(
			ctx, tc.cluster, testDn, testSp, testSide, 1, metaExtentSize); err == nil {
			t.Errorf("%s: AllocSide succeeded", tc.name)
		}
		if _, err := meta.AllocCloneMeta(
			ctx, tc.cluster, testDn, testSp, testMigrId, 1); err == nil {
			t.Errorf("%s: AllocCloneMeta succeeded", tc.name)
		}
		if err := meta.SetSideZeroed(
			ctx, tc.cluster, testDn, testSp, testSide, 0, common.DnZeroAlign); err == nil {
			t.Errorf("%s: SetSideZeroed succeeded", tc.name)
		}
		if _, _, ok := meta.Identity(); ok {
			t.Errorf("%s: Identity reported a usable disk", tc.name)
		}
		// Reads still work — a probe must be able to report what it sees.
		if _, err := meta.ProbeHeader(
			ctx, testCluster, testDn, metaExtentSize); err != nil {
			t.Errorf("%s: ProbeHeader failed: %v", tc.name, err)
		}
		for _, call := range node.Calls() {
			if strings.HasPrefix(call, "writeblock") {
				t.Errorf("%s: an unverified disk was written: %s",
					tc.name, call)
			}
		}
	}

	// A record that exists is still freed idempotently only after
	// verification; an unverified free of an absent record stays a no-op.
	if err := reopen(node).FreeSide(ctx, testCluster, testDn, testSp, 0xdead); err != nil {
		t.Errorf("freeing an absent record on an unverified disk: %v", err)
	}
}

// DN5's identity gate compares the header the volume table was loaded under
// with the identity the DN converge asked for, and it guards handing out a
// record the table already holds exactly as it guards writing one: an
// existing record's extents are this node's only if its table is. The
// converge asks before it reads, and the comparison needs no read of its
// own, so a converge whose header read did not answer leaves the disk
// unconfirmed only until a later read of it has answered — and a disk whose
// header names another node hands out nothing, whether or not a check has
// answered.
func TestDiskMetaIdentityGateComparesTheLoadedHeader(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if _, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
		t.Fatalf("AllocCloneMeta: %v", err)
	}
	header := fmt.Sprintf("readblockdirect %s off=%d len=%d",
		metaDisk, common.DnHeaderOffset, common.DnHeaderSize)
	// restarted opens the disk the way a restarted agent does: its DN
	// converge asks for dnId's identity, and the soft timeout cuts that
	// converge's header read off.
	restarted := func(dnId uint64) *DiskMeta {
		t.Helper()
		m := reopen(node)
		setHook(node, node.killRead, header)
		if err := m.EnsureFormatted(
			ctx, testCluster, dnId, metaExtentSize, mayFormat); err == nil {
			t.Fatal("EnsureFormatted succeeded with its header read killed")
		}
		if _, _, ok := m.Identity(); ok {
			t.Fatal("the identity is confirmed before any header read " +
				"answered")
		}
		return m
	}
	noWrites := func(what string) {
		t.Helper()
		for _, call := range node.Calls() {
			if strings.HasPrefix(call, "writeblock") {
				t.Errorf("%s: the disk was written: %s", what, call)
			}
		}
	}
	node.Reset()

	// Nothing has said whose disk this is: nothing is handed out.
	unasked := reopen(node)
	if _, err := unasked.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err == nil {
		t.Error("an existing side record was handed out before any DN " +
			"converge said whose disk this is")
	}
	if _, err := unasked.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId, 1); err == nil {
		t.Error("an existing clone-metadata record was handed out before " +
			"any DN converge said whose disk this is")
	}
	if _, _, err := unasked.LookupConfirmedSide(
		ctx, testCluster, testDn, testSp, testSide); err == nil {
		t.Error("a confirmed lookup handed out a side record before any " +
			"DN converge said whose disk this is")
	}
	noWrites("unasked")

	// Another node's disk, found by a converge whose header read did not
	// answer: the allocator's own read is the first to see the header, and
	// the comparison refuses the records it holds.
	foreign := restarted(testDn + 1)
	if _, err := foreign.AllocSide(
		ctx, testCluster, testDn+1, testSp, testSide, 1, metaExtentSize); err == nil ||
		!strings.Contains(err.Error(), "foreign disk") {
		t.Errorf("existing side record on a foreign disk: %v", err)
	}
	// The confirmed lookup refuses the record the same way; the reporting
	// one still finds it, and a record the table does not hold is absent
	// whoever's disk it is.
	if _, _, err := foreign.LookupConfirmedSide(
		ctx, testCluster, testDn+1, testSp, testSide); err == nil ||
		!strings.Contains(err.Error(), "foreign disk") {
		t.Errorf("confirmed lookup on a foreign disk: %v", err)
	}
	if _, ok, err := foreign.LookupSide(ctx, testSp, testSide); !ok ||
		err != nil {
		t.Errorf("reporting lookup on a foreign disk = %v/%v, want the "+
			"record", ok, err)
	}
	if _, ok, err := foreign.LookupConfirmedSide(
		ctx, testCluster, testDn+1, testSp, testSide2); ok || err != nil {
		t.Errorf("confirmed lookup of an absent record on a foreign disk "+
			"= %v/%v, want absent", ok, err)
	}
	if _, err := foreign.AllocCloneMeta(
		ctx, testCluster, testDn+1, testSp, testMigrId, 1); err == nil ||
		!strings.Contains(err.Error(), "foreign disk") {
		t.Errorf("existing clone-metadata record on a foreign disk: %v", err)
	}
	if _, _, ok := foreign.Identity(); ok {
		t.Error("a foreign disk reads as confirmed")
	}
	noWrites("foreign")

	// This node's disk, after the same killed read: the first read that
	// answers — the allocator's own — confirms it, and the existing records
	// are handed out without a write.
	ours := restarted(testDn)
	if _, err := ours.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err != nil {
		t.Errorf("an existing side record was refused: %v", err)
	}
	if _, err := ours.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
		t.Errorf("an existing clone-metadata record was refused: %v", err)
	}
	if _, _, ok := ours.Identity(); !ok {
		t.Error("a read of this node's header did not confirm it")
	}
	if _, ok, err := ours.LookupConfirmedSide(
		ctx, testCluster, testDn, testSp, testSide); !ok || err != nil {
		t.Errorf("confirmed lookup on this node's disk = %v/%v, want the "+
			"record", ok, err)
	}
	noWrites("ours")
	// A new record is the same comparison, and it goes through.
	if _, err := ours.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 1, metaExtentSize); err != nil {
		t.Errorf("a new side record on a confirmed disk: %v", err)
	}
}

// Rule 1: a header whose magic matches but whose CRC does not fails every
// operation and is never auto-formatted over.
func TestDiskMetaCorruptHeaderRefused(t *testing.T) {
	_, node := formatted(t)
	ctx := context.Background()
	// Flip a byte inside the header proto, leaving the magic intact.
	node.corruptBlock(metaDisk, common.DnHeaderOffset+20, []byte{0xff, 0xff})

	meta := reopen(node)
	err := meta.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat)
	if err == nil || !strings.Contains(err.Error(), "corrupt header") {
		t.Fatalf("EnsureFormatted on a corrupt header = %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err == nil {
		t.Error("AllocSide succeeded on a corrupt header")
	}
	if _, err := meta.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize); err == nil {
		t.Error("ProbeHeader succeeded on a corrupt header")
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("a corrupt-header disk was written: %s", call)
		}
	}
}

// A disk whose header carries a version of the format this build does not
// read, under a valid magic and a valid CRC, is refused by every call and
// never formatted over (architecture.md, [D13]).
func TestDiskMetaRefusesAVersion1Header(t *testing.T) {
	_, node := formatted(t)
	ctx := context.Background()
	raw, err := node.readBlock(
		ctx, metaDisk, common.DnHeaderOffset, common.DnHeaderSize)
	if err != nil {
		t.Fatalf("readBlock: %v", err)
	}
	v1 := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(v1[8:12], 1)
	binary.LittleEndian.PutUint32(v1[dnHeaderCrcOff:],
		crc32.ChecksumIEEE(v1[:dnHeaderCrcOff]))
	node.corruptBlock(metaDisk, common.DnHeaderOffset, v1)
	node.Reset()

	const want = "unsupported disk header: version is 1, want 2"
	meta := reopen(node)
	if err := meta.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err == nil ||
		err.Error() != want {
		t.Fatalf("EnsureFormatted on a version-1 header = %v, want %q",
			err, want)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err == nil {
		t.Error("AllocSide succeeded on a version-1 header")
	}
	if err := meta.SetSideZeroed(
		ctx, testCluster, testDn, testSp, testSide, 0, common.DnZeroAlign); err == nil {
		t.Error("SetSideZeroed succeeded on a version-1 header")
	}
	if _, err := meta.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId, 1); err == nil {
		t.Error("AllocCloneMeta succeeded on a version-1 header")
	}
	if _, err := meta.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize); err == nil ||
		!strings.Contains(err.Error(), want) {
		t.Errorf("ProbeHeader on a version-1 header = %v, want %q", err,
			want)
	}
	if _, _, ok := meta.Identity(); ok {
		t.Error("Identity reported a version-1 disk as usable")
	}
	assertNoWrite(t, node, "a version-1 disk")
}

// TestDiskMetaRefusesAHeaderOfAnotherLayout pins DN5's read of the header's
// three layout fields: a header whose data_offset, clone_meta_offset or
// clone_meta_size is not this build's constant, under a valid magic, version
// and CRC, is refused by every call like a header of another format version,
// naming the field, and never formatted over; a header with the constants
// loads.
func TestDiskMetaRefusesAHeaderOfAnotherLayout(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(hdr *pb.DnDiskHeader)
		want string
	}{
		{"data_offset", func(hdr *pb.DnDiskHeader) {
			hdr.DataOffset++
		}, fmt.Sprintf("unsupported disk header: data_offset is %d, want %d",
			common.DnDataOffset+1, common.DnDataOffset)},
		{"clone_meta_offset", func(hdr *pb.DnDiskHeader) {
			hdr.CloneMetaOffset++
		}, fmt.Sprintf("unsupported disk header: clone_meta_offset is %d, "+
			"want %d", common.DnCloneMetaOffset+1, common.DnCloneMetaOffset)},
		{"clone_meta_size", func(hdr *pb.DnDiskHeader) {
			hdr.CloneMetaSize--
		}, fmt.Sprintf("unsupported disk header: clone_meta_size is %d, "+
			"want %d", common.DnCloneMetaSize-1, common.DnCloneMetaSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, node := formatted(t)
			ctx := context.Background()
			raw, err := node.readBlock(
				ctx, metaDisk, common.DnHeaderOffset, common.DnHeaderSize)
			if err != nil {
				t.Fatalf("readBlock: %v", err)
			}
			hdr, ok, err := parseDnHeader(raw)
			if err != nil || !ok {
				t.Fatalf("fixture: the header does not load: %v", err)
			}
			tc.set(hdr)
			block, err := buildDnHeader(hdr)
			if err != nil {
				t.Fatalf("buildDnHeader: %v", err)
			}
			node.corruptBlock(metaDisk, common.DnHeaderOffset, block)
			node.Reset()

			meta := reopen(node)
			if err := meta.EnsureFormatted(ctx, testCluster, testDn,
				metaExtentSize, mayFormat); err == nil ||
				err.Error() != tc.want {
				t.Fatalf("EnsureFormatted = %v, want %q", err, tc.want)
			}
			if _, err := meta.AllocSide(
				ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err == nil {
				t.Error("AllocSide succeeded on a header of another layout")
			}
			if _, err := meta.ProbeHeader(ctx, testCluster, testDn,
				metaExtentSize); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("ProbeHeader = %v, want %q", err, tc.want)
			}
			assertNoWrite(t, node, "a disk of another layout")
		})
	}
}

func TestDiskMetaProbeHeader(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	details, err := meta.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize)
	if err != nil {
		t.Fatalf("ProbeHeader: %v", err)
	}
	if !strings.HasPrefix(details, "seq=") {
		t.Errorf("ProbeHeader details = %q", details)
	}
	// Only the 4 KiB header is re-read, and nothing is written (DN16).
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("ProbeHeader mutated: %s", call)
		}
	}
	if _, err := meta.ProbeHeader(
		ctx, testCluster+1, testDn, metaExtentSize); err == nil {
		t.Error("ProbeHeader accepted a foreign identity")
	}

	blank, blankNode := newTestMeta(t)
	if _, err := blank.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize); err == nil {
		t.Error("ProbeHeader accepted an unformatted disk")
	}
	_ = blankNode
}

// A header probe is also this cache's view of the disk (DN18). One that finds
// the header wiped, corrupt, another node's or from another format drops the
// loaded table, so the very next call re-reads the disk instead of serving
// the old extent map, and it leaves the identity unconfirmed. One that did
// not answer proves nothing and keeps both.
func TestDiskMetaProbeDropsATableTheDiskNoLongerHolds(t *testing.T) {
	ctx := context.Background()
	// The probe and a table's load both read the header with O_DIRECT
	// (DN18).
	probeHeader := fmt.Sprintf("readblockdirect %s off=%d len=%d",
		metaDisk, common.DnHeaderOffset, common.DnHeaderSize)
	header := probeHeader
	wipe := func(node *fakeNode) {
		node.corruptBlock(metaDisk, common.DnHeaderOffset,
			make([]byte, common.DnHeaderSize))
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, meta *DiskMeta, node *fakeNode)
		// what the next LookupSide finds: the record, no record, or an
		// error (a corrupt header fails every call, rule 1)
		found, lookupErr bool
		kept             bool // the loaded state survives the probe
	}{
		{name: "wiped", change: func(
			t *testing.T, meta *DiskMeta, node *fakeNode) {
			wipe(node)
		}},
		{name: "corrupt", lookupErr: true, change: func(
			t *testing.T, meta *DiskMeta, node *fakeNode) {
			node.corruptBlock(metaDisk, common.DnHeaderOffset+20,
				[]byte{0xff, 0xff})
		}},
		{name: "another node's", found: true, change: func(
			t *testing.T, meta *DiskMeta, node *fakeNode) {
			hdr := proto.Clone(meta.hdr).(*pb.DnDiskHeader)
			hdr.DnId = testDn + 1
			block, err := buildDnHeader(hdr)
			if err != nil {
				t.Fatalf("buildDnHeader: %v", err)
			}
			node.corruptBlock(metaDisk, common.DnHeaderOffset, block)
		}},
		{name: "re-formatted", change: func(
			t *testing.T, meta *DiskMeta, node *fakeNode) {
			wipe(node)
			if err := reopen(node).EnsureFormatted(ctx,
				testCluster, testDn, metaExtentSize, mayFormat); err != nil {
				t.Fatalf("re-format: %v", err)
			}
		}},
		{name: "did not answer", found: true, kept: true, change: func(
			t *testing.T, meta *DiskMeta, node *fakeNode) {
			setHook(node, node.killRead, probeHeader)
		}},
	} {
		meta, node := formatted(t)
		if _, err := meta.AllocSide(
			ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err != nil {
			t.Fatalf("%s: AllocSide: %v", tc.name, err)
		}
		tc.change(t, meta, node)
		if _, err := meta.ProbeHeader(
			ctx, testCluster, testDn, metaExtentSize); err == nil {
			t.Errorf("%s: ProbeHeader succeeded", tc.name)
		}
		if _, _, ok := meta.Identity(); ok != tc.kept {
			t.Errorf("%s: identity confirmed = %v, want %v",
				tc.name, ok, tc.kept)
		}
		node.Reset()
		_, found, err := meta.LookupSide(ctx, testSp, testSide)
		if found != tc.found || (err != nil) != tc.lookupErr {
			t.Errorf("%s: LookupSide = %v/%v, want found %v, error %v",
				tc.name, found, err, tc.found, tc.lookupErr)
		}
		wantReads := 1
		if tc.kept {
			wantReads = 0
		}
		if got := len(node.callsMatching(header)); got != wantReads {
			t.Errorf("%s: %d header reads after the probe, want %d",
				tc.name, got, wantReads)
		}
	}
}

// ---------------------------------------------------------------------------
// Rule 3 — the A/B save protocol
// ---------------------------------------------------------------------------

func TestDiskMetaSlotsAlternate(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	// Format wrote slot A at seq 1, so the saves go B, A, B.
	want := []uint64{
		common.DnTableSlotBOffset,
		common.DnTableSlotAOffset,
		common.DnTableSlotBOffset,
	}
	for i, offset := range want {
		node.Reset()
		if _, err := meta.AllocSide(
			ctx, testCluster, testDn, testSp, testSide+uint64(i), 1, metaExtentSize); err != nil {
			t.Fatalf("AllocSide #%d: %v", i, err)
		}
		wantCall := fmt.Sprintf("writeblock %s off=%d", metaDisk, offset)
		if !node.hasCall(wantCall) {
			t.Fatalf("save #%d did not write slot at %d; calls: %v",
				i, offset, node.Calls())
		}
		for _, call := range node.Calls() {
			if strings.HasPrefix(call, "writeblock") &&
				!strings.HasPrefix(call, wantCall) {
				t.Errorf("save #%d wrote an unexpected slot: %s", i, call)
			}
		}
	}
	if got := meta.Describe(); !strings.HasPrefix(got, "seq=4 sides=3") {
		t.Errorf("Describe = %q, want seq=4 sides=3", got)
	}
}

// A torn newest slot loses to the older one: the CRC no longer checks, so the
// table the agent reloads is the previous committed state, never garbage.
func TestDiskMetaTornNewestSlotFallsBack(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err) // → slot B, seq 2
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 4, 4*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err) // → slot A, seq 3 (the newest)
	}
	// Tear slot A's proto body — the CRC covers exactly those bytes.
	node.corruptBlock(metaDisk, common.DnTableSlotAOffset+dnSlotProtoOff,
		[]byte{0xde, 0xad, 0xbe, 0xef})

	back := reopen(node)
	if _, ok, _ := back.LookupSide(ctx, testSp, testSide); !ok {
		t.Error("the seq-2 side is missing after the fallback")
	}
	if _, ok, _ := back.LookupSide(ctx, testSp, testSide2); ok {
		t.Error("the torn slot's side survived")
	}
	if got := back.Describe(); !strings.HasPrefix(got, "seq=2 sides=1") {
		t.Errorf("Describe = %q, want the seq-2 table", got)
	}
}

// A slot left over from an earlier format of the same disk loses even with a
// higher seq: format_uuid, not seq, is what makes it foreign.
func TestDiskMetaStaleSlotRejectedAfterReformat(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if _, err := meta.AllocSide(
			ctx, testCluster, testDn, testSp, testSide+uint64(i), 1, metaExtentSize); err != nil {
			t.Fatalf("AllocSide: %v", err)
		}
	}
	// Re-format: cleanup zeroes only the header block (dnagent_integtest.md,
	// Teardown and cleanup), so both slots survive with their old uuid and
	// their high seqs.
	node.corruptBlock(metaDisk, common.DnHeaderOffset,
		make([]byte, common.DnHeaderSize))

	fresh := reopen(node)
	if err := fresh.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("re-format: %v", err)
	}
	if got := fresh.Describe(); !strings.HasPrefix(got, "seq=1 sides=0") {
		t.Errorf("Describe after re-format = %q, want an empty table", got)
	}
	// And the freshly written slot A is the one that wins on the next load.
	if got := reopen(node); func() string {
		if err := got.EnsureFormatted(
			ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
			t.Fatalf("reload: %v", err)
		}
		return got.Describe()
	}() != fresh.Describe() {
		t.Error("the re-formatted disk did not reload identically")
	}
}

// A valid header with no valid table slot is corruption, not an empty disk.
// The format writes slot A before the header precisely so this can never be a
// fresh-format crash window — and reading it as an empty table would hand out
// extents that live sides still own.
func TestDiskMetaBothSlotsInvalidIsCorruption(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	node.corruptBlock(metaDisk, common.DnTableSlotAOffset, make([]byte, 64))
	node.corruptBlock(metaDisk, common.DnTableSlotBOffset, make([]byte, 64))
	node.Reset()

	back := reopen(node)
	err := back.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat)
	if err == nil {
		t.Fatal("a disk with no valid table slot was accepted")
	}
	if !strings.Contains(err.Error(), "corrupt volume table") {
		t.Errorf("error = %v, want a corrupt-volume-table error", err)
	}
	if _, err := back.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 1, metaExtentSize); err == nil {
		t.Error("AllocSide handed out extents from a corrupt table")
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("a corrupt-table disk was written: %s", call)
		}
	}
}

// The slot CRC covers the envelope, not just the proto body: a flipped bit in
// `seq` must not let the stale slot outrank the live one and roll the volume
// table back.
func TestDiskMetaSlotEnvelopeIsChecksummed(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err) // slot B, seq 2
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 4, 4*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err) // slot A, seq 3 — the live one
	}

	// Forge a higher seq into the stale slot (B, seq 2 -> 99) without
	// touching its body. With a body-only CRC this would win and silently
	// discard testSide2's allocation.
	var seq [8]byte
	binary.LittleEndian.PutUint64(seq[:], 99)
	node.corruptBlock(metaDisk, common.DnTableSlotBOffset+16, seq[:])

	back := reopen(node)
	if err := back.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	if _, ok, _ := back.LookupSide(ctx, testSp, testSide2); !ok {
		t.Error("a forged seq rolled the volume table back")
	}
	if got := back.Describe(); !strings.HasPrefix(got, "seq=3 sides=2") {
		t.Errorf("Describe = %q, want the seq-3 table", got)
	}
}

// A format whose slot write fails must not leave a header behind: slot A goes
// first precisely so the disk stays "unformatted" until a complete format
// lands, and a retry then formats it cleanly.
func TestDiskMetaFormatSlotWriteFailure(t *testing.T) {
	meta, node := newTestMeta(t)
	ctx := context.Background()
	node.failBlockWrite = common.DnTableSlotAOffset
	node.failBlockSet = true

	if err := meta.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err == nil {
		t.Fatal("EnsureFormatted succeeded with a failing slot write")
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, fmt.Sprintf(
			"writeblock %s off=%d", metaDisk, common.DnHeaderOffset)) {
			t.Fatalf("a header was written without a table slot: %s", call)
		}
	}
	if _, ok, _ := reopen(node).LookupSide(ctx, testSp, testSide); ok {
		t.Error("a half-formatted disk reads as formatted")
	}

	// The retry formats cleanly and the disk works.
	node.failBlockSet = false
	if err := meta.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err != nil {
		t.Fatalf("AllocSide after the retry: %v", err)
	}
	back := reopen(node)
	if _, ok, err := back.LookupSide(ctx, testSp, testSide); !ok || err != nil {
		t.Errorf("the retried format did not survive a reload: %v %v", ok, err)
	}
}

// A save that fails leaves the in-memory table at its old value and reports
// the error; it never half-commits.
func TestDiskMetaSaveFailureDoesNotCommit(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	// Take the device away so WriteBlock fails.
	size := node.devSize[metaDisk]
	delete(node.devSize, metaDisk)

	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 2, 2*metaExtentSize); err == nil {
		t.Fatal("AllocSide succeeded with a failing device")
	}
	node.devSize[metaDisk] = size
	if _, ok, _ := meta.LookupSide(ctx, testSp, testSide); ok {
		t.Error("a failed save committed the record in memory")
	}
	if got := meta.Describe(); !strings.HasPrefix(got, "seq=1 sides=0") {
		t.Errorf("Describe = %q, want the pre-save table", got)
	}
	// The retry succeeds and lands on the same slot the failed one targeted.
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 2, 2*metaExtentSize); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, ok, _ := meta.LookupSide(ctx, testSp, testSide); !ok {
		t.Error("the retry did not commit")
	}
}

// ---------------------------------------------------------------------------
// Rule 4 — allocation
// ---------------------------------------------------------------------------

func TestDiskMetaAllocSideContiguous(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	first, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize)
	if err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if len(first.GetRunList()) != 1 || first.GetRunList()[0].GetStart() != 0 ||
		first.GetRunList()[0].GetCount() != 4 {
		t.Fatalf("first allocation = %v, want one run 0+4", first.GetRunList())
	}
	// The record carries the length to zero from the start, and nothing of
	// it zeroed (DN9).
	if sideZeroBytes(first) != 4*metaExtentSize || sideZeroedBytes(first) != 0 {
		t.Errorf("a fresh record must start with nothing zeroed (DN9): "+
			"zeroed/zero bytes = %d/%d, want 0/%d", sideZeroedBytes(first),
			sideZeroBytes(first), 4*metaExtentSize)
	}

	second, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 3, 3*metaExtentSize)
	if err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if len(second.GetRunList()) != 1 || second.GetRunList()[0].GetStart() != 4 {
		t.Fatalf("second allocation = %v, want one run at 4",
			second.GetRunList())
	}

	// Re-calling with the same size and length returns the same record and
	// writes nothing; a different size is an error (resize is out of scope),
	// and so is a different length to zero, which is fixed at allocation. The
	// extent check comes first.
	node.Reset()
	again, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize)
	if err != nil {
		t.Fatalf("re-AllocSide: %v", err)
	}
	if again.GetRunList()[0].GetStart() != 0 {
		t.Errorf("re-AllocSide moved the record: %v", again.GetRunList())
	}
	for _, tc := range []struct {
		extCnt, zeroBytes uint64
		want              string
	}{
		{5, 5 * metaExtentSize, "allocated 4 extents, want 5"},
		{5, metaExtentSize, "allocated 4 extents, want 5"},
		{4, metaExtentSize, fmt.Sprintf(
			"allocated with zero_bytes %d, want %d",
			4*metaExtentSize, metaExtentSize)},
	} {
		_, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, tc.extCnt, tc.zeroBytes)
		if err == nil || err.Error() != tc.want {
			t.Errorf("AllocSide(%d, %d) on an existing record = %v, want %q",
				tc.extCnt, tc.zeroBytes, err, tc.want)
		}
	}
	assertNoWrite(t, node, "a re-call or a refused mismatch")
}

// A new record must be one that can finish: a length to zero of zero would
// never read as done, and one past the side's own extents would zero bytes
// the side does not own. Both are refused before anything is allocated or
// written, whatever the caller checked (DN8's gate refuses both first).
func TestDiskMetaAllocSideRefusesAnUnusableLength(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	for _, tc := range []struct {
		zeroBytes uint64
		want      string
	}{
		{0, "zero_bytes is 0"},
		{4*metaExtentSize + common.DnZeroAlign, fmt.Sprintf(
			"zero_bytes %d exceeds the side's %d bytes",
			4*metaExtentSize+common.DnZeroAlign, 4*metaExtentSize)},
	} {
		_, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, 4, tc.zeroBytes)
		if err == nil || err.Error() != tc.want {
			t.Errorf("AllocSide(4, %d) = %v, want %q", tc.zeroBytes, err,
				tc.want)
		}
	}
	assertNoWrite(t, node, "a refused allocation")
	if _, ok, _ := meta.LookupSide(ctx, testSp, testSide); ok {
		t.Error("a refused allocation left a record")
	}
	// The whole side, a meta group's length, is the boundary that passes.
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize); err != nil {
		t.Errorf("AllocSide of the whole side: %v", err)
	}
}

// With no contiguous run left, the allocator takes free runs largest-first —
// deterministically, and the concatenation is still exactly extCnt extents.
func TestDiskMetaAllocSideFragmentationFallback(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	// Fill the disk with 1-extent sides, then free every other one: the
	// largest free run is 1, so a 3-extent side must be stitched.
	for i := uint64(0); i < metaExtCnt; i++ {
		if _, err := meta.AllocSide(
			ctx, testCluster, testDn, testSp, i, 1, metaExtentSize); err != nil {
			t.Fatalf("filling: %v", err)
		}
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, metaExtCnt, 1, metaExtentSize); err == nil {
		t.Error("the allocator handed out an extent past the end")
	}
	for i := uint64(1); i < metaExtCnt; i += 2 {
		if err := meta.FreeSide(ctx, testCluster, testDn, testSp, i); err != nil {
			t.Fatalf("freeing: %v", err)
		}
	}

	rec, err := meta.AllocSide(ctx, testCluster, testDn, testSp, 0xf00d, 3, 3*metaExtentSize)
	if err != nil {
		t.Fatalf("fragmented AllocSide: %v", err)
	}
	if len(rec.GetRunList()) != 3 {
		t.Fatalf("runs = %v, want three 1-extent runs", rec.GetRunList())
	}
	var total uint64
	seen := map[uint64]bool{}
	for _, run := range rec.GetRunList() {
		total += run.GetCount()
		for i := uint64(0); i < run.GetCount(); i++ {
			idx := run.GetStart() + i
			if seen[idx] {
				t.Errorf("extent %d handed out twice", idx)
			}
			seen[idx] = true
			if idx%2 == 0 {
				t.Errorf("extent %d is still allocated to another side", idx)
			}
		}
	}
	if total != 3 {
		t.Errorf("run total = %d, want 3", total)
	}

	// Deterministic: the same disk state produces the same layout.
	replayed := reopen(node)
	if _, ok, _ := replayed.LookupSide(ctx, testSp, 0xf00d); !ok {
		t.Fatal("the stitched record did not survive a reload")
	}
}

func TestDiskMetaExhaustion(t *testing.T) {
	meta, _ := formatted(t)
	ctx := context.Background()

	if _, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, metaExtCnt+1,
		(metaExtCnt+1)*metaExtentSize); err == nil {
		t.Error("AllocSide handed out more extents than exist")
	}
	if _, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, metaExtCnt,
		metaExtCnt*metaExtentSize); err != nil {
		t.Fatalf("whole-disk AllocSide: %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 1, metaExtentSize); err == nil {
		t.Error("AllocSide succeeded on a full disk")
	}

	// The clone-metadata area exhausts independently, and a full area's
	// refusal is the typed "no free run": a wait, not a fault (DN13).
	if _, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId,
		common.DnCloneMetaUnitCnt); err != nil {
		t.Fatalf("whole-area AllocCloneMeta: %v", err)
	}
	if _, err := meta.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId+1, 1); err == nil {
		t.Error("AllocCloneMeta succeeded on a full area")
	} else if !isNoFreeRun(err) {
		t.Errorf("a full area's refusal %q is not the typed no-free-run "+
			"error", err)
	}
}

// The clone-metadata area's refusals are told apart by type, never by text
// (DN13). No free run long enough for a request the area could hold — a full
// area, or one whose free units lie in runs too short, since a run is never
// split — is the typed noFreeRunError, a wait, from AllocCloneMeta and
// CloneMetaRefusal alike, and it keeps the allocator's text. A record smaller
// than the request, a request larger than the whole area and a disk this
// node may not use are plain errors: no wait meets them.
func TestDiskMetaNoFreeRunIsTyped(t *testing.T) {
	ctx := context.Background()
	const total = uint64(common.DnCloneMetaUnitCnt)
	refusal := func(t *testing.T, what string, err error, typed bool) {
		t.Helper()
		switch {
		case err == nil:
			t.Errorf("%s: no refusal", what)
		case isNoFreeRun(err) != typed:
			t.Errorf("%s: %q reads typed = %v, want %v", what, err,
				isNoFreeRun(err), typed)
		}
	}
	noRunText := func(units uint64) string {
		return fmt.Sprintf("allocating %d clone-metadata units: no "+
			"contiguous run of %d units in the %d-unit area",
			units, units, total)
	}

	t.Run("full area", func(t *testing.T) {
		meta, node := formatted(t)
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId, total); err != nil {
			t.Fatalf("whole-area AllocCloneMeta: %v", err)
		}
		node.Reset()
		_, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId+1, 1)
		refusal(t, "AllocCloneMeta", err, true)
		if err != nil && err.Error() != noRunText(1) {
			t.Errorf("AllocCloneMeta refused with %q, want the "+
				"allocator's text %q", err, noRunText(1))
		}
		err = meta.CloneMetaRefusal(ctx, testSp, testMigrId+1, 1)
		refusal(t, "CloneMetaRefusal", err, true)
		if err != nil && err.Error() != noRunText(1) {
			t.Errorf("CloneMetaRefusal refused with %q, want %q", err,
				noRunText(1))
		}
		assertNoWrite(t, node, "a refused run")
	})

	t.Run("fragmented area", func(t *testing.T) {
		meta, node := formatted(t)
		// Every unit held by a migration of its own, then every other one
		// freed: half the area is free and no two free units touch.
		for i := uint64(0); i < total; i++ {
			if _, err := meta.AllocCloneMeta(
				ctx, testCluster, testDn, testSp, 0x100+i, 1); err != nil {
				t.Fatalf("AllocCloneMeta %d: %v", i, err)
			}
		}
		for i := uint64(0); i < total; i += 2 {
			if err := meta.FreeCloneMeta(ctx, testCluster, testDn, testSp, 0x100+i); err != nil {
				t.Fatalf("FreeCloneMeta %d: %v", i, err)
			}
		}
		if got, want := meta.Describe(), fmt.Sprintf(
			"free_meta_units=%d", total/2); !strings.Contains(got, want) {
			t.Fatalf("fixture is wrong: Describe = %q, want %s", got, want)
		}
		node.Reset()
		_, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
		refusal(t, "AllocCloneMeta", err, true)
		refusal(t, "CloneMetaRefusal",
			meta.CloneMetaRefusal(ctx, testSp, testMigrId, 2), true)
		assertNoWrite(t, node, "a refused run")
		// A run of one unit still fits.
		if err := meta.CloneMetaRefusal(
			ctx, testSp, testMigrId, 1); err != nil {
			t.Errorf("CloneMetaRefusal of one unit = %v, want nil", err)
		}
	})

	t.Run("larger than the area", func(t *testing.T) {
		meta, node := formatted(t)
		_, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, total+1)
		refusal(t, "AllocCloneMeta", err, false)
		refusal(t, "CloneMetaRefusal",
			meta.CloneMetaRefusal(ctx, testSp, testMigrId, total+1), false)
		assertNoWrite(t, node, "a run larger than the area")
		// The whole area is a request it can hold.
		if err := meta.CloneMetaRefusal(
			ctx, testSp, testMigrId, total); err != nil {
			t.Errorf("CloneMetaRefusal of the whole area = %v, want nil",
				err)
		}
	})

	t.Run("record smaller than the request", func(t *testing.T) {
		meta, _ := formatted(t)
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
			t.Fatalf("AllocCloneMeta: %v", err)
		}
		const want = "allocated 1 clone-metadata units, want 2"
		_, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
		refusal(t, "AllocCloneMeta", err, false)
		if err != nil && err.Error() != want {
			t.Errorf("AllocCloneMeta refused with %q, want %q", err, want)
		}
		refusal(t, "CloneMetaRefusal",
			meta.CloneMetaRefusal(ctx, testSp, testMigrId, 2), false)
	})

	t.Run("disk this node may not use", func(t *testing.T) {
		meta, node := formatted(t)
		// The area is full, so only the gate stands between these calls and
		// the typed refusal.
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId, total); err != nil {
			t.Fatalf("whole-area AllocCloneMeta: %v", err)
		}
		_, err := reopen(node).AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId+1, 1)
		refusal(t, "unconfirmed disk", err, false)
		foreign := reopen(node)
		if err := foreign.EnsureFormatted(ctx, testCluster, testDn+1,
			metaExtentSize, mayFormat); err == nil {
			t.Fatal("EnsureFormatted accepted another node's disk")
		}
		_, err = foreign.AllocCloneMeta(ctx, testCluster, testDn+1, testSp, testMigrId+1, 1)
		refusal(t, "foreign disk", err, false)
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId+1, 0); err == nil || isNoFreeRun(err) {
			t.Errorf("AllocCloneMeta of no units = %v, want a plain error",
				err)
		}
	})

	if isNoFreeRun(nil) || isNoFreeRun(fmt.Errorf("no contiguous run")) {
		t.Error("isNoFreeRun read an error of another type by its text")
	}
}

// HeldCloneMeta reads DN13 step (2) as AllocCloneMeta decides it, with
// nothing written: the record AllocCloneMeta hands back, and each refusal
// AllocCloneMeta makes before it would write, in its text — a record smaller
// than the request, an area with no free run, typed as the wait it is, a
// disk whose identity nothing confirmed, another node's disk — so a check
// round refuses where the converge's step refuses. Another node's disk is
// refused for its identity even where its area has no free run, as
// AllocCloneMeta refuses it, never read as a wait. Where AllocCloneMeta would
// take a new run, HeldCloneMeta refuses with no run held, not as a wait.
func TestHeldCloneMetaDecidesAsAllocCloneMeta(t *testing.T) {
	ctx := context.Background()
	const total = uint64(common.DnCloneMetaUnitCnt)
	// same checks that both calls refused with one text and one type.
	same := func(t *testing.T, held, alloc error) {
		t.Helper()
		if held == nil || alloc == nil || held.Error() != alloc.Error() ||
			isNoFreeRun(held) != isNoFreeRun(alloc) {
			t.Errorf("HeldCloneMeta refused with %v, AllocCloneMeta with %v",
				held, alloc)
		}
	}

	t.Run("a held record", func(t *testing.T) {
		meta, node := formatted(t)
		want, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
		if err != nil {
			t.Fatalf("AllocCloneMeta: %v", err)
		}
		node.Reset()
		got, err := meta.HeldCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
		if err != nil || got.GetUnitStart() != want.GetUnitStart() ||
			got.GetUnitCount() != want.GetUnitCount() {
			t.Errorf("HeldCloneMeta = %v/%v, want %v", got, err, want)
		}
		assertNoWrite(t, node, "a held record")
	})

	t.Run("a record smaller than the request", func(t *testing.T) {
		meta, _ := formatted(t)
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
			t.Fatalf("AllocCloneMeta: %v", err)
		}
		_, held := meta.HeldCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
		_, alloc := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
		same(t, held, alloc)
	})

	t.Run("no run held", func(t *testing.T) {
		meta, node := formatted(t)
		_, err := meta.HeldCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 1)
		if err == nil || isNoFreeRun(err) ||
			!strings.Contains(err.Error(), "no clone-metadata run is held") {
			t.Errorf("HeldCloneMeta of a run not held = %v, want the "+
				"refusal of a run not held", err)
		}
		assertNoWrite(t, node, "a run not held")
		if got, err := meta.CloneMetaRecords(ctx); err != nil ||
			len(got) != 0 {
			t.Errorf("records after HeldCloneMeta = %v/%v, want none",
				got, err)
		}
	})

	t.Run("an area with no free run", func(t *testing.T) {
		meta, node := formatted(t)
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId+1, total); err != nil {
			t.Fatalf("whole-area AllocCloneMeta: %v", err)
		}
		node.Reset()
		_, held := meta.HeldCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 1)
		if !isNoFreeRun(held) {
			t.Errorf("HeldCloneMeta in a full area = %v, want the typed "+
				"wait", held)
		}
		_, alloc := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 1)
		same(t, held, alloc)
		assertNoWrite(t, node, "a full area")
	})

	t.Run("a disk this node may not use", func(t *testing.T) {
		meta, node := formatted(t)
		// The area is full, so only the gate stands between the calls and
		// the typed wait.
		if _, err := meta.AllocCloneMeta(
			ctx, testCluster, testDn, testSp, testMigrId+1, total); err != nil {
			t.Fatalf("whole-area AllocCloneMeta: %v", err)
		}
		unconfirmed := reopen(node)
		_, held := unconfirmed.HeldCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 1)
		_, alloc := unconfirmed.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 1)
		same(t, held, alloc)
		foreign := reopen(node)
		if err := foreign.EnsureFormatted(ctx, testCluster, testDn+1,
			metaExtentSize, mayFormat); err == nil {
			t.Fatal("EnsureFormatted accepted another node's disk")
		}
		node.Reset()
		_, held = foreign.HeldCloneMeta(ctx, testCluster, testDn+1, testSp, testMigrId, 1)
		if held == nil || isNoFreeRun(held) {
			t.Errorf("HeldCloneMeta on another node's full disk = %v, "+
				"want its identity refused", held)
		}
		_, alloc = foreign.AllocCloneMeta(ctx, testCluster, testDn+1, testSp, testMigrId, 1)
		same(t, held, alloc)
		assertNoWrite(t, node, "another node's disk")
	})
}

// DN13: the chosen slot's first 8 KiB is zeroed *before* the record is
// persisted, so a crash can never leave a stale dm-clone superblock behind a
// live record.
func TestDiskMetaCloneMetaZeroedBeforeRecord(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	// Plant a superblock-shaped pattern where the slot will land.
	stale := make([]byte, 8*1024)
	for i := range stale {
		stale[i] = 0xa5
	}
	node.corruptBlock(metaDisk, common.DnCloneMetaOffset, stale)

	node.Reset()
	rec, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
	if err != nil {
		t.Fatalf("AllocCloneMeta: %v", err)
	}
	if rec.GetUnitStart() != 0 || rec.GetUnitCount() != 2 {
		t.Errorf("record = %v, want 2 units at 0", rec)
	}
	assertOrder(t, node,
		fmt.Sprintf("writeblock %s off=%d len=8192",
			metaDisk, common.DnCloneMetaOffset),
		fmt.Sprintf("writeblock %s off=%d", metaDisk, common.DnTableSlotBOffset),
	)
	got, err := node.readBlock(ctx, metaDisk, common.DnCloneMetaOffset, 8192)
	if err != nil {
		t.Fatalf("readBlock: %v", err)
	}
	for i, b := range got {
		if b != 0 {
			t.Fatalf("byte %d of the fresh slot = %#x, want 0", i, b)
		}
	}

	// Re-calling returns the same record and re-zeroes nothing.
	node.Reset()
	again, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2)
	if err != nil {
		t.Fatalf("re-AllocCloneMeta: %v", err)
	}
	if again.GetUnitStart() != rec.GetUnitStart() {
		t.Errorf("re-AllocCloneMeta moved the slot")
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("a converged clone-meta record was rewritten: %s", call)
		}
	}

	// A second migration lands after the first, contiguously.
	next, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId+1, 1)
	if err != nil {
		t.Fatalf("second AllocCloneMeta: %v", err)
	}
	if next.GetUnitStart() != 2 || next.GetUnitCount() != 1 {
		t.Errorf("second record = %v, want 1 unit at 2", next)
	}
}

// ---------------------------------------------------------------------------
// Rule 5 — free is idempotent; the zeroed count; the sweep snapshots
// ---------------------------------------------------------------------------

func TestDiskMetaFreeIsIdempotent(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 2, 2*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if _, err := meta.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
		t.Fatalf("AllocCloneMeta: %v", err)
	}
	if err := meta.FreeSide(ctx, testCluster, testDn, testSp, testSide); err != nil {
		t.Fatalf("FreeSide: %v", err)
	}
	if err := meta.FreeCloneMeta(ctx, testCluster, testDn, testSp, testMigrId); err != nil {
		t.Fatalf("FreeCloneMeta: %v", err)
	}

	node.Reset()
	if err := meta.FreeSide(ctx, testCluster, testDn, testSp, testSide); err != nil {
		t.Errorf("second FreeSide: %v", err)
	}
	if err := meta.FreeSide(ctx, testCluster, testDn, testSp, 0xdead); err != nil {
		t.Errorf("FreeSide of an unknown side: %v", err)
	}
	if err := meta.FreeCloneMeta(ctx, testCluster, testDn, testSp, testMigrId); err != nil {
		t.Errorf("second FreeCloneMeta: %v", err)
	}
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("an idempotent free wrote: %s", call)
		}
	}
	// The space came back.
	if got := meta.Describe(); !strings.Contains(
		got, fmt.Sprintf("free_ext=%d", metaExtCnt)) {
		t.Errorf("Describe = %q, want every extent free again", got)
	}
	if got := meta.Describe(); !strings.Contains(got, "free_meta_units=48") {
		t.Errorf("Describe = %q, want every unit free again", got)
	}
}

// The DN9 batch setter in bytes: it advances the zeroed count as a prefix,
// a replay at or below the count writes nothing, and progress survives the
// A/B slot round trip.
func TestDiskMetaSetSideZeroed(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	const mib = metaExtentSize
	if _, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, 4, 4*mib); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	rec, _, _ := meta.LookupSide(ctx, testSp, testSide)
	if sideZeroedBytes(rec) != 0 || sideFullyZeroed(rec) {
		t.Fatalf("a fresh record is already zeroed: %d/%d",
			sideZeroedBytes(rec), sideZeroBytes(rec))
	}
	if from, count, ok := sideNextZeroBatch(rec, 10*mib); !ok ||
		from != 0 || count != 4*mib {
		t.Fatalf("first batch = (%d,%d,%v), want (0,%d,true)",
			from, count, ok, 4*mib)
	}
	// meta_info carries the same fact per node: provisioning= counts the sides
	// whose length to zero is not yet zeroed, not the sides (DN18). An
	// operator reading it on a fully provisioned DN must see 0.
	if got := meta.Describe(); !strings.Contains(got, "provisioning=1") {
		t.Errorf("Describe() = %q, want provisioning=1 while the side is "+
			"being zeroed", got)
	}

	// An empty range is a no-op, not an error, and writes nothing.
	node.Reset()
	if err := meta.SetSideZeroed(ctx, testCluster, testDn, testSp, testSide, mib, mib); err != nil {
		t.Fatalf("empty SetSideZeroed: %v", err)
	}
	assertNoWrite(t, node, "an empty zeroed range")

	if err := meta.SetSideZeroed(ctx, testCluster, testDn, testSp, testSide, 0, mib); err != nil {
		t.Fatalf("SetSideZeroed: %v", err)
	}
	rec, _, _ = meta.LookupSide(ctx, testSp, testSide)
	if sideZeroedBytes(rec) != mib || sideFullyZeroed(rec) {
		t.Errorf("after [0,1 MiB): %d/%d zeroed, done=%v",
			sideZeroedBytes(rec), sideZeroBytes(rec), sideFullyZeroed(rec))
	}
	if from, count, ok := sideNextZeroBatch(rec, 10*mib); !ok ||
		from != mib || count != 3*mib {
		t.Errorf("second batch = (%d,%d,%v), want (%d,%d,true)",
			from, count, ok, mib, 3*mib)
	}

	// A batch at or below the count issues no write: that is what makes a
	// restart's replay free (SH16).
	node.Reset()
	for _, tc := range []struct{ from, to uint64 }{
		{0, mib}, {0, mib / 2}, {mib / 2, mib},
	} {
		if err := meta.SetSideZeroed(
			ctx, testCluster, testDn, testSp, testSide, tc.from, tc.to); err != nil {
			t.Fatalf("replayed SetSideZeroed [%d,%d): %v", tc.from, tc.to, err)
		}
	}
	assertNoWrite(t, node, "re-zeroing an already-zeroed range")

	// A batch that starts above the count would mark bytes no batch zeroed:
	// refused, before any write.
	node.Reset()
	if err := meta.SetSideZeroed(
		ctx, testCluster, testDn, testSp, testSide, 2*mib, 3*mib); err == nil ||
		err.Error() != fmt.Sprintf("zeroed range [%d,%d) leaves a gap "+
			"after the %d bytes already zeroed", 2*mib, 3*mib, mib) {
		t.Errorf("a gap = %v, want the gap refusal", err)
	}
	assertNoWrite(t, node, "a zeroed range past a gap")

	// A batch that starts inside the count and ends past it advances it.
	if err := meta.SetSideZeroed(
		ctx, testCluster, testDn, testSp, testSide, mib/2, 4*mib); err != nil {
		t.Fatalf("SetSideZeroed: %v", err)
	}
	rec, _, _ = meta.LookupSide(ctx, testSp, testSide)
	if !sideFullyZeroed(rec) || sideZeroedBytes(rec) != 4*mib {
		t.Errorf("after [0.5,4 MiB) the side is not done: %d/%d",
			sideZeroedBytes(rec), sideZeroBytes(rec))
	}
	if _, _, ok := sideNextZeroBatch(rec, 10*mib); ok {
		t.Error("a zeroed side still offers a batch")
	}
	if got := meta.Describe(); !strings.Contains(got, "sides=1") ||
		!strings.Contains(got, "provisioning=0") {
		t.Errorf("Describe() = %q, want sides=1 with provisioning=0 once "+
			"the length is zeroed", got)
	}

	// Out of range and inverted ranges are refused, and refused before any
	// write: the record's own length to zero bounds the count, so a batch
	// computed against a stale record can never mark bytes past it.
	node.Reset()
	for _, tc := range []struct{ from, to uint64 }{
		{0, 4*mib + common.DnZeroAlign}, {3 * mib, mib}, {4 * mib, 8 * mib},
	} {
		err := meta.SetSideZeroed(ctx, testCluster, testDn, testSp, testSide, tc.from, tc.to)
		if err == nil {
			t.Errorf("SetSideZeroed accepted [%d,%d)", tc.from, tc.to)
			continue
		}
		if err.Error() != fmt.Sprintf(
			"zeroed range [%d,%d) is outside the side's %d bytes to zero",
			tc.from, tc.to, 4*mib) {
			t.Errorf("range error = %v", err)
		}
	}
	assertNoWrite(t, node, "an out-of-range zeroed range")

	if err := meta.SetSideZeroed(
		ctx, testCluster, testDn, testSp, 0xdead, 0, common.DnZeroAlign); err == nil {
		t.Error("SetSideZeroed accepted an unknown side")
	}

	// The count survives a reload — the disk, not the local store, is
	// authoritative ([D13]), and every batch went through the alternating
	// A/B slots.
	back := reopen(node)
	rec, ok, _ := back.LookupSide(ctx, testSp, testSide)
	if !ok || !sideFullyZeroed(rec) {
		t.Error("the zeroed count did not survive a reload")
	}

	// The [D15] invariant: zeroed is a property of the side's ALLOCATION, not of
	// the disk extent. Freeing and re-allocating the same ids hands back the
	// same extents with a record that starts with nothing zeroed again.
	if err := meta.FreeSide(ctx, testCluster, testDn, testSp, testSide); err != nil {
		t.Fatalf("FreeSide: %v", err)
	}
	again, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, 4, 4*mib)
	if err != nil {
		t.Fatalf("re-AllocSide: %v", err)
	}
	if again.GetRunList()[0].GetStart() != 0 {
		t.Fatalf("the re-allocation moved: %v", again.GetRunList())
	}
	if sideZeroedBytes(again) != 0 || sideFullyZeroed(again) {
		t.Errorf("a re-allocated side inherited a zeroed count: %d/%d",
			sideZeroedBytes(again), sideZeroBytes(again))
	}
}

// The record's two byte fields round-trip through the A/B slots: AllocSide
// writes the length to zero, SetSideZeroed the count, and a second DiskMeta
// over the same disk reads both back, through LookupSide and the sweep's
// snapshot alike. The field numbers the record reserves stay reserved and
// name no field.
func TestDiskMetaSideRecordBytes(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	const zero = 2<<20 + 8<<10
	if _, err := meta.AllocSide(ctx, testCluster, testDn, testSp, testSide, 4, zero); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if err := meta.SetSideZeroed(ctx, testCluster, testDn, testSp, testSide, 0, 1<<20); err != nil {
		t.Fatalf("SetSideZeroed: %v", err)
	}
	back := reopen(node)
	if err := back.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	rec, ok, err := back.LookupSide(ctx, testSp, testSide)
	if err != nil || !ok {
		t.Fatalf("LookupSide after a reload: %v %v", ok, err)
	}
	if sideZeroBytes(rec) != zero || sideZeroedBytes(rec) != 1<<20 {
		t.Errorf("reloaded zeroed/zero bytes = %d/%d, want %d/%d",
			sideZeroedBytes(rec), sideZeroBytes(rec), 1<<20, zero)
	}
	recs := mustSideRecords(t, back, ctx)
	if len(recs) != 1 || sideZeroBytes(recs[0]) != zero ||
		sideZeroedBytes(recs[0]) != 1<<20 {
		t.Errorf("SideRecords after a reload = %v", recs)
	}
	// The count resumes where the reload found it.
	if from, count, ok := sideNextZeroBatch(rec, 64<<20); !ok ||
		from != 1<<20 || count != zero-1<<20 {
		t.Errorf("next batch after a reload = (%d,%d,%v), want (%d,%d,true)",
			from, count, ok, 1<<20, zero-1<<20)
	}

	assertReservedNumbers(t,
		(&pb.DnDiskTable_SideRecord{}).ProtoReflect().Descriptor(), 3, 5)
}

// assertReservedNumbers checks that a message reserves each number and has
// no field at it. It reads the descriptor and decodes nothing: protobuf
// decodes a value whose wire type does not match its field into unknown
// fields with no error, so a check by decoding can pass whether or not a
// field has taken the number.
func assertReservedNumbers(
	t *testing.T,
	md protoreflect.MessageDescriptor,
	numbers ...protoreflect.FieldNumber,
) {
	t.Helper()
	for _, n := range numbers {
		if !md.ReservedRanges().Has(n) {
			t.Errorf("%s does not reserve field number %d", md.FullName(), n)
		}
		if fd := md.Fields().ByNumber(n); fd != nil {
			t.Errorf("%s has field %s at the reserved number %d",
				md.FullName(), fd.Name(), n)
		}
	}
}

// sideNextZeroBatch walks a side in batch-sized steps and stops exactly at
// the record's length to zero, which here is no whole number of batches nor
// of extents: the last batch is cut short at the length, byte for byte. A
// count set from outside — a restart's stored one — is where the walk
// resumes, not the next batch boundary.
func TestDiskMetaNextZeroBatchSteps(t *testing.T) {
	meta, _ := formatted(t)
	ctx := context.Background()
	const extCnt = 22
	const zero = 21<<20 + 8<<10
	const batch = 10 << 20
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, extCnt, zero); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}

	want := [][2]uint64{{0, 10 << 20}, {10 << 20, 10 << 20},
		{20 << 20, 1<<20 + 8<<10}}
	for _, step := range want {
		rec, _, _ := meta.LookupSide(ctx, testSp, testSide)
		from, count, ok := sideNextZeroBatch(rec, batch)
		if !ok || from != step[0] || count != step[1] {
			t.Fatalf("batch = (%d,%d,%v), want (%d,%d,true)",
				from, count, ok, step[0], step[1])
		}
		if err := meta.SetSideZeroed(
			ctx, testCluster, testDn, testSp, testSide, from, from+count); err != nil {
			t.Fatalf("SetSideZeroed: %v", err)
		}
	}
	rec, _, _ := meta.LookupSide(ctx, testSp, testSide)
	if _, _, ok := sideNextZeroBatch(rec, batch); ok {
		t.Error("the walk did not stop at the side's length to zero")
	}
	if got := sideZeroedBytes(rec); got != zero {
		t.Errorf("zeroed count = %d, want %d", got, zero)
	}

	// A count stored mid-batch is where the next batch starts.
	if err := meta.FreeSide(ctx, testCluster, testDn, testSp, testSide); err != nil {
		t.Fatalf("FreeSide: %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, extCnt, zero); err != nil {
		t.Fatalf("re-AllocSide: %v", err)
	}
	if err := meta.SetSideZeroed(
		ctx, testCluster, testDn, testSp, testSide, 0, 3<<20+4<<10); err != nil {
		t.Fatalf("SetSideZeroed: %v", err)
	}
	rec, _, _ = meta.LookupSide(ctx, testSp, testSide)
	from, count, ok := sideNextZeroBatch(rec, batch)
	if !ok || from != 3<<20+4<<10 || count != batch {
		t.Errorf("batch from a stored count = (%d,%d,%v), want (%d,%d,true)",
			from, count, ok, 3<<20+4<<10, batch)
	}
	// A record with no length to zero offers nothing, and is never done.
	empty := &pb.DnDiskTable_SideRecord{}
	if _, _, ok := sideNextZeroBatch(empty, batch); ok ||
		sideFullyZeroed(empty) {
		t.Error("a record with a length of zero offered a batch or read " +
			"as done")
	}
}

// assertNoWrite fails when anything reached the disk since the last Reset.
func assertNoWrite(t *testing.T, node *fakeNode, what string) {
	t.Helper()
	for _, call := range node.Calls() {
		if strings.HasPrefix(call, "writeblock") {
			t.Errorf("%s wrote: %s", what, call)
		}
	}
}

func TestDiskMetaRecordSnapshots(t *testing.T) {
	meta, _ := formatted(t)
	ctx := context.Background()
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 1, metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if _, err := meta.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
		t.Fatalf("AllocCloneMeta: %v", err)
	}
	if got := mustSideRecords(t, meta, ctx); len(got) != 2 {
		t.Errorf("SideRecords = %d records, want 2", len(got))
	}
	if got := mustCloneMetaRecords(t, meta, ctx); len(got) != 1 {
		t.Errorf("CloneMetaRecords = %d records, want 1", len(got))
	}
	// The snapshot is a copy of the slice: appending to it cannot corrupt
	// the live table.
	snapshot := mustSideRecords(t, meta, ctx)
	snapshot = append(snapshot, nil)
	if got := mustSideRecords(t, meta, ctx); len(got) != 2 {
		t.Errorf("the live table was disturbed: %d records", len(got))
	}
	_ = snapshot
}

// TestDiskMetaKeepsFieldsItDoesNotKnow pins the keep rule of the disk
// format (dnagent.md DN5; architecture.md, [D13]): a volume table that
// carries fields this build does not know, on the table, on a side record
// and on a clone-metadata record, keeps every one of them, byte for byte,
// through a reload and a rewrite by each kind of mutation — a zeroed count,
// an allocation, a free of another side and a free of another clone-metadata
// record — and a second reload.
func TestDiskMetaKeepsFieldsItDoesNotKnow(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()
	const (
		keptSide, freedSide, newSide = uint64(0x41), uint64(0x42), uint64(0x43)
		keptMigr, freedMigr          = uint64(0x51), uint64(0x52)
	)
	for _, side := range []uint64{keptSide, freedSide} {
		if _, err := meta.AllocSide(ctx, testCluster, testDn, testSp, side, 2, 2*metaExtentSize); err != nil {
			t.Fatalf("AllocSide %x: %v", side, err)
		}
	}
	for _, migr := range []uint64{keptMigr, freedMigr} {
		if _, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, migr, 2); err != nil {
			t.Fatalf("AllocCloneMeta %x: %v", migr, err)
		}
	}
	// Fields a later build might add, at numbers this one leaves free: a
	// varint on the table, bytes on the side record, a fixed64 on the
	// clone-metadata record.
	tableUnknown := protowire.AppendVarint(protowire.AppendTag(nil, 100, protowire.VarintType), 7)
	sideUnknown := protowire.AppendBytes(protowire.AppendTag(nil, 101, protowire.BytesType), []byte("later"))
	metaUnknown := protowire.AppendFixed64(protowire.AppendTag(nil, 102, protowire.Fixed64Type), 0x0102030405060708)
	meta.mu.Lock()
	next := proto.Clone(meta.table).(*pb.DnDiskTable)
	next.ProtoReflect().SetUnknown(tableUnknown)
	findSide(next, testSp, keptSide).ProtoReflect().SetUnknown(sideUnknown)
	findCloneMeta(next, testSp, keptMigr).ProtoReflect().SetUnknown(metaUnknown)
	err := meta.save(ctx, next)
	meta.mu.Unlock()
	if err != nil {
		t.Fatalf("save: %v", err)
	}

	again := reopen(node)
	if err := again.EnsureFormatted(ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	if err := again.SetSideZeroed(ctx, testCluster, testDn, testSp, keptSide, 0, metaExtentSize); err != nil {
		t.Fatalf("SetSideZeroed: %v", err)
	}
	if _, err := again.AllocSide(ctx, testCluster, testDn, testSp, newSide, 1, metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if err := again.FreeSide(ctx, testCluster, testDn, testSp, freedSide); err != nil {
		t.Fatalf("FreeSide: %v", err)
	}
	if err := again.FreeCloneMeta(ctx, testCluster, testDn, testSp, freedMigr); err != nil {
		t.Fatalf("FreeCloneMeta: %v", err)
	}

	last := reopen(node)
	if err := last.EnsureFormatted(ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	last.mu.Lock()
	defer last.mu.Unlock()
	table := last.table
	kept := findSide(table, testSp, keptSide)
	keptMeta := findCloneMeta(table, testSp, keptMigr)
	if kept == nil || keptMeta == nil || findSide(table, testSp, newSide) == nil ||
		findSide(table, testSp, freedSide) != nil || findCloneMeta(table, testSp, freedMigr) != nil {
		t.Fatalf("the mutations did not land: %v", table)
	}
	if kept.GetZeroedBytes() != metaExtentSize {
		t.Errorf("side %x zeroed %d, want %d", keptSide, kept.GetZeroedBytes(), metaExtentSize)
	}
	for _, c := range []struct {
		what      string
		got, want []byte
	}{
		{"the table", table.ProtoReflect().GetUnknown(), tableUnknown},
		{"the side record", kept.ProtoReflect().GetUnknown(), sideUnknown},
		{"the clone-metadata record", keptMeta.ProtoReflect().GetUnknown(), metaUnknown},
	} {
		if string(c.got) != string(c.want) {
			t.Errorf("%s keeps unknown bytes %x, want %x", c.what, c.got, c.want)
		}
	}
}

// The envelope: the magics, the version, the seq and the format_uuid that
// architecture.md, Disk node, names, at the byte offsets diskmeta.go's
// "Envelope layout" block fixes (dnagent.md DN5).
func TestDiskMetaEnvelopeLayout(t *testing.T) {
	_, node := formatted(t)
	ctx := context.Background()

	hdr, err := node.readBlock(
		ctx, metaDisk, common.DnHeaderOffset, common.DnHeaderSize)
	if err != nil {
		t.Fatalf("readBlock: %v", err)
	}
	if string(hdr[0:8]) != "DNVDISK1" {
		t.Errorf("header magic = %q", hdr[0:8])
	}
	if got := binary.LittleEndian.Uint32(hdr[8:12]); got != 2 {
		t.Errorf("header version = %d, want 2", got)
	}

	slot, err := node.readBlock(ctx, metaDisk, common.DnTableSlotAOffset, 4096)
	if err != nil {
		t.Fatalf("readBlock: %v", err)
	}
	if string(slot[0:8]) != "DNVTABL1" {
		t.Errorf("slot magic = %q", slot[0:8])
	}
	if got := binary.LittleEndian.Uint64(slot[16:24]); got != 1 {
		t.Errorf("slot seq = %d, want 1", got)
	}
	uuid := binary.LittleEndian.Uint64(slot[8:16])
	if uuid == 0 {
		t.Error("format_uuid is 0; a wiped slot would then look valid")
	}

	// The layout constants must not overlap and must tile up to the data
	// area — a later edit that breaks this is a format-version bump.
	if common.DnHeaderOffset+common.DnHeaderSize > common.DnTableSlotAOffset {
		t.Error("the header overlaps table slot A")
	}
	if common.DnTableSlotAOffset+common.DnTableSlotSize >
		common.DnTableSlotBOffset {
		t.Error("table slot A overlaps slot B")
	}
	if common.DnTableSlotBOffset+common.DnTableSlotSize >
		common.DnCloneMetaOffset {
		t.Error("table slot B overlaps the clone-metadata area")
	}
	if common.DnCloneMetaOffset+common.DnCloneMetaSize !=
		common.DnDataOffset {
		t.Error("the clone-metadata area does not end at the data area")
	}
	if common.DnCloneMetaSize%common.DnCloneMetaUnit != 0 {
		t.Error("the clone-metadata area is not a whole number of units")
	}
}

func mustSideRecords(
	t *testing.T, meta *DiskMeta, ctx context.Context,
) []*pb.DnDiskTable_SideRecord {
	t.Helper()
	recs, err := meta.SideRecords(ctx)
	if err != nil {
		t.Fatalf("SideRecords: %v", err)
	}
	return recs
}

func mustCloneMetaRecords(
	t *testing.T, meta *DiskMeta, ctx context.Context,
) []*pb.DnDiskTable_CloneMetaRecord {
	t.Helper()
	recs, err := meta.CloneMetaRecords(ctx)
	if err != nil {
		t.Fatalf("CloneMetaRecords: %v", err)
	}
	return recs
}

// A volume table that outgrows the first 4 KiB block exercises the slot's
// two-part read path (envelope block, then the remainder the length field
// asks for). Nothing else in the suite makes the table that big.
func TestDiskMetaMultiBlockSlot(t *testing.T) {
	meta, node := formatted(t)
	ctx := context.Background()

	// One extent each, ids wide enough that the serialized records are not
	// varint-tiny: 256 of them run the table well past one block.
	for i := uint64(0); i < metaExtCnt; i++ {
		if _, err := meta.AllocSide(ctx, testCluster, testDn, 0xdeadbeefcafe0000+i,
			0xfeedfacefeed0000+i, 1, metaExtentSize); err != nil {
			t.Fatalf("AllocSide %d: %v", i, err)
		}
	}
	var largest uint64
	for _, call := range node.Calls() {
		var off, ln uint64
		if _, err := fmt.Sscanf(call,
			"writeblock "+metaDisk+" off=%d len=%d", &off, &ln); err == nil {
			if ln > largest {
				largest = ln
			}
		}
	}
	if largest <= dnSlotBlock {
		t.Fatalf("the table never exceeded one %d-byte block (largest write "+
			"%d); this test is not exercising the multi-block path",
			dnSlotBlock, largest)
	}

	// Every record must come back from disk, byte for byte.
	back := reopen(node)
	recs, err := back.SideRecords(ctx)
	if err != nil {
		t.Fatalf("SideRecords: %v", err)
	}
	if uint64(len(recs)) != metaExtCnt {
		t.Fatalf("reloaded %d records, want %d", len(recs), metaExtCnt)
	}
	seen := map[uint64]bool{}
	for i := uint64(0); i < metaExtCnt; i++ {
		rec, ok, err := back.LookupSide(ctx,
			0xdeadbeefcafe0000+i, 0xfeedfacefeed0000+i)
		if !ok || err != nil {
			t.Fatalf("record %d missing after reload: %v", i, err)
		}
		if runTotal(rec) != 1 {
			t.Fatalf("record %d has %d extents, want 1", i, runTotal(rec))
		}
		if sideZeroBytes(rec) != metaExtentSize || sideZeroedBytes(rec) != 0 {
			t.Fatalf("record %d zeroed/zero bytes = %d/%d after reload, "+
				"want 0/%d", i, sideZeroedBytes(rec), sideZeroBytes(rec),
				metaExtentSize)
		}
		idx := rec.GetRunList()[0].GetStart()
		if seen[idx] {
			t.Fatalf("extent %d handed out twice", idx)
		}
		seen[idx] = true
	}
	// A torn multi-block slot still falls back to the older one.
	node.corruptBlock(metaDisk, common.DnTableSlotAOffset+dnSlotBlock+8,
		[]byte{0xff, 0xff, 0xff, 0xff})
	node.corruptBlock(metaDisk, common.DnTableSlotBOffset+dnSlotBlock+8,
		[]byte{0xff, 0xff, 0xff, 0xff})
	if _, err := reopen(node).SideRecords(ctx); err == nil {
		t.Error("a torn multi-block slot was accepted")
	}
}

// The fragmentation fallback must be deterministic: the same disk state
// produces the same layout, whichever DiskMeta computes it.
func TestDiskMetaAllocIsDeterministic(t *testing.T) {
	ctx := context.Background()
	// Fill the disk with 1-extent sides and free every other one: the
	// largest free run is 1, so the request below cannot be satisfied
	// contiguously and must go through the largest-first fallback.
	layout := func() string {
		meta, _ := formatted(t)
		for i := uint64(0); i < metaExtCnt; i++ {
			if _, err := meta.AllocSide(
				ctx, testCluster, testDn, 1, i, 1, metaExtentSize); err != nil {
				t.Fatalf("alloc %d: %v", i, err)
			}
		}
		for i := uint64(1); i < metaExtCnt; i += 2 {
			if err := meta.FreeSide(ctx, testCluster, testDn, 1, i); err != nil {
				t.Fatalf("free %d: %v", i, err)
			}
		}
		rec, err := meta.AllocSide(ctx, testCluster, testDn, 3, 99, 7, 7*metaExtentSize)
		if err != nil {
			t.Fatalf("fragmented alloc: %v", err)
		}
		return fmt.Sprintf("%v", rec.GetRunList())
	}
	first := layout()
	if second := layout(); first != second {
		t.Errorf("allocation is not deterministic:\n  %s\n  %s", first, second)
	}
	if strings.Count(first, "count:1") != 7 {
		t.Errorf("the fallback did not stitch seven 1-extent runs: %s", first)
	}
}

// ---------------------------------------------------------------------------
// SH15 — the soft timeout on every block call
// ---------------------------------------------------------------------------

// TestDiskMetaBlockCallsCarryTheSoftTimeout: DiskMeta calls the OsClient
// directly, so each ReadBlock, ReadBlockDirect and WriteBlock it makes must
// reach it on a ctx carrying the soft timeout of agent.CmdCtx (architecture.md,
// Common validation; SH15). The ctx the test hands in carries no deadline, so any
// deadline a call carries is DiskMeta's own.
func TestDiskMetaBlockCallsCarryTheSoftTimeout(t *testing.T) {
	_, node := newTestMeta(t)
	oc := node.osClient()
	var reads, directReads, writes int
	var unbounded []string
	bounded := func(ctx context.Context) bool {
		deadline, ok := ctx.Deadline()
		return ok &&
			time.Until(deadline) <= common.CmdSoftTimeout*time.Second
	}
	readBlock, writeBlock := oc.ReadBlockFn, oc.WriteBlockFn
	readDirect := oc.ReadBlockDirectFn
	oc.ReadBlockDirectFn = func(
		ctx context.Context, path string, offset uint64, length uint64,
	) ([]byte, error) {
		directReads++
		if !bounded(ctx) {
			unbounded = append(unbounded,
				fmt.Sprintf("readblockdirect off=%d len=%d", offset, length))
		}
		return readDirect(ctx, path, offset, length)
	}
	oc.ReadBlockFn = func(
		ctx context.Context, path string, offset uint64, length uint64,
	) ([]byte, error) {
		reads++
		if !bounded(ctx) {
			unbounded = append(unbounded,
				fmt.Sprintf("readblock off=%d len=%d", offset, length))
		}
		return readBlock(ctx, path, offset, length)
	}
	oc.WriteBlockFn = func(
		ctx context.Context, path string, offset uint64, data []byte,
	) error {
		writes++
		if !bounded(ctx) {
			unbounded = append(unbounded,
				fmt.Sprintf("writeblock off=%d len=%d", offset, len(data)))
		}
		return writeBlock(ctx, path, offset, data)
	}
	open := func() *DiskMeta {
		meta := NewDiskMeta(oc, metaDisk)
		meta.SetDiskSize(metaDiskSize)
		return meta
	}
	ctx := context.Background()

	// EnsureFormatted's header read and its slot and header writes, a table
	// write, the clone-metadata zeroing, a header probe, and a fresh load of
	// the header and both slots: every read is a direct one (DN18), so a
	// buffered read is a fault too.
	meta := open()
	if err := meta.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 1, metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if _, err := meta.AllocCloneMeta(
		ctx, testCluster, testDn, testSp, testMigrId, 1); err != nil {
		t.Fatalf("AllocCloneMeta: %v", err)
	}
	if _, err := meta.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize); err != nil {
		t.Fatalf("ProbeHeader: %v", err)
	}
	if _, err := open().SideRecords(ctx); err != nil {
		t.Fatalf("SideRecords after a reload: %v", err)
	}

	if directReads == 0 || writes == 0 {
		t.Fatalf("%d direct reads and %d block writes: the check is "+
			"vacuous", directReads, writes)
	}
	if reads != 0 {
		t.Errorf("%d buffered block reads, want none: the disk is read "+
			"past the page cache alone", reads)
	}
	if len(unbounded) != 0 {
		t.Errorf("block calls without the SH15 soft timeout: %v",
			unbounded)
	}
}

// ---------------------------------------------------------------------------
// The disk counts (DN18)
// ---------------------------------------------------------------------------

// TestDiskMetaCountsNeedAKnownConfirmedTable pins the gates of the disk
// counts: they come only from a table loaded under a header this node has
// confirmed for exactly the asking dn (confirmedForLocked), and only once a read
// of the disk's size has answered. Without either, the extent counts would
// read as zero rather than as unknown, so there are no counts at all.
func TestDiskMetaCountsNeedAKnownConfirmedTable(t *testing.T) {
	ctx := context.Background()
	present := func(meta *DiskMeta) bool {
		return meta.Counts(testCluster, testDn, nil) != nil
	}

	// The control: a formatted, confirmed table on a disk of known size.
	meta, node := formatted(t)
	if !present(meta) {
		t.Fatal("a confirmed table on a disk of known size gave no counts")
	}
	// Asked for by another dn, or by the same dn id of another cluster.
	if meta.Counts(testCluster, testDn+1, nil) != nil {
		t.Error("another dn got this dn's counts")
	}
	if meta.Counts(testCluster+1, testDn, nil) != nil {
		t.Error("another cluster's dn got this dn's counts")
	}

	// A blank disk, before any converge and after one refused to format it.
	blank, _ := newTestMeta(t)
	if present(blank) {
		t.Error("a disk no converge has seen gave counts")
	}
	refuse := func(context.Context) error {
		return fmt.Errorf("a live device maps the disk")
	}
	if err := blank.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, refuse); err == nil {
		t.Fatal("EnsureFormatted formatted past its gate")
	}
	if present(blank) {
		t.Error("an unformatted disk gave counts")
	}

	// A confirmed table on a disk whose size no read has answered, until
	// one has.
	sizeless := NewDiskMeta(node.osClient(), metaDisk)
	if err := sizeless.EnsureFormatted(
		ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
		t.Fatalf("EnsureFormatted: %v", err)
	}
	if present(sizeless) {
		t.Error("a disk of unknown size gave counts")
	}
	sizeless.SetDiskSize(metaDiskSize)
	if !present(sizeless) {
		t.Error("the size read answered, and still no counts")
	}

	// A table a probe loaded, which no converge has confirmed.
	probed := reopen(node)
	if _, err := probed.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize); err != nil {
		t.Fatalf("ProbeHeader: %v", err)
	}
	if present(probed) {
		t.Error("a table no converge confirmed gave counts")
	}

	// A foreign disk: the converge asked for another dn than the header's.
	foreign := reopen(node)
	if err := foreign.EnsureFormatted(
		ctx, testCluster, testDn+1, metaExtentSize, mayFormat); err == nil {
		t.Fatal("EnsureFormatted accepted a foreign disk")
	}
	for _, dn := range []uint64{testDn, testDn + 1} {
		if foreign.Counts(testCluster, dn, nil) != nil {
			t.Errorf("a foreign disk gave counts to dn %d", dn)
		}
	}

	// A table a probe dropped once the header was wiped.
	node.corruptBlock(metaDisk, common.DnHeaderOffset,
		make([]byte, common.DnHeaderSize))
	if _, err := meta.ProbeHeader(
		ctx, testCluster, testDn, metaExtentSize); err == nil {
		t.Fatal("ProbeHeader accepted a wiped header")
	}
	if present(meta) {
		t.Error("a dropped table gave counts")
	}
}

// TestDiskMetaCountsValues checks the numbers against the allocations behind
// them, and against the meta row's text, which reads them through the same
// computation (countsLocked).
func TestDiskMetaCountsValues(t *testing.T) {
	meta, _ := formatted(t)
	ctx := context.Background()
	check := func(what string, free, sides, units uint64) {
		t.Helper()
		got := meta.Counts(testCluster, testDn, nil)
		if got.GetTotalExtCnt() != metaExtCnt ||
			got.GetFreeExtCnt() != free ||
			got.GetSideRecCnt() != sides ||
			got.GetFreeMetaUnits() != units {
			t.Errorf("%s: counts = %v, want %d extents, %d free, "+
				"%d side records, %d free units",
				what, got, metaExtCnt, free, sides, units)
		}
		desc := meta.Describe()
		for _, want := range []string{
			fmt.Sprintf(" sides=%d ", sides),
			fmt.Sprintf(" free_ext=%d ", free),
			fmt.Sprintf(" free_meta_units=%d ", units),
		} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s: the meta row reads %q, without %q",
					what, desc, strings.TrimSpace(want))
			}
		}
	}
	all := uint64(common.DnCloneMetaUnitCnt)

	check("a fresh table", metaExtCnt, 0, all)
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide, 4, 4*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	if _, err := meta.AllocSide(
		ctx, testCluster, testDn, testSp, testSide2, 3, 3*metaExtentSize); err != nil {
		t.Fatalf("AllocSide: %v", err)
	}
	check("two sides", metaExtCnt-7, 2, all)
	if _, err := meta.AllocCloneMeta(ctx, testCluster, testDn, testSp, testMigrId, 2); err != nil {
		t.Fatalf("AllocCloneMeta: %v", err)
	}
	check("a clone-metadata run", metaExtCnt-7, 2, all-2)
	if err := meta.FreeSide(ctx, testCluster, testDn, testSp, testSide); err != nil {
		t.Fatalf("FreeSide: %v", err)
	}
	check("a side freed", metaExtCnt-3, 1, all-2)
}

// TestDiskMetaCountsMatchTheSideList pins side_recs_match: the side records
// name exactly the sides of the request's list, by sp id and side id, the leg
// id and the order aside.
func TestDiskMetaCountsMatchTheSideList(t *testing.T) {
	meta, _ := formatted(t)
	ctx := context.Background()
	ptr := func(sp, leg, side uint64) *pb.SidePointer {
		return &pb.SidePointer{SpId: sp, LegId: leg, SideId: side}
	}
	match := func(ptrs ...*pb.SidePointer) bool {
		return meta.Counts(testCluster, testDn, ptrs).GetSideRecsMatch()
	}
	if !match() {
		t.Error("no record and an empty list do not match")
	}
	if match(ptr(testSp, testLeg, testSide)) {
		t.Error("no record matches a list naming a side")
	}
	for _, side := range []uint64{testSide, testSide2} {
		if _, err := meta.AllocSide(
			ctx, testCluster, testDn, testSp, side, 1, metaExtentSize); err != nil {
			t.Fatalf("AllocSide: %v", err)
		}
	}
	const other = uint64(0x99)
	for _, tc := range []struct {
		name string
		ptrs []*pb.SidePointer
		want bool
	}{
		{"the two sides", []*pb.SidePointer{
			ptr(testSp, testLeg, testSide), ptr(testSp, testLeg, testSide2),
		}, true},
		{"the two in another order, under other legs", []*pb.SidePointer{
			ptr(testSp, other, testSide2), ptr(testSp, other+1, testSide),
		}, true},
		{"one of the two", []*pb.SidePointer{
			ptr(testSp, testLeg, testSide),
		}, false},
		{"the two and a third", []*pb.SidePointer{
			ptr(testSp, testLeg, testSide), ptr(testSp, testLeg, testSide2),
			ptr(testSp, testLeg, other),
		}, false},
		{"one of the two and another", []*pb.SidePointer{
			ptr(testSp, testLeg, testSide), ptr(testSp, testLeg, other),
		}, false},
		{"the two side ids in another sp", []*pb.SidePointer{
			ptr(testSp+1, testLeg, testSide), ptr(testSp+1, testLeg, testSide2),
		}, false},
		{"no side", nil, false},
	} {
		if got := match(tc.ptrs...); got != tc.want {
			t.Errorf("%s: side_recs_match = %v, want %v",
				tc.name, got, tc.want)
		}
	}
}

// TestATableDroppedForAChangedDiskIsLoadedFromTheDisk pins DN18's cache
// against the page cache: the device under the agent's disk path changes
// while a side holds it open, so the kernel's page cache still holds the
// old disk's header and table. The check round's direct read of the header
// sees the new disk and drops the table (ProbeHeader), and the next load
// must read the new disk too, past the cache: another node's disk is then
// refused, and a disk of this node formatted again gives its own table.
// Through the cache, the load took the old disk's header and table again
// and handed the old record out.
func TestATableDroppedForAChangedDiskIsLoadedFromTheDisk(t *testing.T) {
	ctx := context.Background()
	// newDisk formats a disk of its own for dnId and gives it a record of
	// testSide after a first side, so its extents are not the old disk's.
	newDisk := func(t *testing.T, dnId uint64) ([]fakeSegment,
		*pb.DnDiskTable_SideRecord) {
		t.Helper()
		meta, node := newTestMeta(t)
		if err := meta.EnsureFormatted(
			ctx, testCluster, dnId, metaExtentSize, mayFormat); err != nil {
			t.Fatalf("formatting the new disk: %v", err)
		}
		if _, err := meta.AllocSide(ctx, testCluster, dnId, testSp,
			testSide+1, 2, metaExtentSize); err != nil {
			t.Fatalf("the new disk's first side: %v", err)
		}
		rec, err := meta.AllocSide(ctx, testCluster, dnId, testSp,
			testSide, 1, metaExtentSize)
		if err != nil {
			t.Fatalf("the new disk's side: %v", err)
		}
		node.mu.Lock()
		defer node.mu.Unlock()
		return append([]fakeSegment(nil), node.blocks[metaDisk]...), rec
	}
	// swapped formats the agent's disk for testDn with a record of
	// testSide, then puts blocks on the device while the page cache keeps
	// the old disk.
	swapped := func(t *testing.T, blocks []fakeSegment) (*DiskMeta,
		*pb.DnDiskTable_SideRecord) {
		t.Helper()
		meta, node := newTestMeta(t)
		if err := meta.EnsureFormatted(
			ctx, testCluster, testDn, metaExtentSize, mayFormat); err != nil {
			t.Fatalf("EnsureFormatted: %v", err)
		}
		old, err := meta.AllocSide(ctx, testCluster, testDn, testSp,
			testSide, 1, metaExtentSize)
		if err != nil {
			t.Fatalf("AllocSide: %v", err)
		}
		node.mu.Lock()
		node.pageCache[metaDisk] = append([]fakeSegment(nil),
			node.blocks[metaDisk]...)
		node.blocks[metaDisk] = blocks
		node.mu.Unlock()
		return meta, old
	}

	t.Run("another node's disk is refused", func(t *testing.T) {
		blocks, _ := newDisk(t, testDn+1)
		meta, old := swapped(t, blocks)
		if _, err := meta.ProbeHeader(ctx, testCluster, testDn,
			metaExtentSize); err == nil ||
			!strings.Contains(err.Error(), "foreign disk") {
			t.Fatalf("ProbeHeader on another node's disk = %v, want a "+
				"foreign-disk error", err)
		}
		rec, ok, err := meta.LookupConfirmedSide(ctx, testCluster, testDn,
			testSp, testSide)
		if err == nil || !strings.Contains(err.Error(), "foreign disk") {
			t.Fatalf("the lookup after the dropped table = %v/%v (the old "+
				"disk's record: %v), want a foreign-disk error", ok, err,
				proto.Equal(rec, old))
		}
	})

	t.Run("a disk of this node formatted again gives its own table",
		func(t *testing.T) {
			blocks, fresh := newDisk(t, testDn)
			meta, old := swapped(t, blocks)
			if proto.Equal(fresh, old) {
				t.Fatal("fixture is wrong: the two disks' records match")
			}
			if _, err := meta.ProbeHeader(ctx, testCluster, testDn,
				metaExtentSize); err == nil ||
				!strings.Contains(err.Error(), "re-formatted") {
				t.Fatalf("ProbeHeader on a disk formatted again = %v, want "+
					"the re-formatted error", err)
			}
			rec, ok, err := meta.LookupConfirmedSide(ctx, testCluster,
				testDn, testSp, testSide)
			if err != nil || !ok {
				t.Fatalf("the lookup after the dropped table = %v/%v", ok,
					err)
			}
			if !proto.Equal(rec, fresh) {
				t.Errorf("the lookup gave %v (the old disk's: %v), want the "+
					"new disk's %v", rec, proto.Equal(rec, old), fresh)
			}
			// The next round finds the table it loaded the header of: it
			// drops nothing.
			if _, err := meta.ProbeHeader(ctx, testCluster, testDn,
				metaExtentSize); err != nil {
				t.Errorf("the round after the load = %v, want clean", err)
			}
		})
}
