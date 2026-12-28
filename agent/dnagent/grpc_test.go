package dnagent

import (
	"context"
	"net"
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

// dial serves the harness's agent over a gRPC connection in memory.
func (h *harness) dial() pb.DiskNodeAgentClient {
	h.t.Helper()
	lis := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	h.srv.Register(grpcServer)
	go grpcServer.Serve(lis)
	h.t.Cleanup(grpcServer.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (
			net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { conn.Close() })
	return pb.NewDiskNodeAgentClient(conn)
}

// The service over gRPC: every method answers; the check streams answer one
// reply per round, the info on the first reply and on a change only unless
// show_info asks for it; GetDnInfo reads the disk's counters on request.
func TestServiceOverGrpc(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	client := h.dial()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.GetDnSize(ctx, &pb.GetDnSizeRequest{
		ClusterId: testCluster, DnId: testDn}); err != nil {
		t.Errorf("GetDnSize: %v", err)
	}
	info, err := client.GetDnInfo(ctx, &pb.GetDnInfoRequest{
		ClusterId: testCluster, DnId: testDn, ReadIoStats: true})
	if err != nil || info.GetDnInfo() == nil ||
		info.GetDiskIoStat().GetBdevName() != h.ids().diskBdev() ||
		info.GetDiskIoStat().GetReadError() != "" {
		t.Errorf("GetDnInfo: %v, %v", info, err)
	}
	dnStream, err := client.CheckDn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for round, showInfo := range []bool{false, false, true} {
		if err := dnStream.Send(&pb.CheckDnRequest{ClusterId: testCluster,
			DnId: testDn, ShowInfo: showInfo}); err != nil {
			t.Fatal(err)
		}
		reply, err := dnStream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := reply.GetDnInfo() != nil, round != 1; got != want {
			t.Errorf("round %d carries info %v, want %v", round, got, want)
		}
		if reply.GetAgentReply().GetCode() != 0 {
			t.Errorf("round %d: %v", round, reply.GetAgentReply())
		}
	}
	dnStream.CloseSend()
	sideStream, err := client.CheckSide(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := sideStream.Send(&pb.CheckSideRequest{ClusterId: testCluster,
		DnId: testDn, SidePointer: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	reply, err := sideStream.Recv()
	if err != nil || !reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("CheckSide: %v, %v", reply, err)
	}
	sideStream.CloseSend()
}

// A starting agent answers every call with the starting code, and a call
// whose reply carries no code with Unavailable.
func TestStartingOverGrpc(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	h.srv = NewDnAgentServer(h.opts)
	h.srv.Prepare(context.Background())
	client := h.dial()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.GetDnSize(ctx, &pb.GetDnSizeRequest{}); status.Code(
		err) != codes.Unavailable {
		t.Errorf("GetDnSize: %v", err)
	}
	dn, err := client.SyncupDn(ctx, h.dnRequest(false))
	if err != nil || dn.GetAgentReply().GetCode() != common.ReplyCodeStarting ||
		dn.GetObsStamp().GetAgentStartTime() == nil {
		t.Errorf("SyncupDn: %v, %v", dn, err)
	}
	side, err := client.GetSideInfo(ctx, &pb.GetSideInfoRequest{
		ClusterId: testCluster, DnId: testDn, SidePointer: ptr(1)})
	if err != nil || side.GetAgentReply().GetCode() != common.ReplyCodeStarting {
		t.Errorf("GetSideInfo: %v, %v", side, err)
	}
}
