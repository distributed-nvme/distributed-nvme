package dnagent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The store made once is loaded ever after: a restart of dnv_tgt drops it
// from memory, and the agent's rebuild loads it from the disk, never makes
// it again; it is the same store, with the metadata pages it was made with,
// and its side is adopted, not made again.
func TestTheStoreIsLoadedAfterARestartOfTheDataPlane(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	ctx := context.Background()
	before, err := h.opts.Tgt.GetLvstore(ctx, h.ids().storeName())
	if err != nil || before == nil {
		t.Fatalf("store %v, %v", before, err)
	}
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	h.srv.seeDataPlane(ctx)
	eventually(t, "the rebuilt export", func() bool { return h.sub(1) != nil })
	methods := h.methodsSince(mark)
	if !slices.Contains(methods, tgt.MethodBdevLvolLoadLvstore) ||
		slices.Contains(methods, tgt.MethodBdevLvolCreateLvstore) ||
		slices.Contains(methods, tgt.MethodBdevLvolCreate) {
		t.Errorf("the rebuild's calls %v", methods)
	}
	after, err := h.opts.Tgt.GetLvstore(ctx, h.ids().storeName())
	if err != nil || after == nil || after.UUID != before.UUID ||
		after.TotalMdPages != before.TotalMdPages ||
		after.ClusterSize != testExtent {
		t.Errorf("store after the restart %+v, before %+v", after, before)
	}
}

// A load that fails with any code but -EILSEQ makes no store, formatted or
// not; -EILSEQ makes one only while the record says the node never
// reported its store.
func TestOnlyEilseqUnformattedCreatesAStore(t *testing.T) {
	for _, tc := range []struct {
		errno     syscall.Errno
		formatted bool
		create    bool
	}{
		{syscall.EILSEQ, false, true},
		{syscall.EILSEQ, true, false},
		{syscall.EEXIST, false, false},
		{syscall.EBUSY, false, false},
		{syscall.ENOMEM, false, false},
		{syscall.EPERM, false, false},
		{syscall.ENODEV, false, false},
		{syscall.ENXIO, false, false},
		{syscall.EIO, false, false},
	} {
		name := fmt.Sprintf("%v formatted=%v", tc.errno, tc.formatted)
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolLoadLvstore, Times: 1,
				Code: -int(tc.errno)})
			mark := h.callMark()
			row := h.syncupDn(tc.formatted, 0).GetDnInfo().GetLvstoreInfo()
			created := slices.Contains(h.methodsSince(mark),
				tgt.MethodBdevLvolCreateLvstore)
			if created != tc.create {
				t.Errorf("created %v, want %v: %v", created, tc.create, row)
			}
			if !tc.create && row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
				t.Errorf("store row %v", row)
			}
		})
	}
}

// A store whose create was cut short before its last write (the create lost
// unanswered, what such a create leaves planted on the disk, dnv_tgt
// restarted) loads as "no valid store": while the request says the node
// never reported its store, the converge loads it, creates the store once,
// after the load, and a side is made in it; once the request says the node
// reported its store, the same disk is an error row that says so (never
// created over), and nothing is created.
func TestAStoreCreateCutShortIsMadeAgain(t *testing.T) {
	// cutShort sends a SyncupDn whose store create is lost, then the ones
	// of more (formatted), plants what a create cut short leaves on the
	// disk and restarts dnv_tgt; it answers the call mark after the restart.
	cutShort := func(t *testing.T, h *harness, more ...bool) int {
		t.Helper()
		h.addSides(1)
		ref := h.fake.AddFault(tgtfake.Fault{
			Method: tgt.MethodBdevLvolCreateLvstore, Times: 1,
			Code: -int(syscall.EIO), NoAnswer: true})
		reply, err := h.srv.SyncupDn(context.Background(), h.dnRequest(false))
		if err != nil {
			t.Fatal(err)
		}
		if row := reply.GetDnInfo().GetLvstoreInfo(); row.GetStatus() ==
			pb.ResStatus_RES_STATUS_OK {
			t.Fatalf("store row %v with its create lost", row)
		}
		ref.Remove()
		for _, formatted := range more {
			h.syncupDn(formatted, 0)
		}
		if err := h.fake.PlantCutShortStore(h.ids().diskName()); err != nil {
			t.Fatal(err)
		}
		if err := h.fake.Restart(); err != nil {
			t.Fatal(err)
		}
		return h.callMark()
	}
	// loadsAndCreates are the store loads and creates since mark.
	loadsAndCreates := func(h *harness, mark int) (loads, creates []tgtfake.Call) {
		for _, c := range h.fake.Calls()[mark:] {
			switch c.Method {
			case tgt.MethodBdevLvolLoadLvstore:
				loads = append(loads, c)
			case tgt.MethodBdevLvolCreateLvstore:
				creates = append(creates, c)
			}
		}
		return loads, creates
	}
	t.Run("never reported: made again", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		mark := cutShort(t, h)
		row := h.syncupDn(false, 0).GetDnInfo().GetLvstoreInfo()
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Fatalf("store row %v", row)
		}
		loads, creates := loadsAndCreates(h, mark)
		if len(loads) != 1 || loads[0].Code != -int(syscall.EILSEQ) ||
			len(creates) != 1 || creates[0].Seq < loads[0].Seq {
			t.Fatalf("loads %v, creates %v", loads, creates)
		}
		mark = h.callMark()
		side := h.syncupSide(h.sideReq(1, false, 0, 0), 0).GetSideInfo().
			GetSideInfo()
		if side.GetStatus() != pb.ResStatus_RES_STATUS_OK ||
			!slices.Contains(h.methodsSince(mark), tgt.MethodBdevLvolCreate) {
			t.Fatalf("side %v, calls %v", side, h.methodsSince(mark))
		}
	})
	t.Run("reported: never created over", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		mark := cutShort(t, h, true)
		row := h.syncupDn(true, 0).GetDnInfo().GetLvstoreInfo()
		if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(row.GetDetails(), "the node reported its store before") {
			t.Fatalf("store row %v", row)
		}
		loads, creates := loadsAndCreates(h, mark)
		if len(loads) == 0 || loads[0].Code != -int(syscall.EILSEQ) ||
			len(creates) != 0 {
			t.Fatalf("loads %v, creates %v", loads, creates)
		}
	})
}

// A store that a load brings up under another name is no disk node's of
// this cluster: the store row says so and nothing is made over it.
func TestALoadedStoreOfAnotherNameIsNeverFormattedOver(t *testing.T) {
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
	// A restart of dnv_tgt leaves the store on the disk, not in memory: the
	// agent's pass loads it.
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	row := h.syncupDn(false, 0).GetDnInfo().GetLvstoreInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "never formatted over") {
		t.Errorf("store row %v", row)
	}
	if slices.Contains(h.methodsSince(mark), tgt.MethodBdevLvolCreateLvstore) {
		t.Errorf("a store was made over it: %v", h.methodsSince(mark))
	}
}

// A store of the disk node's name whose cluster is not the extent is an
// error row, and nothing is made over it or in it.
func TestAStoreOfAnotherClusterSizeIsRefused(t *testing.T) {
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
	h.addSides(1)
	mark := h.callMark()
	row := h.syncupDn(false, 0).GetDnInfo().GetLvstoreInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "clusters of") {
		t.Errorf("store row %v", row)
	}
	side := h.syncupSide(h.sideReq(1, false, 0, 0), 0).GetSideInfo()
	if side.GetReady() || len(h.mutationsSince(mark)) > 0 {
		t.Errorf("side %v, calls %v", side, h.mutationsSince(mark))
	}
}

// A disk that holds fewer than two extents takes no store: the row says
// so, and nothing is made.
func TestADiskTooSmallForAStore(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := h.dnRequest(false)
	req.ExtentSize = 1 << 30
	mark := h.callMark()
	reply, err := h.srv.SyncupDn(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if row := reply.GetDnInfo().GetLvstoreInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "at least two") {
		t.Errorf("store row %v", row)
	}
	if slices.Contains(h.methodsSince(mark), tgt.MethodBdevLvolCreateLvstore) {
		t.Error("a store was made")
	}
}

// The store's load is timed by its metadata pages: one minute plus a
// millisecond per page of a store of the disk's size.
func TestTheLoadTimeoutFollowsTheMetadataPages(t *testing.T) {
	for _, total := range []uint64{15, 1023, 1 << 16} {
		pages := storeLoadPages(total)
		want := time.Minute + time.Duration(pages)*time.Millisecond
		if got := common.StoreLoadTimeout(pages); got != want {
			t.Errorf("%d extents: %v, want %v", total, got, want)
		}
		if pages < storeMdPages(total) {
			t.Errorf("%d extents: %d pages timed, %d needed", total, pages,
				storeMdPages(total))
		}
	}
}

// A request's ext_cnt that the store cannot hold is the side row's error
// with the store's refusal, named in the converge's own code, and the read
// after it names the missing lvol, so that the worker sends the request
// again.
func TestARefusedSideCreateReadsErrorThenMissing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.syncupDn(false, 0)
	big := h.sideReq(1, false, 0, 0)
	big.SideConf.ExtCnt = wholeExtents
	row := h.syncupSide(big, common.ReplyCodeLeftover).GetSideInfo().
		GetSideInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "bdev_lvol_create") {
		t.Errorf("side row %v", row)
	}
	h.srv.refreshSide(traceCtx("read"), h.skey(1), h.srv.getSide(h.skey(1)))
	got := h.sideInfo(1)
	if got.GetSideInfo().GetSideInfo().GetStatus() !=
		pb.ResStatus_RES_STATUS_MISSING ||
		got.GetAgentReply().GetCode() != common.ReplyCodeLeftover {
		t.Errorf("the read %v", got)
	}
}
