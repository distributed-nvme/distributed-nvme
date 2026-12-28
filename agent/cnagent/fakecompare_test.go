package cnagent

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The comparison of the fake agent with the cn agent (dnv-worker.md,
// Integration test plan, The fake against the real agents): the same
// syncups and rounds go to a real cn agent on the fake dnv_tgt, whose legs
// a fake DN-role dnv_tgt exports, and to the fake agent of
// integtest/agentfake, each over gRPC, and what each answers is compared.
// After every syncup both answer the same code and revision; once the real
// agent's rows have settled (its lease waits ended), a round of each
// carries the same rows, by key, with the same status and reason, save the
// differences agentfake.RealDiffs names, each with the exact status and
// reason of each row and the states of the cntlr's request it holds in.

// cnTwin is one real cn agent and one fake, each reached over gRPC.
type cnTwin struct {
	t    *testing.T
	w    *cwWorld
	real pb.ControllerNodeAgentClient
	fake pb.ControllerNodeAgentClient
	fa   *agentfake.Agent
	ctx  context.Context
	// seen counts the uses of each entry of agentfake.RealDiffs.
	seen map[int]int
	// held is the last request each agent accepted for a cntlr, by its
	// key: the request whose states (agentfake.CntlrConds) an allowed
	// difference holds in.
	held map[string]*pb.SyncupCntlrRequest
}

// newCnTwin starts both agents: the real one in a crash walks' world
// (cwWorld), its rounds starting their reads, as in production.
func newCnTwin(t *testing.T, extra ...uint64) *cnTwin {
	t.Helper()
	w := newCwWorld(t, extra...)
	w.cn.h.s.roundReads = true
	fleet := agentfake.NewFleet(agentfake.FleetConfig{Quiet: true})
	t.Cleanup(fleet.Close)
	const addr = "fake-cn:29529"
	fa, err := fleet.Add(addr, agentfake.Cn, agentfake.Config{})
	if err != nil {
		t.Fatalf("fake cn: %v", err)
	}
	conn, err := fleet.Dial(addr)
	if err != nil {
		t.Fatalf("dial the fake cn: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return &cnTwin{t: t, w: w, real: serveBufconn(t, w.cn.h.s),
		fake: pb.NewControllerNodeAgentClient(conn), fa: fa, ctx: ctx,
		seen: map[int]int{}, held: map[string]*pb.SyncupCntlrRequest{}}
}

// coded is a reply with a code and a revision.
type coded interface {
	GetAgentReply() *pb.AgentReply
	GetRevision() uint64
}

// replyName is a reply's message name, as agentfake.RealDiff names it.
func replyName(reply any) string {
	switch reply.(type) {
	case *pb.SyncupCnReply:
		return "SyncupCnReply"
	case *pb.SyncupCntlrReply:
		return "SyncupCntlrReply"
	case *pb.CheckCnReply:
		return "CheckCnReply"
	case *pb.CheckCntlrReply:
		return "CheckCntlrReply"
	}
	return ""
}

// sameReply fails the step unless both replies carry one code and one
// revision.
func (tw *cnTwin) sameReply(step string, real, fake coded) {
	tw.t.Helper()
	rc, fc := real.GetAgentReply().GetCode(), fake.GetAgentReply().GetCode()
	if rc == fc && real.GetRevision() == fake.GetRevision() {
		return
	}
	if d, ok := agentfake.CompareCode(replyName(real), rc, fc); ok &&
		d.Allowed >= 0 && real.GetRevision() == fake.GetRevision() {
		tw.seen[d.Allowed]++
		return
	}
	tw.t.Errorf("%s: the cn agent answers code %d (%s) at revision %d, "+
		"the fake code %d (%s) at revision %d", step, rc,
		real.GetAgentReply().GetDetails(), real.GetRevision(), fc,
		fake.GetAgentReply().GetDetails(), fake.GetRevision())
}

// syncupCn sends one SyncupCn to both.
func (tw *cnTwin) syncupCn(step string, req *pb.SyncupCnRequest) {
	tw.t.Helper()
	real, err := tw.real.SyncupCn(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: %v", step, err)
	}
	fake, err := tw.fake.SyncupCn(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: the fake: %v", step, err)
	}
	tw.sameReply(step, real, fake)
}

// syncupCntlr sends one SyncupCntlr to both, and lets the real agent's
// lease wait end.
func (tw *cnTwin) syncupCntlr(step string, req *pb.SyncupCntlrRequest) {
	tw.t.Helper()
	real, err := tw.real.SyncupCntlr(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: %v", step, err)
	}
	fake, err := tw.fake.SyncupCntlr(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: the fake: %v", step, err)
	}
	tw.sameReply(step, real, fake)
	if code := real.GetAgentReply().GetCode(); code == 0 ||
		code == common.ReplyCodeLeftover {
		tw.held[cntlrKeyOf(req)] = req
	}
	tw.w.serveWait(tw.w.cn.h, cntlrKeyOf(req))
}

// cntlrRound is one CheckCntlr round of a cntlr on a client, with its info.
func (tw *cnTwin) cntlrRound(client pb.ControllerNodeAgentClient,
	ptr *pb.CntlrPointer) *pb.CheckCntlrReply {
	tw.t.Helper()
	stream, err := client.CheckCntlr(tw.ctx)
	if err != nil {
		tw.t.Fatal(err)
	}
	defer stream.CloseSend()
	if err := stream.Send(&pb.CheckCntlrRequest{ClusterId: testCluster,
		CnId: testCn, CntlrPointer: ptr, ShowInfo: true}); err != nil {
		tw.t.Fatal(err)
	}
	reply, err := stream.Recv()
	if err != nil {
		tw.t.Fatal(err)
	}
	return reply
}

// cnRound is one CheckCn round on a client, with its info.
func (tw *cnTwin) cnRound(client pb.ControllerNodeAgentClient) *pb.CheckCnReply {
	tw.t.Helper()
	stream, err := client.CheckCn(tw.ctx)
	if err != nil {
		tw.t.Fatal(err)
	}
	defer stream.CloseSend()
	if err := stream.Send(&pb.CheckCnRequest{ClusterId: testCluster,
		CnId: testCn, ShowInfo: true}); err != nil {
		tw.t.Fatal(err)
	}
	reply, err := stream.Recv()
	if err != nil {
		tw.t.Fatal(err)
	}
	return reply
}

// settledCntlr plays rounds of the real cntlr until two in a row carry the
// same rows, none PENDING, joining the read each starts: a round answers
// the read the round before it started.
func (tw *cnTwin) settledCntlr(ptr *pb.CntlrPointer) *pb.CheckCntlrReply {
	tw.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last map[string]string
	for {
		reply := tw.cntlrRound(tw.real, ptr)
		tw.w.cn.h.s.reads.Wait()
		rows := rowStates(reply.GetCntlrInfo())
		if last != nil && maps.Equal(rows, last) &&
			!slices.ContainsFunc(slices.Collect(maps.Values(rows)),
				func(s string) bool {
					return strings.HasPrefix(s, "RES_STATUS_PENDING")
				}) {
			return reply
		}
		last = rows
		if time.Now().After(deadline) {
			tw.t.Fatalf("cntlr %s never settled: code %d, rows %v",
				cntlrPointerText(ptr), reply.GetAgentReply().GetCode(), rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// compareCntlr compares a settled round of the real cntlr with a round of
// the fake's.
func (tw *cnTwin) compareCntlr(step string, ptr *pb.CntlrPointer) {
	tw.t.Helper()
	real := tw.settledCntlr(ptr)
	fake := tw.cntlrRound(tw.fake, ptr)
	tw.sameReply(step, real, fake)
	key := cntlrKey(testCluster, testCn, ptr.GetSpId(), ptr.GetCntlrId())
	tw.sameRows(step, "CntlrInfo", agentfake.CntlrConds(tw.held[key]),
		real.GetCntlrInfo(), fake.GetCntlrInfo())
}

// compareCn compares a round of the CN on both, the real one after a read.
func (tw *cnTwin) compareCn(step string) {
	tw.t.Helper()
	tw.cnRound(tw.real)
	tw.w.cn.h.s.reads.Wait()
	real := tw.cnRound(tw.real)
	tw.w.cn.h.s.reads.Wait()
	fake := tw.cnRound(tw.fake)
	tw.sameReply(step, real, fake)
	tw.sameRows(step, "CnInfo", agentfake.Conds{}, real.GetCnInfo(),
		fake.GetCnInfo())
}

// sameRows fails the step on every row the two infos differ in that
// agentfake.RealDiffs does not name.
func (tw *cnTwin) sameRows(step, infoName string, conds agentfake.Conds,
	real, fake any) {
	tw.t.Helper()
	for _, d := range agentfake.CompareRows(infoName, conds, real, fake) {
		if d.Allowed >= 0 {
			tw.seen[d.Allowed]++
			continue
		}
		tw.t.Errorf("%s: %s", step, d.Text)
	}
}

// rowStates is every row of info by key, as "STATUS REASON".
func rowStates(info any) map[string]string {
	out := make(map[string]string)
	for key, row := range agentfake.RowsOf(info) {
		out[key] = row.GetStatus().String() + " " + row.GetReason().String()
	}
	return out
}

// The second pool of the comparison: a pool of its own on the CN whose
// cntlr here is a standby, with a host-facing subsystem of its own.
const (
	twinSp    = 0x4a
	twinCntlr = 0x4b
	twinSs    = 0x52
	twinNs    = 0x53
	twinNqn   = "nqn.2026-12.io.test:second"
)

// twinPtr is the second pool's cntlr.
var twinPtr = testPtr(twinSp, twinCntlr)

// twinCnReq is the CN's syncup listing both cntlrs.
func twinCnReq(rev uint64) *pb.SyncupCnRequest {
	return cnReq(rev, testPtr(testSp, testCntlr), twinPtr)
}

// twinStandby is the second pool's standby request.
func twinStandby(rev, term uint64) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, false)
	req.CntlrPointer = twinPtr
	req.NqnToSubsystem = map[string]*pb.Subsystem{
		twinNqn: {SsId: twinSs, Serial: common.NvmeSerial(twinSs),
			Model: common.NvmeModel,
			NsList: []*pb.Namespace{{NsId: twinNs, NsIdx: 1,
				TdId: testTd, DevUuid: "0f9e8d7c-6b5a-4938-8271-605f4e3d2c1b",
				DevNguid: "0f9e8d7c6b5a49388271605f4e3d2c1b"}},
			AllowedHosts: []string{"nqn.2026-12.io.test:host"}},
	}
	return req
}

// twinPrimary is the primary's request of term at level, its pool's
// objects recorded created, every leg confirmed at the term.
func twinPrimary(rev, term uint64, level pb.SpLevel) *pb.SyncupCntlrRequest {
	req := fenceAll(cwPoolCreated(cntlrReq(rev, term, true)))
	req.SpLevel = level
	return req
}

// twinDemoted is the primary's standby request of term with release.
func twinDemoted(rev, term uint64, release pb.ReleaseMode) *pb.SyncupCntlrRequest {
	return cwStandby(rev, term, release)
}

// twinRepaired is req after the repair's finish: the new leg in the data
// group in place of the bad one, confirmed at the request's term.
func twinRepaired(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	grp := req.GetIdToSlice()[idKey(testSlice)].GetDataGrpList()[0]
	for i, l := range grp.GetLegList() {
		if l.GetLegId() == cwBadLeg {
			grp.LegList[i] = &pb.Leg{LegId: cwNewLeg, SideList: []*pb.Side{{
				SideId: cwNewSide, DnId: 0x31, Provisioned: true,
				NvmeTrConf: cwTr("4421")}}}
		}
	}
	delete(req.LegIdToFence, cwBadLeg)
	req.LegIdToFence[cwNewLeg] = &pb.Fence{Term: req.GetTerm(),
		HostNqn: cwHost(testCntlr, req.GetTerm())}
	return req
}

// The clone of the comparison: a volume twinCloneTd of the primary's pool
// cloned from the transfer of a source pool (clonesNewSource).
const (
	twinCloneTd = 0x42
	twinSrcPort = "4441"
)

// twinWithClone is req with a volume that is a clone of the source.
func twinWithClone(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: twinCloneTd,
		Size: clonesVolSize})
	req.CloneList = []*pb.Clone{{CloneId: clonesClone,
		SrcNqn: clonesXferNqn(), SrcNsIdx: 1, SrcSliceCnt: 1,
		SrcStripeUnit: clonesMiB, SrcClusterSize: clonesMiB,
		DstTdId:     twinCloneTd,
		HydrateConf: &pb.HydrateConf{Batch: 4, PauseMs: 1}}}
	req.CloneIdToSrcPaths = map[uint64]*pb.NvmeTrConfList{
		clonesClone: {NvmeTrConfList: []*pb.NvmeTrConf{
			clonesPath(twinSrcPort)}}}
	return req
}

// TestFakeAgentMatchesTheCnAgent drives both agents through a primary
// built and serving and a standby of another pool; the refusals of a
// cntlr the CN does not list, of a stale revision and of a stale term; the
// levels that hold the store and the clone back; a planned handover's HOLD
// and FLIP and the same cntlr promoted again at a higher term; a repair
// with a new leg; a clone held by the level, then hydrating; a restart of
// the node's dnv_tgt and the cntlr promoted again after it; and a cntlr
// the CN drops; comparing them at every step.
func TestFakeAgentMatchesTheCnAgent(t *testing.T) {
	tw := newCnTwin(t, cwNewLeg)
	w := tw.w
	w.fence(cwHost(testCntlr, 1))
	ptr := testPtr(testSp, testCntlr)
	tw.syncupCn("the CN", twinCnReq(1))
	tw.syncupCntlr("the primary", fenceAll(cntlrReq(1, 1, true)))
	tw.syncupCntlr("the standby", twinStandby(1, 1))
	tw.compareCntlr("the primary", ptr)
	tw.compareCntlr("the standby", twinPtr)
	tw.compareCn("the CN")

	// A cntlr the CN's syncup does not list is refused, and so is its
	// round.
	unlisted := twinStandby(1, 1)
	unlisted.CntlrPointer = testPtr(twinSp, 0x5f)
	unlisted.NqnToSubsystem = nil
	tw.syncupCntlr("a cntlr the CN does not list", unlisted)
	tw.sameReply("a round of a cntlr the CN does not list",
		tw.cntlrRound(tw.real, unlisted.CntlrPointer),
		tw.cntlrRound(tw.fake, unlisted.CntlrPointer))

	// The levels: read-only, then no store (the mirrors kept), then back.
	tw.syncupCntlr("read-only", twinPrimary(2, 1, pb.SpLevel_SP_LEVEL_READONLY))
	tw.compareCntlr("read-only", ptr)
	tw.syncupCntlr("no store", twinPrimary(3, 1, pb.SpLevel_SP_LEVEL_NO_STORE))
	tw.compareCntlr("no store", ptr)
	tw.syncupCntlr("read-write again", twinPrimary(4, 1,
		pb.SpLevel_SP_LEVEL_READWRITE))
	tw.compareCntlr("read-write again", ptr)

	// A syncup below the revision the cntlr holds is refused as stale, and
	// so is the CN's.
	tw.syncupCntlr("a stale syncup", twinPrimary(3, 1,
		pb.SpLevel_SP_LEVEL_READWRITE))
	tw.syncupCn("the CN at revision 2", twinCnReq(2))
	tw.syncupCn("a stale CN syncup", twinCnReq(1))
	tw.compareCn("the CN at revision 2")

	// A planned handover: HOLD at the new term, then FLIP; a request of
	// the old term is refused; the same cntlr promoted again at a higher
	// term.
	tw.syncupCntlr("HOLD", twinDemoted(5, 2, pb.ReleaseMode_RELEASE_MODE_HOLD))
	tw.compareCntlr("HOLD", ptr)
	tw.syncupCntlr("FLIP", twinDemoted(6, 2, pb.ReleaseMode_RELEASE_MODE_FLIP))
	tw.compareCntlr("FLIP", ptr)
	tw.syncupCntlr("a stale term", twinPrimary(7, 1,
		pb.SpLevel_SP_LEVEL_READWRITE))
	tw.compareCntlr("a stale term", ptr)
	w.fence(cwHost(testCntlr, 3))
	tw.syncupCntlr("promoted again", twinPrimary(8, 3,
		pb.SpLevel_SP_LEVEL_READWRITE))
	tw.compareCntlr("promoted again", ptr)

	// A repair: a new leg replaces a data leg.
	repair := func(rev uint64) *pb.SyncupCntlrRequest {
		req := cwRepairReq(rev)
		req.Term = 3
		req.Cntlr.PrimaryRevision = 3
		return fenceAll(req)
	}
	rep := repair(9)
	rep.LegIdToFence[cwNewLeg] = &pb.Fence{Term: 3,
		HostNqn: cwHost(testCntlr, 3)}
	tw.syncupCntlr("the repair", rep)
	if !cwReplaced(w, w.cn.h) {
		t.Fatalf("the replace did not end: %v", w.cn.mirrorLegs(testDataGrp))
	}
	tw.compareCntlr("the repair", ptr)
	tw.syncupCntlr("the repair's finish", twinRepaired(twinPrimary(10, 3,
		pb.SpLevel_SP_LEVEL_READWRITE)))
	tw.compareCntlr("the repair's finish", ptr)

	// A clone: declared at the level that holds it, then hydrating.
	clonesNewSource(t, w.cn.h, twinSrcPort, 1)
	tw.syncupCntlr("the held clone", twinWithClone(twinRepaired(
		twinPrimary(11, 3, pb.SpLevel_SP_LEVEL_NO_CLONE))))
	tw.compareCntlr("the held clone", ptr)
	tw.syncupCntlr("the clone", twinWithClone(twinRepaired(twinPrimary(12, 3,
		pb.SpLevel_SP_LEVEL_READWRITE))))
	tw.compareCntlr("the clone", ptr)

	// The node's dnv_tgt restarts: every stack of the node is lost.
	if err := w.cn.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	if err := tw.fa.Update(agentfake.CnKey, func(o *agentfake.Object) {
		o.DataPlaneRestarted = true
	}); err != nil {
		t.Fatal(err)
	}
	tw.compareCntlr("the primary after a restart of dnv_tgt", ptr)
	// A standby lost nothing it serves: sent again, it builds its host
	// side under the new instance and reports it as before the restart.
	tw.syncupCntlr("the standby after a restart of dnv_tgt", twinStandby(1, 1))
	tw.compareCntlr("the standby after a restart of dnv_tgt", twinPtr)
	tw.compareCn("the CN after a restart of dnv_tgt")

	// The pool has no other candidate: the same cntlr is promoted again
	// under a new term, and builds its stack again.
	w.fence(cwHost(testCntlr, 4))
	tw.syncupCntlr("promoted after the restart", twinRepaired(twinPrimary(13,
		4, pb.SpLevel_SP_LEVEL_READWRITE)))
	tw.compareCntlr("promoted after the restart", ptr)

	// The CN's syncup drops the standby: its syncups and rounds are
	// refused.
	tw.syncupCn("the standby dropped", cnReq(3, ptr))
	tw.sameReply("a round of the dropped cntlr",
		tw.cntlrRound(tw.real, twinPtr), tw.cntlrRound(tw.fake, twinPtr))
	tw.syncupCntlr("a syncup of the dropped cntlr", twinStandby(2, 1))
	tw.compareCntlr("the primary at the end", ptr)
	tw.compareCn("the CN at the end")

	for i, d := range agentfake.RealDiffs {
		if !slices.Contains([]string{"CntlrInfo", "CnInfo",
			"SyncupCntlrReply", "SyncupCnReply"}, d.Info) {
			continue
		}
		if tw.seen[i] == 0 {
			t.Errorf("agentfake.RealDiffs[%d] (%s %v, code %d) names no "+
				"difference this comparison meets", i, d.Info, d.Rows, d.Code)
		}
	}
}
