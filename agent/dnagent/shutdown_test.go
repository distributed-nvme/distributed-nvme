package dnagent

import (
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// Nothing starts once the join has begun, whether or not the root context
// is done yet: no read a check round would start, no fence waiter. A
// SyncupSide whose fence waits for a stuck controller still converges, its
// export row PENDING and its verdict naming the fence, so that the worker
// sends it again to the next process.
func TestNothingStartsOnceTheJoinHasBegun(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.srv.WaitBackground()
	h.srv.roundReads = true
	h.sideRound(1, "r", false)
	h.dnRound("r", false)
	if h.sideReading(1) || h.dnReading() {
		t.Error("a round started a read after the join")
	}
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	if h.srv.waiterRuns(poolKey(testCluster, testDn, testSp)) ||
		reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("a waiter started after the join: %v", reply.GetSideInfo())
	}
}

// The join marks the server closed under mu, the lock every start reads the
// mark under, so it cannot begin while a start holds that lock.
func TestTheJoinWaitsForTheStartLock(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.srv.mu.Lock()
	done := within(h.srv.WaitBackground)
	if ended(done, 100*time.Millisecond) {
		h.srv.mu.Unlock()
		t.Fatal("the join did not wait for mu")
	}
	h.srv.mu.Unlock()
	mustEnd(t, done, "the join")
	h.srv.mu.Lock()
	closed := h.srv.bgClosed
	h.srv.mu.Unlock()
	if !closed {
		t.Error("the join did not mark the server closed")
	}
}

// Starts racing the join while the root context lives: each read a round
// starts is enrolled before the join's mark and joined, or not started, so
// the join returns with the server closed and no read running.
func TestShutdownUnderConcurrentStarts(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				select {
				case <-stop:
					return
				default:
				}
				h.sideRound(1, "r", false)
				h.dnRound("r", false)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	h.srv.WaitBackground()
	if h.sideReading(1) || h.dnReading() {
		t.Error("a read runs after the join")
	}
	close(stop)
	wg.Wait()
	h.srv.reads.Wait()
	if h.sideReading(1) || h.dnReading() {
		t.Error("a read started after the join")
	}
}
