package dnagent

import (
	"context"
	"slices"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The revision gate of both objects: a lower revision is refused with the
// revision the agent holds and changes nothing; the same revision is
// applied again; a higher one replaces the held request.
func TestRevisionGate(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	ctx := context.Background()
	held := proto.Clone(h.dnReq).(*pb.SyncupDnRequest)
	lower := proto.Clone(held).(*pb.SyncupDnRequest)
	lower.Revision--
	lower.SidePointerList = nil
	mark := h.callMark()
	reply, _ := h.srv.SyncupDn(ctx, lower)
	if reply.GetAgentReply().GetCode() != common.ReplyCodeStaleRevision ||
		reply.GetRevision() != held.GetRevision() || len(h.fake.Calls()) != mark {
		t.Errorf("a lower SyncupDn: %v", reply)
	}
	if reply, _ = h.srv.SyncupDn(ctx, held); reply.GetAgentReply().
		GetCode() != 0 || reply.GetRevision() != held.GetRevision() {
		t.Errorf("the same SyncupDn: %v", reply)
	}
	sideHeld := h.srv.getSide(h.skey(1)).req.Load()
	sideLower := proto.Clone(sideHeld).(*pb.SyncupSideRequest)
	sideLower.Revision--
	sideLower.SideConf.SpLevel = pb.SpLevel_SP_LEVEL_DISABLE
	mark = h.callMark()
	sreply, _ := h.srv.SyncupSide(ctx, sideLower)
	if sreply.GetAgentReply().GetCode() != common.ReplyCodeStaleRevision ||
		sreply.GetRevision() != sideHeld.GetRevision() ||
		len(h.mutationsSince(mark)) > 0 || h.sub(1) == nil {
		t.Errorf("a lower SyncupSide: %v", sreply)
	}
	if sreply, _ = h.srv.SyncupSide(ctx, sideHeld); sreply.GetAgentReply().
		GetCode() != 0 {
		t.Errorf("the same SyncupSide: %v", sreply)
	}
	higher := h.sideReq(1, true, pb.SpLevel_SP_LEVEL_DISABLE, 1)
	h.syncupSide(higher, 0)
	if h.sub(1) != nil || h.storedSideRevision(1) != higher.GetRevision() {
		t.Error("a higher SyncupSide did not replace the request")
	}
}

// A SyncupSide sent again converges to the same rows with nothing to do: it
// sends reads only, and no row's status or epoch moves.
func TestSyncupSideIdempotent(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	first := h.ready(1, 1).GetSideInfo()
	mark := h.callMark()
	for range 3 {
		again := h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
		for key, row := range rowsOf(first) {
			got := rowsOf(again)[key]
			if got.GetStatus() != row.GetStatus() ||
				got.GetEpoch() != row.GetEpoch() {
				t.Errorf("row %s %v, was %v", key, got, row)
			}
		}
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("re-sends changed %v", m)
	}
}

// The side provisioning protocol on the dn: a side's request before the
// worker's flip makes its lvol, reports it ready and exports nothing; the
// flipped request exports it. A first request that comes already flipped
// over no lvol is the side row's error sideLvolMissing: the lvol is made
// only before the flip, and nothing is exported.
func TestSideProvisioningProtocol(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1, 2)
	h.syncupDn(false, 0)
	side := h.syncupSide(h.sideReq(1, false, 0, 0), 0).GetSideInfo()
	if !side.GetReady() || side.GetExportInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_PROVISIONING || h.sub(1) != nil {
		t.Errorf("before the flip: %v", side)
	}
	side = h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if side.GetExportInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the flip: %v", side)
	}
	side = h.syncupSide(h.sideReq(2, true, 0, 1), 0).GetSideInfo()
	lvolMissing(t, "a first request already flipped", side)
	if h.sub(2) != nil || slices.Contains(h.lvols(),
		h.ids().sideLvol(testSp, sideId(2))) {
		t.Errorf("a first request already flipped made its side: %v, %v",
			h.sub(2), h.lvols())
	}
}

// lvolMissing fails the test unless info is a provisioned side's info
// without its lvol: the side row the error sideLvolMissing, not ready, the
// export row PENDING.
func lvolMissing(t *testing.T, what string, info *pb.SideInfo) {
	t.Helper()
	if row := info.GetSideInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || row.GetDetails() != sideLvolMissing ||
		info.GetReady() || info.GetExportInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("%s: %v", what, info)
	}
}

// A provisioned side whose lvol is gone is the side row's error and is never
// made again: a SyncupSide and a read answer the error, not ready, the export
// waiting, with code zero, since a re-sent syncup cannot cure it; nothing is
// made. The side goes once its disk node's request drops it.
func TestAProvisionedSideWithoutItsLvolIsAnErrorRow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	if err := h.opts.Tgt.NvmfDeleteSubsystem(ctx,
		h.ids().legNqn(testSp, legId(1))); err != nil {
		t.Fatal(err)
	}
	if err := h.opts.Tgt.BdevLvolDelete(ctx,
		h.ids().sideAlias(testSp, sideId(1))); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	for _, what := range []string{"a syncup", "a second syncup"} {
		reply := h.syncupSide(h.sideReq(1, true, 0, 1), 0)
		lvolMissing(t, what, reply.GetSideInfo())
		got := h.readSide(1)
		if code := got.GetAgentReply().GetCode(); code != 0 {
			t.Errorf("a read after %s: code %d (%s)", what, code,
				got.GetAgentReply().GetDetails())
		}
		lvolMissing(t, "a read after "+what, got.GetSideInfo())
	}
	if m := h.mutationsSince(mark); slices.Contains(m,
		tgt.MethodBdevLvolCreate) || slices.Contains(m,
		tgt.MethodNvmfCreateSubsystem) || h.sub(1) != nil ||
		len(h.lvols()) != 0 {
		t.Errorf("a provisioned side without its lvol made %v", m)
	}
	h.dropSide(1)
	h.syncupDn(true, 0)
	if h.srv.getSide(h.skey(1)) != nil ||
		slices.Contains(h.storeFiles(), h.sideFileName(1)) {
		t.Error("the side the disk node's request dropped stays")
	}
}

// The row of a provisioned side without its lvol ends once an lvol of its
// name is listed, as a store load that ran on past its call's bound lists
// each lvol once it opened it: the adoption rule judges the lvol, the read
// names the export the side lacks, and the re-sent syncup builds it.
func TestAnLvolListedAgainEndsTheMissingRow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	if err := h.opts.Tgt.NvmfDeleteSubsystem(ctx,
		h.ids().legNqn(testSp, legId(1))); err != nil {
		t.Fatal(err)
	}
	if err := h.opts.Tgt.BdevLvolDelete(ctx,
		h.ids().sideAlias(testSp, sideId(1))); err != nil {
		t.Fatal(err)
	}
	lvolMissing(t, "a syncup", h.syncupSide(h.sideReq(1, true, 0, 1),
		0).GetSideInfo())
	if _, err := h.opts.Tgt.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{
		LvolName:  h.ids().sideLvol(testSp, sideId(1)),
		SizeInMib: testExtent >> 20, LvsName: h.ids().storeName(),
		ClearMethod: tgt.ClearMethodNone}); err != nil {
		t.Fatal(err)
	}
	got := h.readSide(1)
	if got.GetAgentReply().GetCode() != common.ReplyCodeLeftover ||
		rowStatus(got.GetSideInfo().GetSideInfo()) !=
			pb.ResStatus_RES_STATUS_OK || !got.GetSideInfo().GetReady() ||
		rowStatus(got.GetSideInfo().GetExportInfo()) !=
			pb.ResStatus_RES_STATUS_MISSING {
		t.Errorf("a read once the lvol is listed again: %v", got)
	}
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	if got := h.readSide(1); got.GetAgentReply().GetCode() != 0 ||
		h.sub(1) == nil {
		t.Errorf("the read after the re-send: %v", got)
	}
}

// A side the node never held whose first request comes provisioned, as an
// etcd restore brings back a side whose delete freed its lvol, is the same
// error: nothing is made.
func TestAFirstRequestAlreadyProvisionedMakesNothing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.syncupDn(false, 0)
	mark := h.callMark()
	reply := h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	lvolMissing(t, "a first request provisioned", reply.GetSideInfo())
	got := h.readSide(1)
	if code := got.GetAgentReply().GetCode(); code != 0 {
		t.Errorf("a read: code %d (%s)", code, got.GetAgentReply().GetDetails())
	}
	lvolMissing(t, "a read", got.GetSideInfo())
	if m := h.mutationsSince(mark); slices.Contains(m,
		tgt.MethodBdevLvolCreate) || slices.Contains(m,
		tgt.MethodNvmfCreateSubsystem) || h.sub(1) != nil ||
		len(h.lvols()) != 0 {
		t.Errorf("a first request provisioned made %v", m)
	}
}

// While the disk node's store is not loaded, a provisioned side's row is the
// store's own error, never sideLvolMissing; once the disk node's syncup
// loads the store, the side reads OK and no lvol was made.
func TestAStoreNotLoadedKeepsItsOwnSideRow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	if err := h.opts.Tgt.BdevLvolUnloadLvstore(ctx,
		tgt.BdevLvolUnloadLvstoreParams{LvsName: h.ids().storeName()}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	side := h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if row := side.GetSideInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "is not loaded") ||
		row.GetDetails() == sideLvolMissing || side.GetReady() {
		t.Errorf("a side of a store not loaded: %v", side)
	}
	if row := h.readSide(1).GetSideInfo().GetSideInfo(); !strings.Contains(
		row.GetDetails(), "is not loaded") {
		t.Errorf("a read of a side of a store not loaded: %v", row)
	}
	h.syncupDn(true, 0)
	side = h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if !side.GetReady() || rowStatus(side.GetSideInfo()) !=
		pb.ResStatus_RES_STATUS_OK || rowStatus(side.GetExportInfo()) !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the store's load: %v", side)
	}
	if got := h.readSide(1); got.GetAgentReply().GetCode() != 0 ||
		rowStatus(got.GetSideInfo().GetSideInfo()) !=
			pb.ResStatus_RES_STATUS_OK {
		t.Errorf("a read after the store's load: %v", got)
	}
	if m := h.mutationsSince(mark); slices.Contains(m,
		tgt.MethodBdevLvolCreate) {
		t.Errorf("an lvol was made: %v", m)
	}
}

// The pool levels on the dn: below SP_LEVEL_NO_SIDE a provisioned side is
// exported, and a move between such levels changes nothing on dnv_tgt (the
// cn levels have no dn behaviour); at SP_LEVEL_NO_SIDE and SP_LEVEL_DISABLE
// the export goes, its row MISSING for the level, and the side's lvol and
// the pool's fence stay; back below, the export returns with the fence's
// host.
func TestSpLevels(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	for _, level := range []pb.SpLevel{pb.SpLevel_SP_LEVEL_READONLY,
		pb.SpLevel_SP_LEVEL_NO_CLONE, pb.SpLevel_SP_LEVEL_NO_STORE,
		pb.SpLevel_SP_LEVEL_NO_MIRROR, pb.SpLevel_SP_LEVEL_NO_MIGRATION,
		pb.SpLevel_SP_LEVEL_READWRITE} {
		mark := h.callMark()
		side := h.syncupSide(h.sideReq(1, true, level, 1), 0).GetSideInfo()
		if side.GetExportInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK ||
			len(h.mutationsSince(mark)) > 0 {
			t.Errorf("%v: %v, calls %v", level, side.GetExportInfo(),
				h.mutationsSince(mark))
		}
	}
	for _, level := range []pb.SpLevel{pb.SpLevel_SP_LEVEL_NO_SIDE,
		pb.SpLevel_SP_LEVEL_DISABLE} {
		side := h.syncupSide(h.sideReq(1, true, level, 1), 0).GetSideInfo()
		if row := side.GetExportInfo(); row.GetStatus() !=
			pb.ResStatus_RES_STATUS_MISSING ||
			row.GetReason() != pb.ResReason_RES_REASON_SP_LEVEL ||
			h.sub(1) != nil || len(h.lvols()) != 1 ||
			!h.fenceRec().GetConfirmed() {
			t.Errorf("%v: %v", level, side)
		}
		// A read at that level names nothing: the level holds the export
		// back on purpose.
		h.srv.refreshSide(traceCtx("read"), h.skey(1),
			h.srv.getSide(h.skey(1)))
		if code := h.sideInfo(1).GetAgentReply().GetCode(); code != 0 {
			t.Errorf("%v: a read's code %d", level, code)
		}
	}
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	if !slices.Equal(hostsOf(h.sub(1)), []string{hostNqn(1)}) {
		t.Errorf("back below: %v", h.sub(1))
	}
}

// A node that lost its local store but kept its disk keeps every side its
// disk node's list names: SyncupDn after SyncupDn sweeps none of them,
// though no file names them and the grace has passed, and the side's
// SyncupSide adopts the same lvol and export.
func TestLocalStoreLossKeepsSides(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	ctx := context.Background()
	lv, err := h.opts.Tgt.BdevLvolGetLvols(ctx, tgtLvolsOf(h.ids().storeName()))
	if err != nil || len(lv) != 1 {
		t.Fatalf("lvols %v, %v", lv, err)
	}
	h.shutdown()
	for _, name := range h.storeFiles() {
		if err := removeFile(h.opts.LocalStore, name); err != nil {
			t.Fatal(err)
		}
	}
	h.start()
	h.dnReq = nil
	mark := h.callMark()
	for range 3 {
		h.syncupDn(true, 0)
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("SyncupDn over a lost store changed %v", m)
	}
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	after, err := h.opts.Tgt.BdevLvolGetLvols(ctx,
		tgtLvolsOf(h.ids().storeName()))
	if err != nil || len(after) != 1 || after[0].UUID != lv[0].UUID ||
		h.sub(1) == nil {
		t.Errorf("lvols %v after the side's request", after)
	}
}

// Another disk node's store on the disk is never written: the store row
// says so, the side converge makes nothing, and the pass sends nothing that
// changes the store or its lvols.
func TestAnotherDiskNodesStoreIsNeverWritten(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	ctx := context.Background()
	if _, err := h.opts.Tgt.BdevAioCreate(ctx, tgt.BdevAioCreateParams{
		Name: h.ids().diskName(), Filename: h.opts.Disk,
		BlockSize: common.BlockSize}); err != nil {
		t.Fatal(err)
	}
	foreign := h.srv.nf.DnStoreName(testCluster, 0xd9)
	if _, err := h.opts.Tgt.BdevLvolCreateLvstore(ctx,
		tgt.BdevLvolCreateLvstoreParams{BdevName: h.ids().diskName(),
			LvsName: foreign, ClusterSz: uint32(testExtent)}); err != nil {
		t.Fatal(err)
	}
	h.addSides(1)
	mark := h.callMark()
	row := h.syncupDn(false, 0).GetDnInfo().GetLvstoreInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), foreign) {
		t.Errorf("store row %v", row)
	}
	side := h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if side.GetReady() || side.GetSideInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("side %v", side)
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("calls %v over another disk node's store", m)
	}
}

// A removal that fails keeps the side: a subsystem whose delete fails keeps
// its lvol, a busy lvol keeps the side's state and file, and the reply
// names it so that the worker sends the SyncupDn again, whose removal then
// ends.
func TestAFailedRemovalKeepsTheSide(t *testing.T) {
	for _, method := range []string{tgt.MethodNvmfDeleteSubsystem,
		tgt.MethodBdevLvolDelete} {
		t.Run(method, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.ready(1, 1)
			h.fake.AddFault(tgtfake.Fault{Method: method, Times: 1,
				Code: -int(syscall.EBUSY)})
			h.dropSide(1)
			h.syncupDn(true, common.ReplyCodeLeftover)
			if h.srv.getSide(h.skey(1)) == nil ||
				!slices.Contains(h.storeFiles(), h.sideFileName(1)) ||
				len(h.lvols()) != 1 {
				t.Error("a failed removal dropped the side")
			}
			h.syncupDn(true, 0)
			if h.srv.getSide(h.skey(1)) != nil || len(h.lvols()) != 0 ||
				h.sub(1) != nil {
				t.Error("the removal did not end")
			}
		})
	}
}

// An existing leg subsystem of another identity is the export row's error
// and is never changed: another serial or model, or a namespace of another
// uuid. The fence changes it neither: one that exports this disk node's
// side under another identity keeps the pool's fence from running, and no
// fence is confirmed while it stands.
func TestAnExportOfAnotherIdentityIsLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(h *harness, nqn string)
		want  string
		// exportsOurs: the subsystem's namespace is this disk node's side.
		exportsOurs bool
	}{
		{"serial", func(h *harness, nqn string) {
			h.makeSub(nqn, "ffffffffffffffff", "")
		}, "another identity", false},
		{"model", func(h *harness, nqn string) {
			h.makeSub(nqn, common.NvmeSerial(legId(1)), "other")
		}, "another identity", false},
		{"namespace uuid", func(h *harness, nqn string) {
			h.makeSub(nqn, common.NvmeSerial(legId(1)), "")
			if _, err := h.opts.Tgt.NvmfSubsystemAddNs(context.Background(),
				tgt.NvmfSubsystemAddNsParams{NQN: nqn,
					Namespace: tgt.NvmfNamespaceParams{
						BdevName: h.ids().sideAlias(testSp, sideId(1)),
						Nsid:     1,
						UUID:     "00000000-0000-4000-8000-000000000001"}}); err != nil {
				h.t.Fatal(err)
			}
		}, "another identity", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.addSides(1)
			h.syncupDn(false, 0)
			h.syncupSide(h.sideReq(1, false, 0, 0), 0)
			nqn := h.ids().legNqn(testSp, legId(1))
			tc.build(h, nqn)
			mark := h.callMark()
			reply, err := h.srv.SyncupSide(context.Background(),
				h.sideReq(1, true, 0, 1))
			if err != nil {
				t.Fatal(err)
			}
			if code := reply.GetAgentReply().GetCode(); code != 0 {
				t.Errorf("reply code %d, want 0: a re-sent syncup cures "+
					"nothing (DN47)", code)
			}
			row := reply.GetSideInfo().GetExportInfo()
			if f := reply.GetSideInfo().GetFence(); tc.exportsOurs &&
				f.GetConfirmed() {
				t.Errorf("a fence confirmed over it: %v", f)
			}
			if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
				!strings.Contains(row.GetDetails(), tc.want) {
				t.Errorf("export row %v", row)
			}
			for _, c := range h.fake.Calls()[mark:] {
				if c.Mutating() && strings.Contains(string(c.Params), nqn) {
					t.Errorf("the subsystem was changed: %s %s", c.Method,
						c.Params)
				}
			}
		})
	}
}

// makeSub makes a subsystem by hand, with model "dnv" unless model names
// another.
func (h *harness) makeSub(nqn, serial, model string) {
	h.t.Helper()
	if model == "" {
		model = common.NvmeModel
	}
	lo, hi, _ := common.CntlidRange(common.DnLegCntlidSlot)
	if err := h.opts.Tgt.NvmfCreateSubsystem(context.Background(),
		tgt.NvmfCreateSubsystemParams{NQN: nqn, SerialNumber: serial,
			ModelNumber: model, MaxNamespaces: 1, MinCntlid: lo,
			MaxCntlid: hi}); err != nil {
		h.t.Fatal(err)
	}
}

// The start on local files older than the node removes nothing: the stored
// list lacks a side the store holds; the start names the side's lvol and
// export as leftovers and removes neither; the first SyncupDn that names
// the side keeps them; once a later one drops it, the sweep removes them.
func TestAStartOnAnOlderDnListRemovesNothing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.syncupDn(false, 0)
	older := proto.Clone(h.dnReq).(*pb.SyncupDnRequest)
	h.ready(1, 1)
	h.shutdown()
	for _, name := range h.storeFiles() {
		if strings.HasPrefix(name, "side-") || strings.HasPrefix(name,
			"fence-") {
			if err := removeFile(h.opts.LocalStore, name); err != nil {
				t.Fatal(err)
			}
		}
	}
	older.SidePointerList = nil
	if err := h.srv.store.Save(context.Background(),
		h.srv.nf.LocalDnPath(testCluster, testDn), older); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the start changed %v", m)
	}
	reply := h.dnInfo()
	if reply.GetAgentReply().GetCode() != common.ReplyCodeLeftover ||
		!strings.Contains(reply.GetAgentReply().GetDetails(),
			h.ids().legNqn(testSp, legId(1))) {
		t.Errorf("the start's verdict %v", reply.GetAgentReply())
	}
	h.syncupDn(true, 0)
	if h.sub(1) == nil || len(h.lvols()) != 1 {
		t.Error("a SyncupDn that names the side removed it")
	}
	h.dropSide(1)
	h.syncupDn(true, 0)
	if h.sub(1) != nil || len(h.lvols()) != 0 {
		t.Error("the side the list dropped stays")
	}
}
