package worker

import (
	"context"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/gateway"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/integtest/plant"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The bound of a term not served (dnv-worker.md HL10) under the whole worker
// over the fake agents: a promoted primary that never serves its term loses
// the role at about its primary_epoch plus cntlr_unhealthy, the same-error
// rule bounds the moves of a fault every cntlr shares, a primary with no
// candidate is replaced once, a worker restart keeps the bound, a forced
// start, a re-promotion or the gateway's re-enable starts it again, and a
// disabled primary is taken over at it. The helpers of this file carry the
// prefix un.

// unPrimaryTh and unCntlrTh are the cases' primary_unhealthy and
// cntlr_unhealthy, in seconds.
const (
	unPrimaryTh = 2
	unCntlrTh   = 6
)

// unThreshold is the cases' event_threshold.
func unThreshold() *pb.EventThreshold {
	return &pb.EventThreshold{
		PrimaryUnhealthy: unPrimaryTh,
		CntlrUnhealthy:   unCntlrTh,
		SideUnhealthy:    1,
		LegUnhealthy:     2,
	}
}

// unPlant plants the standard cluster with the cases' thresholds and its pool
// with cntlrCnt cntlrs, cntlr i on cn i, cntlr 1 the primary.
func unPlant(t *testing.T, h *workerHarness, cntlrCnt int, cnCnt int) *stdCluster {
	t.Helper()
	ctx := context.Background()
	spec := defaultStdSpec()
	spec.threshold = unThreshold()
	spec.cnCnt = cnCnt
	c := &stdCluster{h: h, spec: spec}
	for id := uint64(1); id <= uint64(spec.dnCnt); id++ {
		if _, err := h.fleet.Add(stdDnAddr(id), agentfake.Dn,
			agentfake.Config{}); err != nil {
			t.Fatalf("fake dn %d: %v", id, err)
		}
	}
	for id := uint64(1); id <= uint64(spec.cnCnt); id++ {
		if _, err := h.fleet.Add(stdCnAddr(id), agentfake.Cn,
			agentfake.Config{}); err != nil {
			t.Fatalf("fake cn %d: %v", id, err)
		}
	}
	c.cl = h.putCluster(t, plant.ClusterSpec{ExtentSize: common.MinDnExtSize})
	var err error
	var dnSpecs []plant.DnSpec
	for id := uint64(1); id <= uint64(spec.dnCnt); id++ {
		dnSpecs = append(dnSpecs, plant.DnSpec{
			Id: id, Shard: stdDnShard(id), Addr: stdDnAddr(id),
			Location: spec.location("dn", id), FreeExt: spec.nodeFree,
			Formatted: true,
		})
	}
	if c.dns, err = plant.PutDns(ctx, h.cli, c.cl, dnSpecs); err != nil {
		t.Fatalf("PutDns: %v", err)
	}
	var cnSpecs []plant.CnSpec
	for id := uint64(1); id <= uint64(spec.cnCnt); id++ {
		cnSpecs = append(cnSpecs, plant.CnSpec{
			Id: id, Shard: stdCnShard(id), Addr: stdCnAddr(id),
			Location: spec.location("cn", id), FreeExt: spec.nodeFree,
		})
	}
	if c.cns, err = plant.PutCns(ctx, h.cli, c.cl, cnSpecs); err != nil {
		t.Fatalf("PutCns: %v", err)
	}
	spSpec := plant.SpSpec{
		Name: "sp0", Id: stdSpId, Shard: stdSpShard,
		Slots:     []uint32{0, 1, 2},
		Threshold: spec.threshold,
		Slices:    []plant.SliceSpec{{SliceId: stdSliceId, SliceIdx: 0}},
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
	}
	for id := 1; id <= cntlrCnt; id++ {
		spSpec.Cntlrs = append(spSpec.Cntlrs, plant.CntlrSpec{
			CntlrId: uint64(id), CnId: uint64(id), Slot: uint32(id - 1),
			Primary: id == 1,
		})
	}
	for _, side := range stdSides {
		spSpec.Sides = append(spSpec.Sides, plant.SideSpec{
			LegId: side.legId, SideId: side.sideId, DnId: side.dnId,
		})
	}
	if c.sp, err = plant.PutSp(ctx, h.cli, c.cl, spSpec); err != nil {
		t.Fatalf("PutSp: %v", err)
	}
	if c.td, err = plant.PutTd(ctx, h.cli, c.cl, c.sp.Ref, plant.TdSpec{
		Name: "td0", Size: 1 << 30,
	}); err != nil {
		t.Fatalf("PutTd: %v", err)
	}
	if c.ss, err = plant.PutSs(ctx, h.cli, c.cl, c.sp.Ref, plant.SsSpec{
		Nqn:        "nqn.2026-10.io.dnv-wh:ss0",
		Serial:     "s0",
		Namespaces: []plant.NsSpec{{NsIdx: 1, TdId: c.td.Id}},
	}); err != nil {
		t.Fatalf("PutSs: %v", err)
	}
	return c
}

// unNeverServes makes a cntlr's fake, on the CN at addr, a primary that
// never serves its term: term_served stays zero, its data group's mirror
// row reads PENDING, and every read answers the leftover code, so that no
// round of it is counted and its verdicts come from the re-sent syncups.
func unNeverServes(t *testing.T, c *stdCluster, addr string, cntlrId uint64) {
	t.Helper()
	zero := uint64(0)
	foLever(t, c.h.fleet.Agent(addr), agentfake.CntlrKey(stdSpId, cntlrId),
		func(o *agentfake.Object) {
			o.TermServed = &zero
			foSetRow(o, foDataGrpRow(),
				foStatusRow(pb.ResStatus_RES_STATUS_PENDING, true))
			o.ReadLeftover = 1 << 20
		})
}

// unIsUnserved selects a cntlr's "health changed" record of HL10's verdict.
func unIsUnserved(cntlrId uint64) func(logRecord) bool {
	return func(rec logRecord) bool {
		return rec.num("cntlr_id") == cntlrId &&
			rec.str("res_name") == resTermNotServed
	}
}

// unMoves are w's records of the role's moves: failovers and planned
// handovers.
func unMoves(h *workerHarness, w *harnessWorker) []logRecord {
	return append(foReactions(h, w, reactionFailover),
		foReactions(h, w, reactionHandover)...)
}

// unSetPrimaryEpoch writes a cntlr's primary_epoch, settling, with one bump
// of the pool's revision, as a promotion at epoch would have.
func unSetPrimaryEpoch(t *testing.T, c *stdCluster, cntlrId, epoch uint64) {
	t.Helper()
	err := c.h.cli.RunSTM(context.Background(), func(s etcdutil.STM) error {
		key := model.CntlrKey(c.cl.Id, stdSpId, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return model.ErrNotFound
		}
		cntlr.PrimaryEpoch = epoch
		cntlr.Settling = true
		s.Put(key, cntlr)
		return model.BumpSpRev(s, "test", stdSpShard, c.cl.Id, stdSpId)
	})
	if err != nil {
		t.Fatalf("primary_epoch of cntlr %d: %v", cntlrId, err)
	}
}

// TestFailoverMovesARoleThatIsNeverServed pins HL10 and AR5 in a pool of
// three cntlrs: the primary's agent stops and cntlr 2 is promoted; its fake
// never serves the term and answers every read with the leftover code, so
// no round of it is counted. No failover comes before its primary_epoch
// plus cntlr_unhealthy; then its health record names the term not served,
// its err_epoch is its primary_epoch, the role moves once, to cntlr 3,
// which serves and settles, and nothing moves after.
func TestFailoverMovesARoleThatIsNeverServed(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 3, 3)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	unNeverServes(t, c, stdCnAddr(2), 2)

	c.cnAgent(1).Stop()
	foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	epoch := c.cntlr(t, 2).GetPrimaryEpoch()
	if epoch == 0 {
		t.Fatal("the promoted cntlr 2 has no primary_epoch")
	}
	moved := foWaitFailover(t, h, w, 2, 3, 30*time.Second)
	late := moved.at.Unix() - int64(epoch)
	if late < unCntlrTh {
		t.Errorf("the role left cntlr 2 %ds after its primary_epoch, want "+
			"at least cntlr_unhealthy %ds", late, unCntlrTh)
	}
	// The verdict stands for the run (AR10): the move comes a pass or two
	// after it, not after a second stretch of cntlr_unhealthy with no
	// counted round.
	if late > unCntlrTh+3 {
		t.Errorf("the role left cntlr 2 %ds after its primary_epoch, want "+
			"about cntlr_unhealthy %ds", late, unCntlrTh)
	}
	t.Logf("the role left cntlr 2 %ds after its primary_epoch", late)
	rec := h.waitRecord(t, time.Second, w, msgHealthChanged, unIsUnserved(2))
	if rec.num("err_epoch") != epoch {
		t.Errorf("the verdict's err_epoch %d, want the primary_epoch %d",
			rec.num("err_epoch"), epoch)
	}
	h.waitRecord(t, 20*time.Second, w, msgCntlrSettled,
		func(rec logRecord) bool {
			return foIsCntlr(3)(rec) && rec.at.After(moved.at)
		})
	time.Sleep(2 * unCntlrTh * time.Second)
	if got := unMoves(h, w); len(got) != 2 {
		t.Fatalf("%d moves of the role, want 2", len(got))
	}
}

// TestFailoverNeverServedInAPoolOfTwoIsBounded pins the same-error rule on
// HL10's verdict (AR5): in a pool of two cntlrs whose cntlrs both never
// serve their term, the role moves three times in all, then every pass
// holds it with same_error, and nothing moves in the next three
// thresholds.
func TestFailoverNeverServedInAPoolOfTwoIsBounded(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 3)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	unNeverServes(t, c, stdCnAddr(2), 2)

	c.cnAgent(1).Stop()
	foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	unNeverServes(t, c, stdCnAddr(1), 1)
	if err := c.cnAgent(1).Start(agentfake.KeepStore); err != nil {
		t.Fatalf("restart cn 1: %v", err)
	}
	foWaitFailover(t, h, w, 2, 1, 40*time.Second)
	third := foWaitFailover(t, h, w, 1, 2, 60*time.Second)
	h.waitRecord(t, 30*time.Second, w, msgReactionSkipped,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionFailover &&
				rec.str("reason") == reasonSameError &&
				rec.at.After(third.at)
		})
	time.Sleep(3 * unCntlrTh * time.Second)
	if got := unMoves(h, w); len(got) != 3 {
		t.Fatalf("%d moves of the role, want 3", len(got))
	}
}

// TestNeverServedPrimaryWithNoCandidateIsReplacedOnce pins AR7 on HL10's
// verdict: a primary that never serves its term with no candidate is
// replaced at its primary_epoch plus cntlr_unhealthy, once; the
// replacement, which never serves either, is held by same_error.
func TestNeverServedPrimaryWithNoCandidateIsReplacedOnce(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 3)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	// The standby is disabled: no candidate, and AR7 replaces no disabled
	// cntlr.
	foSetDisabled(t, c, 2, true)
	unNeverServes(t, c, stdCnAddr(1), 1)
	// The replacement, on cn 3, takes the pool's next id and never serves.
	next := c.load(t).Conf.GetNextId()
	unNeverServes(t, c, stdCnAddr(3), next)
	epoch := uint64(time.Now().Unix())
	unSetPrimaryEpoch(t, c, 1, epoch)

	replaced := h.waitRecord(t, 30*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionReplaceCntlr &&
				rec.num("old_cntlr_id") == 1
		})
	if replaced.at.Unix() < int64(epoch)+unCntlrTh {
		t.Errorf("cntlr 1 was replaced %ds after its primary_epoch, want "+
			"at least cntlr_unhealthy %ds", replaced.at.Unix()-int64(epoch),
			unCntlrTh)
	}
	if got := replaced.num("new_cntlr_id"); got != next {
		t.Fatalf("the replacement is cntlr %d, want %d", got, next)
	}
	h.waitRecord(t, 30*time.Second, w, msgHealthChanged, unIsUnserved(next))
	h.waitRecord(t, 30*time.Second, w, msgReactionSkipped,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionReplaceCntlr &&
				rec.str("reason") == reasonSameError &&
				rec.at.After(replaced.at)
		})
	time.Sleep(2 * unCntlrTh * time.Second)
	if got := foReactions(h, w, reactionReplaceCntlr); len(got) != 1 {
		t.Fatalf("%d replacements, want 1", len(got))
	}
}

// TestAWorkerRestartKeepsTheBound pins HL10's bound across a restart: the
// worker restarts a second before the bound, with an empty memo, and the
// verdict comes at the record's primary_epoch plus cntlr_unhealthy, with
// that epoch, sooner after the restart than a bound counted from the
// restart could give one.
func TestAWorkerRestartKeepsTheBound(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 2)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	unNeverServes(t, c, stdCnAddr(1), 1)
	epoch := uint64(time.Now().Unix())
	unSetPrimaryEpoch(t, c, 1, epoch)
	time.Sleep((unCntlrTh - 1) * time.Second)
	w.stop(t)
	restarted := time.Now()
	w = h.restart(t, w)
	rec := h.waitRecord(t, 4*unCntlrTh*time.Second, w, msgHealthChanged,
		unIsUnserved(1))
	if rec.num("err_epoch") != epoch {
		t.Errorf("the verdict's err_epoch %d, want the primary_epoch %d",
			rec.num("err_epoch"), epoch)
	}
	// A bound counted from the restart gives no verdict before the restart
	// plus cntlr_unhealthy; the record's, a second after the restart, needs
	// two replies past it, a round or two each.
	if after := rec.at.Sub(restarted); after >= unCntlrTh*time.Second {
		t.Errorf("the verdict came %v after the restart, want before "+
			"cntlr_unhealthy %ds: the bound is the record's", after,
			unCntlrTh)
	}
}

// TestHandoverOntoACntlrThatNeverServesMovesOn pins HL10 on a planned
// handover: the new primary of a handover never serves its term, so the old
// one waits at RELEASED; at the new primary's bound the role moves on by a
// takeover to the third cntlr, which serves, and the old primary's
// handover ends.
func TestHandoverOntoACntlrThatNeverServesMovesOn(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 3, 3)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	unNeverServes(t, c, stdCnAddr(2), 2)

	foSetDisabled(t, c, 1, true)
	handed := h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionHandover &&
				rec.num("old_cntlr_id") == 1 && rec.num("new_cntlr_id") == 2
		})
	epoch := c.cntlr(t, 2).GetPrimaryEpoch()
	if epoch == 0 {
		t.Fatal("the handover's new primary has no primary_epoch")
	}
	moved := foWaitFailover(t, h, w, 2, 3, 30*time.Second)
	if !moved.at.After(handed.at) || moved.str("kind") != reactionFailover {
		t.Fatalf("the move on is %v, want a takeover after the handover",
			moved.attrs)
	}
	if moved.at.Unix() < int64(epoch)+unCntlrTh {
		t.Errorf("the role left cntlr 2 %ds after its primary_epoch, want "+
			"at least %ds", moved.at.Unix()-int64(epoch), unCntlrTh)
	}
	h.waitRecord(t, 20*time.Second, w, msgCntlrSettled,
		func(rec logRecord) bool {
			return foIsCntlr(3)(rec) && rec.at.After(moved.at)
		})
	h.waitUntil(t, 30*time.Second, "cntlr 1's handover ended",
		func() (bool, string) {
			phase := c.cntlr(t, 1).GetReleasePhase()
			return phase == pb.ReleasePhase_RELEASE_PHASE_NONE, phase.String()
		})
}

// TestALevelThatDoesNotServeGivesNoVerdict pins HL10's level guard: at
// SP_LEVEL_NO_STORE a primary whose primary_epoch is old and that does not
// serve its term gets no verdict and keeps its role.
func TestALevelThatDoesNotServeGivesNoVerdict(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 2)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	if _, err := plant.SetLevel(context.Background(), h.cli, c.cl, c.sp.Ref,
		pb.SpLevel_SP_LEVEL_NO_STORE); err != nil {
		t.Fatalf("SetLevel: %v", err)
	}
	unNeverServes(t, c, stdCnAddr(1), 1)
	unSetPrimaryEpoch(t, c, 1, uint64(time.Now().Unix())-2*unCntlrTh)
	time.Sleep(2 * unCntlrTh * time.Second)
	for _, rec := range h.records(w, msgHealthChanged) {
		if unIsUnserved(1)(rec) {
			t.Fatalf("a verdict at SP_LEVEL_NO_STORE: %v", rec.attrs)
		}
	}
	if cntlr := c.cntlr(t, 1); !cntlr.GetPrimary() ||
		cntlr.GetErrEpoch() != 0 {
		t.Fatalf("cntlr 1: primary %t, err_epoch %d; want the primary with "+
			"no health epoch", cntlr.GetPrimary(), cntlr.GetErrEpoch())
	}
}

// unJudgedAlone plants a pool of two cntlrs on two cns whose primary,
// cntlr 1, never serves its term and is past its bound, its standby
// disabled: no candidate, and no cn left for AR7's replacement, so HL10's
// verdict, dated at that primary_epoch, stands with the role. It returns
// the cluster, the worker and the epoch.
func unJudgedAlone(t *testing.T, h *workerHarness) (*stdCluster,
	*harnessWorker, uint64) {
	t.Helper()
	c := unPlant(t, h, 2, 2)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	foSetDisabled(t, c, 2, true)
	unNeverServes(t, c, stdCnAddr(1), 1)
	old := uint64(time.Now().Unix()) - unCntlrTh
	unSetPrimaryEpoch(t, c, 1, old)
	rec := h.waitRecord(t, 20*time.Second, w, msgHealthChanged,
		unIsUnserved(1))
	if rec.num("err_epoch") != old {
		t.Fatalf("the verdict's err_epoch %d, want the primary_epoch %d",
			rec.num("err_epoch"), old)
	}
	return c, w, old
}

// unRestartsTheBound pins an operation that asks a judged primary to serve
// again under a new term (HL10): op writes the cntlr's primary_epoch with
// now, and clears its err_epoch; the standby is enabled right after, a
// candidate. Side 8's syncups are held, so the new term's fence round runs
// to its bound and the cntlr's child drives the old plan, past its bound,
// all that time; no move comes before the new primary_epoch plus
// cntlr_unhealthy all the same, and then the verdict, dated at the new
// primary_epoch, moves the role to the standby.
func unRestartsTheBound(t *testing.T,
	op func(t *testing.T, c *stdCluster, now uint64)) {
	t.Helper()
	h := newWorkerHarness(t, harnessOpts{})
	c, w, _ := unJudgedAlone(t, h)
	silent, silentKey := c.sideAgent(t, 8)
	foLever(t, silent, silentKey, func(o *agentfake.Object) {
		o.HangSyncup = true
	})
	now := uint64(time.Now().Unix())
	op(t, c, now)
	if cntlr := c.cntlr(t, 1); cntlr.GetPrimaryEpoch() != now {
		t.Fatalf("cntlr 1's primary_epoch %d, want the operation's %d",
			cntlr.GetPrimaryEpoch(), now)
	}
	foSetDisabled(t, c, 2, false)
	h.waitRecord(t, 20*time.Second, w, msgSpFenceRoundEnded,
		func(rec logRecord) bool {
			return rec.at.Unix() >= int64(now)
		})
	foLever(t, silent, silentKey, func(o *agentfake.Object) {
		o.HangSyncup = false
	})
	moved := foWaitFailover(t, h, w, 1, 2, 30*time.Second)
	if moved.at.Unix() < int64(now)+unCntlrTh {
		t.Errorf("the role left cntlr 1 %ds after the new primary_epoch, "+
			"want at least cntlr_unhealthy %ds", moved.at.Unix()-int64(now),
			unCntlrTh)
	}
	recs := h.records(w, msgHealthChanged)
	var last logRecord
	for _, rec := range recs {
		if unIsUnserved(1)(rec) && !rec.at.After(moved.at) {
			last = rec
		}
	}
	if last.num("err_epoch") != now {
		t.Fatalf("the verdict that moved the role is dated %d, want the "+
			"new primary_epoch %d", last.num("err_epoch"), now)
	}
}

// TestAForcedStartRestartsTheBound pins HL10 on a forced start at a level
// that serves (unRestartsTheBound): the forced start's new term restarts
// the bound of a primary already judged for a term not served.
func TestAForcedStartRestartsTheBound(t *testing.T) {
	t.Parallel()
	unRestartsTheBound(t, func(t *testing.T, c *stdCluster, now uint64) {
		if _, _, err := model.ForceStartGroup(context.Background(), c.h.cli,
			c.cl.Id, c.sp.Ref.Shard, c.sp.Ref.Id, c.sp.Ref.Name, 0,
			stdSliceId, stdDataGrpId, 7, nil, false, nil,
			now); err != nil {
			t.Fatalf("ForceStartGroup: %v", err)
		}
	})
}

// TestARepromotionRestartsTheBound pins HL10 on a re-promotion
// (unRestartsTheBound): RepromotePrimary's new term restarts the bound, so
// the next verdict is at least cntlr_unhealthy away.
func TestARepromotionRestartsTheBound(t *testing.T) {
	t.Parallel()
	unRestartsTheBound(t, func(t *testing.T, c *stdCluster, now uint64) {
		if _, err := model.RepromotePrimary(context.Background(), c.h.cli,
			c.cl.Id, c.sp.Ref.Shard, c.sp.Ref.Id, c.sp.Ref.Name, 1, now,
			nil); err != nil {
			t.Fatalf("RepromotePrimary: %v", err)
		}
	})
}

// TestAReEnabledPrimaryStartsItsBoundAgain pins HL10 on the gateway's
// re-enable of a primary whose verdict stands: the primary never serves its
// term and is disabled, and so is the standby, so no candidate stands and
// AR7 replaces no disabled cntlr; past its bound, HL10's verdict, dated at
// its primary_epoch, stands with the role. The re-enable writes a new
// primary_epoch, from which the bound starts again. The primary's agent
// holds the re-enable's syncup for a while, as a converge that builds the
// primary stack does, so the coordinator's passes read the record before
// the cntlr's child hears anything under the new plan: AR7, which has a
// controller node to replace it on, replaces the primary no sooner than
// the new primary_epoch plus cntlr_unhealthy, not at the first pass after
// the re-enable, and on a verdict dated at it.
func TestAReEnabledPrimaryStartsItsBoundAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 3)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	foSetDisabled(t, c, 2, true)
	unNeverServes(t, c, stdCnAddr(1), 1)
	foSetDisabled(t, c, 1, true)
	old := uint64(time.Now().Unix()) - unCntlrTh
	unSetPrimaryEpoch(t, c, 1, old)
	rec := h.waitRecord(t, 20*time.Second, w, msgHealthChanged,
		unIsUnserved(1))
	if rec.num("err_epoch") != old {
		t.Fatalf("the verdict's err_epoch %d, want the primary_epoch %d",
			rec.num("err_epoch"), old)
	}
	time.Sleep(2 * time.Second)
	if got := foReactions(h, w, reactionReplaceCntlr); len(got) != 0 {
		t.Fatalf("a disabled primary was replaced: %v", got[0].attrs)
	}
	if got := c.cntlr(t, 1).GetErrEpoch(); got != old {
		t.Fatalf("the disabled primary's err_epoch %d, want the verdict's %d",
			got, old)
	}
	agent := c.h.fleet.Agent(stdCnAddr(1))
	key := agentfake.CntlrKey(stdSpId, 1)
	foLever(t, agent, key, func(o *agentfake.Object) { o.HangSyncup = true })
	before := uint64(time.Now().Unix())
	if _, err := gateway.NewServer(h.cli).UpdateCntlrEnabled(ctx,
		&pb.UpdateCntlrEnabledRequest{
			ClusterName: c.cl.Name,
			SpName:      c.sp.Ref.Name,
			CntlrId:     1,
			Enabled:     true,
		}); err != nil {
		t.Fatalf("UpdateCntlrEnabled: %v", err)
	}
	epoch := c.cntlr(t, 1).GetPrimaryEpoch()
	if epoch < before {
		t.Fatalf("the re-enable's primary_epoch %d, want the call's clock, "+
			"at least %d", epoch, before)
	}
	time.Sleep(3 * time.Second)
	foLever(t, agent, key, func(o *agentfake.Object) { o.HangSyncup = false })
	replaced := h.waitRecord(t, 30*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionReplaceCntlr &&
				rec.num("old_cntlr_id") == 1
		})
	if replaced.at.Unix() < int64(epoch)+unCntlrTh {
		t.Fatalf("cntlr 1 was replaced %ds after the re-enable's "+
			"primary_epoch, want at least cntlr_unhealthy %ds",
			replaced.at.Unix()-int64(epoch), unCntlrTh)
	}
	var last logRecord
	for _, rec := range h.records(w, msgHealthChanged) {
		if unIsUnserved(1)(rec) && !rec.at.After(replaced.at) {
			last = rec
		}
	}
	if last.num("err_epoch") != epoch {
		t.Fatalf("the verdict that replaced cntlr 1 is dated %d, want the "+
			"re-enable's primary_epoch %d", last.num("err_epoch"), epoch)
	}
}

// TestADisabledPrimaryThatNeverServesIsTakenOver pins HL10 on a disabled
// primary (AR5): its planned handover waits for its term served, which
// never comes; at its bound HL10's verdict gives it an epoch, with which
// the handover does not fit (handoverFits), and the role moves by a
// takeover, before the handover's own wait of common.FenceRoundIntervals
// cntlr_intervals would end.
func TestADisabledPrimaryThatNeverServesIsTakenOver(t *testing.T) {
	t.Parallel()
	const interval = 3
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 3)
	foSetCntlrInterval(t, c, interval)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	unNeverServes(t, c, stdCnAddr(1), 1)
	epoch := uint64(time.Now().Unix()) - unCntlrTh + 1
	unSetPrimaryEpoch(t, c, 1, epoch)
	disabled := time.Now()
	foSetDisabled(t, c, 1, true)
	h.waitRecord(t, 20*time.Second, w, msgReactionSkipped,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionHandover &&
				rec.str("reason") == reasonTermNotServed
		})
	moved := foWaitFailover(t, h, w, 1, 2, 40*time.Second)
	if moved.str("kind") != reactionFailover {
		t.Fatalf("the role moved by %q, want a takeover", moved.str("kind"))
	}
	rec := h.waitRecord(t, time.Second, w, msgHealthChanged, unIsUnserved(1))
	if rec.num("err_epoch") != epoch || moved.at.Before(rec.at) {
		t.Fatalf("the verdict %v and the takeover at %v: want the verdict, "+
			"dated %d, first", rec.attrs, moved.at, epoch)
	}
	wait := time.Duration(common.FenceRoundIntervals*interval) * time.Second
	if !moved.at.Before(disabled.Add(wait)) {
		t.Errorf("the takeover came %v after the disable, want before the "+
			"handover's wait of %v: the verdict moves the role",
			moved.at.Sub(disabled), wait)
	}
}
