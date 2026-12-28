package common

import (
	"slices"
	"strings"
	"testing"
)

// Every in-memory object name decodes to the ids it was made of, and its
// kind's role is the node's.
func TestParseObjNameRoundTrip(t *testing.T) {
	nf := NewNameFmt("")
	for _, tc := range []struct {
		name string
		node uint64
		kind ObjKind
		role byte
		ids  []uint64
	}{
		{nf.DiskName(testCluster, 3), 3, ObjKindDnDisk, ObjRoleDn, []uint64{}},
		{nf.DiskAdapterName(testCluster, 3), 3, ObjKindDnDiskAdapter, ObjRoleDn,
			[]uint64{}},
		{nf.LegCtrlrName(testCluster, 2, 1, 6), 2, ObjKindCnLeg, ObjRoleCn,
			[]uint64{1, 6}},
		{nf.MirrorName(testCluster, 2, 1, 5), 2, ObjKindCnMirror, ObjRoleCn,
			[]uint64{1, 5}},
		{nf.ConcatName(testCluster, 2, 1, 4), 2, ObjKindCnConcat, ObjRoleCn,
			[]uint64{1, 4}},
		{nf.GateName(testCluster, 2, 1, 9), 2, ObjKindCnGate, ObjRoleCn,
			[]uint64{1, 9}},
		{nf.StripeName(testCluster, 2, 1, 9), 2, ObjKindCnStripe, ObjRoleCn,
			[]uint64{1, 9}},
		{nf.XferGateName(testCluster, 2, 1, 9), 2, ObjKindCnXferGate, ObjRoleCn,
			[]uint64{1, 9}},
		{nf.CloneSrcCtrlrName(testCluster, 2, 1, 9), 2, ObjKindCnCloneSrc,
			ObjRoleCn, []uint64{1, 9}},
		{nf.CloneViewName(testCluster, 2, 1, 9, 3), 2, ObjKindCnView, ObjRoleCn,
			[]uint64{1, 9, 3}},
		{nf.MirrorName(testMaxId, testMaxId, testMaxId, testMaxId), testMaxId,
			ObjKindCnMirror, ObjRoleCn, []uint64{testMaxId, testMaxId}},
	} {
		got, ok := ParseObjName(tc.name)
		if !ok {
			t.Errorf("ParseObjName(%q) failed", tc.name)
			continue
		}
		cluster := testCluster
		if tc.node == testMaxId {
			cluster = testMaxId
		}
		if got.ClusterId != cluster || got.NodeId != tc.node ||
			got.Kind != tc.kind || got.Role() != tc.role ||
			!slices.Equal(got.Ids, tc.ids) {
			t.Errorf("ParseObjName(%q) = %+v", tc.name, got)
		}
		sp, ok := got.SpId()
		if ok != (len(tc.ids) > 0) || (ok && sp != tc.ids[0]) {
			t.Errorf("ParseObjName(%q).SpId() = %d, %v", tc.name, sp, ok)
		}
	}
}

// A name that does not decode exactly is not dnv's: the lab's cases and
// more.
func TestParseObjNameRejects(t *testing.T) {
	nf := NewNameFmt("")
	good := nf.MirrorName(testCluster, 2, 1, 5)
	for _, bad := range []string{
		good + "-" + hex16(0),                      // an extra id
		good[:strings.LastIndexByte(good, '-')],    // a missing id
		strings.Replace(good, "-ca-", "-zz-", 1),   // an unknown kind
		strings.Replace(good, "-ca-", "-c0-", 1),   // a kind this build has not
		strings.Replace(good, "-ca-", "-d4-", 1),   // an lvol's kind
		strings.ToUpper(good),                      // upper case
		"dmv" + good[3:],                           // another prefix
		good[:len(good)-1],                         // 15 digits
		good + "0",                                 // 17 digits
		strings.Replace(good, "-0000", "-+000", 1), // a sign
		nf.DiskAdapterName(testCluster, 3) + "-" + hex16(0),
		nf.DnStoreName(testCluster, 3),
		nf.SliceStoreName(testCluster, 1, 4),
		nf.LeaseGroupName(testCluster, 1),
		nf.ProbeCtrlrName("0000:00:04.0"),
		"dnv-" + hex16(testCluster),
		"malloc0",
		"",
	} {
		if got, ok := ParseObjName(bad); ok {
			t.Errorf("ParseObjName(%q) = %+v, want not dnv's", bad, got)
		}
	}
}

// A controller's namespace bdev decodes with its nsid; only the controller
// kinds have namespaces, and only a plain decimal nsid decodes.
func TestParseBdevName(t *testing.T) {
	nf := NewNameFmt("")
	for _, tc := range []struct {
		name string
		kind ObjKind
		nsid uint32
	}{
		{nf.LegBdevName(testCluster, 2, 1, 6), ObjKindCnLeg, 1},
		{NvmeNsBdevName(nf.LegCtrlrName(testCluster, 2, 1, 6), 12), ObjKindCnLeg, 12},
		{nf.CloneSrcBdevName(testCluster, 2, 1, 9, 1), ObjKindCnCloneSrc, 1},
		{nf.CloneSrcBdevName(testCluster, 2, 1, 9, 7), ObjKindCnCloneSrc, 7},
		{NvmeNsBdevName(nf.DiskName(testCluster, 3), 1), ObjKindDnDisk, 1},
		{NvmeNsBdevName(nf.LegCtrlrName(testCluster, 2, 1, 6), 0xfffffffe),
			ObjKindCnLeg, 0xfffffffe},
		{nf.GateName(testCluster, 2, 1, 9), ObjKindCnGate, 0},
		{nf.DiskName(testCluster, 3), ObjKindDnDisk, 0},
	} {
		got, ok := ParseBdevName(tc.name)
		if !ok || got.Kind != tc.kind || got.Nsid != tc.nsid ||
			got.ClusterId != testCluster {
			t.Errorf("ParseBdevName(%q) = %+v, %v; want kind %s nsid %d",
				tc.name, got, ok, tc.kind, tc.nsid)
		}
	}
	leg := nf.LegCtrlrName(testCluster, 2, 1, 6)
	for _, bad := range []string{
		nf.MirrorName(testCluster, 2, 1, 5) + "n1", // not a controller
		nf.GateName(testCluster, 2, 1, 9) + "n1",
		nf.DiskAdapterName(testCluster, 3) + "n1",
		leg + "n0",
		leg + "n01",
		leg + "nx",
		leg + "n",
		leg + "n-1",
		leg + "n4294967295", // NvmeNsidAll
		leg + "n4294967296",
		leg + "n1n1",
		"Nvme0n1",
		"3fa85f64-5717-4562-b3fc-2c963f66afa6",
		"",
	} {
		if got, ok := ParseBdevName(bad); ok {
			t.Errorf("ParseBdevName(%q) = %+v, want not dnv's", bad, got)
		}
	}
}

// A probe controller's name decodes to the full PCI address it probes.
func TestParseProbeCtrlrName(t *testing.T) {
	nf := NewNameFmt("")
	for _, addr := range []string{"0000:00:04.0", "abcd:ef:1f.7"} {
		got, ok := ParseProbeCtrlrName(nf.ProbeCtrlrName(addr))
		if !ok || got != addr {
			t.Errorf("ParseProbeCtrlrName(ProbeCtrlrName(%q)) = %q, %v",
				addr, got, ok)
		}
		if !ValidPciAddr(addr) {
			t.Errorf("ValidPciAddr(%q) is false", addr)
		}
	}
	// One drive spelt two ways names one probe, which decodes to the full
	// form.
	for _, tc := range []struct{ addr, want string }{
		{"0000:5e:00.1", "0000:5e:00.1"},
		{"5e:00.1", "0000:5e:00.1"},
		{"0000:5E:00.1", "0000:5e:00.1"},
		{"0:5e:0.1", "0000:5e:00.1"},
		{"ABCD:EF:1F.7", "abcd:ef:1f.7"},
		{"4:0:4.0", "0004:00:04.0"},
	} {
		if got, ok := CanonPciAddr(tc.addr); !ok || got != tc.want {
			t.Errorf("CanonPciAddr(%q) = %q, %v, want %q", tc.addr, got, ok,
				tc.want)
		}
		if got, want := nf.ProbeCtrlrName(tc.addr),
			nf.ProbeCtrlrName(tc.want); got != want {
			t.Errorf("ProbeCtrlrName(%q) = %q, want %q", tc.addr, got, want)
		}
		if got, ok := ParseProbeCtrlrName(nf.ProbeCtrlrName(tc.addr)); !ok ||
			got != tc.want {
			t.Errorf("ParseProbeCtrlrName(ProbeCtrlrName(%q)) = %q, %v, "+
				"want %q", tc.addr, got, ok, tc.want)
		}
		if tc.addr != tc.want && ValidPciAddr(tc.addr) {
			t.Errorf("ValidPciAddr(%q) is true", tc.addr)
		}
	}
	// A function past 7, a device past 1f, no function, a field too wide
	// (a domain behind a VMD among them), a non-hex digit, too many or too
	// few fields: no form of an address.
	for _, addr := range []string{"0000:00:04.8", "0000:00:20.0",
		"0000:00:04", "0000:00:04.0.0", "0000:00:04.", "g000:00:04.0",
		"10000:00:00.0", "5d0505:01:00.0", "0000:000:04.0", "0000:00:004.0",
		"00:00:00:04.0", "04.0", ":00:04.0", "0000::04.0", "+0:00:04.0",
		""} {
		if ValidPciAddr(addr) {
			t.Errorf("ValidPciAddr(%q) is true", addr)
		}
		if got, ok := CanonPciAddr(addr); ok {
			t.Errorf("CanonPciAddr(%q) = %q", addr, got)
		}
		if got, ok := ParseProbeCtrlrName(nf.ProbeCtrlrName(addr)); ok {
			t.Errorf("ParseProbeCtrlrName(ProbeCtrlrName(%q)) = %q, want "+
				"no decode", addr, got)
		}
	}
	// SPDK's dotted spelling is no form CanonPciAddr takes.
	if got, ok := CanonPciAddr("0000.00.04.0"); ok {
		t.Errorf("CanonPciAddr(%q) = %q", "0000.00.04.0", got)
	}
	for _, bad := range []string{"dnv-probe-", "dnv-probe-0000-00-04-0-0",
		"dnv-probe-0000:00:04.0", nf.DiskName(testCluster, 3)} {
		if got, ok := ParseProbeCtrlrName(bad); ok {
			t.Errorf("ParseProbeCtrlrName(%q) = %q", bad, got)
		}
	}
}

// Every NQN kind decodes to its ids; the lab's rejects and more stay
// undecodable, though still in the dnv namespace when they carry its
// prefix.
func TestParseNqn(t *testing.T) {
	nf := NewNameFmt("")
	for _, tc := range []struct {
		nqn  string
		kind NqnKind
		ids  []uint64
	}{
		{nf.LegNqn(testCluster, 1, 6), NqnKindLeg, []uint64{testCluster, 1, 6}},
		{nf.XferNqn(testCluster, 1, 9), NqnKindXfer, []uint64{testCluster, 1, 9}},
		{nf.CntlrHostNqn(testCluster, 1, 2, 3), NqnKindCntlrHost,
			[]uint64{testCluster, 1, 2, 3}},
		{nf.CloneSrcHostNqn(testCluster, 1, 2), NqnKindCloneSrcHost,
			[]uint64{testCluster, 1, 2}},
	} {
		got, ok := ParseNqn(tc.nqn)
		if !ok || got.Kind != tc.kind || !slices.Equal(got.Ids, tc.ids) {
			t.Errorf("ParseNqn(%q) = %+v, %v", tc.nqn, got, ok)
		}
	}
	leg := nf.LegNqn(testCluster, 1, 6)
	for _, bad := range []string{
		leg + ":" + hex16(0),
		leg[:strings.LastIndexByte(leg, ':')],
		strings.Replace(leg, ":5:", ":8:", 1), // a kind dnv has not
		strings.Replace(leg, ":5:", ":0:", 1), // nor these
		strings.Replace(leg, ":5:", ":1:", 1),
		strings.Replace(leg, ":5:", ":2:", 1),
		strings.Replace(leg, ":5:", ":3:", 1),
		strings.Replace(leg, ":5:", ":05:", 1), // two digits
		strings.Replace(leg, ":5:", ":+:", 1),
		nf.CntlrHostNqn(testCluster, 1, 2, 3)[:len(nf.CntlrHostNqn(testCluster, 1, 2, 3))-17],
		nf.CloneSrcHostNqn(testCluster, 1, 2) + ":" + hex16(3),
	} {
		if got, ok := ParseNqn(bad); ok {
			t.Errorf("ParseNqn(%q) = %+v, want no decode", bad, got)
		}
		if !IsDnvNqn(bad) {
			t.Errorf("IsDnvNqn(%q) is false", bad)
		}
	}
	for _, bad := range []string{
		strings.ToUpper(leg),
		"nqn.2026-12.io.example:p1",
		"nqn.2014-08.org.nvmexpress.discovery",
		NqnPrefix,
		"",
	} {
		if got, ok := ParseNqn(bad); ok {
			t.Errorf("ParseNqn(%q) = %+v, want no decode", bad, got)
		}
		if IsDnvNqn(bad) {
			t.Errorf("IsDnvNqn(%q) is true", bad)
		}
	}
}

// A clone may copy from a transfer NQN or from an NQN outside the dnv
// namespace, and from no other dnv NQN.
func TestIsCloneSrcNqn(t *testing.T) {
	nf := NewNameFmt("")
	for nqn, want := range map[string]bool{
		nf.XferNqn(testCluster, 1, 9):            true,
		"nqn.2026-12.io.example:p1":              true,
		nf.LegNqn(testCluster, 1, 6):             false,
		nf.CntlrHostNqn(testCluster, 1, 2, 3):    false,
		nf.CloneSrcHostNqn(testCluster, 1, 2):    false,
		NqnPrefix + ":4:" + hex16(1):             false,
		NqnPrefix + ":9:" + hex16(1) + ":" + "x": false,
	} {
		if got := IsCloneSrcNqn(nqn); got != want {
			t.Errorf("IsCloneSrcNqn(%q) = %v, want %v", nqn, got, want)
		}
	}
}

// Stores, lvols and aliases decode, and an alias decodes only when its lvol
// fits its store: a side in a disk node's store, a volume or a hidden
// snapshot in a slice's.
func TestParseLvsLvolAlias(t *testing.T) {
	nf := NewNameFmt("")
	if got, ok := ParseLvsName(nf.DnStoreName(testCluster, 3)); !ok ||
		got.Kind != LvsKindDn || got.ClusterId != testCluster ||
		!slices.Equal(got.Ids, []uint64{3}) {
		t.Errorf("ParseLvsName(DnStoreName) = %+v, %v", got, ok)
	}
	if got, ok := ParseLvsName(nf.SliceStoreName(testCluster, 1, 4)); !ok ||
		got.Kind != LvsKindSlice || got.ClusterId != testCluster ||
		!slices.Equal(got.Ids, []uint64{1, 4}) {
		t.Errorf("ParseLvsName(SliceStoreName) = %+v, %v", got, ok)
	}
	for _, bad := range []string{"lvs0", nf.MirrorName(testCluster, 2, 1, 5),
		nf.DiskName(testCluster, 3), "dnv-" + hex16(1),
		nf.SliceStoreName(testCluster, 1, 4) + "-" + hex16(0), ""} {
		if got, ok := ParseLvsName(bad); ok {
			t.Errorf("ParseLvsName(%q) = %+v", bad, got)
		}
	}

	for _, tc := range []struct {
		name string
		kind LvolKind
		ids  []uint64
	}{
		{nf.SideLvolName(1, 7), LvolKindDnSide, []uint64{1, 7}},
		{nf.VolumeLvolName(9), LvolKindCnVolume, []uint64{9}},
		{nf.SnapshotLvolName(9), LvolKindCnSnapshot, []uint64{9}},
	} {
		got, ok := ParseLvolName(tc.name)
		if !ok || got.Kind != tc.kind || !slices.Equal(got.Ids, tc.ids) {
			t.Errorf("ParseLvolName(%q) = %+v, %v", tc.name, got, ok)
		}
	}
	for _, bad := range []string{"c3-9", nf.VolumeLvolName(9) + "-" + hex16(0),
		nf.SideLvolName(1, 7)[:20], "c1-" + hex16(9), "lvol0", ""} {
		if got, ok := ParseLvolName(bad); ok {
			t.Errorf("ParseLvolName(%q) = %+v", bad, got)
		}
	}

	if got, ok := ParseLvolAlias(nf.SideAlias(testCluster, 3, 1, 7)); !ok ||
		got.Lvs.Kind != LvsKindDn || got.Lvol.Kind != LvolKindDnSide {
		t.Errorf("ParseLvolAlias(SideAlias) = %+v, %v", got, ok)
	}
	if got, ok := ParseLvolAlias(nf.VolumeAlias(testCluster, 1, 4, 9)); !ok ||
		!slices.Equal(got.Lvs.Ids, []uint64{1, 4}) ||
		!slices.Equal(got.Lvol.Ids, []uint64{9}) {
		t.Errorf("ParseLvolAlias(VolumeAlias) = %+v, %v", got, ok)
	}
	if got, ok := ParseLvolAlias(nf.SnapshotAlias(testCluster, 1, 4, 9)); !ok ||
		got.Lvol.Kind != LvolKindCnSnapshot {
		t.Errorf("ParseLvolAlias(SnapshotAlias) = %+v, %v", got, ok)
	}
	for _, bad := range []string{
		// a side in a slice store, a volume in a disk node's store
		LvolAliasName(nf.SliceStoreName(testCluster, 1, 4), nf.SideLvolName(1, 7)),
		LvolAliasName(nf.DnStoreName(testCluster, 3), nf.VolumeLvolName(9)),
		"lvs0/lvol0",
		nf.VolumeAlias(testCluster, 1, 4, 9) + "/x",
		nf.SliceStoreName(testCluster, 1, 4),
		"",
	} {
		if got, ok := ParseLvolAlias(bad); ok {
			t.Errorf("ParseLvolAlias(%q) = %+v", bad, got)
		}
	}
}
