package dnagent

import (
	"encoding/json"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// bringUp is the worker's bring-up of one side: the disk node's request
// listing it, then the side's provisioning (provision) with the pool's fence
// of term 1. It answers the last reply; codes are not judged.
func (h *harness) bringUp() *pb.SyncupSideReply {
	if len(h.sides) == 0 {
		h.addSides(1)
	}
	h.dnReq = h.dnRequest(false)
	h.srv.SyncupDn(h.ctxBackground(), h.dnReq)
	return h.provision(1, 1)
}

// provision is the worker's provisioning of side n, as its record holds it:
// before the flip, the side's request before its provisioning, and the flip
// once that reply says ready (beforeFlip); after the flip, the provisioned
// request with the pool's fence of term. It answers the last reply; codes
// are not judged.
func (h *harness) provision(n int, term uint64) *pb.SyncupSideReply {
	if reply := h.beforeFlip(n); reply != nil {
		return reply
	}
	reply, _ := h.srv.SyncupSide(h.ctxBackground(), h.sideReq(n, true, 0, term))
	return reply
}

// beforeFlip sends side n's request before its provisioning unless the
// worker's record holds the flip, and records the flip once the reply says
// ready. It answers the reply while the side is not flipped, nil once it is.
func (h *harness) beforeFlip(n int) *pb.SyncupSideReply {
	if h.flipped[n] {
		return nil
	}
	reply, _ := h.srv.SyncupSide(h.ctxBackground(), h.sideReq(n, false, 0, 0))
	if !reply.GetSideInfo().GetReady() {
		return reply
	}
	if h.flipped == nil {
		h.flipped = map[int]bool{}
	}
	h.flipped[n] = true
	return nil
}

// creations counts, by method, the calls of methods that make an object
// which dnv_tgt applied: answered with a result, or applied unanswered.
func (h *harness) creations() map[string]int {
	out := map[string]int{}
	for _, c := range h.fake.Calls() {
		if c.Mutating() && c.Code == 0 {
			out[c.Method]++
		}
	}
	return out
}

// The crash walks: the agent ends before, or after, each call to dnv_tgt
// of a bring-up (the call held, the agent's context cancelled, then the call
// refused unapplied, or applied and left unanswered), and a new agent over
// the same local store and the same dnv_tgt gets the disk node's request
// and the side's requests again, from where the worker's record of the flip
// is. Every
// walk converges to the exported side with its confirmed fence, and no walk
// makes an object twice: no create over something that exists.
func TestCrashWalk(t *testing.T) {
	clean := newHarness(t, harnessOpts{})
	clean.bringUp()
	type step struct {
		method string
		nth    int
	}
	var steps []step
	seen := map[string]int{}
	for _, c := range clean.fake.Calls() {
		if c.Mutating() {
			seen[c.Method]++
			steps = append(steps, step{c.Method, seen[c.Method]})
		}
	}
	if len(steps) < 6 {
		t.Fatalf("a bring-up of %d calls: %v", len(steps), steps)
	}
	for _, st := range steps {
		for _, applied := range []bool{false, true} {
			name := fmt.Sprintf("%s#%d applied=%v", st.method, st.nth,
				applied)
			t.Run(name, func(t *testing.T) {
				h := newHarness(t, harnessOpts{})
				hold := tgtfake.NewHold()
				count := 0
				ft := tgtfake.Fault{Method: st.method, Times: 1, Hold: hold,
					Match: func(json.RawMessage) bool {
						count++
						return count == st.nth
					}}
				if applied {
					ft.NoAnswer = true
				} else {
					ft.Code = -int(syscall.EIO)
				}
				h.fake.AddFault(ft)
				done := make(chan struct{})
				go func() {
					defer close(done)
					h.bringUp()
				}()
				<-hold.Reached()
				h.stop()
				hold.Release()
				<-done
				h.srv.WaitBackground()
				h.stop = nil
				// The held call, and any call the process sent with it,
				// goes on in dnv_tgt after the process ended: the next
				// process starts once dnv_tgt is done with them.
				fakeIdle(t, h.fake)
				h.start()
				// The worker's record holds the side provisioned once a
				// reply said ready: it goes on from where its record is.
				h.dnReq = h.dnRequest(false)
				h.srv.SyncupDn(h.ctxBackground(), h.dnReq)
				reply := h.provision(1, 1)
				info := reply.GetSideInfo()
				if rowStatus(info.GetExportInfo()) !=
					pb.ResStatus_RES_STATUS_OK ||
					!info.GetFence().GetConfirmed() || !info.GetReady() {
					t.Fatalf("after the walk: %v (%s)", info,
						reply.GetAgentReply().GetDetails())
				}
				for method, n := range h.creations() {
					switch method {
					case "bdev_aio_create", "bdev_lvol_create_lvstore",
						"bdev_lvol_create", "nvmf_create_subsystem",
						"nvmf_subsystem_add_ns",
						"nvmf_subsystem_add_listener":
						if n > 1 {
							t.Errorf("%s applied %d times", method, n)
						}
					}
				}
			})
		}
	}
}

// fakeIdle waits until the fake has no client and is done with every call
// it received (tgtfake.Fake.Idle).
func fakeIdle(t *testing.T, f *tgtfake.Fake) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !f.Idle() {
		if time.Now().After(deadline) {
			t.Fatal("dnv_tgt never ended the calls of the ended process")
		}
		time.Sleep(time.Millisecond)
	}
}
