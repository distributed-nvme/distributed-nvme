package dnagent

import (
	"context"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// GetDnSize of an aio disk answers the file's size, read again at every
// call, and the host name; a disk that is gone is an error, and no call to
// dnv_tgt is made.
func TestGetDnSize(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	mark := h.callMark()
	size := func() (*pb.GetDnSizeReply, error) {
		return h.srv.GetDnSize(context.Background(), &pb.GetDnSizeRequest{
			ClusterId: testCluster, DnId: testDn})
	}
	reply, err := size()
	if err != nil || reply.GetSize() != uint64(testDiskMiB)<<20 {
		t.Fatalf("GetDnSize %v, %v", reply, err)
	}
	if err := os.Truncate(h.opts.Disk, 2*int64(testDiskMiB)<<20); err != nil {
		t.Fatal(err)
	}
	if reply, err = size(); err != nil ||
		reply.GetSize() != 2*uint64(testDiskMiB)<<20 {
		t.Errorf("after the file grew: %v, %v", reply, err)
	}
	if err := os.Remove(h.opts.Disk); err != nil {
		t.Fatal(err)
	}
	if _, err = size(); status.Code(err) != codes.Internal {
		t.Errorf("a disk that is gone: %v", err)
	}
	if n := len(h.fake.Calls()) - mark; n != 0 {
		t.Errorf("GetDnSize of an aio disk made %d calls", n)
	}
}

// The check streams over gRPC: one reply per round; the info rides on the
// stream's first reply with an observation and whenever it differs from the
// last one sent, or when show_info asks for it; an unknown object answers
// its code with no info.
func TestCheckSideStream(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	client := h.dial()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.CheckSide(ctx)
	if err != nil {
		t.Fatal(err)
	}
	round := func(n int, show bool) *pb.CheckSideReply {
		t.Helper()
		if err := stream.Send(&pb.CheckSideRequest{ClusterId: testCluster,
			DnId: testDn, SidePointer: ptr(n), ShowInfo: show}); err != nil {
			t.Fatal(err)
		}
		reply, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if got := round(1, false); got.GetSideInfo() == nil ||
		got.GetAgentReply().GetCode() != 0 {
		t.Errorf("first round %v", got)
	}
	if got := round(1, false); got.GetSideInfo() != nil {
		t.Errorf("an unchanged round carries info: %v", got)
	}
	if got := round(1, true); got.GetSideInfo() == nil {
		t.Error("show_info carries no info")
	}
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if got := round(1, false); got.GetSideInfo().GetFence().GetTerm() != 2 {
		t.Errorf("a changed round: %v", got)
	}
	if got := round(9, false); got.GetAgentReply().GetCode() !=
		common.ReplyCodeUnknownObject || got.GetSideInfo() != nil {
		t.Errorf("an unknown side %v", got)
	}
	stream.CloseSend()
}

// Each round's read runs under the trace id the round's request carries,
// and the next round answers its observation under that id.
func TestCheckRoundsCarryTheRequestTraceId(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	client := h.dial()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dn, err := client.CheckDn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	side, err := client.CheckSide(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"aaaa000000000001", "aaaa000000000002"} {
		if err := dn.Send(&pb.CheckDnRequest{ClusterId: testCluster,
			DnId: testDn, TraceId: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := dn.Recv(); err != nil {
			t.Fatal(err)
		}
		if err := side.Send(&pb.CheckSideRequest{ClusterId: testCluster,
			DnId: testDn, SidePointer: ptr(1), TraceId: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := side.Recv(); err != nil {
			t.Fatal(err)
		}
		h.srv.reads.Wait()
		if got := h.dnInfo().GetObsStamp().GetObsTraceId(); got != id {
			t.Errorf("the disk node's read ran under %q, want %q", got, id)
		}
		if got := h.sideInfo(1).GetObsStamp().GetObsTraceId(); got != id {
			t.Errorf("the side's read ran under %q, want %q", got, id)
		}
	}
	dn.CloseSend()
	side.CloseSend()
}

// Rounds and info reads make no call; the reads rounds start change
// nothing on dnv_tgt, whatever the objects' states: a side not provisioned,
// one whose level holds its export, one whose fence waits, an exported one.
func TestCheckRoundsNeverMutate(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.addSides(2, 3, 4)
	h.syncupDn(true, 0)
	h.syncupSide(h.sideReq(2, false, 0, 0), 0)
	h.syncupSide(h.sideReq(3, true, pb.SpLevel_SP_LEVEL_NO_SIDE, 1), 0)
	h.syncupSide(h.sideReq(4, true, 0, 1), 0)
	h.connect(4, 1, true)
	h.syncupSide(h.sideReq(4, true, 0, 2), 0)
	h.srv.roundReads = true
	mark := h.callMark()
	for range 3 {
		h.dnRound("r", false)
		for n := 1; n <= 4; n++ {
			h.sideRound(n, "r", false)
			h.sideInfo(n)
		}
		h.dnInfo()
		h.srv.reads.Wait()
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("rounds and their reads changed %v", m)
	}
}

// GetSideInfo answers as a check round does, from the side's observation:
// the same code, revision, info and observation; neither makes a call.
func TestGetSideInfoAnswersAsACheckRound(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	mark := h.callMark()
	info := h.sideInfo(1)
	round := h.sideRound(1, "r", true)
	if !sameObs(info, round) || !proto.Equal(info.GetSideInfo(),
		round.GetSideInfo()) || info.GetAgentReply().GetCode() !=
		round.GetAgentReply().GetCode() {
		t.Errorf("info %v, round %v", info, round)
	}
	if n := len(h.fake.Calls()) - mark; n != 0 {
		t.Errorf("%d calls", n)
	}
}
