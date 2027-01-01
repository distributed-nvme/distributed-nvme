package cnagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A start over a CN-role dnv_tgt accepts it: the start ends, the data plane
// is the process's, the first start saves its instance (tgt-cn), and no
// reply says the data plane restarted.
func TestStartAcceptsTheCnRole(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	if h.s.startup.Starting() {
		t.Fatal("the start did not end")
	}
	inst, refusal := h.s.dp.current()
	if inst != h.fake.Instance() || refusal != "" {
		t.Errorf("data plane %q, refusal %q", inst, refusal)
	}
	saved := &pb.TgtInstance{}
	if err := h.s.store.Load(h.ctx, filepath.Join(h.dir,
		agent.StoreFileTgtCn), saved); err != nil ||
		saved.GetInstance() != h.fake.Instance() {
		t.Errorf("tgt-cn %v %v", saved, err)
	}
	r := h.syncupCn(cnReq(1))
	if r.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("a first start reads a data plane restart")
	}
}

// A start that finds no accepted dnv_tgt waits, answering "starting" with
// the reason: a DN-role process (zero_on_allocate off), an API version the
// agent is not built for, a socket nothing answers. The reply carries the
// refusal, capped (agent.CutAgentText), so the test finds the awaited check
// in the refusal and the refusal in the reply. The process's end ends the
// wait with an error.
func TestStartWaitsForAnAcceptedTgt(t *testing.T) {
	for _, tc := range []struct {
		name string
		fake tgtfake.Options
		dead bool
		want string
	}{
		{"dn role", tgtfake.Options{Role: tgtfake.RoleDN}, false,
			"zero_on_allocate is not true"},
		{"api version", tgtfake.Options{Role: tgtfake.RoleCN, APIVersion: 7},
			false, "api_version 7"},
		{"no answer", tgtfake.Options{Role: tgtfake.RoleCN}, true,
			"does not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{fake: tc.fake, noStart: true})
			if tc.dead {
				h.fake.Stop(false)
			}
			h.s.Prepare(h.ctx)
			done := make(chan error, 1)
			go func() { done <- h.s.Reconcile(h.ctx) }()
			deadline := time.Now().Add(10 * time.Second)
			for {
				r, err := h.s.SyncupCn(context.Background(), cnReq(1))
				if err != nil {
					t.Fatal(err)
				}
				if code(r) != common.ReplyCodeStarting {
					t.Fatalf("code %d while refused", code(r))
				}
				_, refusal := h.s.dp.current()
				details := r.GetAgentReply().GetDetails()
				if strings.Contains(refusal, tc.want) && details ==
					agent.CutAgentText(agent.StartingReply().GetDetails()+
						": "+refusal) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("details %q, refusal %q, want %q", details,
						refusal, tc.want)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := h.s.InspectGrp(context.Background(),
				&pb.InspectGrpRequest{}); status.Code(err) != codes.Unavailable {
				t.Errorf("InspectGrp: %v", err)
			}
			h.cancel()
			if err := <-done; err == nil || !errors.Is(h.ctx.Err(),
				context.Canceled) {
				t.Errorf("reconcile: %v", err)
			}
		})
	}
}

// A start after a restart of dnv_tgt (an instance other than tgt-cn's)
// marks every stamp data_plane_restarted for the process's life; a start
// under the saved instance does not.
func TestStartSeesADataPlaneRestart(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h2 := h.restart()
	if r := h2.syncupCn(cnReq(1)); r.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("a start under the saved instance reads a restart")
	}
	h2.stop()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	h3 := newHarness(t, harnessOpts{dir: h.dir, reuse: h.fake})
	if r := h3.syncupCn(cnReq(2)); !r.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("a start after a dnv_tgt restart reads none")
	}
}

// A restart of dnv_tgt while the agent runs: the next pass sees the new
// instance, accepts it, marks every stamp, and a cntlr whose term file
// names its term under the old instance is lost: every row an error with
// RES_REASON_DATA_PLANE_RESTARTED, no typed field, until a higher term.
func TestRestartWhileRunningLosesTheTerm(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(5, 9, true)
	h.syncupCntlr(req)
	old, _ := h.s.dp.current()
	if err := h.s.saveTerm(h.ctx, req, 9, true, old); err != nil {
		t.Fatal(err)
	}
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	r := h.syncupCntlr(cntlrReq(5, 9, true))
	if !r.GetObsStamp().GetDataPlaneRestarted() {
		t.Error("the stamp does not say the data plane restarted")
	}
	if inst, _ := h.s.dp.current(); inst != h.fake.Instance() {
		t.Errorf("instance %s, want the new %s", inst, h.fake.Instance())
	}
	info := r.GetCntlrInfo()
	rows := info.GetSsIdToSubsystem()[testSs]
	if rows.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		rows.GetReason() != pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("subsystem row %v", rows)
	}
	if len(info.GetNsIdToGateInfo()) != 0 || info.GetTermServed() != 0 {
		t.Errorf("a lost cntlr carries typed fields: %v", info)
	}
	if len(info.GetLegIdToLeg()) != 0 {
		t.Errorf("a lost cntlr reports a primary's stack: %v", info)
	}
	// A higher term is no more lost (the term step writes the term file
	// under the new instance).
	r = h.syncupCntlr(cntlrReq(6, 10, true))
	if row := r.GetCntlrInfo().GetSsIdToSubsystem()[testSs]; row.GetReason() ==
		pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("a higher term is still lost: %v", row)
	}
}

// ValidateOptions refuses what no controller node runs with.
func TestValidateOptions(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	good := Options{Tgt: h.client, TrConf: testTr()}
	if err := ValidateOptions(good); err != nil {
		t.Fatalf("good options: %v", err)
	}
	// A leg source address is an IPv4 or IPv6 address, or none.
	for _, src := range []string{"192.0.2.31", "fd00::31", ""} {
		o := good
		o.LegSrcAddr = src
		if err := ValidateOptions(o); err != nil {
			t.Errorf("leg source address %q: %v", src, err)
		}
	}
	for _, tc := range []struct {
		edit func(*Options)
		want string
	}{
		{func(o *Options) { o.Tgt = nil }, "--tgt-socket"},
		{func(o *Options) { o.TrConf = &pb.NvmeTrConf{TrType: "rdma", AdrFam: "ipv4", TrAddr: "a", TrSvcId: "1"} }, "--tr-type"},
		{func(o *Options) { o.TrConf = &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ib", TrAddr: "a", TrSvcId: "1"} }, "--adr-fam"},
		{func(o *Options) { o.TrConf = &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4"} }, "--tr-addr"},
		{func(o *Options) { o.LegSrcAddr = "cn0" },
			`--leg-src-addr must be an IPv4 or IPv6 address of this node, got "cn0"`},
		{func(o *Options) { o.LegSrcAddr = "192.0.2.31:4420" }, "--leg-src-addr"},
		{func(o *Options) { o.LegSrcAddr = "0.0.0.0" }, "--leg-src-addr"},
	} {
		o := good
		tc.edit(&o)
		if err := ValidateOptions(o); err == nil || !strings.Contains(
			err.Error(), tc.want) {
			t.Errorf("%v, want a refusal naming %s", err, tc.want)
		}
	}
}

// The fence watch runs once the start ends, a round per interval, and the
// process's end stops it.
func TestFenceWatchRunsAfterTheStart(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.fenceInterval = 5 * time.Millisecond
	h.start()
	if !h.s.bg.running(bgFenceWatch) || !h.s.bg.running(bgStoreTest) {
		t.Fatal("the loops do not run")
	}
	h.stop()
	if h.s.bg.running(bgFenceWatch) {
		t.Error("the fence watch outlives the agent")
	}
	if _, err := os.Stat(h.dir); err != nil {
		t.Fatal(err)
	}
}

// A term or made file that does not load keeps the agent starting, with a
// reason that names the file, rather than starting without that guard; a
// person who mends or removes the file lets the start go on.
func TestStartWaitsForItsSafetyFiles(t *testing.T) {
	for _, kind := range []string{"term", "made"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t, harnessOpts{noStart: true})
			path := h.s.nf.LocalStackTermPath(testCluster, testCn, testSp,
				testCntlr)
			if kind == "made" {
				path = h.s.nf.LocalMadePath(testCluster, testCn, testSp)
			}
			if err := os.WriteFile(path, []byte{0xff, 0xff, 0xff}, 0o600); err != nil {
				t.Fatal(err)
			}
			h.s.Prepare(h.ctx)
			done := make(chan error, 1)
			go func() { done <- h.s.Reconcile(h.ctx) }()
			deadline := time.Now().Add(10 * time.Second)
			for {
				r := h.syncupCn(cnReq(1))
				if code(r) != common.ReplyCodeStarting {
					t.Fatalf("code %d with a %s file that does not load", code(r), kind)
				}
				if strings.Contains(r.GetAgentReply().GetDetails(),
					filepath.Base(path)) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("details %q never name %s",
						r.GetAgentReply().GetDetails(), path)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("reconcile: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the start did not go on once the file was gone")
			}
			if code(h.syncupCn(cnReq(1))) == common.ReplyCodeStarting {
				t.Error("still starting")
			}
		})
	}
}

// A start whose converges did not all run completely (a listing that did
// not answer) does not save the instance it ran under: a later agent start
// still reads the data plane restarted. The first complete converge after
// the start saves it.
func TestStartSavesItsInstanceOnlyWhenComplete(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(2, 5, false))
	old := h.fake.Instance()
	h.stop()
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	fault := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet,
		Code: -5})
	h2 := newHarness(t, harnessOpts{dir: h.dir, reuse: h.fake})
	saved := func() string {
		t.Helper()
		rec := &pb.TgtInstance{}
		if err := h2.s.store.Load(h2.ctx, filepath.Join(h2.dir,
			agent.StoreFileTgtCn), rec); err != nil {
			t.Fatal(err)
		}
		return rec.GetInstance()
	}
	if got := saved(); got != old {
		t.Errorf("tgt-cn %q after an incomplete start, want the old %q", got, old)
	}
	fault.Remove()
	h2.syncupCntlr(cntlrReq(3, 5, false))
	if got := saved(); got != h.fake.Instance() {
		t.Errorf("tgt-cn %q after a complete converge, want %q", got,
			h.fake.Instance())
	}
}
