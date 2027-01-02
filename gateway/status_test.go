package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the handler tests of GetClusterStatus (architecture.md,
// Clusters; gateway.md GW20). Every state is planted by hand with mustPut:
// a gateway test may not import integtest/plant (layout.md, Dependency
// rules). Each test owns a cluster of its own, and the ones that read the
// cluster rows own the worker registry too (hwkClearRegistry), which no test
// runs beside, since none of the package's tests runs in parallel.

// stEnvSeq numbers the clusters the status tests plant.
var stEnvSeq atomic.Uint64

// stEnv is one status test's cluster: its conf as CreateCluster stores it,
// and the nodes and pools the test plants.
type stEnv struct {
	t      *testing.T
	ctx    context.Context
	cli    *etcdutil.Client
	srv    *Server
	name   string
	cid    uint64
	cc     *pb.ClusterConf
	nodeId uint64
	spId   uint64
}

// newStEnv writes the cluster conf of a fresh cluster.
func newStEnv(t *testing.T) *stEnv {
	t.Helper()
	cli := newTestClient(t)
	seq := stEnvSeq.Add(1)
	name := fmt.Sprintf("st-%d", seq)
	env := &stEnv{
		t:    t,
		ctx:  context.Background(),
		cli:  cli,
		srv:  NewServer(cli),
		name: name,
		cid:  model.ClusterId(name, seq),
		cc: testStoredClusterConf(
			seq, common.DefaultDnExtSize, common.DefaultStoreClusterSize),
	}
	mustPut(t, cli, model.ClusterConfKey(name), env.cc)
	return env
}

// putCn records one controller node at addr with its revision key.
func (e *stEnv) putCn(addr string, free uint64) *pb.CnConf {
	e.t.Helper()
	e.nodeId++
	cn := &pb.CnConf{
		CnId: e.nodeId, NvmeTrConf: testTrConf(addr), Location: addr,
		TotalExtCnt: 1 << 20, FreeExtCnt: free,
	}
	mustPut(e.t, e.cli, model.CnConfKey(e.cid, addr), cn)
	mustPut(e.t, e.cli, model.CnRevKey(0, e.cid, cn.GetCnId()),
		&pb.CnRev{AddrPort: addr, Revision: 1})
	return cn
}

// addCn starts a fake cn agent whose report holds no row, and records its
// node.
func (e *stEnv) addCn(label string) (string, *fakeAgent) {
	e.t.Helper()
	addr := fakeAddrPort(e.t, label)
	fake := startFakeAgent(e.t, addr, 0)
	fake.setInfo(nil, nil, nil, &pb.CntlrInfo{})
	e.putCn(addr, 1<<20)
	return addr, fake
}

// addDn records one formatted disk node with free extents, its revision key
// and the capacity key the free count implies (architecture.md, Capacity
// index keys), so the candidate scan of a grow finds it.
func (e *stEnv) addDn(addr string, free uint64) *pb.DnConf {
	e.t.Helper()
	e.nodeId++
	dn := &pb.DnConf{
		DnId: e.nodeId, NvmeTrConf: testTrConf(addr), Location: addr,
		TotalExtCnt: 1 << 20, FreeExtCnt: free, Formatted: true,
	}
	mustPut(e.t, e.cli, model.DnConfKey(e.cid, addr), dn)
	mustPut(e.t, e.cli, model.DnRevKey(0, e.cid, dn.GetDnId()),
		&pb.DnRev{AddrPort: addr, Revision: 1})
	if binIdx, ok := model.DnBinIdx(free, e.cc.GetDnBinConf()); ok {
		mustPut(e.t, e.cli,
			model.DnCapacityKey(e.cid, binIdx, free, addr),
			model.DnCapacityValue(dn))
	}
	return dn
}

// stPool is one planted pool: the records LoadSp reads, as a test shapes
// them before put writes them.
type stPool struct {
	name    string
	conf    *pb.SpConf
	cntlrs  map[uint64]*pb.Cntlr
	slices  map[uint64]*pb.Slice
	tds     map[string]*pb.ThinDevice
	repairs map[string]*pb.Repair
	migrs   map[string]*pb.Migration
	clones  map[string]*pb.Clone
	noRev   bool
}

// The ids of the pool newPool plants: cntlr 1, slice 2, its meta group 3
// with legs 4 and 6 (sides 5 and 7), its data group 8 with legs 9 and 11
// (sides 10 and 12).
const (
	stCntlr   = 1
	stSlice   = 2
	stMetaGrp = 3
	stDataGrp = 8
	stLeg     = 9
	stSide    = 10
	stLeg2    = 11
)

// stLegOf is one leg of one side.
func stLegOf(legId uint64, idx uint32, addr string) *pb.Leg {
	return &pb.Leg{LegId: legId, LegIdx: idx, SideList: []*pb.Side{{
		SideId: legId + 1, AddrPort: addr, Provisioned: true,
	}}}
}

// The sizes of the groups newPool plants: the store's metadata region of one
// extent and a data group of four.
const (
	stMetaSize = 8 << 20
	stDataSize = 4*common.DefaultDnExtSize - stMetaSize
)

// newPool shapes a pool of two-leg mirrors over one slice on dns, its one
// cntlr the primary on cn.
func (e *stEnv) newPool(name string, cn string, dns []string) *stPool {
	e.spId++
	bdev := proto.Clone(e.cc.GetBdevConf()).(*pb.BdevConf)
	return &stPool{
		name: name,
		conf: &pb.SpConf{
			SpId: e.spId, NextId: 100, BdevConf: bdev,
			CntlrIdList: []uint64{stCntlr}, SliceIdList: []uint64{stSlice},
		},
		cntlrs: map[uint64]*pb.Cntlr{stCntlr: {
			AddrPort: cn, NvmeTrConf: testTrConf(cn), Primary: true,
		}},
		slices: map[uint64]*pb.Slice{stSlice: {
			StoreCreated: true,
			MetaGrpList: []*pb.Group{{
				GrpId: stMetaGrp, ExtCnt: 1, DataSize: stMetaSize,
				Created: true,
				LegList: []*pb.Leg{
					stLegOf(4, 0, dns[0]), stLegOf(6, 1, dns[1]),
				},
			}},
			DataGrpList: []*pb.Group{{
				GrpId: stDataGrp, ExtCnt: 4, DataSize: stDataSize,
				Created: true,
				LegList: []*pb.Leg{
					stLegOf(stLeg, 0, dns[2]), stLegOf(stLeg2, 1, dns[3]),
				},
			}},
		}},
		tds:     map[string]*pb.ThinDevice{},
		repairs: map[string]*pb.Repair{},
		migrs:   map[string]*pb.Migration{},
		clones:  map[string]*pb.Clone{},
	}
}

// put writes the pool's records, its lists made from them; a name a test
// adds to a list after put names a record that is not there.
func (e *stEnv) put(p *stPool) {
	e.t.Helper()
	conf, cid, spId := p.conf, e.cid, p.conf.GetSpId()
	conf.TdNameList, conf.MigrNameList, conf.CloneNameList = nil, nil, nil
	conf.RepairNameList = nil
	for name, td := range p.tds {
		conf.TdNameList = append(conf.TdNameList, name)
		mustPut(e.t, e.cli, model.ThinDeviceKey(cid, spId, name), td)
	}
	for name, migr := range p.migrs {
		conf.MigrNameList = append(conf.MigrNameList, name)
		mustPut(e.t, e.cli, model.MigrationKey(cid, spId, name), migr)
	}
	for name, clone := range p.clones {
		conf.CloneNameList = append(conf.CloneNameList, name)
		mustPut(e.t, e.cli, model.CloneKey(cid, spId, name), clone)
	}
	for name, rep := range p.repairs {
		conf.RepairNameList = append(conf.RepairNameList, name)
		mustPut(e.t, e.cli, model.RepairKey(cid, spId, name), rep)
	}
	for id, cntlr := range p.cntlrs {
		mustPut(e.t, e.cli, model.CntlrKey(cid, spId, id), cntlr)
	}
	for id, slice := range p.slices {
		mustPut(e.t, e.cli, model.SliceKey(cid, spId, id), slice)
	}
	mustPut(e.t, e.cli, model.SpConfKey(cid, p.name), conf)
	mustPut(e.t, e.cli, model.SpNameKey(cid, spId),
		&pb.SpName{SpName: p.name})
	if !p.noRev {
		mustPut(e.t, e.cli, model.SpRevKey(0, cid, spId),
			&pb.SpRev{SpName: p.name, Revision: 1})
	}
}

// status reads one page, failing the test on an error.
func (e *stEnv) status(count uint32, token string) *pb.GetClusterStatusReply {
	e.t.Helper()
	reply, err := e.srv.GetClusterStatus(e.ctx, &pb.GetClusterStatusRequest{
		ClusterName: e.name, Count: count, PageToken: token,
	})
	if err != nil {
		e.t.Fatalf("GetClusterStatus: %v", err)
	}
	return reply
}

// stRowsOf is the rows of one pool, or the cluster rows for "".
func stRowsOf(reply *pb.GetClusterStatusReply, sp string) []*pb.StatusRow {
	var out []*pb.StatusRow
	for _, row := range reply.GetRowList() {
		if row.GetSpName() == sp {
			out = append(out, row)
		}
	}
	return out
}

// stKinds is the rows of one kind among rows.
func stKinds(rows []*pb.StatusRow, kind pb.StatusKind) []*pb.StatusRow {
	var out []*pb.StatusRow
	for _, row := range rows {
		if row.GetKind() == kind {
			out = append(out, row)
		}
	}
	return out
}

// stOne is the one row of a kind among rows, failing the test unless there
// is exactly one, and that row's text holds every fragment.
func stOne(
	t *testing.T, rows []*pb.StatusRow, kind pb.StatusKind,
	label string, fragments ...string,
) *pb.StatusRow {
	t.Helper()
	got := stKinds(rows, kind)
	if len(got) != 1 {
		t.Fatalf("%s: %d rows of kind %v, want 1: %v",
			label, len(got), kind, rows)
	}
	for _, fragment := range fragments {
		if !strings.Contains(got[0].GetText(), fragment) {
			t.Errorf("%s: text %q holds no %q",
				label, got[0].GetText(), fragment)
		}
	}
	return got[0]
}

// stWantNone fails the test when rows holds any row.
func stWantNone(t *testing.T, rows []*pb.StatusRow, label string) {
	t.Helper()
	if len(rows) != 0 {
		t.Errorf("%s: %d rows, want none: %v", label, len(rows), rows)
	}
}

// stWantStatus checks a row's report status.
func stWantStatus(t *testing.T, row *pb.StatusRow, want pb.ResStatus) {
	t.Helper()
	if row.Status == nil || row.GetStatus() != want {
		t.Errorf("row %q: status %v (set %v), want %v",
			row.GetObject(), row.GetStatus(), row.Status != nil, want)
	}
}

// stWantAge checks a row's age against want: an epoch is whole seconds, so
// a planted one reads up to a second older, and the read itself takes time.
func stWantAge(t *testing.T, row *pb.StatusRow, want time.Duration) {
	t.Helper()
	if row.GetAge() == nil {
		t.Errorf("row %q: no age, want %v", row.GetObject(), want)
		return
	}
	got := row.GetAge().AsDuration()
	if got < want-time.Second || got > want+2*time.Second {
		t.Errorf("row %q: age %v, want %v", row.GetObject(), got, want)
	}
}

// stFreshWorkers leaves one fresh registration of each role, so a read
// lists no worker row.
func stFreshWorkers(t *testing.T, s *Server) {
	t.Helper()
	hwkClearRegistry(t, s)
	now := uint64(time.Now().Unix())
	for _, role := range []string{
		common.WorkerRoleDn, common.WorkerRoleCn, common.WorkerRoleSp,
	} {
		mustPut(t, s.cli, model.WorkerRegKey(role, "fresh"),
			&pb.WorkerReg{Epoch: now})
	}
}

// stDns is four disk node addresses of one test.
func stDns(e *stEnv) []string {
	var dns []string
	for idx := 0; idx < 4; idx++ {
		addr := fmt.Sprintf("dn-%s-%d:9000", e.name, idx)
		e.addDn(addr, 64)
		dns = append(dns, addr)
	}
	return dns
}

// stOkRow is a row that reads OK.
func stOkRow() *pb.ResInfo {
	return &pb.ResInfo{Status: pb.ResStatus_RES_STATUS_OK}
}

// stStore is a store's typed reading: totalData clusters of data, free of
// them free, usedPages of totalPages metadata pages in use.
func stStore(totalData, free, usedPages, totalPages uint64) *pb.StoreInfo {
	return &pb.StoreInfo{
		ClusterSize:       common.DefaultStoreClusterSize,
		TotalDataClusters: totalData,
		FreeClusters:      free,
		UsedMdPages:       usedPages,
		TotalMdPages:      totalPages,
	}
}

// stMirror is a running mirror at term 1 whose slots hold legs healthy, in
// order.
func stMirror(legs ...uint64) *pb.MirrorInfo {
	mirror := &pb.MirrorInfo{
		State: pb.MirrorState_MIRROR_STATE_RUNNING,
		Term:  1,
	}
	for idx, legId := range legs {
		mirror.SlotList = append(mirror.SlotList, &pb.MirrorInfo_Slot{
			Slot:  uint32(idx),
			LegId: legId,
			State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY,
		})
	}
	return mirror
}

// stHealthyInfo is the report of newPool's pool when all is well: its store
// with room, every leg and mirror OK, both mirrors whole.
func stHealthyInfo() *pb.CntlrInfo {
	return &pb.CntlrInfo{
		SliceIdToStore: map[uint64]*pb.ResInfo{stSlice: stOkRow()},
		SliceIdToStoreInfo: map[uint64]*pb.StoreInfo{
			stSlice: stStore(1000, 990, 12, 4096),
		},
		LegIdToLeg: map[uint64]*pb.ResInfo{
			4: stOkRow(), 6: stOkRow(), stLeg: stOkRow(), stLeg2: stOkRow(),
		},
		GrpIdToMirror: map[uint64]*pb.ResInfo{
			stMetaGrp: stOkRow(), stDataGrp: stOkRow(),
		},
		GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
			stMetaGrp: stMirror(4, 6), stDataGrp: stMirror(stLeg, stLeg2),
		},
	}
}

// stAnswer is the answer time of fakeAgentStamp.
func stAnswer() time.Time {
	return fakeAgentStamp().GetAnswerTime().AsTime()
}

// TestStatusHealthyPoolListsNothing pins the read of a healthy cluster: no
// row at all, the pool counted, the page the last one.
func TestStatusHealthyPoolListsNothing(t *testing.T) {
	env := newStEnv(t)
	stFreshWorkers(t, env.srv)
	cn, fake := env.addCn("cn")
	fake.setInfo(nil, nil, nil, stHealthyInfo())
	env.put(env.newPool("p0", cn, stDns(env)))
	reply := env.status(0, "")
	stWantNone(t, reply.GetRowList(), "a healthy cluster")
	if reply.GetSpCnt() != 1 || reply.GetPageToken() != "" ||
		reply.GetClusterName() != env.name || reply.GetReadTime() == nil {
		t.Errorf("reply %v: want one pool read, no token, the cluster's "+
			"name and the read time", reply)
	}
	if got := fake.callCount("GetCntlrInfo"); got != 1 {
		t.Errorf("GetCntlrInfo called %d times, want 1", got)
	}
	req := fake.cntlrInfoReqList()
	if len(req) == 1 && (req[0].GetCntlrPointer().GetCntlrId() != stCntlr ||
		req[0].GetReadIoStats()) {
		t.Errorf("GetCntlrInfo request %v: want cntlr %d, no counters",
			req[0], stCntlr)
	}
}

// TestStatusErrorRow pins an ERROR row of the primary's report: its status,
// reason and details, its age by the node's clock and the slice it names.
func TestStatusErrorRow(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	epoch := stAnswer().Add(-90 * time.Second)
	fake.setInfo(nil, nil, nil, &pb.CntlrInfo{
		SliceIdToStore: map[uint64]*pb.ResInfo{stSlice: {
			Status:  pb.ResStatus_RES_STATUS_ERROR,
			Reason:  pb.ResReason_RES_REASON_STORE_LOAD_FAILED,
			Details: "the store's load fails: bad superblock",
			Epoch:   uint64(epoch.Unix()),
		}},
	})
	env.put(env.newPool("p0", cn, stDns(env)))
	rows := stRowsOf(env.status(0, ""), "p0")
	row := stOne(t, rows, pb.StatusKind_STATUS_KIND_ROW, "a store load",
		"bad superblock")
	stWantStatus(t, row, pb.ResStatus_RES_STATUS_ERROR)
	if row.GetReason() != pb.ResReason_RES_REASON_STORE_LOAD_FAILED ||
		row.GetSliceId() != stSlice ||
		row.GetObject() != fmt.Sprintf("slice %d store", stSlice) {
		t.Errorf("row %v: want reason STORE_LOAD_FAILED and slice %d's "+
			"store", row, stSlice)
	}
	stWantAge(t, row, 90*time.Second)
}

// TestStatusHealthEpochs pins the health epochs: a cntlr's, a leg's merged
// with its side's in one row, and on the cluster rows a disk node's and a
// controller node's, each aged by the gateway's clock.
func TestStatusHealthEpochs(t *testing.T) {
	env := newStEnv(t)
	stFreshWorkers(t, env.srv)
	cn, _ := env.addCn("cn")
	dns := stDns(env)
	now := time.Now()
	ago := func(d time.Duration) uint64 { return uint64(now.Add(-d).Unix()) }
	pool := env.newPool("p0", cn, dns)
	pool.cntlrs[stCntlr].ErrEpoch = ago(30 * time.Second)
	leg := pool.slices[stSlice].DataGrpList[0].LegList[0]
	leg.ErrEpoch = ago(40 * time.Second)
	leg.SideList[0].ErrEpoch = ago(50 * time.Second)
	env.put(pool)
	dn := env.addDn("dn-sick:9000", 64)
	dn.ErrEpoch = ago(70 * time.Second)
	mustPut(t, env.cli, model.DnConfKey(env.cid, "dn-sick:9000"), dn)
	cnRec := env.putCn("cn-sick:9000", 64)
	cnRec.ErrEpoch = ago(80 * time.Second)
	mustPut(t, env.cli, model.CnConfKey(env.cid, "cn-sick:9000"), cnRec)

	reply := env.status(0, "")
	rows := stKinds(stRowsOf(reply, "p0"), pb.StatusKind_STATUS_KIND_HEALTH)
	if len(rows) != 2 {
		t.Fatalf("%d health rows of the pool, want 2: %v", len(rows), rows)
	}
	byId := map[string]*pb.StatusRow{}
	for _, row := range rows {
		switch {
		case row.GetCntlrId() == stCntlr:
			byId["cntlr"] = row
		case row.GetLegId() == stLeg:
			byId["leg"] = row
		}
	}
	for name, want := range map[string]time.Duration{
		"cntlr": 30 * time.Second, "leg": 50 * time.Second,
	} {
		if byId[name] == nil {
			t.Errorf("no health row of the %s: %v", name, rows)
			continue
		}
		stWantAge(t, byId[name], want)
	}
	if leg := byId["leg"]; leg != nil &&
		(leg.GetSideId() != stSide || leg.GetAddrPort() != dns[2]) {
		t.Errorf("the leg's row %v: want its side %d on %s",
			leg, stSide, dns[2])
	}
	nodes := stKinds(stRowsOf(reply, ""), pb.StatusKind_STATUS_KIND_HEALTH)
	if len(nodes) != 2 {
		t.Fatalf("%d health rows of the nodes, want 2: %v", len(nodes), nodes)
	}
	for _, row := range nodes {
		switch row.GetAddrPort() {
		case "dn-sick:9000":
			stWantAge(t, row, 70*time.Second)
		case "cn-sick:9000":
			stWantAge(t, row, 80*time.Second)
		default:
			t.Errorf("a health row of %q", row.GetAddrPort())
		}
	}
}

// TestStatusPrimaryUnreachable pins an agent that does not answer: one
// UNKNOWN row and the next pool still read; and two pools whose primaries
// share a node that hangs cost one call and one budget, not two.
func TestStatusPrimaryUnreachable(t *testing.T) {
	saved := statusAgentBudget
	statusAgentBudget = 300 * time.Millisecond
	t.Cleanup(func() { statusAgentBudget = saved })

	env := newStEnv(t)
	dns := stDns(env)
	gone := fakeAddrPort(t, "gone")
	env.putCn(gone, 1<<20)
	env.put(env.newPool("p0", gone, dns))
	cn, _ := env.addCn("cn")
	env.put(env.newPool("p1", cn, dns))
	reply := env.status(0, "")
	row := stOne(t, stRowsOf(reply, "p0"), pb.StatusKind_STATUS_KIND_REPORT,
		"no listener", "did not answer")
	stWantStatus(t, row, pb.ResStatus_RES_STATUS_UNKNOWN)
	if row.GetCntlrId() != stCntlr || row.GetAddrPort() != gone {
		t.Errorf("row %v: want cntlr %d at %s", row, stCntlr, gone)
	}
	stWantNone(t, stRowsOf(reply, "p1"), "the pool behind it")
	if reply.GetSpCnt() != 2 {
		t.Errorf("sp_cnt %d, want 2", reply.GetSpCnt())
	}

	env2 := newStEnv(t)
	dns2 := stDns(env2)
	hang, fake := env2.addCn("hang")
	release := fake.setBlock()
	defer release()
	env2.put(env2.newPool("q0", hang, dns2))
	env2.put(env2.newPool("q1", hang, dns2))
	start := time.Now()
	reply = env2.status(0, "")
	took := time.Since(start)
	for _, sp := range []string{"q0", "q1"} {
		stOne(t, stRowsOf(reply, sp), pb.StatusKind_STATUS_KIND_REPORT, sp)
	}
	if got := fake.callCount("GetCntlrInfo"); got != 1 {
		t.Errorf("GetCntlrInfo called %d times on the hanging node, want 1",
			got)
	}
	if took > statusAgentBudget+time.Second {
		t.Errorf("the read took %v, want about one budget (%v)",
			took, statusAgentBudget)
	}
}

// TestStatusReportRows pins the answers that give the read no state to
// judge by: an observation older than the worker accepts, an agent that
// holds no observation of the cntlr yet, one that holds no state of it, one
// that is starting, and a pool with no primary; and that the rows of an old
// observation are still listed.
func TestStatusReportRows(t *testing.T) {
	interval := time.Duration(
		common.DefaultHealthCheckInterval*common.ObsMaxAgeIntervals) *
		time.Second
	for _, tc := range []struct {
		label    string
		shape    func(fake *fakeAgent, pool *stPool)
		fragment string
	}{
		{"an old observation", func(fake *fakeAgent, _ *stPool) {
			stamp := fakeAgentStamp()
			stamp.ObsTime = timestamppb.New(
				stamp.GetAnswerTime().AsTime().Add(-interval - time.Minute))
			fake.setStamp(stamp)
			fake.setInfo(nil, nil, nil, &pb.CntlrInfo{
				SliceIdToStore: map[uint64]*pb.ResInfo{stSlice: {
					Status: pb.ResStatus_RES_STATUS_ERROR, Details: "boom",
				}},
			})
		}, "does not end"},
		{"no observation yet", func(fake *fakeAgent, _ *stPool) {
			fake.setStamp(fakeAgentNoObsStamp())
		}, "no observation"},
		{"an unknown cntlr", func(fake *fakeAgent, _ *stPool) {
			fake.setCntlrReply(&pb.AgentReply{
				Code: common.ReplyCodeUnknownObject})
		}, "holds no state"},
		{"a starting agent", func(fake *fakeAgent, _ *stPool) {
			fake.setCntlrReply(&pb.AgentReply{Code: common.ReplyCodeStarting})
		}, "starting"},
		{"no primary", func(_ *fakeAgent, pool *stPool) {
			pool.cntlrs[stCntlr].Primary = false
		}, "no cntlr of the pool is primary"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			tc.shape(fake, pool)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			row := stOne(t, rows, pb.StatusKind_STATUS_KIND_REPORT, tc.label,
				tc.fragment)
			stWantStatus(t, row, pb.ResStatus_RES_STATUS_UNKNOWN)
			if tc.label == "an old observation" {
				if !strings.Contains(row.GetText(), "health line") {
					t.Errorf("text %q points to no health line",
						row.GetText())
				}
				stWantAge(t, row, interval+time.Minute)
				stOne(t, rows, pb.StatusKind_STATUS_KIND_ROW,
					"the old observation's row", "boom")
			}
		})
	}
}

// TestStatusLostRecord pins the lost records: a key a pool's list names
// and etcd does not hold, a pool whose revision key is absent, and on the
// cluster rows a node whose revision key is absent; the pool's other rows
// are still read.
func TestStatusLostRecord(t *testing.T) {
	env := newStEnv(t)
	stFreshWorkers(t, env.srv)
	cn, _ := env.addCn("cn")
	dns := stDns(env)
	pool := env.newPool("p0", cn, dns)
	pool.cntlrs[stCntlr].ErrEpoch = uint64(time.Now().Unix())
	env.put(pool)
	conf := proto.Clone(pool.conf).(*pb.SpConf)
	conf.TdNameList = append(conf.TdNameList, "vol-gone")
	mustPut(t, env.cli, model.SpConfKey(env.cid, "p0"), conf)
	norev := env.newPool("p1", cn, dns)
	norev.noRev = true
	env.put(norev)
	dn := &pb.DnConf{}
	if _, err := env.cli.Get(env.ctx, model.DnConfKey(env.cid, dns[0]),
		dn); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := env.cli.Delete(env.ctx,
		model.DnRevKey(0, env.cid, dn.GetDnId())); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	reply := env.status(0, "")
	rows := stRowsOf(reply, "p0")
	row := stOne(t, rows, pb.StatusKind_STATUS_KIND_LOST_RECORD, "a listed td")
	if want := model.ThinDeviceKey(env.cid, pool.conf.GetSpId(),
		"vol-gone"); row.GetObject() != want {
		t.Errorf("object %q, want the key %q", row.GetObject(), want)
	}
	stOne(t, rows, pb.StatusKind_STATUS_KIND_HEALTH, "the pool's other rows")
	row = stOne(t, stRowsOf(reply, "p1"),
		pb.StatusKind_STATUS_KIND_LOST_RECORD, "a pool's revision key",
		"revision key")
	if want := model.SpRevKey(0, env.cid,
		norev.conf.GetSpId()); row.GetObject() != want {
		t.Errorf("object %q, want the key %q", row.GetObject(), want)
	}
	row = stOne(t, stRowsOf(reply, ""),
		pb.StatusKind_STATUS_KIND_LOST_RECORD, "a node's revision key",
		"revision key")
	if row.GetAddrPort() != dns[0] {
		t.Errorf("row %v: want the node %s", row, dns[0])
	}
}

// TestStatusRepairs pins the row of each open repair: a CREATED one the
// primary has not begun, one it has begun, one whose replace it refuses and
// one whose abort is asked; a STARTED one that fills and, each of an
// operator and of the worker, a STARTED one whose replace is whole and an
// ABORTED one, the text naming who acts: the operator's cancel or finish or
// the worker's next pass; the worker's own in a pool at a level that stops
// reactions, under a conf its pass refuses or with a record a list of the
// pool names missing, which the operator drives; a STARTED or ABORTED one,
// the worker's or the operator's, in a pool with no revision key, which
// waits for the key, since neither the worker's pass nor the gateway's
// cancel or finish acts without it; and a CREATED one whose verdict says
// started in a pool whose pass is refused, which the worker moves only once
// it drives the pool again.
func TestStatusRepairs(t *testing.T) {
	worker := common.WorkerRepName(1, stDataGrp, 7)
	started := pb.RepStage_REP_STAGE_STARTED
	aborted := pb.RepStage_REP_STAGE_ABORTED
	whole := &pb.CntlrInfo_RepairInfo{Started: true, Whole: true}
	for _, tc := range []struct {
		label     string
		name      string
		rep       *pb.Repair
		verdict   *pb.CntlrInfo_RepairInfo
		fragments []string
		// level and refused put the pool where the worker runs no
		// reaction, so the operator drives even the worker's repairs,
		// save under "norev", where nothing can: refused is "conf" for a
		// conf the pass refuses, "lost" for a thin device the pool's list
		// names and etcd does not hold, and "norev" for an absent
		// revision key.
		level   pb.SpLevel
		refused string
	}{
		{"not begun", "r1", &pb.Repair{RepId: 50}, nil,
			[]string{"created", "has not begun"}, 0, ""},
		{"begun", "r1", &pb.Repair{RepId: 50},
			&pb.CntlrInfo_RepairInfo{Started: true},
			[]string{"created", "moves it to started"}, 0, ""},
		{"refused", "r1", &pb.Repair{RepId: 50},
			&pb.CntlrInfo_RepairInfo{Refusal: "another identity"},
			[]string{"created", "refuses the replace: another identity"},
			0, ""},
		{"abort asked", "r1", &pb.Repair{RepId: 50, TryToAbort: true}, nil,
			[]string{"abort asked", "moves it to aborted"}, 0, ""},
		{"filling", "r1", &pb.Repair{RepId: 50, RepStage: started},
			&pb.CntlrInfo_RepairInfo{Started: true},
			[]string{"started", "fills"}, 0, ""},
		{"aborted", "r1", &pb.Repair{RepId: 50, RepStage: aborted}, nil,
			[]string{"aborted", "operator's repair cancel"}, 0, ""},
		{"whole", "r1", &pb.Repair{RepId: 50, RepStage: started}, whole,
			[]string{"replace whole", "operator's repair finish"}, 0, ""},
		{"the worker's aborted", worker,
			&pb.Repair{RepId: 50, RepStage: aborted}, nil,
			[]string{"aborted", "the worker cancels it"}, 0, ""},
		{"the worker's whole", worker,
			&pb.Repair{RepId: 50, RepStage: started}, whole,
			[]string{"replace whole", "the worker finishes it"}, 0, ""},
		{"the worker's aborted where reactions stop", worker,
			&pb.Repair{RepId: 50, RepStage: aborted}, nil,
			[]string{"operator's repair cancel"},
			pb.SpLevel_SP_LEVEL_NO_STORE, ""},
		{"the worker's whole under a refused conf", worker,
			&pb.Repair{RepId: 50, RepStage: started}, whole,
			[]string{"operator's repair finish"}, 0, "conf"},
		{"the worker's whole with a lost record", worker,
			&pb.Repair{RepId: 50, RepStage: started}, whole,
			[]string{"operator's repair finish"}, 0, "lost"},
		{"the worker's aborted with no revision key", worker,
			&pb.Repair{RepId: 50, RepStage: aborted}, nil,
			[]string{"aborted", "revision key is back",
				"neither the worker's pass nor a repair cancel or finish"},
			0, "norev"},
		{"an operator's started with no revision key", "r1",
			&pb.Repair{RepId: 50, RepStage: started}, whole,
			[]string{"started", "revision key is back"}, 0, "norev"},
		{"an operator's aborted with no revision key", "r1",
			&pb.Repair{RepId: 50, RepStage: aborted}, nil,
			[]string{"aborted", "revision key is back"}, 0, "norev"},
		{"the worker's started with no revision key", worker,
			&pb.Repair{RepId: 50, RepStage: started}, whole,
			[]string{"started", "revision key is back"}, 0, "norev"},
		{"a created one with a lost record", "r1", &pb.Repair{RepId: 50},
			&pb.CntlrInfo_RepairInfo{Started: true},
			[]string{"moves it to started", "drives the pool again"},
			0, "lost"},
		{"a created one's abort under a refused conf", "r1",
			&pb.Repair{RepId: 50, TryToAbort: true}, nil,
			[]string{"moves it to aborted", "drives the pool again"},
			0, "conf"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			dns := stDns(env)
			pool := env.newPool("p0", cn, dns)
			env.addDn("dn-new:9000", 64)
			tc.rep.GrpId, tc.rep.SliceId = stDataGrp, stSlice
			tc.rep.BadLegIdList = []uint64{stLeg}
			tc.rep.NewLegList = []*pb.Leg{stLegOf(60, 2, "dn-new:9000")}
			pool.repairs[tc.name] = tc.rep
			pool.conf.SpLevel = tc.level
			switch tc.refused {
			case "conf":
				pool.conf.BdevConf.StoreConf.LowWaterMarkPct = 0
			case "norev":
				pool.noRev = true
			}
			grp := pool.slices[stSlice].DataGrpList[0]
			grp.RepName = tc.name
			env.put(pool)
			if tc.refused == "lost" {
				pool.conf.TdNameList = append(pool.conf.TdNameList, "vol-gone")
				mustPut(t, env.cli, model.SpConfKey(env.cid, "p0"), pool.conf)
			}
			info := &pb.CntlrInfo{
				GrpIdToMirror: map[uint64]*pb.ResInfo{stDataGrp: stOkRow()},
			}
			if tc.verdict != nil {
				info.RepIdToRepairInfo = map[uint64]*pb.CntlrInfo_RepairInfo{
					50: tc.verdict,
				}
			}
			fake.setInfo(nil, nil, nil, info)
			rows := stRowsOf(env.status(0, ""), "p0")
			row := stOne(t, rows, pb.StatusKind_STATUS_KIND_REPAIR, tc.label,
				tc.fragments...)
			// Without the revision key the gateway refuses the operator's
			// cancel and finish too (checkSpToken): no row may name them.
			if tc.refused == "norev" &&
				strings.Contains(row.GetText(), "operator's repair") {
				t.Errorf("%s: text %q names an operator step the gateway "+
					"refuses", tc.label, row.GetText())
			}
			if row.GetObjName() != tc.name || row.GetGrpId() != stDataGrp {
				t.Errorf("row %v: want repair %s of group %d",
					row, tc.name, stDataGrp)
			}
		})
	}
}

// TestStatusGroups pins the group rows from the primary's typed mirror
// reading: a running mirror not whole, a scrub that found mismatching
// regions, a leg the mirror holds out with its failure's reason, a leg the
// lineage rule holds, naming its forced start and ConfirmLegWipe, the
// operator in charge and a forced-start mark; a mirror not whole whose
// lacking leg has a row of its own gives the leg's row alone.
func TestStatusGroups(t *testing.T) {
	for _, tc := range []struct {
		label     string
		shape     func(pool *stPool, info *pb.CntlrInfo)
		kind      pb.StatusKind
		fragments []string
	}{
		{"not whole", func(_ *stPool, info *pb.CntlrInfo) {
			info.GrpIdToMirrorInfo[stDataGrp] = stMirror(stLeg)
		}, pb.StatusKind_STATUS_KIND_GROUP,
			[]string{"not whole", fmt.Sprint([]uint64{stLeg})}},
		{"scrub mismatches", func(_ *stPool, info *pb.CntlrInfo) {
			info.GrpIdToMirrorInfo[stDataGrp].Scrub =
				&pb.MirrorInfo_Scrub{Mismatches: 3}
		}, pb.StatusKind_STATUS_KIND_GROUP,
			[]string{"3 mismatching regions"}},
		{"a leg held out", func(_ *stPool, info *pb.CntlrInfo) {
			slot := info.GrpIdToMirrorInfo[stDataGrp].SlotList[1]
			slot.State = pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
			slot.Failure = &pb.MirrorInfo_Failure{
				Reason: pb.LegFailReason_LEG_FAIL_REASON_WRITE_ERROR}
		}, pb.StatusKind_STATUS_KIND_GROUP,
			[]string{"the mirror holds it out", "WRITE_ERROR"}},
		{"a leg the lineage holds", func(_ *stPool, info *pb.CntlrInfo) {
			info.LegIdToLeg[stLeg2] = &pb.ResInfo{
				Status: pb.ResStatus_RES_STATUS_ERROR,
				Reason: pb.ResReason_RES_REASON_LINEAGE_HELD,
			}
			info.HeldLegList = []*pb.CntlrInfo_HeldLeg{{LegId: stLeg2,
				GrpId: stDataGrp, ForcedTerm: 4, ForcedGeneration: 2}}
			info.GrpIdToMirrorInfo[stDataGrp] = stMirror(stLeg)
		}, pb.StatusKind_STATUS_KIND_GROUP,
			[]string{"holds the leg out", "term 4, generation 2",
				"ConfirmLegWipe"}},
		{"operator in charge", func(pool *stPool, _ *pb.CntlrInfo) {
			pool.slices[stSlice].DataGrpList[0].OperatorInCharge = true
		}, pb.StatusKind_STATUS_KIND_GROUP, []string{"operator"}},
		{"forced start", func(pool *stPool, _ *pb.CntlrInfo) {
			pool.slices[stSlice].DataGrpList[0].ForcedStart =
				&pb.ForcedStart{LegId: stLeg, Revision: 3,
					ExtraLegIdList: []uint64{stLeg2}}
		}, pb.StatusKind_STATUS_KIND_GROUP,
			[]string{"forced start from legs [9 11] stands at term 3"}},
		{"not whole, the leg in error", func(_ *stPool, info *pb.CntlrInfo) {
			info.GrpIdToMirrorInfo[stDataGrp] = stMirror(stLeg)
			info.LegIdToLeg[stLeg2] = &pb.ResInfo{
				Status: pb.ResStatus_RES_STATUS_ERROR, Details: "io error",
			}
		}, pb.StatusKind_STATUS_KIND_ROW, []string{"io error"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			info := stHealthyInfo()
			tc.shape(pool, info)
			fake.setInfo(nil, nil, nil, info)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			row := stOne(t, rows, tc.kind, tc.label, tc.fragments...)
			if len(rows) != 1 {
				t.Errorf("%d rows, want the one: %v", len(rows), rows)
			}
			if row.GetGrpId() != stDataGrp {
				t.Errorf("row %v: want group %d", row, stDataGrp)
			}
		})
	}
}

// TestStatusLegHeldUnread pins the text of a leg the lineage rule holds
// with no record, its superblock unread (architecture.md, Known limits): the
// row says the superblock could not be read and names neither a forced start
// nor ConfirmLegWipe, which confirms only a named record.
func TestStatusLegHeldUnread(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	pool := env.newPool("p0", cn, stDns(env))
	info := stHealthyInfo()
	info.LegIdToLeg[stLeg2] = &pb.ResInfo{
		Status:  pb.ResStatus_RES_STATUS_ERROR,
		Reason:  pb.ResReason_RES_REASON_LINEAGE_HELD,
		Details: "no valid superblock slot",
	}
	info.HeldLegList = []*pb.CntlrInfo_HeldLeg{{LegId: stLeg2,
		GrpId: stDataGrp}}
	info.GrpIdToMirrorInfo[stDataGrp] = stMirror(stLeg)
	fake.setInfo(nil, nil, nil, info)
	env.put(pool)
	rows := stRowsOf(env.status(0, ""), "p0")
	row := stOne(t, rows, pb.StatusKind_STATUS_KIND_GROUP, "held unread",
		"holds the leg out", "could not be read", "no valid superblock slot")
	for _, not := range []string{"ConfirmLegWipe", "term 0", "forced start"} {
		if strings.Contains(row.GetText(), not) {
			t.Errorf("row %q names %q", row.GetText(), not)
		}
	}
}

// TestStatusForcedStartWithNoWorker pins the forced-start mark's text in a
// pool no worker drives, its revision key absent: the worker's clear is a
// step of its pass (dnv-worker.md AR13), so the text says the clear waits
// until a worker drives the pool again.
func TestStatusForcedStartWithNoWorker(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	pool := env.newPool("p0", cn, stDns(env))
	pool.slices[stSlice].DataGrpList[0].ForcedStart =
		&pb.ForcedStart{LegId: stLeg, Revision: 3}
	pool.noRev = true
	fake.setInfo(nil, nil, nil, stHealthyInfo())
	env.put(pool)
	rows := stRowsOf(env.status(0, ""), "p0")
	stOne(t, rows, pb.StatusKind_STATUS_KIND_GROUP, "a forced start",
		"forced start", "drives the pool again")
	stOne(t, rows, pb.StatusKind_STATUS_KIND_LOST_RECORD,
		"the absent revision key", "revision key",
		"no step the pool's other rows name runs")
}

// TestStatusForcedStartMarkTerms pins the forced-start mark's two texts
// against the pool's term, the primary's primary_revision: a mark behind it
// does not act and the next forced start of the pool carries it; a mark at
// it acts once its legs are attached and is cleared once the primary
// reports the start.
func TestStatusForcedStartMarkTerms(t *testing.T) {
	for _, tc := range []struct {
		label     string
		term      uint64
		fragments []string
		not       string
	}{
		{"behind the pool's term", 5, []string{
			"stands at term 3, behind the pool's term 5", "does not act",
			"the next forced start of a group of this pool carries it",
			"withdraw it"}, "clears it"},
		{"at the pool's term", 3, []string{
			"stands at term 3", "the primary acts on it once its legs are " +
				"attached", "the worker clears it once the primary reports " +
				"the start"}, "behind"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			pool.cntlrs[stCntlr].PrimaryRevision = tc.term
			pool.slices[stSlice].DataGrpList[0].ForcedStart =
				&pb.ForcedStart{LegId: stLeg, Revision: 3}
			fake.setInfo(nil, nil, nil, stHealthyInfo())
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			row := stOne(t, rows, pb.StatusKind_STATUS_KIND_GROUP, tc.label,
				tc.fragments...)
			if strings.Contains(row.GetText(), tc.not) {
				t.Errorf("row %q holds %q", row.GetText(), tc.not)
			}
		})
	}
}

// TestStatusBelowForcedTerm pins the group row of a mirror whose start waits
// for a leg of the group's last forced start (RES_REASON_BELOW_FORCED_TERM):
// one row of the group, the row's status and reason, the larger of the
// group's forced term and the primary's own, and what the operator may do.
func TestStatusBelowForcedTerm(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	pool := env.newPool("p0", cn, stDns(env))
	pool.slices[stSlice].DataGrpList[0].ForcedTerm = 7
	info := stHealthyInfo()
	info.GrpIdToMirror[stDataGrp] = &pb.ResInfo{
		Status:  pb.ResStatus_RES_STATUS_PENDING,
		Reason:  pb.ResReason_RES_REASON_BELOW_FORCED_TERM,
		Details: "start refused: the newest superblock is of term 6",
	}
	info.GrpIdToForcedTerm = map[uint64]uint64{stDataGrp: 9}
	delete(info.GrpIdToMirrorInfo, stDataGrp)
	fake.setInfo(nil, nil, nil, info)
	env.put(pool)
	rows := stRowsOf(env.status(0, ""), "p0")
	row := stOne(t, rows, pb.StatusKind_STATUS_KIND_GROUP, "below the term",
		"older than the group's last forced start (term 9)",
		"waits for a leg that start kept", "bring such a leg back",
		"force a start from the legs that are there")
	stWantStatus(t, row, pb.ResStatus_RES_STATUS_PENDING)
	if row.GetReason() != pb.ResReason_RES_REASON_BELOW_FORCED_TERM ||
		row.GetGrpId() != stDataGrp {
		t.Errorf("row %v: want the reason and group %d", row, stDataGrp)
	}
	if len(rows) != 1 {
		t.Errorf("%d rows, want the one: %v", len(rows), rows)
	}
}

// TestStatusFillStop pins the group row of a fill that stopped for want of
// a readable source (MirrorInfo.fill_stop): it names the leg being filled,
// the unreadable leg and the region while the filled leg, a leg of the
// group's list or the new leg of its repair or migration, waits on the
// stop: its slot out or failing with the failure fill_io, filling again
// with that failure or none, or for a new leg no slot but a removed one;
// it names no source leg when the report names none (0). It goes once that
// leg is healthy, and stays away when the leg is out, failing or filling
// for another failure (the mirror keeps the record for its instance, so a
// leg healed since and out again names it still), or is a leg of the list
// in no slot; it is never there for a leg the group no longer fills: one
// the report names 0 (the agent's id of a leg its request no longer
// holds), or one neither of its list nor of an open repair or migration.
func TestStatusFillStop(t *testing.T) {
	const repLeg = 60
	const (
		noOwner = iota
		repStarted
		repAborted
		migrCopying
	)
	none := pb.MirrorSlotState_MIRROR_SLOT_STATE_EMPTY
	out := pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
	failing := pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING
	filling := pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING
	removed := pb.MirrorSlotState_MIRROR_SLOT_STATE_REMOVED
	healthy := pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
	noFail := pb.LegFailReason_LEG_FAIL_REASON_NONE
	fillIO := pb.LegFailReason_LEG_FAIL_REASON_FILL_IO
	deadline := pb.LegFailReason_LEG_FAIL_REASON_DEADLINE
	stopped := func(legId uint64) []string {
		return []string{fmt.Sprintf("the fill of leg %d stopped at region 5",
			legId)}
	}
	for _, tc := range []struct {
		label  string
		target uint64
		source uint64
		// state and failure are the target's slot; none puts it in no
		// slot.
		state   pb.MirrorSlotState
		failure pb.LegFailReason
		// owner is the repair or migration whose new leg repLeg is.
		owner int
		want  []string
	}{
		{"the leg out with the failure fill_io", stLeg2, stLeg, out, fillIO,
			noOwner, []string{
				fmt.Sprintf("the fill of leg %d stopped at region 5", stLeg2),
				fmt.Sprintf("region 5: leg %d, the group's last healthy "+
					"leg, could not be read there", stLeg),
				"no second copy", "tries again with a growing wait",
			}},
		{"no source leg named", stLeg2, 0, out, fillIO, noOwner, []string{
			fmt.Sprintf("the fill of leg %d stopped at region 5: the "+
				"group's last healthy leg could not be read there", stLeg2),
		}},
		{"the leg failing with the failure fill_io", stLeg2, stLeg, failing,
			fillIO, noOwner, stopped(stLeg2)},
		{"the leg filling again after the wait", stLeg2, stLeg, filling,
			fillIO, noOwner, stopped(stLeg2)},
		{"the leg healthy again", stLeg2, stLeg, healthy, fillIO, noOwner,
			nil},
		{"the leg healed, then out with the failure deadline", stLeg2, stLeg,
			out, deadline, noOwner, nil},
		{"the leg healed, then failing with the failure deadline", stLeg2,
			stLeg, failing, deadline, noOwner, nil},
		{"the leg healed, then filling after the failure deadline", stLeg2,
			stLeg, filling, deadline, noOwner, nil},
		{"a leg of the list in no slot", stLeg2, stLeg, none, noFail,
			noOwner, nil},
		{"a started repair's new leg the replace dropped", repLeg, stLeg,
			none, noFail, repStarted, stopped(repLeg)},
		{"a started repair's new leg being dropped", repLeg, stLeg,
			removed, fillIO, repStarted, stopped(repLeg)},
		{"a started repair's new leg filling again", repLeg, stLeg, filling,
			noFail, repStarted, stopped(repLeg)},
		{"a started repair's new leg out with the failure deadline", repLeg,
			stLeg, out, deadline, repStarted, nil},
		{"a copying migration's new leg in no slot", repLeg, stLeg,
			none, noFail, migrCopying, stopped(repLeg)},
		{"a leg the request no longer names", 0, stLeg, none, noFail,
			noOwner, nil},
		{"an aborted repair's new leg", repLeg, stLeg, none, noFail,
			repAborted, nil},
		{"a leg the group does not fill", repLeg, stLeg, none, noFail,
			noOwner, nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			switch tc.owner {
			case repStarted, repAborted:
				stage := pb.RepStage_REP_STAGE_STARTED
				if tc.owner == repAborted {
					stage = pb.RepStage_REP_STAGE_ABORTED
				}
				env.addDn("dn-new:9000", 64)
				pool.repairs["r1"] = &pb.Repair{
					RepId: 50, RepStage: stage,
					GrpId: stDataGrp, SliceId: stSlice,
					BadLegIdList: []uint64{stLeg2},
					NewLegList:   []*pb.Leg{stLegOf(repLeg, 2, "dn-new:9000")},
				}
				pool.slices[stSlice].DataGrpList[0].RepName = "r1"
			case migrCopying:
				env.addDn("dn-new:9000", 64)
				pool.migrs["m1"] = &pb.Migration{
					MigrId: 71, SrcSideId: stSide + 2, DstSideId: repLeg + 1,
					NewLeg: stLegOf(repLeg, 2, "dn-new:9000"),
					State:  pb.MigrState_MIGR_STATE_COPYING,
				}
			}
			info := stHealthyInfo()
			mirror := info.GrpIdToMirrorInfo[stDataGrp]
			slot := &pb.MirrorInfo_Slot{Slot: 2, LegId: tc.target,
				State: tc.state}
			if tc.failure != noFail {
				slot.Failure = &pb.MirrorInfo_Failure{Reason: tc.failure}
			}
			switch {
			case tc.target == stLeg2 && tc.state == none:
				mirror.SlotList = mirror.SlotList[:1]
			case tc.target == stLeg2:
				slot.Slot = 1
				mirror.SlotList[1] = slot
			case tc.state != none:
				mirror.SlotList = append(mirror.SlotList, slot)
			}
			mirror.FillStop = &pb.MirrorInfo_FillStop{
				TargetLegId: tc.target, SourceLegId: tc.source, Region: 5,
				Count: 2,
			}
			fake.setInfo(nil, nil, nil, info)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			var found *pb.StatusRow
			for _, row := range stKinds(rows,
				pb.StatusKind_STATUS_KIND_GROUP) {
				if strings.Contains(row.GetText(), "fill of leg") {
					found = row
				}
			}
			if tc.want == nil {
				if found != nil {
					t.Fatalf("row %v, want no fill row", found)
				}
				return
			}
			if found == nil {
				t.Fatalf("no fill row among %v", rows)
			}
			for _, fragment := range tc.want {
				if !strings.Contains(found.GetText(), fragment) {
					t.Errorf("text %q holds no %q", found.GetText(),
						fragment)
				}
			}
			if strings.Contains(found.GetText(), "leg 0") {
				t.Errorf("text %q names leg 0", found.GetText())
			}
			if found.GetLegId() != tc.target ||
				found.GetGrpId() != stDataGrp {
				t.Errorf("row %v: want leg %d of group %d", found,
					tc.target, stDataGrp)
			}
		})
	}
}

// TestStatusWholeMigrationsOldLeg pins the leg row of the leg a WHOLE
// migration moved, whose health epoch the worker set when the mirror took
// it out: it says why the epoch is set and what ends it.
func TestStatusWholeMigrationsOldLeg(t *testing.T) {
	const newLeg, newSide = 72, 73
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	dns := stDns(env)
	env.addDn("dn-dst:9000", 64)
	pool := env.newPool("p0", cn, dns)
	pool.slices[stSlice].DataGrpList[0].LegList[1].ErrEpoch =
		uint64(time.Now().Unix()) - 60
	pool.migrs["m1"] = &pb.Migration{
		MigrId: 71, SrcSideId: stLeg2 + 1, DstSideId: newSide,
		NewLeg: &pb.Leg{LegId: newLeg, LegIdx: 2,
			SideList: []*pb.Side{{SideId: newSide,
				AddrPort: "dn-dst:9000"}}},
		State: pb.MigrState_MIGR_STATE_WHOLE,
	}
	info := stHealthyInfo()
	info.LegIdToLeg[newLeg] = stOkRow()
	info.GrpIdToMirrorInfo[stDataGrp] = stMirror(stLeg, newLeg)
	fake.setInfo(nil, nil, nil, info)
	env.put(pool)
	rows := stKinds(stRowsOf(env.status(0, ""), "p0"),
		pb.StatusKind_STATUS_KIND_HEALTH)
	row := stOne(t, rows, pb.StatusKind_STATUS_KIND_HEALTH, "the old leg",
		`it left the mirror when migration "m1" became whole`,
		"migr finish ends it", "once the leg is due for repair")
	if row.GetLegId() != stLeg2 {
		t.Errorf("row %v: want leg %d", row, stLeg2)
	}
}

// TestStatusMigration pins the migration rows: a WHOLE one, which waits for
// its finish, and in a pool with no revision key for the key, which the
// finish reads first; an ABORTED one, which waits for its delete; one whose
// cancel is asked; a COPYING one whose new leg the primary's mirror holds
// failing, and one whose group the primary reports no mirror of; and none
// for a copy that fills.
func TestStatusMigration(t *testing.T) {
	const newLeg, newSide = 72, 73
	for _, tc := range []struct {
		label string
		state pb.MigrState
		abort bool
		// slot is the new leg's slot state in the group's mirror; NONE
		// leaves the report with no mirror of the group.
		slot     pb.MirrorSlotState
		noRev    bool
		fragment string
	}{
		{"whole", pb.MigrState_MIGR_STATE_WHOLE, false,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY, false,
			"it waits for migr finish"},
		{"whole, no revision key", pb.MigrState_MIGR_STATE_WHOLE, false,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY, true,
			"revision key is back"},
		{"aborted", pb.MigrState_MIGR_STATE_ABORTED, true,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY, false,
			"the worker deletes it"},
		{"cancel asked", pb.MigrState_MIGR_STATE_COPYING, true,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING, false,
			"its cancel is asked"},
		{"failing", pb.MigrState_MIGR_STATE_COPYING, false,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING, false,
			"its copy fails: the mirror holds it failing"},
		{"no mirror", pb.MigrState_MIGR_STATE_COPYING, false,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_EMPTY, false,
			"reports no mirror of its group"},
		{"filling", pb.MigrState_MIGR_STATE_COPYING, false,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING, false, ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			dns := stDns(env)
			env.addDn("dn-dst:9000", 64)
			pool := env.newPool("p0", cn, dns)
			pool.migrs["m1"] = &pb.Migration{
				MigrId: 71, SrcSideId: stSide, DstSideId: newSide,
				NewLeg: &pb.Leg{LegId: newLeg, LegIdx: 2,
					SideList: []*pb.Side{{SideId: newSide,
						AddrPort: "dn-dst:9000"}}},
				State: tc.state, TryToAbort: tc.abort,
			}
			pool.noRev = tc.noRev
			info := stHealthyInfo()
			info.LegIdToLeg[newLeg] = stOkRow()
			if tc.slot == pb.MirrorSlotState_MIRROR_SLOT_STATE_EMPTY {
				delete(info.GrpIdToMirrorInfo, stDataGrp)
			} else {
				mirror := info.GrpIdToMirrorInfo[stDataGrp]
				mirror.SlotList = append(mirror.SlotList,
					&pb.MirrorInfo_Slot{Slot: 2, LegId: newLeg,
						State: tc.slot})
			}
			fake.setInfo(nil, nil, nil, info)
			env.put(pool)
			rows := stKinds(stRowsOf(env.status(0, ""), "p0"),
				pb.StatusKind_STATUS_KIND_MIGRATION)
			if tc.fragment == "" {
				stWantNone(t, rows, tc.label)
				return
			}
			row := stOne(t, rows, pb.StatusKind_STATUS_KIND_MIGRATION,
				tc.label, tc.fragment)
			if row.GetObjName() != "m1" || row.GetSideId() != newSide ||
				row.GetLegId() != newLeg || row.GetGrpId() != stDataGrp ||
				row.GetAddrPort() != "dn-dst:9000" {
				t.Errorf("row %v: want migration m1, new leg %d with side "+
					"%d on dn-dst, group %d", row, newLeg, newSide,
					stDataGrp)
			}
		})
	}
}

// TestStatusClone pins the clone rows: one that waits for its source, one
// whose copy serves while its source reads a fault, some address or every
// one with no live path, one
// being deleted, whose drain waits for a worker in a pool whose revision key
// is absent, and none for a copy that runs.
func TestStatusClone(t *testing.T) {
	for _, tc := range []struct {
		label    string
		deleting bool
		target   *pb.ResInfo
		fragment string
		// noRev leaves the pool's revision key absent, so no worker
		// runs for the pool, its clone drain included.
		noRev bool
		// copyOk gives the clone a copy that serves while its source has a
		// fault (CloneInfo.degraded).
		copyOk bool
	}{
		{"source", false, &pb.ResInfo{
			Status:  pb.ResStatus_RES_STATUS_MISSING,
			Reason:  pb.ResReason_RES_REASON_SOURCE_FAULT,
			Details: "source not connected",
		}, "it waits for its source: source not connected", false, false},
		{"an address down beside a copy that serves", false, &pb.ResInfo{
			Status:  pb.ResStatus_RES_STATUS_MISSING,
			Reason:  pb.ResReason_RES_REASON_SOURCE_FAULT,
			Details: "paths: live; no live path at 192.0.2.9:4420",
		}, "its copy serves, but its source has a fault: paths: live; " +
			"no live path at 192.0.2.9:4420", false, true},
		{"every address down beside a copy that serves", false, &pb.ResInfo{
			Status:  pb.ResStatus_RES_STATUS_MISSING,
			Reason:  pb.ResReason_RES_REASON_SOURCE_FAULT,
			Details: "paths: connecting; no live path at 192.0.2.9:4420",
		}, "its copy serves, but its source has a fault: paths: " +
			"connecting", false, true},
		{"deleting", true, stOkRow(), "deleted", false, false},
		{"deleting, no worker", true, stOkRow(),
			"once a worker drives the pool again", true, false},
		{"copying", false, stOkRow(), "", false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			pool.clones["c1"] = &pb.Clone{CloneId: 80, Deleting: tc.deleting}
			pool.noRev = tc.noRev
			info := &pb.CntlrInfo{
				CloneIdToSource: map[uint64]*pb.ResInfo{80: tc.target},
			}
			if tc.copyOk {
				info.CloneIdToCloneInfo = map[uint64]*pb.CntlrInfo_CloneInfo{
					80: {Hydrated: 3, Total: 8, Degraded: true}}
			}
			fake.setInfo(nil, nil, nil, info)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			if tc.fragment == "" {
				stWantNone(t, rows, tc.label)
				return
			}
			row := stOne(t, rows, pb.StatusKind_STATUS_KIND_CLONE, tc.label,
				tc.fragment)
			if row.GetObjName() != "c1" {
				t.Errorf("row %v: want clone c1", row)
			}
		})
	}
}

// TestStatusDeletingCloneRowsAreItsDrains pins that a clone being deleted
// gives its one CLONE row and none of the primary's rows of it, though its
// source row reads ERROR, since they are its teardown's, which the CLONE row
// stands for. Its text says what the drain waits for (dnv-worker.md CLD14):
// while the pool holds its volume and the primary's report does not show it
// detached, the primary's detach, with the source row's details when that
// row is not OK; once the report shows the detach, or once the volume is
// gone, the drain's work.
func TestStatusDeletingCloneRowsAreItsDrains(t *testing.T) {
	const waits = "being deleted: it waits for the primary to detach its " +
		"volume from the source"
	const drains = "being deleted: the worker's drain takes its records away"
	for _, tc := range []struct {
		label    string
		source   *pb.ResInfo
		detached bool
		noTd     bool
		text     string
	}{
		{"a source row in error", &pb.ResInfo{
			Status: pb.ResStatus_RES_STATUS_ERROR, Details: "teardown"},
			false, false, waits + ": teardown"},
		{"a source row that waits", &pb.ResInfo{
			Status:  pb.ResStatus_RES_STATUS_MISSING,
			Reason:  pb.ResReason_RES_REASON_SOURCE_FAULT,
			Details: "forced detach waits: lvol is degraded"},
			false, false, waits + ": forced detach waits: lvol is degraded"},
		{"a source row OK", stOkRow(), false, false, waits},
		{"detached", &pb.ResInfo{
			Status: pb.ResStatus_RES_STATUS_ERROR, Details: "teardown"},
			true, false, drains},
		{"its volume gone", &pb.ResInfo{
			Status: pb.ResStatus_RES_STATUS_ERROR, Details: "teardown"},
			false, true, drains},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			if !tc.noTd {
				pool.tds["dst"] = &pb.ThinDevice{TdId: 90, Size: 1 << 30}
			}
			pool.clones["c1"] = &pb.Clone{
				CloneId: 80, DstTdId: 90, Deleting: true,
			}
			info := stHealthyInfo()
			info.CloneIdToSource = map[uint64]*pb.ResInfo{80: tc.source}
			info.CloneIdToCloneInfo = map[uint64]*pb.CntlrInfo_CloneInfo{
				80: {Hydrated: 3, Total: 8, Detached: tc.detached}}
			fake.setInfo(nil, nil, nil, info)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			row := stOne(t, rows, pb.StatusKind_STATUS_KIND_CLONE,
				"the deleting clone", "being deleted")
			if row.GetText() != tc.text {
				t.Errorf("text %q, want %q", row.GetText(), tc.text)
			}
			if len(rows) != 1 {
				t.Errorf("%d rows, want the clone's: %v", len(rows), rows)
			}
		})
	}
}

// TestStatusRefusedCloneRow pins the row of a clone the primary does not
// start: its source row ERROR with RES_REASON_CLONE_REFUSED gives one CLONE
// row, its status and reason the source row's and its text `not started: `
// and the row's details, and no ROW of the source row besides it. The same
// text with no reason is a plain error row of the source.
func TestStatusRefusedCloneRow(t *testing.T) {
	const why = "destination holds data: slice 0: lvol dnv-1-2 holds 3 " +
		"clusters: the clone is not started"
	for _, tc := range []struct {
		label  string
		reason pb.ResReason
		kind   pb.StatusKind
	}{
		{"refused", pb.ResReason_RES_REASON_CLONE_REFUSED,
			pb.StatusKind_STATUS_KIND_CLONE},
		{"no reason", pb.ResReason_RES_REASON_NONE,
			pb.StatusKind_STATUS_KIND_ROW},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			pool.tds["dst"] = &pb.ThinDevice{TdId: 90, Size: 1 << 30}
			pool.clones["c1"] = &pb.Clone{CloneId: 80, DstTdId: 90}
			info := stHealthyInfo()
			info.CloneIdToSource = map[uint64]*pb.ResInfo{80: {
				Status: pb.ResStatus_RES_STATUS_ERROR, Reason: tc.reason,
				Details: why}}
			fake.setInfo(nil, nil, nil, info)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			var mine []*pb.StatusRow
			for _, row := range rows {
				if strings.Contains(row.GetObject(), "clone c1") {
					mine = append(mine, row)
				}
			}
			if len(mine) != 1 {
				t.Fatalf("%d rows of the clone, want one: %v", len(mine),
					rows)
			}
			row := mine[0]
			if row.GetKind() != tc.kind {
				t.Fatalf("row %v, want kind %v", row, tc.kind)
			}
			if tc.kind != pb.StatusKind_STATUS_KIND_CLONE {
				return
			}
			if row.GetText() != "not started: "+why ||
				row.GetReason() != pb.ResReason_RES_REASON_CLONE_REFUSED ||
				row.GetObjName() != "c1" {
				t.Errorf("row %v, want the refusal's text and reason", row)
			}
		})
	}
}

// TestStatusGrowRefused pins the grows the read lists as refused by AR6's
// checks (dnv-worker.md AR6), one refusal a case: a slice at its pool's
// max_data_groups, a controller node short of budget and no disk node with
// room; and the ones it does not list: a pending grow, a data grow the
// volumes do not need, a grow the disk nodes have room for and a store below
// its pool's mark. A snapshot volume counts twice in the need: a slice
// whose data two volumes' sizes cover lists the refusal again once one of
// them is the other's snapshot. A store with no free cluster, or whose
// metadata pages reach common.MdPagesWarnPct, gives a row of its own
// whatever its grow.
func TestStatusGrowRefused(t *testing.T) {
	bigTd := map[string]*pb.ThinDevice{"vol": {Size: 1 << 40}}
	// past is a store past any mark: one cluster in a hundred free.
	past := stStore(1<<20, 1<<20/100, 12, 4096)
	for _, tc := range []struct {
		label    string
		store    *pb.StoreInfo
		shape    func(env *stEnv, pool *stPool)
		roomy    bool
		kind     pb.StatusKind
		fragment string
	}{
		{"cn short", past,
			func(env *stEnv, pool *stPool) {
				pool.tds = bigTd
				env.putCn(pool.cntlrs[stCntlr].GetAddrPort(), 2)
			}, true, pb.StatusKind_STATUS_KIND_GROW, model.ReasonCnBudgetShort},
		{"no disk node", past,
			func(_ *stEnv, pool *stPool) { pool.tds = bigTd },
			false, pb.StatusKind_STATUS_KIND_GROW, "no candidate"},
		{"list full", past,
			func(_ *stEnv, pool *stPool) {
				pool.tds = bigTd
				slice := pool.slices[stSlice]
				max := int(pool.conf.GetBdevConf().GetStoreConf().
					GetMaxDataGroups())
				for len(slice.DataGrpList) < max {
					slice.DataGrpList = append(slice.DataGrpList,
						&pb.Group{GrpId: 1000 + uint64(len(slice.DataGrpList)),
							ExtCnt: 4, DataSize: stDataSize})
				}
			}, true, pb.StatusKind_STATUS_KIND_GROW, model.ReasonGrpListFull},
		{"covered", past, nil,
			false, pb.StatusKind_STATUS_KIND_NONE, ""},
		{"covered: two volumes of half the slice's data each", past,
			func(_ *stEnv, pool *stPool) {
				pool.tds = map[string]*pb.ThinDevice{
					"vol":   {TdId: 70, Size: stDataSize / 2},
					"other": {TdId: 71, Size: stDataSize / 2},
				}
			}, false, pb.StatusKind_STATUS_KIND_NONE, ""},
		{"a snapshot counts twice: not covered", past,
			func(_ *stEnv, pool *stPool) {
				pool.tds = map[string]*pb.ThinDevice{
					"vol": {TdId: 70, Size: stDataSize / 2},
					"snap": {TdId: 71, OriginTdId: 70,
						Size: stDataSize / 2},
				}
			}, false, pb.StatusKind_STATUS_KIND_GROW, "no candidate"},
		{"pending", stStore(10, 0, 12, 4096),
			func(_ *stEnv, pool *stPool) {
				pool.tds = bigTd
				slice := pool.slices[stSlice]
				slice.DataGrpList = append(slice.DataGrpList, &pb.Group{
					GrpId: 90, ExtCnt: 4, DataSize: stDataSize,
				})
			}, false, pb.StatusKind_STATUS_KIND_SPACE, "no free cluster"},
		{"room", past,
			func(_ *stEnv, pool *stPool) { pool.tds = bigTd },
			true, pb.StatusKind_STATUS_KIND_NONE, ""},
		{"below the mark", stStore(1<<20, 1<<19+1, 12, 4096),
			func(_ *stEnv, pool *stPool) { pool.tds = bigTd },
			false, pb.StatusKind_STATUS_KIND_NONE, ""},
		{"no free cluster", stStore(1000, 0, 12, 4096),
			nil, false, pb.StatusKind_STATUS_KIND_SPACE, "no free cluster"},
		{"metadata pages", stStore(1000, 500, 90, 100),
			nil, false, pb.StatusKind_STATUS_KIND_SPACE,
			"90 of 100 metadata pages used"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			var dns []string
			for idx := 0; idx < 4; idx++ {
				addr := fmt.Sprintf("dn-%d:9000", idx)
				env.addDn(addr, 1)
				dns = append(dns, addr)
			}
			if tc.roomy {
				env.addDn("dn-room-a:9000", 1000)
				env.addDn("dn-room-b:9000", 1000)
			}
			pool := env.newPool("p0", cn, dns)
			if tc.shape != nil {
				tc.shape(env, pool)
			}
			fake.setInfo(nil, nil, nil, &pb.CntlrInfo{
				SliceIdToStore: map[uint64]*pb.ResInfo{stSlice: stOkRow()},
				SliceIdToStoreInfo: map[uint64]*pb.StoreInfo{
					stSlice: tc.store},
			})
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			if tc.kind == pb.StatusKind_STATUS_KIND_NONE {
				stWantNone(t, rows, tc.label)
				return
			}
			row := stOne(t, rows, tc.kind, tc.label, tc.fragment)
			if row.GetSliceId() != stSlice {
				t.Errorf("row %v: want slice %d", row, stSlice)
			}
			if len(rows) != 1 {
				t.Errorf("%d rows, want the one: %v", len(rows), rows)
			}
		})
	}
}

// TestStatusWorkers pins the worker rows, by the gateway's clock: a role
// with no registration, and a registration not refreshed for twice the
// default vote interval; a fresh one gives none.
func TestStatusWorkers(t *testing.T) {
	env := newStEnv(t)
	hwkClearRegistry(t, env.srv)
	now := time.Now()
	mustPut(t, env.cli, model.WorkerRegKey(common.WorkerRoleDn, "old"),
		&pb.WorkerReg{Epoch: uint64(now.Add(-time.Minute).Unix())})
	mustPut(t, env.cli, model.WorkerRegKey(common.WorkerRoleCn, "new"),
		&pb.WorkerReg{Epoch: uint64(now.Unix())})
	rows := stKinds(stRowsOf(env.status(0, ""), ""),
		pb.StatusKind_STATUS_KIND_WORKER)
	if len(rows) != 2 {
		t.Fatalf("%d worker rows, want 2: %v", len(rows), rows)
	}
	for _, row := range rows {
		switch row.GetObjName() {
		case common.WorkerRoleSp:
			if !strings.Contains(row.GetText(), "no worker") ||
				row.GetAge() != nil {
				t.Errorf("the sp role's row %v", row)
			}
		case common.WorkerRoleDn:
			if !strings.Contains(row.GetText(), "old") {
				t.Errorf("the dn role's row %v names no seed", row)
			}
			stWantAge(t, row, time.Minute)
		default:
			t.Errorf("a row of role %q", row.GetObjName())
		}
	}
}

// TestStatusPaging pins the pages: pools in key order, the cluster rows on
// the first page alone, the token of a full page, and the refusals of a bad
// count or token before the cluster read, and of an unknown cluster.
func TestStatusPaging(t *testing.T) {
	env := newStEnv(t)
	hwkClearRegistry(t, env.srv)
	cn, _ := env.addCn("cn")
	dns := stDns(env)
	for _, name := range []string{"pa", "pb", "pc"} {
		pool := env.newPool(name, cn, dns)
		pool.conf.SpLevel = pb.SpLevel_SP_LEVEL_READONLY
		env.put(pool)
	}
	first := env.status(2, "")
	if first.GetSpCnt() != 2 || first.GetPageToken() == "" {
		t.Fatalf("page 1: sp_cnt %d token %q, want 2 and a token",
			first.GetSpCnt(), first.GetPageToken())
	}
	if len(stRowsOf(first, "")) == 0 {
		t.Errorf("page 1 holds no cluster row")
	}
	for _, sp := range []string{"pa", "pb"} {
		stOne(t, stRowsOf(first, sp), pb.StatusKind_STATUS_KIND_POOL, sp,
			"SP_LEVEL_READONLY")
	}
	second := env.status(2, first.GetPageToken())
	if second.GetSpCnt() != 1 || second.GetPageToken() != "" {
		t.Errorf("page 2: sp_cnt %d token %q, want 1 and none",
			second.GetSpCnt(), second.GetPageToken())
	}
	if rows := stRowsOf(second, ""); len(rows) != 0 {
		t.Errorf("page 2 holds cluster rows: %v", rows)
	}
	stOne(t, stRowsOf(second, "pc"), pb.StatusKind_STATUS_KIND_POOL, "pc")

	for _, tc := range []struct {
		label string
		req   *pb.GetClusterStatusRequest
		want  codes.Code
	}{
		{"count", &pb.GetClusterStatusRequest{ClusterName: "nope",
			Count: common.MaxListCnt + 1}, codes.InvalidArgument},
		{"token", &pb.GetClusterStatusRequest{ClusterName: "nope",
			PageToken: "!!"}, codes.InvalidArgument},
		{"cluster", &pb.GetClusterStatusRequest{ClusterName: "nope"},
			codes.NotFound},
	} {
		_, err := env.srv.GetClusterStatus(env.ctx, tc.req)
		wantCode(t, err, tc.want, tc.label)
	}
}

// TestStatusRowCap pins the cap of a pool's rows: the first
// MaxStatusRowPerSp rows by rank, and one row more that counts the rest; a
// leg's row ranks before a group's, so a fault of one node is not hidden
// by the groups it touches.
func TestStatusRowCap(t *testing.T) {
	env := newStEnv(t)
	cn, _ := env.addCn("cn")
	dns := stDns(env)
	pool := env.newPool("p0", cn, dns)
	slice := pool.slices[stSlice]
	now := uint64(time.Now().Unix())
	const grpCnt = 20
	for idx := uint64(0); idx < grpCnt; idx++ {
		base := 200 + 10*idx
		leg := stLegOf(base+1, 0, dns[0])
		leg.ErrEpoch = now
		slice.DataGrpList = append(slice.DataGrpList, &pb.Group{
			GrpId: base, ExtCnt: 4, DataSize: stDataSize,
			OperatorInCharge: true,
			LegList:          []*pb.Leg{leg, stLegOf(base+3, 1, dns[1])},
		})
	}
	env.put(pool)
	rows := stRowsOf(env.status(0, ""), "p0")
	if len(rows) != common.MaxStatusRowPerSp+1 {
		t.Fatalf("%d rows, want %d and one more", len(rows),
			common.MaxStatusRowPerSp)
	}
	for idx, row := range rows[:grpCnt] {
		if row.GetKind() != pb.StatusKind_STATUS_KIND_HEALTH ||
			row.GetLegId() == 0 {
			t.Errorf("row %d %v: want a leg's health row first", idx, row)
		}
	}
	more := rows[len(rows)-1]
	left := 2*grpCnt - common.MaxStatusRowPerSp
	if more.GetKind() != pb.StatusKind_STATUS_KIND_MORE ||
		!strings.Contains(more.GetText(), fmt.Sprint(left)) {
		t.Errorf("the last row %v: want one that counts %d more", more, left)
	}
}

// TestStatusTextCap pins the cut of a row's text to the row text cap
// (architecture.md, Live-state reporting), keeping its head and its end.
func TestStatusTextCap(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	long := "head " + strings.Repeat("x", 2*common.AgentTextMax) + " tail"
	fake.setInfo(nil, nil, nil, &pb.CntlrInfo{
		GrpIdToMirror: map[uint64]*pb.ResInfo{stDataGrp: {
			Status: pb.ResStatus_RES_STATUS_ERROR, Details: long,
		}},
	})
	env.put(env.newPool("p0", cn, stDns(env)))
	row := stOne(t, stRowsOf(env.status(0, ""), "p0"),
		pb.StatusKind_STATUS_KIND_ROW, "a long text", "head ", " tail",
		common.TextCutMark)
	if len(row.GetText()) > common.AgentTextMax {
		t.Errorf("text of %d bytes, want at most %d",
			len(row.GetText()), common.AgentTextMax)
	}
}

// TestStatusTraceId pins that the read's agent calls carry the request's
// trace id (grpc.md T3).
func TestStatusTraceId(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	env.put(env.newPool("p0", cn, stDns(env)))
	env.ctx = common.WithTraceId(context.Background(), "st-trace")
	env.status(0, "")
	ids := fake.traceIdList()
	if len(ids) != 1 || ids[0] != "st-trace" {
		t.Errorf("the agent saw trace ids %v, want [st-trace]", ids)
	}
}

// TestStatusPoolRows pins the rows of the pool as a whole, from etcd alone:
// a disabled primary, and none of its cntlrs enabled; a level above
// read-write; and a pool being deleted, which gets that row alone and no
// agent call.
func TestStatusPoolRows(t *testing.T) {
	for _, tc := range []struct {
		label     string
		shape     func(env *stEnv, pool *stPool)
		kind      pb.StatusKind
		fragments []string
		calls     int
	}{
		{"disabled primary", func(env *stEnv, pool *stPool) {
			pool.cntlrs[stCntlr].Disabled = true
			env.putCn("cn-other:9000", 1<<20)
			pool.cntlrs[2] = &pb.Cntlr{AddrPort: "cn-other:9000"}
			pool.conf.CntlrIdList = append(pool.conf.CntlrIdList, 2)
		}, pb.StatusKind_STATUS_KIND_POOL, []string{"disabled"}, 1},
		{"no cntlr enabled", func(_ *stEnv, pool *stPool) {
			pool.cntlrs[stCntlr].Disabled = true
		}, pb.StatusKind_STATUS_KIND_POOL,
			[]string{"disabled", "no cntlr of the pool is enabled"}, 1},
		{"level", func(_ *stEnv, pool *stPool) {
			pool.conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_STORE
		}, pb.StatusKind_STATUS_KIND_POOL,
			[]string{"SP_LEVEL_NO_STORE", "reaction"}, 1},
		{"deleting", func(_ *stEnv, pool *stPool) {
			pool.conf.Deleting = true
			pool.cntlrs[stCntlr].ErrEpoch = uint64(time.Now().Unix())
		}, pb.StatusKind_STATUS_KIND_POOL, []string{"deleted"}, 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, fake := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			tc.shape(env, pool)
			env.put(pool)
			rows := stRowsOf(env.status(0, ""), "p0")
			stOne(t, rows, tc.kind, tc.label, tc.fragments...)
			if len(rows) != 1 {
				t.Errorf("%d rows, want the one: %v", len(rows), rows)
			}
			if got := fake.callCount("GetCntlrInfo"); got != tc.calls {
				t.Errorf("GetCntlrInfo called %d times, want %d",
					got, tc.calls)
			}
		})
	}
}

// TestStatusDisabledPrimaryAtNoReactionLevel pins the disabled primary's
// row at NO_STORE and below, where the worker runs no reaction
// (dnv-worker.md AR3): it says no failover follows until the level steps
// back, beside the level's own row; at NO_CLONE it does not, and with no
// cntlr enabled it says that instead, at every level, uncut.
func TestStatusDisabledPrimaryAtNoReactionLevel(t *testing.T) {
	for _, tc := range []struct {
		level   pb.SpLevel
		standby bool
		says    bool
	}{
		{pb.SpLevel_SP_LEVEL_NO_STORE, true, true},
		{pb.SpLevel_SP_LEVEL_NO_SIDE, true, true},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, true, false},
		{pb.SpLevel_SP_LEVEL_NO_STORE, false, false},
	} {
		label := tc.level.String()
		if !tc.standby {
			label += "/none enabled"
		}
		t.Run(label, func(t *testing.T) {
			env := newStEnv(t)
			cn, _ := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			pool.cntlrs[stCntlr].Disabled = true
			if tc.standby {
				env.putCn("cn-other:9000", 1<<20)
				pool.cntlrs[2] = &pb.Cntlr{AddrPort: "cn-other:9000"}
				pool.conf.CntlrIdList = append(pool.conf.CntlrIdList, 2)
			}
			pool.conf.SpLevel = tc.level
			env.put(pool)
			rows := stKinds(stRowsOf(env.status(0, ""), "p0"),
				pb.StatusKind_STATUS_KIND_POOL)
			var disabled []*pb.StatusRow
			for _, row := range rows {
				if strings.Contains(row.GetText(), "disabled") {
					disabled = append(disabled, row)
				}
			}
			if len(rows) != 2 || len(disabled) != 1 {
				t.Fatalf("%d pool rows, %d of a disabled primary, "+
					"want the level's and one: %v",
					len(rows), len(disabled), rows)
			}
			text := disabled[0].GetText()
			says := strings.Contains(text, "runs no reaction") &&
				strings.Contains(text, "until the level steps back")
			if says != tc.says {
				t.Errorf("text %q says the level stops the failover: %v, "+
					"want %v", text, says, tc.says)
			}
			none := strings.Contains(text, "no cntlr of the pool is enabled")
			if none == tc.standby {
				t.Errorf("text %q says no cntlr is enabled: %v, want %v",
					text, none, !tc.standby)
			}
			if strings.Contains(text, common.TextCutMark) {
				t.Errorf("text %q is cut", text)
			}
		})
	}
}

// TestStatusDeadlineCutsThePage pins the read under a client's deadline: it
// starts no pool once less than one agent budget and the reply's margin is
// left, answers the pools it read with the token after the last of them,
// and the next page starts at the pool it did not read.
func TestStatusDeadlineCutsThePage(t *testing.T) {
	savedBudget, savedFan, savedMargin :=
		statusAgentBudget, statusFanOut, statusReplyMargin
	statusAgentBudget = 200 * time.Millisecond
	statusFanOut = 1
	statusReplyMargin = 50 * time.Millisecond
	t.Cleanup(func() {
		statusAgentBudget, statusFanOut, statusReplyMargin =
			savedBudget, savedFan, savedMargin
	})
	env := newStEnv(t)
	dns := stDns(env)
	for _, name := range []string{"pa", "pb", "pc"} {
		cn, fake := env.addCn("cn-" + name)
		release := fake.setBlock()
		t.Cleanup(release)
		env.put(env.newPool(name, cn, dns))
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		600*time.Millisecond)
	defer cancel()
	reply, err := env.srv.GetClusterStatus(ctx, &pb.GetClusterStatusRequest{
		ClusterName: env.name,
	})
	if err != nil {
		t.Fatalf("GetClusterStatus: %v", err)
	}
	if reply.GetSpCnt() != 2 || reply.GetPageToken() == "" {
		t.Fatalf("sp_cnt %d token %q, want 2 pools and a token",
			reply.GetSpCnt(), reply.GetPageToken())
	}
	for _, sp := range []string{"pa", "pb"} {
		stOne(t, stRowsOf(reply, sp), pb.StatusKind_STATUS_KIND_REPORT, sp)
	}
	statusAgentBudget = 50 * time.Millisecond
	next := env.status(0, reply.GetPageToken())
	if next.GetSpCnt() != 1 || len(stRowsOf(next, "pc")) == 0 {
		t.Errorf("the next page %v: want pool pc alone", next)
	}
}

// TestStatusPoolNotRead pins a pool whose load fails, a record that does
// not decode: one UNKNOWN row for it, and the other pools read.
func TestStatusPoolNotRead(t *testing.T) {
	env := newStEnv(t)
	cn, _ := env.addCn("cn")
	dns := stDns(env)
	bad := env.newPool("pa", cn, dns)
	env.put(bad)
	// A string field holding bytes that are not UTF-8 fails proto3's decode.
	mustPut(t, env.cli,
		model.CntlrKey(env.cid, bad.conf.GetSpId(), stCntlr),
		&pb.CloneBitmap{Bitmap: []byte{0xff, 0xfe}})
	good := env.newPool("pb", cn, dns)
	good.conf.SpLevel = pb.SpLevel_SP_LEVEL_READONLY
	env.put(good)
	reply := env.status(0, "")
	row := stOne(t, stRowsOf(reply, "pa"), pb.StatusKind_STATUS_KIND_REPORT,
		"a record that does not decode", "not read")
	stWantStatus(t, row, pb.ResStatus_RES_STATUS_UNKNOWN)
	stOne(t, stRowsOf(reply, "pb"), pb.StatusKind_STATUS_KIND_POOL, "pb")
	if reply.GetSpCnt() != 2 {
		t.Errorf("sp_cnt %d, want 2", reply.GetSpCnt())
	}
}

// TestStatusWidestReplyFits pins that the widest page fits GrpcMaxMsgSize:
// MaxListCnt pools, each with MaxStatusRowPerSp rows and the row that
// counts the rest, and the cluster rows of a cluster at the node ceilings,
// a lost revision key and a health epoch on every node, and MaxListCnt
// worker rows of each role, registrations that read gone; every row at once
// with the widest object the read composes, a text at the row text cap, the
// widest name in every name field and every id at its widest. No count
// bounds the registry's keys, so the worker rows are sized here, not
// bounded: every observer deletes a registration it commits dead
// (dnv-worker.md VW6), so the gone keys a read meets are those no live
// worker has committed dead yet, of workers that died within about one
// dead threshold and grace window or of a role with no live worker, and
// MaxListCnt per role is far more than a deployment runs. A worker row,
// with no id, is narrower than the row used for every row here.
func TestStatusWidestReplyFits(t *testing.T) {
	const maxId = ^uint64(0)
	name := strings.Repeat("n", common.MaxStrSize)
	addr := strings.Repeat("a", common.MaxStrSize)
	nqn := strings.Repeat("q", common.MaxNqnLength)
	sides := fmt.Sprintf("%d on dn %s, side %d on dn %s",
		maxId, addr, maxId, addr)
	var object string
	for _, candidate := range []string{
		model.SubsystemKey(maxId, maxId, nqn),
		fmt.Sprintf("namespace %d of %s", uint32(1<<32-1), nqn),
		fmt.Sprintf("leg %d (new leg of repair %s, group %d; side %s)",
			maxId, name, maxId, sides),
		fmt.Sprintf("leg %d (new leg of migration %s, group %d; side %s)",
			maxId, name, maxId, sides),
		fmt.Sprintf("migration %s (group %d, side %d to new leg %d)",
			name, maxId, maxId, maxId),
		fmt.Sprintf("repair %s (group %d, slice %d)", name, maxId, maxId),
		cntlrObject(maxId, &pb.Cntlr{AddrPort: addr}),
	} {
		if len(candidate) > len(object) {
			object = candidate
		}
	}
	errStatus := pb.ResStatus_RES_STATUS_ERROR
	row := &pb.StatusRow{
		SpName:   name,
		Kind:     pb.StatusKind_STATUS_KIND_MORE,
		Object:   object,
		Status:   &errStatus,
		Reason:   pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED,
		Text:     strings.Repeat("t", common.AgentTextMax),
		Age:      durationpb.New(time.Duration(1<<63 - 1)),
		CntlrId:  maxId,
		SliceId:  maxId,
		GrpId:    maxId,
		LegId:    maxId,
		SideId:   maxId,
		ObjName:  nqn,
		AddrPort: addr,
	}
	reply := &pb.GetClusterStatusReply{
		ClusterName: name,
		PageToken:   encodePageToken(model.SpConfKey(maxId, name)),
		SpCnt:       common.MaxListCnt,
		ReadTime:    timestamppb.Now(),
	}
	rowCnt := common.MaxListCnt*(common.MaxStatusRowPerSp+1) +
		2*(common.MaxDnCntPerCluster+common.MaxCnCntPerCluster) +
		len(listedWorkerRoles)*common.MaxListCnt
	for idx := 0; idx < rowCnt; idx++ {
		reply.RowList = append(reply.RowList, row)
	}
	size := proto.Size(reply)
	t.Logf("the widest status page is %d bytes, %.1f%% of GrpcMaxMsgSize",
		size, 100*float64(size)/float64(common.GrpcMaxMsgSize))
	if size > common.GrpcMaxMsgSize {
		t.Errorf("the widest status page is %d bytes, over GrpcMaxMsgSize %d",
			size, common.GrpcMaxMsgSize)
	}
}

// TestStatusInvalidConf pins a pool whose stored bdev_conf the readers
// refuse: one POOL row that names the refusal, and no grow judged from that
// conf, though the pool's store reads past any mark and no disk node has
// room.
func TestStatusInvalidConf(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	var dns []string
	for idx := 0; idx < 4; idx++ {
		addr := fmt.Sprintf("dn-%d:9000", idx)
		env.addDn(addr, 1)
		dns = append(dns, addr)
	}
	pool := env.newPool("p0", cn, dns)
	pool.conf.BdevConf.StoreConf.LowWaterMarkPct = 0
	pool.tds["vol"] = &pb.ThinDevice{Size: 1 << 40}
	fake.setInfo(nil, nil, nil, &pb.CntlrInfo{
		SliceIdToStore: map[uint64]*pb.ResInfo{stSlice: stOkRow()},
		SliceIdToStoreInfo: map[uint64]*pb.StoreInfo{
			stSlice: stStore(1<<20, 1<<20/100, 12, 4096)},
	})
	env.put(pool)
	rows := stRowsOf(env.status(0, ""), "p0")
	stOne(t, rows, pb.StatusKind_STATUS_KIND_POOL, "an invalid conf",
		"invalid stored conf")
	if len(rows) != 1 {
		t.Errorf("%d rows, want the one: %v", len(rows), rows)
	}
}

// TestStatusDeadlineLeavesACutPoolOff pins a pool whose work the read's own
// deadline ended, not its agent. The page's first pool answers at once;
// the two after it share an agent that answers each call in 400 ms, so the
// one that waits for the other's call makes its own after it and the read's
// deadline cuts it. That pool, and any after it, are left off the page, the
// token goes before it, and the next page reads them; no row says an agent
// did not answer.
func TestStatusDeadlineLeavesACutPoolOff(t *testing.T) {
	savedBudget, savedFan, savedMargin :=
		statusAgentBudget, statusFanOut, statusReplyMargin
	statusAgentBudget = 500 * time.Millisecond
	statusFanOut = 4
	statusReplyMargin = 50 * time.Millisecond
	t.Cleanup(func() {
		statusAgentBudget, statusFanOut, statusReplyMargin =
			savedBudget, savedFan, savedMargin
	})
	env := newStEnv(t)
	dns := stDns(env)
	fast, _ := env.addCn("fast")
	env.put(env.newPool("p0", fast, dns))
	slow, fake := env.addCn("slow")
	env.put(env.newPool("pa", slow, dns))
	env.put(env.newPool("pb", slow, dns))
	release1 := fake.setBlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(400 * time.Millisecond)
		release2 := fake.setBlock()
		release1()
		time.Sleep(400 * time.Millisecond)
		release2()
	}()
	ctx, cancel := context.WithTimeout(context.Background(),
		700*time.Millisecond)
	defer cancel()
	reply, err := env.srv.GetClusterStatus(ctx, &pb.GetClusterStatusRequest{
		ClusterName: env.name,
	})
	if err != nil {
		t.Fatalf("GetClusterStatus: %v", err)
	}
	<-done
	first := reply.GetSpCnt()
	if first < 1 || first > 2 || reply.GetPageToken() == "" {
		t.Fatalf("sp_cnt %d token %q, want the cut pool off the page and "+
			"a token", first, reply.GetPageToken())
	}
	next := env.status(0, reply.GetPageToken())
	if next.GetSpCnt() != 3-first {
		t.Errorf("the next page read %d pools, want %d",
			next.GetSpCnt(), 3-first)
	}
	for _, page := range []*pb.GetClusterStatusReply{reply, next} {
		for _, row := range page.GetRowList() {
			if row.GetKind() == pb.StatusKind_STATUS_KIND_REPORT {
				t.Errorf("a report row: %v", row)
			}
		}
	}
}

// TestStatusDeadlineNamesOnlyTheCallItCuts pins that only a call the read's
// own deadline ended says the read's time ran out. The page's first pool's
// primary refuses the connection at once, so its row says its agent did not
// answer, and not that the time ran out, although the read's deadline cuts
// the page later; the two pools after it share an agent that answers each
// call in 400 ms, so the one that waits for the other's call makes its own
// after it and the deadline cuts it, which leaves it off the page with a
// token before it.
func TestStatusDeadlineNamesOnlyTheCallItCuts(t *testing.T) {
	savedBudget, savedFan, savedMargin :=
		statusAgentBudget, statusFanOut, statusReplyMargin
	statusAgentBudget = 500 * time.Millisecond
	statusFanOut = 4
	statusReplyMargin = 50 * time.Millisecond
	t.Cleanup(func() {
		statusAgentBudget, statusFanOut, statusReplyMargin =
			savedBudget, savedFan, savedMargin
	})
	env := newStEnv(t)
	dns := stDns(env)
	gone := fakeAddrPort(t, "gone")
	env.putCn(gone, 1<<20)
	env.put(env.newPool("p0", gone, dns))
	slow, fake := env.addCn("slow")
	env.put(env.newPool("pa", slow, dns))
	env.put(env.newPool("pb", slow, dns))
	release1 := fake.setBlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(400 * time.Millisecond)
		release2 := fake.setBlock()
		release1()
		time.Sleep(400 * time.Millisecond)
		release2()
	}()
	ctx, cancel := context.WithTimeout(context.Background(),
		700*time.Millisecond)
	defer cancel()
	reply, err := env.srv.GetClusterStatus(ctx, &pb.GetClusterStatusRequest{
		ClusterName: env.name,
	})
	if err != nil {
		t.Fatalf("GetClusterStatus: %v", err)
	}
	<-done
	if n := reply.GetSpCnt(); n < 1 || n > 2 || reply.GetPageToken() == "" {
		t.Fatalf("sp_cnt %d token %q, want the cut pool off the page and "+
			"a token", n, reply.GetPageToken())
	}
	row := stOne(t, stRowsOf(reply, "p0"), pb.StatusKind_STATUS_KIND_REPORT,
		"the primary that refused at once", "did not answer")
	if strings.Contains(row.GetText(), "time ran out") {
		t.Errorf("the primary's row %q blames the read's deadline",
			row.GetText())
	}
}

// TestStatusDeadlineKeepsTheFirstPool pins the page's first pool cut by the
// read's own deadline: it stays on the page, so a page always moves on, and
// its row says the read's time ran out, not that the agent did not answer;
// the id-to-name read, which the cut pool never made, has its row saying
// the same.
func TestStatusDeadlineKeepsTheFirstPool(t *testing.T) {
	savedBudget, savedMargin := statusAgentBudget, statusReplyMargin
	statusAgentBudget = 2 * time.Second
	statusReplyMargin = 50 * time.Millisecond
	t.Cleanup(func() {
		statusAgentBudget, statusReplyMargin = savedBudget, savedMargin
	})
	env := newStEnv(t)
	cn, fake := env.addCn("hang")
	release := fake.setBlock()
	defer release()
	pool := env.newPool("pa", cn, stDns(env))
	env.put(pool)
	ctx, cancel := context.WithTimeout(context.Background(),
		300*time.Millisecond)
	defer cancel()
	reply, err := env.srv.GetClusterStatus(ctx, &pb.GetClusterStatusRequest{
		ClusterName: env.name,
	})
	if err != nil {
		t.Fatalf("GetClusterStatus: %v", err)
	}
	if reply.GetSpCnt() != 1 {
		t.Fatalf("sp_cnt %d, want the first pool kept", reply.GetSpCnt())
	}
	nameKey := model.SpNameKey(env.cid, pool.conf.GetSpId())
	rows := stKinds(stRowsOf(reply, "pa"), pb.StatusKind_STATUS_KIND_REPORT)
	objects := map[string]bool{}
	for _, row := range rows {
		objects[row.GetObject()] = true
		if !strings.Contains(row.GetText(), "time ran out") {
			t.Errorf("row %q: text %q does not say the read's time ran out",
				row.GetObject(), row.GetText())
		}
	}
	if len(rows) != 2 || !objects[nameKey] {
		t.Errorf("report rows %v, want the primary's and the id-to-name "+
			"read's %s", rows, nameKey)
	}
}

// TestStatusPrimaryBehind pins a primary whose report is of an older
// revision than the pool's while its health epoch is set: a syncup still on
// its way, or one its agent refuses or fails, as one whose store refuses its
// saves; the read cannot tell which, and its row says both, whole, within
// the row text cap at the widest revisions.
func TestStatusPrimaryBehind(t *testing.T) {
	env := newStEnv(t)
	cn, _ := env.addCn("cn")
	pool := env.newPool("p0", cn, stDns(env))
	pool.cntlrs[stCntlr].ErrEpoch = uint64(time.Now().Unix())
	env.put(pool)
	mustPut(t, env.cli, model.SpRevKey(0, env.cid, pool.conf.GetSpId()),
		&pb.SpRev{SpName: "p0", Revision: fakeAgentRevision + 3})
	rows := stRowsOf(env.status(0, ""), "p0")
	row := stOne(t, rows, pb.StatusKind_STATUS_KIND_REPORT, "behind",
		fmt.Sprint(fakeAgentRevision+3), "on its way", "store cannot save",
		"worker's log")
	stWantStatus(t, row, pb.ResStatus_RES_STATUS_UNKNOWN)
	if strings.Contains(row.GetText(), common.TextCutMark) {
		t.Errorf("text %q is cut", row.GetText())
	}
	// At the widest revisions the text still fits the cap uncut.
	widest := &pb.SpRev{SpName: "p0", Revision: ^uint64(0)}
	mustPut(t, env.cli, model.SpRevKey(0, env.cid, pool.conf.GetSpId()),
		widest)
	row = stOne(t, stRowsOf(env.status(0, ""), "p0"),
		pb.StatusKind_STATUS_KIND_REPORT, "behind, widest",
		fmt.Sprint(^uint64(0)), "worker's log")
	if strings.Contains(row.GetText(), common.TextCutMark) {
		t.Errorf("text %q is cut at the widest revision", row.GetText())
	}

	// Behind with no health epoch is a fan-out in flight: no row.
	env2 := newStEnv(t)
	cn2, _ := env2.addCn("cn")
	pool2 := env2.newPool("p0", cn2, stDns(env2))
	env2.put(pool2)
	mustPut(t, env2.cli, model.SpRevKey(0, env2.cid, pool2.conf.GetSpId()),
		&pb.SpRev{SpName: "p0", Revision: fakeAgentRevision + 3})
	stWantNone(t, stKinds(stRowsOf(env2.status(0, ""), "p0"),
		pb.StatusKind_STATUS_KIND_REPORT), "behind, no epoch")
}

// TestStatusLostNameRecord pins a pool whose id-to-name record is absent,
// or names another pool: a lost-record row naming the key.
func TestStatusLostNameRecord(t *testing.T) {
	for _, tc := range []struct {
		label string
		plant func(env *stEnv, key string)
	}{
		{"absent", func(env *stEnv, key string) {
			if err := env.cli.Delete(env.ctx, key); err != nil {
				env.t.Fatalf("Delete: %v", err)
			}
		}},
		{"another pool's", func(env *stEnv, key string) {
			mustPut(env.t, env.cli, key, &pb.SpName{SpName: "other"})
		}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			env := newStEnv(t)
			cn, _ := env.addCn("cn")
			pool := env.newPool("p0", cn, stDns(env))
			env.put(pool)
			key := model.SpNameKey(env.cid, pool.conf.GetSpId())
			tc.plant(env, key)
			row := stOne(t, stRowsOf(env.status(0, ""), "p0"),
				pb.StatusKind_STATUS_KIND_LOST_RECORD, tc.label,
				"id-to-name")
			if row.GetObject() != key {
				t.Errorf("object %q, want the key %q", row.GetObject(), key)
			}
		})
	}
}

// TestStatusSubsystemHostCutPending pins the line of a subsystem row, and of
// a transfer's subsystem row, that reads RES_STATUS_PENDING: the cn agent
// gives that status while a host taken off the list keeps controllers on the
// node, or while its removal waits for the subsystem's gates to go idle, and
// serves the hosts left on the list as usual. A PENDING row of another table
// gives no line, and neither does an OK subsystem row. A PENDING subsystem
// row with RES_REASON_SHARED_NQN gives a line of its own text, and not the
// host cut's.
func TestStatusSubsystemHostCutPending(t *testing.T) {
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	epoch := stAnswer().Add(-30 * time.Second)
	cut := "host nqn.2014-08.org.nvmexpress:uuid:off still connected"
	fake.setInfo(nil, nil, nil, &pb.CntlrInfo{
		SsIdToSubsystem: map[uint64]*pb.ResInfo{
			7: {Status: pb.ResStatus_RES_STATUS_PENDING, Details: cut,
				Epoch: uint64(epoch.Unix())},
			8: {Status: pb.ResStatus_RES_STATUS_OK},
			11: {Status: pb.ResStatus_RES_STATUS_PENDING,
				Details: "also named by pool 5 (cntlr 1)",
				Reason:  pb.ResReason_RES_REASON_SHARED_NQN},
		},
		XferIdToSubsystem: map[uint64]*pb.ResInfo{
			9: {Status: pb.ResStatus_RES_STATUS_PENDING, Details: cut},
		},
		NsIdToNamespace: map[uint64]*pb.ResInfo{
			10: {Status: pb.ResStatus_RES_STATUS_PENDING, Details: "other"},
		},
	})
	env.put(env.newPool("p0", cn, stDns(env)))
	rows := stKinds(stRowsOf(env.status(0, ""), "p0"),
		pb.StatusKind_STATUS_KIND_ROW)
	if len(rows) != 3 {
		t.Fatalf("%d row lines, want 3 (two subsystems' and the "+
			"transfer's): %v", len(rows), rows)
	}
	shared := rows[1]
	if shared.GetObject() != "subsystem id 11" ||
		!strings.Contains(shared.GetText(), msgSharedNqnPending) ||
		strings.Contains(shared.GetText(), msgHostCutPending) ||
		!strings.Contains(shared.GetText(), "pool 5") {
		t.Errorf("the shared subsystem's line is %q %q", shared.GetObject(),
			shared.GetText())
	}
	rows = []*pb.StatusRow{rows[0], rows[2]}
	for _, row := range rows {
		stWantStatus(t, row, pb.ResStatus_RES_STATUS_PENDING)
		for _, fragment := range []string{
			"still has controllers", "served as usual", cut,
		} {
			if !strings.Contains(row.GetText(), fragment) {
				t.Errorf("row %q: text %q holds no %q",
					row.GetObject(), row.GetText(), fragment)
			}
		}
	}
	if rows[0].GetObject() != "subsystem id 7" ||
		rows[1].GetObject() != "transfer id 9 subsystem" {
		t.Errorf("objects %q and %q, want the subsystem id 7 and the "+
			"transfer id 9", rows[0].GetObject(), rows[1].GetObject())
	}
	stWantAge(t, rows[0], 30*time.Second)
}

// stStandbyRows are the rows of kind STATUS_KIND_STANDBY of pool p0.
func stStandbyRows(e *stEnv) []*pb.StatusRow {
	return stKinds(stRowsOf(e.status(0, ""), "p0"),
		pb.StatusKind_STATUS_KIND_STANDBY)
}

// TestStatusStandbyThatReachesNoLeg pins the status read's standby row
// (architecture.md, Clusters, GetClusterStatus): it asks each enabled
// standby with no health epoch for its latest report, and lists one row of
// STATUS_KIND_STANDBY per group every leg of which the report lists
// unreached; one leg of a group listed gives none, a standby with a health
// epoch is not asked, nor a disabled one, and a report whose sweep left a
// stack, or an agent that answers it is starting, gives no row.
func TestStatusStandbyThatReachesNoLeg(t *testing.T) {
	const standbyId, sickId, offId = stCntlr + 1, stCntlr + 2, stCntlr + 3
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	fake.setInfo(nil, nil, nil, stHealthyInfo())
	cn2, fake2 := env.addCn("cn2")
	cn3, fake3 := env.addCn("cn3")
	cn4, fake4 := env.addCn("cn4")
	// Every leg of the meta group, one of the data group.
	fake2.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6, stLeg},
	})
	fake3.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6},
	})
	fake4.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6},
	})
	p := env.newPool("p0", cn, stDns(env))
	p.conf.CntlrIdList = append(p.conf.CntlrIdList, standbyId, sickId, offId)
	p.cntlrs[standbyId] = &pb.Cntlr{AddrPort: cn2, NvmeTrConf: testTrConf(cn2)}
	p.cntlrs[sickId] = &pb.Cntlr{AddrPort: cn3, NvmeTrConf: testTrConf(cn3),
		ErrEpoch: 1}
	p.cntlrs[offId] = &pb.Cntlr{AddrPort: cn4, NvmeTrConf: testTrConf(cn4),
		Disabled: true}
	env.put(p)
	got := stStandbyRows(env)
	if len(got) != 1 || got[0].GetCntlrId() != standbyId ||
		got[0].GetGrpId() != stMetaGrp {
		t.Fatalf("standby rows %v, want one of cntlr %d for group %d", got,
			standbyId, stMetaGrp)
	}
	want := fmt.Sprintf("cntlr %d (standby, cn %s)", standbyId, cn2)
	if got[0].GetObject() != want ||
		!strings.Contains(got[0].GetText(), "reaches no leg of group") ||
		!strings.Contains(got[0].GetText(), "passes over it") {
		t.Errorf("the row reads %q: %q, want %q and its text",
			got[0].GetObject(), got[0].GetText(), want)
	}
	for _, f := range []*fakeAgent{fake3, fake4} {
		if n := f.callCount("GetCntlrInfo"); n != 0 {
			t.Errorf("a standby with a health epoch or disabled was asked "+
				"%d times", n)
		}
	}
	fake2.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6}, StackLeft: true,
	})
	stWantNone(t, stStandbyRows(env), "a standby whose sweep left a stack")
	fake2.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6},
	})
	fake2.setCntlrReply(&pb.AgentReply{Code: common.ReplyCodeStarting,
		Details: "starting"})
	stWantNone(t, stStandbyRows(env), "a starting agent")
}

// TestStatusStandbyThatReachesFewerLegs pins the status read's second
// standby row: of the standbys that reach a leg of every group, each whose
// report lists more unreached legs than another's gives one row, naming its
// count and the fewest; where every standby reaches no leg of some group,
// they are compared all the same; a lone candidate gives none.
func TestStatusStandbyThatReachesFewerLegs(t *testing.T) {
	const s1, s2, s3 = stCntlr + 1, stCntlr + 2, stCntlr + 3
	env := newStEnv(t)
	cn, fake := env.addCn("cn")
	fake.setInfo(nil, nil, nil, stHealthyInfo())
	cn2, fake2 := env.addCn("cn2")
	cn3, fake3 := env.addCn("cn3")
	cn4, fake4 := env.addCn("cn4")
	fake2.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, stLeg},
	})
	fake3.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{6},
	})
	// Reaches no leg of the meta group: passed over for that, not counted.
	fake4.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6},
	})
	p := env.newPool("p0", cn, stDns(env))
	p.conf.CntlrIdList = append(p.conf.CntlrIdList, s1, s2, s3)
	p.cntlrs[s1] = &pb.Cntlr{AddrPort: cn2, NvmeTrConf: testTrConf(cn2)}
	p.cntlrs[s2] = &pb.Cntlr{AddrPort: cn3, NvmeTrConf: testTrConf(cn3)}
	p.cntlrs[s3] = &pb.Cntlr{AddrPort: cn4, NvmeTrConf: testTrConf(cn4)}
	env.put(p)
	got := stStandbyRows(env)
	if len(got) != 2 {
		t.Fatalf("standby rows %v, want two", got)
	}
	var fewer, noLeg *pb.StatusRow
	for _, row := range got {
		if row.GetGrpId() == 0 {
			fewer = row
		} else {
			noLeg = row
		}
	}
	if fewer.GetCntlrId() != s1 ||
		!strings.Contains(fewer.GetText(), "reaches fewer legs than another "+
			"candidate, 2 unreached to 1") {
		t.Errorf("the fewer-legs row %v, want cntlr %d's naming 2 to 1",
			fewer, s1)
	}
	if noLeg.GetCntlrId() != s3 || noLeg.GetGrpId() != stMetaGrp {
		t.Errorf("the no-leg row %v, want cntlr %d's of group %d", noLeg, s3,
			stMetaGrp)
	}
	// Every standby reaches no leg of some group: all are compared.
	fake2.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{4, 6, stLeg},
	})
	fake3.setInfo(nil, nil, nil, &pb.CntlrInfo{
		UnreachedLegIdList: []uint64{stLeg, stLeg2},
	})
	got = stStandbyRows(env)
	fewerCnt := 0
	for _, row := range got {
		if row.GetGrpId() == 0 {
			fewerCnt++
			if row.GetCntlrId() != s1 || !strings.Contains(row.GetText(),
				"3 unreached to 2") {
				t.Errorf("all marked: the fewer-legs row %v, want cntlr "+
					"%d's naming 3 to 2", row, s1)
			}
		}
	}
	if fewerCnt != 1 || len(got) != 4 {
		t.Errorf("all marked: rows %v, want three no-leg rows and one "+
			"fewer-legs row", got)
	}
	// A lone candidate is taken whatever it reaches.
	p.cntlrs[s2].ErrEpoch, p.cntlrs[s3].ErrEpoch = 1, 1
	env.put(p)
	for _, row := range stStandbyRows(env) {
		if row.GetGrpId() == 0 {
			t.Errorf("a lone candidate got a fewer-legs row %v", row)
		}
	}
}
