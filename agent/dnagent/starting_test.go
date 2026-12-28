package dnagent

import (
	"context"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// startHeld starts a new server over the harness's store with its startup
// pass held at its first call of method; it answers the hold and a channel
// closed once the pass ends.
func (h *harness) startHeld(method string) (holdRelease func(), done <-chan struct{}) {
	h.t.Helper()
	if h.stop != nil {
		h.shutdown()
	}
	hold := h.holdNext(method)
	h.srv = NewDnAgentServer(h.opts)
	shorten(h.srv)
	h.ctx, h.stop = context.WithCancel(context.Background())
	h.t.Cleanup(h.shutdown)
	h.srv.Prepare(h.ctx)
	srv, ctx := h.srv, h.ctx
	done = within(func() {
		if err := srv.Reconcile(ctx); err != nil {
			h.t.Errorf("Reconcile: %v", err)
		}
	})
	reached(h.t, hold)
	return hold.Release, done
}

// A server whose startup pass runs answers every round and every info read
// with the starting code and the agent's start time, and refuses every
// syncup so; once the pass ends, the same requests are answered as usual.
func TestAStartingAgentAnswersStarting(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	release, done := h.startHeld(tgt.MethodBdevGetBdevs)
	for name, reply := range map[string]stamped{
		"dn info":    h.dnInfo(),
		"side info":  h.sideInfo(1),
		"dn round":   h.dnRound("r", false),
		"side round": h.sideRound(1, "r", false),
	} {
		if reply.GetAgentReply().GetCode() != common.ReplyCodeStarting ||
			reply.GetObsStamp().GetAgentStartTime() == nil ||
			reply.GetObsStamp().GetObsTime() != nil {
			t.Errorf("%s while starting: %v", name, reply)
		}
	}
	dn, _ := h.srv.SyncupDn(context.Background(), h.dnRequest(true))
	side, _ := h.srv.SyncupSide(context.Background(), h.sideReq(1, true, 0, 1))
	if dn.GetAgentReply().GetCode() != common.ReplyCodeStarting ||
		side.GetAgentReply().GetCode() != common.ReplyCodeStarting {
		t.Errorf("syncups while starting: %v, %v", dn, side)
	}
	release()
	mustEnd(t, done, "the startup pass")
	if code := h.sideInfo(1).GetAgentReply().GetCode(); code != 0 {
		t.Errorf("after the start: code %d", code)
	}
	if code := h.sideInfo(9).GetAgentReply().GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("an unknown side after the start: code %d", code)
	}
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
}

// A side the agent holds while it starts: its round answers starting and
// begins no read; once the start has ended, a round answers from the side's
// observation and begins a read.
func TestAStartingAgentHoldsAKnownSide(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	release, done := h.startHeld(tgt.MethodNvmfGetSubsystems)
	h.srv.roundReads = true
	if code := h.sideRound(1, "r", false).GetAgentReply().GetCode(); code !=
		common.ReplyCodeStarting || h.sideReading(1) {
		t.Errorf("while starting: code %d, reading %v", code,
			h.sideReading(1))
	}
	release()
	mustEnd(t, done, "the startup pass")
	got := h.sideRound(1, "r", false)
	if got.GetAgentReply().GetCode() != 0 ||
		got.GetObsStamp().GetObsTime() == nil {
		t.Errorf("after the start: %v", got)
	}
	h.srv.reads.Wait()
}

// An agent that starts over a dnv_tgt of another instance than its store
// saved says so on every reply, its starting replies included; the store
// keeps the old instance until the startup pass's converge ends, which
// saves the new one.
func TestARestartedDataPlaneSaysSoAndSavesTheInstanceAtItsEnd(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	release, done := h.startHeld(tgt.MethodBdevGetBdevs)
	if st := h.dnInfo().GetObsStamp(); !st.GetDataPlaneRestarted() {
		t.Errorf("a starting reply's stamp: %v", st)
	}
	save, restarted, err := h.srv.store.ReadInstance(context.Background(),
		agent.StoreFileTgtDn, h.fake.Instance())
	if err != nil || save == "" || !restarted {
		t.Errorf("while starting, the store holds the new instance: %q %v %v",
			save, restarted, err)
	}
	release()
	mustEnd(t, done, "the startup pass")
	save, restarted, err = h.srv.store.ReadInstance(context.Background(),
		agent.StoreFileTgtDn, h.fake.Instance())
	if err != nil || save != "" || restarted {
		t.Errorf("after the start, the store lacks the new instance: %q %v %v",
			save, restarted, err)
	}
	reply := h.sideInfo(1)
	if !reply.GetObsStamp().GetDataPlaneRestarted() ||
		reply.GetSideInfo().GetExportInfo().GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the start: %v", reply)
	}
}
