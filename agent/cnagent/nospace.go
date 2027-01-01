package cnagent

import (
	"fmt"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The hold on no-space (cnagent.md CN66): a gate whose option
// hold_on_no_space is on holds the namespace's IO when its base answers
// no-space, for the pool's gate hold, instead of passing the error up at
// once, so that a write that needs a new cluster of a full store waits for
// the grow. The agent decides the option per pool (noSpaceHold), sets it on
// the gate of every unparked namespace of a primary in the gate step
// (noSpaceStep), and resumes such a hold once every slice's store has room,
// or at once when the pool cannot grow (the gate step, and the gate watch of
// gatewatch.go). One decision serves the whole pool: a volume has an lvol in
// every slice, and the gate cannot tell which slice answered.

// noSpaceHold is the option's rule, a pure function of the request and a
// probe, so that a pass, a read and the gate watch's screen judge alike.
// known is false, and nothing is decided, when the stores' listing did not
// answer. For each slice S of the request, with its data groups' sizes in
// order and its store as the probe lists it:
//
//   - growing(S): the store is listed and does not count S's newest data
//     group yet (common.GrowUncounted): a grow of S is under way;
//   - growable(S): the pool's auto-grow is on (low_water_mark_pct of 100 or
//     less), S holds fewer than max_data_groups data groups, and its groups
//     hold less than what the pool's volumes and their snapshots' hidden
//     copies can use in a slice (common.SliceDataNeed, the worker's covered
//     rule): the worker grows S at its mark;
//   - canGrow(S): growing(S) or growable(S);
//   - room(S): the store is listed, has a free cluster, and a free metadata
//     page (or reports no metadata pages);
//   - stuck(S): the store is listed, and has no free metadata page (no grow
//     adds metadata pages), or has no free cluster and S cannot grow.
//
// want is true for a primary at SP_LEVEL_READWRITE whose request has a
// slice, some slice of which can grow and none of which is stuck; room is
// room(S) for every slice.
func noSpaceHold(req *pb.SyncupCntlrRequest, pr *Probe,
	nf *common.NameFmt) (want, room, known bool) {
	if _, err := pr.StoreNames(); err != nil {
		return false, false, false
	}
	conf := req.GetBdevConf().GetStoreConf()
	ids := sliceIds(req)
	// A snapshot volume counts by its own origin_td_id, as the worker's
	// covered rule counts it (model.DataCovered), never by a lookup of its
	// origin, which may be deleted.
	var tdSizes, snapSizes []uint64
	for _, td := range req.GetTdList() {
		tdSizes = append(tdSizes, td.GetSize())
		if td.GetOriginTdId() != 0 {
			snapSizes = append(snapSizes, td.GetSize())
		}
	}
	need := common.SliceDataNeed(tdSizes, snapSizes, uint64(len(ids)),
		conf.GetClusterSize())
	room = true
	anyGrow, anyStuck := false, false
	for _, id := range ids {
		s := sliceOf(req, id)
		var sizes []uint64
		held := uint64(0)
		for _, g := range s.GetDataGrpList() {
			sizes = append(sizes, g.GetDataSize())
			held += g.GetDataSize()
		}
		st, _ := pr.Store(nf.SliceStoreName(req.GetClusterId(),
			req.GetCntlrPointer().GetSpId(), id))
		growing := st != nil && common.GrowUncounted(sizes,
			st.TotalDataClusters*st.ClusterSize)
		growable := conf.GetLowWaterMarkPct() <= 100 &&
			len(sizes) < int(conf.GetMaxDataGroups()) && held < need
		canGrow := growing || growable
		mdFull := st != nil && st.TotalMdPages != 0 &&
			st.UsedMdPages >= st.TotalMdPages
		if st == nil || st.FreeClusters == 0 || mdFull {
			room = false
		}
		if st != nil && (mdFull || st.FreeClusters == 0 && !canGrow) {
			anyStuck = true
		}
		anyGrow = anyGrow || canGrow
	}
	want = req.GetCntlr().GetPrimary() &&
		req.GetSpLevel() == pb.SpLevel_SP_LEVEL_READWRITE &&
		len(ids) > 0 && anyGrow && !anyStuck
	return want, room, true
}

// noSpaceAnswer is a pass's answer of noSpaceHold (pass.noSpaceHold).
type noSpaceAnswer struct {
	want, room, known bool
}

// noSpaceHold is noSpaceHold over the pass's probe, each slice's store read
// again once per pass (the pass that grows a store sees it grown), the
// answer kept for the rest of the pass.
func (p *pass) noSpaceHold() (want, room, known bool) {
	p.stMu.Lock()
	a := p.noSpace
	p.stMu.Unlock()
	if a == nil {
		for _, id := range sliceIds(p.req) {
			_, lvs := p.storeNames(id)
			// A read that does not answer leaves the probe as it was.
			_, _ = p.probe.RefreshStore(lvs)
		}
		w, r, k := noSpaceHold(p.req, p.probe, p.nf)
		a = &noSpaceAnswer{want: w, room: r, known: k}
		p.stMu.Lock()
		p.noSpace = a
		p.stMu.Unlock()
	}
	return a.want, a.room, a.known
}

// noSpaceStep is the hold on no-space's part of the gate step and of the
// gate watch for gate g, parked or not: the option set as the rule wants it
// for an unparked gate, off for a parked one, and whether the gate is held
// on no-space waiting for room (the option on, a store without room), which
// the caller leaves held. With the stores' listing unanswered it changes
// nothing and a gate held on no-space waits. It answers the gate as listed
// last; its error carries the words of the gate's row.
func (p *pass) noSpaceStep(g *tgt.GateStatus,
	parked bool) (fresh *tgt.GateStatus, waits bool, err error) {
	want, room, known := p.noSpaceHold()
	if !known {
		return g, gateHeldOnNoSpace(g), nil
	}
	on := want && !parked
	if g.HoldOnNoSpace != on {
		if err := p.tgt.DnvGateSetOptions(p.ctx, tgt.DnvGateSetOptionsParams{
			Name: g.Name, HoldOnNoSpace: tgt.Ptr(on)}); err != nil {
			return g, false, fmt.Errorf("hold on no space: %v", err)
		}
		if f, err := p.probe.RefreshGate(g.Name); err == nil && f != nil {
			g = f
		}
	}
	return g, gateHeldOnNoSpace(g) && on && !room, nil
}

// gateHeldOnNoSpace reports whether a gate is held on a no-space answer of
// its base.
func gateHeldOnNoSpace(g *tgt.GateStatus) bool {
	return g.State == tgt.GateHeld && g.Hold != nil &&
		g.Hold.Reason == tgt.GateHoldNoSpace
}
