package cnagent

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// hostsideAttach attaches the harness gate to base on the fake.
func hostsideAttach(t *testing.T, h *harness, base string) {
	t.Helper()
	if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
		Name: hostsideGate(h), Base: base}); err != nil {
		t.Fatal(err)
	}
}

// hostsideSuspend suspends the harness gate with action resume.
func hostsideSuspend(t *testing.T, h *harness) {
	t.Helper()
	if _, err := h.client.DnvGateSuspend(h.ctx, tgt.DnvGateSuspendParams{
		Name: hostsideGate(h), DeadlineMs: 20000,
		Action: tgt.GateActionResume}); err != nil {
		t.Fatal(err)
	}
}

// hostsideHeld makes the harness gate, active on a base, hold IO on an
// error of its base.
func hostsideHeld(t *testing.T, h *harness) {
	t.Helper()
	if err := h.fake.FailGateIO(hostsideGate(h), 3, 0); err != nil {
		t.Fatal(err)
	}
}

// Step 12: each ready gate attached to its volume's base, resumed when
// suspended (on its base, or on another one) or held, unless in this
// agent's snapshot barrier; its mode by the level (pass, fail_writes; a
// parked gate fail_all, never attached for step 14); on the primary its
// lease held at the term. A gate active or held on another base is
// repointed: suspended with the action resume, then resumed onto its
// volume's base; a refused suspend leaves it as it was, an error row. A
// lost lease, or a volume with no base, is a row and no attach.
func TestHostsideAttachGates(t *testing.T) {
	group := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	for _, tc := range []struct {
		name     string
		level    pb.SpLevel
		parked   bool
		setup    func(t *testing.T, h *harness, p *pass)
		noBase   bool
		state    string
		base     string
		mode     string
		attached bool
		row      pb.ResStatus
		text     string
		repoint  bool
	}{
		{name: "no base, readwrite", state: tgt.GateActive, base: "hsbase",
			mode: tgt.GateModePass, attached: true},
		{name: "readonly", level: pb.SpLevel_SP_LEVEL_READONLY,
			state: tgt.GateActive, base: "hsbase",
			mode: tgt.GateModeFailWrites, attached: true},
		{name: "no clone", level: pb.SpLevel_SP_LEVEL_NO_CLONE,
			state: tgt.GateActive, base: "hsbase",
			mode: tgt.GateModeFailWrites, attached: true},
		{name: "no store", level: pb.SpLevel_SP_LEVEL_NO_STORE,
			state: tgt.GateNoBase, mode: tgt.GateModePass},
		{name: "parked", parked: true, state: tgt.GateActive, base: "hsbase",
			mode: tgt.GateModeFailAll},
		{name: "suspended on its base", setup: func(t *testing.T, h *harness,
			p *pass) {
			hostsideAttach(t, h, "hsbase")
			hostsideSuspend(t, h)
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			attached: true},
		{name: "suspended on another base", setup: func(t *testing.T,
			h *harness, p *pass) {
			hostsideBase(t, h, "hsold", 64<<20)
			hostsideAttach(t, h, "hsold")
			hostsideSuspend(t, h)
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			attached: true},
		{name: "snapshot barrier", setup: func(t *testing.T, h *harness,
			p *pass) {
			hostsideAttach(t, h, "hsbase")
			hostsideSuspend(t, h)
			p.st.barriers[hostsideGate(h)] = true
		}, state: tgt.GateSuspended, mode: tgt.GateModePass,
			row: pb.ResStatus_RES_STATUS_PENDING, text: "barrier"},
		{name: "held", setup: func(t *testing.T, h *harness, p *pass) {
			hostsideAttach(t, h, "hsbase")
			hostsideHeld(t, h)
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			attached: true},
		{name: "held on another base", setup: func(t *testing.T, h *harness,
			p *pass) {
			hostsideBase(t, h, "hsold", 64<<20)
			hostsideAttach(t, h, "hsold")
			hostsideHeld(t, h)
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			attached: true, repoint: true},
		{name: "active on another base", setup: func(t *testing.T,
			h *harness, p *pass) {
			hostsideBase(t, h, "hsold", 64<<20)
			hostsideAttach(t, h, "hsold")
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			attached: true, repoint: true},
		{name: "repoint's suspend refused", setup: func(t *testing.T,
			h *harness, p *pass) {
			hostsideBase(t, h, "hsold", 64<<20)
			hostsideAttach(t, h, "hsold")
			h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateSuspend,
				Code: -int(syscall.EBUSY)})
		}, state: tgt.GateActive, base: "hsold", mode: tgt.GateModePass,
			row: pb.ResStatus_RES_STATUS_ERROR, text: "repoint from hsold to hsbase: suspend"},
		{name: "volume not ready", noBase: true, state: tgt.GateNoBase,
			mode: tgt.GateModePass, row: pb.ResStatus_RES_STATUS_PENDING,
			text: "no base"},
		{name: "lease lost", setup: func(t *testing.T, h *harness, p *pass) {
			hostsideMirror(t, h, "hslease", group, 5, 16<<20)
			if err := h.fake.LoseLease("hslease"); err != nil {
				t.Fatal(err)
			}
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			row: pb.ResStatus_RES_STATUS_ERROR, text: "lost"},
		{name: "unparked", setup: func(t *testing.T, h *harness, p *pass) {
			p.st.drained[testNs] = 1
		}, state: tgt.GateActive, base: "hsbase", mode: tgt.GateModePass,
			attached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			req.SpLevel = tc.level
			req.NqnToSubsystem[testNqn].NsList[0].Suspended = tc.parked
			p := hostsideBuilt(t, h, req)
			hostsideBase(t, h, "hsbase", 64<<20)
			if tc.setup != nil {
				tc.setup(t, h, p)
			}
			p = hostsidePassOn(h, req, p.st)
			p.ready = nsRefs(req)
			if !tc.noBase {
				p.bases[testTd] = "hsbase"
			}
			h.fake.ResetCalls()
			p.attachGates()
			if tc.repoint {
				var got []string
				for _, c := range h.fake.Mutations() {
					switch c.Method {
					case tgt.MethodDnvGateSuspend:
						if !strings.Contains(string(c.Params), `"action":"resume"`) {
							t.Errorf("repoint's suspend %s, want the resume action",
								c.Params)
						}
						got = append(got, c.Method)
					case tgt.MethodDnvGateResume:
						if !strings.Contains(string(c.Params), `"base":"hsbase"`) {
							t.Errorf("repoint's resume %s, want base hsbase",
								c.Params)
						}
						got = append(got, c.Method)
					}
				}
				if want := []string{tgt.MethodDnvGateSuspend,
					tgt.MethodDnvGateResume}; strings.Join(got, ",") !=
					strings.Join(want, ",") {
					t.Errorf("repoint calls %v, want %v", got, want)
				}
			}
			if p.attached == nil || (len(p.attached) == 1) != tc.attached {
				t.Errorf("attached %v, want %t", p.attached, tc.attached)
			}
			g := hostsideGateStatus(t, h, hostsideGate(h))
			if g.State != tc.state || baseName(g.Base) != map[bool]string{
				true: tc.base, false: "(none)"}[tc.base != ""] ||
				g.Mode.Mode != tc.mode {
				t.Errorf("gate %s on %s mode %s, want %s on %q mode %s",
					g.State, baseName(g.Base), g.Mode.Mode, tc.state, tc.base,
					tc.mode)
			}
			if tc.row == pb.ResStatus_RES_STATUS_UNKNOWN {
				if e := hostsideRow(p, "gate", testNs); e != nil {
					t.Errorf("row %+v", e)
				}
			} else {
				hostsideWant(t, p, "gate", testNs, tc.row, tc.text)
			}
			if tc.name == "unparked" {
				if _, ok := p.st.drained[testNs]; ok {
					t.Error("an unparked namespace keeps its drained record")
				}
			}
		})
	}
}

// A release: mode fail_all with ANA Inaccessible, then a suspend whose
// action fails the queue at the deadline, ANA Inaccessible; a gate
// suspended with the action resume is resumed in fail_all first, or counts
// as released once its closed base is gone; a gate in a transition is
// waited for; no gate, or no base, is released as it is; a suspend that
// outlives its deadline is released only once the gate has no base.
func TestHostsideReleaseGate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, h *harness)
		gate     string
		deadline uint32
		methods  []string
		ok       bool
		action   string
		row      string
	}{
		{name: "no gate", gate: "dnv-none", ok: true},
		{name: "no base", ok: true},
		{name: "active", setup: func(t *testing.T, h *harness) {
			hostsideAttach(t, h, "hsbase")
		}, methods: []string{tgt.MethodDnvGateSetMode,
			tgt.MethodDnvGateSuspend}, ok: true, action: tgt.GateActionFail},
		{name: "held, deadline given", setup: func(t *testing.T, h *harness) {
			hostsideAttach(t, h, "hsbase")
			hostsideHeld(t, h)
		}, deadline: 20000, methods: []string{tgt.MethodDnvGateSetMode,
			tgt.MethodDnvGateSuspend}, ok: true, action: tgt.GateActionFail},
		{name: "suspended with action resume", setup: func(t *testing.T,
			h *harness) {
			hostsideAttach(t, h, "hsbase")
			hostsideSuspend(t, h)
		}, methods: []string{tgt.MethodDnvGateSetMode, tgt.MethodDnvGateResume,
			tgt.MethodDnvGateSuspend}, ok: true, action: tgt.GateActionFail},
		{name: "closed base gone", setup: func(t *testing.T, h *harness) {
			hostsideAttach(t, h, "hsbase")
			hostsideSuspend(t, h)
			if err := h.client.DnvMirrorDelete(h.ctx, "hsbase"); err != nil {
				t.Fatal(err)
			}
		}, methods: []string{tgt.MethodDnvGateSetMode}, ok: true,
			action: tgt.GateActionResume},
		{name: "suspend outlives its deadline", setup: func(t *testing.T,
			h *harness) {
			hostsideAttach(t, h, "hsbase")
			h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateSuspend,
				Code: -int(syscall.ETIMEDOUT)})
		}, methods: []string{tgt.MethodDnvGateSetMode,
			tgt.MethodDnvGateSuspend}, row: "kept its base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := cntlrReq(2, 5, true)
			p := hostsideBuilt(t, h, req)
			hostsideBase(t, h, "hsbase", 64<<20)
			if tc.setup != nil {
				tc.setup(t, h)
			}
			gate := tc.gate
			if gate == "" {
				gate = hostsideGate(h)
			}
			p = hostsidePassOn(h, req, p.st)
			h.fake.ResetCalls()
			done := make(chan bool)
			go func() { done <- p.releaseGate(gate, tc.deadline) }()
			var ok bool
			select {
			case ok = <-done:
			case <-time.After(time.Second):
				// A poll of the gate waits for the bound: pass it.
				h.clock.advance(gateBusyBound)
				ok = <-done
			}
			if ok != tc.ok {
				t.Errorf("released %t, want %t", ok, tc.ok)
			}
			if got := tgtfake.Methods(h.fake.Mutations()); strings.Join(got, ",") !=
				strings.Join(tc.methods, ",") {
				t.Errorf("calls %v, want %v", got, tc.methods)
			}
			for _, c := range h.fake.Mutations() {
				want := `"deadline_ms":5000`
				if tc.deadline != 0 {
					want = `"deadline_ms":20000`
				}
				if c.Method == tgt.MethodDnvGateSuspend &&
					(!strings.Contains(string(c.Params), want) ||
						!strings.Contains(string(c.Params), `"action":"fail"`)) {
					t.Errorf("suspend %s, want %s and the fail action", c.Params,
						want)
				}
			}
			if tc.row != "" {
				hostsideWant(t, p, "gate", testNs, pb.ResStatus_RES_STATUS_ERROR,
					tc.row)
			}
			if tc.action == "" {
				return
			}
			g := hostsideGateStatus(t, h, gate)
			if g.Mode.Mode != tgt.GateModeFailAll || g.Base != nil ||
				g.Hold == nil || g.Hold.Action != tc.action {
				t.Errorf("gate %s mode %+v base %v hold %+v", g.State, g.Mode,
					g.Base, g.Hold)
			}
		})
	}
}

// A release waits for a gate's transition (a suspend draining the IO in
// flight) to end, then releases it.
func TestHostsideReleaseGateWaitsForATransition(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := cntlrReq(2, 5, true)
	p := hostsideBuilt(t, h, req)
	hostsideBase(t, h, "hsbase", 64<<20)
	hostsideAttach(t, h, "hsbase")
	gate := hostsideGate(h)
	if err := h.fake.SetGateInFlight(gate, 1); err != nil {
		t.Fatal(err)
	}
	suspended := make(chan error, 1)
	go func() {
		_, err := h.client.DnvGateSuspend(h.ctx, tgt.DnvGateSuspendParams{
			Name: gate, DeadlineMs: 20000, Action: tgt.GateActionResume})
		suspended <- err
	}()
	for hostsideGateStatus(t, h, gate).State != tgt.GateSuspending {
		time.Sleep(10 * time.Millisecond)
	}
	p = hostsidePassOn(h, req, p.st)
	done := make(chan bool)
	go func() { done <- p.releaseGate(gate, 0) }()
	time.Sleep(3 * gatePollPeriod)
	select {
	case <-done:
		t.Fatal("released while the suspend drains")
	default:
	}
	if err := h.fake.SetGateInFlight(gate, 0); err != nil {
		t.Fatal(err)
	}
	if !<-done {
		t.Error("not released")
	}
	if err := <-suspended; err != nil {
		t.Errorf("the suspend: %v", err)
	}
	if g := hostsideGateStatus(t, h, gate); g.Base != nil || g.Hold == nil ||
		g.Hold.Action != tgt.GateActionFail {
		t.Errorf("gate %+v", g)
	}
}

// A gate's delete releases it, removes its namespaces once it is idle, and
// deletes it; no gate is gone already.
func TestHostsideDeleteGate(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := cntlrReq(2, 5, true)
	p := hostsideBuilt(t, h, req)
	hostsideBase(t, h, "hsbase", 64<<20)
	hostsideAttach(t, h, "hsbase")
	gate := hostsideGate(h)
	p = hostsidePassOn(h, req, p.st)
	if !p.deleteGate(gate) {
		t.Fatalf("not deleted: %+v", hostsideRow(p, "gate", testNs))
	}
	if g, err := h.client.GetGate(h.ctx, gate); err != nil || g != nil {
		t.Errorf("gate %+v %v", g, err)
	}
	if sub, _ := h.client.GetSubsystem(h.ctx, testNqn); len(sub.Namespaces) != 0 {
		t.Errorf("namespaces %+v", sub.Namespaces)
	}
	h.fake.ResetCalls()
	if !hostsidePass(h, req).deleteGate(gate) {
		t.Error("no gate is not gone")
	}
	if m := h.fake.Mutations(); len(m) != 0 {
		t.Errorf("changed %v", tgtfake.Methods(m))
	}
}

// A gate is idle while it holds no IO: no queue, no transition, and held
// or suspended only in fail_all; no gate is idle; a gate whose listing did
// not answer is not.
func TestHostsideGateIdle(t *testing.T) {
	failAll := tgt.GateMode{Mode: tgt.GateModeFailAll, By: "rpc"}
	pass := tgt.GateMode{Mode: tgt.GateModePass, By: "rpc"}
	for _, tc := range []struct {
		name string
		g    *tgt.GateStatus
		idle bool
	}{
		{"none", nil, true},
		{"no base", &tgt.GateStatus{State: tgt.GateNoBase, Mode: pass}, true},
		{"active", &tgt.GateStatus{State: tgt.GateActive, Mode: pass}, true},
		{"queue", &tgt.GateStatus{State: tgt.GateActive, Mode: pass,
			Queued: 3}, false},
		{"suspending", &tgt.GateStatus{State: tgt.GateSuspending,
			Mode: failAll}, false},
		{"resuming", &tgt.GateStatus{State: tgt.GateResuming, Mode: failAll},
			false},
		{"releasing", &tgt.GateStatus{State: tgt.GateReleasing, Mode: failAll},
			false},
		{"deleting", &tgt.GateStatus{State: tgt.GateDeleting, Mode: failAll},
			false},
		{"held, pass", &tgt.GateStatus{State: tgt.GateHeld, Mode: pass}, false},
		{"held, fail_all", &tgt.GateStatus{State: tgt.GateHeld,
			Mode: failAll}, true},
		{"suspended, pass", &tgt.GateStatus{State: tgt.GateSuspended,
			Mode: pass}, false},
		{"suspended, fail_all", &tgt.GateStatus{State: tgt.GateSuspended,
			Mode: failAll}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			p := hostsidePass(h, cntlrReq(2, 5, true))
			p.probe.NoteGate("g", tc.g)
			if got := p.gateIdle("g"); got != tc.idle {
				t.Errorf("idle %t, want %t", got, tc.idle)
			}
		})
	}
	t.Run("listing did not answer", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet,
			Code: tgt.CodeInternalError})
		p := hostsidePass(h, cntlrReq(2, 5, true))
		if p.gateIdle("g") {
			t.Error("a gate of an unanswered listing is idle")
		}
	})
}

// The gate's mode by the level.
func TestHostsideGateModeOf(t *testing.T) {
	for level, want := range map[pb.SpLevel]string{
		pb.SpLevel_SP_LEVEL_READWRITE:    tgt.GateModePass,
		pb.SpLevel_SP_LEVEL_READONLY:     tgt.GateModeFailWrites,
		pb.SpLevel_SP_LEVEL_NO_CLONE:     tgt.GateModeFailWrites,
		pb.SpLevel_SP_LEVEL_NO_STORE:     "",
		pb.SpLevel_SP_LEVEL_NO_MIRROR:    "",
		pb.SpLevel_SP_LEVEL_NO_MIGRATION: "",
		pb.SpLevel_SP_LEVEL_NO_SIDE:      "",
		pb.SpLevel_SP_LEVEL_DISABLE:      "",
	} {
		if got := gateModeOf(level); got != want {
			t.Errorf("%v: %q, want %q", level, got, want)
		}
	}
}
