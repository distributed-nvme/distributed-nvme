package worker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/integtest/plant"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The whole-worker scenario cases of an operator's repair, forced start and
// take-over of a group (architecture.md, Repair; Repairs; dnv-worker.md,
// AR8, AR11, AR13), played through the fakes of one planted cluster under
// one whole worker: the fakes' repairs lever stands for the primary's
// refusal of an add, their mirrors lever for its reading of a group's
// mirror, and the model operations the gateway runs stand for the
// operator's calls.

// stdRepName is the repair the cases plant on the standard data group: its
// bad leg is leg 6, whose side 10 is on dn 1, and its fresh new leg goes to
// dn 3, which holds nothing of the pool.
const stdRepName = "r0"

// putStdRepair plants the repair stdRepName with an unprovisioned new leg
// on dn 3, as CreateRepair leaves it.
func (c *stdCluster) putStdRepair(t *testing.T) plant.Repair {
	t.Helper()
	rep, err := plant.PutRepair(context.Background(), c.h.cli, c.cl, c.sp.Ref,
		plant.RepairSpec{
			Name: stdRepName, GrpId: stdDataGrpId, BadLegId: 6, Dn: 3,
		})
	if err != nil {
		t.Fatalf("PutRepair: %v", err)
	}
	return rep
}

// setRefusalLever sets the primary cntlr 1's refusal of the add of the new
// leg of the repair repName; an empty refusal withdraws it.
func (c *stdCluster) setRefusalLever(t *testing.T, repName, refusal string) {
	t.Helper()
	agent, key := c.cntlrAgent(t, 1)
	setLever(t, agent, key, func(o *agentfake.Object) {
		if refusal == "" {
			delete(o.Repairs, repName)
			return
		}
		if o.Repairs == nil {
			o.Repairs = make(map[string]agentfake.RepairVerdict)
		}
		o.Repairs[repName] = agentfake.RepairVerdict{Refusal: refusal}
	})
}

// TestScenOperatorRepairToFinish pins a repair's path to its finish through a
// whole worker: the new leg's side is driven and made ready on its disk node
// and flipped provisioned in the repair (RW18), the new leg is carried to
// every cntlr, the primary's verdict started, once the new leg fills in the
// group's mirror, moves the repair to STARTED (AR11), which every cntlr and
// the new leg's side are handed at the move's revision (RW14, RW16), and
// once the operator finishes it, the new leg's side is driven as a side of
// its slice and the bad leg's side is freed, gone from its disk node's
// pointers; the group's due leg gets no repair of the worker's while the
// operator's is open, since a group has one repair at a time (AR8).
func TestScenOperatorRepairToFinish(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	ctx := context.Background()

	rep := c.putStdRepair(t)
	h.waitUntil(t, 20*time.Second, "the new side provisioned in the repair",
		func() (bool, string) {
			r := c.repair(t, stdRepName)
			side := r.GetNewLegList()[0].GetSideList()[0]
			return side.GetProvisioned(), "not yet"
		})
	h.waitRecord(t, 20*time.Second, w, msgFlipApplied,
		func(rec logRecord) bool {
			return rec.str("rep_name") == stdRepName &&
				rec.num("side_id") == rep.SideId
		})
	h.waitUntil(t, 20*time.Second, "every cntlr carries the repair",
		func() (bool, string) {
			for cntlrId := uint64(1); cntlrId <= 2; cntlrId++ {
				agent, key := c.cntlrAgent(t, cntlrId)
				req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
				got := req.GetNameToRepair()[stdRepName]
				if got.GetRepId() != rep.Id ||
					!got.GetNewLegList()[0].GetSideList()[0].GetProvisioned() {
					return false, fmt.Sprintf("cntlr %d keeps %v", cntlrId, got)
				}
			}
			return true, ""
		})

	// The bad leg reads ERROR on the primary: its group has a repair, so leg
	// repair leaves it to the repair.
	agent, key := c.cntlrAgent(t, 1)
	setRow(t, agent, key, fmt.Sprintf("leg_id_to_leg.%d", 6),
		rowLever(pb.ResStatus_RES_STATUS_ERROR, "probe io error", true))
	h.waitCount(t, 20*time.Second, w, msgReactionSkipped, 2,
		reactionIs(reactionRepairCreate, reasonGrpHasRepair))

	h.waitRecord(t, 20*time.Second, w, msgRepairStageMoved,
		func(rec logRecord) bool {
			return rec.str("rep_name") == stdRepName &&
				rec.num("rep_id") == rep.Id &&
				rec.str("stage") == pb.RepStage_REP_STAGE_STARTED.String()
		})
	if got := c.repair(t, stdRepName).GetRepStage(); got !=
		pb.RepStage_REP_STAGE_STARTED {
		t.Fatalf("repair at %s after the move", got)
	}
	// The move's bump reaches every cntlr, which carries the repair at its
	// new stage (RW16), and the new leg's side, which keeps its request
	// past CREATED (RW14).
	h.waitUntil(t, 20*time.Second, "the move carried to the cntlrs and "+
		"the new side", func() (bool, string) {
		for cntlrId := uint64(1); cntlrId <= 2; cntlrId++ {
			agent, key := c.cntlrAgent(t, cntlrId)
			req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
			got := req.GetNameToRepair()[stdRepName]
			if got == nil ||
				got.GetRepStage() != pb.RepStage_REP_STAGE_STARTED {
				return false, fmt.Sprintf("cntlr %d keeps %v", cntlrId, got)
			}
		}
		spRev := c.load(t).SpRevision
		newReq, _ := c.dnAgent(3).Stored(agentfake.SideKey(
			stdSpId, rep.LegId, rep.SideId)).(*pb.SyncupSideRequest)
		if newReq.GetRevision() != spRev {
			return false, fmt.Sprintf("the new side keeps %v at SpRev %d",
				newReq, spRev)
		}
		return true, ""
	})

	// The operator finishes the repair.
	clearRow(t, agent, key, fmt.Sprintf("leg_id_to_leg.%d", 6))
	c.setSlotLever(t, stdDataGrpId, rep.LegId,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY)
	if _, err := model.FinishRepair(ctx, h.cli, c.cl.Id, stdSpShard,
		stdSpId, c.sp.Ref.Name, 0, stdRepName, rep.Id,
		c.cl.Conf); err != nil {
		t.Fatalf("FinishRepair: %v", err)
	}
	c.waitConverged(t)
	state := c.load(t)
	if ptrs := sidePtrSet(c.dnConf(t, 1).GetSidePtrList()); slices.Contains(
		strings.Split(ptrs, ","), fmt.Sprintf("%d:6:10", stdSpId)) {
		t.Fatalf("dn 1 still lists the bad leg's side: %s", ptrs)
	}
	newReq, _ := c.dnAgent(3).Stored(
		agentfake.SideKey(stdSpId, rep.LegId, rep.SideId)).(*pb.SyncupSideRequest)
	if newReq.GetRevision() != state.SpRevision {
		t.Fatalf("the new leg's side keeps %v at SpRev %d", newReq,
			state.SpRevision)
	}
	for cntlrId := uint64(1); cntlrId <= 2; cntlrId++ {
		agent, key := c.cntlrAgent(t, cntlrId)
		req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
		if len(req.GetNameToRepair()) != 0 {
			t.Fatalf("cntlr %d still carries a repair after the finish",
				cntlrId)
		}
	}
}

// TestScenOperatorRepairToCancel pins a repair's abort through a whole
// worker: the operator's abort sets the flag, the primary's mirror holding
// no slot of the new leg under a request that carries the flag moves the
// repair to ABORTED (AR11), and the operator's cancel gives the new leg's
// side back to its disk node.
func TestScenOperatorRepairToCancel(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	ctx := context.Background()
	freeBefore := c.dnConf(t, 3).GetFreeExtCnt()

	rep := c.putStdRepair(t)
	if _, err := model.SetRepairAbort(ctx, h.cli, c.cl.Id, stdSpShard,
		stdSpId, c.sp.Ref.Name, 0, stdRepName); err != nil {
		t.Fatalf("SetRepairAbort: %v", err)
	}
	h.waitRecord(t, 20*time.Second, w, msgRepairStageMoved,
		func(rec logRecord) bool {
			return rec.num("rep_id") == rep.Id &&
				rec.str("stage") == pb.RepStage_REP_STAGE_ABORTED.String()
		})
	if _, err := model.CancelRepair(ctx, h.cli, c.cl.Id, stdSpShard,
		stdSpId, c.sp.Ref.Name, 0, stdRepName, c.cl.Conf); err != nil {
		t.Fatalf("CancelRepair: %v", err)
	}
	c.waitConverged(t)
	if c.repair(t, stdRepName) != nil {
		t.Fatalf("the repair outlived its cancel")
	}
	if got := c.dnConf(t, 3).GetFreeExtCnt(); got != freeBefore {
		t.Fatalf("dn 3 holds %d free extents, want %d back", got, freeBefore)
	}
}

// requestMark is the forced-start mark of the group grpId in a cntlr's
// request, among its slices' groups; nil when the request holds none.
func requestMark(req *pb.SyncupCntlrRequest, grpId uint64) *pb.ForcedStart {
	for _, slice := range req.GetIdToSlice() {
		for _, grp := range allGroups(slice) {
			if grp.GetGrpId() == grpId {
				return grp.GetForcedStart()
			}
		}
	}
	return nil
}

// TestScenForcedStartHoldsLegRepairUntilItsClear pins an operator's forced
// start through a whole worker: the mark the gateway's operation writes, at
// the pool's new term, reaches every cntlr in its group's slice at the
// mark's revision (RW14); while the primary's mirror of the group reads not
// started with force, so that the primary reports no forced term of the
// group, the mark stands, and leg repair holds the group's due leg with
// grp_forced_start, creating no repair, though the group's row reads OK, the
// hold coming before the healthy-leg test (AR8); once the primary reports
// that it force-started the group at the mark's term
// (grp_id_to_forced_term), in a report of an observation after the mark's
// revision, the pool bumped in between, the mark is cleared (AR13), the op
// handed the mark's own revision, whose bump hands every cntlr the group
// without it, and leg repair then creates its repair of the due leg.
func TestScenForcedStartHoldsLegRepairUntilItsClear(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantScen(t, repairShape)
	agent, key := c.cntlrAgent(t, 1)
	// The primary's mirror reads not started with force, so the primary
	// reports no forced term of the group and a mark stands.
	notForced := false
	setLever(t, agent, key, func(o *agentfake.Object) {
		o.Mirrors = map[uint64]agentfake.MirrorLever{
			stdDataGrpId: {Forced: &notForced},
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	ctx := context.Background()

	revision, spRev, err := plant.ForceStartGroup(ctx, h.cli, c.cl, c.sp.Ref,
		plant.ForceStart{GrpId: stdDataGrpId, LegId: 7})
	if err != nil {
		t.Fatalf("ForceStartGroup: %v", err)
	}
	if revision == 0 || spRev != revision {
		t.Fatalf("the mark at %d, the pool at %d: want the mark's own "+
			"revision", revision, spRev)
	}
	h.waitUntil(t, 20*time.Second, "every cntlr carries the mark",
		func() (bool, string) {
			for cntlrId := uint64(1); cntlrId <= 2; cntlrId++ {
				agent, key := c.cntlrAgent(t, cntlrId)
				req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
				mark := requestMark(req, stdDataGrpId)
				if mark.GetLegId() != 7 || mark.GetRevision() != revision {
					return false, fmt.Sprintf("cntlr %d keeps %v", cntlrId,
						mark)
				}
			}
			return true, ""
		})

	// Leg 6 fails on the primary and is due: the mark holds its repair,
	// ahead of the healthy-leg test.
	c.failLeg(t, 6)
	h.waitCount(t, 20*time.Second, w, msgReactionSkipped, 2,
		and(reactionIs(reactionRepairCreate, reasonGrpForcedStart),
			numIs("leg_id", 6)))
	if n := h.creates(w); n != 0 {
		t.Fatalf("%d repairs created while the mark stands", n)
	}
	if n := h.countRecs(w, msgReactionSkipped,
		reactionIs(reactionRepairCreate, reasonNoHealthyLeg)); n != 0 {
		t.Fatalf("%d passes reached the healthy-leg test while the mark "+
			"stands", n)
	}
	if n := h.countRecs(w, msgForcedStartCleared, nil); n != 0 {
		t.Fatalf("%d clears while the mirror reads not started with force", n)
	}
	if mark := c.dataGrp(t).GetForcedStart(); mark.GetLegId() != 7 {
		t.Fatalf("the data group's mark is %v while the start is not done",
			mark)
	}

	// The pool's revision moves past the mark's before the primary reports
	// the forced start, so the report that does is of a later revision than
	// the mark's, which the clear's op must not be handed in its place.
	bumped, err := plant.BumpRev(ctx, h.cli, c.cl, plant.RevSp,
		stdSpShard, stdSpId)
	if err != nil {
		t.Fatalf("bump the pool: %v", err)
	}
	h.waitUntil(t, 20*time.Second, "the primary carries the bumped revision",
		func() (bool, string) {
			req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
			return req.GetRevision() >= bumped, fmt.Sprintf(
				"the primary at revision %d", req.GetRevision())
		})

	// The primary's mirror reads started with force at the mark's term, so
	// the primary reports the group force-started at that term: the mark is
	// cleared, and leg 6 gets its repair.
	setLever(t, agent, key, func(o *agentfake.Object) { o.Mirrors = nil })
	cleared := h.waitRecord(t, 20*time.Second, w, msgForcedStartCleared,
		and(numIs("grp_id", stdDataGrpId), numIs("leg_id", 7)))
	if cleared.num("mark_revision") != revision ||
		cleared.num("report_revision") < bumped ||
		cleared.num("revision") <= bumped {
		t.Fatalf("the clear %v, want the mark at %d cleared from a report "+
			"at %d or after, at a revision of its own", cleared.attrs,
			revision, bumped)
	}
	if mark := c.dataGrp(t).GetForcedStart(); mark != nil {
		t.Fatalf("the mark %v outlived its clear", mark)
	}
	// The clear's write records the group's forced term, the floor of its
	// later ordinary starts.
	if got := c.dataGrp(t).GetForcedTerm(); got != revision {
		t.Fatalf("the group's forced_term is %d after the clear, want the "+
			"mark's %d", got, revision)
	}
	h.waitCreated(t, w, 6)
	h.waitUntil(t, 20*time.Second, "every cntlr carries the group with no "+
		"mark", func() (bool, string) {
		for cntlrId := uint64(1); cntlrId <= 2; cntlrId++ {
			agent, key := c.cntlrAgent(t, cntlrId)
			req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
			if req.GetRevision() < cleared.num("revision") {
				return false, fmt.Sprintf("cntlr %d at revision %d",
					cntlrId, req.GetRevision())
			}
			if mark := requestMark(req, stdDataGrpId); mark != nil {
				return false, fmt.Sprintf("cntlr %d keeps %v", cntlrId, mark)
			}
		}
		return true, ""
	})
}

// TestScenOperatorInChargeHoldsLegRepairUntilCleared pins an operator's
// take-over of a group through a whole worker (architecture.md, Repairs):
// while the data group's operator_in_charge flag, written by the operation
// the gateway runs, stands, leg repair holds the group's due leg with
// grp_operator_in_charge, creating no repair, though every other condition
// of the create holds (AR8); once the operator clears the flag the worker
// creates its repair of the leg. With the flag set again over that CREATED
// repair, the drive step still runs: the bad leg reads healthy again, so the
// worker tries to abort its repair, and once the primary's mirror shows the
// abort it cancels it, and no second repair is created.
func TestScenOperatorInChargeHoldsLegRepairUntilCleared(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantScen(t, repairShape)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	ctx := context.Background()
	setFlag := func(on bool) {
		t.Helper()
		if _, err := plant.SetOperatorInCharge(ctx, h.cli, c.cl, c.sp.Ref,
			stdDataGrpId, on); err != nil {
			t.Fatalf("SetOperatorInCharge(%t): %v", on, err)
		}
		if got := c.dataGrp(t).GetOperatorInCharge(); got != on {
			t.Fatalf("the data group's flag is %t, want %t", got, on)
		}
	}

	// Leg 6 fails on the primary and is due: the pass's own hold, which
	// names no op, holds its repair.
	setFlag(true)
	c.failLeg(t, 6)
	h.waitCount(t, 20*time.Second, w, msgReactionSkipped, 2,
		and(reactionIs(reactionRepairCreate, reasonGrpOperatorInCharge),
			and(numIs("leg_id", 6), func(rec logRecord) bool {
				_, op := rec.attrs["op"]
				return !op
			})))
	if n := h.creates(w); n != 0 {
		t.Fatalf("%d repairs created while the flag stands", n)
	}
	if rep := c.dataGrp(t).GetRepName(); rep != "" {
		t.Fatalf("the data group names the repair %s under the flag", rep)
	}

	// The operator gives the group back: the worker repairs leg 6. The new
	// leg's side stays not ready, so the repair stays CREATED.
	_, newLeg, newSide := c.nextRepairIds(t)
	for _, id := range repairDns {
		slowReady(t, c.dnAgent(id), agentfake.SideKey(stdSpId, newLeg, newSide), true)
	}
	setFlag(false)
	created := h.waitCreated(t, w, 6)
	repName := created.str("rep_name")

	// The flag again, over the worker's CREATED repair: leg 6 reads healthy
	// again, and the drive step tries to abort the repair and, once the
	// primary confirms, cancels it.
	setFlag(true)
	c.healLeg(t, 6)
	aborted := h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionRepairAbort &&
				rec.str("rep_name") == repName
		})
	if aborted.str("trigger") != triggerBadLegHealthy {
		t.Fatalf("the try-to-abort %v, want trigger %s", aborted.attrs,
			triggerBadLegHealthy)
	}
	c.cancelByVerdict(t, w, repName)
	if n := h.creates(w); n != 1 {
		t.Errorf("%d repairs created, want 1", n)
	}
	if !c.dataGrp(t).GetOperatorInCharge() {
		t.Errorf("the flag went with the cancel")
	}
}

// TestScenAddRefusalIsLogged pins AR11's record of the primary's refusal of
// the add of a repair's new leg through a whole worker: an operator's
// repair whose new leg the primary refuses to add stays CREATED, and every
// pass logs `repair stage skipped` with add_refused and the refusal's text;
// once the refusal is withdrawn, the new leg joins the group's mirror and
// the repair moves to STARTED.
func TestScenAddRefusalIsLogged(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	refusal := "the new leg's superblock names a newer term"
	c.setRefusalLever(t, stdRepName, refusal)
	rep := c.putStdRepair(t)
	h.waitCount(t, 20*time.Second, w, msgRepairStageSkipped, 2,
		func(rec logRecord) bool {
			return rec.str("rep_name") == stdRepName &&
				rec.num("rep_id") == rep.Id &&
				rec.str("reason") == reasonAddRefused &&
				rec.str("refusal") == refusal
		})
	if got := c.repair(t, stdRepName).GetRepStage(); got !=
		pb.RepStage_REP_STAGE_CREATED {
		t.Fatalf("a refused repair at %s", got)
	}
	if n := h.countRecs(w, msgRepairStageMoved, nil); n != 0 {
		t.Fatalf("%d stage moves on a refused repair", n)
	}

	c.setRefusalLever(t, stdRepName, "")
	h.waitRecord(t, 20*time.Second, w, msgRepairStageMoved,
		func(rec logRecord) bool {
			return rec.str("rep_name") == stdRepName &&
				rec.str("stage") == pb.RepStage_REP_STAGE_STARTED.String()
		})
}

// dropSlotLever has the primary's mirror of group grpId hold the leg legId
// in no slot, as a mirror that dropped the leg.
func (c *stdCluster) dropSlotLever(t *testing.T, grpId, legId uint64) {
	t.Helper()
	agent, key := c.cntlrAgent(t, c.primary(t))
	setLever(t, agent, key, func(o *agentfake.Object) {
		if o.Mirrors == nil {
			o.Mirrors = make(map[uint64]agentfake.MirrorLever)
		}
		lever := o.Mirrors[grpId]
		if lever.Slots == nil {
			lever.Slots = make(map[uint64]agentfake.SlotLever)
		}
		lever.Slots[legId] = agentfake.SlotLever{Absent: true}
		o.Mirrors[grpId] = lever
	})
}

// TestScenStartedRepairWhoseNewLegDiesIsMadeAgain pins AR8's try-to-abort of
// a STARTED worker's repair end to end: the copy onto the new leg runs, the
// repair STARTED, and the new leg's disk node dies, so the primary's mirror
// drops the new leg, keeps the bad one, and says the repair neither started
// nor whole, while the new leg's side carries a health epoch. Past
// side_unhealthy the worker tries to abort the repair (new_leg_unhealthy);
// the primary confirms, the stage moves to ABORTED, and the drive step
// cancels it, joined to the group's next create, whose scan avoids the dead
// disk node; that repair runs to its finish on the third disk node, with no
// operator's call.
func TestScenStartedRepairWhoseNewLegDiesIsMadeAgain(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantScen(t, repairShape)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	c.failLeg(t, 6)
	created := h.waitCreated(t, w, 6)
	repName := created.str("rep_name")
	newLeg := created.num("new_leg_id")
	deadDn := repairDnOf(created)
	if deadDn == 0 {
		t.Fatalf("the new leg went to %s, want dn 3 or dn 4",
			created.str("addr_port"))
	}
	h.waitRecord(t, 20*time.Second, w, msgRepairStageMoved,
		func(rec logRecord) bool {
			return rec.str("rep_name") == repName &&
				rec.str("stage") == pb.RepStage_REP_STAGE_STARTED.String()
		})

	// The new leg's disk node dies while its copy runs.
	c.dropSlotLever(t, stdDataGrpId, newLeg)
	dn := c.dnAgent(deadDn)
	dn.Stop()
	defer func() {
		if err := dn.Start(agentfake.KeepStore); err != nil {
			t.Errorf("restart dn %d: %v", deadDn, err)
		}
	}()
	aborted := h.waitRecord(t, 30*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionRepairAbort &&
				rec.str("rep_name") == repName
		})
	if aborted.str("trigger") != triggerNewLegUnhealthy ||
		aborted.num("leg_id") != newLeg {
		t.Fatalf("the try-to-abort %v, want trigger %s on leg %d",
			aborted.attrs, triggerNewLegUnhealthy, newLeg)
	}
	c.cancelByVerdict(t, w, repName)
	cancelled := h.waitRecord(t, 5*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionRepairCancel &&
				rec.str("rep_name") == repName
		})
	avoided, _ := cancelled.attrs["avoided_addr_ports"].Any().([]string)
	if !slices.Contains(avoided, stdDnAddr(deadDn)) {
		t.Fatalf("the cancel %v avoided no dn %d: not joined to the next "+
			"create", cancelled.attrs, deadDn)
	}

	second := h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionRepairCreate &&
				rec.str("rep_name") != repName
		})
	if got := repairDnOf(second); got == 0 || got == deadDn {
		t.Fatalf("the second create %v, want the disk node outside the "+
			"group other than dn %d", second.attrs, deadDn)
	}
	c.finishByVerdict(t, w, second.str("rep_name"))
	if got := legIds(c.dataGrp(t).GetLegList()); !slices.Contains(got,
		second.num("new_leg_id")) || slices.Contains(got, 6) {
		t.Fatalf("the data group holds legs %v, want %d in place of 6", got,
			second.num("new_leg_id"))
	}
	if n := h.creates(w); n != 2 {
		t.Errorf("%d repairs created, want 2", n)
	}
	if n := h.countRecs(w, msgReactionApplied,
		reactionIs(reactionRepairAbort, "")); n != 1 {
		t.Errorf("%d try-to-aborts, want 1", n)
	}
}
