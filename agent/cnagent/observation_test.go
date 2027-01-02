package cnagent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The observations and the reads beside the syncups (dnagent.md SH28 to
// SH30): which syncup cancels which background read, and which waits for
// it; the local store's probe files and store test.

// obsRead is a background read of a cntlr held in its first call to
// dnv_tgt: its round's trace id and its hold.
type obsRead struct {
	trace string
	hold  *tgtfake.Hold
}

// obsHeldRead starts the background read of the cntlr ptr as a check round
// does, under a trace id of its own, and returns once the read is held in
// its dnv_tgt_get_info, which holds the node read lock and the cntlr's
// object lock until the hold is released or the read is cancelled.
func obsHeldRead(t *testing.T, h *harness, ptr *pb.CntlrPointer) obsRead {
	t.Helper()
	r := obsRead{trace: common.NewTraceId(), hold: tgtfake.NewHold()}
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvTgtGetInfo, Times: 1,
		Hold: r.hold})
	t.Cleanup(r.hold.Release)
	h.s.mu.Lock()
	h.s.roundReads = true
	h.s.mu.Unlock()
	h.s.checkCntlrRound(common.WithTraceId(h.ctx, r.trace),
		&pb.CheckCntlrRequest{ClusterId: testCluster, CnId: testCn,
			CntlrPointer: ptr}, nil)
	h.s.mu.Lock()
	h.s.roundReads = false
	h.s.mu.Unlock()
	select {
	case <-r.hold.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("the read never reached dnv_tgt")
	}
	return r
}

// obsLatest is the latest observation of the cntlr ptr.
func obsLatest(h *harness, ptr *pb.CntlrPointer) cntlrObs {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	st := h.s.cntlrs[cntlrKey(testCluster, testCn, ptr.GetSpId(),
		ptr.GetCntlrId())]
	if st == nil {
		return cntlrObs{}
	}
	return st.obs.LatestLocked()
}

// obsAsync runs f in its own goroutine and returns a channel closed when it
// has returned.
func obsAsync(f func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	return done
}

// obsEndsBy reports whether done closes within d.
func obsEndsBy(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

var obsPtr = testPtr(testSp, testCntlr)

// A SyncupCntlr cancels its cntlr's running read as it arrives, before it
// waits for the cntlr's lock: it does not wait for the read, and the read
// stores nothing.
func TestASyncupCancelsTheReadBeforeItsLock(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	read := obsHeldRead(t, h, obsPtr)
	done := obsAsync(func() { h.syncupCntlr(cntlrReq(3, 1, false)) })
	if !obsEndsBy(done, 5*time.Second) {
		t.Fatal("the syncup waited for the read")
	}
	read.hold.Release()
	h.s.reads.Wait()
	if obs := obsLatest(h, obsPtr); obs.Revision != 3 || obs.TraceId == read.trace {
		t.Errorf("latest observation: revision %d, trace %s (the read's %s)",
			obs.Revision, obs.TraceId, read.trace)
	}
}

// A SyncupCntlr the gates refuse against the held request (a lower
// revision) cancels no read: the read goes on and stores its observation.
func TestARefusedSyncupCancelsNoRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(5, 1, false))
	read := obsHeldRead(t, h, obsPtr)
	var reply *pb.SyncupCntlrReply
	done := obsAsync(func() { reply = h.syncupCntlr(cntlrReq(4, 1, false)) })
	if obsEndsBy(done, 100*time.Millisecond) {
		t.Fatal("the refused syncup did not wait for the read's lock: the " +
			"read was cancelled")
	}
	read.hold.Release()
	<-done
	h.s.reads.Wait()
	if code(reply) == 0 {
		t.Errorf("a lower revision accepted: %v", reply)
	}
	if obs := obsLatest(h, obsPtr); obs.TraceId != read.trace {
		t.Errorf("the read stored nothing: latest trace %s, the read's %s",
			obs.TraceId, read.trace)
	}
}

// A newer SyncupCn that does not only add cntlrs marks the node and cancels
// every read, the cntlrs' too: it takes the node write lock at once.
func TestANodeSyncupCancelsEveryRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	read := obsHeldRead(t, h, obsPtr)
	done := obsAsync(func() { h.syncupCn(cnReq(2, obsPtr)) })
	if !obsEndsBy(done, 5*time.Second) {
		t.Fatal("the node syncup waited for a cntlr's read")
	}
	read.hold.Release()
	h.s.reads.Wait()
	if obs := obsLatest(h, obsPtr); obs.TraceId == read.trace {
		t.Error("a cancelled read stored its observation")
	}
}

// A SyncupCn that only adds cntlrs runs under the node read lock and
// cancels no cntlr's read: it ends while the read runs, and the read
// stores its observation.
func TestASyncupCnThatAddsCntlrsLetsCntlrReadsRun(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	read := obsHeldRead(t, h, obsPtr)
	var reply *pb.SyncupCnReply
	done := obsAsync(func() { reply = h.syncupCn(cnReq(2, obsPtr, twinPtr)) })
	if !obsEndsBy(done, 5*time.Second) {
		t.Fatal("a syncup that adds a cntlr waited for a cntlr's read")
	}
	if code(reply) != 0 {
		t.Errorf("SyncupCn: %v", reply)
	}
	read.hold.Release()
	h.s.reads.Wait()
	if obs := obsLatest(h, obsPtr); obs.TraceId != read.trace {
		t.Errorf("the read was cancelled: latest trace %s, the read's %s",
			obs.TraceId, read.trace)
	}
}

// A converge of one cntlr never waits for another cntlr's read: the two
// hold the node read lock and object locks of their own.
func TestAConvergeDoesNotRaceAnotherCntlrsReads(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr, twinPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	h.syncupCntlr(twinStandby(2, 1))
	read := obsHeldRead(t, h, obsPtr)
	done := obsAsync(func() { h.syncupCntlr(twinStandby(3, 1)) })
	if !obsEndsBy(done, 5*time.Second) {
		t.Fatal("a converge waited for another cntlr's read")
	}
	read.hold.Release()
	h.s.reads.Wait()
	if obs := obsLatest(h, obsPtr); obs.TraceId != read.trace {
		t.Errorf("the other cntlr's read was cancelled: latest trace %s",
			obs.TraceId)
	}
	if obs := obsLatest(h, twinPtr); obs.Revision != 3 {
		t.Errorf("the converge stored revision %d", obs.Revision)
	}
}

// While the store's latest save failed, a syncup marks its object and
// cancels no read, its own object's included: the worker re-sends a
// request refused for a failed save every round, and each re-send would
// otherwise cancel that round's reads.
func TestASyncupWhileSavesFailCancelsNoRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(h.dir, 0o700) })
	if r := h.syncupCntlr(cntlrReq(3, 1, false)); code(r) == 0 ||
		!h.s.store.SaveFailing() {
		t.Fatalf("a save into a read-only store: %v, failing %t", r,
			h.s.store.SaveFailing())
	}
	read := obsHeldRead(t, h, obsPtr)
	done := obsAsync(func() { h.syncupCntlr(cntlrReq(3, 1, false)) })
	if obsEndsBy(done, 100*time.Millisecond) {
		t.Fatal("the syncup did not wait for the read's lock: the read was " +
			"cancelled")
	}
	read.hold.Release()
	<-done
	h.s.reads.Wait()
}

// The startup removes the probe files a probe or a store test left.
func TestReconcileRemovesTheProbeFiles(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1))
	path := h.s.nf.LocalCnProbePath(testCluster, testCn)
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("probe file after the start: %v", err)
	}
}

// The store test marks a quiet node: a write of the probe file the store
// disk refuses turns the CN's local store row to an error in the next
// read, with no save needed; once the disk takes the read's probe again,
// the row is clean. An agent that holds no CN tests nothing.
func TestTheStoreTestMarksAQuietNode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	h := newHarness(t, harnessOpts{})
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(h.dir, 0o700) })
	h.s.testStore(h.ctx)
	if _, refused := h.s.store.Refusal(); refused {
		t.Fatal("an agent with no CN tested its store")
	}
	if err := os.Chmod(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.syncupCn(cnReq(1))
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	h.s.testStore(h.ctx)
	if _, refused := h.s.store.Refusal(); !refused {
		t.Fatal("a refused test write marks nothing")
	}
	key := cnKey(testCluster, testCn)
	row := func() *pb.ResInfo {
		t.Helper()
		st := h.s.getCn(key)
		h.s.refreshCn(context.Background(), key, st)
		h.s.mu.Lock()
		defer h.s.mu.Unlock()
		return st.obs.LatestLocked().Info.GetLocalStoreInfo()
	}
	if r := row(); r.GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("store row %v after a refused test", r)
	}
	if err := os.Chmod(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if r := row(); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("store row %v once the disk takes writes", r)
	}
}

// A SyncupCn that drops a cntlr marks the node and cancels the cntlr's
// read: it does not wait for the read, which stores nothing.
func TestDroppingACntlrCancelsItsRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	read := obsHeldRead(t, h, obsPtr)
	done := obsAsync(func() { h.syncupCn(cnReq(2)) })
	if !obsEndsBy(done, 5*time.Second) {
		t.Fatal("the syncup that drops the cntlr waited for its read")
	}
	read.hold.Release()
	h.s.reads.Wait()
	if h.held() != nil {
		t.Error("the dropped cntlr is still held")
	}
}

// An info read (GetCntlrInfo) answers the latest observation and starts no
// read: only a check round does.
func TestAnInfoReadStartsNoRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	before := obsLatest(h, obsPtr)
	h.s.mu.Lock()
	h.s.roundReads = true
	h.s.mu.Unlock()
	reply, err := h.s.GetCntlrInfo(h.ctx, &pb.GetCntlrInfoRequest{
		ClusterId: testCluster, CnId: testCn, CntlrPointer: obsPtr})
	if err != nil || reply.GetRevision() != 2 {
		t.Fatalf("GetCntlrInfo: %v %v", reply, err)
	}
	h.s.reads.Wait()
	if after := obsLatest(h, obsPtr); !after.Time.Equal(before.Time) {
		t.Error("an info read started a read")
	}
}

// A read whose listing did not answer still stores its observation, with a
// verdict that names the listing, so that the worker sends the syncup
// again.
func TestAReadWhoseListingDidNotAnswerStillStores(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	before := obsLatest(h, obsPtr)
	fault := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet,
		Code: -5})
	defer fault.Remove()
	h.s.mu.Lock()
	h.s.roundReads = true
	h.s.mu.Unlock()
	h.s.checkCntlrRound(h.ctx, &pb.CheckCntlrRequest{ClusterId: testCluster,
		CnId: testCn, CntlrPointer: obsPtr}, nil)
	h.s.reads.Wait()
	after := obsLatest(h, obsPtr)
	if !after.Time.After(before.Time) {
		t.Fatal("the read stored nothing")
	}
	if after.Reply.GetCode() == 0 || !strings.Contains(after.Reply.GetDetails(),
		ListingGates) {
		t.Errorf("verdict %v, want the listing named", after.Reply)
	}
}

// A read held in dnv_tgt ends with the agent: the process's end cancels it
// and the join of the background tasks returns.
func TestAReadEndsWithTheAgent(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, obsPtr))
	h.syncupCntlr(cntlrReq(2, 1, false))
	obsHeldRead(t, h, obsPtr)
	if !obsEndsBy(obsAsync(h.stop), 5*time.Second) {
		t.Fatal("the agent's end waited for a held read")
	}
}

// The conf gate: a SyncupCntlr whose bdev conf has a zero member, or whose
// NQN is not well formed, is refused with the invalid-conf code and leaves
// the held request as it was.
func TestSyncupCntlrRefusesAnInvalidConf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mangle func(req *pb.SyncupCntlrRequest)
	}{
		{"a zero cluster size", func(req *pb.SyncupCntlrRequest) {
			req.BdevConf.StoreConf.ClusterSize = 0
		}},
		{"an invalid nqn", func(req *pb.SyncupCntlrRequest) {
			ss := req.NqnToSubsystem[testNqn]
			delete(req.NqnToSubsystem, testNqn)
			req.NqnToSubsystem["not an nqn"] = ss
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.syncupCn(cnReq(1, obsPtr))
			h.syncupCntlr(cntlrReq(2, 1, false))
			bad := cntlrReq(3, 1, false)
			tc.mangle(bad)
			r := h.syncupCntlr(bad)
			if code(r) != common.ReplyCodeInvalidConf {
				t.Errorf("code %d (%v), want invalid conf", code(r), r)
			}
			if held := h.held().req.Load(); held.GetRevision() != 2 {
				t.Errorf("held revision %d after a refused conf",
					held.GetRevision())
			}
		})
	}
}
