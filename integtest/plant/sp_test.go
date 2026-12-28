// Tests of the pool plan PutSp joins its five lists into: the wiring
// validation that refuses every dangling reference and duplicate id, the
// leg count and next_id it derives, the slot-list rules, and the geometry
// it lays the groups out by. None of them needs etcd.
package plant

import (
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// smokeSpec is worker_test.sh's case S placement: two cntlrs, one slice, a
// metadata group of 1 extent and a data group of 2, two legs each, four
// sides on two DNs.
func smokeSpec() SpSpec {
	return SpSpec{
		Name:  "sp0",
		Id:    1,
		Slots: []uint32{0, 1, 2},
		Cntlrs: []CntlrSpec{
			{CntlrId: 1, CnId: 1, Slot: 0, Primary: true},
			{CntlrId: 2, CnId: 2, Slot: 1, Primary: false},
		},
		Slices: []SliceSpec{{SliceId: 1, SliceIdx: 0}},
		Groups: []GroupSpec{
			{SliceId: 1, GrpId: 2, Meta: true, ExtCnt: 1},
			{SliceId: 1, GrpId: 5, Meta: false, ExtCnt: 2},
		},
		Legs: []LegSpec{
			{GrpId: 2, LegId: 3, LegIdx: 0},
			{GrpId: 2, LegId: 4, LegIdx: 1},
			{GrpId: 5, LegId: 6, LegIdx: 0},
			{GrpId: 5, LegId: 7, LegIdx: 1},
		},
		Sides: []SideSpec{
			{LegId: 3, SideId: 8, DnId: 1},
			{LegId: 4, SideId: 9, DnId: 2},
			{LegId: 6, SideId: 10, DnId: 1},
			{LegId: 7, SideId: 11, DnId: 2},
		},
	}
}

func TestNewSpPlan(t *testing.T) {
	plan, err := newSpPlan(smokeSpec())
	if err != nil {
		t.Fatalf("newSpPlan failed: %v", err)
	}
	if plan.legCnt != 2 {
		t.Fatalf("plan.legCnt = %d, want 2", plan.legCnt)
	}
	// next_id must be past every id the caller assigned.
	if plan.nextId != 12 {
		t.Fatalf("next_id = %d, want 12", plan.nextId)
	}
	if plan.grpOfLeg[6] != 5 || plan.grpOfLeg[3] != 2 {
		t.Fatalf("grpOfLeg = %v", plan.grpOfLeg)
	}
	if len(plan.sides) != 4 || len(plan.legs) != 4 {
		t.Fatalf("plan has %d sides / %d legs", len(plan.sides), len(plan.legs))
	}
	if got := plan.slots; len(got) != 3 || got[2] != 2 {
		t.Fatalf("slots = %v, want the spec's 0,1,2", got)
	}
}

// TestNewSpPlanSlotsDefaultToAll pins the empty slot list: every cntlid slot
// a CN has, in order.
func TestNewSpPlanSlotsDefaultToAll(t *testing.T) {
	spec := smokeSpec()
	spec.Slots = nil
	plan, err := newSpPlan(spec)
	if err != nil {
		t.Fatalf("newSpPlan failed: %v", err)
	}
	if len(plan.slots) != common.CntlidSlotCnt {
		t.Fatalf("slots = %v, want %d of them", plan.slots,
			common.CntlidSlotCnt)
	}
	for i, slot := range plan.slots {
		if slot != uint32(i) {
			t.Fatalf("slots = %v, want 0 to %d in order", plan.slots,
				common.CntlidSlotCnt-1)
		}
	}
}

func TestNewSpPlanRejectsBadWiring(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(spec *SpSpec)
		want   string
	}{
		{
			name: "dangling group slice",
			mutate: func(spec *SpSpec) {
				spec.Groups[0] = GroupSpec{
					SliceId: 9, GrpId: 2, Meta: true, ExtCnt: 1,
				}
			},
			want: "no slice with id",
		},
		{
			name: "dangling leg group",
			mutate: func(spec *SpSpec) {
				spec.Legs[0] = LegSpec{GrpId: 9, LegId: 3, LegIdx: 0}
			},
			want: "no group with id",
		},
		{
			name: "dangling side leg",
			mutate: func(spec *SpSpec) {
				spec.Sides[0] = SideSpec{LegId: 9, SideId: 8, DnId: 1}
			},
			want: "no leg with id",
		},
		{
			name: "duplicate side id",
			mutate: func(spec *SpSpec) {
				spec.Sides[1] = SideSpec{LegId: 4, SideId: 8, DnId: 2}
			},
			want: "side id 0x8 is used twice",
		},
		{
			name: "duplicate leg id",
			mutate: func(spec *SpSpec) {
				spec.Legs[1] = LegSpec{GrpId: 2, LegId: 3, LegIdx: 1}
			},
			want: "leg id 0x3 is used twice",
		},
		{
			name: "duplicate cntlr id",
			mutate: func(spec *SpSpec) {
				spec.Cntlrs[1] = CntlrSpec{CntlrId: 1, CnId: 2, Slot: 1}
			},
			want: "cntlr id 0x1 is used twice",
		},
		{
			name: "id zero",
			mutate: func(spec *SpSpec) {
				spec.Slices[0] = SliceSpec{SliceId: 0, SliceIdx: 0}
			},
			want: "never valid",
		},
		{
			name: "two primaries",
			mutate: func(spec *SpSpec) {
				spec.Cntlrs[1] = CntlrSpec{
					CntlrId: 2, CnId: 2, Slot: 1, Primary: true,
				}
			},
			want: "exactly one cntlr must be primary",
		},
		{
			name: "no primary",
			mutate: func(spec *SpSpec) {
				spec.Cntlrs[0] = CntlrSpec{CntlrId: 1, CnId: 1, Slot: 0}
			},
			want: "exactly one cntlr must be primary",
		},
		{
			name: "shared cntlid slot",
			mutate: func(spec *SpSpec) {
				spec.Cntlrs[1] = CntlrSpec{CntlrId: 2, CnId: 2, Slot: 0}
			},
			want: "already taken by cntlr",
		},
		{
			name: "slot outside the slot list",
			mutate: func(spec *SpSpec) {
				spec.Cntlrs[1] = CntlrSpec{CntlrId: 2, CnId: 2, Slot: 7}
			},
			want: "is not in the slot list",
		},
		{
			name: "a second side of a leg",
			mutate: func(spec *SpSpec) {
				spec.Sides = append(spec.Sides,
					SideSpec{LegId: 3, SideId: 20, DnId: 3})
			},
			want: "has a side already",
		},
		{
			name: "two cntlrs on one cn",
			mutate: func(spec *SpSpec) {
				spec.Cntlrs[1] = CntlrSpec{CntlrId: 2, CnId: 1, Slot: 1}
			},
			want: "already hosts a cntlr of this sp",
		},
		{
			name: "a group of four legs",
			mutate: func(spec *SpSpec) {
				for i := range uint64(2) {
					spec.Legs = append(spec.Legs, LegSpec{
						GrpId: 5, LegId: 20 + i, LegIdx: 2 + uint32(i)})
					spec.Sides = append(spec.Sides, SideSpec{
						LegId: 20 + i, SideId: 30 + i, DnId: 3 + i})
				}
			},
			want: "has 4 legs",
		},
		{
			name: "a slice with no metadata group",
			mutate: func(spec *SpSpec) {
				spec.Groups[0].Meta = false
			},
			want: "want one metadata group",
		},
		{
			name: "a slice with no data group",
			mutate: func(spec *SpSpec) {
				spec.Groups[1].Meta = true
			},
			want: "want one metadata group and at least one data group",
		},
		{
			name: "two legs of one group on one dn",
			mutate: func(spec *SpSpec) {
				spec.Sides[1] = SideSpec{LegId: 4, SideId: 9, DnId: 1}
			},
			want: "already carries side",
		},
		{
			name: "duplicate leg_idx",
			mutate: func(spec *SpSpec) {
				spec.Legs[1] = LegSpec{GrpId: 2, LegId: 4, LegIdx: 0}
			},
			want: "already used by leg",
		},
		{
			name: "duplicate slice_idx",
			mutate: func(spec *SpSpec) {
				spec.Slices = append(spec.Slices,
					SliceSpec{SliceId: 12, SliceIdx: 0})
			},
			want: "already used by slice",
		},
		{
			name: "group with no leg",
			mutate: func(spec *SpSpec) {
				spec.Groups = append(spec.Groups, GroupSpec{
					SliceId: 1, GrpId: 20, ExtCnt: 2,
				})
			},
			want: "has no leg",
		},
		{
			name: "leg with no side",
			mutate: func(spec *SpSpec) {
				spec.Legs = append(spec.Legs,
					LegSpec{GrpId: 2, LegId: 20, LegIdx: 2})
			},
			want: "has no side",
		},
		{
			name: "group of no extent",
			mutate: func(spec *SpSpec) {
				spec.Groups[1].ExtCnt = 0
			},
			want: "a data group's ext_cnt must not be zero",
		},
		{
			name: "slot past the CN's slots",
			mutate: func(spec *SpSpec) {
				spec.Slots = []uint32{0, 1, common.CntlidSlotCnt}
			},
			want: "CntlidSlotCnt",
		},
		{
			name: "slot listed twice",
			mutate: func(spec *SpSpec) {
				spec.Slots = []uint32{0, 1, 1}
			},
			want: "appears twice",
		},
		{
			name: "fewer slots than cntlrs",
			mutate: func(spec *SpSpec) {
				spec.Slots = []uint32{0}
			},
			want: "is not in the slot list",
		},
		{
			name: "undefined level",
			mutate: func(spec *SpSpec) {
				spec.Level = pb.SpLevel(47)
			},
			want: "not a defined SpLevel",
		},
		{
			name: "no name",
			mutate: func(spec *SpSpec) {
				spec.Name = ""
			},
			want: "name is empty",
		},
		{
			name: "sp id zero",
			mutate: func(spec *SpSpec) {
				spec.Id = 0
			},
			want: "sp id 0 is never valid",
		},
		{
			name: "shard past the buckets",
			mutate: func(spec *SpSpec) {
				spec.Shard = common.ShardBucketSize
			},
			want: "out of range",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := smokeSpec()
			tc.mutate(&spec)
			err := spec.Check()
			if err == nil {
				t.Fatalf("Check succeeded, want %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestNewSpPlanRequiresEveryPart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(spec *SpSpec)
		want   string
	}{
		{"no cntlr", func(spec *SpSpec) { spec.Cntlrs = nil },
			"at least one cntlr is required"},
		{"no slice", func(spec *SpSpec) { spec.Slices = nil },
			"at least one slice is required"},
		{"no group", func(spec *SpSpec) { spec.Groups = nil },
			"want one metadata group"},
		// A slot list shorter than the cntlrs leaves two of them on one
		// slot, which the distinct-slot rule refuses (architecture.md,
		// cntlid slots).
		{"fewer slots than cntlrs", func(spec *SpSpec) {
			spec.Cntlrs = []CntlrSpec{
				{CntlrId: 1, CnId: 1, Slot: 0, Primary: true},
				{CntlrId: 2, CnId: 2, Slot: 0},
			}
			spec.Slots = []uint32{0}
		}, "cntlid slot 0 already taken by cntlr 0x1"},
	} {
		spec := smokeSpec()
		tc.mutate(&spec)
		_, err := newSpPlan(spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("a plan with %s = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestPlanGeometry pins how PutSp lays a pool's groups out
// (model.SliceGeometryOf): each data group's data size from its own
// extents, the metadata group's the slice's metadata region, its extents the
// fewest that hold it when the spec gives 0, the spec's when they hold it,
// and a refusal when they do not.
func TestPlanGeometry(t *testing.T) {
	const extentSize = uint64(common.MinDnExtSize)
	bdev := model.ResolveBdevConf(&pb.BdevConf{
		RedundConf: RedundConf(2, 0),
	})
	spec := smokeSpec()
	spec.Groups[0].ExtCnt = 0
	plan, err := newSpPlan(spec)
	if err != nil {
		t.Fatalf("newSpPlan: %v", err)
	}
	byId, inOrder, sliceGeo, err := plan.geometry(extentSize, bdev)
	if err != nil {
		t.Fatalf("geometry: %v", err)
	}
	want, err := model.SliceGeometryOf(2, extentSize, bdev)
	if err != nil {
		t.Fatalf("SliceGeometryOf: %v", err)
	}
	if sliceGeo[1] != want {
		t.Errorf("slice geometry = %+v, want %+v", sliceGeo[1], want)
	}
	meta, data := byId[2], byId[5]
	if !meta.Meta || meta.ExtCnt != want.MdExtCnt ||
		meta.DataSize != want.MdSize {
		t.Errorf("metadata group = %+v, want %d extents of %d bytes", meta,
			want.MdExtCnt, want.MdSize)
	}
	if data.Meta || data.ExtCnt != 2 || data.DataSize != want.DataSize {
		t.Errorf("data group = %+v, want 2 extents of %d bytes", data,
			want.DataSize)
	}
	if len(inOrder) != 2 || inOrder[0] != meta || inOrder[1] != data {
		t.Errorf("groups in order = %+v", inOrder)
	}

	spec.Groups[0].ExtCnt = want.MdExtCnt + 1
	plan, _ = newSpPlan(spec)
	if byId, _, _, err = plan.geometry(extentSize, bdev); err != nil ||
		byId[2].ExtCnt != want.MdExtCnt+1 {
		t.Errorf("a metadata group of %d extents = %+v, %v; want it kept",
			want.MdExtCnt+1, byId[2], err)
	}
	if want.MdExtCnt > 1 {
		spec.Groups[0].ExtCnt = want.MdExtCnt - 1
		plan, _ = newSpPlan(spec)
		if _, _, _, err = plan.geometry(extentSize, bdev); err == nil ||
			!strings.Contains(err.Error(), "do not hold the metadata") {
			t.Errorf("a metadata group too small = %v, want a refusal", err)
		}
	}
}
