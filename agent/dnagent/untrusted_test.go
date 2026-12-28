package dnagent

import (
	"context"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// No converge runs on a process the agent does not trust. The node's
// dnv_tgt is replaced by a CN-role process, and the first call after the
// switch is a SyncupDn that lists a new side on a disk node not yet
// formatted, a SyncupSide of a new term, or a background read: each finds
// the process refused before any other call, a syncup answers that the
// agent is starting, naming why, the read stores no observation, and the
// process gets no call that changes anything; the fence record stays.
func TestNoConvergeRunsOnARefusedProcess(t *testing.T) {
	for _, first := range []string{"SyncupDn", "SyncupSide", "read"} {
		t.Run(first, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.ready(1, 1)
			st := h.srv.getSide(h.skey(1))
			h.srv.mu.Lock()
			before := st.obs.LatestLocked()
			h.srv.mu.Unlock()
			h.fake.Close()
			bad := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN,
				Name: "dn", Media: h.media})
			if err := bad.Start(h.dir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { bad.Close() })
			ctx := context.Background()
			var reply *pb.AgentReply
			switch first {
			case "SyncupDn":
				h.addSides(2)
				r, err := h.srv.SyncupDn(ctx, h.dnRequest(false))
				if err != nil {
					t.Fatal(err)
				}
				reply = r.GetAgentReply()
			case "SyncupSide":
				r, err := h.srv.SyncupSide(ctx, h.sideReq(1, true, 0, 2))
				if err != nil {
					t.Fatal(err)
				}
				reply = r.GetAgentReply()
			case "read":
				h.srv.refreshSide(traceCtx("read"), h.skey(1), st)
				h.srv.mu.Lock()
				after := st.obs.LatestLocked()
				h.srv.mu.Unlock()
				if !after.Time.Equal(before.Time) ||
					after.TraceId != before.TraceId {
					t.Errorf("the read stored an observation at %v",
						after.Time)
				}
			}
			if reply != nil && (reply.GetCode() != common.ReplyCodeStarting ||
				!strings.Contains(reply.GetDetails(), "zero_on_allocate")) {
				t.Errorf("the %s on a cn process: %v", first, reply)
			}
			for _, c := range bad.Calls() {
				if c.Mutating() {
					t.Errorf("%s %s reached the refused process", c.Method,
						c.Params)
				}
			}
			if rec := h.fenceRec(); rec.GetTerm() != 1 || !rec.GetConfirmed() {
				t.Errorf("record %v", rec)
			}
			if !h.srv.starting() {
				t.Error("the agent trusts the refused process")
			}
		})
	}
}
