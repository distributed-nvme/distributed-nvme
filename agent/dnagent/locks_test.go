package dnagent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The lock mapping: a SyncupSide stuck in a slow call holds the node read
// lock and its own side's object lock, so the disk node's read and another
// side's syncup run on, and only the same side waits, its read included. A
// round and an info read take no lock, so even the busy side's answer at
// once.
func TestLockMapping(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	busy := within(func() {
		h.srv.SyncupSide(traceCtx("busy"), h.sideReq(1, true, 0, 1))
	})
	reached(t, hold)
	mustEnd(t, within(func() {
		h.srv.refreshDn(traceCtx("dn"), h.dkey(), h.srv.getDn(h.dkey()))
	}), "the disk node's read beside a busy side")
	mustEnd(t, within(func() {
		h.srv.SyncupSide(traceCtx("other"), h.sideReq(2, true, 0, 1))
	}), "another side's syncup beside a busy side")
	mustEnd(t, within(func() {
		h.sideInfo(1)
		h.sideRound(1, "r", false)
	}), "the busy side's info read and round")
	sameSide := within(func() {
		h.srv.refreshSide(traceCtx("read"), h.skey(1),
			h.srv.getSide(h.skey(1)))
	})
	if ended(sameSide, 100*time.Millisecond) {
		t.Error("the busy side's read did not wait for its lock")
	}
	hold.Release()
	mustEnd(t, busy, "the busy syncup")
	mustEnd(t, sameSide, "the busy side's read")
}

// A SyncupDn takes the node write lock, so it waits for a busy side.
func TestSyncupDnWaitsForBusySide(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	busy := within(func() {
		h.srv.SyncupSide(traceCtx("busy"), h.sideReq(1, true, 0, 1))
	})
	reached(t, hold)
	dn := within(func() { h.srv.SyncupDn(traceCtx("dn"), h.dnRequest(true)) })
	if ended(dn, 100*time.Millisecond) {
		t.Error("the SyncupDn did not wait for the busy side")
	}
	hold.Release()
	mustEnd(t, busy, "the busy syncup")
	mustEnd(t, dn, "the SyncupDn")
}

// A SyncupSide replaces its side's request under that side's object lock,
// while other passes read it under locks that do not order them with that
// one: another side's converge reads every side of the pool (the pool's
// highest fence) and the disk node's read reads every side's request (the
// sweep's wanted sets). The race detector fails this test on a request
// replaced unsafely.
func TestAnotherSidesPassReadsARequestBeingReplaced(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	reqs := make([]*pb.SyncupSideRequest, 20)
	for i := range reqs {
		reqs[i] = h.sideReq(1, true, 0, 1)
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for _, req := range reqs {
			h.srv.SyncupSide(context.Background(), req)
		}
	}()
	go func() {
		defer wg.Done()
		st := h.srv.getSide(h.skey(2))
		for range 20 {
			h.srv.refreshSide(traceCtx("side2"), h.skey(2), st)
			h.sideRound(2, "r", false)
		}
	}()
	go func() {
		defer wg.Done()
		st := h.srv.getDn(h.dkey())
		for range 20 {
			h.srv.refreshDn(traceCtx("dn"), h.dkey(), st)
			h.dnRound("r", false)
		}
	}()
	wg.Wait()
	if got := h.sideInfo(2); got.GetSideInfo().GetExportInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("side 2 %v", got)
	}
}

// A request refused for a side the agent does not hold, before any save,
// creates no lock entry, and does not wait for an entry another call holds:
// a pointer its disk node does not list, a conf the gate refuses, a
// revision below the side's floor. The admitted request at the end creates
// the side's entry.
func TestARefusedRequestLeavesNoLockEntry(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.addSides(2)
	h.syncupDn(true, 0)
	key := h.skey(2)
	before := h.srv.locks.ObjCount()
	busy := h.srv.locks.Obj(key)
	busy.Lock()
	count := h.srv.locks.ObjCount()
	zero := h.sideReq(2, false, 0, 0)
	zero.SideConf.ExtCnt = 0
	unlisted := h.sideReq(3, false, 0, 0)
	for name, req := range map[string]*pb.SyncupSideRequest{
		"unlisted": unlisted, "zero ext_cnt": zero,
	} {
		done := within(func() { h.srv.SyncupSide(context.Background(), req) })
		mustEnd(t, done, name)
		if got := h.srv.locks.ObjCount(); got != count {
			t.Errorf("%s: %d entries, were %d", name, got, count)
		}
	}
	busy.Unlock()
	h.srv.locks.DropObj(key)
	h.syncupSide(h.sideReq(2, false, 0, 0), 0)
	if got := h.srv.locks.ObjCount(); got != before+1 {
		t.Errorf("the admitted request: %d entries, were %d", got, before)
	}
}

// A SyncupSide the gates admit for a side the agent does not hold, whose
// save then fails, leaves the lock entry it made: the side is not held, so
// no removal drops it. The request sent again reuses it, and the SyncupDn
// whose list drops the side's pointer drops it.
func TestASaveRefusedSyncupSideLeavesAnEntryUntilItsPointerLeaves(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	h.addSides(2)
	h.syncupDn(true, 0)
	count := h.srv.locks.ObjCount()
	oc.failWrites("side-", errNoSpace)
	h.syncupSide(h.sideReq(2, false, 0, 0), common.ReplyCodeSaveFailed)
	if got := h.srv.locks.ObjCount(); got != count+1 {
		t.Errorf("after the refused save: %d entries, were %d", got, count)
	}
	h.syncupSide(h.sideReq(2, false, 0, 0), common.ReplyCodeSaveFailed)
	if got := h.srv.locks.ObjCount(); got != count+1 {
		t.Errorf("after the re-send: %d entries, were %d", got, count)
	}
	oc.failWrites("side-", nil)
	h.dropSide(2)
	h.syncupDn(true, 0)
	if got := h.srv.locks.ObjCount(); got != count {
		t.Errorf("after the pointer left: %d entries, want %d", got, count)
	}
}

// The fence lock of a pool is released for the wait: while one side's
// SyncupSide polls the controllers of the pool's legs, another side's
// SyncupSide of the same pool takes the fence lock, finishes the fence and
// confirms it; the first, once its poll ends, takes the lock again, finds
// the record confirmed, and adds nothing more.
func TestTheFenceLockIsReleasedForTheWait(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	h.connect(1, 1, false)
	// The first fence lists each leg's controllers once under the lock,
	// then polls them with the lock released: its third listing is the
	// poll's first.
	hold := h.holdNth(tgt.MethodNvmfSubsystemGetControllers, 3)
	first := within(func() {
		h.srv.SyncupSide(traceCtx("first"), h.sideReq(1, true, 0, 2))
	})
	reached(t, hold)
	var second *pb.SyncupSideReply
	mustEnd(t, within(func() {
		second, _ = h.srv.SyncupSide(traceCtx("second"),
			h.sideReq(2, true, 0, 2))
	}), "the second side's fence while the first polls")
	if !second.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("the second side's fence: %v", second.GetSideInfo())
	}
	mark := h.callMark()
	hold.Release()
	mustEnd(t, first, "the first side's fence")
	for _, m := range h.mutationsSince(mark) {
		if m == tgt.MethodNvmfSubsystemAddHost {
			t.Errorf("the first fence admitted its host again: %v",
				h.mutationsSince(mark))
		}
	}
	if rec := h.fenceRec(); rec.GetTerm() != 2 || !rec.GetConfirmed() {
		t.Errorf("record %v", rec)
	}
}
