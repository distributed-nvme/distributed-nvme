package cnagent

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A fresh primary's converge builds in the converge's step order: the host side
// (subsystem, gate with the term's lease, namespace, the listener
// inaccessible, the hosts), the legs from the relayed confirmations, the
// mirrors metadata first, the concat, the store loaded before it is
// created, token 0, the volume, the gate's base; the call answers at once
// with the lease wait PENDING, and the move of the namespace's ANA group to
// optimized is the last mutating call, made once the term is served.
func TestCtaPrimaryConvergeOrder(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	req := fenceAll(cntlrReq(2, term, true))
	r := ctaSyncup(t, w.harness, req)
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
	ctaStatus(t, "subsystem while the lease waits", ctaSs(r.GetCntlrInfo()),
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
	if r.GetCntlrInfo().GetTermServed() != 0 {
		t.Fatalf("term served before the lease: %d",
			r.GetCntlrInfo().GetTermServed())
	}
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "inaccessible" {
		t.Fatalf("ana %v before the lease", g)
	}
	steps := []struct {
		method string
		want   map[string]any
	}{
		{tgt.MethodNvmfCreateSubsystem, map[string]any{"nqn": testNqn}},
		{tgt.MethodDnvGateCreate, map[string]any{"name": n.gate,
			"lease_term": term}},
		{tgt.MethodNvmfSubsystemAddNs, map[string]any{"nqn": testNqn}},
		{tgt.MethodNvmfSubsystemAddListener, map[string]any{
			"ana_state": "inaccessible"}},
		{tgt.MethodNvmfSubsystemAddHost, nil},
		{tgt.MethodBdevNvmeAttachController, nil},
		{tgt.MethodDnvMirrorCreate, map[string]any{"name": n.md}},
		{tgt.MethodDnvMirrorCreate, map[string]any{"name": n.data}},
		{tgt.MethodDnvConcatCreate, map[string]any{"name": n.concat}},
		{tgt.MethodBdevLvolLoadLvstore, nil},
		{tgt.MethodBdevLvolCreateLvstore, map[string]any{"lvs_name": n.store}},
		{tgt.MethodDnvMirrorSetDataRegions, map[string]any{"token": 0}},
		{tgt.MethodBdevLvolCreate, nil},
		{tgt.MethodDnvGateAttach, map[string]any{"name": n.gate}},
	}
	last := 0
	for _, s := range steps {
		seq := ctaSeq(t, w.harness, s.method, s.want)
		if seq == 0 {
			t.Fatalf("no %s %v", s.method, s.want)
		}
		if seq < last {
			t.Fatalf("%s %v before the step above it", s.method, s.want)
		}
		last = seq
	}
	// Every leg is attached before the first mirror is made.
	attaches := ctaCalls(t, w.harness, tgt.MethodBdevNvmeAttachController, nil)
	if len(attaches) != 4 {
		t.Fatalf("%d attaches", len(attaches))
	}
	for _, c := range w.fake.Calls() {
		if c.Method == tgt.MethodBdevNvmeAttachController &&
			c.Seq > ctaSeq(t, w.harness, tgt.MethodDnvMirrorCreate, nil) {
			t.Fatal("a leg attached after a mirror was made")
		}
	}
	if n := len(ctaCalls(t, w.harness,
		tgt.MethodNvmfSubsystemListenerSetAnaState,
		map[string]any{"ana_state": "optimized"})); n != 0 {
		t.Fatalf("%d moves to optimized before the lease", n)
	}

	ctaServed(t, w.harness, term)
	lastMut := ctaLastMut(w.harness)
	if lastMut.Method != tgt.MethodNvmfSubsystemListenerSetAnaState {
		t.Fatalf("last mutating call %s %s", lastMut.Method, lastMut.Params)
	}
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "optimized" {
		t.Fatalf("ana %v once served", g)
	}
	info, verdict := ctaRead(t, w.harness)
	if verdict.GetCode() != 0 {
		t.Fatalf("verdict %v", verdict)
	}
	if info.GetTermServed() != term {
		t.Fatalf("term served %d", info.GetTermServed())
	}
	ctaStatus(t, "subsystem served", ctaSs(info), pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE)
	gi := info.GetNsIdToGateInfo()[testNs]
	if gi.GetMode() != pb.GateMode_GATE_MODE_PASS ||
		gi.GetState() != pb.GateState_GATE_STATE_ACTIVE {
		t.Fatalf("gate info %v", gi)
	}
}

// A converge of a request the node already shows sends no mutating call,
// at an equal revision (a re-send) and at a higher one alike, and the
// cntlr's read after it sends none either.
func TestCtaIdempotentReapply(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	for _, rev := range []uint64{2, 3, 3} {
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(rev, term, true)))
		if code(r) != 0 {
			t.Fatalf("revision %d: %v", rev, r.GetAgentReply())
		}
		if m := ctaMuts(w.harness); len(m) != 0 {
			t.Fatalf("revision %d: mutating calls %v", rev, m)
		}
		if r.GetCntlrInfo().GetTermServed() != term {
			t.Fatalf("revision %d: term served %d", rev,
				r.GetCntlrInfo().GetTermServed())
		}
	}
	w.fake.ResetCalls()
	if _, v := ctaRead(t, w.harness); v.GetCode() != 0 {
		t.Fatalf("verdict %v", v)
	}
	if m := ctaMuts(w.harness); len(m) != 0 {
		t.Fatalf("a read's mutating calls %v", m)
	}
}

// A standby holds the host side alone: the subsystem, its gate with no base
// and no lease, the namespace, the listener with the group inaccessible,
// the hosts; no leg, mirror or store, whatever the request's legs say.
func TestCtaStandbyConverge(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(2, term, false)))
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
	for _, m := range ctaMuts(w.harness) {
		switch m {
		case tgt.MethodNvmfCreateSubsystem, tgt.MethodDnvGateCreate,
			tgt.MethodNvmfSubsystemAddNs, tgt.MethodNvmfSubsystemAddListener,
			tgt.MethodNvmfSubsystemAddHost:
		default:
			t.Errorf("a standby's %s", m)
		}
	}
	gc := ctaCalls(t, w.harness, tgt.MethodDnvGateCreate, nil)
	if len(gc) != 1 || gc[0]["lease_group"] != nil || gc[0]["lease_term"] != nil {
		t.Fatalf("gate create %v", gc)
	}
	g := ctaGate(t, w.harness, n.gate)
	if g == nil || g.State != "no_base" {
		t.Fatalf("gate %+v", g)
	}
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "inaccessible" {
		t.Fatalf("ana %v", a)
	}
	info := r.GetCntlrInfo()
	ctaStatus(t, "subsystem", ctaSs(info), pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE)
	ctaStatus(t, "namespace", info.GetNsIdToNamespace()[testNs],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if gi := info.GetNsIdToGateInfo()[testNs]; gi.GetState() !=
		pb.GateState_GATE_STATE_NO_BASE {
		t.Fatalf("gate info %v", gi)
	}
	if len(info.GetLegIdToLeg()) != 0 || len(info.GetGrpIdToMirror()) != 0 ||
		len(info.GetGrpIdToMirrorInfo()) != 0 || info.GetTermServed() != 0 {
		t.Fatalf("a standby's stack rows: %v", info)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, false)))
	if m := ctaMuts(w.harness); len(m) != 0 {
		t.Fatalf("a standby's re-send: %v", m)
	}
}

// Slot s of a pool's cntlrs owns the cntlid range 10000+5000s to
// 10000+5000s+4999 on its subsystems, both ends included: no two slots
// share an id, since a host merges the cntlrs of one pool into one
// multipath device.
func TestCtaCntlidSlotsAreDisjoint(t *testing.T) {
	type rng struct{ min, max float64 }
	var got []rng
	for slot := uint32(0); slot < 4; slot++ {
		h := ctaHarness(t)
		req := cntlrReq(2, 5, false)
		req.Cntlr.CntlidSlot = slot
		ctaSyncup(t, h, req)
		cs := ctaCalls(t, h, tgt.MethodNvmfCreateSubsystem, nil)
		if len(cs) != 1 {
			t.Fatalf("slot %d: %d creates", slot, len(cs))
		}
		r := rng{cs[0]["min_cntlid"].(float64), cs[0]["max_cntlid"].(float64)}
		if r.min != float64(10000+5000*slot) || r.max != r.min+4999 {
			t.Fatalf("slot %d: range %v", slot, r)
		}
		for _, o := range got {
			if r.min <= o.max && o.min <= r.max {
				t.Fatalf("slot %d's range %v meets %v", slot, r, o)
			}
		}
		got = append(got, r)
	}
}

// A subsystem whose serial or cntlid range differs from the request's is
// deleted and made again, its namespace and listener with it, while no gate
// of it holds IO; while one does, it is left as it is with a PENDING row,
// and made again once the gate is idle.
func TestCtaSubsystemMadeAgain(t *testing.T) {
	h := ctaHarness(t)
	n := ctaNamesOf()
	ctaSyncup(t, h, cntlrReq(2, 5, false))
	move := func(rev uint64, slot uint32) *pb.SyncupCntlrRequest {
		req := cntlrReq(rev, 5, false)
		req.Cntlr.CntlidSlot = slot
		return req
	}

	h.fake.ResetCalls()
	r := ctaSyncup(t, h, move(3, 1))
	muts := ctaMuts(h)
	del := slices.Index(muts, tgt.MethodNvmfDeleteSubsystem)
	cr := slices.Index(muts, tgt.MethodNvmfCreateSubsystem)
	if del < 0 || cr < del {
		t.Fatalf("not made again: %v", muts)
	}
	for _, m := range []string{tgt.MethodNvmfSubsystemAddNs,
		tgt.MethodNvmfSubsystemAddListener} {
		if i := slices.Index(muts, m); i < cr {
			t.Fatalf("%s not after the create: %v", m, muts)
		}
	}
	if slices.Contains(muts, tgt.MethodDnvGateDelete) {
		t.Fatalf("the gate deleted with its subsystem: %v", muts)
	}
	cs := ctaCalls(t, h, tgt.MethodNvmfCreateSubsystem, nil)
	if cs[0]["min_cntlid"].(float64) != 15000 {
		t.Fatalf("create %v", cs[0])
	}
	ctaStatus(t, "subsystem made again", ctaSs(r.GetCntlrInfo()),
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)

	// A gate that holds IO (suspended with its queue open) keeps its
	// subsystem.
	ctaBase(t, h, n.gate)
	ctaHoldIO(t, h, n.gate)
	h.fake.ResetCalls()
	r = ctaSyncup(t, h, move(4, 2))
	if slices.Contains(ctaMuts(h), tgt.MethodNvmfDeleteSubsystem) {
		t.Fatalf("a subsystem deleted while its gate holds IO: %v", ctaMuts(h))
	}
	if s := ctaSs(r.GetCntlrInfo()); s.GetStatus() == pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("subsystem row %v while it differs", s)
	}
}

// ctaBase attaches gate to a base of its size made on the CN fake, so that
// it is active (a gate with no base holds no IO).
func ctaBase(t *testing.T, h *harness, gate string) {
	t.Helper()
	g := ctaGate(t, h, gate)
	if g == nil {
		t.Fatalf("no gate %s", gate)
	}
	if g.Base != nil {
		return
	}
	hostsideBase(t, h, "ctabase", 64<<20)
	if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{
		Name: gate, Base: "ctabase"}); err != nil {
		t.Fatal(err)
	}
}

// ctaHoldIO makes gate hold IO: suspended with the action resume, its
// queue open in mode pass (a re-stack's or a barrier's suspend).
func ctaHoldIO(t *testing.T, h *harness, gate string) {
	t.Helper()
	if _, err := h.client.DnvGateSuspend(h.ctx, tgt.DnvGateSuspendParams{
		Name: gate, DeadlineMs: 20000, Action: tgt.GateActionResume}); err != nil {
		t.Fatal(err)
	}
}

// The second volume and namespace of ctaTwoNs.
const (
	ctaTd2 = 0x41
	ctaNs2 = 0x52
)

// ctaTwoNs is req with a second volume and a second namespace (index 2) on
// the harness subsystem.
func ctaTwoNs(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: ctaTd2, Size: 32 << 20})
	ss := req.NqnToSubsystem[testNqn]
	ss.NsList = append(ss.NsList, &pb.Namespace{NsId: ctaNs2, NsIdx: 2,
		TdId: ctaTd2, DevUuid: "7c8f3d2b-4a5e-4f6b-9cad-1e2f3a4b5c6d",
		DevNguid: "7c8f3d2b4a5e4f6b9cad1e2f3a4b5c6d"})
	return req
}

// Each namespace has an ANA group of its own, its index: added with
// anagrpid = idx, its group moved alone, so that a parked namespace's group
// is inaccessible while another namespace of the subsystem stays optimized.
func TestCtaOneAnaGroupPerNamespace(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	ctaUp(t, w.harness, ctaTwoNs(fenceAll(cntlrReq(2, term, true))))
	adds := ctaCalls(t, w.harness, tgt.MethodNvmfSubsystemAddNs, nil)
	if len(adds) != 2 {
		t.Fatalf("%d namespaces added", len(adds))
	}
	for _, a := range adds {
		ns := a["namespace"].(map[string]any)
		if ns["anagrpid"] != ns["nsid"] {
			t.Fatalf("namespace %v: its ANA group is not its index", ns)
		}
	}
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "optimized" ||
		g[2] != "optimized" {
		t.Fatalf("ana %v", g)
	}
	for _, c := range ctaCalls(t, w.harness,
		tgt.MethodNvmfSubsystemListenerSetAnaState, nil) {
		if g, ok := c["anagrpid"].(float64); !ok || g < 1 || g > 2 {
			t.Fatalf("an ANA move of no single group: %v", c)
		}
	}

	// Park namespace 2: its group alone goes inaccessible.
	req := ctaTwoNs(fenceAll(cntlrReq(3, term, true)))
	req.NqnToSubsystem[testNqn].NsList[1].Suspended = true
	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, req)
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "optimized" ||
		g[2] != "inaccessible" {
		t.Fatalf("ana %v with namespace 2 parked", g)
	}
	for _, c := range ctaCalls(t, w.harness,
		tgt.MethodNvmfSubsystemListenerSetAnaState, nil) {
		if c["anagrpid"] != 2.0 {
			t.Fatalf("a park moved group %v", c["anagrpid"])
		}
	}
	if gi := r.GetCntlrInfo().GetNsIdToGateInfo(); gi[testNs].GetMode() !=
		pb.GateMode_GATE_MODE_PASS || gi[ctaNs2].GetMode() !=
		pb.GateMode_GATE_MODE_FAIL_ALL {
		t.Fatalf("gate infos %v", gi)
	}
}

// The park: a parked namespace's ANA group goes inaccessible first, then
// its gate fails every IO (fail_all, path status Asymmetric Access
// Inaccessible), then the drain (a suspend of 10 s whose action resumes,
// then the resume); the gate reads parked and drained at the request's
// revision; a re-send parks nothing again; an unpark sets the gate's mode
// back and the group optimized.
func TestCtaParkedDrain(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	parked := func(rev uint64) *pb.SyncupCntlrRequest {
		req := fenceAll(cntlrReq(rev, term, true))
		req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
		return req
	}

	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, parked(3))
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
	ana := ctaSeq(t, w.harness, tgt.MethodNvmfSubsystemListenerSetAnaState,
		map[string]any{"ana_state": "inaccessible", "anagrpid": 1})
	mode := ctaSeq(t, w.harness, tgt.MethodDnvGateSetMode,
		map[string]any{"name": n.gate, "mode": "fail_all", "nvme_sct": 3,
			"nvme_sc": 2})
	drain := ctaSeq(t, w.harness, tgt.MethodDnvGateSuspend,
		map[string]any{"name": n.gate, "deadline_ms": 10000, "action": "resume"})
	resume := ctaSeq(t, w.harness, tgt.MethodDnvGateResume,
		map[string]any{"name": n.gate})
	if ana == 0 || mode < ana || drain < mode || resume < drain {
		t.Fatalf("park order: ana %d, fail_all %d, drain %d, resume %d: %v",
			ana, mode, drain, resume, ctaMuts(w.harness))
	}
	gi := r.GetCntlrInfo().GetNsIdToGateInfo()[testNs]
	if !gi.GetParkedDrained() || gi.GetMode() != pb.GateMode_GATE_MODE_FAIL_ALL {
		t.Fatalf("gate info %v", gi)
	}
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "inaccessible" {
		t.Fatalf("ana %v", g)
	}
	if info, _ := ctaRead(t, w.harness); !info.GetNsIdToGateInfo()[testNs].
		GetParkedDrained() {
		t.Fatalf("the read's gate info %v", info.GetNsIdToGateInfo()[testNs])
	}

	// A re-send at a higher revision: still parked and drained, at the new
	// revision, with nothing driven again.
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, parked(4))
	if m := ctaMuts(w.harness); len(m) != 0 {
		t.Fatalf("a parked re-send: %v", m)
	}
	if !r.GetCntlrInfo().GetNsIdToGateInfo()[testNs].GetParkedDrained() {
		t.Fatalf("not drained at the new revision")
	}

	// The unpark: the gate passes again and the group is optimized.
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, fenceAll(cntlrReq(5, term, true)))
	gi = r.GetCntlrInfo().GetNsIdToGateInfo()[testNs]
	if gi.GetParkedDrained() || gi.GetMode() != pb.GateMode_GATE_MODE_PASS {
		t.Fatalf("unparked gate info %v", gi)
	}
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "optimized" {
		t.Fatalf("ana %v once unparked", g)
	}
	if ctaSeq(t, w.harness, tgt.MethodDnvGateSetMode,
		map[string]any{"mode": "pass"}) == 0 {
		t.Fatalf("no mode set back: %v", ctaMuts(w.harness))
	}
}

// Gate modes by level on a serving primary: pass at readwrite, fail_writes
// at readonly and no_clone; below the store levels the gate is released (no
// base, or its base closed in fail_all until the release's deadline) and
// the group is inaccessible; back at readwrite the gate passes again and
// the group is optimized.
func TestCtaGateModesPerLevel(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	n := ctaNamesOf()
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	cases := []struct {
		level pb.SpLevel
		mode  pb.GateMode
		state pb.GateState
		ana   string
	}{
		{pb.SpLevel_SP_LEVEL_READONLY, pb.GateMode_GATE_MODE_FAIL_WRITES,
			pb.GateState_GATE_STATE_ACTIVE, "optimized"},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, pb.GateMode_GATE_MODE_FAIL_WRITES,
			pb.GateState_GATE_STATE_ACTIVE, "optimized"},
		{pb.SpLevel_SP_LEVEL_READWRITE, pb.GateMode_GATE_MODE_PASS,
			pb.GateState_GATE_STATE_ACTIVE, "optimized"},
		{pb.SpLevel_SP_LEVEL_NO_STORE, pb.GateMode_GATE_MODE_NONE,
			pb.GateState_GATE_STATE_NO_BASE, "inaccessible"},
		{pb.SpLevel_SP_LEVEL_READWRITE, pb.GateMode_GATE_MODE_PASS,
			pb.GateState_GATE_STATE_ACTIVE, "optimized"},
	}
	for i, c := range cases {
		req := fenceAll(cntlrReq(uint64(3+i), term, true))
		req.SpLevel = c.level
		r := ctaSyncup(t, w.harness, req)
		gi := r.GetCntlrInfo().GetNsIdToGateInfo()[testNs]
		released := c.state == pb.GateState_GATE_STATE_NO_BASE &&
			gi.GetState() == pb.GateState_GATE_STATE_SUSPENDED &&
			gi.GetMode() == pb.GateMode_GATE_MODE_FAIL_ALL
		if (gi.GetState() != c.state && !released) ||
			(c.mode != pb.GateMode_GATE_MODE_NONE && gi.GetMode() != c.mode) {
			t.Fatalf("%v: gate info %v", c.level, gi)
		}
		if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != c.ana {
			t.Fatalf("%v: ana %v", c.level, g)
		}
		if g := ctaGate(t, w.harness, n.gate); g == nil {
			t.Fatalf("%v: the gate is gone", c.level)
		}
	}
}

// A subsystem of the request's NQN that dnv did not make (another model) is
// an error row and is left untouched: no namespace, listener or host is
// added to it, it is not deleted, and the node sweep never removes it.
func TestCtaForeignSubsystem(t *testing.T) {
	h := ctaHarness(t)
	if err := h.client.NvmfCreateSubsystem(h.ctx, tgt.NvmfCreateSubsystemParams{
		NQN: testNqn, SerialNumber: "SPDK0001", ModelNumber: "SPDK bdev Controller",
		MaxNamespaces: 4}); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	r := ctaSyncup(t, h, cntlrReq(2, 5, false))
	ctaStatus(t, "foreign subsystem", ctaSs(r.GetCntlrInfo()),
		pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_NONE)
	for _, c := range h.fake.Mutations() {
		m := map[string]any{}
		if c.Params != nil {
			_ = json.Unmarshal(c.Params, &m)
		}
		if m["nqn"] == testNqn {
			t.Fatalf("the foreign subsystem touched: %s %s", c.Method, c.Params)
		}
	}
	// Dropped from the CN's request and past every grace: still there.
	h.syncupCn(cnReq(2))
	h.clock.advance(common.OrphanGrace * 2)
	h.syncupCn(cnReq(3))
	subs, err := h.client.NvmfGetSubsystems(h.ctx, testNqn)
	if err != nil || len(subs) != 1 {
		t.Fatalf("the foreign subsystem swept: %v %v", subs, err)
	}
}

// A promoted primary whose legs are not confirmed yet keeps its namespace's
// group inaccessible and its gate with no base; once the confirmations come
// (a re-send at an equal revision) and the lease wait ends, the group moves
// to optimized.
func TestCtaPromotionWaitsInaccessible(t *testing.T) {
	const term = 6
	w := ctaNew(t, term)
	n := ctaNamesOf()
	ctaSyncup(t, w.harness, cntlrReq(2, 5, false))
	r := ctaSyncup(t, w.harness, cntlrReq(3, term, true))
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "inaccessible" {
		t.Fatalf("ana %v with no leg confirmed", g)
	}
	if g := ctaGate(t, w.harness, n.gate); g.Base != nil {
		t.Fatalf("gate %+v with no leg confirmed", g)
	}
	for id := range r.GetCntlrInfo().GetLegIdToLeg() {
		ctaStatus(t, fmt.Sprintf("leg %x", id),
			r.GetCntlrInfo().GetLegIdToLeg()[id], pb.ResStatus_RES_STATUS_PENDING,
			pb.ResReason_RES_REASON_NONE)
	}
	if muts := ctaMuts(w.harness); slices.Contains(muts,
		tgt.MethodBdevNvmeAttachController) {
		t.Fatalf("an unconfirmed leg attached: %v", muts)
	}
	ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "inaccessible" {
		t.Fatalf("ana %v before the lease", g)
	}
	ctaServed(t, w.harness, term)
	if g := ctaAnaGroups(t, w.harness, testNqn); g[1] != "optimized" {
		t.Fatalf("ana %v once served", g)
	}
}

// The hosts follow the request: a missing host is added; a host the
// request drops is removed once every gate of the subsystem is idle, and
// kept while a gate holds IO.
func TestCtaHostsFollowTheRequest(t *testing.T) {
	h := ctaHarness(t)
	n := ctaNamesOf()
	const other = "nqn.2026-12.io.test:other"
	hosts := func(rev uint64, list ...string) *pb.SyncupCntlrRequest {
		req := cntlrReq(rev, 5, false)
		req.NqnToSubsystem[testNqn].AllowedHosts = list
		return req
	}
	ctaSyncup(t, h, hosts(2, "nqn.2026-12.io.test:host", other))
	if n := len(ctaCalls(t, h, tgt.MethodNvmfSubsystemAddHost, nil)); n != 2 {
		t.Fatalf("%d hosts added", n)
	}

	ctaBase(t, h, n.gate)
	ctaHoldIO(t, h, n.gate)
	h.fake.ResetCalls()
	ctaSyncup(t, h, hosts(3, "nqn.2026-12.io.test:host"))
	if n := len(ctaCalls(t, h, tgt.MethodNvmfSubsystemRemoveHost, nil)); n != 0 {
		t.Fatalf("a host removed while a gate holds IO")
	}

	if _, err := h.client.DnvGateResume(h.ctx,
		tgt.DnvGateResumeParams{Name: n.gate}); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	ctaSyncup(t, h, hosts(4, "nqn.2026-12.io.test:host"))
	rm := ctaCalls(t, h, tgt.MethodNvmfSubsystemRemoveHost,
		map[string]any{"host": other})
	if len(rm) != 1 {
		t.Fatalf("%d removals of the dropped host: %v", len(rm), ctaMuts(h))
	}
	subs, err := h.client.NvmfGetSubsystems(h.ctx, testNqn)
	if err != nil || len(subs) != 1 {
		t.Fatal(subs, err)
	}
	for _, hh := range subs[0].Hosts {
		if hh.NQN == other {
			t.Fatalf("the dropped host stays: %v", subs[0].Hosts)
		}
	}
}

// A host-facing NQN two pools' cntlrs of the node name is built by one of
// them alone, the one whose serial the subsystem carries (else the first
// by pool and cntlr); the other's subsystem row reads ERROR with
// RES_REASON_SHARED_NQN and it adds nothing to the subsystem. When the
// builder's cntlr leaves the node, the other builds: the subsystem, which
// carries the leaver's serial, is made again with its own.
func TestCtaSharedNqn(t *testing.T) {
	h := ctaHarness(t)
	a := cntlrReq(2, 5, false)
	b := cntlrReq(2, 5, false)
	b.CntlrPointer = testPtr(testSp+1, testCntlr+1)
	ssB := b.NqnToSubsystem[testNqn]
	ssB.SsId = 0x99
	ssB.Serial = common.NvmeSerial(0x99)
	ssB.NsList[0].NsId = 0x98
	ssB.NsList[0].NsIdx = 2
	ssB.NsList[0].DevUuid = "7c8f3d2b-4a5e-4f6b-9cad-1e2f3a4b5c6d"
	ssB.NsList[0].DevNguid = "7c8f3d2b4a5e4f6b9cad1e2f3a4b5c6d"
	h.syncupCn(cnReq(1, a.CntlrPointer, b.CntlrPointer))
	ra := h.syncupCntlr(a)
	ctaStatus(t, "builder", ctaSs(ra.GetCntlrInfo()), pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE)
	h.fake.ResetCalls()
	rb := h.syncupCntlr(b)
	sb := rb.GetCntlrInfo().GetSsIdToSubsystem()[0x99]
	if sb.GetReason() != pb.ResReason_RES_REASON_SHARED_NQN ||
		sb.GetStatus() == pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("the other cntlr's row %v", sb)
	}
	// Its namespace and gate are not built, for the same reason (not a
	// MISSING row with no reason, which the worker would read as lost).
	ctaStatus(t, "the other cntlr's namespace",
		rb.GetCntlrInfo().GetNsIdToNamespace()[0x98],
		pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_SHARED_NQN)
	ctaStatus(t, "the other cntlr's gate", rb.GetCntlrInfo().GetNsIdToGate()[0x98],
		pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_SHARED_NQN)
	for _, c := range h.fake.Mutations() {
		m := map[string]any{}
		if c.Params != nil {
			_ = json.Unmarshal(c.Params, &m)
		}
		if m["nqn"] == testNqn {
			t.Fatalf("the other cntlr changed the subsystem: %s %s", c.Method,
				c.Params)
		}
	}
	subs, err := h.client.NvmfGetSubsystems(h.ctx, testNqn)
	if err != nil || len(subs) != 1 || subs[0].SerialNumber != common.NvmeSerial(testSs) {
		t.Fatalf("subsystem %v %v", subs, err)
	}

	// The builder's cntlr leaves the node: b builds its own.
	h.syncupCn(cnReq(2, b.CntlrPointer))
	b.Revision = 3
	rb = h.syncupCntlr(b)
	h.clock.advance(common.OrphanGrace * 2)
	b.Revision = 4
	rb = h.syncupCntlr(b)
	subs, err = h.client.NvmfGetSubsystems(h.ctx, testNqn)
	if err != nil || len(subs) != 1 || subs[0].SerialNumber != common.NvmeSerial(0x99) {
		t.Fatalf("subsystem after the builder left: %v %v", subs, err)
	}
	ctaStatus(t, "the new builder", rb.GetCntlrInfo().GetSsIdToSubsystem()[0x99],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if len(subs[0].Namespaces) != 1 || subs[0].Namespaces[0].Nsid != 2 {
		t.Fatalf("namespaces %+v", subs[0].Namespaces)
	}
}

// A move of the listener's ANA group to optimized that dnv_tgt refuses on
// a served term (the lease waiter's step 14) leaves the namespace with no
// optimized path: the cntlr's read names it in its verdict (the leftover
// code), so that the worker sends the request again, and the re-send moves
// it; term_served waits for the move.
func TestCtaFailedAnaMoveIsRetried(t *testing.T) {
	const term = 5
	refused := func(t *testing.T) *legsWorld {
		w := ctaNew(t, term)
		w.fake.AddFault(tgtfake.Fault{
			Method: tgt.MethodNvmfSubsystemListenerSetAnaState,
			Match:  tgtfake.ParamIs("ana_state", "optimized"), Times: 1,
			Code: -1})
		ctaSyncup(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		ctaServed(t, w.harness, term)
		if a := ctaAnaGroups(t, w.harness, testNqn); a[1] == "optimized" {
			t.Fatalf("ana %v after a refused move", a)
		}
		return w
	}
	t.Run("the re-send moves it", func(t *testing.T) {
		w := refused(t)
		info, _ := ctaRead(t, w.harness)
		if info.GetTermServed() != 0 {
			t.Fatalf("term served %d with no optimized path",
				info.GetTermServed())
		}
		r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" {
			t.Fatalf("ana %v after the re-send", a)
		}
		ctaStatus(t, "namespace", r.GetCntlrInfo().GetNsIdToNamespace()[testNs],
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
		if r.GetCntlrInfo().GetTermServed() != term || code(r) != 0 {
			t.Fatalf("after the re-send: %v, term served %d", r.GetAgentReply(),
				r.GetCntlrInfo().GetTermServed())
		}
	})
	t.Run("the read names it", func(t *testing.T) {
		w := refused(t)
		info, verdict := ctaRead(t, w.harness)
		if verdict.GetCode() != common.ReplyCodeLeftover {
			t.Fatalf("a served primary whose namespace's group is not "+
				"optimized reads %v", verdict)
		}
		ctaStatus(t, "namespace", info.GetNsIdToNamespace()[testNs],
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_DIFFERS)
	})
}

// Every row of a serving primary names its object (res_name): the
// subsystem by its NQN, the namespace by NQN and nsid, the gate, the leg's
// controller, the mirror, the concat and the store by their names, the
// lvol by its alias; each reads OK, and the typed fields are given.
func TestCtaRowNames(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	r := ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	info := r.GetCntlrInfo()
	p := w.pass()
	rows := map[string]*pb.ResInfo{
		testNqn:             ctaSs(info),
		testNqn + " nsid 1": info.GetNsIdToNamespace()[testNs],
		n.gate:              info.GetNsIdToGate()[testNs],
		n.md:                info.GetGrpIdToMirror()[testMdGrp],
		n.data:              info.GetGrpIdToMirror()[testDataGrp],
		n.concat:            info.GetSliceIdToConcat()[testSlice],
		n.store:             info.GetSliceIdToStore()[testSlice],
		n.lvol:              info.GetTdIdToVolume()[testTd].GetSliceIdToLvol()[testSlice],
		p.legCtrl(0x21):     legRow(info, 0x21),
		p.legCtrl(0x24):     legRow(info, 0x24),
	}
	for name, row := range rows {
		if row.GetResName() != name {
			t.Errorf("row %v, want the name %s", row, name)
		}
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("row %v not OK", row)
		}
	}
	if info.GetNsIdToGateInfo()[testNs] == nil ||
		info.GetSliceIdToStoreInfo()[testSlice] == nil ||
		len(info.GetGrpIdToMirrorInfo()) != 2 || info.GetTermServed() != term {
		t.Fatalf("typed fields %v", info)
	}
	if info.GetStackLeft() || info.GetReleased() != 0 || len(info.GetHeldLegList()) != 0 {
		t.Fatalf("a serving primary's stack_left %v released %d held %v",
			info.GetStackLeft(), info.GetReleased(), info.GetHeldLegList())
	}
}
