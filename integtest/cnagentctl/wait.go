package main

import (
	"flag"
	"fmt"
	"slices"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// cntlrWant is what wait-cntlr waits for in a cntlr's report: the reply
// code, and each of the typed fields a flag names: the term served (a
// primary's term file served and its listener optimized), the term
// released (a standby's HOLD ended), every gate with no base (a FLIP
// ended). A zero term asks nothing of its field.
type cntlrWant struct {
	code        uint32
	termServed  uint64
	released    uint64
	gatesNoBase bool
}

// check refuses a want that asks for nothing but the code.
func (w cntlrWant) check() error {
	if w.termServed == 0 && w.released == 0 && !w.gatesNoBase {
		return fmt.Errorf("give --term-served, --released or " +
			"--gates-no-base")
	}
	return nil
}

// judge says whether one sample meets the want, and if not, why, for the
// message of a poll that ends without it.
func (w cntlrWant) judge(reply *pb.CheckCntlrReply) (bool, string) {
	if code := reply.GetAgentReply().GetCode(); code != w.code {
		return false, fmt.Sprintf("agent_reply.code = %d (%s), want %d", code,
			oneLine(reply.GetAgentReply().GetDetails()), w.code)
	}
	info := reply.GetCntlrInfo()
	if w.termServed != 0 && info.GetTermServed() != w.termServed {
		return false, fmt.Sprintf("term_served is %d, want %d",
			info.GetTermServed(), w.termServed)
	}
	if w.released != 0 && info.GetReleased() != w.released {
		return false, fmt.Sprintf("released is %d, want %d",
			info.GetReleased(), w.released)
	}
	if w.gatesNoBase {
		gates := info.GetNsIdToGateInfo()
		if len(gates) == 0 {
			return false, "the report shows no gate"
		}
		for _, id := range sortedIds(gates) {
			if s := gates[id].GetState(); s != pb.GateState_GATE_STATE_NO_BASE {
				return false, fmt.Sprintf("the gate of namespace %#x is %s",
					id, s)
			}
		}
		for _, id := range sortedIds(info.GetXferIdToGateInfo()) {
			s := info.GetXferIdToGateInfo()[id].GetState()
			if s != pb.GateState_GATE_STATE_NO_BASE {
				return false, fmt.Sprintf("the gate of transfer %#x is %s",
					id, s)
			}
		}
	}
	return true, ""
}

// sortedIds are a map's uint64 keys, ascending.
func sortedIds[V any](m map[uint64]V) []uint64 {
	out := make([]uint64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// cmdWaitCntlr polls one cntlr until its report meets the want (cntlrWant):
// --term-served, --released and --gates-no-base, the reply's code being
// --expect-code. It prints the reply it stops at, so the caller reads its
// other fields. A new primary's lease wait ends in a background waiter of
// the agent, which only a later report shows, and only a check round
// starts a read of the node (dnagent.md SH29), so the poll samples with
// rounds on one stream, as wait-hydrated does, its first sample a fresh
// one. An unknown cntlr fails at once.
func cmdWaitCntlr(args []string) {
	var g globals
	fs := flag.NewFlagSet("wait-cntlr", flag.ExitOnError)
	g.bind(fs, false)
	sp, cntlr := cntlrPointerFlags(fs)
	var termServed, released hexUint
	fs.Var(&termServed, "term-served",
		"the term the report's term_served must show")
	fs.Var(&released, "released", "the term the report's released must show")
	gatesNoBase := fs.Bool("gates-no-base", false,
		"every gate of the report with no base")
	interval := fs.Float64("interval", 0.5, "seconds between samples")
	limit := fs.Float64("timeout", 120, "seconds to wait")
	parseFlags(fs, args)

	want := cntlrWant{code: uint32(g.expectCode),
		termServed: uint64(termServed), released: uint64(released),
		gatesNoBase: *gatesNoBase}
	if err := want.check(); err != nil {
		die("%v", err)
	}
	conn, client, err := g.dial()
	if err != nil {
		die("%v", err)
	}
	defer conn.Close()

	ctx, cancel := g.ctxFor(*limit)
	defer cancel()
	stream, err := client.CheckCntlr(ctx)
	if err != nil {
		die("CheckCntlr failed: %v", err)
	}
	samples := &sampler{
		ctx: ctx,
		round: streamRounds(stream, &pb.CheckCntlrRequest{
			ClusterId:    uint64(g.cluster),
			CnId:         uint64(g.cn),
			CntlrPointer: cntlrPointerOf(sp, cntlr),
			ShowInfo:     true,
			TraceId:      g.traceId,
		}),
		interval: time.Duration(*interval * float64(time.Second)),
		period:   freshPeriod,
	}
	why := "no sample yet"
	for {
		sample, err := samples.next()
		if err != nil {
			if ctx.Err() != nil {
				die("the cntlr's report did not show it within %gs: %s (%s)",
					*limit, why, samples.rule.describe())
			}
			die("CheckCntlr failed: %v", err)
		}
		reply := sample.(*pb.CheckCntlrReply)
		if reply.GetAgentReply().GetCode() == common.ReplyCodeUnknownObject {
			emit(reply)
			die("the agent holds no such cntlr: %s",
				reply.GetAgentReply().GetDetails())
		}
		var done bool
		done, why = want.judge(reply)
		if done {
			emit(reply)
			return
		}
	}
}
