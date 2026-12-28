package main

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// overridesOf are the overrides of the flags named, on the smoke's CN 0xc1.
func overridesOf(t *testing.T, args ...string) *cntlrOverrides {
	t.Helper()
	var g globals
	fs := newFlagSet("syncup-cntlr", &g)
	var o cntlrOverrides
	o.bind(fs)
	if err := parseArgs(fs, append([]string{"--req", "x", "--cn", "0xc1",
		"--cluster", "0xc5", "--addr", "127.0.0.1:29581"}, args...)); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	o.set = flagsSet(fs)
	o.clusterId, o.cnId, o.addrPort = uint64(g.cluster), uint64(g.cn), g.addr
	return &o
}

// TestSyncupCntlrMakesTheRecordACntlrsRequest pins the overrides: the
// pointer, the slot and listener, the role, the term, which a primary's
// record also carries as its primary_revision, the revision, and the
// relayed confirmations, each leg's {term, host}.
func TestSyncupCntlrMakesTheRecordACntlrsRequest(t *testing.T) {
	req, err := buildPoolReq(testPoolSpec())
	if err != nil {
		t.Fatal(err)
	}
	host := "nqn.2024-01.io.dnv:6:00000000000000c5:0000000000000020:" +
		"0000000000000021:0000000000000002"
	o := overridesOf(t, "--sp", "0x20", "--cntlr", "0x21", "--slot", "1",
		"--tr-addr", "127.0.0.1", "--tr-svc-id", "4581", "--role", "primary",
		"--term", "2", "--revision", "7", "--fence-legs", "0x25,0x27,0x2a",
		"--fence-term", "2", "--fence-host", host)
	if err := applyCntlr(req, o); err != nil {
		t.Fatalf("applyCntlr: %v", err)
	}
	c := req.GetCntlr()
	if req.GetCnId() != 0xc1 || req.GetCntlrPointer().GetCntlrId() != 0x21 ||
		c.GetCntlidSlot() != 1 || !c.GetPrimary() ||
		c.GetPrimaryRevision() != 2 || req.GetTerm() != 2 ||
		req.GetRevision() != 7 || c.GetNvmeTrConf().GetTrSvcId() != "4581" ||
		c.GetAddrPort() != "127.0.0.1:29581" {
		t.Errorf("the request %v", req)
	}
	if len(req.GetLegIdToFence()) != 3 ||
		req.GetLegIdToFence()[0x2a].GetHostNqn() != host ||
		req.GetLegIdToFence()[0x2a].GetTerm() != 2 {
		t.Errorf("the confirmations %v", req.GetLegIdToFence())
	}

	// The same record as the other node's standby in HOLD: no
	// confirmation, no primary_revision.
	o = overridesOf(t, "--role", "standby", "--release", "hold",
		"--fence-legs", "")
	if err := applyCntlr(req, o); err != nil {
		t.Fatalf("applyCntlr standby: %v", err)
	}
	if req.GetCntlr().GetPrimary() || req.GetCntlr().GetPrimaryRevision() != 0 ||
		req.GetRelease() != pb.ReleaseMode_RELEASE_MODE_HOLD ||
		len(req.GetLegIdToFence()) != 0 || req.GetTerm() != 2 {
		t.Errorf("the standby's request %v", req)
	}
}

// TestSyncupCntlrRefusesAWrongRequest: a file of another CN, a pointer the
// flags contradict, a release on a primary, confirmations on a standby or
// of a leg the pool does not name, confirmations without what the sides
// reported, and a request with no term.
func TestSyncupCntlrRefusesAWrongRequest(t *testing.T) {
	host := "nqn.2024-01.io.dnv:6:x"
	for _, tc := range []struct {
		name string
		edit func(*pb.SyncupCntlrRequest)
		args []string
		want string
	}{
		{"another cn", func(r *pb.SyncupCntlrRequest) { r.CnId = 0xc2 },
			[]string{"--cntlr", "0x21", "--term", "1"}, "cn_id"},
		{"another pool", nil,
			[]string{"--sp", "0x99", "--cntlr", "0x21", "--term", "1"},
			"sp id"},
		{"no cntlr", nil, []string{"--term", "1"}, "names no cntlr"},
		{"a primary's release", nil, []string{"--cntlr", "0x21", "--term",
			"1", "--role", "primary", "--release", "flip"}, "standby's"},
		{"a standby's confirmations", nil, []string{"--cntlr", "0x21",
			"--term", "1", "--role", "standby", "--fence-legs", "0x25",
			"--fence-term", "1", "--fence-host", host}, "primary's"},
		{"a leg of no group", nil, []string{"--cntlr", "0x21", "--term",
			"1", "--role", "primary", "--fence-legs", "0x99", "--fence-term",
			"1", "--fence-host", host}, "no leg"},
		{"a confirmation of no host", nil, []string{"--cntlr", "0x21",
			"--term", "1", "--role", "primary", "--fence-legs", "0x25"},
			"--fence-host"},
		{"a host with no legs", nil, []string{"--cntlr", "0x21", "--term",
			"1", "--fence-host", host}, "--fence-legs"},
		{"no term", nil, []string{"--cntlr", "0x21"}, "no term"},
		{"an unknown release", nil, []string{"--cntlr", "0x21", "--term",
			"1", "--release", "drop"}, "--release"},
	} {
		req, err := buildPoolReq(testPoolSpec())
		if err != nil {
			t.Fatal(err)
		}
		if tc.edit != nil {
			tc.edit(req)
		}
		err = applyCntlr(req, overridesOf(t, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %q", tc.name, err,
				tc.want)
		}
	}
}

// TestRequestLegsNameEveryLeg: the groups' legs, a repair's new legs and a
// migration's new leg.
func TestRequestLegsNameEveryLeg(t *testing.T) {
	req, err := buildPoolReq(testPoolSpec())
	if err != nil {
		t.Fatal(err)
	}
	req.NameToRepair = map[string]*pb.Repair{"r": {NewLegList: []*pb.Leg{
		{LegId: 0x40}}}}
	req.NameToMigration = map[string]*pb.Migration{"m": {NewLeg: &pb.Leg{
		LegId: 0x41}}}
	legs := requestLegs(req)
	for _, id := range []uint64{0x25, 0x27, 0x2a, 0x2c, 0x40, 0x41} {
		if !legs[id] {
			t.Errorf("leg %#x not named", id)
		}
	}
	if len(legs) != 6 {
		t.Errorf("legs %v, want six", legs)
	}
}

// TestSyncupCntlrSendsAWholeRequestAsItIs: with no override given, a whole
// request goes as the file holds it, its ids only cross-checked, and a file
// of no CN takes the globals'.
func TestSyncupCntlrSendsAWholeRequestAsItIs(t *testing.T) {
	req, err := buildPoolReq(testPoolSpec())
	if err != nil {
		t.Fatal(err)
	}
	req.CntlrPointer.CntlrId = 0x21
	req.Cntlr = &pb.Cntlr{Primary: true, PrimaryRevision: 9}
	req.Term = 5
	req.Release = pb.ReleaseMode_RELEASE_MODE_FLIP
	want := proto.Clone(req).(*pb.SyncupCntlrRequest)
	want.CnId = 0xc1
	if err := applyCntlr(req, overridesOf(t)); err != nil {
		t.Fatalf("applyCntlr: %v", err)
	}
	if !proto.Equal(req, want) {
		t.Errorf("sent %v\nwant %v", req, want)
	}
	req.CnId = 0xc2
	if err := applyCntlr(req, overridesOf(t)); err == nil ||
		!strings.Contains(err.Error(), "cn_id") {
		t.Errorf("a file of another CN: %v", err)
	}
}
