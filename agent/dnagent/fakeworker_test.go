package dnagent

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A fake worker drives the agent over gRPC as the dn and sp workers do:
// whole requests, the sides of a disk node sent in parallel, check rounds.

// fullPools are the three pools, four sides each.
var fullPools = []uint64{0x51, 0x52, 0x53}

// fullPtr is side i of pool sp: leg 0x10+i, side 0x100+i.
func fullPtr(sp uint64, i int) *pb.SidePointer {
	return &pb.SidePointer{SpId: sp, LegId: uint64(0x10 + i),
		SideId: uint64(0x100 + i)}
}

// fullWorker is the fake worker of a disk node's sides: the three pools,
// or the sides a caller gives (newFullWorkerOf).
type fullWorker struct {
	t      *testing.T
	h      *harness
	client pb.DiskNodeAgentClient
	ptrs   []*pb.SidePointer
	rev    uint64
	mu     sync.Mutex
}

// newFullWorker is the fake worker of the three pools on a default
// harness.
func newFullWorker(t *testing.T) *fullWorker {
	var ptrs []*pb.SidePointer
	for _, sp := range fullPools {
		for i := 1; i <= 4; i++ {
			ptrs = append(ptrs, fullPtr(sp, i))
		}
	}
	return newFullWorkerOf(t, newHarness(t, harnessOpts{}), ptrs)
}

// newFullWorkerOf is the fake worker of the sides ptrs on the harness h.
func newFullWorkerOf(t *testing.T, h *harness,
	ptrs []*pb.SidePointer) *fullWorker {
	return &fullWorker{t: t, h: h, client: h.dial(), ptrs: ptrs, rev: 100}
}

func (w *fullWorker) nextRev() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rev++
	return w.rev
}

func (w *fullWorker) syncupDn(formatted bool) *pb.SyncupDnReply {
	w.t.Helper()
	reply, err := w.client.SyncupDn(context.Background(),
		&pb.SyncupDnRequest{ClusterId: testCluster, DnId: testDn,
			Revision: w.nextRev(), SidePointerList: w.ptrs,
			ExtentSize: testExtent, Formatted: formatted,
			NvmeTrConf: w.h.opts.Tr})
	if err != nil {
		w.t.Fatal(err)
	}
	return reply
}

// sideReq is the request of a side, its pool's fence at term (none for
// 0).
func (w *fullWorker) sideReq(p *pb.SidePointer, provisioned bool,
	term uint64) *pb.SyncupSideRequest {
	conf := &pb.SyncupSideRequest_SideConf{ExtCnt: 1,
		Provisioned: provisioned, GrpId: 0x20}
	if term > 0 {
		conf.Fence = &pb.Fence{Term: term,
			HostNqn: common.NewNameFmt("").CntlrHostNqn(testCluster,
				p.GetSpId(), 1, term)}
	}
	return &pb.SyncupSideRequest{ClusterId: testCluster, DnId: testDn,
		SidePointer: p, Revision: w.nextRev(), SideConf: conf}
}

// allSides sends every side's request in parallel and fails on a code.
func (w *fullWorker) allSides(provisioned bool, term uint64) {
	w.t.Helper()
	var wg sync.WaitGroup
	for _, p := range w.ptrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reply, err := w.client.SyncupSide(context.Background(),
				w.sideReq(p, provisioned, term))
			if err != nil || reply.GetAgentReply().GetCode() != 0 {
				w.t.Errorf("side %v: %v, %v", p, reply, err)
			}
		}()
	}
	wg.Wait()
}

// roundsClean plays a round of every side and of the disk node, joins the
// reads they start, and plays them again: every one answers code 0, every
// side exported under its pool's confirmed fence of term.
func (w *fullWorker) roundsClean(term uint64) {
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
		for _, p := range w.ptrs {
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
		}
		dn.CloseSend()
		side.CloseSend()
		w.h.srv.reads.Wait()
	}
}

// bringUp brings the three pools up at term 1.
func (w *fullWorker) bringUp() {
	w.t.Helper()
	w.h.srv.roundReads = true
	if code := w.syncupDn(false).GetAgentReply().GetCode(); code != 0 {
		w.t.Fatalf("SyncupDn code %d", code)
	}
	w.allSides(false, 0)
	w.allSides(true, 1)
}

// The fake worker brings three pools up: twelve sides, their requests sent
// in parallel, every side exported under its pool's fence, every round
// clean, and the counts one extent fewer per side.
func TestFakeWorkerConvergesThreePools(t *testing.T) {
	w := newFullWorker(t)
	w.bringUp()
	w.roundsClean(1)
	counts := w.syncupDn(true).GetDnInfo().GetDiskCounts()
	if counts.GetFreeExtCnt() != counts.GetTotalExtCnt()-uint64(len(w.ptrs)) {
		t.Errorf("counts %v for %d sides", counts, len(w.ptrs))
	}
	// A failover of every pool, sent in parallel.
	w.allSides(true, 2)
	w.roundsClean(2)
}

// A restart of the agent over its kept files sends reads only, and every
// round is clean once the reads have run.
func TestFakeWorkerRestartsWithKeptFiles(t *testing.T) {
	w := newFullWorker(t)
	w.bringUp()
	mark := w.h.callMark()
	w.h.start()
	w.h.srv.roundReads = true
	w.client = w.h.dial()
	w.roundsClean(1)
	if m := w.h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the restart changed %v", m)
	}
}

// A restart over an empty local store: the worker's rounds find every side
// unknown and send its requests again, and the agent adopts what dnv_tgt
// holds, making nothing.
func TestFakeWorkerRestartsWithEmptyFiles(t *testing.T) {
	w := newFullWorker(t)
	w.bringUp()
	w.h.shutdown()
	for _, name := range w.h.storeFiles() {
		if err := removeFile(w.h.opts.LocalStore, name); err != nil {
			t.Fatal(err)
		}
	}
	mark := w.h.callMark()
	w.h.start()
	w.h.srv.roundReads = true
	w.client = w.h.dial()
	if code := w.syncupDn(true).GetAgentReply().GetCode(); code != 0 {
		t.Errorf("SyncupDn code %d", code)
	}
	w.allSides(true, 1)
	w.roundsClean(1)
	for _, m := range w.h.mutationsSince(mark) {
		if _, ok := makers[m]; ok {
			t.Errorf("the adoption made %s", m)
		}
	}
}

// A syncup of one side runs while another side's converge is held in a
// slow call, and a SyncupDn waits for it.
func TestFakeWorkerSyncupDuringAConverge(t *testing.T) {
	w := newFullWorker(t)
	w.bringUp()
	busy := w.ptrs[0]
	hold := w.h.holdNext(tgt.MethodNvmfSubsystemRemoveHost)
	slow := within(func() {
		w.client.SyncupSide(context.Background(), w.sideReq(busy, true, 2))
	})
	reached(t, hold)
	other := w.ptrs[len(w.ptrs)-1]
	reply, err := w.client.SyncupSide(context.Background(),
		w.sideReq(other, true, 2))
	if err != nil || reply.GetAgentReply().GetCode() != 0 ||
		!reply.GetSideInfo().GetFence().GetConfirmed() {
		t.Errorf("another pool's side beside a held converge: %v, %v", reply,
			err)
	}
	dn := within(func() { w.syncupDn(true) })
	if ended(dn, 100*time.Millisecond) {
		t.Error("a SyncupDn did not wait for the held converge")
	}
	hold.Release()
	mustEnd(t, slow, "the held converge")
	mustEnd(t, dn, "the SyncupDn")
	// The busy side is leg 1 of the harness's own pool.
	if hosts := hostsOf(w.h.sub(1)); !slices.Equal(hosts,
		[]string{hostNqn(2)}) {
		t.Errorf("the busy side's leg admits %v", hosts)
	}
}
