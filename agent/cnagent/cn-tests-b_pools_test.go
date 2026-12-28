package cnagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A second pool on the harness's CN, and the pools' convergences side by
// side.

// tbPool is the ids of a pool of the world beside the harness's.
type tbPool struct {
	sp, cntlr, slice, mdGrp, dataGrp, td, ss, ns uint64
	nqn                                          string
	legs                                         map[uint64][]uint64
}

// tbPoolB is the second pool's ids.
var tbPoolB = tbPool{sp: 0x4a, cntlr: 0x4b, slice: 0x30, mdGrp: 0x31,
	dataGrp: 0x32, td: 0x48, ss: 0x49, ns: 0x4c,
	nqn:  "nqn.2026-12.io.test:poolb",
	legs: map[uint64][]uint64{0x31: {0x41, 0x42}, 0x32: {0x43, 0x44}}}

// key is the pool's cntlr key on the harness's CN.
func (pl tbPool) key() string { return cntlrKey(testCluster, testCn, pl.sp, pl.cntlr) }

// host is the pool cntlr's host NQN of term.
func (pl tbPool) host(term uint64) string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, pl.sp, pl.cntlr, term)
}

// req is the pool's SyncupCntlr: the harness request's shape with the
// pool's ids, every leg confirmed at term for a primary.
func (pl tbPool) req(rev, term uint64, primary bool) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, primary)
	req.CntlrPointer = testPtr(pl.sp, pl.cntlr)
	leg := func(id uint64) *pb.Leg {
		l := req.GetIdToSlice()[idKey(testSlice)].GetMetaGrpList()[0].GetLegList()[0]
		c := &pb.Leg{LegId: id, SideList: []*pb.Side{{SideId: id + 0x100,
			DnId: l.GetSideList()[0].GetDnId(), Provisioned: true,
			NvmeTrConf: l.GetSideList()[0].GetNvmeTrConf()}}}
		return c
	}
	grp := func(id, size uint64) *pb.Group {
		g := &pb.Group{GrpId: id, DataSize: size}
		for _, l := range pl.legs[id] {
			g.LegList = append(g.LegList, leg(l))
		}
		return g
	}
	req.IdToSlice = map[string]*pb.Slice{idKey(pl.slice): {
		MetaGrpList:     []*pb.Group{grp(pl.mdGrp, 16<<20)},
		DataGrpList:     []*pb.Group{grp(pl.dataGrp, 64<<20)},
		MaxGrowableSize: 1 << 30}}
	req.TdList = []*pb.ThinDevice{{TdId: pl.td, Size: 64 << 20}}
	ss := req.NqnToSubsystem[testNqn]
	delete(req.NqnToSubsystem, testNqn)
	ss.SsId = pl.ss
	ss.Serial = common.NvmeSerial(pl.ss)
	ss.NsList = []*pb.Namespace{{NsId: pl.ns, NsIdx: 1, TdId: pl.td,
		DevUuid:  "0b4c3a2e-1d0f-4e9a-8b7c-6d5e4f3a2b1c",
		DevNguid: "0b4c3a2e1d0f4e9a8b7c6d5e4f3a2b1c"}}
	req.NqnToSubsystem[pl.nqn] = ss
	if primary {
		req.LegIdToFence = map[uint64]*pb.Fence{}
		for _, legs := range pl.legs {
			for _, id := range legs {
				req.LegIdToFence[id] = &pb.Fence{Term: term, HostNqn: pl.host(term)}
			}
		}
	}
	return req
}

// addPool exports the pool's legs on the DN, admits its cntlr's host of
// each term, and lists its cntlr in the CN's request (revision rev).
func (w *tbWorld) addPool(pl tbPool, rev uint64, terms ...uint64) {
	w.t.Helper()
	ctx := context.Background()
	for _, legs := range pl.legs {
		for _, id := range legs {
			bdev := "dk" + idKey(id)
			w.dn.Media().AddFile("/"+bdev, legsLegSize, 4096)
			if _, err := w.dc.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: bdev,
				Filename: "/" + bdev}); err != nil {
				w.t.Fatal(err)
			}
			nqn := common.NewNameFmt("").LegNqn(testCluster, pl.sp, id)
			if err := w.dc.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{
				NQN: nqn, SerialNumber: idKey(id), ModelNumber: common.NvmeModel,
				MinCntlid: 10000, MaxCntlid: 14999, MaxNamespaces: 1}); err != nil {
				w.t.Fatal(err)
			}
			if _, err := w.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{
				NQN: nqn, Namespace: tgt.NvmfNamespaceParams{BdevName: bdev,
					Nsid: 1}}); err != nil {
				w.t.Fatal(err)
			}
			if err := w.dc.NvmfSubsystemAddListener(ctx,
				tgt.NvmfSubsystemAddListenerParams{NQN: nqn, ListenAddress: tgt.ListenAddress{
					Trtype: "TCP", Adrfam: "IPv4", Traddr: "127.0.0.1",
					Trsvcid: "4421"}}); err != nil {
				w.t.Fatal(err)
			}
			for _, term := range terms {
				if err := w.dc.NvmfSubsystemAddHost(ctx, nqn, pl.host(term)); err != nil {
					w.t.Fatal(err)
				}
			}
		}
	}
	if r := w.syncupCn(cnReq(rev, testPtr(testSp, testCntlr),
		testPtr(pl.sp, pl.cntlr))); code(r) != 0 {
		w.t.Fatalf("SyncupCn: %v", r.GetAgentReply())
	}
}

// Cntlrs of different pools converge at once (node read lock, each its
// own object lock): a converge of one pool held inside a call to dnv_tgt
// keeps no other pool's converge, read or fence watch waiting; each pool's
// stack and serving are its own.
func TestTbPoolsConvergeInParallel(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.addPool(tbPoolB, 2, 3)
	// Pool A's converge stops inside its first mirror create.
	spA := "-" + idKey(testSp) + "-"
	hold := tgtfake.NewHold()
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorCreate, Times: 1,
		Hold: hold, Match: func(p json.RawMessage) bool {
			return strings.Contains(string(p), spA)
		}})
	doneA := make(chan *pb.SyncupCntlrReply)
	go func() { doneA <- w.syncupCntlr(tbPrimary(2, 5)) }()
	<-hold.Reached()
	doneB := make(chan *pb.SyncupCntlrReply)
	go func() { doneB <- w.syncupCntlr(tbPoolB.req(2, 3, true)) }()
	var rB *pb.SyncupCntlrReply
	select {
	case rB = <-doneB:
	case <-time.After(5 * time.Second):
		hold.Release()
		t.Fatal("pool B's converge waits for pool A's")
	}
	if code(rB) != 0 {
		t.Errorf("pool B: %v", rB.GetAgentReply())
	}
	if !strings.Contains(rB.GetCntlrInfo().GetSsIdToSubsystem()[tbPoolB.ss].GetDetails(),
		"waiting for the lease") {
		t.Errorf("pool B's row %v", rB.GetCntlrInfo().GetSsIdToSubsystem()[tbPoolB.ss])
	}
	// The fence watch's round passes the busy pool over and reads the other.
	roundDone := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(roundDone) }()
	select {
	case <-roundDone:
	case <-time.After(5 * time.Second):
		hold.Release()
		t.Fatal("the fence watch waits for a busy pool")
	}
	hold.Release()
	rA := <-doneA
	if code(rA) != 0 {
		t.Errorf("pool A: %v", rA.GetAgentReply())
	}
	// Each pool serves its own term on its own clock.
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	lcEventually(t, "pool B served", func() bool {
		tf := w.s.termOf(tbPoolB.key())
		return tf.GetTerm() == 3 && tf.GetServed()
	})
	// Each waiter writes served, then runs step 14.
	lcEventually(t, "both listeners optimized", func() bool {
		return w.ana(tbPoolB.nqn, 1) == anaOptimized &&
			w.ana(testNqn, 1) == anaOptimized
	})
}
