package cnagent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A waiter waits until its poll holds or its bound passes, then takes the
// cntlr's locks and commits only if still says the request and the state
// are those its wait began under; at most one runs per key; the process's
// end stops it without a commit.
func TestWaiterCommitsUnderLocksOnlyWhenStill(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 4, true))
	committed := make(chan bool, 2)
	var polls atomic.Int32
	job := waitJob{
		key:   waitKeyLease(testKey),
		cntlr: testKey,
		until: h.s.now().Add(time.Minute),
		every: time.Millisecond,
		poll:  func(context.Context) bool { return polls.Add(1) >= 3 },
		settle: func(p *pass, done bool) bool {
			if p.req.GetTerm() != 4 {
				return false
			}
			if !h.s.locks.Node().TryLock() {
				committed <- done
				return false
			}
			h.s.locks.Node().Unlock()
			t.Error("the commit runs without the node read lock")
			committed <- done
			return false
		},
	}
	if !h.s.spawnWaiter(job) {
		t.Fatal("no waiter started")
	}
	if done := <-committed; !done {
		t.Error("the poll's end is no done commit")
	}
	for h.s.waiting(testKey, job.key) {
		time.Sleep(time.Millisecond)
	}

	// A request at another term: the waiter ends without a commit.
	job.poll = nil
	job.until = h.s.now().Add(300 * time.Millisecond)
	if !h.s.spawnWaiter(job) {
		t.Fatal("no second waiter")
	}
	if h.s.spawnWaiter(job) {
		t.Error("a second waiter of one key started")
	}
	h.syncupCntlr(cntlrReq(3, 5, true))
	for h.s.waiting(testKey, job.key) {
		time.Sleep(time.Millisecond)
	}
	select {
	case <-committed:
		t.Error("a superseded wait committed")
	default:
	}

	// The process's end stops a waiter with no commit.
	job.until = h.s.now().Add(time.Hour)
	h.s.spawnWaiter(job)
	h.stop()
	select {
	case <-committed:
		t.Error("a stopped wait committed")
	default:
	}
}

// pollInCall polls inside the call until its condition holds or the
// in-call bound has passed since the poll began.
func TestPollInCall(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 4, true))
	p := h.pass()
	n := 0
	if !p.pollInCall(h.s.now(), time.Millisecond, func() bool {
		n++
		return n == 3
	}) {
		t.Error("a condition that holds is not seen")
	}
	begin := h.s.now()
	h.clock.advance(common.InCallPollBound)
	if p.pollInCall(begin, time.Millisecond, func() bool { return false }) {
		t.Error("a poll past its bound held")
	}
}

// The background tasks: one per name, stopped alone or by prefix, all at
// the end, none after.
func TestBgTasks(t *testing.T) {
	b := newBgTasks()
	ctx := context.Background()
	run := func(ctx context.Context) { <-ctx.Done() }
	if !b.start("cntlr/k/a", ctx, run) || b.start("cntlr/k/a", ctx, run) {
		t.Fatal("one task per name")
	}
	b.start("cntlr/k/b", ctx, run)
	b.start("other", ctx, run)
	if got := b.names("cntlr/k/"); len(got) != 2 {
		t.Errorf("names %v", got)
	}
	b.stop("cntlr/k/a")
	if b.running("cntlr/k/a") {
		t.Error("a stopped task runs")
	}
	b.stopPrefix("cntlr/")
	if b.running("cntlr/k/b") || !b.running("other") {
		t.Error("stopPrefix")
	}
	b.stopAll()
	b.wait()
	if b.start("late", ctx, run) {
		t.Error("a task started after the end")
	}
}

// The layers of each level and role (layersOf).
func TestLayersOf(t *testing.T) {
	all := layerSubsystem | layerNamespaces | layerLegs | layerMirrors |
		layerConcats | layerStores | layerBases | layerOptimized
	for _, tc := range []struct {
		level   pb.SpLevel
		primary bool
		want    layerSet
	}{
		{pb.SpLevel_SP_LEVEL_READWRITE, true, all | layerHydrate},
		{pb.SpLevel_SP_LEVEL_READONLY, true, all | layerHydrate},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, true, all},
		{pb.SpLevel_SP_LEVEL_NO_STORE, true, layerSubsystem | layerNamespaces | layerLegs | layerMirrors},
		{pb.SpLevel_SP_LEVEL_NO_MIRROR, true, layerSubsystem | layerNamespaces | layerLegs},
		{pb.SpLevel_SP_LEVEL_NO_MIGRATION, true, layerSubsystem | layerNamespaces | layerLegs},
		{pb.SpLevel_SP_LEVEL_NO_SIDE, true, layerSubsystem | layerNamespaces},
		{pb.SpLevel_SP_LEVEL_DISABLE, true, 0},
		{pb.SpLevel_SP_LEVEL_READWRITE, false, layerSubsystem | layerNamespaces},
		{pb.SpLevel_SP_LEVEL_DISABLE, false, 0},
	} {
		if got := layersOf(tc.primary, tc.level); got != tc.want {
			t.Errorf("%v primary %t: %b, want %b", tc.level, tc.primary,
				got, tc.want)
		}
	}
}

// The request's shape: slices by id, each slice's metadata group first,
// every leg with its role, a repair's and a migration's new legs joining
// (leaving under the abort flag) in place of the leg they replace, and the
// namespaces by NQN then index.
func TestRequestShape(t *testing.T) {
	req := cntlrReq(1, 1, true)
	req.IdToSlice[idKey(0x05)] = &pb.Slice{
		MetaGrpList: []*pb.Group{{GrpId: 0x61}},
		DataGrpList: []*pb.Group{{GrpId: 0x62, RepName: "r1",
			LegList: []*pb.Leg{{LegId: 0x71}, {LegId: 0x72,
				SideList: []*pb.Side{{SideId: 0x172}}}}}},
	}
	req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 9, GrpId: 0x62,
		NewLegList: []*pb.Leg{{LegId: 0x73}}, BadLegIdList: []uint64{0x71},
		TryToAbort: true}}
	req.NameToMigration = map[string]*pb.Migration{"m1": {SrcSideId: 0x172,
		NewLeg: &pb.Leg{LegId: 0x74}}}
	if ids := sliceIds(req); len(ids) != 2 || ids[0] != 0x05 ||
		ids[1] != testSlice {
		t.Errorf("slice ids %v", ids)
	}
	if g := allGroups(req); g[0].grp.GetGrpId() != 0x61 ||
		g[1].grp.GetGrpId() != 0x62 || g[2].grp.GetGrpId() != testMdGrp {
		t.Errorf("groups %v", g)
	}
	legs := map[uint64]legRef{}
	for _, l := range legsOf(req) {
		legs[l.leg.GetLegId()] = l
	}
	if l := legs[0x73]; l.role != pb.LegRole_LEG_ROLE_LEAVING ||
		l.replaces != 0x71 || l.repair != "r1" || l.grpId != 0x62 {
		t.Errorf("repair leg %+v", l)
	}
	if l := legs[0x74]; l.role != pb.LegRole_LEG_ROLE_JOINING ||
		l.replaces != 0x72 || l.migration != "m1" {
		t.Errorf("migration leg %+v", l)
	}
	if l := legs[0x21]; l.role != pb.LegRole_LEG_ROLE_MEMBER ||
		l.grpId != testMdGrp || l.sliceId != testSlice {
		t.Errorf("member leg %+v", l)
	}
	req.NqnToSubsystem["nqn.2026-12.io.test:a"] = &pb.Subsystem{SsId: 1,
		NsList: []*pb.Namespace{{NsId: 3, NsIdx: 2}, {NsId: 2, NsIdx: 1}}}
	refs := nsRefs(req)
	if len(refs) != 3 || refs[0].ns.GetNsId() != 2 || refs[1].ns.GetNsId() != 3 {
		t.Errorf("namespaces %v", refs)
	}
	if tdOf(req, testTd) == nil || tdOf(req, 1) != nil || cloneOfTd(req, testTd) != nil {
		t.Error("td lookups")
	}
}

// A shared host-facing NQN is built by the held request whose subsystem's
// serial the existing subsystem carries, else by the first cntlr key; the
// others are named.
func TestNqnOwner(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	other := testPtr(testSp+1, testCntlr+1)
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr), other))
	h.syncupCntlr(cntlrReq(2, 1, false))
	req2 := cntlrReq(2, 1, false)
	req2.CntlrPointer = other
	req2.NqnToSubsystem[testNqn].SsId = 0x99
	req2.NqnToSubsystem[testNqn].Serial = common.NvmeSerial(0x99)
	req2.NqnToSubsystem[testNqn].NsList[0].NsId = 0x98
	h.syncupCntlr(req2)
	otherKey := cntlrKey(testCluster, testCn, testSp+1, testCntlr+1)
	p := h.pass()
	owner, others := p.nqnOwner(testNqn)
	if owner != testKey || len(others) != 1 || others[0] != otherKey {
		t.Errorf("owner %s others %v", owner, others)
	}
	// Step 4 made the subsystem with the owner's serial; the node holds
	// the other request's instead.
	if err := h.client.NvmfDeleteSubsystem(h.ctx, testNqn); err != nil {
		t.Fatal(err)
	}
	if err := h.client.NvmfCreateSubsystem(h.ctx, tgt.NvmfCreateSubsystemParams{
		NQN: testNqn, SerialNumber: common.NvmeSerial(0x99),
		ModelNumber: common.NvmeModel}); err != nil {
		t.Fatal(err)
	}
	p = h.pass()
	if owner, _ := p.nqnOwner(testNqn); owner != otherKey {
		t.Errorf("owner %s, want the serial's %s", owner, otherKey)
	}
	info := p.finish()
	if row := info.GetSsIdToSubsystem()[testSs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || row.GetReason() !=
		pb.ResReason_RES_REASON_SHARED_NQN {
		t.Errorf("a shared NQN another cntlr builds: %v", row)
	}
}

// The pool's objects by name: this pool's on this CN, and its slice stores
// alone.
func TestPoolObjectsOf(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 1, true))
	otherPool := h.s.nf.GateName(testCluster, testCn, testSp+1, 1)
	if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
		Name: otherPool, NumBlocks: 16, BlockSize: 4096}); err != nil {
		t.Fatal(err)
	}
	o := h.pass().poolObjectsOf()
	if o.err != nil || len(o.gates) != 1 || o.gates[0] !=
		h.s.nf.GateName(testCluster, testCn, testSp, testNs) {
		t.Errorf("pool objects %+v", o)
	}
}
