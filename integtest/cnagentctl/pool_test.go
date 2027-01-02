package main

import (
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// testPoolSpec is cn_smoke.sh's pool: one slice, a metadata and a data
// group of two legs each over three disk nodes, a volume of 128 MiB and a
// subsystem with one namespace.
func testPoolSpec() poolSpec {
	var legs legSpecList
	for _, s := range []string{
		"0x24:0x25:0x26:0xd1:127.0.0.1:4591",
		"0x24:0x27:0x28:0xd2:127.0.0.1:4592",
		"0x29:0x2a:0x2b:0xd2:127.0.0.1:4592",
		"0x29:0x2c:0x2d:0xd3:127.0.0.1:4593",
	} {
		if err := legs.Set(s); err != nil {
			panic(err)
		}
	}
	return poolSpec{
		cluster: 0xc5, sp: 0x20, slice: 0x23, mdGrp: 0x24, dataGrp: 0x29,
		extentSize: common.MinDnExtSize, dataExtCnt: 4, legs: legs,
		td: 0x2e, tdSize: 128 << 20, nqn: "nqn.2026-12.io.test:vol",
		ss: 0x2f, ns: 0x30, nsIdx: 1,
		hosts: []string{"nqn.2026-12.io.test:host"},
	}
}

// TestPoolReqTakesTheGeometryOfTheModel pins pool-req's record: the
// gateway's default bdev conf with the groups' legs count, the groups'
// ext_cnt and data_size and the slice's max_growable_size as the model
// computes them, every side provisioned on its disk node's listener, the
// namespace's identity the same for every cntlr, and no cntlr named.
func TestPoolReqTakesTheGeometryOfTheModel(t *testing.T) {
	spec := testPoolSpec()
	req, err := buildPoolReq(spec)
	if err != nil {
		t.Fatalf("buildPoolReq: %v", err)
	}
	geo, err := model.SliceGeometryOf(4, common.MinDnExtSize,
		req.GetBdevConf())
	if err != nil {
		t.Fatalf("SliceGeometryOf: %v", err)
	}
	if got := req.GetBdevConf().GetRedundConf().GetRedundMirror().
		GetLegCnt(); got != 2 {
		t.Errorf("leg_cnt %d, want 2", got)
	}
	if got := req.GetBdevConf().GetLeaseConf().GetLeaseMs(); got !=
		common.DefaultLeaseMs {
		t.Errorf("lease_ms %d, want the default", got)
	}
	slice := req.GetIdToSlice()["0000000000000023"]
	if slice == nil {
		t.Fatalf("no slice 0x23 in %v", req.GetIdToSlice())
	}
	md, data := slice.GetMetaGrpList()[0], slice.GetDataGrpList()[0]
	if md.GetExtCnt() != geo.MdExtCnt || md.GetDataSize() != geo.MdSize ||
		data.GetExtCnt() != geo.DataExtCnt ||
		data.GetDataSize() != geo.DataSize ||
		slice.GetMaxGrowableSize() != geo.MaxGrowableSize {
		t.Errorf("groups md %d/%d data %d/%d max %d, want %+v",
			md.GetExtCnt(), md.GetDataSize(), data.GetExtCnt(),
			data.GetDataSize(), slice.GetMaxGrowableSize(), geo)
	}
	side := data.GetLegList()[1].GetSideList()[0]
	if side.GetSideId() != 0x2d || side.GetDnId() != 0xd3 ||
		!side.GetProvisioned() || side.GetNvmeTrConf().GetTrSvcId() != "4593" {
		t.Errorf("the data group's second side %v", side)
	}
	sub := req.GetNqnToSubsystem()["nqn.2026-12.io.test:vol"]
	ns := sub.GetNsList()[0]
	if sub.GetSerial() != common.NvmeSerial(0x2f) ||
		sub.GetModel() != common.NvmeModel || ns.GetNsIdx() != 1 ||
		ns.GetTdId() != 0x2e || len(ns.GetDevNguid()) != 32 ||
		strings.ReplaceAll(ns.GetDevUuid(), "-", "") != ns.GetDevNguid() {
		t.Errorf("the subsystem %v", sub)
	}
	again, _ := buildPoolReq(spec)
	if again.GetNqnToSubsystem()["nqn.2026-12.io.test:vol"].GetNsList()[0].
		GetDevUuid() != ns.GetDevUuid() {
		t.Error("the namespace's uuid differs between two builds")
	}
	if req.GetCnId() != 0 || req.GetCntlrPointer().GetCntlrId() != 0 ||
		req.GetCntlr() != nil || req.GetTerm() != 0 {
		t.Errorf("the record names a cntlr: cn %#x, pointer %v, cntlr %v, "+
			"term %d", req.GetCnId(), req.GetCntlrPointer(), req.GetCntlr(),
			req.GetTerm())
	}
	if err := agentValidate(req); err != nil {
		t.Errorf("the agent's checks refuse the record: %v", err)
	}
}

// agentValidate is the bdev conf part of the cn agent's conf gate,
// validateCntlrConf (agent/cnagent/intake.go), by model.ValidateBdevConf,
// whose rules agent.ValidateBdevConf copies; it leaves the gate's NQN
// check out.
func agentValidate(req *pb.SyncupCntlrRequest) error {
	return model.ValidateBdevConf(req.GetBdevConf())
}

// TestPoolReqRefusesAWrongShape: groups of different legs counts, a leg
// of another group, a leg named twice, a volume size that is no whole
// number of clusters and a data group too small to hold data are refused.
func TestPoolReqRefusesAWrongShape(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*poolSpec)
		want string
	}{
		{"uneven groups", func(s *poolSpec) { s.legs = s.legs[:3] },
			"legs"},
		{"another group", func(s *poolSpec) { s.legs[0].grp = 0x99 },
			"neither"},
		{"a leg twice", func(s *poolSpec) { s.legs[1].leg = s.legs[0].leg },
			"twice"},
		{"a volume of no whole cluster",
			func(s *poolSpec) { s.tdSize = 1<<20 + 4096 }, "--td-size"},
		{"no data extent", func(s *poolSpec) { s.dataExtCnt = 0 },
			"geometry"},
		{"no subsystem", func(s *poolSpec) { s.nqn = "" }, "--nqn"},
	} {
		spec := testPoolSpec()
		tc.edit(&spec)
		if _, err := buildPoolReq(spec); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %q", tc.name, err, tc.want)
		}
	}
}

// TestLegSpecTakesSixFields pins --leg: four ids, decimal or 0x hex, and a
// listener; a wrong count or a zero id is refused.
func TestLegSpecTakesSixFields(t *testing.T) {
	var l legSpecList
	if err := l.Set("36:0x25:0x26:0xd1:127.0.0.1:4591"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := l[0]; got != (legSpec{grp: 36, leg: 0x25, side: 0x26,
		dn: 0xd1, addr: "127.0.0.1", port: "4591"}) {
		t.Errorf("Set gave %+v", got)
	}
	for _, s := range []string{"0x24:0x25:0x26:0xd1:127.0.0.1",
		"0x24:0:0x26:0xd1:127.0.0.1:4591", "0x24:0x25:0x26:0xd1::4591"} {
		if err := l.Set(s); err == nil {
			t.Errorf("Set took %q", s)
		}
	}
}

// TestARecordSurvivesItsFile pins the file form syncup-cntlr and
// apply-report read and write: one line of JSON that reads back the same
// message.
func TestARecordSurvivesItsFile(t *testing.T) {
	req, err := buildPoolReq(testPoolSpec())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pool.json")
	if err := writeMessage(path, req); err != nil {
		t.Fatal(err)
	}
	back, err := readRequest(path)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(req, back) {
		t.Errorf("read back %v\nwant %v", back, req)
	}
}
