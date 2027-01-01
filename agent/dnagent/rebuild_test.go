package dnagent

import (
	"context"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// readSide runs a read of side n and answers its info read.
func (h *harness) readSide(n int) *pb.GetSideInfoReply {
	h.srv.refreshSide(traceCtx("read"), h.skey(n), h.srv.getSide(h.skey(n)))
	return h.sideInfo(n)
}

// A read names what a re-sent SyncupSide builds, since the worker re-sends
// on a round's code and never on its rows: the leg subsystem gone, its
// namespace or its listener gone, the fence's host gone, the lvol of a side
// not yet provisioned gone. The re-sent request builds it again, and the
// next read is clean.
func TestAReadNamesWhatAResendBuilds(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		breakIt func(h *harness)
		row     func(info *pb.SideInfo) *pb.ResInfo
		// unprovisioned brings the side up, and re-sends, before the
		// worker's flip: only then is an absent lvol made.
		unprovisioned bool
	}{
		{"subsystem", func(h *harness) {
			if err := h.opts.Tgt.NvmfDeleteSubsystem(ctx,
				h.ids().legNqn(testSp, legId(1))); err != nil {
				h.t.Fatal(err)
			}
		}, (*pb.SideInfo).GetExportInfo, false},
		{"namespace", func(h *harness) {
			if err := h.opts.Tgt.NvmfSubsystemRemoveNs(ctx,
				h.ids().legNqn(testSp, legId(1)), legNsid); err != nil {
				h.t.Fatal(err)
			}
		}, (*pb.SideInfo).GetExportInfo, false},
		{"listener", func(h *harness) {
			if err := h.opts.Tgt.NvmfSubsystemRemoveListener(ctx,
				h.ids().legNqn(testSp, legId(1)),
				h.srv.listenAddress()); err != nil {
				h.t.Fatal(err)
			}
		}, (*pb.SideInfo).GetExportInfo, false},
		{"host", func(h *harness) {
			if err := h.opts.Tgt.NvmfSubsystemRemoveHost(ctx,
				tgt.NvmfSubsystemRemoveHostParams{
					NQN:  h.ids().legNqn(testSp, legId(1)),
					Host: hostNqn(1)}); err != nil {
				h.t.Fatal(err)
			}
		}, (*pb.SideInfo).GetExportInfo, false},
		{"lvol", func(h *harness) {
			if err := h.opts.Tgt.BdevLvolDelete(ctx,
				h.ids().sideAlias(testSp, sideId(1))); err != nil {
				h.t.Fatal(err)
			}
		}, (*pb.SideInfo).GetSideInfo, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			resend := func() *pb.SyncupSideRequest {
				return h.sideReq(1, true, 0, 1)
			}
			if tc.unprovisioned {
				h.addSides(1)
				h.syncupDn(false, 0)
				resend = func() *pb.SyncupSideRequest {
					return h.sideReq(1, false, 0, 0)
				}
				h.syncupSide(resend(), 0)
			} else {
				h.ready(1, 1)
			}
			tc.breakIt(h)
			got := h.readSide(1)
			if got.GetAgentReply().GetCode() != common.ReplyCodeLeftover ||
				tc.row(got.GetSideInfo()).GetStatus() !=
					pb.ResStatus_RES_STATUS_MISSING {
				t.Errorf("the read %v", got)
			}
			h.syncupSide(resend(), 0)
			if got := h.readSide(1); got.GetAgentReply().GetCode() != 0 {
				t.Errorf("the read after the re-send %v", got)
			}
		})
	}
}

// A read names nothing a re-sent SyncupSide cannot build: a side lvol of
// another size is the side row's error, a subsystem of another identity
// the export row's, the absent lvol of a provisioned side the side row's
// sideLvolMissing, and no read names it.
func TestAReadDoesNotNameWhatAResendCannotBuild(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, harnessOpts{})
	h.addSides(1, 2, 3)
	h.syncupDn(false, 0)
	if _, err := h.opts.Tgt.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{
		LvolName: h.ids().sideLvol(testSp, sideId(1)), SizeInMib: 128,
		LvsName: h.ids().storeName()}); err != nil {
		t.Fatal(err)
	}
	h.syncupSide(h.sideReq(1, true, 0, 0), 0)
	if got := h.readSide(1); got.GetAgentReply().GetCode() != 0 ||
		got.GetSideInfo().GetSideInfo().GetStatus() !=
			pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("a side of another size: %v", got)
	}
	h.syncupSide(h.sideReq(2, false, 0, 0), 0)
	h.makeSub(h.ids().legNqn(testSp, legId(2)), "ffffffffffffffff", "")
	h.syncupSide(h.sideReq(2, true, 0, 0), 0)
	if got := h.readSide(2); got.GetAgentReply().GetCode() != 0 ||
		got.GetSideInfo().GetExportInfo().GetStatus() !=
			pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("an export of another identity: %v", got)
	}
	h.syncupSide(h.sideReq(3, false, 0, 0), 0)
	h.syncupSide(h.sideReq(3, true, 0, 0), 0)
	if err := h.opts.Tgt.NvmfDeleteSubsystem(ctx,
		h.ids().legNqn(testSp, legId(3))); err != nil {
		t.Fatal(err)
	}
	if err := h.opts.Tgt.BdevLvolDelete(ctx,
		h.ids().sideAlias(testSp, sideId(3))); err != nil {
		t.Fatal(err)
	}
	if got := h.readSide(3); got.GetAgentReply().GetCode() != 0 ||
		got.GetSideInfo().GetSideInfo().GetDetails() != sideLvolMissing {
		t.Errorf("a provisioned side without its lvol: %v", got)
	}
}

// A read of the disk node names a disk bdev that is not made, which a
// re-sent SyncupDn makes: here after a restart of dnv_tgt, read by an agent
// whose background work has stopped, so that no rebuild runs before it.
func TestAReadOfTheDiskNodeNamesAMissingDisk(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	st := h.srv.getDn(h.dkey())
	h.shutdown()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	info, res, _ := h.srv.convergeDn(traceCtx("read"), st, false, sweepReport)
	if info.GetDiskInfo().GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
		res.Reply().GetCode() != common.ReplyCodeLeftover {
		t.Errorf("the read %v, %v", info, res.Reply())
	}
}
