package dnagent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// storeCalls are the store methods a pass may send only on a disk it
// accepts.
var storeCalls = []string{tgt.MethodBdevLvolLoadLvstore,
	tgt.MethodBdevLvolCreateLvstore, tgt.MethodDnvBlk4kCreate}

// refusedDisk checks that a SyncupDn's disk row is an error naming want and
// that the pass sent nothing to the store.
func (h *harness) refusedDisk(mark int, info *pb.DnInfo, want string) {
	h.t.Helper()
	row := info.GetDiskInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), want) {
		h.t.Errorf("disk row %v, want an error naming %q", row, want)
	}
	for _, m := range h.methodsSince(mark) {
		if slices.Contains(storeCalls, m) {
			h.t.Errorf("a refused disk got %s", m)
		}
	}
	if info.GetLvstoreInfo().GetStatus() == pb.ResStatus_RES_STATUS_OK {
		h.t.Errorf("store row %v over a refused disk", info.GetLvstoreInfo())
	}
}

// A disk bdev of the disk node's name that is over another file is not the
// agent's disk: an error row, and nothing is loaded or made on it.
func TestAnAioDiskOverAnotherFileIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	other := h.dir + "/other"
	h.media.AddFile(other, uint64(testDiskMiB)<<20, common.BlockSize)
	if _, err := h.opts.Tgt.BdevAioCreate(context.Background(),
		tgt.BdevAioCreateParams{Name: h.ids().diskName(), Filename: other,
			BlockSize: common.BlockSize}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.refusedDisk(mark, h.syncupDn(false, 0).GetDnInfo(), "not over")
}

// A disk bdev of another block size than the rule takes, made before the
// agent saw it, is refused as it stands: an error row naming the option,
// nothing loaded or made on it.
func TestAnExistingDiskOfAnotherBlockSizeIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{diskBlock: 512})
	if _, err := h.opts.Tgt.BdevAioCreate(context.Background(),
		tgt.BdevAioCreateParams{Name: h.ids().diskName(),
			Filename: h.opts.Disk, BlockSize: 512}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.refusedDisk(mark, h.syncupDn(false, 0).GetDnInfo(), "--blk4k")
}

// A pcie disk whose controller of the disk node's name is attached at
// another PCI address is not the agent's disk.
func TestAPcieDiskAtAnotherAddressIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{kind: DiskKindPcie})
	other := "0000:5e:00.7"
	h.media.AddDrive(other, uint64(testDiskMiB)<<20, common.BlockSize)
	if _, err := h.opts.Tgt.BdevNvmeAttachController(context.Background(),
		tgt.BdevNvmeAttachControllerParams{Name: h.ids().diskName(),
			Trtype: "PCIe", Traddr: other}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.refusedDisk(mark, h.syncupDn(false, 0).GetDnInfo(), "not on PCIe")
}

// A blk4k adapter of the disk node's name over another bdev is refused, and
// no store is loaded or made on it.
func TestABlk4kAdapterOverAnotherBaseIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{blk4k: true})
	ctx := context.Background()
	other := h.dir + "/other"
	h.media.AddFile(other, uint64(testDiskMiB)<<20, 512)
	if _, err := h.opts.Tgt.BdevAioCreate(ctx, tgt.BdevAioCreateParams{
		Name: "stranger", Filename: other, BlockSize: 512}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.opts.Tgt.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{
		Name: h.ids().adapterName(), Base: "stranger"}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	info := h.syncupDn(false, 0).GetDnInfo()
	if row := info.GetDiskInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "not over") {
		t.Errorf("disk row %v", row)
	}
	for _, m := range h.methodsSince(mark) {
		if m == tgt.MethodBdevLvolCreateLvstore ||
			m == tgt.MethodBdevLvolLoadLvstore {
			t.Errorf("a refused adapter got %s", m)
		}
	}
}

// blk4k: the adapter goes between the disk of 512-byte blocks and the store
// as dnv_blk4k_create over the disk bdev, of 4096-byte blocks and the
// disk's bytes; a restart of dnv_tgt builds it again and loads the store
// from it.
func TestBlk4kAdapterCarriesTheStore(t *testing.T) {
	h := newHarness(t, harnessOpts{blk4k: true})
	h.ready(1, 1)
	ctx := context.Background()
	adapter, err := h.opts.Tgt.GetBdev(ctx, h.ids().adapterName())
	if err != nil || adapter == nil || adapter.BlockSize != common.BlockSize ||
		bdevBytes(adapter) != uint64(testDiskMiB)<<20 {
		t.Fatalf("adapter %+v, %v", adapter, err)
	}
	st, err := h.opts.Tgt.GetLvstore(ctx, h.ids().storeName())
	if err != nil || st == nil || st.BaseBdev != h.ids().adapterName() {
		t.Fatalf("store %+v, %v", st, err)
	}
	uuid := st.UUID
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.syncupDn(true, 0)
	eventually(t, "the rebuilt export", func() bool { return h.sub(1) != nil })
	if slices.Contains(h.methodsSince(mark), tgt.MethodBdevLvolCreateLvstore) {
		t.Error("the store was made again over the adapter")
	}
	st, err = h.opts.Tgt.GetLvstore(ctx, h.ids().storeName())
	if err != nil || st == nil || st.UUID != uuid ||
		st.BaseBdev != h.ids().adapterName() {
		t.Errorf("store after the restart %+v, %v", st, err)
	}
}

// A size probe controller of the agent's own drive that a failed detach
// left is swept once its grace has passed; a probe of another drive is
// another agent's and stays.
func TestAPcieProbeIsSweptByItsAgent(t *testing.T) {
	h := newHarness(t, harnessOpts{kind: DiskKindPcie})
	ctx := context.Background()
	other := "0000:5e:00.7"
	h.media.AddDrive(other, uint64(testDiskMiB)<<20, common.BlockSize)
	for _, addr := range []string{h.opts.Disk, other} {
		if _, err := h.opts.Tgt.BdevNvmeAttachController(ctx,
			tgt.BdevNvmeAttachControllerParams{
				Name:   h.srv.nf.ProbeCtrlrName(addr),
				Trtype: "PCIe", Traddr: addr}); err != nil {
			t.Fatal(err)
		}
	}
	h.srv.grace = time.Hour
	h.addSides(1)
	reply := h.syncupDn(false, common.ReplyCodeLeftover)
	if !strings.Contains(reply.GetAgentReply().GetDetails(),
		h.srv.nf.ProbeCtrlrName(h.opts.Disk)) {
		t.Errorf("the probe in its grace: %v", reply.GetAgentReply())
	}
	h.srv.grace = 0
	h.syncupDn(false, 0)
	ctrls, err := h.opts.Tgt.BdevNvmeGetControllers(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range ctrls {
		names = append(names, c.Name)
	}
	if slices.Contains(names, h.srv.nf.ProbeCtrlrName(h.opts.Disk)) ||
		!slices.Contains(names, h.srv.nf.ProbeCtrlrName(other)) {
		t.Errorf("controllers %v", names)
	}
}

// GetDnSize answers Unavailable while the agent starts, aio and pcie alike,
// and makes no call to dnv_tgt then.
func TestGetDnSizeWhileStarting(t *testing.T) {
	for _, kind := range []string{DiskKindAio, DiskKindPcie} {
		h := newHarness(t, harnessOpts{kind: kind})
		release, done := h.startHeld(tgt.MethodDnvTgtGetInfo)
		mark := h.callMark()
		if _, err := h.srv.GetDnSize(context.Background(),
			&pb.GetDnSizeRequest{ClusterId: testCluster, DnId: testDn}); err == nil {
			t.Errorf("%s: GetDnSize answered while starting", kind)
		}
		if n := len(h.fake.Calls()) - mark; n != 0 {
			t.Errorf("%s: %d calls", kind, n)
		}
		release()
		mustEnd(t, done, "the start")
	}
}
