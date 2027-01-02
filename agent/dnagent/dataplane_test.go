package dnagent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// dnInfo is the disk node's latest observation, answered by GetDnInfo.
func (h *harness) dnInfo() *pb.GetDnInfoReply {
	h.t.Helper()
	reply, err := h.srv.GetDnInfo(context.Background(),
		&pb.GetDnInfoRequest{ClusterId: testCluster, DnId: h.dn})
	if err != nil {
		h.t.Fatal(err)
	}
	return reply
}

// A restart of dnv_tgt under a running agent: the next look at the data
// plane sees another instance, every reply's stamp says the data plane
// restarted from then on, and the agent builds every object again from its
// local store, the exports admitting only the pool's stored host; it saves
// the new instance once that converge has ended.
func TestDataPlaneRestart(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	old := h.fake.Instance()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	if h.sub(1) != nil {
		t.Fatal("the restarted fake kept the export")
	}
	// A SyncupDn sees the new instance and wakes the rebuild.
	h.syncupDn(true, 0)
	eventually(t, "the rebuilt export", func() bool {
		sub := h.sub(1)
		return sub != nil && slices.Equal(hostsOf(sub), []string{hostNqn(1)})
	})
	eventually(t, "the saved instance", func() bool {
		saved, restarted, err := h.srv.store.ReadInstance(
			context.Background(), agent.StoreFileTgtDn, h.fake.Instance())
		return err == nil && saved == "" && !restarted
	})
	reply := h.dnInfo()
	if !reply.GetObsStamp().GetDataPlaneRestarted() ||
		reply.GetDnInfo().GetDataPlane().GetInstance() == old {
		t.Errorf("after the restart: %v", reply)
	}
	if rec := h.fenceRec(); rec.GetTerm() != 1 || !rec.GetConfirmed() {
		t.Errorf("record %v", rec)
	}
	// A restart of the agent reads the saved instance: no restart then.
	h.start()
	if h.dnInfo().GetObsStamp().GetDataPlaneRestarted() {
		t.Error("the agent's own restart reads as a data plane restart")
	}
}

// A data plane restart seen at the agent's start (the saved instance is
// another) is reported, and the start builds every object again.
func TestDataPlaneRestartAtStart(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	h.start()
	if !h.dnInfo().GetObsStamp().GetDataPlaneRestarted() {
		t.Error("no restart reported")
	}
	if sub := h.sub(1); sub == nil ||
		!slices.Equal(hostsOf(sub), []string{hostNqn(1)}) {
		t.Errorf("export after the start: %v", sub)
	}
}

// The agent stays starting while its dnv_tgt answers an API version it is
// not built for, or carries another role's settings, or does not answer:
// every reply's code says so and its details name why; GetDnSize answers
// Unavailable. Once a process it accepts answers, the start goes on.
func TestDataPlaneRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts tgtfake.Options
		want string
	}{
		{"api version", tgtfake.Options{Role: tgtfake.RoleDN, APIVersion: 3},
			"api_version 3"},
		{"cn role", tgtfake.Options{Role: tgtfake.RoleCN}, "zero_on_allocate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortDir(t)
			bad := tgtfake.New(tc.opts)
			if err := bad.Start(dir); err != nil {
				t.Fatal(err)
			}
			h := newHarness(t, harnessOpts{fake: bad, media: bad.Media(),
				dir: dir, noStart: true})
			h.srv = NewDnAgentServer(h.opts)
			shorten(h.srv)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h.srv.Prepare(ctx)
			done := make(chan error, 1)
			go func() { done <- h.srv.Reconcile(ctx) }()
			eventually(t, "the refusal", func() bool {
				reply, _ := h.srv.SyncupDn(context.Background(),
					h.dnRequest(false))
				return reply.GetAgentReply().GetCode() ==
					common.ReplyCodeStarting && strings.Contains(
					reply.GetAgentReply().GetDetails(), tc.want)
			})
			if _, err := h.srv.GetDnSize(context.Background(),
				&pb.GetDnSizeRequest{}); err == nil {
				t.Error("GetDnSize answered while starting")
			}
			if len(bad.Mutations()) > 0 {
				t.Errorf("a refused process got %v",
					tgtfake.Methods(bad.Mutations()))
			}
			bad.Close()
			good := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN,
				Media: bad.Media(), SocketName: bad.Name() + ".sock"})
			if err := good.Start(dir); err != nil {
				t.Fatal(err)
			}
			defer good.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if h.srv.starting() {
				t.Error("still starting")
			}
			cancel()
			h.srv.WaitBackground()
		})
	}
}

// A process the running agent does not accept puts it back in the starting
// state, without a new start time; a process it accepts ends that, and the
// agent builds its objects there.
func TestDataPlaneRefusedWhileRunning(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	startTime := h.dnInfo().GetObsStamp().GetAgentStartTime().AsTime()
	h.fake.Close()
	bad := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN, Name: "dn",
		Media: h.media})
	if err := bad.Start(h.dir); err != nil {
		t.Fatal(err)
	}
	h.srv.seeDataPlane(context.Background())
	reply, _ := h.srv.SyncupSide(context.Background(),
		h.sideReq(1, true, 0, 1))
	if reply.GetAgentReply().GetCode() != common.ReplyCodeStarting ||
		!strings.Contains(reply.GetAgentReply().GetDetails(),
			"zero_on_allocate") {
		t.Errorf("on a cn process: %v", reply.GetAgentReply())
	}
	bad.Close()
	good := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN, Name: "dn",
		Media: h.media})
	if err := good.Start(h.dir); err != nil {
		t.Fatal(err)
	}
	h.fake = good
	t.Cleanup(func() { good.Close() })
	eventually(t, "the accepted process", func() bool {
		return !h.srv.starting()
	})
	eventually(t, "the rebuilt export", func() bool {
		return h.sub(1) != nil
	})
	if got := h.dnInfo().GetObsStamp().GetAgentStartTime().AsTime(); !got.Equal(startTime) {
		t.Errorf("start time %v, was %v", got, startTime)
	}
}

// Two disk node agents share one dnv_tgt, each with its own disk, store,
// gRPC port and listener: each builds and sweeps only its own objects, and
// one agent's restart, or its removal of its every side, leaves the other's
// objects untouched.
func TestTwoAgentsOneTgt(t *testing.T) {
	a := newHarness(t, harnessOpts{disk: "diska", port: "4421", dn: 0xd1})
	b := newHarness(t, harnessOpts{disk: "diskb", port: "4422", dn: 0xd2,
		fake: a.fake, media: a.media, dir: a.dir})
	a.ready(1, 1)
	b.ready(2, 1)
	if a.ids().storeName() == b.ids().storeName() {
		t.Fatal("one store name")
	}
	mark := a.callMark()
	b.start()
	for _, c := range a.fake.Calls()[mark:] {
		if c.Mutating() {
			t.Errorf("b's restart sent %s %s", c.Method, c.Params)
		}
	}
	// b's sweep finds a's leg subsystem and side lvol and leaves them.
	b.syncupDn(true, 0)
	if a.sub(1) == nil {
		t.Fatal("b removed a's export")
	}
	b.dropSide(2)
	b.syncupDn(true, 0)
	if a.sub(1) == nil || b.sub(2) != nil {
		t.Errorf("after b's removal: a %v, b %v", a.sub(1), b.sub(2))
	}
	lvols, err := a.opts.Tgt.BdevLvolGetLvols(context.Background(),
		tgt.BdevLvolGetLvolsParams{LvsName: a.ids().storeName()})
	if err != nil || len(lvols) != 1 {
		t.Errorf("a's lvols %v, %v", lvols, err)
	}
	if sub := a.sub(1); len(sub.ListenAddresses) != 1 ||
		sub.ListenAddresses[0].Trsvcid != "4421" {
		t.Errorf("a's export listens at %v", sub.ListenAddresses)
	}
}

// The sweep: an orphan of the disk node waits its grace from its first
// sighting, its reply naming it with the leftover code; once the grace has
// passed a SyncupDn removes it, a read never; a listing that does not answer
// removes nothing.
func TestSweepGraceAndUnansweredListing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.grace = time.Hour
	clock := time.Now()
	h.srv.now = func() time.Time { return clock }
	// The side's file goes, its lvol and export staying, as a lost file
	// leaves them: a removal drops the file last.
	h.shutdown()
	for _, name := range h.storeFiles() {
		if strings.HasPrefix(name, "side-") {
			if err := removeFile(h.opts.LocalStore, name); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.start()
	h.srv.grace = time.Hour
	h.srv.now = func() time.Time { return clock }
	h.dropSide(1)
	reply := h.syncupDn(true, common.ReplyCodeLeftover)
	if !strings.Contains(reply.GetAgentReply().GetDetails(),
		h.ids().legNqn(testSp, legId(1))) || h.sub(1) == nil {
		t.Errorf("in its grace: %v", reply.GetAgentReply())
	}
	clock = clock.Add(2 * time.Hour)
	ref := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfGetSubsystems,
		Code: -5})
	mark := h.callMark()
	h.syncupDn(true, common.ReplyCodeLeftover)
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("an unanswered listing removed %v", m)
	}
	ref.Remove()
	h.srv.roundReads = true
	h.syncupDn(true, 0)
	if h.sub(1) != nil {
		t.Error("the orphan export stays past its grace")
	}
	lvols, _ := h.opts.Tgt.BdevLvolGetLvols(context.Background(),
		tgt.BdevLvolGetLvolsParams{LvsName: h.ids().storeName()})
	if len(lvols) != 0 {
		t.Errorf("orphan lvols %v", lvols)
	}
}

// A pcie disk: GetDnSize reads a probe controller of the drive, detached at
// once, before the disk node exists, and the disk's own controller after;
// the converge attaches the drive by its PCI address.
func TestPcieDisk(t *testing.T) {
	h := newHarness(t, harnessOpts{kind: DiskKindPcie})
	ctx := context.Background()
	mark := h.callMark()
	size, err := h.srv.GetDnSize(ctx, &pb.GetDnSizeRequest{
		ClusterId: testCluster, DnId: testDn})
	if err != nil || size.GetSize() != uint64(testDiskMiB)<<20 {
		t.Fatalf("GetDnSize %v, %v", size, err)
	}
	m := h.mutationsSince(mark)
	if !slices.Equal(m, []string{tgt.MethodBdevNvmeAttachController,
		tgt.MethodBdevNvmeDetachController}) {
		t.Errorf("the probe's calls %v", m)
	}
	var attach tgt.BdevNvmeAttachControllerParams
	h.paramsOf(mark, tgt.MethodBdevNvmeAttachController, &attach)
	if attach.Name != h.srv.nf.ProbeCtrlrName(h.opts.Disk) ||
		attach.Trtype != "PCIe" || attach.Traddr != h.opts.Disk {
		t.Errorf("probe %+v", attach)
	}
	h.addSides(1)
	mark = h.callMark()
	reply := h.syncupDn(false, 0)
	if rowStatus(reply.GetDnInfo().GetLvstoreInfo()) !=
		pb.ResStatus_RES_STATUS_OK {
		t.Errorf("pcie disk node %v", reply.GetDnInfo())
	}
	h.paramsOf(mark, tgt.MethodBdevNvmeAttachController, &attach)
	if attach.Name != h.ids().diskName() || attach.Trtype != "PCIe" {
		t.Errorf("disk attach %+v", attach)
	}
	mark = h.callMark()
	if _, err := h.srv.GetDnSize(ctx, &pb.GetDnSizeRequest{
		ClusterId: testCluster, DnId: testDn}); err != nil {
		t.Fatal(err)
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("GetDnSize of an attached disk changed %v", m)
	}
}

// The block size rule: a disk of 512-byte blocks takes --blk4k, whose
// adapter of 4096-byte blocks carries the store; one without --blk4k is the
// disk row's error naming the option, with no store; --blk4k over a disk of
// 4096-byte blocks is refused; GetDnSize refuses both.
func TestBlockSizeRule(t *testing.T) {
	for _, tc := range []struct {
		name      string
		blk4k     bool
		diskBlock uint32
		ok        bool
		want      string
	}{
		{"512 with blk4k", true, 512, true, ""},
		{"512 without blk4k", false, 512, false, "takes --blk4k"},
		{"4096 with blk4k", true, 4096, false, "--blk4k is for"},
		{"4096", false, 4096, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{kind: DiskKindPcie,
				blk4k: tc.blk4k, diskBlock: tc.diskBlock})
			_, err := h.srv.GetDnSize(context.Background(),
				&pb.GetDnSizeRequest{ClusterId: testCluster, DnId: testDn})
			if (err == nil) != tc.ok {
				t.Errorf("GetDnSize: %v", err)
			}
			mark := h.callMark()
			info := h.syncupDn(false, 0).GetDnInfo()
			disk := info.GetDiskInfo()
			created := slices.Contains(h.methodsSince(mark),
				tgt.MethodBdevLvolCreateLvstore)
			if tc.ok {
				if rowStatus(info.GetLvstoreInfo()) !=
					pb.ResStatus_RES_STATUS_OK || !created {
					t.Errorf("disk %v, store %v", disk, info.GetLvstoreInfo())
				}
				if tc.blk4k {
					st, _ := h.opts.Tgt.GetLvstore(context.Background(),
						h.ids().storeName())
					if st == nil || st.BaseBdev != h.ids().adapterName() {
						t.Errorf("store %v is not on the adapter", st)
					}
				}
				return
			}
			if rowStatus(disk) != pb.ResStatus_RES_STATUS_ERROR ||
				!strings.Contains(disk.GetDetails(), tc.want) || created {
				t.Errorf("disk %v, calls %v", disk, h.methodsSince(mark))
			}
		})
	}
}

// The reads: a check round answers from the latest observation and starts
// a background read, which judges without changing anything and stores what
// it found; a round of a side the agent does not hold answers the unknown
// code.
func TestReadsChangeNothing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	mark := h.callMark()
	reply, info := h.srv.checkDnRound(context.Background(),
		&pb.CheckDnRequest{ClusterId: testCluster, DnId: testDn,
			ShowInfo: true}, nil)
	if reply.GetAgentReply().GetCode() != 0 || info == nil {
		t.Errorf("round %v", reply)
	}
	sreply, sinfo := h.srv.checkSideRound(context.Background(),
		&pb.CheckSideRequest{ClusterId: testCluster, DnId: testDn,
			SidePointer: ptr(1), ShowInfo: true}, nil)
	if sreply.GetAgentReply().GetCode() != 0 || sinfo == nil {
		t.Errorf("side round %v", sreply)
	}
	h.srv.reads.Wait()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("reads changed %v", m)
	}
	side, _ := h.srv.GetSideInfo(context.Background(),
		&pb.GetSideInfoRequest{ClusterId: testCluster, DnId: testDn,
			SidePointer: ptr(1)})
	if rowStatus(side.GetSideInfo().GetExportInfo()) !=
		pb.ResStatus_RES_STATUS_OK || !side.GetSideInfo().GetReady() ||
		side.GetObsStamp().GetObsTime() == nil {
		t.Errorf("side observation %v", side)
	}
	// A read that finds the export without its host reports it missing.
	if err := h.opts.Tgt.NvmfSubsystemRemoveHost(context.Background(),
		tgt.NvmfSubsystemRemoveHostParams{NQN: h.ids().legNqn(testSp,
			legId(1)), Host: hostNqn(1)}); err != nil {
		t.Fatal(err)
	}
	st := h.srv.getSide(sideKey(testCluster, testDn, testSp, sideId(1)))
	h.srv.refreshSide(h.srv.opCtx(context.Background()),
		sideKey(testCluster, testDn, testSp, sideId(1)), st)
	side, _ = h.srv.GetSideInfo(context.Background(),
		&pb.GetSideInfoRequest{ClusterId: testCluster, DnId: testDn,
			SidePointer: ptr(1)})
	if rowStatus(side.GetSideInfo().GetExportInfo()) !=
		pb.ResStatus_RES_STATUS_MISSING {
		t.Errorf("export without its host: %v", side.GetSideInfo())
	}
	unknown, _ := h.srv.checkSideRound(context.Background(),
		&pb.CheckSideRequest{ClusterId: testCluster, DnId: testDn,
			SidePointer: ptr(9)}, nil)
	if unknown.GetAgentReply().GetCode() != common.ReplyCodeUnknownObject {
		t.Errorf("unknown side %v", unknown)
	}
}
