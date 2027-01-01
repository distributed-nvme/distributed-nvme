//go:build !dnvtest

package cnagent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// The product agent refuses the test build of dnv_tgt: started on it, the
// agent stays starting, a SyncupCn answers the starting code with the
// reason in its details, and the process gets no call that changes
// anything; once the product build answers, the start goes on.
func TestProductAgentRefusesATestBuild(t *testing.T) {
	h := newHarness(t, harnessOpts{fake: tgtfake.Options{
		Role: tgtfake.RoleCN, Build: tgtfake.BuildTest}, noStart: true})
	bad := h.fake
	h.s.Prepare(h.ctx)
	done := make(chan error, 1)
	go func() { done <- h.s.Reconcile(h.ctx) }()
	const want = `answers build "test"; this agent runs on the product ` +
		`build alone`
	refusedEventually(t, "the refusal", func() bool {
		r, err := h.s.SyncupCn(context.Background(), cnReq(1))
		return err == nil && code(r) == common.ReplyCodeStarting &&
			strings.Contains(r.GetAgentReply().GetDetails(), want)
	})
	if !h.s.starting() {
		t.Error("the agent trusts the test build")
	}
	if m := bad.Mutations(); len(m) > 0 {
		t.Errorf("the test build got %v", tgtfake.Methods(m))
	}
	refusedSwap(t, h, tgtfake.Options{Role: tgtfake.RoleCN,
		Build: tgtfake.BuildProduct})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not end on the product build")
	}
	if h.s.starting() {
		t.Error("still starting on the product build")
	}
}
