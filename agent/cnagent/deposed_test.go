package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The lifecycle's tests build a primary's stack on the fake with dnv_tgt's
// own calls (lcBuild), as the build steps leave it, so that each rule of the
// term, the release, the serving and the sweep is tested on the node's
// objects alone.

// lcHarness is a started harness whose fence watch never runs on its own
// (a test runs its rounds), and whose waits of less than a minute wake
// every few milliseconds, so that a test that moves the clock sees a
// waiter end at once.
func lcHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.fenceInterval = time.Hour
	h.s.sleep = func(ctx context.Context, d time.Duration) error {
		if d < time.Minute {
			d = min(d, 2*time.Millisecond)
		}
		return agent.SleepCtx(ctx, d)
	}
	h.start()
	return h
}

// lcHold makes req the harness cntlr's held request, as the intake does,
// with no converge: the CN listing the cntlr, the request, its receipt now
// and the confirmations it carries timed by it.
func lcHold(h *harness, req *pb.SyncupCntlrRequest) *cntlrState {
	h.t.Helper()
	if h.s.getCn(cnKey(testCluster, testCn)) == nil {
		h.s.putCn(cnKey(testCluster, testCn),
			newCnState(cnReq(1, testPtr(testSp, testCntlr))))
	}
	st := h.s.getCntlr(testKey)
	if st == nil {
		st = newCntlrState(req)
		h.s.putCntlr(testKey, st)
	}
	st.req.Store(req)
	st.receipt = h.s.now()
	h.s.noteConfirmations(st, req, st.receipt)
	return st
}

// lcStack names the objects lcBuild makes.
type lcStack struct {
	ctrlrs   []string
	mirrors  []string // the metadata group's first
	concat   string
	store    string
	lvol     string // its alias
	lvolUuid string
	gate     string
	group    string
}

// lcNames are the harness pool's object names on its node.
func lcNames(h *harness) lcStack {
	nf := h.s.nf
	st := lcStack{
		concat: nf.ConcatName(testCluster, testCn, testSp, testSlice),
		store:  nf.SliceStoreName(testCluster, testSp, testSlice),
		lvol:   nf.VolumeAlias(testCluster, testSp, testSlice, testTd),
		gate:   nf.GateName(testCluster, testCn, testSp, testNs),
		group:  nf.LeaseGroupName(testCluster, testSp),
	}
	for _, g := range []uint64{testMdGrp, testDataGrp} {
		st.mirrors = append(st.mirrors, nf.MirrorName(testCluster, testCn, testSp, g))
		for _, l := range testLegs[g] {
			st.ctrlrs = append(st.ctrlrs, nf.LegCtrlrName(testCluster, testCn, testSp, l))
		}
	}
	return st
}

// lcBuild makes the harness pool's whole primary stack at term on the
// fake: a controller per leg over a drive of the node's media, a mirror
// per group, the slice's concat and store, the volume's lvol, and the
// host side (makeHostSide, its listener in ana) with the namespace's gate
// on the lvol, following the pool's lease at term. clean starts each
// mirror again after an orderly stop, so that it reports a clean start.
func lcBuild(h *harness, term uint64, ana string, clean bool) lcStack {
	h.t.Helper()
	st := lcNames(h)
	c := h.client
	must := func(what string, err error) {
		h.t.Helper()
		if err != nil {
			h.t.Fatalf("%s: %v", what, err)
		}
	}
	legBdevs := map[uint64][]string{}
	i := 0
	for _, g := range []uint64{testMdGrp, testDataGrp} {
		for _, l := range testLegs[g] {
			bdf := fmt.Sprintf("0000:00:%02x.0", 0x10+i)
			h.fake.Media().AddDrive(bdf, 256<<20, 4096)
			_, err := c.BdevNvmeAttachController(h.ctx, tgt.BdevNvmeAttachControllerParams{
				Name: st.ctrlrs[i], Trtype: "PCIe", Traddr: bdf})
			must("attach "+st.ctrlrs[i], err)
			legBdevs[g] = append(legBdevs[g], h.s.nf.LegBdevName(testCluster,
				testCn, testSp, l))
			i++
		}
	}
	sizes := map[uint64]uint64{testMdGrp: 16 << 20, testDataGrp: 64 << 20}
	for i, g := range []uint64{testMdGrp, testDataGrp} {
		_, err := c.DnvMirrorCreate(h.ctx, tgt.DnvMirrorCreateParams{
			Name: st.mirrors[i], Legs: legBdevs[g], RegionSize: 8 << 20,
			Term: term, LeaseGroup: st.group, Size: sizes[g],
			LeaseMs: 4000, DeadlineMs: 2000})
		must("create "+st.mirrors[i], err)
		if clean {
			must("stop "+st.mirrors[i], c.DnvMirrorStop(h.ctx, st.mirrors[i]))
			_, err = c.DnvMirrorStart(h.ctx, tgt.DnvMirrorStartParams{
				Name: st.mirrors[i], Legs: legBdevs[g], Term: term,
				LeaseGroup: st.group, LeaseMs: 4000, DeadlineMs: 2000})
			must("start "+st.mirrors[i], err)
		}
	}
	_, err := c.DnvConcatCreate(h.ctx, tgt.DnvConcatCreateParams{
		Name: st.concat, Members: st.mirrors, Alignment: 8 << 20})
	must("concat", err)
	_, err = c.BdevLvolCreateLvstore(h.ctx, tgt.BdevLvolCreateLvstoreParams{
		BdevName: st.concat, LvsName: st.store, ClusterSz: 1 << 20,
		ClearMethod: "none"})
	must("store", err)
	st.lvolUuid, err = c.BdevLvolCreate(h.ctx, tgt.BdevLvolCreateParams{
		LvolName: h.s.nf.VolumeLvolName(testTd), SizeInMib: 64,
		ThinProvision: true, LvsName: st.store})
	must("lvol", err)
	h.makeHostSide(ana)
	must("attach the gate", c.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
		Name: st.gate, Base: st.lvolUuid}))
	_, err = c.DnvGateSetLease(h.ctx, tgt.DnvGateSetLeaseParams{Name: st.gate,
		LeaseGroup: st.group, LeaseTerm: &term})
	must("the gate's lease", err)
	h.fake.ResetCalls()
	return st
}

// lcPrimaryReq is the harness request of a primary at term with every leg
// confirmed at the term.
func lcPrimaryReq(rev, term uint64) *pb.SyncupCntlrRequest {
	return fenceAll(cntlrReq(rev, term, true))
}

// lcMutations are the methods of the mutating calls the fake received
// since the last ResetCalls, in order.
func lcMutations(h *harness) []string {
	return tgtfake.Methods(h.fake.Mutations())
}

// lcCalls are the calls of method the fake received, with their params.
func lcCalls(h *harness, method string) []tgtfake.Call {
	var out []tgtfake.Call
	for _, c := range h.fake.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// lcParam decodes one field of a call's params.
func lcParam(c tgtfake.Call, field string) any {
	var m map[string]any
	_ = json.Unmarshal(c.Params, &m)
	return m[field]
}

// lcIndex is the index of the first method in calls, -1 when absent.
func lcIndex(calls []string, method string) int {
	return slices.Index(calls, method)
}

// lcLeft lists which of the stack's objects the node still holds, by kind.
func lcLeft(h *harness, st lcStack) []string {
	h.t.Helper()
	pr := NewProbe(h.ctx, h.client)
	var out []string
	for _, c := range st.ctrlrs {
		if x, _ := pr.Ctrlr(c); x != nil {
			out = append(out, "ctrlr")
			break
		}
	}
	for _, m := range st.mirrors {
		if x, _ := pr.Mirror(m); x != nil {
			out = append(out, "mirror")
			break
		}
	}
	if x, _ := pr.Concat(st.concat); x != nil {
		out = append(out, "concat")
	}
	if x, _ := pr.Store(st.store); x != nil {
		out = append(out, "store")
	}
	if g, _ := pr.Gate(st.gate); g != nil {
		out = append(out, "gate")
		if g.Base != nil {
			out = append(out, "base")
		}
	}
	if s, _ := pr.Subsystem(testNqn); s != nil {
		out = append(out, "subsystem")
	}
	return out
}

// lcPoolConds are the pass's conditions of the whole cntlr, as text.
func lcPoolConds(p *pass) string {
	p.rows.mu.Lock()
	defer p.rows.mu.Unlock()
	var out []string
	for _, c := range p.rows.conds {
		out = append(out, c.status.String()+": "+c.details)
	}
	return strings.Join(out, " | ")
}

// The term step tears down an old stack by the deposed teardown before it
// writes the new term (oldStack and deposedTeardown): every (lease group, term)
// frozen first, the stores abandoned, the mirrors deleted (never stopped), the
// legs detached, and only then the term file at the request's term; a stack of
// the request's term that holds its lease is no old stack.
func TestLifecycleOldStackGoesBeforeTheTerm(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fileTerm is the term file's term before the pass (0: none).
		fileTerm uint64
		reqTerm  uint64
		primary  bool
		lose     bool
		old      bool
	}{
		{"built under a lower term", 4, 5, true, false, true},
		{"no term file", 0, 5, true, false, true},
		{"its lease is lost", 5, 5, true, true, true},
		{"a standby holds it", 5, 5, false, false, true},
		{"the term's own stack", 5, 5, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			stackTerm := tc.fileTerm
			if stackTerm == 0 {
				stackTerm = tc.reqTerm
			}
			if tc.fileTerm != 0 {
				inst, _ := h.s.dp.current()
				if err := h.s.saveTerm(h.ctx, lcPrimaryReq(1, tc.fileTerm),
					tc.fileTerm, true, inst); err != nil {
					t.Fatal(err)
				}
			}
			req := lcPrimaryReq(2, tc.reqTerm)
			req.Cntlr.Primary = tc.primary
			lcHold(h, req)
			st := lcBuild(h, stackTerm, anaOptimized, false)
			if tc.lose {
				if err := h.fake.LoseLease(st.mirrors[0]); err != nil {
					t.Fatal(err)
				}
				h.fake.ResetCalls()
			}
			p := h.pass()
			if !p.termStep() {
				t.Fatalf("the term step stopped: %s", lcPoolConds(p))
			}
			muts := lcMutations(h)
			if tf := h.s.termOf(testKey); tf.GetTerm() != tc.reqTerm ||
				tc.fileTerm < tc.reqTerm && tf.GetServed() {
				t.Errorf("term file %v, want term %d", tf, tc.reqTerm)
			}
			if !tc.old {
				if len(muts) != 0 {
					t.Errorf("the term's own stack was touched: %v", muts)
				}
				return
			}
			freeze := lcIndex(muts, tgt.MethodDnvMirrorFreeze)
			unload := lcIndex(muts, tgt.MethodBdevLvolUnloadLvstore)
			del := lcIndex(muts, tgt.MethodDnvMirrorDelete)
			detach := lcIndex(muts, tgt.MethodBdevNvmeDetachController)
			if freeze < 0 || unload < freeze || del < unload || detach < del {
				t.Errorf("teardown order %v", muts)
			}
			if lcIndex(muts, tgt.MethodDnvMirrorStop) >= 0 {
				t.Errorf("a deposed teardown stopped a mirror in order: %v", muts)
			}
			for _, c := range lcCalls(h, tgt.MethodBdevLvolUnloadLvstore) {
				if lcParam(c, "abandon") != true {
					t.Errorf("unload not abandoned: %s", c.Params)
				}
			}
			if left := lcLeft(h, st); slices.ContainsFunc(left, func(k string) bool {
				return k != "gate" && k != "subsystem"
			}) {
				t.Errorf("left after the teardown: %v", left)
			}
		})
	}
}

// The term gate again: a request below the term file builds nothing and
// keeps the file; a teardown that is not done builds nothing and does not
// raise the term; a term file that does not save builds nothing.
func TestLifecycleTermStepRefuses(t *testing.T) {
	t.Run("below the term file", func(t *testing.T) {
		h := lcHarness(t)
		lcHold(h, lcPrimaryReq(2, 5))
		inst, _ := h.s.dp.current()
		if err := h.s.saveTerm(h.ctx, lcPrimaryReq(1, 7), 7, false, inst); err != nil {
			t.Fatal(err)
		}
		p := h.pass()
		if p.termStep() {
			t.Fatal("a term below the term file may build")
		}
		if !strings.Contains(lcPoolConds(p), "below the term 7") {
			t.Errorf("conditions %q", lcPoolConds(p))
		}
		if h.s.termOf(testKey).GetTerm() != 7 {
			t.Error("the term file moved")
		}
	})
	t.Run("old stack not torn down", func(t *testing.T) {
		h := lcHarness(t)
		lcHold(h, lcPrimaryReq(2, 5))
		st := lcBuild(h, 4, anaOptimized, false)
		h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolUnloadLvstore,
			Code: -22})
		p := h.pass()
		if p.termStep() {
			t.Fatal("a stack not torn down lets the build run")
		}
		if !strings.Contains(lcPoolConds(p), "not torn down") {
			t.Errorf("conditions %q", lcPoolConds(p))
		}
		if h.s.termOf(testKey) != nil {
			t.Error("the term was raised over an old stack")
		}
		if left := lcLeft(h, st); !slices.Contains(left, "mirror") {
			t.Errorf("a layer below a store that stays went: %v", left)
		}
	})
	t.Run("the term file does not save", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes into a read-only folder")
		}
		h := lcHarness(t)
		lcHold(h, lcPrimaryReq(2, 5))
		if err := os.Chmod(h.dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(h.dir, 0o700) })
		p := h.pass()
		if p.termStep() || h.s.termOf(testKey) != nil {
			t.Error("a term whose file did not save may build")
		}
		if !strings.Contains(lcPoolConds(p), "nothing built under term 5") {
			t.Errorf("conditions %q", lcPoolConds(p))
		}
	})
	t.Run("an unanswered listing", func(t *testing.T) {
		h := lcHarness(t)
		lcHold(h, lcPrimaryReq(2, 5))
		h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorGet, Code: -5})
		p := h.pass()
		if p.termStep() || h.s.termOf(testKey) != nil {
			t.Error("the term was raised with the mirrors not listed")
		}
	})
}

// The fence watch: a primary whose mirror is frozen or lost its lease is
// torn down by the deposed teardown in the watch's round, whatever its
// request says; a healthy stack, and a standby, are left alone.
func TestLifecycleFenceWatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary bool
		fault   string // "lose", "freeze" or ""
		torn    bool
	}{
		{"lease lost", true, "lose", true},
		{"frozen", true, "freeze", true},
		{"healthy", true, "", false},
		{"a standby's request", false, "lose", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			req := lcPrimaryReq(2, 5)
			req.Cntlr.Primary = tc.primary
			lcHold(h, req)
			inst, _ := h.s.dp.current()
			if err := h.s.saveTerm(h.ctx, req, 5, true, inst); err != nil {
				t.Fatal(err)
			}
			st := lcBuild(h, 5, anaOptimized, false)
			switch tc.fault {
			case "lose":
				if err := h.fake.LoseLease(st.mirrors[1]); err != nil {
					t.Fatal(err)
				}
			case "freeze":
				if err := h.client.DnvMirrorFreeze(h.ctx, tgt.DnvMirrorFreezeParams{
					Name: st.mirrors[0]}); err != nil {
					t.Fatal(err)
				}
			}
			h.fake.ResetCalls()
			h.runFenceRound()
			left := lcLeft(h, st)
			gone := !slices.Contains(left, "mirror") && !slices.Contains(left, "store") &&
				!slices.Contains(left, "ctrlr") && !slices.Contains(left, "base")
			if gone != tc.torn {
				t.Errorf("torn down %t, want %t (left %v, calls %v)", gone,
					tc.torn, left, lcMutations(h))
			}
			if tc.torn && lcIndex(lcMutations(h), tgt.MethodDnvMirrorStop) >= 0 {
				t.Error("the watch stopped a mirror in order")
			}
		})
	}
}

// A watch whose cntlr's lock a converge holds passes it over in that round.
func TestLifecycleFenceWatchSkipsABusyCntlr(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	st := lcBuild(h, 5, anaOptimized, false)
	if err := h.fake.LoseLease(st.mirrors[0]); err != nil {
		t.Fatal(err)
	}
	lock := h.s.locks.Obj(testKey)
	lock.Lock()
	h.runFenceRound()
	lock.Unlock()
	if left := lcLeft(h, st); !slices.Contains(left, "mirror") {
		t.Errorf("a busy cntlr was torn down: %v", left)
	}
	h.runFenceRound()
	if left := lcLeft(h, st); slices.Contains(left, "mirror") {
		t.Errorf("the next round left the stack: %v", left)
	}
}

// lcMirrorRows checks the harness pool's mirror rows: each ERROR with
// RES_REASON_LEASE_LOST when lost, none of them so otherwise.
func lcMirrorRows(t *testing.T, what string, info *pb.CntlrInfo, lost bool) {
	t.Helper()
	for _, g := range []uint64{testMdGrp, testDataGrp} {
		row := info.GetGrpIdToMirror()[g]
		is := row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR &&
			row.GetReason() == pb.ResReason_RES_REASON_LEASE_LOST
		if is != lost {
			t.Errorf("%s: mirror %x row %v, want lease lost %t", what, g, row, lost)
		}
	}
}

// The fence watch's deposition reaches the worker: the round stores its
// pass's rows as the cntlr's observation (each mirror an error with
// RES_REASON_LEASE_LOST, the subsystem row an error), every read after it
// reports the same while the held request is primary at that term, and a
// converge at that term builds nothing (the standby shape) and reports the
// same; a request at a higher term builds again.
func TestLifecycleFenceWatchReportsTheDeposition(t *testing.T) {
	h := lcHarness(t)
	held := lcHold(h, lcPrimaryReq(2, 5))
	inst, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, lcPrimaryReq(2, 5), 5, true, inst); err != nil {
		t.Fatal(err)
	}
	st := lcBuild(h, 5, anaOptimized, false)
	if err := h.fake.LoseLease(st.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	h.runFenceRound()
	h.s.mu.Lock()
	obs := held.obs.LatestLocked()
	h.s.mu.Unlock()
	lcMirrorRows(t, "the round's observation", obs.Info, true)
	if row := obs.Info.GetSsIdToSubsystem()[testSs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("the round's subsystem row %v", row)
	}

	info, verdict := lcRead(h)
	lcMirrorRows(t, "the read", info, true)
	if info.GetTermServed() != 0 {
		t.Errorf("the read says term %d served", info.GetTermServed())
	}
	if code := verdict.Reply().GetCode(); code != 0 {
		t.Errorf("read verdict %v with nothing of the stack left",
			verdict.Reply())
	}

	h.fake.ResetCalls()
	r := h.syncupCntlr(lcPrimaryReq(3, 5))
	lcMirrorRows(t, "a converge at the deposed term", r.GetCntlrInfo(), true)
	for _, m := range lcMutations(h) {
		if strings.HasPrefix(m, "dnv_mirror") || strings.HasPrefix(m, "bdev_lvol") ||
			m == tgt.MethodBdevNvmeAttachController || m == tgt.MethodDnvGateAttach {
			t.Errorf("a deposed term built: %s", m)
		}
	}
	if a := lcAna(h); a != anaInaccessible {
		t.Errorf("listener %q at the deposed term", a)
	}

	h.fake.ResetCalls()
	r = h.syncupCntlr(lcPrimaryReq(4, 6))
	lcMirrorRows(t, "a converge at a higher term", r.GetCntlrInfo(), false)
	if lcIndex(lcMutations(h), tgt.MethodBdevNvmeAttachController) < 0 {
		t.Errorf("a higher term built nothing: %v", lcMutations(h))
	}
}

// The fence watch acts only on the held request's term: a lost lease of a
// lower term's mirrors is the term step's old stack, which the converge of
// the request tears down, and the watch leaves it.
func TestLifecycleFenceWatchLeavesALowerTerm(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 6))
	st := lcBuild(h, 5, anaInaccessible, false)
	if err := h.fake.LoseLease(st.mirrors[0]); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	h.runFenceRound()
	if muts := lcMutations(h); len(muts) != 0 {
		t.Errorf("the watch acted on a lower term: %v", muts)
	}
	if h.held().deposed != 0 {
		t.Errorf("term %d marked deposed", h.held().deposed)
	}
}

// The watch judges a cntlr on a probe read under its locks, never on the
// round's screen alone: a cntlr whose stack the screen showed lost but
// that holds a healthy stack once its lock is taken (a converge rebuilt it
// meanwhile under a higher term, with the same names) is left alone.
func TestLifecycleFenceWatchJudgesUnderTheLock(t *testing.T) {
	h := lcHarness(t)
	held := lcHold(h, lcPrimaryReq(2, 6))
	lcBuild(h, 6, anaOptimized, false)
	h.fake.ResetCalls()
	lock := h.s.locks.Obj(testKey)
	h.s.locks.Node().RLock()
	lock.Lock()
	if f := h.s.fenceCntlr(h.ctx, testKey, held); f != nil {
		t.Errorf("the watch stopped a healthy stack (lost %v)", f.bad)
	}
	lock.Unlock()
	h.s.locks.Node().RUnlock()
	if muts := lcMutations(h); len(muts) != 0 {
		t.Errorf("the watch acted on a healthy stack: %v", muts)
	}
	h.s.mu.Lock()
	obs := held.obs.LatestLocked()
	h.s.mu.Unlock()
	if obs.Info != nil {
		t.Errorf("a watch that did not act stored an observation")
	}
}

// lcDeposedReport checks a report of the harness cntlr at its deposed term:
// each mirror's row and the subsystem's row (the cntlr's condition) an error
// with RES_REASON_LEASE_LOST, nothing served, and a clean verdict, so that
// the worker counts the loss and sends nothing again at the term.
func lcDeposedReport(t *testing.T, what string, info *pb.CntlrInfo,
	reply *pb.AgentReply) {
	t.Helper()
	lcMirrorRows(t, what, info, true)
	if row := info.GetSsIdToSubsystem()[testSs]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		row.GetReason() != pb.ResReason_RES_REASON_LEASE_LOST {
		t.Errorf("%s: subsystem row %v, want the lease lost", what, row)
	}
	if info.GetTermServed() != 0 {
		t.Errorf("%s: term %d served", what, info.GetTermServed())
	}
	if reply.GetCode() != 0 {
		t.Errorf("%s: verdict %v, want clean", what, reply)
	}
}

// lcDeposeAndRestart brings the harness cntlr of w up as the primary serving
// term 5 over req's stack, loses the lease of the term on the node, runs the
// fence watch's round (the deposed teardown), applies change to the node,
// then restarts the agent over the same store and dnv_tgt. It returns the
// restarted world, with the calls of its start pass.
func lcDeposeAndRestart(w *tbWorld, req *pb.SyncupCntlrRequest,
	change func()) *tbWorld {
	w.t.Helper()
	w.sync(req)
	if !w.served(5) {
		w.clock.advance(tbLeaseWait())
		w.waitServed(5)
	}
	if err := w.fake.LoseLease(w.names().mirrors[1]); err != nil {
		w.t.Fatal(err)
	}
	w.runFenceRound()
	if w.held().deposed != 5 {
		w.t.Fatalf("the watch did not depose term 5: %d", w.held().deposed)
	}
	if change != nil {
		change()
	}
	w.fake.ResetCalls()
	return w.restart()
}

// An agent restart forgets the deposed mark, while the node's dnv_tgt keeps
// the lease of the term lost for its life and the pool's gates keep
// following it: the restarted agent's start pass reads the deposition
// again from the gates and only reads; a converge at the deposed term
// attaches no leg and starts no mirror (a start can never succeed at that
// term), reports the loss with a clean verdict, so that the worker neither
// sends the request again round after round nor misses the loss, and a read
// says the same; a request at a higher term builds again.
func TestTbDeposedTermOutlivesAnAgentRestart(t *testing.T) {
	w := newTbWorld(t, []uint64{5, 6})
	w2 := lcDeposeAndRestart(w, tbPrimary(2, 5), nil)
	if muts := w2.mutations(); len(muts) != 0 {
		t.Errorf("the restart pass changed the node: %v", muts)
	}
	if d := w2.held().deposed; d != 5 {
		t.Errorf("deposed term %d after the restart, want 5", d)
	}
	w2.fake.ResetCalls()
	r := w2.syncupCntlr(tbPrimary(3, 5))
	lcDeposedReport(t, "a converge at the deposed term", r.GetCntlrInfo(),
		r.GetAgentReply())
	if muts := w2.mutations(); len(muts) != 0 {
		t.Errorf("a converge at the deposed term changed the node: %v", muts)
	}
	info, reply := w2.read()
	lcDeposedReport(t, "a read at the deposed term", info, reply)
	if a := w2.ana(testNqn, 1); a != anaInaccessible {
		t.Errorf("listener %q at the deposed term", a)
	}

	w2.fake.ResetCalls()
	r = w2.syncupCntlr(tbPrimary(4, 6))
	lcMirrorRows(t, "a converge at a higher term", r.GetCntlrInfo(), false)
	if lcIndex(w2.mutations(), tgt.MethodDnvMirrorStart) < 0 {
		t.Errorf("a higher term started no mirror: %v", w2.mutations())
	}
}

// A build that finds the lease of its term lost on the node deposes the term
// at once: where no gate follows that lease (a pool with no volume, or a
// gate made to follow none), a restarted agent's converge reaches the lost
// lease in its build, by a gate's lease set at the term (dnv_gate_set_lease
// answers it lost) or by the mirrors' start (refused with EPERM). The build
// ends there; the deposed teardown removes what it made, the legs it
// attached included; and the report says the loss with a clean verdict and
// no failed step, as at any pass at the deposed term. The next converge at
// the term builds nothing.
func TestTbBuildDeposesALostTerm(t *testing.T) {
	for _, tc := range []struct {
		name string
		// noVolume is a pool with no volume and no subsystem: no gate.
		noVolume bool
		// via is the call that finds the lease lost.
		via string
		// attaches says the build attached the legs before it found it.
		attaches bool
	}{
		{"a gate that follows no lease", false, tgt.MethodDnvGateSetLease, false},
		{"a pool with no volume", true, tgt.MethodDnvMirrorStart, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			req := func(rev uint64) *pb.SyncupCntlrRequest {
				r := tbPrimary(rev, 5)
				if tc.noVolume {
					r.TdList, r.NqnToSubsystem = nil, nil
				}
				return r
			}
			w2 := lcDeposeAndRestart(w, req(2), func() {
				if tc.noVolume {
					return
				}
				if _, err := w.client.DnvGateSetLease(w.ctx,
					tgt.DnvGateSetLeaseParams{Name: w.names().gate,
						Clear: true}); err != nil {
					t.Fatal(err)
				}
			})
			muts := w2.mutations()
			if d := w2.held().deposed; d != 5 {
				t.Fatalf("deposed term %d after the restart pass (calls %v), "+
					"want 5", d, muts)
			}
			if lcIndex(muts, tc.via) < 0 {
				t.Errorf("the restart pass did not reach %s: %v", tc.via, muts)
			}
			attach := lcIndex(muts, tgt.MethodBdevNvmeAttachController)
			if (attach >= 0) != tc.attaches {
				t.Errorf("legs attached %t, want %t: %v", attach >= 0,
					tc.attaches, muts)
			}
			if tc.attaches && lcIndex(muts, tgt.MethodBdevNvmeDetachController) <
				attach {
				t.Errorf("the legs the build attached stay: %v", muts)
			}
			if n := len(lcCalls(w2.harness, tgt.MethodDnvMirrorStart)); n > 1 {
				t.Errorf("%d mirror starts, want at most the first", n)
			}
			if left := lcLeft(w2.harness, w2.names()); slices.ContainsFunc(left,
				func(k string) bool { return k != "gate" && k != "subsystem" }) {
				t.Errorf("left after the build's deposition: %v", left)
			}
			held := w2.held()
			w2.s.mu.Lock()
			obs := held.obs.LatestLocked()
			w2.s.mu.Unlock()
			lcMirrorRows(t, "the restart pass's observation", obs.Info, true)

			w2.fake.ResetCalls()
			r := w2.syncupCntlr(req(3))
			lcMirrorRows(t, "a converge at the deposed term", r.GetCntlrInfo(),
				true)
			if code(r) != 0 {
				t.Errorf("verdict %v at the deposed term", r.GetAgentReply())
			}
			if muts := w2.mutations(); len(muts) != 0 {
				t.Errorf("a converge at the deposed term changed the node: %v",
					muts)
			}
		})
	}
}
