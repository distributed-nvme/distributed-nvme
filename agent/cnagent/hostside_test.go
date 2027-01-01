package cnagent

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The host side's tests (hostside.go, gates.go) drive the steps on passes
// of a cntlr the agent does not hold (hostsidePass): no converge of the
// agent runs them, so each test runs the steps it names alone, on the fake
// dnv_tgt of the harness.

// The harness request's names and identity, as the host side makes them.
const (
	hostsideHost  = "nqn.2026-12.io.test:host"
	hostsideOther = "nqn.2026-12.io.test:old"
	hostsideUuid  = "6b7e2c1a-3f4d-4e5a-8b9c-0d1e2f3a4b5c"
	hostsideNguid = "6b7e2c1a3f4d4e5a8b9c0d1e2f3a4b5c"
	// hostsideBlocks is the gate's size of the harness volume.
	hostsideBlocks = (64 << 20) / common.BlockSize
)

// hostsidePass is a pass of req's cntlr, which the agent does not hold, on
// a state of its own.
func hostsidePass(h *harness, req *pb.SyncupCntlrRequest) *pass {
	return hostsidePassOn(h, req, newCntlrState(req))
}

// hostsidePassOn is a pass of req's cntlr on st, the state its earlier
// passes kept.
func hostsidePassOn(h *harness, req *pb.SyncupCntlrRequest,
	st *cntlrState) *pass {
	st.req.Store(req)
	return h.s.newPass(h.s.passCtx(h.ctx), cntlrKeyOf(req), st)
}

// hostsideGate is the harness namespace's gate.
func hostsideGate(h *harness) string {
	return h.s.nf.GateName(testCluster, testCn, testSp, testNs)
}

// hostsideRow is a row a step wrote in the pass, nil when none did.
func hostsideRow(p *pass, kind string, id uint64) *rowEntry {
	p.rows.mu.Lock()
	defer p.rows.mu.Unlock()
	return p.rows.rows[fmt.Sprintf("%s.%d", kind, id)]
}

// hostsideWant fails the test unless the step wrote the row with status
// and details holding text.
func hostsideWant(t *testing.T, p *pass, kind string, id uint64,
	status pb.ResStatus, text string) {
	t.Helper()
	e := hostsideRow(p, kind, id)
	if e == nil {
		t.Fatalf("no %s row %d, want %v %q", kind, id, status, text)
	}
	if e.status != status || !strings.Contains(e.details, text) {
		t.Fatalf("%s row %d: %v %q, want %v %q", kind, id, e.status,
			e.details, status, text)
	}
}

// hostsideBase makes a bdev of size bytes that a gate takes as its base,
// with no volatile write cache: a mirror over an aio leg.
func hostsideBase(t *testing.T, h *harness, name string, size uint64) {
	t.Helper()
	hostsideMirror(t, h, name, "hs-"+name, 1, size)
}

// hostsideMirror makes mirror name of size bytes over an aio leg, in lease
// group at term.
func hostsideMirror(t *testing.T, h *harness, name, group string, term,
	size uint64) {
	t.Helper()
	leg := name + "-leg"
	h.fake.Media().AddFile("/"+leg, size+1<<20, common.BlockSize)
	if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
		Name: leg, Filename: "/" + leg}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.DnvMirrorCreate(h.ctx, tgt.DnvMirrorCreateParams{
		Name: name, Legs: []string{leg}, RegionSize: 4096, Term: term,
		LeaseGroup: group, Size: size}); err != nil {
		t.Fatal(err)
	}
}

// hostsideBuilt builds the host side of req (step 4) and answers a fresh
// pass of it on the same state.
func hostsideBuilt(t *testing.T, h *harness,
	req *pb.SyncupCntlrRequest) *pass {
	t.Helper()
	st := newCntlrState(req)
	p := hostsidePassOn(h, req, st)
	if ready := p.hostSide(req.GetCntlr().GetPrimary()); len(ready) != 1 {
		t.Fatalf("ready %v", ready)
	}
	return hostsidePassOn(h, req, st)
}

// hostsideGateStatus is a gate's status on the fake.
func hostsideGateStatus(t *testing.T, h *harness, name string) *tgt.GateStatus {
	t.Helper()
	g, err := h.client.GetGate(h.ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// hostsideAnaOf is the ANA state of group grp at the agent's listener of
// the harness subsystem, "" when there is none.
func hostsideAnaOf(t *testing.T, h *harness, grp uint32) string {
	t.Helper()
	ls, err := h.client.NvmfSubsystemGetListeners(h.ctx, testNqn)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.Address.Traddr != "127.0.0.1" || l.Address.Trsvcid != "4420" {
			continue
		}
		for _, a := range l.AnaStates {
			if a.AnaGroup == grp {
				return a.AnaState
			}
		}
	}
	return ""
}

// Step 4 makes the subsystem (serial, model dnv, the slot's cntlid range,
// ANA reporting, four namespaces), the namespace's gate (no base, hold on
// error for the pool's hold, ANA Inaccessible, the queue limit; on the
// primary the pool's lease group at the term), the namespace (nsid and ANA
// group the index, the request's identity), the agent's listener with
// every group inaccessible, and the hosts; a second pass changes nothing.
func TestHostsideBuildsTheHostSide(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary bool
		slot    uint32
		lo, hi  uint16
	}{
		{"primary", true, 0, 10000, 14999},
		{"standby", false, 0, 10000, 14999},
		{"slot 2", true, 2, 20000, 24999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, tc.primary)
			req.Cntlr.CntlidSlot = tc.slot
			p := hostsidePass(h, req)
			ready := p.hostSide(tc.primary)
			if len(ready) != 1 || ready[0].ns.GetNsId() != testNs {
				t.Fatalf("ready %v", ready)
			}
			sub, err := h.client.GetSubsystem(h.ctx, testNqn)
			if err != nil || sub == nil {
				t.Fatalf("subsystem %v %v", sub, err)
			}
			gate := hostsideGate(h)
			if sub.SerialNumber != common.NvmeSerial(testSs) ||
				sub.ModelNumber != common.NvmeModel || sub.AllowAnyHost ||
				sub.MinCntlid != tc.lo || sub.MaxCntlid != tc.hi ||
				sub.MaxNamespaces != common.MaxNsCntPerSs ||
				len(sub.Hosts) != 1 || sub.Hosts[0].NQN != hostsideHost {
				t.Errorf("subsystem %+v", sub)
			}
			if len(sub.Namespaces) != 1 || sub.Namespaces[0].Nsid != 1 ||
				sub.Namespaces[0].BdevName != gate ||
				sub.Namespaces[0].Anagrpid != 1 ||
				!sameHex(sub.Namespaces[0].UUID, hostsideUuid) ||
				!sameHex(sub.Namespaces[0].Nguid, hostsideNguid) {
				t.Errorf("namespaces %+v", sub.Namespaces)
			}
			g := hostsideGateStatus(t, h, gate)
			if g.State != tgt.GateNoBase || g.NumBlocks != hostsideBlocks ||
				g.BlockSize != common.BlockSize ||
				!sameHex(g.UUID, hostsideUuid) || !g.HoldOnError.Enabled ||
				g.HoldOnError.DeadlineMs != 10000 ||
				g.HoldOnError.Sc != gateHoldSc ||
				g.QueueLimit != gateQueueLimit {
				t.Errorf("gate %+v", g)
			}
			group := h.s.nf.LeaseGroupName(testCluster, testSp)
			switch {
			case tc.primary && (g.Lease == nil || g.Lease.Group != group ||
				g.Lease.Term != 5):
				t.Errorf("a primary's gate lease %+v", g.Lease)
			case !tc.primary && g.Lease != nil:
				t.Errorf("a standby's gate lease %+v", g.Lease)
			}
			if got := hostsideAnaOf(t, h, 1); got != anaInaccessible {
				t.Errorf("ANA group 1 %q", got)
			}
			info := p.finish()
			for what, row := range map[string]*pb.ResInfo{
				"subsystem": info.GetSsIdToSubsystem()[testSs],
				"namespace": info.GetNsIdToNamespace()[testNs],
				"gate":      info.GetNsIdToGate()[testNs],
			} {
				if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
					t.Errorf("%s row %v", what, row)
				}
			}

			h.fake.ResetCalls()
			if ready := hostsidePass(h, req).hostSide(tc.primary); len(ready) != 1 {
				t.Errorf("again: ready %v", ready)
			}
			if m := h.fake.Mutations(); len(m) != 0 {
				t.Errorf("a pass over a built host side changed %v",
					tgtfake.Methods(m))
			}
		})
	}
}

// No layer of the subsystem (SP_LEVEL_DISABLE): step 4 builds nothing.
func TestHostsideBuildsNothingWithoutTheLayer(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := cntlrReq(2, 5, true)
	req.SpLevel = pb.SpLevel_SP_LEVEL_DISABLE
	h.fake.ResetCalls()
	if ready := hostsidePass(h, req).hostSide(true); ready != nil {
		t.Errorf("ready %v", ready)
	}
	if m := h.fake.Mutations(); len(m) != 0 {
		t.Errorf("changed %v", tgtfake.Methods(m))
	}
}

// A subsystem of the NQN that is not dnv's (another model, or any host
// allowed) is an error row and is never touched: no gate, no namespace.
func TestHostsideRefusesAForeignSubsystem(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model string
		any   bool
	}{
		{"another model", "other", false},
		{"any host", common.NvmeModel, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			if err := h.client.NvmfCreateSubsystem(h.ctx,
				tgt.NvmfCreateSubsystemParams{NQN: testNqn,
					SerialNumber: common.NvmeSerial(testSs), ModelNumber: tc.model,
					AllowAnyHost: tc.any, MinCntlid: 10000, MaxCntlid: 14999,
				}); err != nil {
				t.Fatal(err)
			}
			h.fake.ResetCalls()
			p := hostsidePass(h, cntlrReq(2, 5, true))
			if ready := p.hostSide(true); len(ready) != 0 {
				t.Errorf("ready %v", ready)
			}
			hostsideWant(t, p, "ss", testSs, pb.ResStatus_RES_STATUS_ERROR,
				"foreign")
			if m := h.fake.Mutations(); len(m) != 0 {
				t.Errorf("changed %v", tgtfake.Methods(m))
			}
		})
	}
}

// A subsystem of the NQN whose serial or cntlid range differs is deleted
// and made again while its gates are idle, and left alone with a pending
// row while a gate holds IO.
func TestHostsideMakesTheSubsystemAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		serial string
		lo, hi uint16
		busy   bool
	}{
		{"serial", common.NvmeSerial(0x77), 10000, 14999, false},
		{"cntlid", common.NvmeSerial(testSs), 15000, 19999, false},
		{"busy gate", common.NvmeSerial(0x77), 10000, 14999, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			if err := h.client.NvmfCreateSubsystem(h.ctx,
				tgt.NvmfCreateSubsystemParams{NQN: testNqn,
					SerialNumber: tc.serial, ModelNumber: common.NvmeModel,
					AnaReporting: true, MaxNamespaces: 4, MinCntlid: tc.lo,
					MaxCntlid: tc.hi}); err != nil {
				t.Fatal(err)
			}
			gate := hostsideGate(h)
			if tc.busy {
				hostsideBase(t, h, "hsbase", 64<<20)
				if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
					Name: gate, NumBlocks: hostsideBlocks, UUID: hostsideUuid,
					Base: "hsbase"}); err != nil {
					t.Fatal(err)
				}
				if _, err := h.client.NvmfSubsystemAddNs(h.ctx,
					tgt.NvmfSubsystemAddNsParams{NQN: testNqn,
						Namespace: tgt.NvmfNamespaceParams{BdevName: gate,
							Nsid: 1}}); err != nil {
					t.Fatal(err)
				}
				if err := h.fake.FailGateIO(gate, 3, 0); err != nil {
					t.Fatal(err)
				}
			}
			p := hostsidePass(h, cntlrReq(2, 5, true))
			ready := p.hostSide(true)
			sub, _ := h.client.GetSubsystem(h.ctx, testNqn)
			if tc.busy {
				hostsideWant(t, p, "ss", testSs, pb.ResStatus_RES_STATUS_PENDING,
					"hold IO")
				if len(ready) != 0 || sub.SerialNumber != tc.serial {
					t.Errorf("ready %v, subsystem %+v", ready, sub)
				}
				return
			}
			if len(ready) != 1 || sub.SerialNumber != common.NvmeSerial(testSs) ||
				sub.MinCntlid != 10000 || sub.MaxCntlid != 14999 {
				t.Errorf("ready %v, subsystem %+v", ready, sub)
			}
		})
	}
}

// A namespace or a gate that stands with another identity, or a namespace
// whose volume the request lacks, is an error row and is not touched.
func TestHostsideNamespaceConflicts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, h *harness, req *pb.SyncupCntlrRequest)
		kind  string
		text  string
	}{
		{"nsid of another bdev", func(t *testing.T, h *harness,
			req *pb.SyncupCntlrRequest) {
			hostsideBuilt(t, h, req)
			if err := h.client.NvmfSubsystemRemoveNs(h.ctx, testNqn, 1); err != nil {
				t.Fatal(err)
			}
			hostsideBase(t, h, "hsother", 64<<20)
			if _, err := h.client.NvmfSubsystemAddNs(h.ctx,
				tgt.NvmfSubsystemAddNsParams{NQN: testNqn,
					Namespace: tgt.NvmfNamespaceParams{BdevName: "hsother",
						Nsid: 1}}); err != nil {
				t.Fatal(err)
			}
		}, "ns", "hsother"},
		{"namespace of another uuid", func(t *testing.T, h *harness,
			req *pb.SyncupCntlrRequest) {
			hostsideBuilt(t, h, req)
			if err := h.client.NvmfSubsystemRemoveNs(h.ctx, testNqn, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := h.client.NvmfSubsystemAddNs(h.ctx,
				tgt.NvmfSubsystemAddNsParams{NQN: testNqn,
					Namespace: tgt.NvmfNamespaceParams{BdevName: hostsideGate(h),
						Nsid: 1, Anagrpid: 1,
						UUID: "11111111-2222-4333-8444-555555555555"}}); err != nil {
				t.Fatal(err)
			}
		}, "ns", "uuid"},
		{"gate of another uuid", func(t *testing.T, h *harness,
			req *pb.SyncupCntlrRequest) {
			if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
				Name: hostsideGate(h), NumBlocks: hostsideBlocks,
				UUID: "11111111-2222-4333-8444-555555555555"}); err != nil {
				t.Fatal(err)
			}
		}, "gate", "another identity"},
		{"gate of another size", func(t *testing.T, h *harness,
			req *pb.SyncupCntlrRequest) {
			if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
				Name: hostsideGate(h), NumBlocks: 16, UUID: hostsideUuid}); err != nil {
				t.Fatal(err)
			}
		}, "gate", "num_blocks"},
		{"volume not in the request", func(t *testing.T, h *harness,
			req *pb.SyncupCntlrRequest) {
			req.TdList = nil
		}, "gate", "lacks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, false)
			tc.setup(t, h, req)
			h.fake.ResetCalls()
			p := hostsidePass(h, req)
			if ready := p.hostSide(false); len(ready) != 0 {
				t.Errorf("ready %v", ready)
			}
			hostsideWant(t, p, tc.kind, testNs, pb.ResStatus_RES_STATUS_ERROR,
				tc.text)
			for _, c := range h.fake.Mutations() {
				if strings.HasPrefix(c.Method, "dnv_gate") ||
					strings.Contains(c.Method, "_ns") {
					t.Errorf("touched: %s %s", c.Method, c.Params)
				}
			}
		})
	}
}

// A bdev of another name that carries the namespace's uuid (SPDK registers
// no second bdev of one uuid): the gate's row is a failed step's ERROR that
// names the bdev, the verdict names it, and no dnv_gate_create is sent; once
// that bdev is gone the next pass makes the gate. A create that answers
// EEXIST because the bdev came after the pass's listing names it too.
func TestHostsideGateUuidInUse(t *testing.T) {
	const text = "another bdev of this node carries the uuid"
	dupFile := func(t *testing.T, h *harness) {
		t.Helper()
		h.fake.Media().AddFile("/hsdup", 8<<20, common.BlockSize)
	}
	wantRow := func(t *testing.T, p *pass, also string) {
		t.Helper()
		hostsideWant(t, p, "gate", testNs, pb.ResStatus_RES_STATUS_ERROR, text)
		e := hostsideRow(p, "gate", testNs)
		if !e.failed || !strings.Contains(e.details, "hsdup") ||
			!strings.Contains(e.details, also) {
			t.Fatalf("gate row %+v, want a failed step's row naming hsdup "+
				"and %q", e, also)
		}
		p.nameFailedSteps()
		if d := p.sweep.Reply().GetDetails(); !strings.Contains(d, text) {
			t.Errorf("the verdict %q does not name the gate's row", d)
		}
	}
	for _, primary := range []bool{true, false} {
		t.Run(fmt.Sprintf("primary %v", primary), func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			dupFile(t, h)
			if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
				Name: "hsdup", Filename: "/hsdup",
				UUID: strings.ToUpper(hostsideUuid)}); err != nil {
				t.Fatal(err)
			}
			req := cntlrReq(2, 5, primary)
			h.fake.ResetCalls()
			p := hostsidePass(h, req)
			if ready := p.hostSide(primary); len(ready) != 0 {
				t.Errorf("ready %v", ready)
			}
			wantRow(t, p, hostsideUuid)
			for _, c := range h.fake.Calls() {
				if c.Method == tgt.MethodDnvGateCreate {
					t.Fatalf("a gate create over a uuid in use: %s", c.Params)
				}
			}

			if err := h.client.BdevAioDelete(h.ctx, "hsdup"); err != nil {
				t.Fatal(err)
			}
			p = hostsidePass(h, req)
			if ready := p.hostSide(primary); len(ready) != 1 {
				t.Fatalf("ready %v once the bdev is gone", ready)
			}
			if row := p.finish().GetNsIdToGate()[testNs]; row.GetStatus() !=
				pb.ResStatus_RES_STATUS_OK {
				t.Errorf("gate row %v once the bdev is gone", row)
			}
			if g := hostsideGateStatus(t, h, hostsideGate(h)); g == nil ||
				!sameHex(g.UUID, hostsideUuid) {
				t.Errorf("gate %+v", g)
			}
		})
	}
	t.Run("after the listing", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		dupFile(t, h)
		p := hostsidePass(h, cntlrReq(2, 5, true))
		if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
			Name: "hsdup", Filename: "/hsdup", UUID: hostsideUuid}); err != nil {
			t.Fatal(err)
		}
		if ready := p.hostSide(true); len(ready) != 0 {
			t.Errorf("ready %v", ready)
		}
		wantRow(t, p, "File exists")
	})
}

// On the primary each gate follows the pool's lease group at the request's
// term: a gate of an earlier term is moved to it; a lost lease is an error
// row and the namespace is not ready.
func TestHostsideFollowsTheLease(t *testing.T) {
	group := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	t.Run("earlier term", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		hostsideBuilt(t, h, cntlrReq(2, 5, true))
		p := hostsidePass(h, cntlrReq(3, 7, true))
		if ready := p.hostSide(true); len(ready) != 1 {
			t.Fatalf("ready %v", ready)
		}
		g := hostsideGateStatus(t, h, hostsideGate(h))
		if g.Lease == nil || g.Lease.Group != group || g.Lease.Term != 7 {
			t.Errorf("lease %+v", g.Lease)
		}
	})
	t.Run("lost", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		hostsideMirror(t, h, "hslease", group, 5, 16<<20)
		if err := h.fake.LoseLease("hslease"); err != nil {
			t.Fatal(err)
		}
		p := hostsidePass(h, cntlrReq(2, 5, true))
		if ready := p.hostSide(true); len(ready) != 0 {
			t.Errorf("ready %v", ready)
		}
		hostsideWant(t, p, "gate", testNs, pb.ResStatus_RES_STATUS_ERROR,
			"lost")
	})
}

// A host-facing NQN that two held requests name is built by its owner
// alone: the other cntlr's step 4 builds nothing under it.
func TestHostsideSharedNqnBuildsTheOwnerAlone(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	a := cntlrReq(2, 5, false)
	b := cntlrReq(2, 5, false)
	b.CntlrPointer = testPtr(testSp+1, testCntlr+1)
	b.NqnToSubsystem[testNqn].SsId = 0x99
	b.NqnToSubsystem[testNqn].Serial = common.NvmeSerial(0x99)
	b.NqnToSubsystem[testNqn].NsList[0].NsId = 0x98
	h.s.putCntlr(cntlrKeyOf(a), newCntlrState(a))
	h.s.putCntlr(cntlrKeyOf(b), newCntlrState(b))
	owner, other := a, b
	if cntlrKeyOf(b) < cntlrKeyOf(a) {
		owner, other = b, a
	}
	h.fake.ResetCalls()
	if ready := hostsidePass(h, other).hostSide(false); len(ready) != 0 {
		t.Errorf("the other cntlr's ready %v", ready)
	}
	if m := h.fake.Mutations(); len(m) != 0 {
		t.Errorf("the other cntlr changed %v", tgtfake.Methods(m))
	}
	if ready := hostsidePass(h, owner).hostSide(false); len(ready) != 1 {
		t.Errorf("the owner's ready %v", ready)
	}
}

// The hosts: a missing one is added; an extra one is removed while every
// gate of the subsystem is idle, and kept with a pending row while a gate
// holds IO.
func TestHostsideHosts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extra  bool
		busy   bool
		want   []string
		status pb.ResStatus
	}{
		{"missing", false, false, []string{hostsideHost}, pb.ResStatus_RES_STATUS_UNKNOWN},
		{"extra", true, false, []string{hostsideHost}, pb.ResStatus_RES_STATUS_UNKNOWN},
		{"extra, busy gate", true, true, []string{hostsideOther, hostsideHost},
			pb.ResStatus_RES_STATUS_PENDING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			if tc.extra {
				hostsideBuilt(t, h, req)
				if err := h.client.NvmfSubsystemAddHost(h.ctx, testNqn,
					hostsideOther); err != nil {
					t.Fatal(err)
				}
			}
			if tc.busy {
				hostsideBase(t, h, "hsbase", 64<<20)
				if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
					Name: hostsideGate(h), Base: "hsbase"}); err != nil {
					t.Fatal(err)
				}
				if err := h.fake.FailGateIO(hostsideGate(h), 3, 0); err != nil {
					t.Fatal(err)
				}
			}
			p := hostsidePass(h, req)
			p.hostSide(true)
			sub, _ := h.client.GetSubsystem(h.ctx, testNqn)
			var got []string
			for _, x := range sub.Hosts {
				got = append(got, x.NQN)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("hosts %v, want %v", got, tc.want)
			}
			e := hostsideRow(p, "ss", testSs)
			switch {
			case tc.status == pb.ResStatus_RES_STATUS_UNKNOWN && e != nil:
				t.Errorf("row %+v", e)
			case tc.status != pb.ResStatus_RES_STATUS_UNKNOWN &&
				(e == nil || e.status != tc.status):
				t.Errorf("row %+v, want %v", e, tc.status)
			}
		})
	}
}

// A host removal whose controllers outlive the poll in the call leaves the
// subsystem's row pending and hands the rest to a waiter of the subsystem
// and host, whose running keeps the row pending in the next passes; the
// waiter ends when the controllers are gone, or at its bound, 120 s after
// the removal began.
func TestHostsideHostRemovalWaits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound bool
	}{
		{"controllers gone", false},
		{"bound", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			hostsideBuilt(t, h, req)
			if err := h.client.NvmfSubsystemAddHost(h.ctx, testNqn,
				hostsideOther); err != nil {
				t.Fatal(err)
			}
			// The host's controller hangs on an IO: it stays until drained.
			if _, err := h.fake.ConnectHost(testNqn, tgtfake.HostConn{
				HostNQN: hostsideOther, Traddr: "127.0.0.1", Trsvcid: "4420",
				Sticky: true}); err != nil {
				t.Fatal(err)
			}
			// dnv_tgt answers the removal's timeout while the poll in the
			// call has used its time.
			hold := tgtfake.NewHold()
			h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodNvmfSubsystemRemoveHost, Times: 1, Hold: hold,
				Code: tgt.CodeInternalError, Message: tgtfake.MsgRemoveHostTimeout,
			})
			p := hostsidePass(h, req)
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.hostSide(true)
			}()
			<-hold.Reached()
			h.clock.advance(common.InCallPollBound)
			hold.Release()
			<-done
			hostsideWant(t, p, "ss", testSs, pb.ResStatus_RES_STATUS_PENDING,
				"controllers remain")
			key := waitKeyRemoveHost(testNqn, hostsideOther)
			if !h.s.waiting(testKey, key) {
				t.Fatal("no waiter of the removal")
			}
			// The host is off the list, its controller stays: the next pass
			// reads the removal as waiting.
			if err := h.client.NvmfSubsystemRemoveHost(h.ctx,
				tgt.NvmfSubsystemRemoveHostParams{NQN: testNqn,
					Host: hostsideOther, TimeoutMs: 1}); !tgt.IsRemoveHostTimeout(err) {
				t.Fatalf("remove host: %v", err)
			}
			p2 := hostsidePass(h, req)
			p2.hostSide(true)
			hostsideWant(t, p2, "ss", testSs, pb.ResStatus_RES_STATUS_PENDING,
				hostsideOther)

			if tc.bound {
				h.clock.advance(common.BackgroundPollBound)
			} else if err := h.fake.DrainHosts(); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(5 * time.Second); h.s.waiting(testKey, key); {
				if time.Now().After(end) {
					t.Fatal("the waiter does not end")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if tc.bound {
				return
			}
			p3 := hostsidePass(h, req)
			p3.hostSide(true)
			if e := hostsideRow(p3, "ss", testSs); e != nil {
				t.Errorf("row after the removal %+v", e)
			}
			sub, _ := h.client.GetSubsystem(h.ctx, testNqn)
			if len(sub.Hosts) != 1 || sub.Hosts[0].NQN != hostsideHost {
				t.Errorf("hosts %+v", sub.Hosts)
			}
		})
	}
}

// setAna moves each namespace's group at the agent's listener to the state
// wanted as it differs; a group already there, or a subsystem with no
// listener of the agent, is not moved; a move that fails is an error row
// when optimized is wanted and an OK row with RES_REASON_DIFFERS when not.
func TestHostsideSetAna(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to string
		fail     bool
		calls    int
		status   pb.ResStatus
		reason   pb.ResReason
	}{
		{"to optimized", anaInaccessible, anaOptimized, false, 1,
			pb.ResStatus_RES_STATUS_UNKNOWN, 0},
		{"to inaccessible", anaOptimized, anaInaccessible, false, 1,
			pb.ResStatus_RES_STATUS_UNKNOWN, 0},
		{"equal", anaInaccessible, anaInaccessible, false, 0,
			pb.ResStatus_RES_STATUS_UNKNOWN, 0},
		{"optimized fails", anaInaccessible, anaOptimized, true, 1,
			pb.ResStatus_RES_STATUS_ERROR, 0},
		{"inaccessible fails", anaOptimized, anaInaccessible, true, 1,
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_DIFFERS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.makeHostSide(tc.from)
			if tc.fail {
				h.fake.AddFault(tgtfake.Fault{
					Method: tgt.MethodNvmfSubsystemListenerSetAnaState,
					Code:   tgt.CodeInternalError})
			}
			req := cntlrReq(2, 5, true)
			p := hostsidePass(h, req)
			h.fake.ResetCalls()
			p.setAna(nsRefs(req), tc.to)
			if n := len(h.fake.Mutations()); n != tc.calls {
				t.Errorf("%d calls, want %d", n, tc.calls)
			}
			want := tc.to
			if tc.fail {
				want = tc.from
			}
			if got := hostsideAnaOf(t, h, 1); got != want {
				t.Errorf("ANA %q, want %q", got, want)
			}
			e := hostsideRow(p, "ns", testNs)
			switch {
			case tc.status == pb.ResStatus_RES_STATUS_UNKNOWN && e != nil:
				t.Errorf("row %+v", e)
			case tc.status != pb.ResStatus_RES_STATUS_UNKNOWN && (e == nil ||
				e.status != tc.status || e.reason != tc.reason):
				t.Errorf("row %+v, want %v %v", e, tc.status, tc.reason)
			}
		})
	}
	t.Run("no listener", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		req := cntlrReq(2, 5, true)
		if err := h.client.NvmfCreateSubsystem(h.ctx, tgt.NvmfCreateSubsystemParams{
			NQN: testNqn, SerialNumber: common.NvmeSerial(testSs),
			ModelNumber: common.NvmeModel, AnaReporting: true}); err != nil {
			t.Fatal(err)
		}
		h.fake.ResetCalls()
		hostsidePass(h, req).setAna(nsRefs(req), anaOptimized)
		if m := h.fake.Mutations(); len(m) != 0 {
			t.Errorf("changed %v", tgtfake.Methods(m))
		}
	})
}

// The park: a parked gate goes to fail_all with ANA Inaccessible and is
// drained (a suspend with action resume, then a resume) when it has a base,
// then recorded drained at the request's revision; one with no base, or
// suspended, has nothing in flight; one drained under an earlier request
// and in fail_all since is recorded with no drain; a drain that does not
// end is a pending row and records nothing.
func TestHostsideParkGates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		base    bool
		suspend bool
		earlier bool
		timeout bool
		methods []string
		drained bool
	}{
		{"active", true, false, false, false, []string{
			tgt.MethodDnvGateSetMode, tgt.MethodDnvGateSuspend,
			tgt.MethodDnvGateResume}, true},
		{"no base", false, false, false, false, []string{
			tgt.MethodDnvGateSetMode}, true},
		{"suspended", true, true, false, false, []string{
			tgt.MethodDnvGateSetMode}, true},
		{"drained earlier", true, false, true, false, nil, true},
		{"drain does not end", true, false, false, true, []string{
			tgt.MethodDnvGateSetMode, tgt.MethodDnvGateSuspend}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
			p := hostsideBuilt(t, h, req)
			gate := hostsideGate(h)
			if tc.base {
				hostsideBase(t, h, "hsbase", 64<<20)
				if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
					Name: gate, Base: "hsbase"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.suspend {
				if _, err := h.client.DnvGateSuspend(h.ctx, tgt.DnvGateSuspendParams{
					Name: gate, DeadlineMs: 20000,
					Action: tgt.GateActionResume}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.earlier {
				if err := h.client.DnvGateSetMode(h.ctx, tgt.DnvGateSetModeParams{
					Name: gate, Mode: tgt.GateModeFailAll,
					NvmeSct: tgt.Ptr(uint32(3)), NvmeSc: tgt.Ptr(uint32(2))}); err != nil {
					t.Fatal(err)
				}
				p.st.drained[testNs] = 1
			}
			if tc.timeout {
				h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateSuspend,
					Code: -int(syscall.ETIMEDOUT)})
			}
			p = hostsidePassOn(h, req, p.st)
			p.parked = []nsRef{nsRefs(req)[0]}
			h.fake.ResetCalls()
			p.parkGates()
			if got := tgtfake.Methods(h.fake.Mutations()); strings.Join(got, ",") !=
				strings.Join(tc.methods, ",") {
				t.Errorf("calls %v, want %v", got, tc.methods)
			}
			g := hostsideGateStatus(t, h, gate)
			if g.Mode.Mode != tgt.GateModeFailAll || g.Mode.NvmeSct == nil ||
				*g.Mode.NvmeSct != anaSct || *g.Mode.NvmeSc != anaSc {
				t.Errorf("mode %+v", g.Mode)
			}
			if got := p.st.drained[testNs] == req.GetRevision(); got != tc.drained {
				t.Errorf("drained %t (%d), want %t", got, p.st.drained[testNs],
					tc.drained)
			}
			if tc.timeout {
				hostsideWant(t, p, "gate", testNs, pb.ResStatus_RES_STATUS_PENDING,
					"drain")
			}
			if tc.drained {
				info := p.finish()
				if gi := info.GetNsIdToGateInfo()[testNs]; !gi.GetParkedDrained() {
					t.Errorf("gate info %v", gi)
				}
			}
		})
	}
}

// Step 14 moves to optimized the groups of the namespaces step 12 attached
// and not parked; a pass that ran no step 12 (a waiter's commit) takes the
// gates the node lists active on a base under the term's lease.
func TestHostsideOptimize(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attached bool
		parked   bool
		base     bool
		want     string
	}{
		{"attached", true, false, true, anaOptimized},
		{"parked", true, true, true, anaInaccessible},
		{"from the node", false, false, true, anaOptimized},
		{"from the node, no base", false, false, false, anaInaccessible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			req.NqnToSubsystem[testNqn].NsList[0].Suspended = tc.parked
			hostsideBuilt(t, h, req)
			if tc.base {
				hostsideBase(t, h, "hsbase", 64<<20)
				if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
					Name: hostsideGate(h), Base: "hsbase"}); err != nil {
					t.Fatal(err)
				}
			}
			p := hostsidePass(h, req)
			if tc.attached {
				p.attached = nsRefs(req)
			}
			p.optimize()
			if got := hostsideAnaOf(t, h, 1); got != tc.want {
				t.Errorf("ANA %q, want %q", got, tc.want)
			}
		})
	}
}

// A subsystem goes once its gates are idle, with a pending row while one
// holds IO; a gate's namespaces go the same way.
func TestHostsideDeleteSubsystemAndNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name string
		busy bool
	}{
		{"idle", false},
		{"busy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			p := hostsideBuilt(t, h, req)
			gate := hostsideGate(h)
			if tc.busy {
				hostsideBase(t, h, "hsbase", 64<<20)
				if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
					Name: gate, Base: "hsbase"}); err != nil {
					t.Fatal(err)
				}
				if err := h.fake.FailGateIO(gate, 3, 0); err != nil {
					t.Fatal(err)
				}
				p = hostsidePassOn(h, req, p.st)
			}
			if got := p.removeNamespacesOf(gate); got == tc.busy {
				t.Errorf("namespaces removed %t", got)
			}
			sub, _ := h.client.GetSubsystem(h.ctx, testNqn)
			if (len(sub.Namespaces) == 0) == tc.busy {
				t.Errorf("namespaces %+v", sub.Namespaces)
			}
			if got := p.deleteSubsystem(testNqn); got == tc.busy {
				t.Errorf("subsystem deleted %t", got)
			}
			sub, _ = h.client.GetSubsystem(h.ctx, testNqn)
			if (sub == nil) == tc.busy {
				t.Errorf("subsystem %+v", sub)
			}
			if tc.busy {
				hostsideWant(t, p, "ss", testSs, pb.ResStatus_RES_STATUS_PENDING,
					"hold IO")
				hostsideWant(t, p, "gate", testNs, pb.ResStatus_RES_STATUS_PENDING,
					"holds IO")
			}
		})
	}
}

// The effective park: a namespace is parked by its suspended flag or by a
// transfer with auto_suspend that names it, and a clone with auto_resume
// into its volume makes it serve whatever the other two say, unless the
// clone is latched for deletion: the request keeps such a clone until its
// record goes (CN52), and it unparks nothing.
func TestHostsideEffectivePark(t *testing.T) {
	ns := func(req *pb.SyncupCntlrRequest) *pb.Namespace {
		return req.GetNqnToSubsystem()[testNqn].GetNsList()[0]
	}
	xfer := func(auto bool, idx uint32) *pb.Transfer {
		return &pb.Transfer{XferId: 0x77, OriNqn: testNqn, OriNsIdx: idx,
			AutoSuspend: auto}
	}
	clone := func(auto bool) *pb.Clone {
		return &pb.Clone{CloneId: 0x78, DstTdId: testTd, AutoResume: auto}
	}
	for _, tc := range []struct {
		name      string
		suspended bool
		xfer      *pb.Transfer
		clone     *pb.Clone
		want      bool
	}{
		{"serving", false, nil, nil, false},
		{"suspended", true, nil, nil, true},
		{"an auto_suspend transfer", false, xfer(true, 1), nil, true},
		{"a transfer without auto_suspend", false, xfer(false, 1), nil, false},
		{"an auto_suspend transfer of another index", false, xfer(true, 2),
			nil, false},
		{"an auto_resume clone over a suspended one", true, nil, clone(true),
			false},
		{"an auto_resume clone over a transfer's", false, xfer(true, 1),
			clone(true), false},
		{"a clone without auto_resume", true, nil, clone(false), true},
		{"an auto_resume clone latched for deletion", true, nil, func() *pb.Clone {
			c := clone(true)
			c.Deleting = true
			return c
		}(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cntlrReq(1, 1, true)
			ns(req).Suspended = tc.suspended
			if tc.xfer != nil {
				req.XferList = []*pb.Transfer{tc.xfer}
			}
			if tc.clone != nil {
				req.CloneList = []*pb.Clone{tc.clone}
			}
			if got := nsParked(req, ns(req)); got != tc.want {
				t.Errorf("parked %t, want %t", got, tc.want)
			}
		})
	}
}

// The namespaces of the tests of a reused index: X (testNs, the harness's
// identity), which a request drops, and Y (reuseNsY, an identity of its
// own), which the next request gives X's index.
const (
	reuseIdx   = 3
	reuseNsY   = 0x53
	reuseUuidY = "8d9e4f3c-5b6a-4c7d-8e9f-0a1b2c3d4e5f"
)

// reuseReq is the harness request with its namespace at index reuseIdx: X,
// or Y with y.
func reuseReq(rev, term uint64, primary, y bool) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, primary)
	if primary {
		fenceAll(req)
	}
	ns := req.NqnToSubsystem[testNqn].NsList[0]
	ns.NsIdx = reuseIdx
	if y {
		ns.NsId, ns.DevUuid = reuseNsY, reuseUuidY
		ns.DevNguid = strings.ReplaceAll(reuseUuidY, "-", "")
	}
	return req
}

// reuseGates are the gates of X and Y.
func reuseGates(h *harness) (x, y string) {
	return h.s.nf.GateName(testCluster, testCn, testSp, testNs),
		h.s.nf.GateName(testCluster, testCn, testSp, reuseNsY)
}

// reuseOver is the bdev namespace reuseIdx of the harness subsystem lies
// over, "" when there is none.
func reuseOver(t *testing.T, h *harness) string {
	t.Helper()
	sub, err := h.client.GetSubsystem(h.ctx, testNqn)
	if err != nil || sub == nil {
		t.Fatalf("subsystem %+v %v", sub, err)
	}
	for _, ns := range sub.Namespaces {
		if ns.Nsid == reuseIdx {
			return ns.BdevName
		}
	}
	return ""
}

// reuseSeq is the sequence number of the first mutating call of method
// that names nsid reuseIdx, 0 when there is none.
func reuseSeq(h *harness, method string) int {
	for _, c := range h.fake.Mutations() {
		if c.Method == method && strings.Contains(string(c.Params),
			fmt.Sprintf(`"nsid":%d`, reuseIdx)) {
			return c.Seq
		}
	}
	return 0
}

// reuseCutPolls sends req in a goroutine of its own and, once step 4 polls
// the release of gate x (a transition that does not end), moves the clock
// by the pass's polls' bound, which ends that poll and every later one of
// the pass; then it runs mid, if any, and waits for the reply.
func reuseCutPolls(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	x string, mid func()) *pb.SyncupCntlrReply {
	t.Helper()
	type answer struct {
		r   *pb.SyncupCntlrReply
		err error
	}
	done := make(chan answer, 1)
	go func() {
		r, err := h.s.SyncupCntlr(h.ctx, req)
		done <- answer{r, err}
	}()
	lcEventually(t, "step 4 polls the release of "+x, func() bool {
		n := 0
		for _, c := range h.fake.Calls() {
			if c.Method == tgt.MethodDnvGateGet &&
				strings.Contains(string(c.Params), x) {
				n++
			}
		}
		return n >= 3
	})
	h.clock.advance(common.InCallPollBound)
	if mid != nil {
		mid()
	}
	select {
	case a := <-done:
		if a.err != nil {
			t.Fatalf("SyncupCntlr: %v", a.err)
		}
		return a.r
	case <-time.After(20 * time.Second):
		t.Fatal("the syncup does not end")
	}
	return nil
}

// reuseBuilt fails the test unless reply is clean, namespace reuseIdx lies
// over Y's gate, Y's namespace row is OK and X's gate is gone.
func reuseBuilt(t *testing.T, h *harness, r *pb.SyncupCntlrReply) {
	t.Helper()
	x, y := reuseGates(h)
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
	if got := reuseOver(t, h); got != y {
		t.Fatalf("nsid %d over %q, want Y's gate %s", reuseIdx, got, y)
	}
	ctaStatus(t, "Y's namespace", r.GetCntlrInfo().GetNsIdToNamespace()[reuseNsY],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if g := ctaGate(t, h, x); g != nil {
		t.Fatalf("X's gate stays: %+v", g)
	}
}

// A request that gives namespace X's index to a new namespace Y is built in
// one pass, on a primary and on a standby: step 4 removes X's gate, which
// the syncup dropped, by the sweep's rules (its namespace removed before
// Y's is added), and Y's namespace stands over Y's gate.
func TestHostsideReusedIndex(t *testing.T) {
	const term = 5
	for _, primary := range []bool{true, false} {
		t.Run(fmt.Sprintf("primary %v", primary), func(t *testing.T) {
			var h *harness
			if primary {
				h = ctaNew(t, term).harness
				ctaUp(t, h, reuseReq(2, term, true, false))
			} else {
				h = ctaHarness(t)
				if r := ctaSyncup(t, h, reuseReq(2, term, false, false)); code(r) != 0 {
					t.Fatalf("X's reply %v", r.GetAgentReply())
				}
			}
			x, _ := reuseGates(h)
			if got := reuseOver(t, h); got != x {
				t.Fatalf("nsid %d over %q, want X's gate %s", reuseIdx, got, x)
			}
			h.fake.ResetCalls()
			r := ctaSyncup(t, h, reuseReq(3, term, primary, true))
			reuseBuilt(t, h, r)
			rm := reuseSeq(h, tgt.MethodNvmfSubsystemRemoveNs)
			add := reuseSeq(h, tgt.MethodNvmfSubsystemAddNs)
			if rm == 0 || add == 0 || rm > add {
				t.Fatalf("remove_ns of nsid %d at %d, add_ns at %d: %v",
					reuseIdx, rm, add, ctaMuts(h))
			}
		})
	}
}

// A reused index whose old gate cannot go in the pass: Y's namespace row is
// PENDING and X's gate a leftover, and Y is built once X's gate goes. (i)
// X's gate holds IO (a suspend draining an IO in flight): nothing of X is
// removed; the IO ended and the request sent again, Y is built. (ii) After
// the agent's restart (no prompt set) X waits for its grace, and a pass
// after common.OrphanGrace builds Y. (iii) X's IO ends between step 4 and
// step 15 of one pass: the sweep removes X's gate, the reply is clean with
// Y's row PENDING, the next read names Y's row, and a pass builds Y.
func TestHostsideReusedIndexWaits(t *testing.T) {
	wantWaits := func(t *testing.T, h *harness, r *pb.SyncupCntlrReply,
		wantCode uint32) {
		t.Helper()
		x, _ := reuseGates(h)
		if code(r) != wantCode {
			t.Fatalf("reply %v, want code %d", r.GetAgentReply(), wantCode)
		}
		row := r.GetCntlrInfo().GetNsIdToNamespace()[reuseNsY]
		if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), x) ||
			!strings.Contains(row.GetDetails(), "its removal waits") {
			t.Fatalf("Y's namespace row %v, want PENDING naming %s", row, x)
		}
	}
	t.Run("the old gate holds IO", func(t *testing.T) {
		h := ctaHarness(t)
		ctaSyncup(t, h, reuseReq(2, 5, false, false))
		x, _ := reuseGates(h)
		ctaBase(t, h, x)
		end := rdBusyGate(t, h, x, tgt.GateActionResume)
		h.fake.ResetCalls()
		r := reuseCutPolls(t, h, reuseReq(3, 5, false, true), x, nil)
		wantWaits(t, h, r, common.ReplyCodeLeftover)
		if !strings.Contains(r.GetAgentReply().GetDetails(), x) {
			t.Errorf("the verdict %q does not name X's gate",
				r.GetAgentReply().GetDetails())
		}
		if got := reuseOver(t, h); got != x || ctaGate(t, h, x) == nil {
			t.Fatalf("nsid %d over %q: X removed while its gate holds IO",
				reuseIdx, got)
		}
		for _, c := range h.fake.Mutations() {
			if c.Method == tgt.MethodNvmfSubsystemRemoveNs ||
				c.Method == tgt.MethodDnvGateDelete {
				t.Fatalf("X touched: %s %s", c.Method, c.Params)
			}
		}
		end()
		reuseBuilt(t, h, ctaSyncup(t, h, reuseReq(3, 5, false, true)))
	})
	t.Run("the old gate's grace", func(t *testing.T) {
		h := ctaHarness(t)
		ctaSyncup(t, h, reuseReq(2, 5, false, false))
		x, _ := reuseGates(h)
		// Y's request is held while a listing of its pass does not answer:
		// the pass removes nothing, X's gate stays, and Y's row waits.
		h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetBdevs,
			Times: 1, Code: -int(syscall.EIO),
			Match: func(params json.RawMessage) bool {
				return !strings.Contains(string(params), `"name"`)
			}})
		h.fake.ResetCalls()
		r := h.syncupCntlr(reuseReq(3, 5, false, true))
		if row := r.GetCntlrInfo().GetNsIdToNamespace()[reuseNsY]; row.GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING {
			t.Fatalf("Y's namespace row %v with a listing unanswered", row)
		}
		if got := reuseOver(t, h); got != x || ctaGate(t, h, x) == nil {
			t.Fatalf("nsid %d over %q: X removed with a listing unanswered",
				reuseIdx, got)
		}
		for _, c := range h.fake.Mutations() {
			if c.Method == tgt.MethodNvmfSubsystemRemoveNs ||
				c.Method == tgt.MethodDnvGateDelete {
				t.Fatalf("X touched: %s %s", c.Method, c.Params)
			}
		}
		// The agent restarts holding Y's request: its prompt set is gone, and
		// X's gate waits for its grace from the new process's first sighting.
		h.stop()
		h = newHarness(t, harnessOpts{dir: h.dir, reuse: h.fake, noStart: true})
		ctaClock(h)
		h.start()
		r = ctaSyncup(t, h, reuseReq(3, 5, false, true))
		wantWaits(t, h, r, common.ReplyCodeLeftover)
		if got := reuseOver(t, h); got != x || ctaGate(t, h, x) == nil {
			t.Fatalf("nsid %d over %q: X removed within its grace",
				reuseIdx, got)
		}
		h.clock.advance(common.OrphanGrace)
		reuseBuilt(t, h, ctaSyncup(t, h, reuseReq(3, 5, false, true)))
	})
	t.Run("the old gate's IO ends within the pass", func(t *testing.T) {
		h := ctaHarness(t)
		ctaSyncup(t, h, reuseReq(2, 5, false, false))
		x, _ := reuseGates(h)
		ctaBase(t, h, x)
		end := rdBusyGate(t, h, x, tgt.GateActionResume)
		// The first listener read of the pass is step 4's, after the
		// namespaces: it is held while the IO ends.
		hold := tgtfake.NewHold()
		t.Cleanup(hold.Release)
		h.fake.AddFault(tgtfake.Fault{
			Method: tgt.MethodNvmfSubsystemGetListeners, Times: 1, Hold: hold})
		h.fake.ResetCalls()
		r := reuseCutPolls(t, h, reuseReq(3, 5, false, true), x, func() {
			select {
			case <-hold.Reached():
			case <-time.After(10 * time.Second):
				t.Fatal("step 4 never read the listeners")
			}
			end()
			hold.Release()
		})
		wantWaits(t, h, r, 0)
		if got := reuseOver(t, h); got != "" || ctaGate(t, h, x) != nil {
			t.Fatalf("nsid %d over %q, X's gate %v: the sweep kept X",
				reuseIdx, got, ctaGate(t, h, x))
		}
		_, v := ctaRead(t, h)
		if v.GetCode() == 0 ||
			!strings.Contains(v.GetDetails(), nsResName(testNqn, reuseIdx)) {
			t.Fatalf("the read %v does not name Y's namespace", v)
		}
		reuseBuilt(t, h, ctaSyncup(t, h, reuseReq(3, 5, false, true)))
	})
}

// A namespace Y that carries the identity of namespace X, which the same
// request drops (the gateway accepts X's identity once X is deleted), while
// X's gate still carries the uuid (SPDK registers no second bdev of one
// uuid): Y's gate row is PENDING, not a failed step's ERROR, and Y is built
// once X's gate goes. (i) At X's index while X's gate holds IO: the reply's
// code is that of X's leftover and nothing of X is removed; the IO ended
// and the request sent again, Y is built. (ii) At another index while X's
// gate is idle: step 15 removes X's gate, the reply is clean with Y's gate
// row PENDING, the next read names Y's gate, and a pass builds Y.
func TestHostsideReusedIdentityWaits(t *testing.T) {
	// sameId is the request of Y at index idx with X's identity.
	sameId := func(idx uint32) *pb.SyncupCntlrRequest {
		req := reuseReq(3, 5, false, false)
		ns := req.NqnToSubsystem[testNqn].NsList[0]
		ns.NsId, ns.NsIdx = reuseNsY, idx
		return req
	}
	wantPending := func(t *testing.T, h *harness, r *pb.SyncupCntlrReply,
		wantCode uint32) {
		t.Helper()
		x, _ := reuseGates(h)
		if code(r) != wantCode {
			t.Fatalf("reply %v, want code %d", r.GetAgentReply(), wantCode)
		}
		row := r.GetCntlrInfo().GetNsIdToGate()[reuseNsY]
		if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), x) ||
			!strings.Contains(row.GetDetails(), "its removal waits") {
			t.Fatalf("Y's gate row %v, want PENDING naming %s", row, x)
		}
	}
	t.Run("at X's index while X's gate holds IO", func(t *testing.T) {
		h := ctaHarness(t)
		ctaSyncup(t, h, reuseReq(2, 5, false, false))
		x, _ := reuseGates(h)
		ctaBase(t, h, x)
		end := rdBusyGate(t, h, x, tgt.GateActionResume)
		h.fake.ResetCalls()
		r := reuseCutPolls(t, h, sameId(reuseIdx), x, nil)
		wantPending(t, h, r, common.ReplyCodeLeftover)
		if got := reuseOver(t, h); got != x || ctaGate(t, h, x) == nil {
			t.Fatalf("nsid %d over %q: X removed while its gate holds IO",
				reuseIdx, got)
		}
		for _, c := range h.fake.Mutations() {
			if c.Method == tgt.MethodNvmfSubsystemRemoveNs ||
				c.Method == tgt.MethodDnvGateDelete {
				t.Fatalf("X touched: %s %s", c.Method, c.Params)
			}
		}
		end()
		reuseBuilt(t, h, ctaSyncup(t, h, sameId(reuseIdx)))
	})
	t.Run("at another index while X's gate is idle", func(t *testing.T) {
		h := ctaHarness(t)
		ctaSyncup(t, h, reuseReq(2, 5, false, false))
		x, y := reuseGates(h)
		r := ctaSyncup(t, h, sameId(reuseIdx+1))
		wantPending(t, h, r, 0)
		if g := ctaGate(t, h, x); g != nil {
			t.Fatalf("the sweep kept X's gate: %+v", g)
		}
		_, v := ctaRead(t, h)
		if v.GetCode() == 0 || !strings.Contains(v.GetDetails(), y) {
			t.Fatalf("the read %v does not name Y's gate", v)
		}
		r = ctaSyncup(t, h, sameId(reuseIdx+1))
		if code(r) != 0 {
			t.Fatalf("reply %v", r.GetAgentReply())
		}
		ctaStatus(t, "Y's namespace",
			r.GetCntlrInfo().GetNsIdToNamespace()[reuseNsY],
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
		if g := ctaGate(t, h, y); g == nil || !sameHex(g.UUID, hostsideUuid) {
			t.Fatalf("Y's gate %+v, want X's uuid %s", g, hostsideUuid)
		}
	})
}
