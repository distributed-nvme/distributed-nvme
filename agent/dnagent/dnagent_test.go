package dnagent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// paramsOf decodes the params of the first call of method since mark.
func (h *harness) paramsOf(mark int, method string, out any) bool {
	h.t.Helper()
	for _, c := range h.fake.Calls()[mark:] {
		if c.Method == method {
			if err := json.Unmarshal(c.Params, out); err != nil {
				h.t.Fatal(err)
			}
			return true
		}
	}
	return false
}

// A fresh disk node and one side: GetDnSize answers the file's size; the
// first SyncupDn makes the aio disk of 4096-byte blocks with fallocate, loads
// before it creates, and creates the store of the extent's cluster size with
// the metadata pages its sides need, in its first extent; the side's first
// request makes its thick lvol, ready and not exported; the provisioned
// request with a fence exports it as the leg's identity, at the agent's
// listener, admitting only the fence's host.
func TestFreshDnAndSide(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	ctx := context.Background()
	size, err := h.srv.GetDnSize(ctx, &pb.GetDnSizeRequest{
		ClusterId: testCluster, DnId: testDn})
	if err != nil {
		t.Fatal(err)
	}
	if size.GetSize() != uint64(testDiskMiB)<<20 || size.GetHostName() == "" {
		t.Errorf("GetDnSize = %v", size)
	}
	h.addSides(1)
	mark := h.callMark()
	reply := h.syncupDn(false, 0)
	info := reply.GetDnInfo()
	for name, row := range map[string]*pb.ResInfo{
		"disk": info.GetDiskInfo(), "lvstore": info.GetLvstoreInfo(),
		"listener": info.GetListenerInfo(), "local store": info.GetLocalStoreInfo(),
	} {
		if rowStatus(row) != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("%s row %v", name, row)
		}
	}
	whole := uint64(testDiskMiB) << 20 / testExtent
	if info.GetDiskCounts().GetTotalExtCnt() != whole-1 ||
		info.GetDiskCounts().GetFreeExtCnt() != whole-1 {
		t.Errorf("counts %v, want %d extents: one fewer than the disk "+
			"holds", info.GetDiskCounts(), whole-1)
	}
	// The pages asked for, within the ratio's rounding: the blobstore makes
	// ratio × clusters / 100 of them, at least the pages needed and fewer
	// than one page per hundred clusters more.
	if st := info.GetLvstore(); st.GetClusterSize() != testExtent ||
		st.GetTotalMdPages() != uint64(storeMdRatio(whole))*whole/100 ||
		st.GetTotalMdPages() < storeMdPages(whole) ||
		st.GetTotalMdPages() > storeMdPages(whole)+whole/100 ||
		st.GetMdSize() != 0 {
		t.Errorf("store %v, want %d metadata pages", st, storeMdPages(whole))
	}
	if info.GetDataPlane().GetInstance() != h.fake.Instance() ||
		info.GetDataPlane().GetApiVersion() != tgt.APIVersion {
		t.Errorf("data plane %v", info.GetDataPlane())
	}
	var aio tgt.BdevAioCreateParams
	if !h.paramsOf(mark, tgt.MethodBdevAioCreate, &aio) ||
		aio.Name != h.ids().diskName() || aio.Filename != h.opts.Disk ||
		aio.BlockSize != common.BlockSize || !aio.Fallocate {
		t.Errorf("bdev_aio_create %+v", aio)
	}
	methods := h.methodsSince(mark)
	load := slices.Index(methods, tgt.MethodBdevLvolLoadLvstore)
	create := slices.Index(methods, tgt.MethodBdevLvolCreateLvstore)
	if load < 0 || create < load {
		t.Errorf("the store is not loaded before it is created: %v", methods)
	}
	var lvs tgt.BdevLvolCreateLvstoreParams
	h.paramsOf(mark, tgt.MethodBdevLvolCreateLvstore, &lvs)
	if lvs.LvsName != h.ids().storeName() ||
		uint64(lvs.ClusterSz) != testExtent ||
		lvs.ClearMethod != tgt.ClearMethodNone ||
		lvs.NumMdPagesPerClusterRatio != storeMdRatio(whole) ||
		lvs.MdSize != 0 {
		t.Errorf("bdev_lvol_create_lvstore %+v", lvs)
	}

	side := h.syncupSide(h.sideReq(1, false, 0, 0), 0).GetSideInfo()
	if !side.GetReady() || rowStatus(side.GetSideInfo()) !=
		pb.ResStatus_RES_STATUS_OK ||
		rowStatus(side.GetExportInfo()) !=
			pb.ResStatus_RES_STATUS_PROVISIONING || side.GetFence() != nil {
		t.Errorf("unprovisioned side %v", side)
	}
	if h.sub(1) != nil {
		t.Error("an unprovisioned side is exported")
	}
	side = h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if rowStatus(side.GetExportInfo()) != pb.ResStatus_RES_STATUS_OK ||
		!side.GetFence().GetConfirmed() || side.GetFence().GetTerm() != 1 ||
		side.GetFence().GetHostNqn() != hostNqn(1) {
		t.Errorf("provisioned side %v", side)
	}
	sub := h.sub(1)
	uuid, nguid := common.DnNsIdentity(testCluster, testSp, legId(1))
	lo, hi, _ := common.CntlidRange(common.DnLegCntlidSlot)
	if sub == nil || sub.SerialNumber != common.NvmeSerial(legId(1)) ||
		sub.ModelNumber != common.NvmeModel || sub.AllowAnyHost ||
		sub.MinCntlid != lo || sub.MaxCntlid != hi ||
		len(sub.Namespaces) != 1 || !sameHex(sub.Namespaces[0].UUID, uuid) ||
		!sameHex(sub.Namespaces[0].Nguid, nguid) ||
		len(sub.ListenAddresses) != 1 ||
		sub.ListenAddresses[0].Trsvcid != "4420" ||
		!slices.Equal(hostsOf(sub), []string{hostNqn(1)}) {
		t.Errorf("leg subsystem %+v", sub)
	}
	rec := h.fenceRec()
	if rec.GetTerm() != 1 || !rec.GetConfirmed() ||
		rec.GetHostNqn() != hostNqn(1) || rec.GetSpId() != testSp {
		t.Errorf("fence record %v", rec)
	}
}

// A pass with nothing to do sends reads only: a SyncupDn and a SyncupSide
// sent again, and the start of a restarted agent over the same store and
// the same dnv_tgt, which reports no restart of the data plane.
func TestNothingToDoReadsOnly(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	mark := h.callMark()
	h.syncupDn(true, 0)
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("a pass with nothing to do changed %v", m)
	}
	mark = h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("a restarted agent's start changed %v", m)
	}
	reply, err := h.srv.GetDnInfo(context.Background(),
		&pb.GetDnInfoRequest{ClusterId: testCluster, DnId: testDn})
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetObsStamp().GetDataPlaneRestarted() ||
		reply.GetObsStamp().GetAgentStartTime() == nil ||
		rowStatus(reply.GetDnInfo().GetLvstoreInfo()) !=
			pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the agent's restart: %v", reply)
	}
}

// The store is never created over something that may be one: with the
// record saying the node reported its store, a disk whose load finds no
// store gets an error row and no create; a store of another name on the
// disk is an error row and is never formatted over; a load that fails with
// another errno creates nothing.
func TestStoreNeverCreatedOver(t *testing.T) {
	t.Run("formatted", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		mark := h.callMark()
		reply := h.syncupDn(true, 0)
		if rowStatus(reply.GetDnInfo().GetLvstoreInfo()) !=
			pb.ResStatus_RES_STATUS_ERROR ||
			slices.Contains(h.methodsSince(mark),
				tgt.MethodBdevLvolCreateLvstore) {
			t.Errorf("formatted, no store: %v, calls %v",
				reply.GetDnInfo().GetLvstoreInfo(), h.methodsSince(mark))
		}
		reply = h.syncupDn(false, 0)
		if rowStatus(reply.GetDnInfo().GetLvstoreInfo()) !=
			pb.ResStatus_RES_STATUS_OK {
			t.Errorf("unformatted: %v", reply.GetDnInfo().GetLvstoreInfo())
		}
	})
	t.Run("another name", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		ctx := context.Background()
		if _, err := h.opts.Tgt.BdevAioCreate(ctx, tgt.BdevAioCreateParams{
			Name: h.ids().diskName(), Filename: h.opts.Disk,
			BlockSize: common.BlockSize}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.opts.Tgt.BdevLvolCreateLvstore(ctx,
			tgt.BdevLvolCreateLvstoreParams{BdevName: h.ids().diskName(),
				LvsName: "stranger", ClusterSz: uint32(testExtent)}); err != nil {
			t.Fatal(err)
		}
		mark := h.callMark()
		reply := h.syncupDn(false, 0)
		row := reply.GetDnInfo().GetLvstoreInfo()
		if rowStatus(row) != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(row.GetDetails(), "never formatted over") ||
			len(h.mutationsSince(mark)) > 0 {
			t.Errorf("a stranger's store: %v, calls %v", row,
				h.methodsSince(mark))
		}
	})
	t.Run("load error", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolLoadLvstore,
			Code: -5})
		mark := h.callMark()
		reply := h.syncupDn(false, 0)
		if rowStatus(reply.GetDnInfo().GetLvstoreInfo()) !=
			pb.ResStatus_RES_STATUS_ERROR ||
			slices.Contains(h.methodsSince(mark),
				tgt.MethodBdevLvolCreateLvstore) {
			t.Errorf("a load answering EIO: %v",
				reply.GetDnInfo().GetLvstoreInfo())
		}
	})
}

// The store's metadata sizing: two pages per side (at most 1,024 sides,
// never more sides than clusters), an extent page per 512 clusters, 64 pages
// of masks; the ratio is the smallest that gives at least that many pages.
func TestStoreMdRatio(t *testing.T) {
	for _, total := range []uint64{2, 3, 15, 100, 511, 512, 1023, 1024,
		1025, 4096, 65536, 1 << 20} {
		need := storeMdPages(total)
		r := uint64(storeMdRatio(total))
		if got := r * total / 100; got < need {
			t.Errorf("%d clusters: ratio %d gives %d pages, need %d", total,
				r, got, need)
		}
		if r > 1 {
			if got := (r - 1) * total / 100; got >= need {
				t.Errorf("%d clusters: ratio %d is not the smallest", total,
					r)
			}
		}
	}
	if storeMdPages(4096) != 2*1024+8+64 || storeMdPages(10) != 20+1+64 {
		t.Errorf("pages %d, %d", storeMdPages(4096), storeMdPages(10))
	}
}

// A side is a thick lvol of exactly its extents: an existing one of that
// shape is adopted without a create; a thin one, or one of another size, is
// an error row and is left as it is.
func TestSideAdoptionAndRefusal(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1, 2, 3)
	h.syncupDn(false, 0)
	ctx := context.Background()
	store := h.ids().storeName()
	for _, lv := range []tgt.BdevLvolCreateParams{
		{LvolName: h.ids().sideLvol(testSp, sideId(1)), SizeInMib: 64,
			LvsName: store},
		{LvolName: h.ids().sideLvol(testSp, sideId(2)), SizeInMib: 64,
			LvsName: store, ThinProvision: true},
		{LvolName: h.ids().sideLvol(testSp, sideId(3)), SizeInMib: 128,
			LvsName: store},
	} {
		if _, err := h.opts.Tgt.BdevLvolCreate(ctx, lv); err != nil {
			t.Fatal(err)
		}
	}
	mark := h.callMark()
	ok := h.syncupSide(h.sideReq(1, false, 0, 0), 0).GetSideInfo()
	if !ok.GetReady() || rowStatus(ok.GetSideInfo()) !=
		pb.ResStatus_RES_STATUS_OK || len(h.mutationsSince(mark)) > 0 {
		t.Errorf("an exact side: %v, calls %v", ok, h.methodsSince(mark))
	}
	for _, n := range []int{2, 3} {
		mark = h.callMark()
		bad := h.syncupSide(h.sideReq(n, true, 0, 1), 0).GetSideInfo()
		if bad.GetReady() || rowStatus(bad.GetSideInfo()) !=
			pb.ResStatus_RES_STATUS_ERROR || h.sub(n) != nil ||
			slices.Contains(h.mutationsSince(mark), tgt.MethodBdevLvolDelete) {
			t.Errorf("side %d: %v, calls %v", n, bad, h.methodsSince(mark))
		}
	}
}

// The gates: a side its disk node does not list is unknown; a stale
// revision is refused; a side conf of no extent, a disk node of no extent
// size and a fence of another shape are invalid; none of them is saved.
func TestSyncupGates(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupSide(h.sideReq(1, false, 0, 0), common.ReplyCodeUnknownObject)
	h.addSides(1)
	h.syncupDn(false, 0)
	req := h.sideReq(1, false, 0, 0)
	h.syncupSide(req, 0)
	stale := h.sideReq(1, false, 0, 0)
	stale.Revision = req.GetRevision() - 1
	h.syncupSide(stale, common.ReplyCodeStaleRevision)
	zero := h.sideReq(1, false, 0, 0)
	zero.SideConf.ExtCnt = 0
	h.syncupSide(zero, common.ReplyCodeInvalidConf)
	wrong := h.sideReq(1, true, 0, 2)
	wrong.SideConf.Fence.HostNqn = hostNqn(3)
	h.syncupSide(wrong, common.ReplyCodeInvalidConf)
	dn := h.dnRequest(true)
	dn.ExtentSize = 0
	reply, err := h.srv.SyncupDn(context.Background(), dn)
	if err != nil || reply.GetAgentReply().GetCode() !=
		common.ReplyCodeInvalidConf {
		t.Errorf("a zero extent size: %v, %v", reply, err)
	}
	if h.fenceRec() != nil {
		t.Error("a refused fence was recorded")
	}
	staleDn := h.dnRequest(true)
	staleDn.Revision = 1
	reply, _ = h.srv.SyncupDn(context.Background(), staleDn)
	if reply.GetAgentReply().GetCode() != common.ReplyCodeStaleRevision {
		t.Errorf("a stale SyncupDn: %v", reply)
	}
}

// A level at or above SP_LEVEL_NO_SIDE deletes the side's export and
// reports it missing for its level; a level below it builds it again with
// the pool's confirmed host.
func TestLevelSuppressesExport(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	side := h.syncupSide(h.sideReq(1, true, pb.SpLevel_SP_LEVEL_NO_SIDE, 1),
		0).GetSideInfo()
	if row := side.GetExportInfo(); rowStatus(row) !=
		pb.ResStatus_RES_STATUS_MISSING ||
		row.GetReason() != pb.ResReason_RES_REASON_SP_LEVEL || h.sub(1) != nil {
		t.Errorf("at no_side: %v", row)
	}
	side = h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if rowStatus(side.GetExportInfo()) != pb.ResStatus_RES_STATUS_OK ||
		!slices.Equal(hostsOf(h.sub(1)), []string{hostNqn(1)}) {
		t.Errorf("back at readwrite: %v, %v", side.GetExportInfo(), h.sub(1))
	}
}

// A side the disk node's list drops is removed at once: its subsystem, its
// lvol, its file; and the pool's fence record goes once nothing of the pool
// is left on the disk node.
func TestRemovalOfADroppedSide(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	h.dropSide(1)
	h.syncupDn(true, 0)
	if h.sub(1) != nil || h.sub(2) == nil {
		t.Errorf("after side 1's drop: %v, %v", h.sub(1), h.sub(2))
	}
	lvols, err := h.opts.Tgt.BdevLvolGetLvols(context.Background(),
		tgt.BdevLvolGetLvolsParams{LvsName: h.ids().storeName()})
	if err != nil || len(lvols) != 1 ||
		lvols[0].Name != h.ids().sideLvol(testSp, sideId(2)) {
		t.Errorf("lvols %v, %v", lvols, err)
	}
	if h.srv.getSide(sideKey(testCluster, testDn, testSp, sideId(1))) != nil {
		t.Error("the dropped side's state stays")
	}
	if h.fenceRec() == nil {
		t.Error("the pool's fence went while its side 2 stays")
	}
	h.dropSide(2)
	h.syncupDn(true, 0)
	if h.fenceRec() != nil {
		t.Error("the fence of a pool with nothing left stays")
	}
	for _, name := range h.storeFiles() {
		if strings.HasPrefix(name, "side-") || strings.HasPrefix(name,
			"fence-") {
			t.Errorf("store file %s stays", name)
		}
	}
}
