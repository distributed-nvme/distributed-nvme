package cnagent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A dnv_tgt the running agent refuses (dnagent.md SH33; dataplane.md DP19;
// cnagent.md CN38) puts it back in the starting state for as long as it
// refuses it, not during its start alone.

// refusedSwap replaces the harness's dnv_tgt, on its socket, by a fake of
// opts (its role's name kept, so its socket is the agent's), and answers
// it.
func refusedSwap(t *testing.T, h *harness, opts tgtfake.Options) *tgtfake.Fake {
	t.Helper()
	dir := filepath.Dir(h.fake.Socket())
	media := h.fake.Media()
	h.fake.Close()
	opts.Name, opts.Media = "cn", media
	f := tgtfake.New(opts)
	if err := f.Start(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	h.fake = f
	return f
}

// refusedLatest is the harness cntlr's latest observation.
func refusedLatest(h *harness) cntlrObs {
	st := h.held()
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return st.obs.LatestLocked()
}

// refusedEventually waits until cond holds, failing the test after 10 s.
func refusedEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("not reached: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// refusedEveryCallStarts fails the test unless every call answers that the
// agent is starting, naming want, with the agent's start time: the
// syncups, the info reads, the store and the pushes with code 6, a check
// round too, and the reads whose replies carry no code with gRPC
// Unavailable; GetCnSize answers.
func refusedEveryCallStarts(t *testing.T, h *harness, want string,
	start time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	starting := uint32(common.ReplyCodeStarting)
	ptr := testPtr(testSp, testCntlr)
	check := func(what string, reply interface {
		GetAgentReply() *pb.AgentReply
	}, err error) {
		t.Helper()
		if err != nil || code(reply) != starting ||
			!strings.Contains(reply.GetAgentReply().GetDetails(), want) {
			t.Errorf("%s: %v %v, want code %d naming %q", what, reply, err,
				starting, want)
		}
	}
	stamped := func(what string, stamp *pb.ObsStamp) {
		t.Helper()
		if got := stamp.GetAgentStartTime().AsTime(); !got.Equal(start) {
			t.Errorf("%s: start time %v, was %v", what, got, start)
		}
	}
	cn, err := h.s.SyncupCn(ctx, cnReq(9, ptr))
	check("SyncupCn", cn, err)
	stamped("SyncupCn", cn.GetObsStamp())
	cntlr, err := h.s.SyncupCntlr(ctx, cntlrReq(9, 1, false))
	check("SyncupCntlr", cntlr, err)
	stamped("SyncupCntlr", cntlr.GetObsStamp())
	r1, err := h.s.GetCnInfo(ctx, &pb.GetCnInfoRequest{ClusterId: testCluster,
		CnId: testCn})
	check("GetCnInfo", r1, err)
	r2, err := h.s.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
		ClusterId: testCluster, CnId: testCn, CntlrPointer: ptr})
	check("GetCntlrInfo", r2, err)
	r3, err := h.s.GetCnStore(ctx, &pb.GetCnStoreRequest{
		ClusterId: testCluster})
	check("GetCnStore", r3, err)
	r4, err := h.s.PushCloneBitmap(ctx, &pb.PushCloneBitmapRequest{
		ClusterId: testCluster, CnId: testCn, CntlrPointer: ptr})
	check("PushCloneBitmap", r4, err)
	round, _ := h.s.checkCntlrRound(ctx, &pb.CheckCntlrRequest{
		ClusterId: testCluster, CnId: testCn, CntlrPointer: ptr}, nil)
	check("CheckCntlr", round, nil)
	stamped("CheckCntlr", round.GetObsStamp())
	cnRound, _ := h.s.checkCnRound(ctx, &pb.CheckCnRequest{
		ClusterId: testCluster, CnId: testCn}, nil)
	check("CheckCn", cnRound, nil)
	if _, err := h.s.GetThinDeviceBm(ctx, &pb.GetThinDeviceBmRequest{
		ClusterId: testCluster, CnId: testCn, SpId: testSp,
		CntlrId: testCntlr, TdId: testTd}); status.Code(err) !=
		codes.Unavailable || !strings.Contains(err.Error(), want) {
		t.Errorf("GetThinDeviceBm: %v", err)
	}
	if _, err := h.s.InspectGrp(ctx, &pb.InspectGrpRequest{
		ClusterId: testCluster, CnId: testCn, SpId: testSp,
		CntlrId: testCntlr, GrpId: testDataGrp}); status.Code(err) !=
		codes.Unavailable || !strings.Contains(err.Error(), want) {
		t.Errorf("InspectGrp: %v", err)
	}
	if r, err := h.s.GetCnSize(ctx, &pb.GetCnSizeRequest{}); err != nil ||
		r.GetSize() != 1<<40 {
		t.Errorf("GetCnSize: %v %v", r, err)
	}
}

// A dnv_tgt the running agent refuses, met first by a converge or a
// background read, of a cntlr or of the CN: the converge answers that the
// agent is starting, naming the refusal, and stores no observation, the
// request it saved staying the desired state; a read stores nothing; from
// then on every call answers as at the start, with the start time the
// agent started with, and the refused process gets no call that changes
// anything. A process the agent accepts ends that: the data-plane loop
// judges it again, and the agent answers and converges again.
func TestRefusedDataPlaneWhileRunning(t *testing.T) {
	for _, first := range []string{"SyncupCntlr", "SyncupCn", "cntlr read",
		"cn read"} {
		t.Run(first, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			ptr := testPtr(testSp, testCntlr)
			h.syncupCn(cnReq(1, ptr))
			r := h.syncupCntlr(cntlrReq(2, 1, false))
			if code(r) != 0 {
				t.Fatalf("syncup: %v", r.GetAgentReply())
			}
			start := r.GetObsStamp().GetAgentStartTime().AsTime()
			before := refusedLatest(h)

			bad := refusedSwap(t, h, tgtfake.Options{Role: tgtfake.RoleDN})
			const why = "zero_on_allocate is not true"
			switch first {
			case "SyncupCntlr":
				reply := h.syncupCntlr(cntlrReq(3, 1, false))
				if code(reply) != common.ReplyCodeStarting ||
					!strings.Contains(reply.GetAgentReply().GetDetails(),
						why) || reply.GetCntlrInfo() != nil {
					t.Fatalf("the converge on a refused process: %v",
						reply)
				}
				if rev := h.held().req.Load().GetRevision(); rev != 3 {
					t.Errorf("held revision %d, want the saved request's 3",
						rev)
				}
			case "SyncupCn":
				reply := h.syncupCn(cnReq(2, ptr))
				if code(reply) != common.ReplyCodeStarting ||
					!strings.Contains(reply.GetAgentReply().GetDetails(),
						why) || reply.GetCnInfo() != nil {
					t.Fatalf("the converge on a refused process: %v",
						reply)
				}
			case "cntlr read":
				h.s.refreshCntlr(h.ctx, testKey, h.held())
			case "cn read":
				key := cnKey(testCluster, testCn)
				st := h.s.getCn(key)
				h.s.mu.Lock()
				cnBefore := st.obs.LatestLocked()
				h.s.mu.Unlock()
				h.s.refreshCn(h.ctx, key, st)
				h.s.mu.Lock()
				cnAfter := st.obs.LatestLocked()
				h.s.mu.Unlock()
				if !cnAfter.Time.Equal(cnBefore.Time) {
					t.Errorf("the cn read stored an observation")
				}
			}
			if after := refusedLatest(h); !after.Time.Equal(before.Time) ||
				after.Revision != before.Revision {
				t.Errorf("an observation was stored at revision %d",
					after.Revision)
			}
			if !h.s.starting() {
				t.Fatal("the agent trusts the refused process")
			}
			refusedEveryCallStarts(t, h, why, start)
			for _, c := range bad.Calls() {
				if c.Mutating() {
					t.Errorf("%s %s reached the refused process", c.Method,
						c.Params)
				}
			}

			good := refusedSwap(t, h, tgtfake.Options{Role: tgtfake.RoleCN})
			refusedEventually(t, "the accepted process", func() bool {
				return !h.s.starting()
			})
			reply := h.syncupCntlr(cntlrReq(4, 1, false))
			if c := code(reply); c != 0 {
				t.Fatalf("a syncup on the accepted process: %v",
					reply.GetAgentReply())
			}
			if !reply.GetObsStamp().GetDataPlaneRestarted() {
				t.Error("the new process is no restart of the data plane")
			}
			if got := reply.GetObsStamp().GetAgentStartTime().AsTime(); !got.Equal(start) {
				t.Errorf("start time %v, was %v", got, start)
			}
			if inst, _ := h.s.dp.current(); inst != good.Instance() {
				t.Errorf("instance %s, want the accepted %s", inst,
					good.Instance())
			}
		})
	}
}
