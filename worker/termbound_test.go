package worker

import (
	"context"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The bound of a term not served (dnv-worker.md HL10): a settling primary
// that has not served its term for cntlr_unhealthy since its primary_epoch,
// by two qualifying replies in a row, is judged unhealthy, and the epoch
// written is the primary_epoch.

// TestObserveSinceWritesTheGivenEpoch pins observeSince: an unhealthy
// transition writes the epoch it is given, a repeat writes nothing, a clean
// verdict clears it, and with no epoch given the transition writes the
// clock's now, as observeSettle does; the record names the reason.
func TestObserveSinceWritesTheGivenEpoch(t *testing.T) {
	logs := captureLogs(t)
	clk := newFakeClock()
	d := newTestDeps(testConfig(common.WorkerRoleSp), newFakeStore(), clk)
	writer := &fakeHealthWriter{}
	d.health = writer
	m := newCntlrMonitor(d, testCid, testSpId, spCntlrPrimary)
	ctx := context.Background()
	const since = uint64(1234)
	m.observeSince(ctx, healthErrorRow, resTermNotServed, false, since)
	m.observeSince(ctx, healthErrorRow, resTermNotServed, false, since+5)
	writes := writer.all()
	if len(writes) != 1 || writes[0].epoch != since ||
		writes[0].record != healthRecordCntlr {
		t.Fatalf("writes %+v, want one cntlr write of epoch %d", writes,
			since)
	}
	recs := logs.withMsg(msgHealthChanged)
	if len(recs) != 1 || recs[0]["res_name"] != resTermNotServed ||
		recs[0]["err_epoch"] != float64(since) {
		t.Fatalf("records %v, want one naming %q at %d", recs,
			resTermNotServed, since)
	}
	m.observeSince(ctx, healthClean, "", false, since)
	m.observeSince(ctx, healthErrorRow, "store", false, 0)
	writes = writer.all()
	if len(writes) != 3 || writes[1].epoch != 0 ||
		writes[2].epoch != clk.nowUnix() {
		t.Fatalf("writes %+v, want a clear and then an epoch of now %d",
			writes, clk.nowUnix())
	}
}

// TestObserveSinceDropsAVerdictOfAnotherPrimaryEpoch pins the monitor's own
// test of HL10's date: once an offer brought the record's primary_epoch, a
// verdict dated at another neither sets nor clears, and one dated at it is
// written; before any offer, the date is taken as given.
func TestObserveSinceDropsAVerdictOfAnotherPrimaryEpoch(t *testing.T) {
	clk := newFakeClock()
	d := newTestDeps(testConfig(common.WorkerRoleSp), newFakeStore(), clk)
	writer := &fakeHealthWriter{}
	d.health = writer
	m := newCntlrMonitor(d, testCid, testSpId, spCntlrPrimary)
	ctx := context.Background()
	const old, fresh = uint64(1000), uint64(2000)
	m.observeSince(ctx, healthErrorRow, resTermNotServed, false, old)
	m.observeSince(ctx, healthClean, "", false, 0)
	m.offerCntlrRecord(0, fresh, m.loadSeq())
	m.observeSince(ctx, healthErrorRow, resTermNotServed, false, old)
	if writes := writer.all(); len(writes) != 2 {
		t.Fatalf("writes %+v, want none dated at the old primary_epoch "+
			"after the record's new one", writes)
	}
	m.observeSince(ctx, healthErrorRow, resTermNotServed, false, fresh)
	if writes := writer.all(); len(writes) != 3 || writes[2].epoch != fresh {
		t.Fatalf("writes %+v, want one dated at the record's %d", writes,
			fresh)
	}
}

// unservedPlan is settlePlan's primary, settling, at term 7 and read-write,
// with a primary_epoch of age seconds by the driver's clock and a
// cntlr_unhealthy of bound seconds.
func unservedPlan(d *cntlrDriver, age, bound uint64) *cntlrPlan {
	plan := settlePlan(true, true)
	plan.req.Term = 7
	plan.req.SpLevel = pb.SpLevel_SP_LEVEL_READWRITE
	plan.primaryEpoch = d.deps.clk.nowUnix() - age
	plan.unservedAfter = uint32(bound)
	return plan
}

// unservedWrites are the writes of a cntlr's unhealthy epoch among hw's.
func unservedWrites(hw *fakeHealthWriter) []healthWrite {
	var out []healthWrite
	for _, w := range hw.all() {
		if w.record == healthRecordCntlr && w.epoch != 0 {
			out = append(out, w)
		}
	}
	return out
}

// TestTermNotServedNeedsTwoReportsPastTheBound pins HL10's verdict: past the
// bound, the first qualifying reply judges nothing and the second judges the
// primary unhealthy with the epoch of its primary_epoch; a round answering
// from an observation the loop has seen adds nothing; a reply that carries
// the term served clears the verdict; and none of the guards gives one.
func TestTermNotServedNeedsTwoReportsPastTheBound(t *testing.T) {
	ctx := context.Background()
	const bound = 600
	syncup := &replyState{revision: 7, infoPresent: true}
	round := &replyState{revision: 7, infoPresent: true, fromRound: true,
		newObs: true}
	unserved := func(d *cntlrDriver) bool {
		d.memo.mu.Lock()
		defer d.memo.mu.Unlock()
		return d.memo.unserved[d.cntlrId]
	}
	newDriver := func(t *testing.T, age uint64) (*cntlrDriver,
		*fakeHealthWriter, *logCapture) {
		t.Helper()
		d, hw, logs := settleDriver(t, settlePlan(true, true))
		d.memo = newVerdictMemo()
		plan := unservedPlan(d, age, bound)
		d.install(plan)
		d.plan = plan
		return d, hw, logs
	}

	t.Run("two replies past the bound", func(t *testing.T) {
		d, hw, logs := newDriver(t, bound)
		d.observe(ctx, syncup)
		if got := unservedWrites(hw); len(got) != 0 || unserved(d) {
			t.Fatalf("one reply judged: %+v", got)
		}
		// A round from an observation the loop has seen adds nothing.
		d.observe(ctx, &replyState{revision: 7, infoPresent: true,
			fromRound: true})
		if got := unservedWrites(hw); len(got) != 0 {
			t.Fatalf("a seen observation counted: %+v", got)
		}
		d.observe(ctx, round)
		got := unservedWrites(hw)
		if len(got) != 1 || got[0].epoch != d.plan.primaryEpoch ||
			!unserved(d) {
			t.Fatalf("writes %+v, want one of epoch %d", got,
				d.plan.primaryEpoch)
		}
		recs := logs.withMsg(msgHealthChanged)
		last := recs[len(recs)-1]
		if last["res_name"] != resTermNotServed {
			t.Fatalf("the record %v does not name %q", last,
				resTermNotServed)
		}
		// Statement 14: the term served clears the verdict and the epoch.
		d.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resOk("mirror")},
			TermServed:    7,
		}, 0)
		d.observe(ctx, syncup)
		all := hw.all()
		if unserved(d) || all[len(all)-1].epoch != 0 {
			t.Fatalf("the served term left the verdict: %+v", all)
		}
	})

	t.Run("before the bound", func(t *testing.T) {
		d, hw, _ := newDriver(t, bound-1)
		for range 3 {
			d.observe(ctx, syncup)
		}
		if got := unservedWrites(hw); len(got) != 0 || unserved(d) {
			t.Fatalf("judged before the bound: %+v", got)
		}
	})

	guards := []struct {
		name  string
		shape func(d *cntlrDriver, plan *cntlrPlan) *replyState
	}{
		{"a starting agent", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			return &replyState{revision: 7, code: common.ReplyCodeStarting}
		}},
		{"a reply not accepted", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			return &replyState{revision: 7,
				code: common.ReplyCodeInvalidConf}
		}},
		{"a reply at another revision", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			return &replyState{revision: 6, infoPresent: true}
		}},
		{"a level that builds no store", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			plan.req.SpLevel = pb.SpLevel_SP_LEVEL_NO_STORE
			return syncup
		}},
		{"a primary that is not settling", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			plan.settling = false
			return syncup
		}},
		{"no primary_epoch", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			plan.primaryEpoch = 0
			return syncup
		}},
		{"no term", func(d *cntlrDriver, plan *cntlrPlan) *replyState {
			plan.req.Term = 0
			return syncup
		}},
		{"a standby's plan", func(d *cntlrDriver,
			plan *cntlrPlan) *replyState {
			plan.primary = false
			return syncup
		}},
	}
	for _, g := range guards {
		t.Run(g.name, func(t *testing.T) {
			d, hw, _ := newDriver(t, bound)
			plan := unservedPlan(d, bound, bound)
			reply := g.shape(d, plan)
			d.install(plan)
			d.plan = plan
			d.health.settlePending = plan.settling
			for range 3 {
				d.observe(ctx, reply)
			}
			if got := unservedWrites(hw); len(got) != 0 || unserved(d) {
				t.Fatalf("judged: %+v", got)
			}
		})
	}
}

// TestTermNotServedKeepsToTheRecordsPrimaryEpoch pins HL10's verdict to the
// record's primary_epoch. A primary judged at its old bound gets a forced
// start, which writes a new primary_epoch and clears the err_epoch, while
// its child still drives the old plan behind the new term's fence round:
// the pass's offer of the cleared record, with the new primary_epoch, gives
// no verdict of the old plan, neither from a round nor from a syncup, and
// the verdict comes back only at the new primary_epoch plus the bound,
// dated at it. A child that took no offer yet starts its run again with a
// plan of another primary_epoch: the new plan's first reply, at the old
// revision, carries no verdict of the old run.
func TestTermNotServedKeepsToTheRecordsPrimaryEpoch(t *testing.T) {
	ctx := context.Background()
	const bound = 600
	syncup := func(rev uint64) *replyState {
		return &replyState{revision: rev, infoPresent: true}
	}
	// judged is a driver whose plan, at revision 7, is past its bound, and
	// which has written that bound's verdict; with offer, the pass offered
	// the record before.
	judged := func(t *testing.T, offer bool) (*cntlrDriver,
		*fakeHealthWriter, *fakeClock) {
		t.Helper()
		d, hw, _ := settleDriver(t, settlePlan(true, true))
		d.memo = newVerdictMemo()
		old := unservedPlan(d, bound, bound)
		d.install(old)
		d.plan = old
		if offer {
			d.health.offerCntlrRecord(0, old.primaryEpoch, d.health.loadSeq())
		}
		d.observe(ctx, syncup(7))
		d.observe(ctx, syncup(7))
		if got := unservedWrites(hw); len(got) != 1 ||
			got[0].epoch != old.primaryEpoch {
			t.Fatalf("writes %+v, want the old bound's verdict", got)
		}
		return d, hw, d.deps.clk.(*fakeClock)
	}
	// forced is the forced start's plan: revision 8, a primary_epoch of now.
	forced := func(d *cntlrDriver) *cntlrPlan {
		next := unservedPlan(d, 0, bound)
		next.req.Revision = 8
		return next
	}

	t.Run("the record's primary_epoch", func(t *testing.T) {
		d, hw, clk := judged(t, true)
		newEpoch := clk.nowUnix()
		d.health.offerCntlrRecord(0, newEpoch, d.health.loadSeq())
		d.observe(ctx, &replyState{revision: 7, infoPresent: true,
			fromRound: true})
		d.observe(ctx, syncup(7))
		if got := unservedWrites(hw); len(got) != 1 {
			t.Fatalf("the old plan's verdict written again over the "+
				"forced start: %+v", got)
		}
		d.memo.mu.Lock()
		stands := d.memo.unserved[d.cntlrId]
		d.memo.mu.Unlock()
		if stands {
			t.Fatal("the old plan's verdict stands in the memo AR5 reads")
		}
		d.install(forced(d))
		d.observe(ctx, syncup(7))
		for range 3 {
			d.observe(ctx, syncup(8))
		}
		if got := unservedWrites(hw); len(got) != 1 {
			t.Fatalf("a verdict before the new bound: %+v", got)
		}
		clk.advance(bound * time.Second)
		d.observe(ctx, syncup(8))
		d.observe(ctx, syncup(8))
		if got := unservedWrites(hw); len(got) != 2 ||
			got[1].epoch != newEpoch {
			t.Fatalf("writes %+v, want the new bound's verdict at %d", got,
				newEpoch)
		}
	})

	t.Run("a plan of another primary_epoch", func(t *testing.T) {
		d, hw, _ := judged(t, false)
		// The record's clear, before the new plan, as the pass's offer of
		// the err_epoch alone would give it.
		d.health.offerRecord(0, d.health.loadSeq())
		d.install(forced(d))
		d.observe(ctx, syncup(7))
		if got := unservedWrites(hw); len(got) != 1 {
			t.Fatalf("the old run judged the new plan: %+v", got)
		}
	})
}

// TestUnservedVerdictStandsForTheRun pins AR5's third way to its run
// (AR10): a primary judged for a term not served is failed over at its
// threshold with no counted round, and the same-error memo of that failover
// holds the row of the verdict, so the role does not come back to it over
// the same verdict; a primary whose epoch is set by another row needs its
// run as before.
func TestUnservedVerdictStandsForTheRun(t *testing.T) {
	setup := func(t *testing.T) *reactHarness {
		t.Helper()
		h := newReactHarness(t, reactFixture(t))
		h.judgeStored = false
		a := h.state.Cntlrs[reactCntlrA]
		a.Settling = true
		a.ErrEpoch = h.ago(common.DefaultCntlrUnhealthy)
		h.w.verdicts.noteCntlr(reactCntlrA, true)
		return h
	}
	t.Run("no run", func(t *testing.T) {
		h := setup(t)
		h.pass()
		h.wantOps()
	})
	t.Run("the verdict stands for the run", func(t *testing.T) {
		h := setup(t)
		h.w.verdicts.noteUnserved(reactCntlrA, true)
		h.pass()
		calls := h.wantOps("failover")
		if calls[0].oldId != reactCntlrA || calls[0].newId != reactCntlrB {
			t.Fatalf("failover %+v", calls[0])
		}
		m := h.w.reactor().lastFailover
		if m == nil || !m.rows[cntlrRowId{label: termServedLabel}] {
			t.Fatalf("the failover's memo %+v holds no term_served row", m)
		}
		// B, promoted, is judged for its term in turn: the role does not
		// come back to A over the same verdict.
		a, b := h.state.Cntlrs[reactCntlrA], h.state.Cntlrs[reactCntlrB]
		a.Primary, a.Settling, a.ErrEpoch = false, false, 0
		b.Primary, b.Settling = true, true
		b.ErrEpoch = h.now()
		h.w.verdicts.noteCntlr(reactCntlrB, true)
		h.w.verdicts.noteUnserved(reactCntlrB, true)
		h.clk.advance(time.Duration(common.DefaultCntlrUnhealthy) *
			time.Second)
		h.pass()
		h.wantOps("failover")
		h.wantSkipped(reactionFailover, reasonSameError)
	})
}
