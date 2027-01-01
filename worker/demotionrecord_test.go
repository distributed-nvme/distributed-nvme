package worker

import (
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// stampRecorder records, per object id, the fake-clock offset from start of
// the first request each side or cntlr stub gets at a revision of at least
// from.
type stampRecorder struct {
	mu    sync.Mutex
	h     *spHarness
	start time.Time
	from  uint64
	first map[uint64]time.Duration
}

func newStampRecorder(h *spHarness, from uint64) *stampRecorder {
	return &stampRecorder{h: h, start: h.clk.now(), from: from,
		first: make(map[uint64]time.Duration)}
}

func (r *stampRecorder) note(id, revision uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, seen := r.first[id]; !seen && revision >= r.from {
		r.first[id] = r.h.clk.now().Sub(r.start)
	}
}

func (r *stampRecorder) snapshot() map[uint64]time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[uint64]time.Duration, len(r.first))
	for id, at := range r.first {
		out[id] = at
	}
	return out
}

// settleEmpty waits a little real time for an early request to arrive, and
// reports whether none did.
func (r *stampRecorder) settleEmpty() bool {
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) {
		if len(r.snapshot()) != 0 {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return len(r.snapshot()) == 0
}

// TestDemotionHoldFromTheRecord pins RW22's demotion read from the cntlr
// record: a coordinator that starts after a failover's commit — a restart
// or a handoff — has no child it handed the old primary its primary plan,
// but the old primary's record names the demotion (demoted_revision). It
// hands the old primary its standby plan at once, with the field left out
// of the request, and holds the sides and the other cntlrs until the old
// primary reports or the demotion hold's timer ends; a bump inside the hold
// that still finds the record's demotion does not re-arm the timer; and the
// hold's end clears the record's demotion, once.
func TestDemotionHoldFromTheRecord(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const bump = testSpRev + 1
	state := failoverFixture(testSpRev)
	state.Cntlrs[spCntlrPrimary].DemotedRevision = testSpRev
	h.ops.setState(state)
	sides := newStampRecorder(h, testSpRev)
	cntlrs := newStampRecorder(h, testSpRev)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			sides.note(req.GetSidePointer().GetSideId(), req.GetRevision())
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	// The old primary's agent takes its demotion and never answers it.
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	for addr, stub := range h.cntlrs {
		old := addr == spCnA
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			if old {
				<-gate
				return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
			}
			cntlrs.note(req.GetCntlrPointer().GetCntlrId(), req.GetRevision())
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	w := h.start()
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "the old primary sent its standby plan", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == testSpRev && !req.GetCntlr().GetPrimary() {
				if got := req.GetCntlr().GetDemotedRevision(); got != 0 {
					t.Fatalf("the request carries demoted_revision %d", got)
				}
				return true
			}
		}
		return false
	})

	// One second in, a bump that changes no role and still finds the
	// record's demotion: it replaces what is held and keeps the deadline.
	h.clk.advance(time.Second)
	next := failoverFixture(bump)
	next.Cntlrs[spCntlrPrimary].DemotedRevision = testSpRev
	h.ops.setState(next)
	w.update(desiredState{revision: bump, handle: testSpName})

	wait := h.deps.tmo.demotionHold
	h.clk.advance(wait - time.Second - 250*time.Millisecond)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the failover inside the demotion hold: %v",
			sides.snapshot())
	}
	if early := cntlrs.snapshot(); len(early) != 0 {
		t.Fatalf("cntlrs were sent the failover inside the demotion hold: %v",
			early)
	}
	h.clk.advance(250 * time.Millisecond)
	waitFor(t, "every side and the two other cntlrs sent the failover",
		func() bool {
			return len(sides.snapshot()) == 5 && len(cntlrs.snapshot()) == 2
		})
	for id, at := range sides.snapshot() {
		if at != wait {
			t.Fatalf("side %d was first sent the failover %v in, want at "+
				"the demotion hold's deadline %v", id, at, wait)
		}
	}
	recs := h.logs.withMsg(msgSpDemotionUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one release by the timer",
			len(recs), msgSpDemotionUnsynced)
	}
	if ids, _ := recs[0]["cntlr_ids"].([]any); len(ids) != 1 ||
		ids[0] != float64(spCntlrPrimary) {
		t.Fatalf("cntlr_ids = %v, want [%d]", recs[0]["cntlr_ids"],
			spCntlrPrimary)
	}
	waitFor(t, "the record's demotion cleared", func() bool {
		return len(h.ops.clearCalls()) > 0
	})
	if got := h.ops.clearCalls(); !slices.Equal(got, []demotionClear{
		{spCntlrPrimary, testSpRev}}) {
		t.Fatalf("clears %+v, want the old primary's at %d", got, testSpRev)
	}
}

// TestDemotionHoldFromTheRecordEndsOnTheReport: the hold read from the
// record ends as soon as the old primary reports its demotion applied, with
// no record of an unsynced demotion, and clears the record's demotion.
func TestDemotionHoldFromTheRecordEndsOnTheReport(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := failoverFixture(testSpRev)
	state.Cntlrs[spCntlrPrimary].DemotedRevision = testSpRev
	h.ops.setState(state)
	sides := newStampRecorder(h, testSpRev)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			sides.note(req.GetSidePointer().GetSideId(), req.GetRevision())
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	h.start()
	waitFor(t, "every side sent the failover", func() bool {
		return len(sides.snapshot()) == 5
	})
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: the old primary answered",
			len(recs), msgSpDemotionUnsynced)
	}
	waitFor(t, "the record's demotion cleared", func() bool {
		return slices.Equal(h.ops.clearCalls(), []demotionClear{
			{spCntlrPrimary, testSpRev}})
	})
}

// TestReplacementOfThePrimaryHoldsTheSides pins RW22's hold on a cntlr
// replacement: one that deletes the primary, whose child was last handed a
// primary plan, holds the sides and the other cntlrs, the new primary
// included, for the demotion hold's whole time, nothing reporting for the
// deleted cntlr; one that deletes a standby holds nothing beyond RW14's
// sides-first hold, the sides told at once.
func TestReplacementOfThePrimaryHoldsTheSides(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oldId     uint64
		asPrimary bool
	}{
		{"the primary", spCntlrPrimary, true},
		{"a standby", spCntlrStandby, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSpHarness(t)
			h.addFixtureAgents()
			h.addCntlr(replCnA)
			state := spFixture()
			state.Conf.NextId = replFirstId
			h.ops.setState(state)
			sides := newStampRecorder(h, testSpRev+1)
			for _, stub := range h.sides {
				stub.syncupReply = func(
					req *pb.SyncupSideRequest,
				) *pb.SyncupSideReply {
					sides.note(req.GetSidePointer().GetSideId(),
						req.GetRevision())
					return &pb.SyncupSideReply{Revision: req.GetRevision(),
						SideInfo: confirmedSideInfo(req)}
				}
			}
			w := h.start()
			h.reactWith(w, &fakeReactionOps{})
			waitFor(t, "every cntlr synced at N", func() bool {
				for _, addr := range []string{spCnA, spCnB, spCnC} {
					if len(h.cntlrs[addr].syncups()) == 0 {
						return false
					}
				}
				return true
			})
			sides.start = h.clk.now()
			loads := h.ops.loadCnt()
			newId, revision := h.ops.commitReplace(tc.oldId, replCnA,
				replCnIdA, tc.asPrimary)
			w.update(desiredState{revision: revision, handle: testSpName})
			waitFor(t, "the replacement's fan-out", func() bool {
				return h.ops.loadCnt() > loads
			})
			if !tc.asPrimary {
				waitFor(t, "every side sent the replacement at once",
					func() bool { return len(sides.snapshot()) == 5 })
				if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
					t.Fatalf("a replacement of a standby ran a demotion "+
						"hold: %v", recs)
				}
				if got := h.ops.clearCalls(); len(got) != 0 {
					t.Fatalf("a replacement of a standby cleared %v", got)
				}
				return
			}
			wait := h.deps.tmo.demotionHold
			h.clk.advance(wait - 250*time.Millisecond)
			if !sides.settleEmpty() {
				t.Fatalf("sides were sent the replacement inside the "+
					"demotion hold: %v", sides.snapshot())
			}
			if got := len(h.cntlrs[replCnA].syncups()); got != 0 {
				t.Fatalf("the new primary was sent %d requests inside the "+
					"demotion hold", got)
			}
			// The hold's timer starts with the fan-out, which the test sees
			// begin but not end, so the clock is stepped on until the sides
			// are told, none of them before the hold's time.
			for step := 0; len(sides.snapshot()) < 5; step++ {
				if step == 40 {
					t.Fatalf("the sides were never sent the replacement: %v",
						sides.snapshot())
				}
				h.clk.advance(250 * time.Millisecond)
				settle := time.Now().Add(200 * time.Millisecond)
				for time.Now().Before(settle) && len(sides.snapshot()) < 5 {
					time.Sleep(time.Millisecond)
				}
			}
			for id, at := range sides.snapshot() {
				if at < wait {
					t.Fatalf("side %d was first sent the replacement %v in, "+
						"before the demotion hold's end %v", id, at, wait)
				}
			}
			recs := h.logs.withMsg(msgSpDemotionUnsynced)
			if len(recs) != 1 {
				t.Fatalf("%d %q records, want one", len(recs),
					msgSpDemotionUnsynced)
			}
			if ids, _ := recs[0]["cntlr_ids"].([]any); len(ids) != 1 ||
				ids[0] != float64(tc.oldId) {
				t.Fatalf("cntlr_ids = %v, want [%d]", recs[0]["cntlr_ids"],
					tc.oldId)
			}
			// The replacement's mark on the new primary's record is cleared
			// at the hold's end, as a demotion's record is.
			waitFor(t, "the replacement's mark cleared", func() bool {
				return slices.Equal(h.ops.clearCalls(), []demotionClear{
					{newId, revision}})
			})
		})
	}
}

// gateOldPrimary makes the old primary's agent (spCnA) take every syncup
// past the first revision and answer none until the returned release runs.
func gateOldPrimary(t *testing.T, h *spHarness) func() {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	stub := h.cntlrs[spCnA]
	stub.mu.Lock()
	stub.syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		if req.GetRevision() > testSpRev {
			<-gate
		}
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	stub.mu.Unlock()
	return release
}

// noteSides records the first syncup of each side at a revision of at least
// from. It may run while the worker calls the stubs: each reply is set
// under its stub's lock.
func noteSides(h *spHarness, from uint64) *stampRecorder {
	sides := newStampRecorder(h, from)
	for _, stub := range h.sides {
		stub.mu.Lock()
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			sides.note(req.GetSidePointer().GetSideId(), req.GetRevision())
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
		stub.mu.Unlock()
	}
	return sides
}

// syncedAtN waits for every cntlr's first syncup at the harness's revision.
func syncedAtN(t *testing.T, h *spHarness) {
	t.Helper()
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, addr := range []string{spCnA, spCnB, spCnC} {
			if len(h.cntlrs[addr].syncups()) == 0 {
				return false
			}
		}
		return true
	})
}

// TestOwnFailoverClearsTheRecord: the hold a coordinator runs for its own
// failover, here ended by its timer since the old primary never answers,
// clears the record's demotion once, at the failover's revision, so a later
// bump finds no demotion and runs no second hold: its sides are told at once.
func TestOwnFailoverClearsTheRecord(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	release := gateOldPrimary(t, h)
	w := h.start()
	// Registered after start, so it runs before the coordinator's stop,
	// which would otherwise wait for the held SyncupCntlr to time out.
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	syncedAtN(t, h)
	failRev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	sides := noteSides(h, failRev)
	w.update(desiredState{revision: failRev, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == failRev && !req.GetCntlr().GetPrimary() {
				return true
			}
		}
		return false
	})
	h.clk.advance(h.deps.tmo.demotionHold)
	waitFor(t, "every side sent the failover", func() bool {
		return len(sides.snapshot()) == 5
	})
	waitFor(t, "the record's demotion cleared", func() bool {
		return len(h.ops.clearCalls()) > 0
	})
	if got := h.ops.clearCalls(); !slices.Equal(got, []demotionClear{
		{spCntlrPrimary, failRev}}) {
		t.Fatalf("clears %+v, want the old primary's at %d", got, failRev)
	}

	bump := h.ops.commitBump()
	later := noteSides(h, bump)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "every side sent the bump at once", func() bool {
		return len(later.snapshot()) == 5
	})
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 1 {
		t.Fatalf("%d %q records, want the failover's one", len(recs),
			msgSpDemotionUnsynced)
	}
}

// TestFailedClearHoldsNoMore: a clear that fails is logged, and the record
// keeps its demotion; a later bump, whose fan-out finds the old primary's
// report at that revision already, runs no second hold.
func TestFailedClearHoldsNoMore(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	h.ops.clearErr = errors.New("etcd down")
	w := h.start()
	h.reactWith(w, &fakeReactionOps{})
	syncedAtN(t, h)
	failRev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	sides := noteSides(h, failRev)
	w.update(desiredState{revision: failRev, handle: testSpName})
	waitFor(t, "every side sent the failover", func() bool {
		return len(sides.snapshot()) == 5
	})
	waitFor(t, "the failed clear logged", func() bool {
		return len(h.logs.withMsg(msgSpDemotionClearFailed)) == 1
	})

	bump := h.ops.commitBump()
	later := noteSides(h, bump)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "every side sent the bump at once", func() bool {
		return len(later.snapshot()) == 5
	})
	if n := len(h.ops.clearCalls()); n != 1 {
		t.Fatalf("%d clears, want the one at the failover's hold", n)
	}
}

// TestNoDemotionForAPrimaryNotDeleted: a primary the plan leaves idle, its
// CN's record missing (RW14), and one a drain takes away, are no demotion
// (RW22): the sides are told at once, and no hold runs.
func TestNoDemotionForAPrimaryNotDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(state *model.SpState)
	}{
		{"its CN's record missing", func(state *model.SpState) {
			delete(state.CnByAddr, spCnA)
		}},
		{"a drain", func(state *model.SpState) {
			state.Conf.Deleting = true
			state.Conf.CntlrIdList = nil
			state.Cntlrs = map[uint64]*pb.Cntlr{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSpHarness(t)
			h.addFixtureAgents()
			w := h.start()
			h.reactWith(w, &fakeReactionOps{})
			syncedAtN(t, h)
			loads := h.ops.loadCnt()
			next := spFixture()
			next.SpRevision = testSpRev + 1
			next.CnByAddr = maps.Clone(next.CnByAddr)
			next.Conf = proto.Clone(next.Conf).(*pb.SpConf)
			tc.apply(next)
			h.ops.setState(next)
			w.update(desiredState{revision: testSpRev + 1,
				handle: testSpName})
			waitFor(t, "the fan-out", func() bool {
				return h.ops.loadCnt() > loads
			})
			h.clk.advance(h.deps.tmo.demotionHold + time.Second)
			time.Sleep(100 * time.Millisecond)
			if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
				t.Fatalf("a demotion hold ran: %v", recs)
			}
		})
	}
}

// TestANewerDemotionRearmsTheHold: while the hold read from the record
// waits for a demotion, a fan-out whose record names a newer one — the cntlr
// promoted and demoted again between two fan-outs — is a new demotion: the
// hold waits for that revision and re-arms its timer, and its end clears
// the newer value.
func TestANewerDemotionRearmsTheHold(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const bump = testSpRev + 2
	state := failoverFixture(testSpRev)
	state.Cntlrs[spCntlrPrimary].DemotedRevision = testSpRev
	h.ops.setState(state)
	sides := noteSides(h, testSpRev)
	release := gateOldPrimary(t, h)
	// The gate holds syncups past testSpRev only: hold the first one too.
	gate := make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(gate) })
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		<-gate
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	w := h.start()
	t.Cleanup(release)
	t.Cleanup(releaseFirst)
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "the old primary sent its standby plan", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0
	})

	h.clk.advance(time.Second)
	loads := h.ops.loadCnt()
	next := failoverFixture(bump)
	next.Cntlrs[spCntlrPrimary].DemotedRevision = bump
	h.ops.setState(next)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the fan-out of the newer demotion", func() bool {
		return h.ops.loadCnt() > loads
	})
	// The fan-out's plan work after its load takes no time on the fake
	// clock; give it real time to finish before the clock moves.
	time.Sleep(50 * time.Millisecond)
	wait := h.deps.tmo.demotionHold
	// The first deadline passes: the re-armed hold still holds the sides.
	h.clk.advance(wait - time.Second + 250*time.Millisecond)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the failover at the first demotion's "+
			"deadline: %v", sides.snapshot())
	}
	h.clk.advance(time.Second)
	waitFor(t, "every side sent the failover", func() bool {
		return len(sides.snapshot()) == 5
	})
	waitFor(t, "the newer demotion cleared", func() bool {
		return len(h.ops.clearCalls()) > 0
	})
	if got := h.ops.clearCalls(); !slices.Equal(got, []demotionClear{
		{spCntlrPrimary, bump}}) {
		t.Fatalf("clears %+v, want the newer demotion's at %d", got, bump)
	}
}

// TestTheDemotionRecordOutlivesTheFenceRound: a failover whose old primary
// reports its demotion at once, with leg D's side holding its syncup, so the
// fence round runs with every side handed the new term's fence. The old
// primary's record must keep its demotion while the round runs, and lose it
// once the round has ended (RW22, RW24); the promotion goes only then.
func TestTheDemotionRecordOutlivesTheFenceRound(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	if rev != bump {
		t.Fatalf("the failover wrote revision %d, want %d", rev, bump)
	}
	h.w.update(desiredState{revision: rev, handle: testSpName})
	h.awaitRoundSides(rev)
	h.settleNoPromotion(rev, "before leg D's side confirmed the fence")
	if got := h.ops.clearCalls(); len(got) != 0 {
		t.Fatalf("the record's demotion was cleared during the fence "+
			"round: %+v", got)
	}
	h.release(spSideD, rev)
	h.awaitPromotion(rev)
	waitFor(t, "the record's demotion cleared once the round ended",
		func() bool {
			return slices.Equal(h.ops.clearCalls(), []demotionClear{
				{spCntlrPrimary, rev}})
		})
}

// TestAFanOutInTheFenceRoundRunsNoSecondDemotionHold: the old primary never
// answers its demotion, so the demotion hold ends by its timer and the
// record's demotion stays unreported; a bump during the fence round, whose
// load still reads the record's demotion, must run no second demotion hold:
// the promotion goes as soon as leg D's side confirms the fence.
func TestAFanOutInTheFenceRoundRunsNoSecondDemotionHold(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	stub := h.cntlrs[spCnA]
	stub.mu.Lock()
	stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
		if req.GetRevision() > testSpRev {
			<-gate
		}
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	stub.mu.Unlock()
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == rev && !req.GetCntlr().GetPrimary() {
				return true
			}
		}
		return false
	})
	h.clk.advance(h.deps.tmo.demotionHold)
	h.awaitRoundSides(rev)
	if n := len(h.logs.withMsg(msgSpDemotionUnsynced)); n != 1 {
		t.Fatalf("%d %q records after the hold's timer, want 1", n,
			msgSpDemotionUnsynced)
	}
	loads := h.ops.loadCnt()
	next := h.ops.commitBump()
	h.w.update(desiredState{revision: next, handle: testSpName})
	waitFor(t, "the bump's fan-out", func() bool {
		return h.ops.loadCnt() > loads
	})
	time.Sleep(100 * time.Millisecond)
	h.release(spSideD, rev)
	h.release(spSideD, next)
	h.awaitPromotion(next)
	if n := len(h.logs.withMsg(msgSpDemotionUnsynced)); n != 1 {
		t.Fatalf("%d %q records, want the failover's one: the bump ran "+
			"a second demotion hold", n, msgSpDemotionUnsynced)
	}
	waitFor(t, "the record's demotion cleared once", func() bool {
		return slices.Equal(h.ops.clearCalls(), []demotionClear{
			{spCntlrPrimary, rev}})
	})
}

// TestACoordinatorStartedDuringTheFenceRoundHoldsThePromotion: a second
// coordinator starts, as after a handoff or in an overlap, while the first
// one's fence round runs with leg D's side holding its syncup. It finds the
// old primary's record, which the round keeps, runs its own hold and round,
// and sends the new primary the failover only once leg D's side has
// confirmed the fence (RW22, RW24).
func TestACoordinatorStartedDuringTheFenceRoundHoldsThePromotion(
	t *testing.T,
) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	h.awaitRoundSides(rev)
	h.settleNoPromotion(rev, "in the first coordinator's round")
	loads := h.ops.loadCnt()
	w2 := startSpWorker(revWorkerParams{
		deps:    h.deps,
		role:    common.WorkerRoleSp,
		shard:   testShard,
		cid:     testCid,
		id:      testSpId,
		seed:    seedOf(4),
		desired: desiredState{revision: rev, handle: testSpName},
	}, h.ops)
	t.Cleanup(w2.stop)
	t.Cleanup(h.releaseAll)
	waitFor(t, "the second coordinator's load", func() bool {
		return h.ops.loadCnt() > loads
	})
	h.settleNoPromotion(rev, "after the second coordinator started")
	h.release(spSideD, rev)
	h.awaitPromotion(rev)
}

// TestACoordinatorThatStartsOnTheRecordRunsTheFenceRound: a coordinator
// that starts on a failed-over pool whose old primary's record names the
// failover runs the demotion hold and then its fence round: every side is
// handed the term's fence at once, the new primary waits for leg D's side's
// confirmation, and the record is cleared once, at the round's end.
func TestACoordinatorThatStartsOnTheRecordRunsTheFenceRound(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := failoverFixture(testSpRev)
	state.Cntlrs[spCntlrPrimary].DemotedRevision = testSpRev
	h.ops.setState(state)
	var mu sync.Mutex
	first := map[uint64]bool{}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			id := req.GetSidePointer().GetSideId()
			mu.Lock()
			first[id] = true
			mu.Unlock()
			if id == spSideD {
				<-gate
			}
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	w := h.start()
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	sent := func(id uint64) bool {
		mu.Lock()
		defer mu.Unlock()
		return first[id]
	}
	waitFor(t, "the round's sides", func() bool {
		for _, id := range fenceSides {
			if !sent(id) {
				return false
			}
		}
		return true
	})
	time.Sleep(300 * time.Millisecond)
	if len(h.cntlrs[spCnB].syncups()) != 0 {
		t.Fatalf("the new primary was sent the failover before leg D's " +
			"side confirmed the fence")
	}
	if got := h.ops.clearCalls(); len(got) != 0 {
		t.Fatalf("the record was cleared during the round: %v", got)
	}
	release()
	waitFor(t, "the new primary sent the failover", func() bool {
		return len(h.cntlrs[spCnB].syncups()) > 0
	})
	waitFor(t, "the record cleared once", func() bool {
		return len(h.ops.clearCalls()) == 1
	})
	if n := len(h.logs.withMsg(msgSpFenceRoundEnded)); n != 1 {
		t.Fatalf("%d %q records, want 1", n, msgSpFenceRoundEnded)
	}
}

// TestADemotionDuringTheFenceRoundTakesItsRecordsOver: a second failover,
// back to the first primary, demotes the new primary while the first
// failover's fence round runs. The demotion hold that ends the round takes
// the round's record over, so once the holds and rounds have ended both old
// primaries' records are cleared, each at its own failover's revision.
func TestADemotionDuringTheFenceRoundTakesItsRecordsOver(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	t.Cleanup(h.releaseAll)
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	h.awaitRoundSides(rev)
	h.settleNoPromotion(rev, "in the first failover's round")
	rev2 := h.ops.commitFailover(spCntlrStandby, spCntlrPrimary)
	h.w.update(desiredState{revision: rev2, handle: testSpName})
	waitFor(t, "the second demotion sent", func() bool {
		for _, stub := range h.cntlrs {
			for _, req := range stub.syncups() {
				if req.GetRevision() == rev2 &&
					!req.GetCntlr().GetPrimary() {
					return true
				}
			}
		}
		return false
	})
	h.clk.advance(h.deps.tmo.demotionHold)
	h.releaseAll()
	waitFor(t, "both records cleared", func() bool {
		got := h.ops.clearCalls()
		return slices.Contains(got, demotionClear{spCntlrPrimary, rev}) &&
			slices.Contains(got, demotionClear{spCntlrStandby, rev2})
	})
}

// f3Start is a coordinator that starts after a replacement of the primary, as
// a restarted worker or a new owner does. It has no child of the deleted
// primary; the new primary's record names the replacement.
func f3Start(t *testing.T) (*spHarness, *stampRecorder, uint64, uint64) {
	t.Helper()
	h := newSpHarness(t)
	h.addFixtureAgents()
	h.addCntlr(replCnA)
	state := spFixture()
	state.Conf.NextId = replFirstId
	// The replacement's bump lands on the revision the coordinator starts at.
	state.SpRevision = testSpRev - 1
	h.ops.setState(state)
	newId, revision := h.ops.commitReplace(spCntlrPrimary, replCnA,
		replCnIdA, true)
	sides := newStampRecorder(h, revision)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			sides.note(req.GetSidePointer().GetSideId(), req.GetRevision())
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	return h, sides, newId, revision
}

// The sides must be held for the demotion hold's whole time, and the mark
// cleared at its end.
func TestANewCoordinatorHoldsTheSidesAfterAReplacement(t *testing.T) {
	h, sides, newId, revision := f3Start(t)
	if revision != testSpRev {
		t.Fatalf("the replacement wrote revision %d, want %d", revision,
			testSpRev)
	}
	h.start()
	wait := h.deps.tmo.demotionHold
	h.clk.advance(wait - 250*time.Millisecond)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the replacement inside the demotion "+
			"hold: %v", sides.snapshot())
	}
	for step := 0; len(sides.snapshot()) < 5; step++ {
		if step == 40 {
			t.Fatalf("the sides were never sent the replacement: %v",
				sides.snapshot())
		}
		h.clk.advance(250 * time.Millisecond)
		settle := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(settle) && len(sides.snapshot()) < 5 {
			time.Sleep(time.Millisecond)
		}
	}
	waitFor(t, "the replacement's mark cleared on the new primary's record",
		func() bool {
			return slices.Equal(h.ops.clearCalls(), []demotionClear{
				{newId, revision}})
		})
	// The mark is the worker's alone: the new primary's request leaves it
	// out, so its clear, which bumps no revision, changes no request.
	waitFor(t, "the new primary sent the replacement", func() bool {
		return len(h.cntlrs[replCnA].syncups()) > 0
	})
	for _, req := range h.cntlrs[replCnA].syncups() {
		if c := req.GetCntlr(); c.GetReplacedRevision() != 0 ||
			c.GetReplacedCntlrId() != 0 {
			t.Fatalf("the new primary's request carries the mark: "+
				"revision %d, cntlr %d", c.GetReplacedRevision(),
				c.GetReplacedCntlrId())
		}
	}
}

// TestADrainRunsNoHoldFromTheReplacementsMark: a coordinator that starts on
// a pool being drained finds the replacement's mark on the primary's record
// and runs no demotion hold for it, as a drain's deletion of a primary is no
// demotion (RW22).
func TestADrainRunsNoHoldFromTheReplacementsMark(t *testing.T) {
	h, _, newId, _ := f3Start(t)
	h.ops.mu.Lock()
	next := *h.ops.state
	next.Conf = proto.Clone(next.Conf).(*pb.SpConf)
	next.Conf.Deleting = true
	h.ops.state = &next
	marked := next.Cntlrs[newId].GetReplacedRevision() != 0
	h.ops.mu.Unlock()
	if !marked {
		t.Fatalf("the replacement left no mark")
	}
	w := h.start()
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "the drain's fan-out", func() bool { return h.ops.loadCnt() > 0 })
	// The fan-out arms a hold's timer after its load; the clock moves once
	// it has had the time to.
	time.Sleep(100 * time.Millisecond)
	h.clk.advance(h.deps.tmo.demotionHold + time.Second)
	time.Sleep(200 * time.Millisecond)
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("a demotion hold ran in a drain: %v", recs)
	}
}

// TestAFanOutInTheReplacementsFenceRoundRunsNoSecondDemotionHold: a
// replacement of the primary, whose deleted primary never reports, so the
// demotion hold ends by its timer and the fence round keeps the
// replacement's mark; a bump during the round, whose load still reads the
// mark, must run no second demotion hold: the replacement's promotion goes
// as soon as leg D's side confirms, and the mark is cleared once.
func TestAFanOutInTheReplacementsFenceRoundRunsNoSecondDemotionHold(
	t *testing.T,
) {
	const bump = testSpRev + 1
	h := newFenceHarnessWith(t, heldD(bump),
		func(state *model.SpState) { state.Conf.NextId = replFirstId })
	repl := h.addCntlr(replCnA)
	repl.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	newId, rev := h.ops.commitReplace(spCntlrPrimary, replCnA, replCnIdA,
		true)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	time.Sleep(200 * time.Millisecond)
	if len(repl.syncups()) != 0 {
		t.Fatalf("the replacement was sent its promotion inside the " +
			"demotion hold")
	}
	h.clk.advance(h.deps.tmo.demotionHold)
	h.awaitRoundSides(rev)
	if n := len(h.logs.withMsg(msgSpDemotionUnsynced)); n != 1 {
		t.Fatalf("%d %q records after the hold's timer, want 1", n,
			msgSpDemotionUnsynced)
	}
	if got := h.ops.clearCalls(); len(got) != 0 {
		t.Fatalf("cleared during the fence round: %v", got)
	}
	loads := h.ops.loadCnt()
	next := h.ops.commitBump()
	h.w.update(desiredState{revision: next, handle: testSpName})
	waitFor(t, "the bump's fan-out", func() bool {
		return h.ops.loadCnt() > loads
	})
	time.Sleep(100 * time.Millisecond)
	h.release(spSideD, rev)
	h.release(spSideD, next)
	waitFor(t, "the replacement sent its promotion", func() bool {
		for _, req := range repl.syncups() {
			if req.GetRevision() == next {
				return true
			}
		}
		return false
	})
	if n := len(h.logs.withMsg(msgSpDemotionUnsynced)); n != 1 {
		t.Fatalf("%d %q records, want the replacement's one: the bump ran "+
			"a second demotion hold", n, msgSpDemotionUnsynced)
	}
	waitFor(t, "the replacement's mark cleared once", func() bool {
		return slices.Equal(h.ops.clearCalls(), []demotionClear{
			{newId, rev}})
	})
}
