package cnagent

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// lcOrphanGate makes a gate of the harness pool for namespace nsId, which
// no request of the harness names.
func lcOrphanGate(h *harness, nsId uint64) string {
	h.t.Helper()
	name := h.s.nf.GateName(testCluster, testCn, testSp, nsId)
	if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
		Name: name, NumBlocks: 1024, BlockSize: 4096}); err != nil {
		h.t.Fatal(err)
	}
	return name
}

// lcHasGate reports whether the node lists gate name.
func lcHasGate(h *harness, name string) bool {
	h.t.Helper()
	g, err := h.client.GetGate(h.ctx, name)
	if err != nil {
		h.t.Fatal(err)
	}
	return g != nil
}

// The sweep's timing: an object no request wants waits the grace from this
// process's first sighting, on the monotonic clock, and is a leftover
// (code 4) meanwhile; one a syncup dropped (the prompt set) goes at once; a
// name that went and comes again starts a new grace.
func TestLifecycleSweepGraceAndPrompt(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	orphan := lcOrphanGate(h, 0x99)
	p := h.pass()
	p.sweepCntlr(true)
	if !lcHasGate(h, orphan) {
		t.Fatal("an orphan went before its grace")
	}
	if !slices.Contains(p.sweep.Leftovers(), "gate:"+orphan) ||
		p.sweep.Reply().GetCode() != common.ReplyCodeLeftover {
		t.Errorf("verdict %v %v", p.sweep.Leftovers(), p.sweep.Reply())
	}
	h.clock.advance(common.OrphanGrace - time.Second)
	h.pass().sweepCntlr(true)
	if !lcHasGate(h, orphan) {
		t.Fatal("an orphan went before its grace")
	}
	h.clock.advance(2 * time.Second)
	p = h.pass()
	p.sweepCntlr(true)
	if lcHasGate(h, orphan) {
		t.Fatal("an orphan past its grace stays")
	}
	if !p.sweep.Clean() {
		t.Errorf("verdict after the removal %v", p.sweep.Reply())
	}

	prompt := lcOrphanGate(h, 0x98)
	h.s.notePrompt(map[string]struct{}{prompt: {}})
	h.pass().sweepCntlr(true)
	if lcHasGate(h, prompt) {
		t.Error("a dropped object waited for the grace")
	}

	again := lcOrphanGate(h, 0x99)
	h.pass().sweepCntlr(true)
	if !lcHasGate(h, again) {
		t.Error("a name made again kept its old grace")
	}

	// A read judges and removes nothing, even a prompt object.
	read := lcOrphanGate(h, 0x97)
	h.s.notePrompt(map[string]struct{}{read: {}})
	p = h.pass()
	p.reading = true
	p.sweepCntlr(false)
	if !lcHasGate(h, read) || !slices.Contains(p.sweep.Leftovers(), "gate:"+read) {
		t.Errorf("a read removed or did not judge: %v", p.sweep.Leftovers())
	}
}

// A listing that did not answer removes nothing in the pass and fails its
// verdict, prompt objects included.
func TestLifecycleSweepUnansweredListing(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	orphan := lcOrphanGate(h, 0x99)
	h.s.notePrompt(map[string]struct{}{orphan: {}})
	fault := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvStripeGet, Code: -5})
	p := h.pass()
	p.sweepCntlr(true)
	if !lcHasGate(h, orphan) {
		t.Error("removed with a listing unanswered")
	}
	if p.sweep.Clean() || !strings.Contains(p.sweep.Reply().GetDetails(),
		tgt.MethodDnvStripeGet) {
		t.Errorf("verdict %v", p.sweep.Reply())
	}
	fault.Remove()
	h.pass().sweepCntlr(true)
	if lcHasGate(h, orphan) {
		t.Error("the listing answered and the prompt object stays")
	}
}

// The sweep's stores and mirrors by the cntlr's term (cnagent.md CN58): at a
// level that drops them, a store unloads clean only while the cntlr serves at
// the held term, else it is abandoned; a mirror stops in order only under a
// served term, else it is deleted; the legs the level keeps stay.
func TestLifecycleSweepByTheTerm(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fileTerm uint64
		served   bool
		abandon  bool
		end      string
	}{
		{"served", 5, true, false, tgt.MethodDnvMirrorStop},
		{"serving, not served", 5, false, false, tgt.MethodDnvMirrorDelete},
		{"not at the held term", 4, true, true, tgt.MethodDnvMirrorDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			req := lcPrimaryReq(2, 5)
			req.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
			lcHold(h, req)
			inst, _ := h.s.dp.current()
			if err := h.s.saveTerm(h.ctx, req, tc.fileTerm, tc.served,
				inst); err != nil {
				t.Fatal(err)
			}
			st := lcBuild(h, 5, anaInaccessible, false)
			p := h.pass()
			p.releaseGate(st.gate, 0)
			prompt := map[string]struct{}{st.concat: {}, st.store: {}}
			for _, m := range st.mirrors {
				prompt[m] = struct{}{}
			}
			h.s.notePrompt(prompt)
			h.fake.ResetCalls()
			p = h.pass()
			p.sweepCntlr(true)
			left := lcLeft(h, st)
			if slices.Contains(left, "store") || slices.Contains(left, "concat") ||
				slices.Contains(left, "mirror") || !slices.Contains(left, "ctrlr") {
				t.Errorf("left %v (verdict %v)", left, p.sweep.Reply())
			}
			for _, c := range lcCalls(h, tgt.MethodBdevLvolUnloadLvstore) {
				if (lcParam(c, "abandon") == true) != tc.abandon {
					t.Errorf("unload %s, want abandon %t", c.Params, tc.abandon)
				}
			}
			muts := lcMutations(h)
			if lcIndex(muts, tc.end) < 0 {
				t.Errorf("mirrors not ended by %s: %v", tc.end, muts)
			}
			if lcIndex(muts, tgt.MethodBdevLvolUnloadLvstore) >
				lcIndex(muts, tgt.MethodDnvConcatDelete) ||
				lcIndex(muts, tgt.MethodDnvConcatDelete) > lcIndex(muts, tc.end) {
				t.Errorf("not top down: %v", muts)
			}
		})
	}
}

// What a layer above holds stays: a concat a store is loaded on, a mirror
// a concat holds, a leg controller a mirror holds, a store whose lvol a
// stripe holds, a stripe a gate holds.
func TestLifecycleSweepHolders(t *testing.T) {
	h := lcHarness(t)
	lcHold(h, lcPrimaryReq(2, 5))
	st := lcBuild(h, 5, anaInaccessible, false)
	p := h.pass()
	if !p.storeOnConcat(st.concat) || !p.concatMember(st.mirrors[1]) ||
		!p.mirrorLeg(st.ctrlrs[0]) {
		t.Error("a held object is not seen held")
	}
	if p.cloneSourceInUse(st.ctrlrs[0]) {
		t.Error("a leg's controller is taken for a clone source in use")
	}
	held := map[string]string{st.lvolUuid: "stripe"}
	if !p.lvolInStripe(held, st.store, st.lvol) || !p.storeInStripe(held, st.store) {
		t.Error("a stripe's member is not seen held")
	}
	if p.storeInStripe(map[string]string{}, st.store) {
		t.Error("a store with no stripe is held")
	}
	if hs := p.stripeHolders(st.lvolUuid); len(hs) != 1 || hs[0] != st.gate {
		t.Errorf("holders of the gate's base %v", hs)
	}
}

// The node sweep: the objects of a pool no held cntlr names, and a
// host-facing subsystem no held request names (model dnv, a 16-hex-digit
// serial), go after their grace, stores abandoned and mirrors deleted, and
// then the pool's term and made files go; a pool the CN's request lists
// keeps everything, held or not, and its files.
func TestLifecycleSweepNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listed bool
	}{
		{"an orphan pool", false},
		{"a listed pool not held", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lcHarness(t)
			req := lcPrimaryReq(2, 5)
			inst, _ := h.s.dp.current()
			if err := h.s.saveTerm(h.ctx, req, 5, true, inst); err != nil {
				t.Fatal(err)
			}
			if err := h.s.madeOf(req).AddGroup(h.ctx, testMdGrp); err != nil {
				t.Fatal(err)
			}
			st := lcBuild(h, 5, anaOptimized, false)
			var ptrs []*pb.CntlrPointer
			if tc.listed {
				ptrs = append(ptrs, testPtr(testSp, testCntlr))
			}
			cn := newCnState(cnReq(1, ptrs...))
			h.s.putCn(cnKey(testCluster, testCn), cn)
			np := h.s.newNodePass(h.s.passCtx(h.ctx), cn)
			np.sweepNode(true)
			if left := lcLeft(h, st); !slices.Contains(left, "mirror") {
				t.Fatalf("removed before the grace: %v", left)
			}
			if !tc.listed && np.sweep.Clean() {
				t.Error("no leftover before the grace")
			}
			h.clock.advance(common.OrphanGrace + time.Second)
			h.fake.ResetCalls()
			np = h.s.newNodePass(h.s.passCtx(h.ctx), cn)
			np.sweepNode(true)
			left := lcLeft(h, st)
			if tc.listed {
				if len(lcMutations(h)) != 0 {
					t.Errorf("a listed pool was touched: %v", lcMutations(h))
				}
				if h.s.termOf(testKey) == nil {
					t.Error("a listed pool's term file went")
				}
				return
			}
			if len(left) != 0 {
				t.Errorf("left %v (verdict %v)", left, np.sweep.Reply())
			}
			for _, c := range lcCalls(h, tgt.MethodBdevLvolUnloadLvstore) {
				if lcParam(c, "abandon") != true {
					t.Errorf("an orphan's store unloaded clean: %s", c.Params)
				}
			}
			if lcIndex(lcMutations(h), tgt.MethodDnvMirrorStop) >= 0 {
				t.Error("an orphan's mirror stopped in order")
			}
			if h.s.termOf(testKey) != nil {
				t.Error("an emptied pool's term file stays")
			}
			if len(h.s.filePools(testCluster, testCn)) != 0 {
				t.Errorf("files of pools %v stay", h.s.filePools(testCluster, testCn))
			}
		})
	}
}
