package dnagent

import (
	"context"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The reply codes of the dn role, one case each: a clean converge 0; a
// stale revision 1, with the revision the agent holds; an object the agent
// does not know 2; a conf the control plane cannot have written 3; a pass
// that leaves something to remove or a fence to finish 4; a save the store
// refused 5; a starting agent 6. The dn role answers no stale term: a
// fence's term is judged in the side's rows.
func TestReplyCodes(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	ctx := context.Background()
	code := func(reply interface{ GetAgentReply() *pb.AgentReply }) uint32 {
		return reply.GetAgentReply().GetCode()
	}
	held := h.heldDnRevision()
	stale := h.dnRequest(true)
	stale.Revision = held - 1
	staleReply, _ := h.srv.SyncupDn(ctx, stale)
	zero := h.dnRequest(true)
	zero.ExtentSize = 0
	zeroReply, _ := h.srv.SyncupDn(ctx, zero)
	noFence, _ := h.srv.SyncupSide(ctx, h.sideReq(1, true, 0, 0))
	for _, tc := range []struct {
		name string
		got  uint32
		want uint32
	}{
		{"clean SyncupDn", code(h.syncupDn(true, 0)), 0},
		{"stale SyncupDn", code(staleReply), common.ReplyCodeStaleRevision},
		{"zero extent size", code(zeroReply), common.ReplyCodeInvalidConf},
		{"unknown side's info", code(h.sideInfo(9)),
			common.ReplyCodeUnknownObject},
		{"a side with no fence of its own", code(noFence), 0},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: code %d, want %d", tc.name, tc.got, tc.want)
		}
	}
	if staleReply.GetRevision() != held {
		t.Errorf("a stale reply's revision %d, want %d",
			staleReply.GetRevision(), held)
	}
	h.connect(1, 1, true)
	h.srv.backgroundBound = 0
	h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	oc.failWrites("side-", errNoSpace)
	h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeSaveFailed)
	oc.failWrites("side-", nil)
	release, done := h.startHeld(tgt.MethodDnvTgtGetInfo)
	h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeStarting)
	release()
	mustEnd(t, done, "the start")
}
