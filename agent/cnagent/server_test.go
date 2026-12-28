package cnagent

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// serveBufconn serves the harness's agent over an in-memory listener and
// returns a client of it.
func serveBufconn(t *testing.T, s *CnAgentServer) pb.ControllerNodeAgentClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	s.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return pb.NewControllerNodeAgentClient(conn)
}

// While the startup pass runs, every call is answered "starting": the
// syncups, the info reads, the store and the pushes with code 6, the check
// rounds too, and the reads whose replies carry no code with gRPC
// Unavailable; GetCnSize answers.
func TestEveryCallAnswersStartingWhileTheStartRuns(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.Prepare(h.ctx)
	c := serveBufconn(t, h.s)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	starting := uint32(common.ReplyCodeStarting)
	if r, err := c.SyncupCn(ctx, cnReq(1)); err != nil || code(r) != starting {
		t.Errorf("SyncupCn: %v %v", r, err)
	}
	if r, err := c.SyncupCntlr(ctx, cntlrReq(1, 1, true)); err != nil ||
		code(r) != starting {
		t.Errorf("SyncupCntlr: %v %v", r, err)
	}
	if r, err := c.GetCnInfo(ctx, &pb.GetCnInfoRequest{}); err != nil ||
		code(r) != starting {
		t.Errorf("GetCnInfo: %v %v", r, err)
	}
	if r, err := c.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{}); err != nil ||
		code(r) != starting {
		t.Errorf("GetCntlrInfo: %v %v", r, err)
	}
	if r, err := c.GetCnStore(ctx, &pb.GetCnStoreRequest{}); err != nil ||
		code(r) != starting {
		t.Errorf("GetCnStore: %v %v", r, err)
	}
	if r, err := c.PushCloneBitmap(ctx, &pb.PushCloneBitmapRequest{}); err != nil ||
		code(r) != starting {
		t.Errorf("PushCloneBitmap: %v %v", r, err)
	}
	if _, err := c.GetThinDeviceBm(ctx, &pb.GetThinDeviceBmRequest{}); status.Code(err) != codes.Unavailable {
		t.Errorf("GetThinDeviceBm: %v", err)
	}
	if _, err := c.InspectGrp(ctx, &pb.InspectGrpRequest{}); status.Code(err) != codes.Unavailable {
		t.Errorf("InspectGrp: %v", err)
	}
	stream, err := c.CheckCntlr(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.CheckCntlrRequest{}); err != nil {
		t.Fatal(err)
	}
	if r, err := stream.Recv(); err != nil || code(r) != starting {
		t.Errorf("CheckCntlr: %v %v", r, err)
	}
	if r, err := c.GetCnSize(ctx, &pb.GetCnSizeRequest{}); err != nil ||
		r.GetSize() != 1<<40 {
		t.Errorf("GetCnSize: %v %v", r, err)
	}
}

// A check round answers from the object's observation: unknown objects
// with code 2, the info on the stream's first reply and again only when it
// changes or show_info asks; the syncup's reply carries the revision and
// the stamp.
func TestCheckStreamsAnswerTheObservation(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	c := serveBufconn(t, h.s)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := c.CheckCntlr(ctx)
	if err != nil {
		t.Fatal(err)
	}
	round := func(show bool) *pb.CheckCntlrReply {
		t.Helper()
		if err := stream.Send(&pb.CheckCntlrRequest{ClusterId: testCluster,
			CnId: testCn, CntlrPointer: testPtr(testSp, testCntlr),
			ShowInfo: show}); err != nil {
			t.Fatal(err)
		}
		r, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := round(false); code(r) != common.ReplyCodeUnknownObject {
		t.Fatalf("unknown cntlr: %v", r)
	}
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	reply := h.syncupCntlr(cntlrReq(7, 3, false))
	if code(reply) != 0 || reply.GetRevision() != 7 ||
		reply.GetObsStamp().GetObsTime() == nil {
		t.Fatalf("syncup: %v", reply)
	}
	first := round(false)
	if first.GetRevision() != 7 || first.GetCntlrInfo() == nil {
		t.Fatalf("first round: %v", first)
	}
	if again := round(false); again.GetCntlrInfo() != nil {
		t.Errorf("an unchanged info rode again: %v", again)
	}
	if shown := round(true); shown.GetCntlrInfo() == nil {
		t.Error("show_info carried no info")
	}
	info, err := c.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr)})
	if err != nil || info.GetRevision() != 7 ||
		info.GetCntlrInfo().GetSsIdToSubsystem()[testSs] == nil {
		t.Errorf("GetCntlrInfo: %v %v", info, err)
	}
	cn, err := c.GetCnInfo(ctx, &pb.GetCnInfoRequest{ClusterId: testCluster,
		CnId: testCn})
	if err != nil || cn.GetCnInfo().GetDataPlane().GetInstance() !=
		h.fake.Instance() || cn.GetCnInfo().GetListenerInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("GetCnInfo: %v %v", cn, err)
	}
}

// A round starts the object's background read (dnagent.md SH29), which
// stores a newer observation of the cntlr.
func TestARoundStartsARead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 1, false))
	h.s.roundReads = true
	st := h.held()
	h.s.mu.Lock()
	before := st.obs.LatestLocked().Time
	h.s.mu.Unlock()
	h.s.checkCntlrRound(h.ctx, &pb.CheckCntlrRequest{ClusterId: testCluster,
		CnId: testCn, CntlrPointer: testPtr(testSp, testCntlr)}, nil)
	h.s.reads.Wait()
	h.s.mu.Lock()
	after := st.obs.LatestLocked()
	h.s.mu.Unlock()
	if !after.Time.After(before) || after.Revision != 2 {
		t.Errorf("the read stored %v (before %v)", after, before)
	}
}

// The details of a starting reply name why dnv_tgt is refused.
func TestStartingReplyNamesTheRefusal(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.dp.refuse("dnv_tgt at x is refused: zero_on_allocate is not true")
	if d := h.s.startingReply().GetDetails(); !strings.Contains(d,
		"zero_on_allocate") {
		t.Errorf("details %q", d)
	}
}
