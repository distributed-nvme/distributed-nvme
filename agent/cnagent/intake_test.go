package cnagent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The gates of a SyncupCntlr, in order: an unknown pointer (code 2, no lock
// entry left behind), a stale revision (code 1), a term below the cntlr's
// term file (code 7), a conf that is not concrete (code 3); each refusal
// saves nothing and keeps the held request.
func TestCntlrGates(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	locks := h.s.locks.ObjCount()
	if r := h.syncupCntlr(cntlrReq(1, 1, true)); code(r) !=
		common.ReplyCodeUnknownObject {
		t.Fatalf("unknown pointer: %v", r)
	}
	if n := h.s.locks.ObjCount(); n != locks {
		t.Errorf("a refused cntlr left %d lock entries", n-locks)
	}
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	if r := h.syncupCntlr(cntlrReq(5, 4, true)); code(r) != 0 {
		t.Fatalf("first request: %v", r)
	}
	if err := h.s.saveTerm(h.ctx, cntlrReq(5, 4, true), 4, false,
		""); err != nil {
		t.Fatal(err)
	}
	bad := cntlrReq(6, 4, true)
	bad.BdevConf.StoreConf.ClusterSize = 0
	for _, tc := range []struct {
		name string
		req  *pb.SyncupCntlrRequest
		code uint32
	}{
		{"stale revision", cntlrReq(4, 4, true), common.ReplyCodeStaleRevision},
		{"lower term", cntlrReq(6, 3, true), common.ReplyCodeStaleTerm},
		{"zero cluster size", bad, common.ReplyCodeInvalidConf},
	} {
		r := h.syncupCntlr(tc.req)
		if code(r) != tc.code || r.GetRevision() != 5 {
			t.Errorf("%s: code %d revision %d, want %d at 5", tc.name,
				code(r), r.GetRevision(), tc.code)
		}
		if got := h.held().req.Load().GetRevision(); got != 5 {
			t.Errorf("%s: held revision %d", tc.name, got)
		}
	}
	saved := &pb.SyncupCntlrRequest{}
	if err := h.s.store.Load(h.ctx, h.s.nf.LocalCntlrPath(testCluster,
		testCn, testSp, testCntlr), saved); err != nil ||
		saved.GetRevision() != 5 {
		t.Errorf("saved %v %v", saved.GetRevision(), err)
	}
}

// A request at the held revision is saved and applied again: the worker
// sends one whenever the confirmations it derives change. Its legs, whose
// sides no DN serves here, fail their attach, which the verdict names
// (code 4, an accepted reply).
func TestEqualRevisionIsAppliedAgain(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(5, 4, true))
	again := fenceAll(cntlrReq(5, 4, true))
	r := h.syncupCntlr(again)
	if code(r) != common.ReplyCodeLeftover || r.GetRevision() != 5 ||
		!strings.Contains(r.GetAgentReply().GetDetails(), "attach") {
		t.Fatalf("equal revision: %v", r)
	}
	if !proto.Equal(h.held().req.Load(), again) {
		t.Error("the held request is not the re-sent one")
	}
	saved := &pb.SyncupCntlrRequest{}
	if err := h.s.store.Load(h.ctx, h.s.nf.LocalCntlrPath(testCluster,
		testCn, testSp, testCntlr), saved); err != nil ||
		len(saved.GetLegIdToFence()) != 4 {
		t.Errorf("saved %v %v", saved.GetLegIdToFence(), err)
	}
}

// A request whose save fails is refused with code 5 and the held request
// stays; the store's row says the store refuses writes.
func TestSaveFailureKeepsTheHeldRequest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(5, 4, true))
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(h.dir, 0o700) })
	r := h.syncupCntlr(cntlrReq(6, 4, true))
	if code(r) != common.ReplyCodeSaveFailed || r.GetRevision() != 5 {
		t.Errorf("reply %v", r)
	}
	if got := h.held().req.Load().GetRevision(); got != 5 {
		t.Errorf("held revision %d", got)
	}
}

// What a new request no longer wants goes to the prompt set, which the
// sweep removes without the grace; an object no request wants waits the
// grace from its first sighting on the agent's clock.
func TestDroppedObjectsArePrompt(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(5, 4, true))
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if h.s.prompted(gate) {
		t.Fatal("a wanted gate is prompt")
	}
	next := cntlrReq(6, 4, true)
	next.NqnToSubsystem[testNqn].NsList = nil
	h.syncupCntlr(next)
	if !h.s.prompted(gate) || !h.s.pastGrace(gate) {
		t.Error("the dropped namespace's gate is not prompt")
	}
	other := "dnv-000000000000001c-000000000000002c-c6-0000000000000099-0000000000000001"
	if h.s.pastGrace(other) {
		t.Error("an orphan is past its grace at its first sighting")
	}
	h.clock.advance(common.OrphanGrace)
	if !h.s.pastGrace(other) {
		t.Error("an orphan is not past its grace after it")
	}
	h.s.forgetGone(func(name string) (bool, bool) { return false, true })
	if h.s.prompted(gate) || h.s.pastGrace(other) {
		t.Error("names of objects gone are kept")
	}
	h.s.pastGrace(other)
	h.clock.advance(common.OrphanGrace)
	h.s.forgetGone(func(name string) (bool, bool) { return false, false })
	if !h.s.pastGrace(other) {
		t.Error("an unanswered listing forgot a sighting")
	}
}

// A cntlr whose pointer leaves its CN's list is dropped: its objects go to
// the prompt set, its request file and its pool's chunk files go, its lock
// entry is dropped; its term file stays while an object of its pool is left
// on the node (here a gate whose delete dnv_tgt refuses).
func TestDroppedCntlr(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(5, 4, true)
	h.syncupCntlr(req)
	if err := h.s.saveTerm(h.ctx, req, 4, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := h.s.saveCloneChunk(h.ctx, &pb.PushCloneBitmapRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr), CloneId: 7,
		SrcSliceIdx: 0, BmIdx: 1, Bitmap: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	locks := h.s.locks.ObjCount()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateDelete,
		Code: -int(syscall.EBUSY)})
	h.syncupCn(cnReq(2))
	if h.held() != nil {
		t.Fatal("the dropped cntlr is held")
	}
	if h.s.locks.ObjCount() != locks-1 {
		t.Errorf("lock entries %d, want %d", h.s.locks.ObjCount(), locks-1)
	}
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if !h.s.prompted(gate) {
		t.Error("the dropped cntlr's gate is not prompt")
	}
	files, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	for _, name := range names {
		switch {
		case filepath.Base(h.s.nf.LocalCntlrPath(testCluster, testCn,
			testSp, testCntlr)) == name:
			t.Errorf("the cntlr file stays")
		case len(name) > len(agent.StoreKindCloneBm) &&
			name[:len(agent.StoreKindCloneBm)] == agent.StoreKindCloneBm:
			t.Errorf("a chunk file stays: %s", name)
		}
	}
	if h.s.termOf(testKey) == nil {
		t.Error("the term file went with the cntlr")
	}
}

// The confirmations a request carries are timed by its receipt: a leg's
// time is that of the first request at the term that confirmed it for this
// cntlr's host NQN of the term; a fence of another term or host counts not;
// a higher term starts again.
func TestConfirmationsTimedByReceipt(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(5, 4, true)
	host := h.s.nf.CntlrHostNqn(testCluster, testSp, testCntlr, 4)
	req.LegIdToFence = map[uint64]*pb.Fence{
		0x21: {Term: 4, HostNqn: host},
		0x22: {Term: 3, HostNqn: host},
		0x23: {Term: 4, HostNqn: h.s.nf.CntlrHostNqn(testCluster, testSp,
			testCntlr+1, 4)},
	}
	h.syncupCntlr(req)
	st := h.held()
	t1, ok := st.confirmAt[0x21]
	if !ok || len(st.confirmAt) != 1 {
		t.Fatalf("confirmations %v", st.confirmAt)
	}
	h.clock.advance(time.Second)
	req2 := proto.Clone(req).(*pb.SyncupCntlrRequest)
	req2.LegIdToFence[0x24] = &pb.Fence{Term: 4, HostNqn: host}
	h.syncupCntlr(req2)
	if st.confirmAt[0x21] != t1 || !st.confirmAt[0x24].After(t1) {
		t.Errorf("confirmations %v", st.confirmAt)
	}
	h.syncupCntlr(cntlrReq(6, 5, true))
	if len(st.confirmAt) != 0 || st.confirmTerm != 5 {
		t.Errorf("a higher term kept %v", st.confirmAt)
	}
}

// A SyncupCn that only adds cntlrs is one that keeps every pointer, adds
// one and keeps the qos ratio.
func TestAddsCntlrsOnly(t *testing.T) {
	a, b := testPtr(1, 1), testPtr(2, 2)
	held := cnReq(3, a)
	for _, tc := range []struct {
		req  *pb.SyncupCnRequest
		want bool
	}{
		{cnReq(4, a, b), true},
		{cnReq(3, a, b), false},
		{cnReq(4, b), false},
		{cnReq(4, a), false},
	} {
		if got := addsCntlrsOnly(held, tc.req); got != tc.want {
			t.Errorf("%v: %t, want %t", tc.req, got, tc.want)
		}
	}
	q := cnReq(4, a, b)
	q.QosRatio = &pb.QosRatio{}
	if addsCntlrsOnly(held, q) {
		t.Error("a new qos ratio only adds cntlrs")
	}
}

// What a request wants: a standby its host side alone; a primary its
// stack; the level's layers alone; a clone held detached no source; a
// clone's member views one per slice of the clone's own pool, whatever the
// source's slice count.
func TestWantedNames(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	nf := h.s.nf
	mirror := nf.MirrorName(testCluster, testCn, testSp, testMdGrp)
	gate := nf.GateName(testCluster, testCn, testSp, testNs)
	alias := nf.VolumeAlias(testCluster, testSp, testSlice, testTd)
	standby := h.s.wantedNames(cntlrReq(1, 1, false), nil)
	if _, ok := standby[gate]; !ok {
		t.Error("a standby wants no gate")
	}
	if _, ok := standby[mirror]; ok {
		t.Error("a standby wants a mirror")
	}
	primary := cntlrReq(1, 1, true)
	primary.CloneList = []*pb.Clone{{CloneId: 9, DstTdId: testTd,
		SrcSliceCnt: 2, SrcNqn: "nqn.2026-12.io.test:src"}}
	w := h.s.wantedNames(primary, nil)
	for _, name := range []string{mirror, gate, alias, testNqn,
		nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)} {
		if _, ok := w[name]; !ok {
			t.Errorf("a primary wants no %s", name)
		}
	}
	for i := range uint32(2) {
		v := nf.CloneViewName(testCluster, testCn, testSp, testTd, i)
		if _, ok := w[v]; ok {
			t.Errorf("a one-slice pool wants view %s", v)
		}
	}
	two := clonesReq(2)
	two.CloneList[0].SrcSliceCnt = 1
	w2 := h.s.wantedNames(two, nil)
	for i := range uint32(2) {
		if _, ok := w2[nf.CloneViewName(testCluster, testCn, testSp, testTd,
			i)]; !ok {
			t.Errorf("a two-slice pool wants no view %d", i)
		}
	}
	// A clone latched for deletion whose volume went: no source, no view.
	gone := clonesReq(2)
	gone.CloneList[0].SrcSliceCnt = 1
	gone.CloneList[0].Deleting = true
	gone.CloneList[0].DstTdId = testTd + 1
	wg := h.s.wantedNames(gone, nil)
	for _, name := range []string{
		nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd+1),
		nf.CloneViewName(testCluster, testCn, testSp, testTd+1, 0),
		nf.CloneViewName(testCluster, testCn, testSp, testTd+1, 1),
	} {
		if _, ok := wg[name]; ok {
			t.Errorf("a clone whose volume the request does not name wants %s",
				name)
		}
	}
	st := newCntlrState(primary)
	st.cloneInfo[9] = &pb.CntlrInfo_CloneInfo{Detached: true}
	if _, ok := h.s.wantedNames(primary, st)[nf.CloneSrcCtrlrName(
		testCluster, testCn, testSp, testTd)]; ok {
		t.Error("a detached clone's source is wanted")
	}
	primary.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
	w = h.s.wantedNames(primary, nil)
	if _, ok := w[mirror]; ok {
		t.Error("NO_MIRROR wants a mirror")
	}
	if _, ok := w[nf.LegCtrlrName(testCluster, testCn, testSp, 0x21)]; !ok {
		t.Error("NO_MIRROR wants no leg")
	}
}
