package dnagent

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// wholeExtents is how many extents the harness's disk holds.
const wholeExtents = uint64(testDiskMiB) << 20 / testExtent

// The disk counts follow the sides on both channels: the store's extents,
// one fewer than the disk holds, all free on a new store; one fewer free
// for each extent a side takes, on the SyncupDn reply and on a read; and
// back once the side is removed. The store's typed fields carry the same
// clusters.
func TestDnInfoCarriesTheCounts(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	counts := h.syncupDn(false, 0).GetDnInfo().GetDiskCounts()
	total := wholeExtents - 1
	if counts.GetTotalExtCnt() != total || counts.GetFreeExtCnt() != total {
		t.Errorf("a new store: %v", counts)
	}
	big := h.sideReq(1, false, 0, 0)
	big.SideConf.ExtCnt = 3
	h.syncupSide(big, 0)
	info := h.syncupDn(true, 0).GetDnInfo()
	if info.GetDiskCounts().GetFreeExtCnt() != total-3 ||
		info.GetLvstore().GetFreeClusters() != total-3 ||
		info.GetLvstore().GetTotalDataClusters() != total {
		t.Errorf("with a side of 3 extents: %v, %v", info.GetDiskCounts(),
			info.GetLvstore())
	}
	if got := h.readDn().GetDiskCounts(); got.GetFreeExtCnt() != total-3 {
		t.Errorf("a read: %v", got)
	}
	// The SyncupDn that drops the side reads the counts before it removes
	// the side; the read after it finds the extents free.
	h.dropSide(1)
	if got := h.syncupDn(true, 0).GetDnInfo().GetDiskCounts(); got.
		GetFreeExtCnt() != total-3 {
		t.Errorf("the removal's reply: %v", got)
	}
	if got := h.readDn().GetDiskCounts(); got.GetFreeExtCnt() != total {
		t.Errorf("after the removal: %v", got)
	}
}

// readDn runs a read of the disk node and answers its info.
func (h *harness) readDn() *pb.DnInfo {
	h.srv.refreshDn(traceCtx("read"), h.dkey(), h.srv.getDn(h.dkey()))
	return h.dnInfo().GetDnInfo()
}

// The counts and the store's typed fields ride only beside an OK store row:
// none while the store does not stand, on a converge or a read.
func TestDnInfoCountsNeedAStore(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	info := h.syncupDn(true, 0).GetDnInfo()
	if info.GetLvstoreInfo().GetStatus() == pb.ResStatus_RES_STATUS_OK ||
		info.GetDiskCounts() != nil || info.GetLvstore() != nil {
		t.Errorf("no store: %v", info)
	}
	if got := h.readDn(); got.GetDiskCounts() != nil || got.GetLvstore() != nil {
		t.Errorf("a read with no store: %v", got)
	}
}

// A CheckDn round without show_info omits the info only when it equals the
// last one sent, and the counts are part of it: a side made changes no row
// of the disk node, only its counts, and the round after the disk node's
// next read carries the info again.
func TestCheckDnStreamResendsOnAChange(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	client := h.dial()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.CheckDn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	round := func() *pb.CheckDnReply {
		t.Helper()
		h.readDn()
		if err := stream.Send(&pb.CheckDnRequest{ClusterId: testCluster,
			DnId: testDn}); err != nil {
			t.Fatal(err)
		}
		reply, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if round().GetDnInfo() == nil {
		t.Error("the first round carries no info")
	}
	if got := round().GetDnInfo(); got != nil {
		t.Errorf("an unchanged round carries %v", got)
	}
	h.addSides(2)
	h.syncupDn(true, 0)
	h.syncupSide(h.sideReq(2, false, 0, 0), 0)
	if got := round().GetDnInfo(); got == nil {
		t.Error("the round after a change carries no info")
	}
	stream.CloseSend()
}

// The disk node's info is the same before the agent stops and after its
// restart, its epochs aside, the counts included.
func TestDiskCountsSurviveARestart(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	before := h.readDn()
	h.start()
	after := h.dnInfo().GetDnInfo()
	for _, info := range []*pb.DnInfo{before, after} {
		for _, row := range rowsOf(info) {
			row.Epoch = 0
			row.Details = ""
		}
	}
	if !proto.Equal(before, after) {
		t.Errorf("before %v\nafter %v", before, after)
	}
}

// A GetDnInfo with read_io_stats reads the disk bdev's counters at the call
// and carries them beside the observation, every counter bdev_get_iostat
// answers (agent.ReadBdevIoStat): the counts, the copies, the latencies and
// the failed IOs; one without the flag carries none. Counters that do not
// read carry the read's text, never zeros. The flagged read takes no lock:
// it answers while the node write lock is held.
func TestInspectReadsTheDisksCounters(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	if err := h.fake.AddIO(h.ids().diskBdev(), tgtfake.IoStat{
		BytesRead: 4096, NumReadOps: 1, BytesWritten: 8192,
		NumWriteOps: 2, WriteLatencyTicks: 900, MaxWriteLatencyTicks: 600,
		MinWriteLatencyTicks: 300, NumCopyOps: 1, BytesCopied: 4096,
		IoError: map[string]uint32{"failed": 2}}); err != nil {
		t.Fatal(err)
	}
	read := func(flag bool) *pb.GetDnInfoReply {
		reply, err := h.srv.GetDnInfo(context.Background(),
			&pb.GetDnInfoRequest{ClusterId: testCluster, DnId: testDn,
				ReadIoStats: flag})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if got := read(false).GetDiskIoStat(); got != nil {
		t.Errorf("no flag: %v", got)
	}
	h.srv.locks.Node().Lock()
	var got *pb.BdevIoStat
	done := within(func() { got = read(true).GetDiskIoStat() })
	if !ended(done, 5*time.Second) {
		h.srv.locks.Node().Unlock()
		t.Fatal("the flagged read waited for the node lock")
	}
	h.srv.locks.Node().Unlock()
	if got.GetBdevName() != h.ids().diskBdev() || got.GetBytesRead() != 4096 ||
		got.GetNumWriteOps() != 2 || got.GetReadError() != "" ||
		got.GetWriteLatencyTicks() < 900 || got.GetMinWriteLatencyTicks() == 0 ||
		got.GetNumCopyOps() != 1 || got.GetIoError()["failed"] != 2 {
		t.Errorf("counters %v", got)
	}
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetIostat, Times: 1,
		Code: -5})
	if got := read(true).GetDiskIoStat(); got.GetReadError() == "" ||
		got.GetBytesRead() != 0 {
		t.Errorf("counters that do not read: %v", got)
	}
}
