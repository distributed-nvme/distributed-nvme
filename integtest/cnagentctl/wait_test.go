package main

import (
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestWaitCntlrJudgesTheTypedFields pins wait-cntlr's judge: the code, the
// term served, the term released, and every gate with no base, a report
// with no gate never counting as one whose gates have none.
func TestWaitCntlrJudgesTheTypedFields(t *testing.T) {
	gates := func(states ...pb.GateState) map[uint64]*pb.CntlrInfo_GateInfo {
		out := map[uint64]*pb.CntlrInfo_GateInfo{}
		for i, s := range states {
			out[uint64(0x30+i)] = &pb.CntlrInfo_GateInfo{State: s}
		}
		return out
	}
	reply := func(code uint32, info *pb.CntlrInfo) *pb.CheckCntlrReply {
		return &pb.CheckCntlrReply{AgentReply: &pb.AgentReply{Code: code},
			CntlrInfo: info}
	}
	for _, tc := range []struct {
		name  string
		want  cntlrWant
		reply *pb.CheckCntlrReply
		done  bool
		why   string
	}{
		{"served", cntlrWant{termServed: 3},
			reply(0, &pb.CntlrInfo{TermServed: 3}), true, ""},
		{"an older term served", cntlrWant{termServed: 3},
			reply(0, &pb.CntlrInfo{TermServed: 2}), false, "term_served is 2"},
		{"another code", cntlrWant{termServed: 3},
			reply(4, &pb.CntlrInfo{TermServed: 3}), false, "code = 4"},
		{"released", cntlrWant{released: 2},
			reply(0, &pb.CntlrInfo{Released: 2}), true, ""},
		{"not released", cntlrWant{released: 2},
			reply(0, &pb.CntlrInfo{}), false, "released is 0"},
		{"no base", cntlrWant{gatesNoBase: true}, reply(0, &pb.CntlrInfo{
			NsIdToGateInfo: gates(pb.GateState_GATE_STATE_NO_BASE)}),
			true, ""},
		{"a gate suspended", cntlrWant{gatesNoBase: true},
			reply(0, &pb.CntlrInfo{NsIdToGateInfo: gates(
				pb.GateState_GATE_STATE_NO_BASE,
				pb.GateState_GATE_STATE_SUSPENDED)}),
			false, "GATE_STATE_SUSPENDED"},
		{"no gate", cntlrWant{gatesNoBase: true}, reply(0, &pb.CntlrInfo{}),
			false, "no gate"},
	} {
		done, why := tc.want.judge(tc.reply)
		if done != tc.done || !strings.Contains(why, tc.why) {
			t.Errorf("%s: %t %q, want %t %q", tc.name, done, why, tc.done,
				tc.why)
		}
	}
	if err := (cntlrWant{}).check(); err == nil {
		t.Error("a want of the code alone passed its check")
	}
}
