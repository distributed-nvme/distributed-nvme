package cnagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The crash walks: the agent's process ends before, and after, each call
// of a converge that changes something, and a new process over the same
// dnv_tgt and the same local store gets the worker's next round. The end
// of the process is played whole: its root context is cancelled and its
// JSON-RPC client closed, so that no call of it reaches dnv_tgt after the
// end, and its OsClient refuses every write, so that it writes no store
// file after it. The call it ended at is then refused unapplied (the
// process ended before it) or applied and left unanswered (the process
// ended after it). Every walk converges, and no walk creates over
// something that exists: no object is made while it exists, and no make is
// refused but the walk's own.

// cwScenario is one converge a walk ends at each of its calls.
type cwScenario struct {
	name string
	// extra are legs the DN exports beyond the harness's.
	extra []uint64
	// setup brings the world to the converge's start.
	setup func(w *cwWorld)
	// converge is what the worker sends, run on the process h (which a walk
	// may end under it); codes are not judged and it fails no test.
	converge func(w *cwWorld, h *harness)
	// again is the worker's next round once the agent is back, and check
	// judges what the walk converged to.
	again func(w *cwWorld)
	check func(t *testing.T, w *cwWorld)
}

// cwPoolCreated is the request of the pool's creation once the worker
// recorded it: its groups, its store and its volume created.
func cwPoolCreated(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	for _, slice := range req.GetIdToSlice() {
		slice.StoreCreated = true
		for _, g := range groupsOf(slice) {
			g.Created = true
		}
	}
	for _, td := range req.GetTdList() {
		td.Created = true
	}
	return req
}

// cwBuild is the worker's bring-up of the harness's cntlr as the primary
// on the walk's CN: the CN's syncup listing it, its request, the lease
// wait.
func cwBuild(w *cwWorld, h *harness, req *pb.SyncupCntlrRequest) {
	w.cn.syncupCn(h, cnReq(1, testPtr(testSp, testCntlr)))
	cwSyncupCntlr(h, req)
	w.serveWait(h, testKey)
}

// cwConverged checks that the node's agent holds req's cntlr built and
// serving: a syncup of req again answers 0 with every row OK, the term
// served, and the listener optimized for the namespace's group.
func cwConverged(t *testing.T, c *cwNode,
	req *pb.SyncupCntlrRequest) *pb.CntlrInfo {
	t.Helper()
	reply := cwSyncupCntlr(c.h, req)
	if code(reply) != 0 {
		t.Errorf("the converged cntlr answers code %d: %s", code(reply),
			reply.GetAgentReply().GetDetails())
	}
	info := reply.GetCntlrInfo()
	if bad := cwBadRows(info); len(bad) > 0 {
		t.Errorf("rows not OK: %s", strings.Join(bad, "; "))
	}
	if info.GetTermServed() != req.GetTerm() {
		t.Errorf("term served %d, want %d", info.GetTermServed(),
			req.GetTerm())
	}
	if a := c.listenerAna(testNqn, 1); a != tgt.AnaOptimized {
		t.Errorf("the listener's group is %q", a)
	}
	return info
}

// cwOtherCnReq is the other CN's syncup listing the other cntlr.
func cwOtherCnReq(rev uint64) *pb.SyncupCnRequest {
	return &pb.SyncupCnRequest{ClusterId: testCluster, CnId: cwOtherCn,
		Revision: rev, CntlrPointerList: []*pb.CntlrPointer{
			testPtr(testSp, cwOtherCntlr)}}
}

// cwOtherBuilt adds the other CN and builds the pool there as the primary
// of term 1, served.
func cwOtherBuilt(w *cwWorld) {
	o := w.addOther()
	w.fence(cwHost(cwOtherCntlr, 1))
	o.syncupCn(o.h, cwOtherCnReq(1))
	cwSyncupCntlr(o.h, fenceAll(cwOtherReq(1, 1, true)))
	w.serveWait(o.h, cwOtherKey)
}

// cwStandby is the harness cntlr's standby request of term.
func cwStandby(rev, term uint64, release pb.ReleaseMode) *pb.SyncupCntlrRequest {
	req := cwPoolCreated(cntlrReq(rev, term, false))
	req.Release = release
	return req
}

// cwRelease is the worker's planned handover from the walk's CN to the
// other: HOLD at term 2 until the old primary reports it released, the
// fence round, the new primary's promotion until it serves, then FLIP. It
// goes on from the phase w.phase records (the worker stores it), and stops
// at a phase whose reply does not let it go on (the worker's next round
// goes on from there).
func cwRelease(w *cwWorld, h *harness) {
	if w.phase == 0 {
		r := cwSyncupCntlr(h, cwStandby(2, 2, pb.ReleaseMode_RELEASE_MODE_HOLD))
		if r.GetCntlrInfo().GetReleased() != 2 {
			return
		}
		w.phase = 1
	}
	if w.phase == 1 {
		w.fence(cwHost(cwOtherCntlr, 2))
		o := w.other
		r := cwSyncupCntlr(o.h, fenceAll(cwPoolCreated(cwOtherReq(2, 2, true))))
		if r.GetCntlrInfo().GetTermServed() != 2 &&
			!w.serveWait(o.h, cwOtherKey) {
			return
		}
		w.phase = 2
	}
	cwSyncupCntlr(h, cwStandby(3, 2, pb.ReleaseMode_RELEASE_MODE_FLIP))
}

// cwReleased checks that the node's agent holds its cntlr released to the
// standby shape at req's term: every gate with no base (or failing IO
// until its HOLD suspend's deadline drops its base), the listener
// inaccessible, no stack object of the pool left on the node, the term
// file at the term.
func cwReleased(t *testing.T, c *cwNode, req *pb.SyncupCntlrRequest) {
	t.Helper()
	reply := cwSyncupCntlr(c.h, req)
	if code(reply) != 0 {
		t.Errorf("the released cntlr answers code %d: %s", code(reply),
			reply.GetAgentReply().GetDetails())
	}
	info := reply.GetCntlrInfo()
	if bad := cwBadRows(info); len(bad) > 0 {
		t.Errorf("rows not OK: %s", strings.Join(bad, "; "))
	}
	for ns, gi := range info.GetNsIdToGateInfo() {
		// FLIP fails the queue at once (fail_all); a gate the HOLD
		// suspended drops its base at the suspend's deadline.
		if gi.GetState() != pb.GateState_GATE_STATE_NO_BASE &&
			(gi.GetState() != pb.GateState_GATE_STATE_SUSPENDED ||
				gi.GetMode() != pb.GateMode_GATE_MODE_FAIL_ALL) {
			t.Errorf("gate %d: %v", ns, gi)
		}
	}
	if info.GetStackLeft() {
		t.Error("stack left")
	}
	if a := c.listenerAna(testNqn, 1); a != tgt.AnaInaccessible {
		t.Errorf("the listener's group is %q", a)
	}
	objs := c.h.pass().poolObjectsOf()
	if left := objs.stack(); len(left) > 0 || objs.err != nil {
		t.Errorf("stack left on the node: %v (%v)", left, objs.err)
	}
	if tf := c.h.s.termOf(testKey); tf.GetTerm() != req.GetTerm() {
		t.Errorf("term file %v", tf)
	}
}

// cwNoCreate fails the test on a create of a mirror or a store on f: a
// node that takes a pool over starts and loads what its legs hold.
func cwNoCreate(t *testing.T, f *tgtfake.Fake) {
	t.Helper()
	for _, c := range f.Calls() {
		if c.Method == tgt.MethodDnvMirrorCreate ||
			c.Method == tgt.MethodBdevLvolCreateLvstore ||
			c.Method == tgt.MethodBdevLvolCreate {
			t.Errorf("a create on a node that takes over: %s %s", c.Method,
				c.Params)
		}
	}
}

// The repair of the leg-replace scenario: the data group's leg cwBadLeg
// replaced by a new leg cwNewLeg on the same DN.
const (
	cwRepair  = "rep"
	cwRepId   = 0x70
	cwBadLeg  = 0x24
	cwNewLeg  = 0x25
	cwNewSide = 0x125
)

// cwRepairReq is the primary's request of term 1 with the repair of
// cwBadLeg by cwNewLeg, the new leg confirmed at the term.
func cwRepairReq(rev uint64) *pb.SyncupCntlrRequest {
	req := fenceAll(cwPoolCreated(cntlrReq(rev, 1, true)))
	slice := req.GetIdToSlice()[idKey(testSlice)]
	slice.GetDataGrpList()[0].RepName = cwRepair
	newLeg := &pb.Leg{LegId: cwNewLeg, SideList: []*pb.Side{{
		SideId: cwNewSide, DnId: 0x31, Provisioned: true,
		NvmeTrConf: cwTr("4421")}}}
	req.NameToRepair = map[string]*pb.Repair{cwRepair: {RepId: cwRepId,
		GrpId: testDataGrp, NewLegList: []*pb.Leg{newLeg},
		BadLegIdList: []uint64{cwBadLeg}, SliceId: testSlice}}
	req.LegIdToFence[cwNewLeg] = &pb.Fence{Term: 1,
		HostNqn: cwHost(testCntlr, 1)}
	return req
}

// mirrorLegs are the slots of the node's mirror of group grp that hold a
// leg, by leg bdev, as their state; nil when the node lists no such
// mirror.
func (c *cwNode) mirrorLegs(grp uint64) map[string]string {
	nf := common.NewNameFmt("")
	raw, err := c.fake.Invoke(tgt.MethodDnvMirrorGet, map[string]any{
		"name": nf.MirrorName(testCluster, testCn, testSp, grp)})
	if err != nil {
		return nil
	}
	var st []tgt.MirrorStatus
	if err := json.Unmarshal(raw, &st); err != nil || len(st) != 1 {
		return nil
	}
	out := map[string]string{}
	for _, l := range st[0].Legs {
		if l.Bdev != "" {
			out[l.Bdev] = l.State
		}
	}
	return out
}

// cwLegBdev is the walk's CN's bdev of leg id.
func cwLegBdev(id uint64) string {
	return common.NewNameFmt("").LegBdevName(testCluster, testCn, testSp, id)
}

// cwReplaced waits until the data group's mirror on the walk's CN holds
// the new leg healthy and the bad leg no more (the fill ends once the data
// bitmap is answered), or h's process ended.
func cwReplaced(w *cwWorld, h *harness) bool {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		legs := w.cn.mirrorLegs(testDataGrp)
		_, bad := legs[cwLegBdev(cwBadLeg)]
		if legs[cwLegBdev(cwNewLeg)] == tgt.LegHealthy && !bad {
			return true
		}
		if h.ctx.Err() != nil {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

// cwSnapTd is the snapshot volume of the snapshot scenario, of origin
// testTd.
const cwSnapTd = 0x41

// cwSnapReq is the primary's request of term 1 with a snapshot volume of
// the harness's volume, created (the worker recorded the take) or not.
func cwSnapReq(rev uint64, created bool) *pb.SyncupCntlrRequest {
	req := fenceAll(cwPoolCreated(cntlrReq(rev, 1, true)))
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: cwSnapTd,
		Size: 64 << 20, OriginTdId: testTd, Created: created})
	return req
}

// lvols are the node's lvols of the harness's slice store, by name.
func (c *cwNode) lvols() map[string]tgt.Lvol {
	c.w.t.Helper()
	lvs := common.NewNameFmt("").SliceStoreName(testCluster, testSp,
		testSlice)
	raw, err := c.fake.Invoke(tgt.MethodBdevLvolGetLvols,
		tgt.BdevLvolGetLvolsParams{LvsName: lvs})
	if err != nil {
		c.w.t.Fatal(err)
	}
	var list []tgt.Lvol
	if err := json.Unmarshal(raw, &list); err != nil {
		c.w.t.Fatal(err)
	}
	out := map[string]tgt.Lvol{}
	for _, l := range list {
		out[l.Name] = l
	}
	return out
}

// cwGatesActive fails the test unless every namespace's gate of info is
// active: no barrier left suspended.
func cwGatesActive(t *testing.T, info *pb.CntlrInfo) {
	t.Helper()
	for ns, gi := range info.GetNsIdToGateInfo() {
		if gi.GetState() != pb.GateState_GATE_STATE_ACTIVE {
			t.Errorf("gate %d: %v", ns, gi)
		}
	}
}

// cwSrcPort is the clone scenario's source cntlr's listener port.
const cwSrcPort = "4440"

// cwCloneReq is the pool's creation with its volume a clone of the source
// pool's transfer (clonesReq), confirmed at term 1; parented is the clone
// record's flag (the worker sets it once a reply shows the clone's lvols
// esnap clones).
func cwCloneReq(parented bool) *pb.SyncupCntlrRequest {
	req := clonesReq(1, cwSrcPort)
	req.CloneList[0].Parented = parented
	return fenceAll(req)
}

// cwHydrated waits until the clone's hydrator on h's agent found nothing
// left to copy (or the clone is detached), or h's process ended.
func cwHydrated(h *harness) bool {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		if st := h.held(); st != nil {
			if hy := clonesHydrator(h, st); hy != nil && hy.status().hydrated ||
				clonesInfo(st).GetDetached() {
				return true
			}
		}
		if h.ctx.Err() != nil {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

// cwGrace is how far the clock moves for the sweep's grace to pass.
const cwGrace = common.OrphanGrace + time.Second

// cwAgainOnLeftover is the worker's next syncup of req while h's agent
// answers a leftover: the clock moved past the sweep's grace first.
func cwAgainOnLeftover(w *cwWorld, h *harness, req *pb.SyncupCntlrRequest) {
	for range 3 {
		if code(cwSyncupCntlr(h, req)) != common.ReplyCodeLeftover {
			return
		}
		w.clock.advance(cwGrace)
	}
}

// cwClone is the worker's bring-up of the clone: the pool's creation, its
// lease wait, the hydration, and the syncup whose converge detaches the
// clone once the verdict says it is hydrated. The worker's record of the
// clone carries parented from the hydration on (w.phase 1): the build's
// reply showed the clone's lvols esnap clones, and the detach needs it.
func cwClone(w *cwWorld, h *harness) {
	cwBuild(w, h, cwCloneReq(w.phase > 0))
	if cwHydrated(h) {
		w.phase = 1
		cwSyncupCntlr(h, cwCloneReq(true))
	}
}

var cwScenarios = []cwScenario{
	{
		name:  "pool create",
		setup: func(w *cwWorld) { w.fence(cwHost(testCntlr, 1)) },
		converge: func(w *cwWorld, h *harness) {
			cwBuild(w, h, fenceAll(cntlrReq(1, 1, true)))
		},
		again: func(w *cwWorld) {
			// The worker's record may hold nothing created: the same
			// request again.
			cwBuild(w, w.cn.h, fenceAll(cntlrReq(1, 1, true)))
		},
		check: func(t *testing.T, w *cwWorld) {
			cwConverged(t, w.cn, fenceAll(cntlrReq(1, 1, true)))
		},
	},
	{
		name: "takeover",
		setup: func(w *cwWorld) {
			cwOtherBuilt(w)
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwSyncupCntlr(w.cn.h, cwStandby(1, 1, pb.ReleaseMode_RELEASE_MODE_NONE))
			// The primary's node crashes; the worker fences the pool for
			// the new primary's host of term 2.
			w.other.kill()
			w.other.reap()
			w.other.fake.Stop(false)
			w.fence(cwHost(testCntlr, 2))
		},
		converge: func(w *cwWorld, h *harness) {
			cwSyncupCntlr(h, fenceAll(cwPoolCreated(cntlrReq(2, 2, true))))
			w.serveWait(h, testKey)
		},
		again: func(w *cwWorld) {
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwSyncupCntlr(w.cn.h, fenceAll(cwPoolCreated(cntlrReq(2, 2, true))))
			w.serveWait(w.cn.h, testKey)
		},
		check: func(t *testing.T, w *cwWorld) {
			cwConverged(t, w.cn,
				fenceAll(cwPoolCreated(cntlrReq(2, 2, true))))
			cwNoCreate(t, w.cn.fake)
		},
	},
	{
		name: "handover from this node",
		setup: func(w *cwWorld) {
			w.fence(cwHost(testCntlr, 1))
			cwBuild(w, w.cn.h, fenceAll(cntlrReq(1, 1, true)))
			o := w.addOther()
			o.syncupCn(o.h, cwOtherCnReq(1))
			cwSyncupCntlr(o.h, cwFor(cwStandby(1, 1,
				pb.ReleaseMode_RELEASE_MODE_NONE), cwOtherCn, cwOtherCntlr, 1,
				cwTr("4430")))
		},
		converge: cwRelease,
		again: func(w *cwWorld) {
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwRelease(w, w.cn.h)
		},
		check: func(t *testing.T, w *cwWorld) {
			if w.phase != 2 {
				t.Fatalf("the handover stopped at phase %d", w.phase)
			}
			cwReleased(t, w.cn, cwStandby(3, 2, pb.ReleaseMode_RELEASE_MODE_FLIP))
			cwConverged(t, w.other,
				fenceAll(cwPoolCreated(cwOtherReq(2, 2, true))))
			cwNoCreate(t, w.other.fake)
			cwNoMakeOver(t, w.other.fake, 0)
		},
	},
	{
		name: "handover to this node",
		setup: func(w *cwWorld) {
			cwOtherBuilt(w)
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwSyncupCntlr(w.cn.h, cwStandby(1, 1, pb.ReleaseMode_RELEASE_MODE_NONE))
			o := w.other
			r := cwSyncupCntlr(o.h, cwFor(cwStandby(2, 2,
				pb.ReleaseMode_RELEASE_MODE_HOLD), cwOtherCn, cwOtherCntlr, 1,
				cwTr("4430")))
			if r.GetCntlrInfo().GetReleased() != 2 {
				w.t.Fatalf("the old primary did not release: %v", r)
			}
			w.fence(cwHost(testCntlr, 2))
		},
		converge: func(w *cwWorld, h *harness) {
			cwSyncupCntlr(h, fenceAll(cwPoolCreated(cntlrReq(2, 2, true))))
			w.serveWait(h, testKey)
		},
		again: func(w *cwWorld) {
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwSyncupCntlr(w.cn.h, fenceAll(cwPoolCreated(cntlrReq(2, 2, true))))
			w.serveWait(w.cn.h, testKey)
		},
		check: func(t *testing.T, w *cwWorld) {
			cwConverged(t, w.cn,
				fenceAll(cwPoolCreated(cntlrReq(2, 2, true))))
			cwNoCreate(t, w.cn.fake)
			o := w.other
			cwSyncupCntlr(o.h, cwFor(cwStandby(3, 2,
				pb.ReleaseMode_RELEASE_MODE_FLIP), cwOtherCn, cwOtherCntlr, 1,
				cwTr("4430")))
		},
	},
	{
		name:  "leg replace",
		extra: []uint64{cwNewLeg},
		setup: func(w *cwWorld) {
			w.fence(cwHost(testCntlr, 1))
			cwBuild(w, w.cn.h, fenceAll(cntlrReq(1, 1, true)))
		},
		converge: func(w *cwWorld, h *harness) {
			cwSyncupCntlr(h, cwRepairReq(2))
			cwReplaced(w, h)
		},
		again: func(w *cwWorld) {
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwSyncupCntlr(w.cn.h, cwRepairReq(2))
			if !cwReplaced(w, w.cn.h) {
				w.t.Errorf("the replace did not end: %v",
					w.cn.mirrorLegs(testDataGrp))
			}
		},
		check: func(t *testing.T, w *cwWorld) {
			info := cwConverged(t, w.cn, cwRepairReq(2))
			if ri := info.GetRepIdToRepairInfo()[cwRepId]; !ri.GetStarted() ||
				!ri.GetWhole() || ri.GetRefusal() != "" {
				t.Errorf("repair %v", ri)
			}
			legs := w.cn.mirrorLegs(testDataGrp)
			if len(legs) != 2 || legs[cwLegBdev(0x23)] != tgt.LegHealthy {
				t.Errorf("the data mirror's legs %v", legs)
			}
		},
	},
	{
		name: "snapshot",
		setup: func(w *cwWorld) {
			w.fence(cwHost(testCntlr, 1))
			cwBuild(w, w.cn.h, fenceAll(cntlrReq(1, 1, true)))
		},
		converge: func(w *cwWorld, h *harness) {
			cwSyncupCntlr(h, cwSnapReq(2, false))
		},
		again: func(w *cwWorld) {
			w.cn.syncupCn(w.cn.h, cnReq(1, testPtr(testSp, testCntlr)))
			cwSyncupCntlr(w.cn.h, cwSnapReq(2, false))
		},
		check: func(t *testing.T, w *cwWorld) {
			info := cwConverged(t, w.cn, cwSnapReq(2, false))
			cwGatesActive(t, info)
			lvols := w.cn.lvols()
			nf := common.NewNameFmt("")
			cb := lvols[nf.SnapshotLvolName(cwSnapTd)]
			vol := lvols[nf.VolumeLvolName(cwSnapTd)]
			if !cb.IsSnapshot || !vol.IsClone {
				t.Errorf("the take: snapshot %+v, volume %+v", cb, vol)
			}
			// The worker records the take; the snapshot volume stands.
			cwConverged(t, w.cn, cwSnapReq(3, true))
		},
	},
	{
		name: "clone",
		setup: func(w *cwWorld) {
			w.fence(cwHost(testCntlr, 1))
			clonesNewSource(w.t, w.cn.h, cwSrcPort, 1)
		},
		converge: cwClone,
		again: func(w *cwWorld) {
			cwClone(w, w.cn.h)
			// A clone source a restarted agent finds detached is an
			// orphan of this process: its removal waits the sweep's
			// grace, and the worker sends again on the leftover.
			cwAgainOnLeftover(w, w.cn.h, cwCloneReq(true))
		},
		check: func(t *testing.T, w *cwWorld) {
			info := cwConverged(t, w.cn, cwCloneReq(true))
			if ci := info.GetCloneIdToCloneInfo()[clonesClone]; !ci.GetDetached() {
				t.Errorf("clone %v", ci)
			}
			for name, l := range w.cn.lvols() {
				if l.IsEsnapClone {
					t.Errorf("lvol %s still reads its source", name)
				}
			}
		},
	},
}

// cwMutatingSteps runs a scenario once and lists its converge's calls that
// change something, each as its method and its count among the calls of
// that method.
func cwMutatingSteps(t *testing.T, sc cwScenario) [][2]any {
	t.Helper()
	w := newCwWorld(t, sc.extra...)
	sc.setup(w)
	mark := cwLastSeq(w.cn.fake)
	sc.converge(w, w.cn.h)
	seen := map[string]int{}
	var steps [][2]any
	for _, c := range w.cn.fake.Calls() {
		if c.Seq > mark && c.Mutating() {
			seen[c.Method]++
			steps = append(steps, [2]any{c.Method, seen[c.Method]})
		}
	}
	return steps
}

// cwLastSeq is the number of the fake's last call, 0 for none.
func cwLastSeq(f *tgtfake.Fake) int {
	calls := f.Calls()
	if len(calls) == 0 {
		return 0
	}
	return calls[len(calls)-1].Seq
}

// TestCrashWalks ends the agent's process before and after every call that
// changes something of each scenario's converge, restarts it over the same
// dnv_tgt and local store, and sends the worker's next round.
func TestCrashWalks(t *testing.T) {
	for _, sc := range cwScenarios {
		steps := cwMutatingSteps(t, sc)
		if len(steps) == 0 {
			t.Fatalf("%s: a converge of no call", sc.name)
		}
		for _, step := range steps {
			method, nth := step[0].(string), step[1].(int)
			for _, applied := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s#%d applied=%v", sc.name, method,
					nth, applied)
				t.Run(name, func(t *testing.T) {
					cwWalk(t, sc, method, nth, applied)
				})
			}
		}
	}
}

// cwWalk is one walk: the process ends at the nth call of method of the
// scenario's converge.
func cwWalk(t *testing.T, sc cwScenario, method string, nth int,
	applied bool) {
	w := newCwWorld(t, sc.extra...)
	sc.setup(w)
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	count := 0
	// held is the held call's params: the calls of a step that runs at
	// once (the legs' attaches) are in flight together, and the walk's
	// own call is the one held.
	var held json.RawMessage
	ft := tgtfake.Fault{Method: method, Times: 1, Hold: hold,
		Match: func(params json.RawMessage) bool {
			count++
			if count == nth {
				held = params
				return true
			}
			return false
		}}
	if applied {
		ft.NoAnswer = true
	} else {
		ft.Code = -int(syscall.EIO)
	}
	ref := w.cn.fake.AddFault(ft)
	h := w.cn.h
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc.converge(w, h)
	}()
	select {
	case <-hold.Reached():
	case <-done:
		t.Fatalf("the converge ended before its call %s#%d", method, nth)
	case <-time.After(30 * time.Second):
		t.Fatalf("the converge never reached its call %s#%d", method, nth)
	}
	seq := 0
	for _, c := range w.cn.fake.Calls() {
		if c.Method == method && !c.Answered && bytes.Equal(c.Params, held) {
			seq = c.Seq
		}
	}
	// The process ends: nothing of it reaches dnv_tgt or the store after
	// this.
	w.cn.kill()
	hold.Release()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the ended process's converge never ended")
	}
	w.cn.reap()
	ref.Remove()
	// The held call, and any call the process sent with it, goes on in
	// dnv_tgt after the process ended: the next process starts once
	// dnv_tgt is done with them, as a restart that finds their effects,
	// not one that races them.
	cwIdle(t, w.cn.fake)
	if applied {
		// An applied call left unanswered is no refusal of the walk.
		seq = -1
	}
	w.cn.start()
	sc.again(w)
	sc.check(t, w)
	cwNoMakeOver(t, w.cn.fake, seq)
	if t.Failed() {
		t.Logf("calls that change something: %s", strings.Join(
			tgtfake.Methods(w.cn.fake.Mutations()), " "))
	}
}

// cwIdle waits until the fake has no client and is done with every call
// it received (tgtfake.Fake.Idle).
func cwIdle(t *testing.T, f *tgtfake.Fake) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !f.Idle() {
		if time.Now().After(deadline) {
			t.Fatal("dnv_tgt never ended the calls of the ended process")
		}
		time.Sleep(time.Millisecond)
	}
}

// cwObject names the object a call makes (made) or removes (gone, as key
// prefixes), in the dnv_tgt instance it ran in; both empty for a call
// that does neither.
func cwObject(c tgtfake.Call) (made string, gone []string) {
	var p map[string]any
	_ = json.Unmarshal(c.Params, &p)
	str := func(k string) string { s, _ := p[k].(string); return s }
	lvsOf := func(alias string) string {
		lvs, _, _ := strings.Cut(alias, "/")
		return lvs
	}
	in := c.Instance + " "
	switch c.Method {
	case tgt.MethodBdevNvmeAttachController:
		return in + "ctrlr " + str("name"), nil
	case tgt.MethodBdevNvmeDetachController:
		return "", []string{in + "ctrlr " + str("name")}
	case tgt.MethodDnvMirrorCreate, tgt.MethodDnvMirrorStart,
		tgt.MethodDnvConcatCreate, tgt.MethodDnvStripeCreate,
		tgt.MethodDnvStripeViewCreate, tgt.MethodDnvGateCreate:
		return in + "bdev " + str("name"), nil
	case tgt.MethodDnvMirrorDelete, tgt.MethodDnvMirrorStop,
		tgt.MethodDnvConcatDelete, tgt.MethodDnvStripeDelete,
		tgt.MethodDnvStripeViewDelete, tgt.MethodDnvGateDelete:
		return "", []string{in + "bdev " + str("name")}
	case tgt.MethodBdevLvolCreateLvstore:
		return in + "lvs " + str("lvs_name"), nil
	case tgt.MethodBdevLvolUnloadLvstore, tgt.MethodBdevLvolDeleteLvstore:
		return "", []string{in + "lvs " + str("lvs_name"),
			in + "lvol " + str("lvs_name") + "/"}
	case tgt.MethodBdevLvolCreate:
		return in + "lvol " + str("lvs_name") + "/" + str("lvol_name"), nil
	case tgt.MethodBdevLvolSnapshot:
		return in + "lvol " + lvsOf(str("lvol_name")) + "/" +
			str("snapshot_name"), nil
	case tgt.MethodBdevLvolClone:
		return in + "lvol " + lvsOf(str("snapshot_name")) + "/" +
			str("clone_name"), nil
	case tgt.MethodBdevLvolCloneBdev:
		return in + "lvol " + str("lvs_name") + "/" + str("clone_name"), nil
	case tgt.MethodBdevLvolDelete:
		return "", []string{in + "lvol " + str("name")}
	case tgt.MethodNvmfCreateSubsystem:
		return in + "ss " + str("nqn"), nil
	case tgt.MethodNvmfDeleteSubsystem:
		return "", []string{in + "ss " + str("nqn"), in + "ns " + str("nqn") +
			" ", in + "listener " + str("nqn") + " "}
	case tgt.MethodNvmfSubsystemAddNs:
		ns, _ := p["namespace"].(map[string]any)
		return in + fmt.Sprintf("ns %s %v", str("nqn"), ns["nsid"]), nil
	case tgt.MethodNvmfSubsystemRemoveNs:
		return "", []string{in + fmt.Sprintf("ns %s %v", str("nqn"),
			p["nsid"])}
	case tgt.MethodNvmfSubsystemAddListener, tgt.MethodNvmfSubsystemRemoveListener:
		a, _ := p["listen_address"].(map[string]any)
		key := in + fmt.Sprintf("listener %s %v:%v", str("nqn"), a["traddr"],
			a["trsvcid"])
		if c.Method == tgt.MethodNvmfSubsystemAddListener {
			return key, nil
		}
		return "", []string{key}
	}
	return "", nil
}

// cwCreates are the methods that create an object (or put a leg into a
// mirror): never refused in a walk but at the walk's own call. A start
// (non-destructive) and a load (which answers "no store" on a slice not
// created yet) are judged by cwObject's existence rule alone.
var cwCreates = map[string]bool{
	tgt.MethodBdevNvmeAttachController: true,
	tgt.MethodDnvMirrorCreate:          true,
	tgt.MethodDnvConcatCreate:          true,
	tgt.MethodBdevLvolCreateLvstore:    true,
	tgt.MethodBdevLvolCreate:           true,
	tgt.MethodBdevLvolSnapshot:         true,
	tgt.MethodBdevLvolClone:            true,
	tgt.MethodBdevLvolCloneBdev:        true,
	tgt.MethodDnvStripeCreate:          true,
	tgt.MethodDnvStripeViewCreate:      true,
	tgt.MethodDnvGateCreate:            true,
	tgt.MethodNvmfCreateSubsystem:      true,
	tgt.MethodNvmfSubsystemAddNs:       true,
	tgt.MethodNvmfSubsystemAddListener: true,
	tgt.MethodDnvMirrorAddLeg:          true,
	tgt.MethodDnvMirrorReplaceLeg:      true,
}

// cwNoMakeOver fails the walk on an object made while it exists, and on a
// create that dnv_tgt refused, but the walk's own call (seq).
func cwNoMakeOver(t *testing.T, f *tgtfake.Fake, seq int) {
	t.Helper()
	exists := map[string]bool{}
	for _, c := range f.Calls() {
		made, gone := cwObject(c)
		if c.Code != 0 {
			if cwCreates[c.Method] && c.Seq != seq {
				t.Errorf("a create refused (over something that exists?): "+
					"%s %s (code %d)", c.Method, c.Params, c.Code)
			}
			continue
		}
		for _, prefix := range gone {
			for key := range exists {
				if key == prefix || strings.HasSuffix(prefix, " ") &&
					strings.HasPrefix(key, prefix) ||
					strings.HasSuffix(prefix, "/") &&
						strings.HasPrefix(key, prefix) {
					delete(exists, key)
				}
			}
		}
		if made == "" {
			continue
		}
		if exists[made] {
			t.Errorf("made while it exists: %s %s", c.Method, c.Params)
		}
		exists[made] = true
	}
}
