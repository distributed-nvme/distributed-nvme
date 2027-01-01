package cnagent

import (
	"slices"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The levels through the agent's RPC entry points (layersOf): each
// level keeps its layers of a serving primary's stack, the sweep removes
// the rest at once (a syncup dropped them), the rows of what the level does
// not keep read MISSING with RES_REASON_SP_LEVEL, and the way back up
// builds the same stack again with nothing made anew.

// tbKinds lists the kinds of the harness pool's objects the CN node holds:
// "ctrlr", "mirror", "concat", "store", "lvol", "gate", "base",
// "subsystem".
func (w *tbWorld) kinds() []string {
	w.t.Helper()
	st := w.names()
	out := lcLeft(w.harness, st)
	pr := w.probe()
	if lv, err := pr.Lvols(st.store); err == nil && lv[st.lvol] != nil {
		out = append(out, "lvol")
	}
	return out
}

func TestTbLevelsKeepTheirLayers(t *testing.T) {
	all := []string{"ctrlr", "mirror", "concat", "store", "lvol", "gate",
		"base", "subsystem"}
	for _, tc := range []struct {
		level pb.SpLevel
		keep  []string
		mode  string
		ana   string
	}{
		{pb.SpLevel_SP_LEVEL_READONLY, all, tgt.GateModeFailWrites, anaOptimized},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, all, tgt.GateModeFailWrites, anaOptimized},
		{pb.SpLevel_SP_LEVEL_NO_STORE,
			[]string{"ctrlr", "mirror", "gate", "subsystem"}, "", anaInaccessible},
		{pb.SpLevel_SP_LEVEL_NO_MIRROR,
			[]string{"ctrlr", "gate", "subsystem"}, "", anaInaccessible},
		{pb.SpLevel_SP_LEVEL_NO_MIGRATION,
			[]string{"ctrlr", "gate", "subsystem"}, "", anaInaccessible},
		{pb.SpLevel_SP_LEVEL_NO_SIDE, []string{"gate", "subsystem"}, "",
			anaInaccessible},
		{pb.SpLevel_SP_LEVEL_DISABLE, nil, "", ""},
	} {
		t.Run(tc.level.String(), func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			req := tbPrimary(3, 5)
			req.SpLevel = tc.level
			r := w.sync(req)
			got := w.kinds()
			slices.Sort(got)
			want := slices.Clone(tc.keep)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("node holds %v, want %v", got, want)
			}
			if tc.mode != "" {
				if g := lcGate(w.harness); g.Mode.Mode != tc.mode {
					t.Errorf("gate mode %q, want %q", g.Mode.Mode, tc.mode)
				}
			}
			if a := w.ana(testNqn, 1); a != tc.ana {
				t.Errorf("listener %q, want %q", a, tc.ana)
			}
			info := r.GetCntlrInfo()
			suppressed := func(what string, row *pb.ResInfo, kept bool) {
				t.Helper()
				if kept {
					if row.GetReason() == pb.ResReason_RES_REASON_SP_LEVEL {
						t.Errorf("%s row %v suppressed at a level that keeps it",
							what, row)
					}
					return
				}
				if row.GetStatus() != pb.ResStatus_RES_STATUS_MISSING ||
					row.GetReason() != pb.ResReason_RES_REASON_SP_LEVEL {
					t.Errorf("%s row %v, want MISSING SP_LEVEL", what, row)
				}
			}
			keeps := func(k string) bool { return slices.Contains(tc.keep, k) }
			suppressed("store", info.GetSliceIdToStore()[testSlice], keeps("store"))
			suppressed("mirror", info.GetGrpIdToMirror()[testMdGrp], keeps("mirror"))
			suppressed("leg", info.GetLegIdToLeg()[0x21], keeps("ctrlr"))
			suppressed("lvol", tbLvolRow(info, testTd, testSlice), keeps("lvol"))
			if tc.level == pb.SpLevel_SP_LEVEL_DISABLE {
				suppressed("subsystem", info.GetSsIdToSubsystem()[testSs], false)
			}

			// Back to READWRITE: the same stack, nothing made anew, the
			// term served as before.
			w.fake.ResetCalls()
			r = w.sync(tbPrimary(4, 5))
			for _, m := range []string{tgt.MethodDnvMirrorCreate,
				tgt.MethodBdevLvolCreateLvstore, tgt.MethodBdevLvolCreate} {
				if n := len(w.calls(m)); n != 0 {
					t.Errorf("back at READWRITE: %d %s", n, m)
				}
			}
			got = w.kinds()
			slices.Sort(got)
			want = slices.Clone(all)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("back at READWRITE the node holds %v", got)
			}
			if !w.served(5) {
				w.clock.advance(tbLeaseWait())
				w.waitServed(5)
			}
			if a := w.ana(testNqn, 1); a != anaOptimized {
				t.Errorf("back at READWRITE the listener is %q", a)
			}
			if g := lcGate(w.harness); g.Mode.Mode != tgt.GateModePass {
				t.Errorf("back at READWRITE the gate mode is %q", g.Mode.Mode)
			}
		})
	}
}

// A standby keeps the host side alone at every level that keeps it: gates
// with no base and no lease, the listener inaccessible, no leg.
func TestTbStandbyHoldsTheHostSideAlone(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.fake.ResetCalls()
	r := w.sync(cntlrReq(2, 5, false))
	for _, m := range w.mutations() {
		switch m {
		case tgt.MethodBdevNvmeAttachController, tgt.MethodDnvMirrorCreate,
			tgt.MethodDnvMirrorStart, tgt.MethodDnvGateAttach,
			tgt.MethodDnvGateSetLease:
			t.Errorf("a standby sent %s", m)
		}
	}
	if got := w.kinds(); !slices.Equal(got, []string{"gate", "subsystem"}) {
		t.Errorf("a standby holds %v", got)
	}
	if g := lcGate(w.harness); g.Lease != nil && g.Lease.Group != "" {
		t.Errorf("a standby's gate follows a lease %+v", g.Lease)
	}
	if a := w.ana(testNqn, 1); a != anaInaccessible {
		t.Errorf("a standby's listener %q", a)
	}
	if n := len(r.GetCntlrInfo().GetLegIdToLeg()); n != 0 {
		t.Errorf("a standby reports %d leg rows", n)
	}
	if r.GetCntlrInfo().GetStackLeft() {
		t.Error("a standby with no stack reports stack_left")
	}
}

// A leg another claim holds (a passthru made by hand over the leg's bdev)
// refuses the mirror's start with EPERM, "cannot open and claim leg": that
// is not the lease of the term lost, whose refusal the mirror module words
// "the lease of group ... is lost". The primary keeps its term: an error
// row on the mirror naming the leg, no deposition, no freeze; once the
// claim goes, the next converge starts the mirror at the same term.
func TestTbClaimedLegIsNotALostLease(t *testing.T) {
	w := newTbWorldOpts(t, tbOpts{terms: []uint64{5}, testMethods: true})
	w.bringUp(2, 5)
	req := tbPrimary(3, 5)
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
	w.sync(req)
	leg := w.s.nf.LegBdevName(testCluster, testCn, testSp, testLegs[testDataGrp][0])
	if _, err := w.client.BdevPassthruCreate(w.ctx, tgt.BdevPassthruCreateParams{
		BaseBdevName: leg, Name: "held"}); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	r := w.syncupCntlr(tbPrimary(4, 5))
	if d := w.held().deposed; d != 0 {
		t.Fatalf("deposed term %d by a claimed leg: %v", d, w.mutations())
	}
	if n := len(w.calls(tgt.MethodDnvMirrorFreeze)); n != 0 {
		t.Errorf("%d freezes for a claimed leg", n)
	}
	row := r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp]
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), leg) {
		t.Errorf("the data mirror's row %v, want an error naming %s", row, leg)
	}
	if err := w.client.BdevPassthruDelete(w.ctx, "held"); err != nil {
		t.Fatal(err)
	}
	w.sync(tbPrimary(5, 5))
	if d := w.held().deposed; d != 0 {
		t.Fatalf("deposed term %d after the claim went", d)
	}
	got := w.kinds()
	if !slices.Contains(got, "mirror") || !slices.Contains(got, "store") {
		t.Errorf("the claim gone, the node holds %v", got)
	}
}
