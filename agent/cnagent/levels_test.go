package cnagent

import (
	"slices"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The ladder of levels on a primary's stack (layersOf): what each
// level keeps stays, what it does not keep the sweep removes, top down.
// READONLY and NO_CLONE keep every layer (their gates fail writes);
// NO_STORE keeps the subsystem, the namespaces, the legs and the mirrors;
// NO_MIRROR and NO_MIGRATION the subsystem, the namespaces and the legs;
// NO_SIDE the subsystem and the namespaces; DISABLE nothing. Below
// NO_CLONE a gate keeps no base (the build releases it).
func TestLifecycleLevelsLadder(t *testing.T) {
	all := []string{"ctrlr", "mirror", "concat", "store", "gate", "base", "subsystem"}
	for _, tc := range []struct {
		level pb.SpLevel
		keep  []string
	}{
		{pb.SpLevel_SP_LEVEL_READWRITE, all},
		{pb.SpLevel_SP_LEVEL_READONLY, all},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, all},
		{pb.SpLevel_SP_LEVEL_NO_STORE, []string{"ctrlr", "mirror", "gate", "subsystem"}},
		{pb.SpLevel_SP_LEVEL_NO_MIRROR, []string{"ctrlr", "gate", "subsystem"}},
		{pb.SpLevel_SP_LEVEL_NO_MIGRATION, []string{"ctrlr", "gate", "subsystem"}},
		{pb.SpLevel_SP_LEVEL_NO_SIDE, []string{"gate", "subsystem"}},
		{pb.SpLevel_SP_LEVEL_DISABLE, nil},
	} {
		t.Run(tc.level.String(), func(t *testing.T) {
			h := lcHarness(t)
			req := lcPrimaryReq(2, 5)
			req.SpLevel = tc.level
			lcHold(h, req)
			inst, _ := h.s.dp.current()
			if err := h.s.saveTerm(h.ctx, req, 5, true, inst); err != nil {
				t.Fatal(err)
			}
			st := lcBuild(h, 5, anaInaccessible, false)
			p := h.pass()
			if !p.layers.has(layerBases) {
				p.releaseGate(st.gate, 0)
			}
			p.sweepCntlr(true)
			h.clock.advance(common.OrphanGrace + time.Second)
			p = h.pass()
			p.sweepCntlr(true)
			if left := lcLeft(h, st); !slices.Equal(left, tc.keep) {
				t.Errorf("kept %v, want %v (verdict %v)", left, tc.keep,
					p.sweep.Reply())
			}
			if len(tc.keep) == len(all) && !p.sweep.Clean() {
				t.Errorf("a level that keeps everything: %v", p.sweep.Reply())
			}
		})
	}
}

// A standby keeps the subsystem and the namespaces of its level alone,
// whatever the level above it keeps for a primary.
func TestLifecycleLevelsStandby(t *testing.T) {
	for _, level := range []pb.SpLevel{pb.SpLevel_SP_LEVEL_READWRITE,
		pb.SpLevel_SP_LEVEL_NO_STORE, pb.SpLevel_SP_LEVEL_NO_SIDE} {
		if got := layersOf(false, level); got != layerSubsystem|layerNamespaces {
			t.Errorf("%v: a standby holds %b", level, got)
		}
	}
	if layersOf(false, pb.SpLevel_SP_LEVEL_DISABLE) != 0 {
		t.Error("a standby at DISABLE holds something")
	}
	if layersOf(true, pb.SpLevel_SP_LEVEL_NO_CLONE).has(layerHydrate) {
		t.Error("NO_CLONE runs hydrators")
	}
}
