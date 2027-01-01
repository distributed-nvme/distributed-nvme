// Tests for the parsing surface of workerctl (dnv-worker.md,
// Integration test plan, The driver). The driver writes straight into the etcd
// the whole suite reads back, so a malformed test invocation must fail loudly
// here rather than land garbage in a key: these cover every tuple form of its
// flags and the typed spec of the planting library each one becomes, the 0x
// hex ids, the bitmap payload, the key kind → message mapping of `get`
// (architecture.md, Key table), the two printers that touch no etcd,
// set-epoch's value, set-repair-stage's and set-migr-state's states,
// create-repair's look-up of its group and its plan, force-start's legs and
// overrides, and set-scrub's schedule. What the library does with a spec is the
// library's own tests' (integtest/plant), and what a model operation does
// with its arguments the model's.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/plant"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

func TestParseId(t *testing.T) {
	cases := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"0", 0, true},
		{"1", 1, true},
		{"17", 17, true},
		{"0x11", 17, true},
		{"0X11", 17, true},
		{" 0x11 ", 17, true},
		{"0xebada5168620c5fe", 0xebada5168620c5fe, true},
		{"18446744073709551615", 1<<64 - 1, true},
		{"0b101", 5, true},
		{"", 0, false},
		{"-1", 0, false},
		{"0x", 0, false},
		{"sp0", 0, false},
		{"18446744073709551616", 0, false},
	}
	for _, tc := range cases {
		got, err := parseId(tc.in)
		if tc.ok && err != nil {
			t.Errorf("parseId(%q) failed: %v", tc.in, err)
			continue
		}
		if !tc.ok {
			if err == nil {
				t.Errorf("parseId(%q) = %d, want an error", tc.in, got)
			}
			continue
		}
		if got != tc.want {
			t.Errorf("parseId(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestHexUintFlag(t *testing.T) {
	var id hexUint
	if err := id.Set("0x2a"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if uint64(id) != 42 {
		t.Fatalf("Set(0x2a) = %d, want 42", uint64(id))
	}
	if got := id.String(); got != "0x2a" {
		t.Fatalf("String() = %q, want 0x2a", got)
	}
	if err := id.Set("nope"); err == nil {
		t.Fatalf("Set(nope) succeeded, want an error")
	}
}

func TestTriBool(t *testing.T) {
	var flag triBool
	if flag.set {
		t.Fatalf("a fresh triBool is set")
	}
	if got := flag.String(); got != "unset" {
		t.Fatalf("String() = %q, want unset", got)
	}
	if err := flag.Set("false"); err != nil {
		t.Fatalf("Set(false) failed: %v", err)
	}
	// "given false" must differ from "not given": set-cntlr changes only the
	// flags the caller named.
	if !flag.set || flag.value {
		t.Fatalf("Set(false) gave set=%v value=%v", flag.set, flag.value)
	}
	if err := flag.Set("1"); err != nil {
		t.Fatalf("Set(1) failed: %v", err)
	}
	if !flag.value {
		t.Fatalf("Set(1) did not set the value")
	}
	if err := flag.Set("maybe"); err == nil {
		t.Fatalf("Set(maybe) succeeded, want an error")
	}
	if !flag.IsBoolFlag() {
		t.Fatalf("IsBoolFlag() = false, want true so --primary alone works")
	}
	// The library's form: nil when not given, the value when given.
	var unset triBool
	if unset.ptr() != nil {
		t.Fatalf("ptr() of an unset triBool is not nil")
	}
	if err := flag.Set("false"); err != nil {
		t.Fatalf("Set(false) failed: %v", err)
	}
	if got := flag.ptr(); got == nil || *got {
		t.Fatalf("ptr() after Set(false) = %v, want a pointer to false", got)
	}
}

func TestParseSidePointer(t *testing.T) {
	ptr, err := parseSidePointer("1:0x3:5")
	if err != nil {
		t.Fatalf("parseSidePointer failed: %v", err)
	}
	want := &pb.SidePointer{SpId: 1, LegId: 3, SideId: 5}
	if !proto.Equal(ptr, want) {
		t.Fatalf("parseSidePointer = %v, want %v", ptr, want)
	}
	for _, bad := range []string{"", "1:2", "1:2:3:4", "1:x:3", "1::3"} {
		if _, err := parseSidePointer(bad); err == nil {
			t.Errorf("parseSidePointer(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseCntlrPointer(t *testing.T) {
	ptr, err := parseCntlrPointer("0x1:2")
	if err != nil {
		t.Fatalf("parseCntlrPointer failed: %v", err)
	}
	want := &pb.CntlrPointer{SpId: 1, CntlrId: 2}
	if !proto.Equal(ptr, want) {
		t.Fatalf("parseCntlrPointer = %v, want %v", ptr, want)
	}
	for _, bad := range []string{"", "1", "1:2:3", "a:2"} {
		if _, err := parseCntlrPointer(bad); err == nil {
			t.Errorf("parseCntlrPointer(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseCntlrSpec(t *testing.T) {
	got, err := parseCntlrSpec("0x1:2:3:true")
	if err != nil {
		t.Fatalf("parseCntlrSpec failed: %v", err)
	}
	want := plant.CntlrSpec{CntlrId: 1, CnId: 2, Slot: 3, Primary: true}
	if got != want {
		t.Fatalf("parseCntlrSpec = %+v, want %+v", got, want)
	}
	got, err = parseCntlrSpec("2:2:1:0")
	if err != nil {
		t.Fatalf("parseCntlrSpec failed: %v", err)
	}
	if got.Primary {
		t.Fatalf("parseCntlrSpec(...:0) is primary")
	}
	for _, bad := range []string{
		"", "1:2:3", "1:2:3:4:5", "1:2:3:yesplease", "1:2:0x1ffffffff:true",
	} {
		if _, err := parseCntlrSpec(bad); err == nil {
			t.Errorf("parseCntlrSpec(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseSliceSpec(t *testing.T) {
	got, err := parseSliceSpec("3:0")
	if err != nil {
		t.Fatalf("parseSliceSpec failed: %v", err)
	}
	if got != (plant.SliceSpec{SliceId: 3, SliceIdx: 0}) {
		t.Fatalf("parseSliceSpec = %+v", got)
	}
	for _, bad := range []string{"", "3", "3:0:1", "x:0"} {
		if _, err := parseSliceSpec(bad); err == nil {
			t.Errorf("parseSliceSpec(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseGroupSpec(t *testing.T) {
	cases := []struct {
		in   string
		want plant.GroupSpec
	}{
		{"1:2:meta:1", plant.GroupSpec{SliceId: 1, GrpId: 2, Meta: true,
			ExtCnt: 1}},
		{"1:0x4:data:2", plant.GroupSpec{SliceId: 1, GrpId: 4, ExtCnt: 2}},
		// A meta group's zero takes the fewest extents that hold the
		// slice's metadata region.
		{"1:2:meta:0", plant.GroupSpec{SliceId: 1, GrpId: 2, Meta: true}},
	}
	for _, tc := range cases {
		got, err := parseGroupSpec(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseGroupSpec(%q) = %+v, %v; want %+v", tc.in, got,
				err, tc.want)
		}
	}
	for _, bad := range []string{
		"",
		"1:2:meta",
		"1:2:mirror:1",
		"1:2:meta:1:9",
		// A data group of no extents holds no data.
		"1:2:data:0",
	} {
		if _, err := parseGroupSpec(bad); err == nil {
			t.Errorf("parseGroupSpec(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseLegSpec(t *testing.T) {
	got, err := parseLegSpec("0x2:3:1")
	if err != nil {
		t.Fatalf("parseLegSpec failed: %v", err)
	}
	if got != (plant.LegSpec{GrpId: 2, LegId: 3, LegIdx: 1}) {
		t.Fatalf("parseLegSpec = %+v", got)
	}
	for _, bad := range []string{"", "2:3", "2:3:1:0", "2:3:x"} {
		if _, err := parseLegSpec(bad); err == nil {
			t.Errorf("parseLegSpec(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseSideSpec(t *testing.T) {
	got, err := parseSideSpec("3:0x4:1")
	if err != nil {
		t.Fatalf("parseSideSpec failed: %v", err)
	}
	if got != (plant.SideSpec{LegId: 3, SideId: 4, DnId: 1}) {
		t.Fatalf("parseSideSpec = %+v", got)
	}
	for _, bad := range []string{"", "3:4", "3:4:1:0", "3:4:x"} {
		if _, err := parseSideSpec(bad); err == nil {
			t.Errorf("parseSideSpec(%q) succeeded, want an error", bad)
		}
	}
}

// TestEpochHolder pins where set-epoch looks for its object: a cntlr needs
// neither --slice nor --migr, a leg or a side exactly one of them.
func TestEpochHolder(t *testing.T) {
	cases := []struct {
		kind  string
		slice uint64
		migr  string
		ok    bool
	}{
		{"cntlr", 0, "", true},
		{"cntlr", 1, "", false},
		{"cntlr", 0, "m0", false},
		{"leg", 1, "", true},
		{"leg", 0, "m0", true},
		{"leg", 0, "", false},
		{"side", 1, "m0", false},
		{"side", 0, "m0", true},
	}
	for _, tc := range cases {
		err := epochHolder(tc.kind, tc.slice, tc.migr)
		if (err == nil) != tc.ok {
			t.Errorf("epochHolder(%s, %d, %q) = %v, want ok %t",
				tc.kind, tc.slice, tc.migr, err, tc.ok)
		}
	}
}

func TestParseMigrSpec(t *testing.T) {
	got, err := parseMigrSpec("m0:3:1:0x9:0xa")
	if err != nil {
		t.Fatalf("parseMigrSpec failed: %v", err)
	}
	want := plant.MigrSpec{Name: "m0", Id: 3, SrcSide: 1, NewLeg: 9,
		DstSide: 10}
	if got != want {
		t.Fatalf("parseMigrSpec = %+v, want %+v", got, want)
	}
	for _, bad := range []string{
		"", "m0:3:1:9", "m0:3:1:9:10:0", ":3:1:9:10", "m0:x:1:9:10",
		// Every id names an object, and no object has id 0.
		"m0:0:1:9:10", "m0:3:1:0:10", "m0:3:1:9:0",
	} {
		if _, err := parseMigrSpec(bad); err == nil {
			t.Errorf("parseMigrSpec(%q) succeeded, want an error", bad)
		}
	}
}

// TestParseMigrState pins put-migr's and set-migr-state's --state: each
// MigrState by either spelling, and nothing else.
func TestParseMigrState(t *testing.T) {
	cases := []struct {
		in   string
		want pb.MigrState
	}{
		{"copying", pb.MigrState_MIGR_STATE_COPYING},
		{"WHOLE", pb.MigrState_MIGR_STATE_WHOLE},
		{" MIGR_STATE_ABORTED ", pb.MigrState_MIGR_STATE_ABORTED},
		{"migr_state_whole", pb.MigrState_MIGR_STATE_WHOLE},
	}
	for _, tc := range cases {
		got, err := parseMigrState(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseMigrState(%q) = %v, %v; want %v", tc.in, got,
				err, tc.want)
		}
	}
	for _, bad := range []string{"", "MIGR_STATE_", "1", "done"} {
		if _, err := parseMigrState(bad); err == nil {
			t.Errorf("parseMigrState(%q) succeeded, want an error", bad)
		}
	}
}

// TestParseIdList pins force-start's --extra-legs: a comma list of ids,
// decimal or 0x hex, empty for none, and no id 0.
func TestParseIdList(t *testing.T) {
	got, err := parseIdList(" 0x12, 19 ")
	if err != nil || len(got) != 2 || got[0] != 0x12 || got[1] != 19 {
		t.Fatalf("parseIdList = %v, %v; want [18 19]", got, err)
	}
	if got, err := parseIdList(""); err != nil || got != nil {
		t.Fatalf("parseIdList(\"\") = %v, %v; want none", got, err)
	}
	for _, bad := range []string{"1,,2", "0", "x", "1,0"} {
		if _, err := parseIdList(bad); err == nil {
			t.Errorf("parseIdList(%q) succeeded, want an error", bad)
		}
	}
}

// TestParseOverride pins force-start's --override words: the two refusals a
// forced start passes, by either spelling, and never NONE.
func TestParseOverride(t *testing.T) {
	cases := []struct {
		in   string
		want pb.ForcedStartOverride
	}{
		{"older-leg", pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG},
		{" COPY-TARGET ",
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET},
		{"FORCED_START_OVERRIDE_COPY_TARGET",
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET},
	}
	for _, tc := range cases {
		got, err := parseOverride(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseOverride(%q) = %v, %v; want %v", tc.in, got, err,
				tc.want)
		}
	}
	for _, bad := range []string{"", "none", "1", "newer-leg"} {
		if _, err := parseOverride(bad); err == nil {
			t.Errorf("parseOverride(%q) succeeded, want an error", bad)
		}
	}
}

// TestOptUint pins put-cluster's --start-hold: unset is no value, and a
// given zero is one.
func TestOptUint(t *testing.T) {
	var hold optUint
	if hold.ptr() != nil || hold.String() != "unset" {
		t.Fatalf("an unset optUint = %v %q", hold.ptr(), hold.String())
	}
	if err := hold.Set("0"); err != nil || hold.ptr() == nil ||
		*hold.ptr() != 0 {
		t.Fatalf("optUint.Set(0) = %v, %v", hold.ptr(), err)
	}
	if err := hold.Set("0x10"); err != nil || *hold.ptr() != 16 {
		t.Fatalf("optUint.Set(0x10) = %v, %v", hold.ptr(), err)
	}
	for _, bad := range []string{"", "-1", "x", "0x100000000"} {
		if err := hold.Set(bad); err == nil {
			t.Errorf("optUint.Set(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseNsSpec(t *testing.T) {
	got, err := parseNsSpec("5:1:0x7")
	if err != nil {
		t.Fatalf("parseNsSpec failed: %v", err)
	}
	if got != (plant.NsSpec{NsId: 5, NsIdx: 1, TdId: 7}) {
		t.Fatalf("parseNsSpec = %+v", got)
	}
	for _, bad := range []string{"", "5:1", "5:1:7:9", "5:x:7"} {
		if _, err := parseNsSpec(bad); err == nil {
			t.Errorf("parseNsSpec(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseU32List(t *testing.T) {
	got, err := parseU32List("0,1,0x2")
	if err != nil {
		t.Fatalf("parseU32List failed: %v", err)
	}
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("parseU32List = %v", got)
	}
	if got, err := parseU32List("  "); err != nil || got != nil {
		t.Fatalf("parseU32List(blank) = %v, %v", got, err)
	}
	for _, bad := range []string{"0,,1", "0,x", "0,4294967296"} {
		if _, err := parseU32List(bad); err == nil {
			t.Errorf("parseU32List(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseHexBitmap(t *testing.T) {
	data, err := parseHexBitmap("0xdeadbeef")
	if err != nil {
		t.Fatalf("parseHexBitmap failed: %v", err)
	}
	if len(data) != 4 || data[0] != 0xde || data[3] != 0xef {
		t.Fatalf("parseHexBitmap = %x", data)
	}
	if data, err = parseHexBitmap("00ff"); err != nil {
		t.Fatalf("parseHexBitmap failed: %v", err)
	}
	if len(data) != 2 || data[1] != 0xff {
		t.Fatalf("parseHexBitmap = %x", data)
	}
	for _, bad := range []string{"", "0x", "abc", "zz", "0xzz"} {
		if _, err := parseHexBitmap(bad); err == nil {
			t.Errorf("parseHexBitmap(%q) succeeded, want an error", bad)
		}
	}
}

func TestParseSpLevel(t *testing.T) {
	cases := []struct {
		in   string
		want pb.SpLevel
	}{
		{"0", pb.SpLevel_SP_LEVEL_READWRITE},
		{"48", pb.SpLevel_SP_LEVEL_NO_STORE},
		{"0x40", pb.SpLevel_SP_LEVEL_NO_MIRROR},
		{"no_store", pb.SpLevel_SP_LEVEL_NO_STORE},
		{"SP_LEVEL_READONLY", pb.SpLevel_SP_LEVEL_READONLY},
	}
	for _, tc := range cases {
		got, err := parseSpLevel(tc.in)
		if err != nil {
			t.Errorf("parseSpLevel(%q) failed: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseSpLevel(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	// 47 is between two defined levels: storing it would leave a level no rule
	// of architecture.md, Common validation, knows.
	for _, bad := range []string{"", "47", "-1", "nonesuch"} {
		if _, err := parseSpLevel(bad); err == nil {
			t.Errorf("parseSpLevel(%q) succeeded, want an error", bad)
		}
	}
}

// TestMessageForKey pins the mapping `get` uses (architecture.md, Key table):
// the SECOND field of a key names the message its value decodes into.
func TestMessageForKey(t *testing.T) {
	cases := []struct {
		key  string
		want proto.Message
	}{
		{"dnv cluster_conf it-smoke", &pb.ClusterConf{}},
		{"dnv dn_global ebada5168620c5fe", &pb.DnGlobal{}},
		{"dnv cn_global ebada5168620c5fe", &pb.CnGlobal{}},
		{"dnv sp_global ebada5168620c5fe", &pb.SpGlobal{}},
		{"dnv dn_rev 00 ebada5168620c5fe 0000000000000001", &pb.DnRev{}},
		{"dnv cn_rev 00 ebada5168620c5fe 0000000000000001", &pb.CnRev{}},
		{"dnv sp_rev 00 ebada5168620c5fe 0000000000000001", &pb.SpRev{}},
		{"dnv dn_conf ebada5168620c5fe 10.0.0.1:29600", &pb.DnConf{}},
		{"dnv cn_conf ebada5168620c5fe 10.0.0.1:29700", &pb.CnConf{}},
		{
			"dnv dn_capacity ebada5168620c5fe 0 0000000000000008 " +
				"10.0.0.1:29600",
			&pb.DnCapacity{},
		},
		{
			"dnv cn_capacity ebada5168620c5fe 0000000000000040 " +
				"10.0.0.1:29700",
			&pb.CnCapacity{},
		},
		{
			"dnv cdc ebada5168620c5fe 00 0000000000000001 " +
				"0000000000000002",
			&pb.CdcEntry{},
		},
		{"dnv sp_conf ebada5168620c5fe sp0", &pb.SpConf{}},
		{
			"dnv cntlr ebada5168620c5fe 0000000000000001 " +
				"0000000000000001",
			&pb.Cntlr{},
		},
		{
			"dnv slice ebada5168620c5fe 0000000000000001 " +
				"0000000000000001",
			&pb.Slice{},
		},
		{
			"dnv thin_device ebada5168620c5fe 0000000000000001 td0",
			&pb.ThinDevice{},
		},
		{
			"dnv subsystem ebada5168620c5fe 0000000000000001 " +
				"nqn.2024-01.io.dnv-it:ss0",
			&pb.Subsystem{},
		},
		{"dnv clone ebada5168620c5fe 0000000000000001 c0", &pb.Clone{}},
		{
			// Seven fields: a clone chunk carries the src_slice_idx and
			// the bm_idx it is addressed by, both as two hex digits.
			"dnv clone_bitmap ebada5168620c5fe 0000000000000001 c0 02 01",
			&pb.CloneBitmap{},
		},
		{"dnv transfer ebada5168620c5fe 0000000000000001 x0", &pb.Transfer{}},
		{"dnv migration ebada5168620c5fe 0000000000000001 m0", &pb.Migration{}},
		{"dnv repair ebada5168620c5fe 0000000000000001 r0", &pb.Repair{}},
		{
			"dnv sp_id_to_name ebada5168620c5fe 0000000000000001",
			&pb.SpName{},
		},
		{"dnv worker dn 0123456789abcdef", &pb.WorkerReg{}},
	}
	for _, tc := range cases {
		got, err := messageForKey(tc.key)
		if err != nil {
			t.Errorf("messageForKey(%q) failed: %v", tc.key, err)
			continue
		}
		gotName := got.ProtoReflect().Descriptor().FullName()
		wantName := tc.want.ProtoReflect().Descriptor().FullName()
		if gotName != wantName {
			t.Errorf("messageForKey(%q) = %s, want %s",
				tc.key, gotName, wantName)
		}
	}
	for _, bad := range []string{
		"",
		"dnv",
		"dnv sp_conf",
		"dnv nonesuch ebada5168620c5fe",
		"other sp_conf ebada5168620c5fe sp0",
	} {
		if _, err := messageForKey(bad); err == nil {
			t.Errorf("messageForKey(%q) succeeded, want an error", bad)
		}
	}
}

// TestKindsCoverKeyTable checks that every kind `get` can decode also knows
// whether its key is cluster-scoped, which is what list-keys needs, and that
// the table has not grown a kind whose message builder is nil.
func TestKindsCoverKeyTable(t *testing.T) {
	for name, info := range kinds {
		if info.newMsg == nil {
			t.Errorf("kind %q has no message builder", name)
			continue
		}
		if info.newMsg() == nil {
			t.Errorf("kind %q builds a nil message", name)
		}
	}
	// The three rev kinds carry {shard_code} before {cluster_id}, so they can
	// never be scoped to a cluster by prefix.
	for _, name := range []string{"dn_rev", "cn_rev", "sp_rev", "worker",
		"cluster_conf"} {
		if kinds[name].clusterScoped {
			t.Errorf("kind %q must not be cluster scoped", name)
		}
	}
	for _, name := range []string{"dn_conf", "cn_conf", "dn_capacity",
		"cn_capacity", "sp_conf", "cntlr", "slice", "cdc", "repair",
		"migration"} {
		if !kinds[name].clusterScoped {
			t.Errorf("kind %q must be cluster scoped", name)
		}
	}
}

func TestKeyPrefix(t *testing.T) {
	got := keyPrefix(common.DnvPrefix, "dn_conf", idHex(0xebada5168620c5fe))
	want := "dnv dn_conf ebada5168620c5fe "
	if got != want {
		t.Fatalf("keyPrefix = %q, want %q", got, want)
	}
	if !strings.HasSuffix(got, " ") {
		t.Fatalf("a scan prefix must end in the field separator")
	}
}

// TestConstantsEmitsWhatTheSuitesRead pins `constants`, the channel through
// which the shell suites read a Go constant (`geometry` is the other, for
// computed values): every key it prints and each one's value. Every suite
// that starts an etcd — the worker, gateway, cdc, csi and e2e suites —
// launches it with EtcdMaxTxnOps and EtcdMaxRequestBytes; the others are the
// bounds, timers and pool defaults the suites size their cases and waits
// by. A key dropped or renamed here would otherwise surface only when a
// suite is run, at its preflight or in the case that reads it.
func TestConstantsEmitsWhatTheSuitesRead(t *testing.T) {
	out := captureStdout(t, cmdConstants, nil)
	var got map[string]uint64
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("constants printed %q, not one JSON object: %v", out, err)
	}
	want := map[string]uint64{
		"EtcdMaxTxnOps":       common.EtcdMaxTxnOps,
		"EtcdMaxRequestBytes": common.EtcdMaxRequestBytes,

		"MaxDelGrpPerTxn":  common.MaxDelGrpPerTxn,
		"MaxLegCntPerGrp":  common.MaxLegCntPerGrp,
		"MaxDelBmPerTxn":   common.MaxDelBmPerTxn,
		"MaxSliceCntPerSp": common.MaxSliceCntPerSp,

		"DefaultHealthCheckInterval":      common.DefaultHealthCheckInterval,
		"DefaultPrimaryUnhealthy":         common.DefaultPrimaryUnhealthy,
		"DemotionHoldTimeout":             common.DemotionHoldTimeout,
		"HandoverReleaseTimeout":          common.HandoverReleaseTimeout,
		"FenceRoundIntervals":             common.FenceRoundIntervals,
		"DefaultStartHoldSeconds":         common.DefaultStartHoldSeconds,
		"DefaultScrubDays":                common.DefaultScrubDays,
		"DefaultEtcdOpTimeout":            common.DefaultEtcdOpTimeout,
		"DefaultVoteWorkerInterval":       common.DefaultVoteWorkerInterval,
		"DefaultVoteWorkerGraceTime":      common.DefaultVoteWorkerGraceTime,
		"DefaultVoteWorkerLeaveGraceTime": common.DefaultVoteWorkerLeaveGraceTime,

		"DefaultStoreClusterSize": common.DefaultStoreClusterSize,
		"DefaultMirrorRegionSize": common.DefaultMirrorRegionSize,
		"DefaultMdRatio":          common.DefaultMdRatio,
		"DefaultMaxDataGroups":    common.DefaultMaxDataGroups,
		"DefaultLegCntPerGrp":     common.DefaultLegCntPerGrp,
		"DefaultStripeUnit":       common.DefaultStripeUnit,
		"DefaultLeaseMs":          common.DefaultLeaseMs,
		"DefaultDeadlineMs":       common.DefaultDeadlineMs,
		"DefaultMarginMs":         common.DefaultMarginMs,
		"DefaultHoldMs":           common.DefaultHoldMs,
		"MdPageSize":              common.MdPageSize,

		"MaxNvmeTcpCmdBytes": common.MaxNvmeTcpCmdBytes,

		"IdStepStride": common.IdStepStride,

		"CdcMaxPendingConnCnt":   common.CdcMaxPendingConnCnt,
		"DefaultCdcPendingTmoMs": common.DefaultCdcPendingTmoMs,

		"DefaultCnCap": common.DefaultCnCap,
	}
	for key, value := range want {
		if have, ok := got[key]; !ok || have != value {
			t.Errorf("constants %s = %d (present %t), want %d",
				key, have, ok, value)
		}
	}
	if len(got) != len(want) {
		t.Errorf("constants printed %d keys, want %d: %s",
			len(got), len(want), out)
	}
}

// TestGeometryEmitsWhatTheSuitesRead pins `geometry`, through which the
// suites read a slice's groups and the layout of its mirrors and store
// instead of hand-copying a formula: every key it prints is the value of
// model.SliceGeometryOf or common.NewSliceSizes for the flags' bdev conf,
// the defaults put-cluster stores when no flag names one, and the layout
// holds together — each mirror's leg fits its group's extents, the data
// starts at its offset, and the store is the metadata region and its data
// groups. An --ext-cnt of 0 is refused.
func TestGeometryEmitsWhatTheSuitesRead(t *testing.T) {
	const mib = uint64(1) << 20
	cases := []struct {
		name string
		args []string
		// The inputs the output must echo.
		extCnt, extentSize, cluster, region uint64
		ratio, groups                       uint64
	}{
		{"the defaults", []string{"--ext-cnt", "2"},
			2, common.MinDnExtSize, common.DefaultStoreClusterSize,
			common.DefaultMirrorRegionSize, common.DefaultMdRatio,
			common.DefaultMaxDataGroups},
		{"a 1 GiB extent, a 4 MiB cluster and a 1 MiB region",
			[]string{"--ext-cnt", "4", "--extent-size", "1073741824",
				"--cluster-size", "4194304", "--region-size", "1048576",
				"--md-ratio", "20", "--max-data-groups", "8"},
			4, 1 << 30, 4 * mib, mib, 20, 8},
	}
	for _, tc := range cases {
		out := captureStdout(t, cmdGeometry, tc.args)
		var got map[string]uint64
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s: geometry printed %q, not one JSON object: %v",
				tc.name, out, err)
		}
		bdev := model.ResolveBdevConf(&pb.BdevConf{
			StoreConf: &pb.StoreConf{
				ClusterSize:   tc.cluster,
				MdRatio:       uint32(tc.ratio),
				MaxDataGroups: uint32(tc.groups),
			},
			RedundConf: plant.RedundConf(0, tc.region),
		})
		geo, err := model.SliceGeometryOf(tc.extCnt, tc.extentSize, bdev)
		if err != nil {
			t.Fatalf("%s: SliceGeometryOf: %v", tc.name, err)
		}
		sizes, err := common.NewSliceSizes(geo.DataSize, tc.groups, tc.ratio,
			1, tc.cluster, tc.region, common.MdPageSize)
		if err != nil {
			t.Fatalf("%s: NewSliceSizes: %v", tc.name, err)
		}
		want := map[string]uint64{
			"ext_cnt":         tc.extCnt,
			"extent_size":     tc.extentSize,
			"cluster_size":    tc.cluster,
			"region_size":     tc.region,
			"md_ratio":        tc.ratio,
			"max_data_groups": tc.groups,

			"md_ext_cnt":        geo.MdExtCnt,
			"md_size":           geo.MdSize,
			"data_size":         geo.DataSize,
			"max_growable_size": geo.MaxGrowableSize,

			"md_regions":       sizes.MdRegions,
			"md_data_offset":   sizes.MdDataOffset,
			"md_side_size":     sizes.MdSideSize,
			"data_regions":     sizes.DataRegions,
			"data_data_offset": sizes.DataDataOffset,
			"data_side_size":   sizes.DataSideSize,

			"md_pages_wanted":            sizes.MdPagesWanted,
			"total_md_pages":             sizes.MdLen,
			"md_start":                   sizes.MdStart,
			"creation_clusters":          sizes.CreationClusters,
			"reserve_clusters":           sizes.ReserveClusters,
			"reported_max_growable_size": sizes.ReportedMaxGrowableSize,
		}
		for key, value := range want {
			if have, ok := got[key]; !ok || have != value {
				t.Errorf("%s: geometry %s = %d (present %t), want %d",
					tc.name, key, have, ok, value)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: geometry printed %d keys, want %d: %s", tc.name,
				len(got), len(want), out)
		}
		switch {
		case got["data_side_size"] > tc.extCnt*tc.extentSize:
			t.Errorf("%s: a data leg of %d bytes is past its %d extents",
				tc.name, got["data_side_size"], tc.extCnt)
		case got["md_side_size"] > got["md_ext_cnt"]*tc.extentSize:
			t.Errorf("%s: a metadata leg of %d bytes is past its %d "+
				"extents", tc.name, got["md_side_size"], got["md_ext_cnt"])
		case got["data_side_size"] != got["data_data_offset"]+
			got["data_size"] ||
			got["md_side_size"] != got["md_data_offset"]+got["md_size"]:
			t.Errorf("%s: a leg is not its data offset and its data: %s",
				tc.name, out)
		case got["max_growable_size"] != got["md_size"]+
			tc.groups*got["data_size"]:
			t.Errorf("%s: the store is not the metadata region and %d "+
				"data groups: %s", tc.name, tc.groups, out)
		case got["data_size"]%tc.cluster != 0 ||
			got["data_size"]%tc.region != 0:
			t.Errorf("%s: the data size %d is not whole clusters and "+
				"regions", tc.name, got["data_size"])
		}
	}
	if layout, err := geometryOf(0, common.MinDnExtSize,
		nil); err == nil {
		t.Errorf("geometry of no extents = %v, want a refusal", layout)
	}
}

// captureStdout runs one subcommand and returns what it printed.
func captureStdout(
	t *testing.T,
	cmd func(*globals, []string),
	args []string,
) []byte {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	saved := os.Stdout
	os.Stdout = write
	g := newGlobals()
	cmd(&g, args)
	os.Stdout = saved
	write.Close()
	out, err := io.ReadAll(read)
	if err != nil {
		t.Fatalf("reading the output: %v", err)
	}
	return out
}

// TestShardFlag pins the one place where a decimal reading would be silently
// wrong: worker_test.sh's case E spreads DNs over the shard codes "00", "55",
// "aa" and "ff", which are the common.ShardCodeFmt spelling and therefore hex.
func TestShardFlag(t *testing.T) {
	cases := []struct {
		in   string
		want uint32
	}{
		{"00", 0},
		{"0", 0},
		{"55", 0x55},
		{"aa", 0xaa},
		{"AA", 0xaa},
		{"ff", 0xff},
		{"0x55", 0x55},
	}
	for _, tc := range cases {
		var shard shardFlag
		if err := shard.Set(tc.in); err != nil {
			t.Errorf("Set(%q) failed: %v", tc.in, err)
			continue
		}
		if uint32(shard) != tc.want {
			t.Errorf("Set(%q) = %#x, want %#x", tc.in, uint32(shard), tc.want)
		}
	}
	var shard shardFlag
	if err := shard.Set("ff"); err != nil {
		t.Fatalf("Set(ff) failed: %v", err)
	}
	if got := shard.String(); got != "ff" {
		t.Fatalf("String() = %q, want ff", got)
	}
	// 256 and up have no two-digit %02x spelling and no bucket slot
	// (architecture.md, Globals: id allocation + shard buckets).
	for _, bad := range []string{"", "100", "-1", "zz", "0x100"} {
		var shard shardFlag
		if err := shard.Set(bad); err == nil {
			t.Errorf("Set(%q) succeeded, want an error", bad)
		}
	}
}

// TestPlantedEpoch pins set-epoch's value: --age seconds before now, or 0
// for --clear, exactly one of them, and never an age that would land on 0,
// which reads as healthy rather than as an epoch planted long ago.
func TestPlantedEpoch(t *testing.T) {
	const now = 1_000_000
	cases := []struct {
		age        uint64
		ageGiven   bool
		clearEpoch bool
		want       uint64
		ok         bool
	}{
		{30, true, false, now - 30, true},
		{0, true, false, now, true},
		{now - 1, true, false, 1, true},
		{0, false, true, 0, true},
		{now, true, false, 0, false},
		{now + 1, true, false, 0, false},
		{30, true, true, 0, false},
		{0, false, false, 0, false},
	}
	for _, tc := range cases {
		got, err := plantedEpoch(now, tc.age, tc.ageGiven, tc.clearEpoch)
		if !tc.ok {
			if err == nil {
				t.Errorf("plantedEpoch(age %d given %v clear %v) = %d, "+
					"want an error", tc.age, tc.ageGiven, tc.clearEpoch, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("plantedEpoch(age %d given %v clear %v) = %d, %v; "+
				"want %d", tc.age, tc.ageGiven, tc.clearEpoch, got, err,
				tc.want)
		}
	}
}

// TestParseRepStage pins set-repair-stage's --stage: the two stages a stage
// move reaches (dnv-worker.md AR11), by either spelling, and nothing else —
// CREATED is no move.
func TestParseRepStage(t *testing.T) {
	cases := []struct {
		in   string
		want pb.RepStage
	}{
		{"started", pb.RepStage_REP_STAGE_STARTED},
		{"ABORTED", pb.RepStage_REP_STAGE_ABORTED},
		{" REP_STAGE_STARTED ", pb.RepStage_REP_STAGE_STARTED},
		{"rep_stage_aborted", pb.RepStage_REP_STAGE_ABORTED},
	}
	for _, tc := range cases {
		got, err := parseRepStage(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseRepStage(%q) = %v, %v; want %v", tc.in, got, err,
				tc.want)
		}
	}
	for _, bad := range []string{"", "created", "REP_STAGE_CREATED", "1"} {
		if _, err := parseRepStage(bad); err == nil {
			t.Errorf("parseRepStage(%q) succeeded, want an error", bad)
		}
	}
}

// TestFindRepairGrp pins create-repair's look-up of its group: the slices,
// either list (architecture.md, Repairs), and the plan of a new leg, the
// disk node of every side of the group's legs.
func TestFindRepairGrp(t *testing.T) {
	side := func(addr string) []*pb.Side {
		return []*pb.Side{{AddrPort: addr}}
	}
	state := &model.SpState{
		Conf: &pb.SpConf{SliceIdList: []uint64{1, 5}},
		Slices: map[uint64]*pb.Slice{
			1: {
				MetaGrpList: []*pb.Group{{GrpId: 10}},
				DataGrpList: []*pb.Group{{
					GrpId: 20,
					LegList: []*pb.Leg{
						{LegId: 21, SideList: side("dn1")},
						{LegId: 22, SideList: side("dn2")},
					},
				}},
			},
			5: {DataGrpList: []*pb.Group{{GrpId: 30}}},
		},
	}
	for _, tc := range []struct {
		grpId, sliceId uint64
	}{
		{10, 1},
		{20, 1},
		{30, 5},
	} {
		sliceId, grp, ok := findRepairGrp(state, tc.grpId)
		if !ok || sliceId != tc.sliceId || grp.GetGrpId() != tc.grpId {
			t.Errorf("findRepairGrp(%d) = %d, %v, %v; want slice %d",
				tc.grpId, sliceId, grp, ok, tc.sliceId)
		}
	}
	if _, _, ok := findRepairGrp(state, 99); ok {
		t.Errorf("findRepairGrp found a group no slice holds")
	}
	_, grp, _ := findRepairGrp(state, 20)
	got := strings.Join(repairGrpDnAddrs(grp), ",")
	if got != "dn1,dn2" {
		t.Errorf("plan = %s, want every side of the legs", got)
	}
}

// TestForceStartIds pins force-start's check of its ids: a leg for a mark
// and none, nor further legs nor overrides, for a cancel, the gateway's
// argument check of a ForceStartGroup request (gateway.md GW4), and a group
// always, the driver's own.
func TestForceStartIds(t *testing.T) {
	older := []pb.ForcedStartOverride{
		pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
	}
	for _, tc := range []struct {
		start plant.ForceStart
		ok    bool
	}{
		{plant.ForceStart{GrpId: 5, LegId: 7}, true},
		{plant.ForceStart{GrpId: 5, LegId: 7, ExtraLegs: []uint64{8},
			Overrides: older}, true},
		{plant.ForceStart{GrpId: 5, Cancel: true}, true},
		{plant.ForceStart{LegId: 7}, false},
		{plant.ForceStart{Cancel: true}, false},
		{plant.ForceStart{GrpId: 5}, false},
		{plant.ForceStart{GrpId: 5, LegId: 7, Cancel: true}, false},
		{plant.ForceStart{GrpId: 5, ExtraLegs: []uint64{8}, Cancel: true},
			false},
		{plant.ForceStart{GrpId: 5, Overrides: older, Cancel: true}, false},
	} {
		err := forceStartIds(tc.start)
		if (err == nil) != tc.ok {
			t.Errorf("forceStartIds(%+v) = %v, want ok %t", tc.start, err,
				tc.ok)
		}
	}
}

// TestScrubScheduleOf pins set-scrub's schedule: each time its age before
// now, a negative age of the request or the last end leaving it zero, and a
// negative age of the next scrub putting it ahead of now.
func TestScrubScheduleOf(t *testing.T) {
	const now = 1_000_000
	for _, tc := range []struct {
		next, request, done int64
		want                *pb.ScrubSchedule
	}{
		{0, -1, -1, &pb.ScrubSchedule{NextEpoch: now}},
		{-60, -1, -1, &pb.ScrubSchedule{NextEpoch: now + 60}},
		{30, 10, -1, &pb.ScrubSchedule{NextEpoch: now - 30,
			RequestEpoch: now - 10}},
		{30, 10, 5, &pb.ScrubSchedule{NextEpoch: now - 30,
			RequestEpoch: now - 10, DoneEpoch: now - 5}},
		{30, -1, 0, &pb.ScrubSchedule{NextEpoch: now - 30, DoneEpoch: now}},
	} {
		got := scrubScheduleOf(now, tc.next, tc.request, tc.done)
		if !proto.Equal(got, tc.want) {
			t.Errorf("scrubScheduleOf(%d, %d, %d) = %v, want %v", tc.next,
				tc.request, tc.done, got, tc.want)
		}
	}
}

// TestStrayWordIsRefused pins parseArgs, the one parse of every subcommand's
// flags: a word left after them is refused, naming it — a separate `false`
// after a bool flag, whose flags after it would go unread, and any other
// word — while the bare and the equals forms of a bool parse, and a kind
// subcommand's one kind word after its flags is taken and a second word is
// not.
func TestStrayWordIsRefused(t *testing.T) {
	g := newGlobals()
	newSet := func() (*flag.FlagSet, *bool, *hexUint) {
		fs := flag.NewFlagSet("set-epoch", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		g.bind(fs)
		clearEpoch := fs.Bool("clear", false, "")
		var id hexUint
		fs.Var(&id, "id", "")
		return fs, clearEpoch, &id
	}
	for _, tc := range []struct {
		argv       []string
		positional int
		word       string
	}{
		{[]string{"--clear", "false", "--id", "0x5"}, 0, "false"},
		{[]string{"--id", "0x5", "--clear", "false"}, 0, "false"},
		{[]string{"--id", "0x5", "cntlr"}, 0, "cntlr"},
		{[]string{"--id", "0x5", "cntlr", "side"}, 1, "side"},
	} {
		fs, _, _ := newSet()
		err := parseArgs(fs, tc.argv, tc.positional)
		if err == nil ||
			!strings.Contains(err.Error(), fmt.Sprintf("%q", tc.word)) {
			t.Errorf("%v with %d positional: %v, want the word %q refused",
				tc.argv, tc.positional, err, tc.word)
		}
	}
	for _, tc := range []struct {
		argv       []string
		positional int
		clear      bool
	}{
		{[]string{"--clear=false", "--id", "0x5"}, 0, false},
		{[]string{"--id", "0x5", "--clear"}, 0, true},
		{[]string{"--id", "0x5", "cntlr"}, 1, false},
	} {
		fs, clearEpoch, id := newSet()
		if err := parseArgs(fs, tc.argv, tc.positional); err != nil ||
			*clearEpoch != tc.clear || uint64(*id) != 5 {
			t.Errorf("%v with %d positional: %v, clear %v id %d; want it "+
				"parsed with clear %v and id 5", tc.argv, tc.positional, err,
				*clearEpoch, uint64(*id), tc.clear)
		}
	}
}

// TestKindWordAfterTheFlags pins parseKindArgs on set-epoch's flags, with
// the kind word split off first as the subcommand does (splitKind): the kind
// is taken before the flags or as the one word after them, and any other word
// is refused, naming it — a `false` after a bool flag when the kind came
// first, a word after the flags when the kind came first, and a second word
// after a kind given last.
func TestKindWordAfterTheFlags(t *testing.T) {
	g := newGlobals()
	parse := func(argv ...string) (string, bool, error) {
		fs := flag.NewFlagSet("set-epoch", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		g.bind(fs)
		fs.String("sp", "", "")
		var id hexUint
		fs.Var(&id, "id", "")
		clearEpoch := fs.Bool("clear", false, "")
		kind, rest := splitKind(argv)
		if err := parseKindArgs(fs, rest, kind); err != nil {
			return "", false, err
		}
		return kindArg(fs, kind, "cntlr", "leg", "side"), *clearEpoch, nil
	}
	for _, tc := range []struct {
		argv []string
		word string
	}{
		{[]string{"cntlr", "--sp", "sp0", "--id", "3", "--clear", "false"},
			"false"},
		{[]string{"cntlr", "--sp", "sp0", "--id", "3", "leg"}, "leg"},
		{[]string{"--sp", "sp0", "--id", "3", "cntlr", "side"}, "side"},
	} {
		if _, _, err := parse(tc.argv...); err == nil ||
			!strings.Contains(err.Error(), fmt.Sprintf("%q", tc.word)) {
			t.Errorf("%v: %v, want the word %q refused", tc.argv, err,
				tc.word)
		}
	}
	for _, tc := range []struct {
		argv  []string
		kind  string
		clear bool
	}{
		{[]string{"--sp", "sp0", "--id", "3", "cntlr"}, "cntlr", false},
		{[]string{"cntlr", "--sp", "sp0", "--id", "3", "--clear"}, "cntlr",
			true},
		{[]string{"side", "--id", "3", "--clear=false"}, "side", false},
	} {
		kind, clearEpoch, err := parse(tc.argv...)
		if err != nil || kind != tc.kind || clearEpoch != tc.clear {
			t.Errorf("%v: kind %q clear %v, %v; want kind %q clear %v",
				tc.argv, kind, clearEpoch, err, tc.kind, tc.clear)
		}
	}
}

// parseCallsOutsideParseArgs reads the driver's code in dir and returns where
// a call of a method named Parse, or of flag.Parse, sits outside parseArgs,
// but main's parse of the global flags (top.Parse), and how many such calls
// parseArgs holds. A call on another imported package's name, such as
// time.Parse, is no flag set's and is skipped, but flag.Parse, which parses
// flag.CommandLine, counts as any other; a call inside a function literal of
// a top-level table counts as outside.
func parseCallsOutsideParseArgs(dir string) ([]string, int, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, 0, err
	}
	var outside []string
	inside := 0
	fset := token.NewFileSet()
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			return nil, 0, err
		}
		pkgs := map[string]bool{}
		// flagName is the name the file gives package flag, whose Parse
		// parses flag.CommandLine and so counts.
		flagName := ""
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			pkgName := path[strings.LastIndex(path, "/")+1:]
			if imp.Name != nil {
				pkgName = imp.Name.Name
			}
			pkgs[pkgName] = true
			if path == "flag" {
				flagName = pkgName
			}
		}
		for _, decl := range f.Decls {
			fn := "a top-level declaration"
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Parse" {
					return true
				}
				recv, _ := sel.X.(*ast.Ident)
				switch {
				case recv != nil && pkgs[recv.Name] && recv.Name != flagName:
				case fn == "parseArgs":
					inside++
				case fn == "main" && recv != nil && recv.Name == "top":
				default:
					outside = append(outside, fmt.Sprintf("%s in %s",
						fset.Position(call.Pos()), fn))
				}
				return true
			})
		}
	}
	return outside, inside, nil
}

// TestEveryParseGoesThroughParseArgs guards the refusal's reach: every call
// of a Parse method or of flag.Parse in the driver's code sits inside
// parseArgs, which holds exactly one, but main's parse of the global flags,
// so a subcommand added later that calls one cannot parse its flags past the
// refusal; a method value such as `f := fs.Parse` is not seen.
func TestEveryParseGoesThroughParseArgs(t *testing.T) {
	outside, inside, err := parseCallsOutsideParseArgs(".")
	if err != nil {
		t.Fatalf("reading the driver's code: %v", err)
	}
	for _, at := range outside {
		t.Errorf("a parse outside parseArgs: %s", at)
	}
	if inside != 1 {
		t.Errorf("parseArgs holds %d parse calls, want one", inside)
	}
}

// TestTheParseGuardSeesASkip: the guard reports a parse that skips parseArgs
// in each shape a subcommand could give it — a subcommand's own fs.Parse, a
// flag set of another name, flag.Parse of the process's flag set, and one
// inside a function literal of a table — and passes main's top.Parse and a
// call on another imported package's name.
func TestTheParseGuardSeesASkip(t *testing.T) {
	dir := t.TempDir()
	src := `package main

import (
	"flag"
	"time"
)

func parseArgs(fs *flag.FlagSet, args []string) error { return fs.Parse(args) }

func runOne(fs *flag.FlagSet, args []string) { _ = fs.Parse(args) }

func runRace(jobFs *flag.FlagSet, argv []string) { _ = jobFs.Parse(argv) }

func runGlobal() { flag.Parse() }

var table = []func(*flag.FlagSet, []string){
	func(set *flag.FlagSet, args []string) { _ = set.Parse(args) },
}

func when() { _, _ = time.Parse(time.RFC3339, "") }

func main() {
	top := flag.NewFlagSet("x", flag.ExitOnError)
	_ = top.Parse(nil)
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src),
		0o644); err != nil {
		t.Fatalf("writing the sample: %v", err)
	}
	outside, inside, err := parseCallsOutsideParseArgs(dir)
	if err != nil {
		t.Fatalf("reading the sample: %v", err)
	}
	if inside != 1 {
		t.Errorf("the sample's parseArgs holds %d parse calls, want one",
			inside)
	}
	want := []string{" in runOne", " in runRace", " in runGlobal",
		" in a top-level declaration"}
	if len(outside) != len(want) {
		t.Fatalf("the guard reports %v, want %d parses outside parseArgs",
			outside, len(want))
	}
	for i, w := range want {
		if !strings.HasSuffix(outside[i], w) {
			t.Errorf("report %d is %q, want one ending %q", i, outside[i], w)
		}
	}
}

// mainChildEnv names the environment variable that carries runMain's
// arguments to its child, joined by the unit separator.
const mainChildEnv = "DNV_DRIVER_TEST_MAIN_ARGV"

// runMain runs the driver's own main in a child process of the test binary,
// with argv as its arguments (TestMainChild), and returns its exit code and
// its stderr.
func runMain(t *testing.T, argv ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainChild$")
	cmd.Env = append(os.Environ(),
		mainChildEnv+"="+strings.Join(argv, "\x1f"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, stderr.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), stderr.String()
	}
	t.Fatalf("running main %v: %v", argv, err)
	return 0, ""
}

// TestMainChild is runMain's child: it runs main with the arguments its
// parent put in the environment, and skips in any other run.
func TestMainChild(t *testing.T) {
	argv, ok := os.LookupEnv(mainChildEnv)
	if !ok {
		t.Skip("only runMain's child runs main")
	}
	os.Args = append([]string{"workerctl"}, strings.Split(argv, "\x1f")...)
	main()
	os.Exit(0)
}

// TestMainRefusesAStrayWord runs the driver's main (runMain), so that the
// wrapper every subcommand's parse goes through is what refuses: a stray
// word exits 2, naming it, before any call leaves the driver.
func TestMainRefusesAStrayWord(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		word string
	}{
		{[]string{"constants", "stray"}, "stray"},
		{[]string{"--endpoints", "127.0.0.1:1", "--timeout", "1", "ping",
			"stray"}, "stray"},
		{[]string{"--endpoints", "127.0.0.1:1", "--timeout", "1",
			"set-epoch", "cntlr", "--sp", "sp0", "--id", "3", "--clear",
			"false"}, "false"},
		{[]string{"--endpoints", "127.0.0.1:1", "--timeout", "1",
			"set-epoch", "--sp", "sp0", "--id", "3", "cntlr", "side"},
			"side"},
	} {
		code, stderr := runMain(t, tc.argv...)
		if code != 2 ||
			!strings.Contains(stderr, fmt.Sprintf("%q", tc.word)) {
			t.Errorf("%v: exit %d, stderr %q; want exit 2 naming %q",
				tc.argv, code, stderr, tc.word)
		}
	}
	// A printer that touches no etcd, well formed, runs and exits 0.
	if code, stderr := runMain(t, "constants"); code != 0 {
		t.Errorf("constants: exit %d, stderr %q; want 0", code, stderr)
	}
}
