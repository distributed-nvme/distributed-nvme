package cnagent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A converge's share of the agent's connections to dnv_tgt (cnagent.md
// CN64): the converges' calls are marked bulk, the other calls are not, and
// a converge that fills its share leaves the rest of the pool to them.

// The converges' ctx is marked bulk and keeps the call's trace id; the ctx
// of the agent's other calls for a call it serves (passCtx), of a round's
// read (readParent) and of the process are not marked.
func TestConvergeContextIsBulkAndOthersAreNot(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	traceId := common.NewTraceId()
	call := common.WithTraceId(context.Background(), traceId)
	conv := h.s.convergeCtx(call)
	if !tgt.IsBulk(conv) {
		t.Error("a converge's ctx is not marked bulk")
	}
	if id, _ := common.TraceIdFromCtx(conv); id != traceId {
		t.Errorf("a converge's ctx carries trace id %q, want the call's %q", id, traceId)
	}
	for what, ctx := range map[string]context.Context{
		"passCtx":    h.s.passCtx(call),
		"readParent": h.s.readParent(call),
		"rootCtx":    h.s.rootCtx,
	} {
		if tgt.IsBulk(ctx) {
			t.Errorf("%s is marked bulk", what)
		}
	}
}

// convProbeListings are the methods of the listings a probe makes at once
// (Probe.read).
var convProbeListings = []string{
	tgt.MethodDnvTgtGetInfo, tgt.MethodBdevGetBdevs,
	tgt.MethodBdevNvmeGetControllers, tgt.MethodDnvMirrorGet,
	tgt.MethodDnvConcatGet, tgt.MethodBdevLvolGetLvstores,
	tgt.MethodDnvGateGet, tgt.MethodNvmfGetSubsystems,
	tgt.MethodDnvStripeGet, tgt.MethodDnvStripeViewGet,
}

// The converge of the node a SyncupCn runs is a converge's too: while every
// listing of its probe is held in dnv_tgt, only the converges' share of them
// is in flight, the others wait for the share, and so does another call of
// a converge. Once the listings are let go the SyncupCn ends.
func TestTheNodesConvergeTakesTheConvergesShare(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	if r := h.syncupCn(cnReq(1)); code(r) != 0 {
		t.Fatalf("the first SyncupCn: %v", r.GetAgentReply())
	}
	share := TgtConns / 2
	if len(convProbeListings) <= share {
		t.Fatalf("a probe's %d listings do not fill the converges' share %d",
			len(convProbeListings), share)
	}
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	for _, m := range convProbeListings {
		h.fake.AddFault(tgtfake.Fault{Method: m, Hold: hold})
	}
	type result struct {
		reply *pb.SyncupCnReply
		err   error
	}
	done := make(chan result, 1)
	go func() {
		r, err := h.s.SyncupCn(h.ctx, cnReq(2))
		done <- result{r, err}
	}()
	lcEventually(t, "the converges' share of the node's listings held", func() bool {
		return hold.Waiting() >= share
	})
	// The listings beyond the share stay out of dnv_tgt.
	time.Sleep(100 * time.Millisecond)
	if n := hold.Waiting(); n != share {
		t.Errorf("%d listings of the node's converge in flight, want the converges' share %d",
			n, share)
	}
	short, cancel := context.WithTimeout(h.s.convergeCtx(h.ctx), 100*time.Millisecond)
	_, err := h.client.DnvTgtGetInfo(short)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "no bulk connection free") {
		t.Errorf("a call of a converge beside the node's: %v; want it to wait for the share", err)
	}

	hold.Release()
	select {
	case r := <-done:
		if r.err != nil || code(r.reply) != 0 {
			t.Errorf("the SyncupCn: %v %v", r.reply.GetAgentReply(), r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the SyncupCn does not end once its listings are let go")
	}
}

// The eight slices of the pool of TestAConvergeLeavesConnectionsForAnother-
// CntlrsRead: the harness slice and seven more, each of a metadata and a
// data group of two legs of their own.
const convSlices = 8

// convSliceIds are the slice, group and leg ids of slice i (from 1) of the
// eight beside the harness slice.
func convSliceIds(i uint64) (slice, md, data uint64, legs []uint64) {
	for j := range uint64(4) {
		legs = append(legs, 0xb0+4*i+j)
	}
	return 0x80 + i, 0x90 + i, 0xa0 + i, legs
}

// convExtraLegs are the legs of the seven slices beside the harness slice.
func convExtraLegs() []uint64 {
	var out []uint64
	for i := uint64(1); i < convSlices; i++ {
		_, _, _, legs := convSliceIds(i)
		out = append(out, legs...)
	}
	return out
}

// convEightSlices is the harness request of a primary at term over eight
// slices, every leg confirmed.
func convEightSlices(rev, term uint64) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, true)
	side := sliceOf(req, testSlice).GetMetaGrpList()[0].GetLegList()[0].GetSideList()[0]
	leg := func(id uint64) *pb.Leg {
		return &pb.Leg{LegId: id, SideList: []*pb.Side{{SideId: id + 0x100,
			DnId: side.GetDnId(), Provisioned: true,
			NvmeTrConf: side.GetNvmeTrConf()}}}
	}
	for i := uint64(1); i < convSlices; i++ {
		slice, md, data, legs := convSliceIds(i)
		req.IdToSlice[idKey(slice)] = &pb.Slice{SliceIdx: uint32(i),
			MetaGrpList: []*pb.Group{{GrpId: md, DataSize: 16 << 20,
				LegList: []*pb.Leg{leg(legs[0]), leg(legs[1])}}},
			DataGrpList: []*pb.Group{{GrpId: data, DataSize: 64 << 20,
				LegList: []*pb.Leg{leg(legs[2]), leg(legs[3])}}},
			MaxGrowableSize: 1 << 30}
	}
	return tbFenceAll(req)
}

// Two cntlrs on one node: while the first pool's converge holds its whole
// share, the store loads of its eight slices held in dnv_tgt, a ninth call
// of a converge waits for the share, and the node's other calls go through
// beside it: a read of the second cntlr completes and stores its
// observation, a probe of the node answers, and the fence watch's round
// screens the node and deposes the second pool, whose lease the node lost
// (frozen, its listener inaccessible), and its teardown task, which is no
// converge's, ends. Once the loads are let go the first converge ends.
func TestAConvergeLeavesConnectionsForAnotherCntlrsRead(t *testing.T) {
	w := newTbWorld(t, []uint64{5}, convExtraLegs()...)
	w.addPool(tbPoolB, 2, 3)
	w.bringUpPool(tbPoolB, 2, 3)

	nf := w.s.nf
	var concats []string
	for _, sid := range sliceIds(convEightSlices(2, 5)) {
		concats = append(concats, nf.ConcatName(testCluster, testCn, testSp, sid))
	}
	if len(concats) != convSlices {
		t.Fatalf("%d slices, want %d", len(concats), convSlices)
	}
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolLoadLvstore,
		Hold: hold, Match: tbParamIn("bdev_name", concats...)})
	done := make(chan *pb.SyncupCntlrReply, 1)
	go func() { done <- w.syncupCntlr(convEightSlices(2, 5)) }()
	lcEventually(t, "the store loads of the eight slices held", func() bool {
		return hold.Waiting() == convSlices
	})

	// The converges' share is full: a ninth call of a converge waits for
	// it, and its wait ends with its ctx.
	short, cancel := context.WithTimeout(w.s.convergeCtx(w.ctx), 100*time.Millisecond)
	_, err := w.client.DnvTgtGetInfo(short)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "no bulk connection free") {
		t.Errorf("a ninth call of a converge: %v; want it to wait for the share", err)
	}

	// A read of the other cntlr, as a check round starts it.
	stB := w.s.getCntlr(tbPoolB.key())
	if stB == nil {
		t.Fatal("the agent holds no second cntlr")
	}
	traceId := common.NewTraceId()
	read := make(chan struct{})
	go func() {
		defer close(read)
		w.s.refreshCntlr(w.s.readParent(common.WithTraceId(w.ctx, traceId)),
			tbPoolB.key(), stB)
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("the read of the second cntlr waits behind the first pool's converge")
	}
	w.s.mu.Lock()
	obs := stB.obs.LatestLocked()
	w.s.mu.Unlock()
	if obs.TraceId != traceId || obs.Info == nil {
		t.Errorf("the second cntlr's observation is not the read's (trace id %q, want %q)",
			obs.TraceId, traceId)
	}
	if pr := w.probe(); !pr.ok() || len(pr.Failures()) != 0 {
		t.Errorf("a probe of the node beside the converge: %v %v", pr.InfoErr, pr.Failures())
	}

	// The fence watch's round and its teardown task beside the converge.
	b := tbPoolB.names()
	if err := w.fake.LoseLease(b.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	w.fenceRoundOf(w.ctx)
	if w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", b.group) == 0 {
		t.Error("the round did not freeze the second pool beside the converge")
	}
	if s := w.ana(tbPoolB.nqn, 1); s != anaInaccessible {
		t.Errorf("the second pool's listener %q after the round", s)
	}
	w.fenceTeardownsEnd()
	if d := w.s.getCntlr(tbPoolB.key()).deposed; d != 3 {
		t.Errorf("the second pool's deposed term %d, want 3", d)
	}
	select {
	case <-done:
		t.Fatal("the first pool's converge ended while its loads were held")
	default:
	}

	hold.Release()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the first pool's converge does not end once its loads are let go")
	}
}
