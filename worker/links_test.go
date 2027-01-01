package worker

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/integtest/plant"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestTransferHostsAcrossAFailoverOfTheDestination pins the transfers'
// hosts the source pool's requests derive (loadSpLinks): for a transfer of
// the standard pool sp0 that a clone of a second pool sp1 copies from, the
// clone-source host NQN of every cntlr of sp1, one per cntlr and of no
// term, so a failover of sp1 changes none of them and the hydration goes
// on; and sp1's links name the listeners of sp0's cntlrs as the clone's
// paths.
func TestTransferHostsAcrossAFailoverOfTheDestination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	xfer, err := plant.PutXfer(ctx, h.cli, c.cl, c.sp.Ref, plant.XferSpec{
		Name: "x0", OriNqn: c.ss.Nqn, OriNsIdx: 1,
	})
	if err != nil {
		t.Fatalf("PutXfer: %v", err)
	}
	const dstSpId = uint64(2)
	dst, err := plant.PutSp(ctx, h.cli, c.cl, plant.SpSpec{
		Name: "sp1", Id: dstSpId, Shard: stdSpShard + 1,
		Slots:     []uint32{0, 1, 2},
		Threshold: c.spec.threshold,
		Cntlrs: []plant.CntlrSpec{
			{CntlrId: 1, CnId: 2, Slot: 0, Primary: true},
			{CntlrId: 2, CnId: 3, Slot: 1},
		},
		Slices: []plant.SliceSpec{{SliceId: stdSliceId, SliceIdx: 0}},
		Groups: []plant.GroupSpec{
			{SliceId: stdSliceId, GrpId: stdMetaGrpId, Meta: true},
			{SliceId: stdSliceId, GrpId: stdDataGrpId, ExtCnt: 2},
		},
		Legs: []plant.LegSpec{
			{GrpId: stdMetaGrpId, LegId: 3, LegIdx: 0},
			{GrpId: stdMetaGrpId, LegId: 4, LegIdx: 1},
			{GrpId: stdDataGrpId, LegId: 6, LegIdx: 0},
			{GrpId: stdDataGrpId, LegId: 7, LegIdx: 1},
		},
		Sides: []plant.SideSpec{
			{LegId: 3, SideId: 8, DnId: 2}, {LegId: 4, SideId: 9, DnId: 3},
			{LegId: 6, SideId: 10, DnId: 2}, {LegId: 7, SideId: 11, DnId: 3},
		},
	})
	if err != nil {
		t.Fatalf("PutSp sp1: %v", err)
	}
	if _, err := plant.PutTd(ctx, h.cli, c.cl, dst.Ref, plant.TdSpec{
		Name: "td0", Size: 1 << 30,
	}); err != nil {
		t.Fatalf("PutTd sp1: %v", err)
	}
	spec := stdCloneSpec("c0")
	spec.SrcNqn = names.XferNqn(c.cl.Id, stdSpId, xfer.Id)
	if _, err := plant.PutClone(ctx, h.cli, c.cl, dst.Ref, spec); err != nil {
		t.Fatalf("PutClone: %v", err)
	}
	load := func(name string) *model.SpState {
		t.Helper()
		state, err := model.LoadSp(ctx, h.cli, c.cl.Id, name)
		if err != nil {
			t.Fatalf("LoadSp %s: %v", name, err)
		}
		return state
	}
	hostsOf := func() []string {
		t.Helper()
		links, err := loadSpLinks(ctx, h.cli, c.cl.Id, load(c.sp.Ref.Name))
		if err != nil {
			t.Fatalf("loadSpLinks sp0: %v", err)
		}
		return links.xferHosts[xfer.Id]
	}
	want := []string{
		names.CloneSrcHostNqn(c.cl.Id, dstSpId, 1),
		names.CloneSrcHostNqn(c.cl.Id, dstSpId, 2),
	}
	slices.Sort(want)
	if got := hostsOf(); !slices.Equal(got, want) {
		t.Fatalf("transfer hosts %q, want %q", got, want)
	}

	disabled := true
	if _, _, err := plant.SetCntlr(ctx, h.cli, c.cl, dst.Ref, 1,
		plant.CntlrFlags{Disabled: &disabled}); err != nil {
		t.Fatalf("disable sp1's cntlr 1: %v", err)
	}
	if err := model.Failover(ctx, h.cli, c.cl.Id, dst.Ref.Shard, dstSpId,
		dst.Ref.Name, 1, 2, uint64(time.Now().Unix())); err != nil {
		t.Fatalf("Failover sp1: %v", err)
	}
	if got := hostsOf(); !slices.Equal(got, want) {
		t.Fatalf("transfer hosts after the failover %q, want %q", got, want)
	}

	src := load(c.sp.Ref.Name)
	var paths []*pb.NvmeTrConf
	for _, cntlrId := range src.Conf.GetCntlrIdList() {
		paths = append(paths, src.Cntlrs[cntlrId].GetNvmeTrConf())
	}
	wantPaths := func(what string) {
		t.Helper()
		links, err := loadSpLinks(ctx, h.cli, c.cl.Id, load(dst.Ref.Name))
		if err != nil {
			t.Fatalf("loadSpLinks sp1: %v", err)
		}
		if !trConfsEqual(links.srcCntlrs[stdSpId], paths) {
			t.Fatalf("sp1's clone paths %s %v, want sp0's cntlrs %v", what,
				links.srcCntlrs[stdSpId], paths)
		}
	}
	wantPaths("")

	// Latched, the clone keeps its paths and the transfer its hosts until
	// the record goes (dnv-worker.md CLD14): the primary of sp1 detaches its
	// volume from the source first.
	if _, err := plant.SetCloneDeleting(ctx, h.cli, c.cl, dst.Ref,
		spec.Name); err != nil {
		t.Fatalf("SetCloneDeleting: %v", err)
	}
	if got := hostsOf(); !slices.Equal(got, want) {
		t.Fatalf("transfer hosts after the latch %q, want %q", got, want)
	}
	wantPaths("after the latch")
}
