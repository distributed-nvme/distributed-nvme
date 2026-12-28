package dnagent

import (
	"context"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A side that holds a revision floor anchors its objects in the sweep: its
// disk node's file did not load at the start, so a SyncupDn that does not
// list the side, which no held revision gates, may be an older owner's;
// the side's leg subsystem and lvol stay past the grace, and so does its
// file.
func TestASideFloorKeepsItsObjects(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	lvol := h.ids().sideLvol(testSp, sideId(1))
	h.shutdown()
	h.writeStoreFile(h.dnFileName(), []byte("not a request"))
	h.start()
	if h.srv.sideFloor(h.skey(1)) == 0 {
		t.Fatal("no floor")
	}
	h.dropSide(1)
	h.dnReq = nil
	h.syncupDn(true, 0)
	if h.sub(1) == nil || !slices.Contains(h.lvols(), lvol) ||
		!slices.Contains(h.storeFiles(), h.sideFileName(1)) {
		t.Errorf("the floor's side lost its objects: subsystem %v, lvols "+
			"%v, files %v", h.sub(1), h.lvols(), h.storeFiles())
	}
}

// A removal never ends on a store the disk node does not accept: with the
// store's load failing after a restart of dnv_tgt, a side dropped from the
// list keeps its file, its state and its pool's fence record, and the
// reply names it; once the store loads, the removal ends.
func TestARemovalWaitsForTheStore(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	lvol := h.ids().sideLvol(testSp, sideId(1))
	load := h.fake.AddFault(tgtfake.Fault{
		Method: tgt.MethodBdevLvolLoadLvstore, Code: -int(syscall.EIO)})
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	h.dropSide(1)
	reply := h.syncupDn(true, common.ReplyCodeLeftover)
	if h.srv.getSide(h.skey(1)) == nil ||
		!slices.Contains(h.storeFiles(), h.sideFileName(1)) ||
		h.fenceRec() == nil ||
		!strings.Contains(reply.GetAgentReply().GetDetails(), "removal") {
		t.Errorf("the removal ended on no store: %v, files %v",
			reply.GetAgentReply(), h.storeFiles())
	}
	load.Remove()
	h.syncupDn(true, 0)
	if h.srv.getSide(h.skey(1)) != nil || slices.Contains(h.lvols(), lvol) ||
		h.fenceRec() != nil {
		t.Errorf("the removal did not end: lvols %v, record %v", h.lvols(),
			h.fenceRec())
	}
}

// The lvols of a store the disk node refuses are never its to sweep: an
// orphan side lvol in a store of its name but of another cluster size
// stays past the grace, and the store row says why.
func TestARefusedStoresLvolsAreNotSwept(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	ctx := context.Background()
	if _, err := h.opts.Tgt.BdevAioCreate(ctx, tgt.BdevAioCreateParams{
		Name: h.ids().diskName(), Filename: h.opts.Disk,
		BlockSize: common.BlockSize}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.opts.Tgt.BdevLvolCreateLvstore(ctx,
		tgt.BdevLvolCreateLvstoreParams{BdevName: h.ids().diskName(),
			LvsName: h.ids().storeName(), ClusterSz: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	orphan := h.ids().sideLvol(testSp, sideId(9))
	if _, err := h.opts.Tgt.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{
		LvolName: orphan, SizeInMib: 4, LvsName: h.ids().storeName(),
		ClearMethod: tgt.ClearMethodNone}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	row := h.syncupDn(false, 0).GetDnInfo().GetLvstoreInfo()
	h.syncupDn(false, 0)
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!slices.Contains(h.lvols(), orphan) ||
		len(h.mutationsSince(mark)) > 0 {
		t.Errorf("store row %v, lvols %v, calls %v", row, h.lvols(),
			h.mutationsSince(mark))
	}
}

// The last side of a pool to go takes the pool's fence lock and state with
// it, though the pool never had a fence record.
func TestAPoolsFenceLockGoesWithItsLastSide(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	before := h.srv.locks.ObjCount()
	h.addSides(1)
	h.syncupDn(false, 0)
	h.syncupSide(h.sideReq(1, true, 0, 0), 0)
	if got := h.srv.locks.ObjCount(); got != before+2 {
		t.Fatalf("%d lock entries, want the side's and the pool's", got)
	}
	h.dropSide(1)
	h.syncupDn(true, 0)
	h.srv.mu.Lock()
	pools := len(h.srv.pools)
	h.srv.mu.Unlock()
	if got := h.srv.locks.ObjCount(); got != before || pools != 0 {
		t.Errorf("%d lock entries, %d pool states after the removal", got,
			pools)
	}
}

// A removal takes the leg subsystem the side's export began and never gave
// a namespace or a listener: the held request names that leg on this disk
// node, though no listing attributes it.
func TestARemovalTakesAHalfMadeExport(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.syncupDn(false, 0)
	h.syncupSide(h.sideReq(1, false, 0, 0), 0)
	h.makeSub(h.ids().legNqn(testSp, legId(1)),
		common.NvmeSerial(legId(1)), "")
	h.dropSide(1)
	h.syncupDn(true, 0)
	if h.sub(1) != nil {
		t.Error("the half-made export stays")
	}
}
