// Tests of the commands the dn smoke leans on beyond the syncups and the
// rounds: the wait-export poller and its judge, host-nqn, and get-dn-info's
// read of the io stats.
package main

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// hostA is the host NQN of cntlr 0x16 of pool 0x10 in cluster 1 at term 1.
var hostA = common.NewNameFmt("").CntlrHostNqn(1, 0x10, 0x16, 1)

// sideReply is reply's CheckSideReply with a side info: the export row's
// status and, when term is not 0, the pool's fence at term for hostA.
func sideReply(code uint32, obs, answer int, export pb.ResStatus,
	term uint64, confirmed bool) *pb.CheckSideReply {
	r := reply(code, obs, answer, -1)
	r.SideInfo = &pb.SideInfo{
		ExportInfo: &pb.ResInfo{Status: export, Details: "row " +
			export.String()},
	}
	if term != 0 {
		r.SideInfo.Fence = &pb.FenceInfo{Term: term, HostNqn: hostA,
			Confirmed: confirmed}
	}
	return r
}

func TestExportWantJudge(t *testing.T) {
	ok := pb.ResStatus_RES_STATUS_OK
	for _, tc := range []struct {
		name  string
		want  exportWant
		reply *pb.CheckSideReply
		done  bool
		why   string
	}{
		{"exported, no fence asked", exportWant{},
			sideReply(0, 1, 2, ok, 0, false), true, ""},
		{"another code", exportWant{},
			sideReply(common.ReplyCodeLeftover, 1, 2, ok, 0, false), false,
			"agent_reply.code = 4"},
		{"the code asked for", exportWant{code: common.ReplyCodeLeftover},
			sideReply(common.ReplyCodeLeftover, 1, 2, ok, 0, false), true, ""},
		{"export pending", exportWant{},
			sideReply(0, 1, 2, pb.ResStatus_RES_STATUS_PENDING, 0, false),
			false, "export_info is RES_STATUS_PENDING"},
		{"export error", exportWant{},
			sideReply(0, 1, 2, pb.ResStatus_RES_STATUS_ERROR, 0, false),
			false, "export_info is RES_STATUS_ERROR"},
		{"fence confirmed", exportWant{fenceTerm: 1, fenceHost: hostA},
			sideReply(0, 1, 2, ok, 1, true), true, ""},
		{"fence unconfirmed", exportWant{fenceTerm: 1, fenceHost: hostA},
			sideReply(0, 1, 2, ok, 1, false), false, "confirmed false"},
		{"fence of an older term", exportWant{fenceTerm: 2, fenceHost: hostA},
			sideReply(0, 1, 2, ok, 1, true), false, "{term 1,"},
		{"fence of another host", exportWant{fenceTerm: 1, fenceHost: "h"},
			sideReply(0, 1, 2, ok, 1, true), false, "want {term 1, host \"h\""},
		{"no fence held", exportWant{fenceTerm: 1, fenceHost: hostA},
			sideReply(0, 1, 2, ok, 0, false), false, "{term 0,"},
	} {
		done, why := tc.want.judge(tc.reply)
		if done != tc.done || !strings.Contains(why, tc.why) {
			t.Errorf("%s: judge = %v, %q; want %v and a reason with %q",
				tc.name, done, why, tc.done, tc.why)
		}
	}
}

func TestExportWantCheckRefusesAHalfFence(t *testing.T) {
	for _, w := range []exportWant{{fenceTerm: 1}, {fenceHost: hostA}} {
		if err := w.check(); err == nil {
			t.Errorf("%+v passed the check", w)
		}
	}
	for _, w := range []exportWant{{}, {fenceTerm: 1, fenceHost: hostA}} {
		if err := w.check(); err != nil {
			t.Errorf("%+v: %v", w, err)
		}
	}
}

// serveScripted serves agent on a TCP port of the loopback, which a child
// process running the driver's main dials, and returns its address.
func serveScripted(t *testing.T, agent pb.DiskNodeAgentServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterDiskNodeAgentServer(srv, agent)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// The fresh rule takes the third reply; the poll then samples each newer
// observation until the export stands with the fence confirmed.
func waitScript() []*pb.CheckSideReply {
	ok := pb.ResStatus_RES_STATUS_OK
	return []*pb.CheckSideReply{
		sideReply(0, 50, 100, pb.ResStatus_RES_STATUS_ERROR, 0, false),
		sideReply(0, 150, 200, pb.ResStatus_RES_STATUS_ERROR, 0, false),
		sideReply(common.ReplyCodeLeftover, 250, 300,
			pb.ResStatus_RES_STATUS_ERROR, 1, false),
		sideReply(0, 450, 500, pb.ResStatus_RES_STATUS_PENDING, 1, false),
		sideReply(0, 650, 700, ok, 1, true),
	}
}

func TestWaitExportPrintsTheReplyItStopsAt(t *testing.T) {
	agent := &scriptedAgent{replies: waitScript()}
	addr := serveScripted(t, agent)
	code, stdout, stderr := runMainOut(t, "wait-export", "--addr", addr,
		"--sp", "0x10", "--leg", "0x12", "--side", "0x13",
		"--fence-term", "1", "--fence-host", hostA,
		"--interval", "0.01", "--timeout", "10", "--trace-id", "stage")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	var got struct {
		ObsStamp struct {
			AnswerTime string `json:"answer_time"`
		} `json:"obs_stamp"`
		SideInfo struct {
			Fence struct {
				Term      string `json:"term"`
				Confirmed bool   `json:"confirmed"`
			} `json:"fence"`
		} `json:"side_info"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if got.ObsStamp.AnswerTime != "2026-01-02T03:04:05.700Z" ||
		got.SideInfo.Fence.Term != "1" || !got.SideInfo.Fence.Confirmed {
		t.Fatalf("printed %s, want the reply answered at +700ms", stdout)
	}
	for i, req := range agent.got {
		if req.GetSidePointer().GetSideId() != 0x13 || !req.GetShowInfo() ||
			req.GetTraceId() != "stage" {
			t.Fatalf("round %d sent %v", i+1, req)
		}
	}
}

func TestWaitExportFailsOnAnErrorRowWhenAsked(t *testing.T) {
	agent := &scriptedAgent{replies: waitScript()}
	addr := serveScripted(t, agent)
	code, _, stderr := runMainOut(t, "wait-export", "--addr", addr,
		"--sp", "0x10", "--leg", "0x12", "--side", "0x13",
		"--fence-term", "1", "--fence-host", hostA, "--fail-on-error",
		"--interval", "0.01", "--timeout", "10")
	if code != 1 || !strings.Contains(stderr, "export_info is ERROR") {
		t.Fatalf("exit %d, stderr %q; want exit 1 naming the error row",
			code, stderr)
	}
}

func TestWaitExportEndsAtItsTimeoutNamingWhy(t *testing.T) {
	agent := &scriptedAgent{replies: waitScript()[:4]}
	addr := serveScripted(t, agent)
	code, _, stderr := runMainOut(t, "wait-export", "--addr", addr,
		"--sp", "0x10", "--leg", "0x12", "--side", "0x13",
		"--fence-term", "1", "--fence-host", hostA,
		"--interval", "0.01", "--timeout", "1")
	if code != 1 || !strings.Contains(stderr, "did not stand within 1s") ||
		!strings.Contains(stderr, "export_info is RES_STATUS_PENDING") {
		t.Fatalf("exit %d, stderr %q; want exit 1 naming the pending row",
			code, stderr)
	}
}

func TestWaitExportFailsOnAnUnknownSide(t *testing.T) {
	agent := &scriptedAgent{replies: []*pb.CheckSideReply{
		reply(common.ReplyCodeUnknownObject, -1, 100, -1)}}
	addr := serveScripted(t, agent)
	code, _, stderr := runMainOut(t, "wait-export", "--addr", addr,
		"--sp", "0x10", "--leg", "0x12", "--side", "0x13", "--timeout", "5")
	if code != 1 || !strings.Contains(stderr, "holds no such side") {
		t.Fatalf("exit %d, stderr %q; want exit 1 naming the unknown side",
			code, stderr)
	}
}

func TestWaitExportRefusesAHalfFence(t *testing.T) {
	code, _, stderr := runMainOut(t, "wait-export", "--addr", "127.0.0.1:1",
		"--sp", "0x10", "--fence-term", "1", "--timeout", "1")
	if code != 1 || !strings.Contains(stderr, "go together") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
}

func TestHostNqnIsTheCntlrsHostAtTheTerm(t *testing.T) {
	code, stdout, stderr := runMainOut(t, "host-nqn", "--cluster", "1",
		"--sp", "0x10", "--cntlr", "0x16", "--term", "1")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if got["host_nqn"] != hostA ||
		got["host_id"] != common.NvmeHostId(hostA) || len(got) != 2 {
		t.Fatalf("printed %v, want %s and its host id", got, hostA)
	}
	parts, ok := common.ParseNqn(hostA)
	if !ok || parts.Kind != common.NqnKindCntlrHost ||
		len(parts.Ids) != 4 || parts.Ids[2] != 0x16 || parts.Ids[3] != 1 {
		t.Fatalf("%s parses as %+v, %v", hostA, parts, ok)
	}
	if _, err := cntlrHostNqn(1, 0x10, 0x16, 0); err == nil {
		t.Fatal("term 0 gave a host NQN")
	}
	code, _, stderr = runMainOut(t, "host-nqn", "--sp", "0x10",
		"--cntlr", "0x16")
	if code != 1 || !strings.Contains(stderr, "--term is required") {
		t.Fatalf("no --term: exit %d, stderr %q", code, stderr)
	}
}

// infoAgent answers GetDnInfo with code 0 and records each request.
type infoAgent struct {
	pb.UnimplementedDiskNodeAgentServer
	got chan *pb.GetDnInfoRequest
}

func (a *infoAgent) GetDnInfo(_ context.Context, req *pb.GetDnInfoRequest) (
	*pb.GetDnInfoReply, error) {
	a.got <- req
	return &pb.GetDnInfoReply{AgentReply: &pb.AgentReply{},
		DiskIoStat: &pb.BdevIoStat{BdevName: "disk"}}, nil
}

func TestGetDnInfoAsksForTheIoStatsOnlyWhenTold(t *testing.T) {
	agent := &infoAgent{got: make(chan *pb.GetDnInfoRequest, 2)}
	addr := serveScripted(t, agent)
	for _, tc := range []struct {
		flags []string
		want  bool
	}{{nil, false}, {[]string{"--read-io-stats"}, true}} {
		argv := append([]string{"get-dn-info", "--addr", addr, "--dn", "7"},
			tc.flags...)
		code, stdout, stderr := runMainOut(t, argv...)
		if code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", argv, code, stderr)
		}
		req := <-agent.got
		if req.GetReadIoStats() != tc.want || req.GetDnId() != 7 {
			t.Fatalf("%v sent %v", argv, req)
		}
		if !strings.Contains(stdout, `"disk_io_stat":{"bdev_name":"disk"}`) {
			t.Fatalf("%v printed %q", argv, stdout)
		}
	}
}
