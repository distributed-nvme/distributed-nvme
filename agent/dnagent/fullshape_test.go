package dnagent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The full-shape cases of the dn agent: a disk node one side past the
// control plane's bound (MaxSideCntPerDn), and the subsystem cap of the
// dnv_tgt the disk node shares. The bound is the control plane's
// (architecture.md, Capacity index keys), not the agent's: the agent has
// none, so the side past it converges as the others do. Every converge and
// every read of a side lists the whole dnv_tgt (listing), so the fake
// worker keeps at most fullShapeWidth side calls in flight. Each case is
// skipped under -short.
//
// The full disk node's case meets its budget on four cores alone, but not
// surely in the first pass of make test on four cores, which runs it beside
// the other packages' tests: their load can take it past the budget, and it
// then fails. Its time is the listings' (dnagent.md, Known limits, Every
// side read lists the whole dnv_tgt), which that load slows. Such a failure
// is read against its line in integtest/flakes.txt; the count of sides is
// the bound's, whatever the time.

const (
	// fullShapeWidth is how many side requests, or side rounds before
	// their reads are joined, the full disk node keeps in flight at once:
	// unbounded, each side would hold a listing of the full node at the
	// same time.
	fullShapeWidth = 32
	// fullShapeBudget is the most a full-shape case may take on four cores
	// without the race detector.
	fullShapeBudget = 5 * time.Minute
)

// skipFullShape skips a full-shape case under -short.
func skipFullShape(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("a full-shape case: skipped under -short")
	}
}

// fanOut runs call for every i below n from goroutines of its own, at most
// width at a time, and returns the first failure for the test's goroutine
// to report.
func fanOut(n, width int, call func(i int) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	slots := make(chan struct{}, width)
	for i := 0; i < n; i++ {
		slots <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			if err := call(i); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	return first
}

// fullSidePtr is side i of the full disk node: every side of a pool, a leg
// and a side id of its own, so that no two share a name, an NQN or a
// record.
func fullSidePtr(i int) *pb.SidePointer {
	id := uint64(0x1000 + i)
	return &pb.SidePointer{SpId: id, LegId: id, SideId: id}
}

// allSidesBounded is allSides with at most fullShapeWidth requests in
// flight.
func (w *fullWorker) allSidesBounded(provisioned bool, term uint64) {
	w.t.Helper()
	var failed atomic.Int64
	err := fanOut(len(w.ptrs), fullShapeWidth, func(i int) error {
		p := w.ptrs[i]
		reply, err := w.client.SyncupSide(context.Background(),
			w.sideReq(p, provisioned, term))
		if err != nil || reply.GetAgentReply().GetCode() != 0 {
			failed.Add(1)
			return fmt.Errorf("side %v: %v, %v", p, reply, err)
		}
		return nil
	})
	if err != nil {
		w.t.Errorf("%d of %d sides failed; the first: %v", failed.Load(),
			len(w.ptrs), err)
	}
}

// roundsCleanBounded is roundsClean with the side rounds sent in batches of
// fullShapeWidth, the reads each batch starts joined before the next.
func (w *fullWorker) roundsCleanBounded(term uint64) {
	w.t.Helper()
	ctx := context.Background()
	for pass := range 2 {
		dn, err := w.client.CheckDn(ctx)
		if err != nil {
			w.t.Fatal(err)
		}
		side, err := w.client.CheckSide(ctx)
		if err != nil {
			w.t.Fatal(err)
		}
		dn.Send(&pb.CheckDnRequest{ClusterId: testCluster, DnId: testDn,
			ShowInfo: true})
		reply, err := dn.Recv()
		if err != nil {
			w.t.Fatal(err)
		}
		if pass == 1 && reply.GetAgentReply().GetCode() != 0 {
			w.t.Errorf("disk node round %v", reply.GetAgentReply())
		}
		for i, p := range w.ptrs {
			side.Send(&pb.CheckSideRequest{ClusterId: testCluster,
				DnId: testDn, SidePointer: p, ShowInfo: true})
			reply, err := side.Recv()
			if err != nil {
				w.t.Fatal(err)
			}
			info := reply.GetSideInfo()
			if pass == 1 && (reply.GetAgentReply().GetCode() != 0 ||
				info.GetExportInfo().GetStatus() !=
					pb.ResStatus_RES_STATUS_OK ||
				!info.GetFence().GetConfirmed() ||
				info.GetFence().GetTerm() != term) {
				w.t.Errorf("side %v round %v", p, reply)
			}
			if (i+1)%fullShapeWidth == 0 {
				w.h.srv.reads.Wait()
			}
		}
		dn.CloseSend()
		side.CloseSend()
		w.h.srv.reads.Wait()
	}
}

// phaseClock logs the time of each phase of a full-shape case.
type phaseClock struct {
	t     *testing.T
	start time.Time
	last  time.Time
}

func newPhaseClock(t *testing.T) *phaseClock {
	now := time.Now()
	return &phaseClock{t: t, start: now, last: now}
}

// phase logs the time since the last phase under what.
func (c *phaseClock) phase(what string) {
	c.t.Helper()
	now := time.Now()
	c.t.Logf("%s: %v", what, now.Sub(c.last).Round(time.Millisecond))
	c.last = now
}

// end logs the case's whole time and fails it past fullShapeBudget.
func (c *phaseClock) end() {
	c.t.Helper()
	took := time.Since(c.start)
	c.t.Logf("the case took %v", took.Round(time.Millisecond))
	if took > fullShapeBudget {
		c.t.Errorf("the case took %v, past its budget of %v", took,
			fullShapeBudget)
	}
}

// The fake worker brings up one side more than a disk node holds, each of a
// pool of its own: every side exported under its pool's fence of term 1,
// every round clean, an extent taken for each side, a leg subsystem and an
// lvol for each side on dnv_tgt, and a second, unchanged request of the
// disk node and of every side sends reads only.
func TestFakeWorkerConvergesAFullDiskNode(t *testing.T) {
	skipFullShape(t)
	const sideCnt = common.MaxSideCntPerDn + 1
	clock := newPhaseClock(t)
	// The disk file is sparse: its size costs nothing.
	h := newHarness(t, harnessOpts{
		diskMiB: (sideCnt + 3) * (testExtent >> 20)})
	ptrs := make([]*pb.SidePointer, sideCnt)
	for i := range ptrs {
		ptrs[i] = fullSidePtr(i)
	}
	w := newFullWorkerOf(t, h, ptrs)
	if code := w.syncupDn(false).GetAgentReply().GetCode(); code != 0 {
		t.Fatalf("SyncupDn code %d", code)
	}
	clock.phase("the disk node's store")
	w.allSidesBounded(false, 0)
	clock.phase(fmt.Sprintf("%d sides made", sideCnt))
	w.allSidesBounded(true, 1)
	clock.phase(fmt.Sprintf("%d sides exported at term 1", sideCnt))
	if t.Failed() {
		t.FailNow()
	}
	h.srv.roundReads = true
	w.roundsCleanBounded(1)
	clock.phase("two rounds of every side")

	counts := w.syncupDn(true).GetDnInfo().GetDiskCounts()
	if counts.GetFreeExtCnt() != counts.GetTotalExtCnt()-sideCnt {
		t.Errorf("counts %v for %d sides", counts, sideCnt)
	}
	ctx := context.Background()
	subs, err := h.opts.Tgt.NvmfGetSubsystems(ctx, "")
	if err != nil || len(subs) != sideCnt+1 {
		t.Errorf("dnv_tgt lists %d subsystems (%v), want %d sides' and the "+
			"discovery subsystem", len(subs), err, sideCnt)
	}
	lvols, err := h.opts.Tgt.BdevLvolGetLvols(ctx,
		tgtLvolsOf(h.ids().storeName()))
	if err != nil || len(lvols) != sideCnt {
		t.Errorf("dnv_tgt lists %d lvols (%v), want %d", len(lvols), err,
			sideCnt)
	}

	h.fake.ResetCalls()
	if code := w.syncupDn(true).GetAgentReply().GetCode(); code != 0 {
		t.Errorf("the disk node's request again: code %d", code)
	}
	w.allSidesBounded(true, 1)
	if m := h.fake.Mutations(); len(m) > 0 {
		t.Errorf("an unchanged request of the disk node and of every side "+
			"changed %v", tgtfake.Methods(m))
	}
	clock.phase("the disk node's and every side's request again")
	clock.end()
}

// A disk node whose shared dnv_tgt has no subsystem id left: the export
// past the cap is an error row that names nvmf_create_subsystem, every
// other side stays exported, the side exports once an id is free and its
// request comes again, and a second, unchanged request of the disk node and
// of every side then sends reads only. Subsystems of another user fill the
// process (names of none of dnv's, which no agent sweeps), leaving room for
// three leg subsystems beside the discovery subsystem.
func TestFakeWorkerMeetsTheSubsystemCap(t *testing.T) {
	skipFullShape(t)
	const sideCnt = 4
	clock := newPhaseClock(t)
	h := newHarness(t, harnessOpts{})
	ctx := context.Background()
	other := tgt.New(h.fake.Socket(), tgt.Options{})
	t.Cleanup(func() { other.Close() })
	fillerCnt := tgtfake.DNMaxSubsystems - 1 - (sideCnt - 1)
	filler := func(n int) string {
		return fmt.Sprintf("nqn.2026-12.io.test:filler-%d", n)
	}
	if err := fanOut(fillerCnt, fullShapeWidth, func(n int) error {
		return other.NvmfCreateSubsystem(ctx,
			tgt.NvmfCreateSubsystemParams{NQN: filler(n)})
	}); err != nil {
		t.Fatalf("filler subsystems: %v", err)
	}
	listed := func() int {
		t.Helper()
		subs, err := other.NvmfGetSubsystems(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return len(subs)
	}
	if n := listed(); n != fillerCnt+1 {
		t.Fatalf("dnv_tgt lists %d subsystems, want %d fillers and the "+
			"discovery subsystem", n, fillerCnt)
	}
	clock.phase(fmt.Sprintf("%d filler subsystems", fillerCnt))

	h.addSides(1, 2, 3, 4)
	h.syncupDn(false, 0)
	for n := 1; n < sideCnt; n++ {
		h.syncupSide(h.sideReq(n, false, 0, 0), 0)
		reply := h.syncupSide(h.sideReq(n, true, 0, 1), 0)
		if row := reply.GetSideInfo().GetExportInfo(); row.GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
			t.Fatalf("side %d below the cap: export row %v", n, row)
		}
	}
	if n := listed(); n != tgtfake.DNMaxSubsystems {
		t.Fatalf("dnv_tgt lists %d subsystems, want its cap of %d", n,
			tgtfake.DNMaxSubsystems)
	}
	h.syncupSide(h.sideReq(sideCnt, false, 0, 0), 0)
	reply, err := h.srv.SyncupSide(ctx, h.sideReq(sideCnt, true, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if row := reply.GetSideInfo().GetExportInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), tgt.MethodNvmfCreateSubsystem) {
		t.Errorf("the side past the cap: code %d, export row %v",
			reply.GetAgentReply().GetCode(), row)
	}
	if h.sub(sideCnt) != nil {
		t.Errorf("the side past the cap has a leg subsystem")
	}

	// Two rounds of every side, the reads the first starts joined: the
	// second answers from them.
	h.srv.roundReads = true
	for pass := range 2 {
		for n := 1; n <= sideCnt; n++ {
			round := h.sideRound(n, "cap", true)
			row := round.GetSideInfo().GetExportInfo()
			ok := round.GetAgentReply().GetCode() == 0 &&
				row.GetStatus() == pb.ResStatus_RES_STATUS_OK
			if pass == 1 && n < sideCnt && (!ok ||
				!round.GetSideInfo().GetFence().GetConfirmed()) {
				t.Errorf("side %d below the cap: round %v", n, round)
			}
			if pass == 1 && n == sideCnt && ok {
				t.Errorf("the side past the cap reads OK: %v", round)
			}
		}
		h.srv.reads.Wait()
	}
	h.srv.roundReads = false
	clock.phase("the cap met")

	if err := other.NvmfDeleteSubsystem(ctx, filler(0)); err != nil {
		t.Fatal(err)
	}
	again := h.syncupSide(h.sideReq(sideCnt, true, 0, 1), 0)
	if row := again.GetSideInfo().GetExportInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK || h.sub(sideCnt) == nil {
		t.Errorf("the side once an id is free: export row %v", row)
	}
	clock.phase("the side exported once an id is free")

	h.fake.ResetCalls()
	h.syncupDn(false, 0)
	for n := 1; n <= sideCnt; n++ {
		h.syncupSide(h.sideReq(n, true, 0, 1), 0)
	}
	if m := h.fake.Mutations(); len(m) > 0 {
		t.Errorf("an unchanged request of the disk node and of every side "+
			"changed %v", tgtfake.Methods(m))
	}
	clock.phase("the disk node's and every side's request again")
	clock.end()
}
