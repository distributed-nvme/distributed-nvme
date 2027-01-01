package cnagent

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The package's test harness: a cn agent over a fake CN-role dnv_tgt
// (integtest/tgtfake) and a local store in the test's folder. Every step
// agent's tests build on it.

// harness is one cn agent and its fake dnv_tgt.
type harness struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc
	// dir is the agent's local store.
	dir    string
	fake   *tgtfake.Fake
	client *tgt.Client
	s      *CnAgentServer
	// clock is the agent's clock (s.now); advance moves it.
	clock *testClock
	// dial answers the agent's DialTcp calls (dialOs); every address
	// answers unless a test says otherwise.
	dial *common.FakeDialer
}

// dialOs is a real OsClient whose DialTcp the test's FakeDialer answers:
// the local store needs real files, and a dial must reach no real address.
type dialOs struct {
	common.OsClient
	dial *common.FakeDialer
}

func (o dialOs) DialTcp(ctx context.Context, address string, timeout time.Duration) error {
	return o.dial.Dial(ctx, address, timeout)
}

// harnessOpts shape a harness; the zero value is a CN-role fake, a store of
// its own, and a started agent.
type harnessOpts struct {
	// fake are the fake's options; zero: tgtfake.RoleCN.
	fake tgtfake.Options
	// dir is the local store to use (an agent's restart); "": a new one.
	dir string
	// reuse is the fake of an earlier harness (an agent's restart over the
	// same dnv_tgt); nil: a new fake.
	reuse *tgtfake.Fake
	// noStart leaves the agent unstarted (Prepare and Reconcile not run).
	noStart bool
	// legSrc is the agent's leg source address (Options.LegSrcAddr); "":
	// none.
	legSrc string
	// callTimeout is the timeout of the agent's calls to dnv_tgt
	// (tgt.Options.Timeout); zero: 5 s.
	callTimeout time.Duration
}

// shortDir is a fresh folder whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "cnag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// testClock is the real clock plus an offset a test adds to (advance), so
// that a grace or a wait can pass at once.
type testClock struct {
	off atomic.Int64
}

func (c *testClock) now() time.Time {
	return time.Now().Add(time.Duration(c.off.Load()))
}

func (c *testClock) advance(d time.Duration) { c.off.Add(int64(d)) }

// newHarness starts a fake dnv_tgt (or reuses one) and builds an agent over
// it, started unless o.noStart.
func newHarness(t *testing.T, o harnessOpts) *harness {
	t.Helper()
	h := &harness{t: t, dir: o.dir, fake: o.reuse,
		clock: &testClock{}, dial: common.NewFakeDialer()}
	if h.dir == "" {
		h.dir = t.TempDir()
	}
	if h.fake == nil {
		opts := o.fake
		if opts.Role == tgtfake.RoleNone && opts.Config == nil {
			opts.Role = tgtfake.RoleCN
		}
		h.fake = tgtfake.New(opts)
		if err := h.fake.Start(shortDir(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.fake.Close() })
	}
	// The agent's client is the process's: TgtConns connections, the
	// converges' share half of them (cnagent.md CN64).
	timeout := o.callTimeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	h.client = tgt.New(h.fake.Socket(), tgt.Options{Conns: TgtConns,
		Timeout: timeout})
	h.ctx, h.cancel = context.WithCancel(
		common.WithTraceId(context.Background(), common.NewTraceId()))
	h.s = NewCnAgentServer(Options{
		Oc:         dialOs{OsClient: common.NewLimitedOsClient(0), dial: h.dial},
		LocalStore: h.dir,
		TrConf:     testTr(),
		Tgt:        h.client,
		Capacity:   1 << 40,
		LegSrcAddr: o.legSrc,
	})
	h.s.roundReads = false
	h.s.tgtRetry = 10 * time.Millisecond
	h.s.now = h.clock.now
	t.Cleanup(h.stop)
	if !o.noStart {
		h.start()
	}
	return h
}

// start runs the agent's Prepare and its startup pass.
func (h *harness) start() {
	h.t.Helper()
	h.s.Prepare(h.ctx)
	if err := h.s.Reconcile(h.ctx); err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
}

// stop ends the agent: its ctx cancelled, its background tasks joined, its
// client closed.
func (h *harness) stop() {
	if h.cancel == nil {
		return
	}
	h.cancel()
	h.s.WaitBackground()
	h.client.Close()
	h.cancel = nil
}

// restart stops this agent and starts another over the same store and the
// same fake dnv_tgt.
func (h *harness) restart() *harness {
	h.t.Helper()
	h.stop()
	return newHarness(h.t, harnessOpts{dir: h.dir, reuse: h.fake})
}

// The ids of the harness's requests.
const (
	testCluster = 0x1c
	testCn      = 0x2c
	testSp      = 0x3a
	testCntlr   = 0x3b
	testSlice   = 0x10
	testMdGrp   = 0x11
	testDataGrp = 0x12
	testTd      = 0x40
	testSs      = 0x50
	testNs      = 0x51
	testNqn     = "nqn.2026-12.io.test:pool"
)

// The legs of the harness's groups.
var testLegs = map[uint64][]uint64{
	testMdGrp:   {0x21, 0x22},
	testDataGrp: {0x23, 0x24},
}

func testTr() *pb.NvmeTrConf {
	return &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
		TrAddr: "127.0.0.1", TrSvcId: "4420"}
}

// testBdevConf is a concrete pool conf: the defaults of the gateway.
func testBdevConf() *pb.BdevConf {
	return &pb.BdevConf{
		StoreConf: &pb.StoreConf{ClusterSize: 1 << 20, MdRatio: 10,
			LowWaterMarkPct: 50, MaxDataGroups: 4},
		StripeConf: &pb.StripeConf{Unit: 1 << 20},
		RedundConf: &pb.RedundConf{RedundKind: &pb.RedundConf_RedundMirror{
			RedundMirror: &pb.RedundMirror{LegCnt: 2, RegionSize: 8 << 20}}},
		LeaseConf: &pb.LeaseConf{LeaseMs: 4000, DeadlineMs: 2000,
			MarginMs: 3000, HoldMs: 10000},
	}
}

func testPtr(sp, cntlr uint64) *pb.CntlrPointer {
	return &pb.CntlrPointer{SpId: sp, CntlrId: cntlr}
}

// cnReq is a SyncupCn of the harness's CN listing ptrs.
func cnReq(rev uint64, ptrs ...*pb.CntlrPointer) *pb.SyncupCnRequest {
	return &pb.SyncupCnRequest{ClusterId: testCluster, CnId: testCn,
		Revision: rev, CntlrPointerList: ptrs}
}

// cntlrReq is a SyncupCntlr of cntlr testCntlr of pool testSp: one slice
// with a metadata and a data group of two legs each, one volume, one
// host-facing subsystem with one namespace over the volume.
func cntlrReq(rev, term uint64, primary bool) *pb.SyncupCntlrRequest {
	leg := func(id uint64) *pb.Leg {
		return &pb.Leg{LegId: id, SideList: []*pb.Side{{
			SideId: id + 0x100, DnId: 0x30 + id%2, Provisioned: true,
			NvmeTrConf: &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
				TrAddr: "127.0.0.1", TrSvcId: "4421"},
		}}}
	}
	grp := func(id, size uint64) *pb.Group {
		g := &pb.Group{GrpId: id, DataSize: size}
		for _, l := range testLegs[id] {
			g.LegList = append(g.LegList, leg(l))
		}
		return g
	}
	return &pb.SyncupCntlrRequest{
		ClusterId:    testCluster,
		CnId:         testCn,
		CntlrPointer: testPtr(testSp, testCntlr),
		Revision:     rev,
		Term:         term,
		BdevConf:     testBdevConf(),
		SpLevel:      pb.SpLevel_SP_LEVEL_READWRITE,
		Cntlr: &pb.Cntlr{Primary: primary, CntlidSlot: 0,
			NvmeTrConf: testTr(), PrimaryRevision: term},
		IdToSlice: map[string]*pb.Slice{
			idKey(testSlice): {
				SliceIdx:        0,
				MetaGrpList:     []*pb.Group{grp(testMdGrp, 16<<20)},
				DataGrpList:     []*pb.Group{grp(testDataGrp, 64<<20)},
				MaxGrowableSize: 1 << 30,
			},
		},
		TdList: []*pb.ThinDevice{{TdId: testTd, Size: 64 << 20}},
		NqnToSubsystem: map[string]*pb.Subsystem{
			testNqn: {SsId: testSs, Serial: common.NvmeSerial(testSs),
				Model: common.NvmeModel,
				NsList: []*pb.Namespace{{NsId: testNs, NsIdx: 1,
					TdId: testTd, DevUuid: "6b7e2c1a-3f4d-4e5a-8b9c-0d1e2f3a4b5c",
					DevNguid: "6b7e2c1a3f4d4e5a8b9c0d1e2f3a4b5c"}},
				AllowedHosts: []string{"nqn.2026-12.io.test:host"}},
		},
	}
}

// fenceAll is req with every leg confirmed at its term for the cntlr's
// host NQN of the term.
func fenceAll(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	nf := common.NewNameFmt("")
	host := nf.CntlrHostNqn(req.GetClusterId(),
		req.GetCntlrPointer().GetSpId(), req.GetCntlrPointer().GetCntlrId(),
		req.GetTerm())
	req.LegIdToFence = map[uint64]*pb.Fence{}
	for _, legs := range testLegs {
		for _, l := range legs {
			req.LegIdToFence[l] = &pb.Fence{Term: req.GetTerm(), HostNqn: host}
		}
	}
	return req
}

// syncupCn sends a SyncupCn and fails the test on a gRPC error.
func (h *harness) syncupCn(req *pb.SyncupCnRequest) *pb.SyncupCnReply {
	h.t.Helper()
	reply, err := h.s.SyncupCn(h.ctx, req)
	if err != nil {
		h.t.Fatalf("SyncupCn: %v", err)
	}
	return reply
}

// syncupCntlr sends a SyncupCntlr and fails the test on a gRPC error.
func (h *harness) syncupCntlr(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
	h.t.Helper()
	reply, err := h.s.SyncupCntlr(h.ctx, req)
	if err != nil {
		h.t.Fatalf("SyncupCntlr: %v", err)
	}
	return reply
}

// held is the harness cntlr's state, nil when the agent holds none.
func (h *harness) held() *cntlrState {
	return h.s.getCntlr(cntlrKey(testCluster, testCn, testSp, testCntlr))
}

// testKey is the harness cntlr's key.
var testKey = cntlrKey(testCluster, testCn, testSp, testCntlr)

// pass is a pass of the harness cntlr under its locks' holder, the test.
func (h *harness) pass() *pass {
	h.t.Helper()
	st := h.held()
	if st == nil {
		h.t.Fatal("the agent holds no cntlr")
	}
	return h.s.newPass(h.s.passCtx(h.ctx), testKey, st)
}

// runFenceRound runs one round of the fence watch, then waits until the
// teardowns it handed to tasks of their own have ended (fenceTeardownsEnd).
func (h *harness) runFenceRound() {
	h.t.Helper()
	h.s.fenceRound(h.ctx)
	h.fenceTeardownsEnd()
}

// fenceTeardownsEnd waits until no teardown task of the fence watch runs
// (bgFenceTeardown), and fails the test when one still runs after 10 s. A
// task leaves the set only once it has released its locks.
func (h *harness) fenceTeardownsEnd() {
	h.t.Helper()
	end := time.Now().Add(10 * time.Second)
	for {
		names := h.s.bg.names(bgFenceTeardown)
		if len(names) == 0 {
			return
		}
		if time.Now().After(end) {
			h.t.Fatalf("the fence watch's teardown tasks %v do not end", names)
		}
		time.Sleep(time.Millisecond)
	}
}

// code is a reply's code.
func code(r interface{ GetAgentReply() *pb.AgentReply }) uint32 {
	return r.GetAgentReply().GetCode()
}
