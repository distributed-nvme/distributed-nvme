package common

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// The vectors of this file are the data plane lab's (its names module and
// that module's unit tests): the lab checks the agents' objects by these
// names, so the Go names, UUIDs and identities must be byte-identical to
// the lab's for the same ids. testCluster is the lab's cluster id, main's
// cluster id of the name "lab" at the creation epoch 1765000000.
const (
	testCluster = uint64(0x0fb4c69689018b77)
	testMaxId   = ^uint64(0)
)

// hex16 renders an id as the names do.
func hex16(id uint64) string {
	return fmt.Sprintf("%016x", id)
}

func checkName(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

var uuidRe = regexp.MustCompile(
	`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// The disk node's names, byte for byte the lab's.
func TestDnNames(t *testing.T) {
	nf := NewNameFmt("")
	c := hex16(testCluster)

	checkName(t, "DiskName", nf.DiskName(testCluster, 1),
		"dnv-"+c+"-"+hex16(1)+"-dk")
	checkName(t, "DiskAdapterName", nf.DiskAdapterName(testCluster, 1),
		"dnv-"+c+"-"+hex16(1)+"-da")
	checkName(t, "DnStoreName", nf.DnStoreName(testCluster, 1),
		"dnv-0fb4c69689018b77-0000000000000001")
	checkName(t, "SideLvolName", nf.SideLvolName(1, 7),
		"d4-0000000000000001-0000000000000007")
	checkName(t, "SideAlias", nf.SideAlias(testCluster, 2, 1, 7),
		"dnv-0fb4c69689018b77-0000000000000002/"+
			"d4-0000000000000001-0000000000000007")
	checkName(t, "LegNqn", nf.LegNqn(testCluster, 1, 6),
		"nqn.2024-01.io.dnv:5:0fb4c69689018b77:0000000000000001:"+
			"0000000000000006")
	// The pcie disk's controller: its namespace bdev is "<name>n1".
	checkName(t, "disk namespace bdev",
		NvmeNsBdevName(nf.DiskName(testCluster, 1), 1),
		"dnv-"+c+"-"+hex16(1)+"-dkn1")
	checkName(t, "ProbeCtrlrName", nf.ProbeCtrlrName("0000:00:04.0"),
		"dnv-probe-0000-00-04-0")
}

// The controller node's names, byte for byte the lab's, but for the cntlr's
// host NQN, which carries the term, and the clone source host NQN, which the
// lab has not.
func TestCnNames(t *testing.T) {
	nf := NewNameFmt("")
	const c = "0fb4c69689018b77"
	const p = "nqn.2024-01.io.dnv"

	checkName(t, "LegCtrlrName", nf.LegCtrlrName(testCluster, 2, 1, 6),
		"dnv-"+c+"-0000000000000002-c9-0000000000000001-0000000000000006")
	checkName(t, "LegBdevName", nf.LegBdevName(testCluster, 2, 1, 6),
		"dnv-"+c+"-0000000000000002-c9-0000000000000001-0000000000000006n1")
	checkName(t, "MirrorName", nf.MirrorName(testCluster, 2, 1, 5),
		"dnv-"+c+"-0000000000000002-ca-0000000000000001-0000000000000005")
	checkName(t, "ConcatName", nf.ConcatName(testCluster, 2, 1, 4),
		"dnv-"+c+"-0000000000000002-c1-0000000000000001-0000000000000004")
	checkName(t, "SliceStoreName", nf.SliceStoreName(testCluster, 1, 4),
		"dnv-"+c+"-0000000000000001-0000000000000004")
	checkName(t, "VolumeLvolName", nf.VolumeLvolName(0x12),
		"c3-0000000000000012")
	checkName(t, "VolumeAlias", nf.VolumeAlias(testCluster, 1, 4, 0x12),
		"dnv-"+c+"-0000000000000001-0000000000000004/c3-0000000000000012")
	checkName(t, "SnapshotLvolName", nf.SnapshotLvolName(0x15),
		"cb-0000000000000015")
	checkName(t, "SnapshotAlias", nf.SnapshotAlias(testCluster, 1, 4, 0x15),
		"dnv-"+c+"-0000000000000001-0000000000000004/cb-0000000000000015")
	checkName(t, "StripeName", nf.StripeName(testCluster, 2, 1, 0x12),
		"dnv-"+c+"-0000000000000002-c4-0000000000000001-0000000000000012")
	checkName(t, "GateName", nf.GateName(testCluster, 2, 1, 0x14),
		"dnv-"+c+"-0000000000000002-c6-0000000000000001-0000000000000014")
	checkName(t, "XferGateName", nf.XferGateName(testCluster, 2, 1, 9),
		"dnv-"+c+"-0000000000000002-c8-0000000000000001-0000000000000009")
	checkName(t, "CloneSrcCtrlrName",
		nf.CloneSrcCtrlrName(testCluster, 2, 1, 0x12),
		"dnv-"+c+"-0000000000000002-c7-0000000000000001-0000000000000012")
	checkName(t, "CloneSrcBdevName",
		nf.CloneSrcBdevName(testCluster, 2, 1, 0x12, 3),
		"dnv-"+c+"-0000000000000002-c7-0000000000000001-0000000000000012n3")
	checkName(t, "CloneViewName",
		nf.CloneViewName(testCluster, 2, 1, 0x12, 3),
		"dnv-"+c+"-0000000000000002-cd-0000000000000001-0000000000000012-"+
			"0000000000000003")
	checkName(t, "LeaseGroupName", nf.LeaseGroupName(testCluster, 1),
		"dnv-"+c+"-0000000000000001")
	checkName(t, "XferNqn", nf.XferNqn(testCluster, 1, 9),
		p+":4:"+c+":0000000000000001:0000000000000009")
	checkName(t, "CntlrHostNqn", nf.CntlrHostNqn(testCluster, 1, 2, 0x2a),
		p+":6:"+c+":0000000000000001:0000000000000002:000000000000002a")
	checkName(t, "CloneSrcHostNqn", nf.CloneSrcHostNqn(testCluster, 1, 2),
		p+":7:"+c+":0000000000000001:0000000000000002")
}

// One host NQN per (cntlr, term): two terms of one cntlr, and one term of
// two cntlrs, never share one, and the clone source host NQN is none of
// them.
func TestCntlrHostNqnPerTerm(t *testing.T) {
	nf := NewNameFmt("")
	seen := map[string]string{}
	add := func(what, nqn string) {
		if prev, dup := seen[nqn]; dup {
			t.Errorf("%s and %s share %q", prev, what, nqn)
		}
		seen[nqn] = what
	}
	for _, cntlr := range []uint64{2, 3} {
		for _, term := range []uint64{1, 2, 0x7fffffffffffffff} {
			add(fmt.Sprintf("cntlr %d term %d", cntlr, term),
				nf.CntlrHostNqn(testCluster, 1, cntlr, term))
		}
		add(fmt.Sprintf("cntlr %d clone source", cntlr),
			nf.CloneSrcHostNqn(testCluster, 1, cntlr))
	}
}

// The deterministic UUIDs, byte for byte the lab's, and their shape: the
// first 16 bytes of the sha256 of the kind and the ids with the version 4
// and RFC 4122 variant bits set.
func TestDnvUuid(t *testing.T) {
	for _, tc := range []struct {
		what, got, want string
	}{
		{"GrpUuid", GrpUuid(testCluster, 1, 5),
			"07e3c67c-59dd-4521-b090-887e284ebb67"},
		{"StripeUuid", StripeUuid(testCluster, 1, 0x12),
			"3ba8e502-cf5c-4b1b-bfe5-92ed80bbe0f0"},
		{"XferGateUuid", XferGateUuid(testCluster, 1, 9),
			"bb76393a-ccf0-4629-82b5-ae8d5c3da037"},
		{"ViewUuid", ViewUuid(testCluster, 1, 0x12, 3),
			"f6d12dc5-7fc2-45be-b97a-a061ff6463af"},
		{"DnvUuid zero ids", DnvUuid("dnv-grp", 0, 0, 0),
			"bb9c0b58-bb16-4fa2-81b0-442dcc9c19dd"},
		{"DnvUuid max ids", DnvUuid("dnv-grp", testMaxId, testMaxId, testMaxId),
			"46889efd-7d82-45b4-ab4c-55eaf90d3630"},
		{"DnvUuid four ids", DnvUuid("dnv-view", 1, 2, 3, 4),
			"4908dab1-9199-45bc-b375-5356396ed8b0"},
	} {
		checkName(t, tc.what, tc.got, tc.want)
	}

	u := GrpUuid(testCluster, 1, 5)
	if !uuidRe.MatchString(u) || u[14] != '4' ||
		!strings.ContainsRune("89ab", rune(u[19])) {
		t.Errorf("GrpUuid %q is not a version 4, RFC 4122 variant UUID", u)
	}
	raw := sha256.Sum256([]byte(fmt.Sprintf("dnv-grp:%016x:%016x:%016x",
		testCluster, 1, 5)))
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	if got := strings.ReplaceAll(u, "-", ""); got != hex.EncodeToString(raw[:16]) {
		t.Errorf("GrpUuid hex %s, want %x", got, raw[:16])
	}
	if u == GrpUuid(testCluster, 1, 6) || u == DnvUuid("dnv-other", testCluster, 1, 5) {
		t.Error("another group or another kind shares the group's UUID")
	}
}

// DnNsIdentity is the deterministic namespace identity of a leg's
// subsystem, byte for byte the lab's and main's formula.
func TestDnNsIdentity(t *testing.T) {
	uuid, nguid := DnNsIdentity(testCluster, 1, 6)
	checkName(t, "DnNsIdentity uuid", uuid, "53c7ac80-cd4e-001a-e419-5b8bb29da1fd")
	checkName(t, "DnNsIdentity nguid", nguid, "53c7ac80cd4e001ae4195b8bb29da1fd")
	uuid, nguid = DnNsIdentity(testMaxId, 0, 1)
	checkName(t, "DnNsIdentity uuid", uuid, "0bb0620a-3686-daf1-43f3-31ffaad6c6c4")
	checkName(t, "DnNsIdentity nguid", nguid, "0bb0620a3686daf143f331ffaad6c6c4")

	sum := sha256.Sum256([]byte(fmt.Sprintf("dnv-ns:%016x:%016x:%016x",
		testCluster, 1, 6)))
	uuid, nguid = DnNsIdentity(testCluster, 1, 6)
	if want := hex.EncodeToString(sum[:16]); nguid != want {
		t.Errorf("nguid = %q, want %q", nguid, want)
	}
	if strings.ReplaceAll(uuid, "-", "") != nguid || !uuidRe.MatchString(uuid) {
		t.Errorf("uuid %q is not the nguid %q in UUID shape", uuid, nguid)
	}
	// Keyed by the leg and the pool: another of either is another identity.
	if other, _ := DnNsIdentity(testCluster, 1, 7); other == uuid {
		t.Error("two legs share a namespace identity")
	}
	if other, _ := DnNsIdentity(testCluster, 2, 6); other == uuid {
		t.Error("two storage pools share a namespace identity")
	}
}

// TestXferNsIdentity: a transfer's own namespace identity, byte for byte
// the lab's, distinct for another transfer, pool or cluster, and never a
// leg's of the same ids.
func TestXferNsIdentity(t *testing.T) {
	uuid, nguid := XferNsIdentity(testCluster, 1, 9)
	checkName(t, "XferNsIdentity uuid", uuid, "54b719f3-821a-4051-bf0b-506a2eee5f9c")
	checkName(t, "XferNsIdentity nguid", nguid, "54b719f3821a4051bf0b506a2eee5f9c")
	uuid, nguid = XferNsIdentity(0, 0, 0)
	checkName(t, "XferNsIdentity uuid", uuid, "bd0a3480-f9bf-8e34-100a-538d6d75ed9a")
	checkName(t, "XferNsIdentity nguid", nguid, "bd0a3480f9bf8e34100a538d6d75ed9a")

	uuid, _ = XferNsIdentity(testCluster, 1, 9)
	for _, ids := range [][3]uint64{
		{testCluster, 1, 10},
		{testCluster, 2, 9},
		{testCluster + 1, 1, 9},
	} {
		if other, _ := XferNsIdentity(ids[0], ids[1], ids[2]); other == uuid {
			t.Errorf("ids %x share the identity of the first transfer", ids)
		}
	}
	if leg, _ := DnNsIdentity(testCluster, 1, 9); leg == uuid {
		t.Error("a transfer and a leg of the same ids share an identity")
	}
}

// NvmeHostId is the lab's and main's formula: the first 16 bytes of
// sha256("dnv-hostid:" + host NQN) in UUID shape.
func TestNvmeHostId(t *testing.T) {
	const nqn = "nqn.2024-01.io.example:host1"
	checkName(t, "NvmeHostId", NvmeHostId(nqn),
		"2e73ad98-9977-0db0-31d1-301e9188ef88")
	sum := sha256.Sum256([]byte("dnv-hostid:" + nqn))
	if got := strings.ReplaceAll(NvmeHostId(nqn), "-", ""); got != hex.EncodeToString(sum[:16]) {
		t.Errorf("NvmeHostId hex %s, want %x", got, sum[:16])
	}
}

// Serials and cntlid ranges, the lab's.
func TestSerialAndCntlidRange(t *testing.T) {
	checkName(t, "NvmeSerial", NvmeSerial(0x13), "0000000000000013")
	if n := len(NvmeSerial(testMaxId)); n > MaxNvmeSerialLength {
		t.Errorf("a serial is %d characters, over %d", n, MaxNvmeSerialLength)
	}
	if n := len(NvmeModel); n > MaxNvmeModelLength {
		t.Errorf("the model is %d characters, over %d", n, MaxNvmeModelLength)
	}
	for _, tc := range []struct {
		slot   uint32
		lo, hi uint16
	}{
		{0, 10000, 14999},
		{1, 15000, 19999},
		{7, 45000, 49999},
	} {
		lo, hi, ok := CntlidRange(tc.slot)
		if !ok || lo != tc.lo || hi != tc.hi {
			t.Errorf("CntlidRange(%d) = %d, %d, %v, want %d, %d, true",
				tc.slot, lo, hi, ok, tc.lo, tc.hi)
		}
	}
	// The last slot's top stays below the reserved controller ids (0xfff0
	// and up), and no slot past the last one has a range.
	if _, hi, _ := CntlidRange(CntlidSlotCnt - 1); hi > 0xffef {
		t.Errorf("the last slot ends at %#x, in the reserved ids", hi)
	}
	for _, slot := range []uint32{CntlidSlotCnt, CntlidSlotCnt + 1, ^uint32(0)} {
		if _, _, ok := CntlidRange(slot); ok {
			t.Errorf("CntlidRange(%d) has a range", slot)
		}
	}
	if lo, hi, ok := CntlidRange(DnLegCntlidSlot); !ok || lo != 10000 || hi != 14999 {
		t.Errorf("the leg subsystems' range is %d to %d, want 10000 to 14999", lo, hi)
	}
}

// Every name stays within SPDK's bound at the widest ids, and the lab's
// lengths at them.
func TestNameLengths(t *testing.T) {
	nf := NewNameFmt("")
	m := testMaxId
	for _, tc := range []struct {
		what string
		name string
		want int
		max  int
	}{
		{"DnStoreName", nf.DnStoreName(m, m), 37, MaxLvolNameLength},
		{"SliceStoreName", nf.SliceStoreName(m, m, m), 54, MaxLvolNameLength},
		{"SideLvolName", nf.SideLvolName(m, m), 36, MaxLvolNameLength},
		{"VolumeLvolName", nf.VolumeLvolName(m), 19, MaxLvolNameLength},
		{"SnapshotLvolName", nf.SnapshotLvolName(m), 19, MaxLvolNameLength},
		{"MirrorName", nf.MirrorName(m, m, m, m), 74, MaxMirrorNameLength},
		{"LegBdevName", nf.LegBdevName(m, m, m, m), 76, MaxMirrorNameLength},
		{"LeaseGroupName", nf.LeaseGroupName(m, m), 37, MaxMirrorNameLength},
		{"LegNqn", nf.LegNqn(m, m, m), 71, MaxNqnLength},
		{"XferNqn", nf.XferNqn(m, m, m), 71, MaxNqnLength},
		{"CntlrHostNqn", nf.CntlrHostNqn(m, m, m, m), 88, MaxNqnLength},
		{"CloneSrcHostNqn", nf.CloneSrcHostNqn(m, m, m), 71, MaxNqnLength},
		{"CloneViewName", nf.CloneViewName(m, m, m, m, ^uint32(0)), 91, 0},
	} {
		if len(tc.name) != tc.want {
			t.Errorf("%s at the widest ids is %d characters, want %d",
				tc.what, len(tc.name), tc.want)
		}
		if tc.max != 0 && len(tc.name) > tc.max {
			t.Errorf("%s at the widest ids is %d characters, over %d",
				tc.what, len(tc.name), tc.max)
		}
	}
}

// Every NQN dnv mints passes the gateway's NQN rule and is in the dnv
// namespace.
func TestNqnsAreValid(t *testing.T) {
	nf := NewNameFmt("")
	valid := regexp.MustCompile(ValidNqnPattern)
	for _, nqn := range []string{
		nf.LegNqn(testCluster, 1, 6),
		nf.XferNqn(testCluster, 1, 9),
		nf.CntlrHostNqn(testCluster, 1, 2, 3),
		nf.CloneSrcHostNqn(testCluster, 1, 2),
	} {
		if !valid.MatchString(nqn) {
			t.Errorf("nqn %q does not match ValidNqnPattern", nqn)
		}
		if !IsDnvNqn(nqn) {
			t.Errorf("nqn %q is not in the dnv namespace", nqn)
		}
	}
}

// architecture.md, Agent local-store paths.
func TestLocalStorePaths(t *testing.T) {
	nf := NewNameFmt("")
	const c = "0fb4c69689018b77"
	const dn, cn, sp = uint64(3), uint64(5), uint64(0x11)

	checkName(t, "LocalDnPath", nf.LocalDnPath(testCluster, dn),
		"/var/lib/dnv/dn-"+c+"-0000000000000003")
	checkName(t, "LocalSidePath", nf.LocalSidePath(testCluster, dn, sp, 0x16),
		"/var/lib/dnv/side-"+c+"-0000000000000003-0000000000000011-0000000000000016")
	checkName(t, "LocalFencePath", nf.LocalFencePath(testCluster, dn, sp),
		"/var/lib/dnv/fence-"+c+"-0000000000000003-0000000000000011")
	checkName(t, "LocalCnPath", nf.LocalCnPath(testCluster, cn),
		"/var/lib/dnv/cn-"+c+"-0000000000000005")
	checkName(t, "LocalCntlrPath", nf.LocalCntlrPath(testCluster, cn, sp, 0x61),
		"/var/lib/dnv/cntlr-"+c+"-0000000000000005-0000000000000011-0000000000000061")
	checkName(t, "LocalStackTermPath",
		nf.LocalStackTermPath(testCluster, cn, sp, 0x61),
		"/var/lib/dnv/term-"+c+"-0000000000000005-0000000000000011-0000000000000061")
	checkName(t, "LocalMadePath", nf.LocalMadePath(testCluster, cn, sp),
		"/var/lib/dnv/made-"+c+"-0000000000000005-0000000000000011")
	// A clone chunk is addressed by the PAIR (src_slice_idx, bm_idx), so the
	// name ends in two %02x segments and never one (architecture.md, Bitmap
	// push protocol).
	checkName(t, "LocalCloneBmPath",
		nf.LocalCloneBmPath(testCluster, cn, sp, 0x41, 0x07, 0x0a),
		"/var/lib/dnv/clone-bm-"+c+"-0000000000000005-0000000000000011-0000000000000041-07-0a")
	// The probe files have kinds of their own, which no other kind starts
	// with (agent.StoreKindDnProbe, agent.StoreKindCnProbe).
	checkName(t, "LocalDnProbePath", nf.LocalDnProbePath(testCluster, dn),
		"/var/lib/dnv/probe-dn-"+c+"-0000000000000003")
	checkName(t, "LocalCnProbePath", nf.LocalCnProbePath(testCluster, cn),
		"/var/lib/dnv/probe-cn-"+c+"-0000000000000005")

	// No kind starts another kind, nor its "-", so a listing tells each
	// file's kind by its prefix alone.
	kinds := []string{localStorKindDn, localStorKindCn, localStorKindSide,
		localStorKindFence, localStorKindCntlr, localStorKindMade,
		localStorKindCloneBm, localStorKindDnProbe, localStorKindCnProbe,
		localStorKindTerm}
	for _, a := range kinds {
		for _, b := range kinds {
			if a != b && strings.HasPrefix(b+"-", a+"-") {
				t.Errorf("store kind %q starts %q", a, b)
			}
		}
	}

	// --local-store overrides the prefix.
	custom := NewNameFmt("/srv/dnv")
	if got := custom.LocalDnPath(testCluster, dn); !strings.HasPrefix(got, "/srv/dnv/dn-") {
		t.Errorf("custom local store prefix ignored: %q", got)
	}
}

// The whole point of folding creation_epoch into cluster_id
// (architecture.md, Naming): a recreated cluster produces a disjoint set of
// names, the lvols' aside, which a cluster's store names place.
func TestNamesAreClusterScoped(t *testing.T) {
	nf := NewNameFmt("")
	for _, f := range []func(c uint64) string{
		func(c uint64) string { return nf.DiskName(c, 1) },
		func(c uint64) string { return nf.DnStoreName(c, 1) },
		func(c uint64) string { return nf.SideAlias(c, 1, 2, 3) },
		func(c uint64) string { return nf.LegNqn(c, 1, 2) },
		func(c uint64) string { return nf.CntlrHostNqn(c, 1, 2, 3) },
		func(c uint64) string { return nf.CloneSrcHostNqn(c, 1, 2) },
		func(c uint64) string { return nf.XferNqn(c, 1, 2) },
		func(c uint64) string { return nf.MirrorName(c, 1, 2, 3) },
		func(c uint64) string { return nf.SliceStoreName(c, 1, 2) },
		func(c uint64) string { return nf.VolumeAlias(c, 1, 2, 3) },
		func(c uint64) string { return nf.LeaseGroupName(c, 1) },
		func(c uint64) string { return GrpUuid(c, 1, 2) },
		func(c uint64) string { return nf.LocalCnPath(c, 1) },
	} {
		if a, b := f(testCluster), f(testCluster+1); a == b {
			t.Errorf("two clusters share the name %q", a)
		}
	}
}
