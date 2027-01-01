package worker

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// handoverHarness drives the fixture SP through a planned handover (RW22)
// with agents that answer at once: a side confirms the fence its request
// carries; a primary reports the term of its request served, unless
// serveHeld; a standby whose request carries release HOLD reports the
// release ended at its request's term, unless releaseHeld; every other
// cntlr reports gates with no base. The model surface writes the phases as
// model.SetReleasePhase does, and each bump such a write commits is handed
// to the coordinator that runs, as the revision watch would.
type handoverHarness struct {
	*spHarness
	mu          sync.Mutex
	w           *spWorker
	releaseHeld bool
	serveHeld   bool
}

func newHandoverHarness(t *testing.T) *handoverHarness {
	h := &handoverHarness{spHarness: newSpHarness(t)}
	h.addFixtureAgents()
	h.ops.applyPhases = true
	h.ops.onPhase = func(revision uint64) {
		h.coordinator().update(
			desiredState{revision: revision, handle: testSpName})
	}
	for _, stub := range h.cntlrs {
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			info := &pb.CntlrInfo{}
			h.mu.Lock()
			switch {
			case req.GetCntlr().GetPrimary():
				if !h.serveHeld {
					info.TermServed = req.GetTerm()
				}
			case req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD:
				if !h.releaseHeld {
					info.Released = req.GetTerm()
				}
			}
			h.mu.Unlock()
			return &pb.SyncupCntlrReply{
				Revision: req.GetRevision(), CntlrInfo: info,
			}
		}
	}
	return h
}

// startAt starts a coordinator at revision, as a worker that takes the
// pool's shard does, and makes it the one the bumps go to.
func (h *handoverHarness) startAt(revision uint64) *spWorker {
	h.t.Helper()
	w := startSpWorker(revWorkerParams{
		deps:    h.deps,
		role:    common.WorkerRoleSp,
		shard:   testShard,
		cid:     testCid,
		id:      testSpId,
		seed:    seedOf(3),
		desired: desiredState{revision: revision, handle: testSpName},
	}, h.ops)
	h.t.Cleanup(w.stop)
	h.reactWith(w, &fakeReactionOps{})
	h.mu.Lock()
	h.w = w
	h.mu.Unlock()
	return w
}

func (h *handoverHarness) coordinator() *spWorker {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.w
}

func (h *handoverHarness) hold(release, serve bool) {
	h.mu.Lock()
	h.releaseHeld, h.serveHeld = release, serve
	h.mu.Unlock()
}

// oldReleases are the release modes of the requests the old primary,
// cntlr 1, was sent from its index from on, in order.
func (h *handoverHarness) oldReleases(from int) []pb.ReleaseMode {
	var out []pb.ReleaseMode
	for _, req := range h.cntlrs[spCnA].syncups()[from:] {
		out = append(out, req.GetRelease())
	}
	return out
}

// phase is the stored release_phase of cntlr 1.
func (h *handoverHarness) phase() pb.ReleasePhase {
	h.ops.mu.Lock()
	defer h.ops.mu.Unlock()
	return h.ops.state.Cntlrs[spCntlrPrimary].GetReleasePhase()
}

// awaitPromotedAt waits until the new primary, cntlr 2, has been sent a
// primary's request at revision.
func (h *handoverHarness) awaitPromotedAt(revision uint64) {
	h.t.Helper()
	waitFor(h.t, "the new primary sent its promotion", func() bool {
		for _, req := range h.cntlrs[spCnB].syncups() {
			if req.GetRevision() == revision && req.GetCntlr().GetPrimary() {
				return true
			}
		}
		return false
	})
}

// awaitEnded waits until the handover's phase is NONE again and the old
// primary has been sent a request with no release.
func (h *handoverHarness) awaitEnded() {
	h.t.Helper()
	waitFor(h.t, "the handover's end", func() bool {
		if h.phase() != pb.ReleasePhase_RELEASE_PHASE_NONE {
			return false
		}
		reqs := h.cntlrs[spCnA].syncups()
		return len(reqs) > 0 && reqs[len(reqs)-1].GetRelease() ==
			pb.ReleaseMode_RELEASE_MODE_NONE
	})
}

// wantOrdered fails unless releases is one or more HOLD, then one or more
// FLIP, then NONE alone: a handover never sends NONE before its end.
func wantOrdered(t *testing.T, releases []pb.ReleaseMode) {
	t.Helper()
	const (
		hold = pb.ReleaseMode_RELEASE_MODE_HOLD
		flip = pb.ReleaseMode_RELEASE_MODE_FLIP
		none = pb.ReleaseMode_RELEASE_MODE_NONE
	)
	steps := slices.Compact(slices.Clone(releases))
	if !slices.Equal(steps, []pb.ReleaseMode{hold, flip, none}) {
		t.Fatalf("the old primary was sent releases %v, want HOLD, then "+
			"FLIP, then NONE", releases)
	}
}

// wantPhaseMoves fails unless the coordinators wrote the three moves of a
// handover in order, each once, from the phase from on.
func wantPhaseMoves(t *testing.T, ops *fakeSpOps, from pb.ReleasePhase) {
	t.Helper()
	all := []phaseCall{
		{spCntlrPrimary, pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
			pb.ReleasePhase_RELEASE_PHASE_RELEASED},
		{spCntlrPrimary, pb.ReleasePhase_RELEASE_PHASE_RELEASED,
			pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE},
		{spCntlrPrimary, pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE,
			pb.ReleasePhase_RELEASE_PHASE_NONE},
	}
	var want []phaseCall
	for _, call := range all {
		if call.from >= from {
			want = append(want, call)
		}
	}
	if got := ops.phaseCalls(); !slices.Equal(got, want) {
		t.Fatalf("phase writes %+v, want %+v", got, want)
	}
}

// TestHoldDemotionEndsOnTheReleaseAfterALaterRevision pins RW22's hold of a
// release in HOLD when a revision comes between the handover's commit and
// the fan-out: the demoted cntlr's request carries the new term, the
// handover's revision, and its report of the release at that term ends the
// hold, though the fan-out's revision is a later one. The fake clock never
// moves, so only that report ends it; with the release held, nothing does.
func TestHoldDemotionEndsOnTheReleaseAfterALaterRevision(t *testing.T) {
	for _, released := range []bool{true, false} {
		name := "released"
		if !released {
			name = "not released"
		}
		t.Run(name, func(t *testing.T) {
			h := newHandoverHarness(t)
			h.hold(!released, false)
			h.startAt(testSpRev)
			h.awaitStart()
			term := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
			bump := h.ops.commitBump()
			h.coordinator().update(
				desiredState{revision: bump, handle: testSpName})
			waitFor(t, "the old primary sent its HOLD", func() bool {
				for _, req := range h.cntlrs[spCnA].syncups() {
					if req.GetRevision() == bump && req.GetTerm() == term &&
						req.GetRelease() ==
							pb.ReleaseMode_RELEASE_MODE_HOLD {
						return true
					}
				}
				return false
			})
			if !released {
				time.Sleep(200 * time.Millisecond)
				for _, req := range h.cntlrs[spCnB].syncups() {
					if req.GetRevision() == bump {
						t.Fatalf("the new primary was sent %d before the "+
							"old one reported its release", bump)
					}
				}
				return
			}
			h.awaitPromotedAt(bump)
			if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
				t.Fatalf("%q records %v, want none: the release ended the "+
					"hold", msgSpDemotionUnsynced, recs)
			}
		})
	}
}

// TestPlannedHandoverRunsHoldThenFlip pins the planned handover's course
// through the coordinator (RW22): the old primary is sent release HOLD, its
// report of the release moves the stored phase to RELEASED, the new
// primary's report of its term served to FLIP_DUE, whose bump sends the old
// primary release FLIP, and its report of every gate with no base ends the
// handover at NONE, with no release sent before then.
func TestPlannedHandoverRunsHoldThenFlip(t *testing.T) {
	h := newHandoverHarness(t)
	h.startAt(testSpRev)
	h.awaitStart()
	before := len(h.cntlrs[spCnA].syncups())
	term := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
	h.coordinator().update(desiredState{revision: term, handle: testSpName})
	h.awaitEnded()
	wantOrdered(t, h.oldReleases(before))
	wantPhaseMoves(t, h.ops, pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT)
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("%q records %v, want none", msgSpDemotionUnsynced, recs)
	}
}

// fixtureSideCnt is the count of sides the fixture SP names, each of which a
// fan-out's fence round hands its request.
const fixtureSideCnt = 5

// harnessHolds gives the coordinators the whole-worker harness's two bounds
// of RW22's demotion hold (harnessTimeouts) in place of production's: a
// takeover's demotion hold of a second and a planned handover's release
// wait of three. It is called before the first coordinator starts.
func (h *handoverHarness) harnessHolds() {
	tmo := harnessTimeouts()
	h.deps.tmo.demotionHold = tmo.demotionHold
	h.deps.tmo.handoverRelease = tmo.handoverRelease
}

// stampSides makes every side confirm the fence its request carries, as the
// harness's sides do, and notes on the recorder it returns the fake-clock
// offset, from now, of the first request each side gets at revision from or
// later: the fence round's start.
func (h *handoverHarness) stampSides(from uint64) *stampRecorder {
	sides := newStampRecorder(h.spHarness, from)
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

// gateOld makes the old primary's agent, cntlr 1's, hold every SyncupCntlr
// that holds(req) picks until the function it returns is called, or the case
// ends, and then answer it as the harness's agents do; it answers every
// other request at once. It is called after startAt, so that the case's end
// opens the gate before it stops the coordinator.
func (h *handoverHarness) gateOld(
	holds func(req *pb.SyncupCntlrRequest) bool,
) func() {
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	h.t.Cleanup(open)
	stub := h.cntlrs[spCnA]
	stub.mu.Lock()
	answer := stub.syncupReply
	stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
		if holds(req) {
			<-gate
		}
		return answer(req)
	}
	stub.mu.Unlock()
	return open
}

// awaitDemotedAt waits until the cntlr at addr has been sent a standby's
// request at revision with the release want, and fails on another release:
// the fan-out at revision has armed the demotion hold's timer by then.
func (h *handoverHarness) awaitDemotedAt(
	addr string, revision uint64, want pb.ReleaseMode,
) {
	h.t.Helper()
	waitFor(h.t, addr+"'s standby request", func() bool {
		for _, req := range h.cntlrs[addr].syncups() {
			if req.GetRevision() != revision || req.GetCntlr().GetPrimary() {
				continue
			}
			if got := req.GetRelease(); got != want {
				h.t.Fatalf("%s was sent its standby request at %d with "+
					"release %v, want %v", addr, revision, got, want)
			}
			return true
		}
		return false
	})
}

// awaitPromotedFrom waits until the cntlr at addr has been sent a primary's
// request at revision from or later.
func (h *handoverHarness) awaitPromotedFrom(addr string, from uint64) {
	h.t.Helper()
	waitFor(h.t, addr+"'s promotion", func() bool {
		for _, req := range h.cntlrs[addr].syncups() {
			if req.GetRevision() >= from && req.GetCntlr().GetPrimary() {
				return true
			}
		}
		return false
	})
}

// wantSidesFirstAt fails unless every side of the fixture is sent the
// fan-out, and each first at the offset at of the recorder.
func wantSidesFirstAt(
	t *testing.T, sides *stampRecorder, at time.Duration, what string,
) {
	t.Helper()
	waitFor(t, "every side sent the fan-out", func() bool {
		return len(sides.snapshot()) == fixtureSideCnt
	})
	for id, first := range sides.snapshot() {
		if first != at {
			t.Fatalf("side %d was first sent the fan-out %v in, want at %s "+
				"%v", id, first, what, at)
		}
	}
}

// wantUnsyncedOnce fails unless one record of an unsynced demotion is
// logged and it names the cntlr cntlrId.
func wantUnsyncedOnce(t *testing.T, h *handoverHarness, cntlrId uint64) {
	t.Helper()
	recs := h.logs.withMsg(msgSpDemotionUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one end by the bound", len(recs),
			msgSpDemotionUnsynced)
	}
	ids, _ := recs[0]["cntlr_ids"].([]any)
	if !slices.Contains(ids, any(float64(cntlrId))) {
		t.Fatalf("cntlr_ids = %v, want cntlr %d among them",
			recs[0]["cntlr_ids"], cntlrId)
	}
}

// TestPlannedHandoverWaitsForASlowRelease pins the bound of RW22's demotion
// hold on a planned handover: the old primary's agent runs its release
// inside the SyncupCntlr of its HOLD, as the cn agent does, and answers it
// released two seconds in — past a takeover's demotion hold of a second,
// inside the handover's release wait of three. The sides, which the fence
// round hands the handover, are first sent it at that answer, the new
// primary is promoted after them, and no record of an unsynced demotion is
// logged.
func TestPlannedHandoverWaitsForASlowRelease(t *testing.T) {
	const slow = 2 * time.Second
	h := newHandoverHarness(t)
	h.harnessHolds()
	if slow <= h.deps.tmo.demotionHold || slow >= h.deps.tmo.handoverRelease {
		t.Fatalf("the release at %v must fall between the demotion hold %v "+
			"and the release wait %v", slow, h.deps.tmo.demotionHold,
			h.deps.tmo.handoverRelease)
	}
	h.startAt(testSpRev)
	h.awaitStart()
	open := h.gateOld(func(req *pb.SyncupCntlrRequest) bool {
		return req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD
	})
	term := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
	sides := h.stampSides(term)
	h.coordinator().update(desiredState{revision: term, handle: testSpName})
	h.awaitDemotedAt(spCnA, term, pb.ReleaseMode_RELEASE_MODE_HOLD)

	h.clk.advance(h.deps.tmo.demotionHold)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the handover at a takeover's demotion "+
			"hold, before the old primary's release: %v", sides.snapshot())
	}
	h.clk.advance(slow - h.deps.tmo.demotionHold)
	open()
	wantSidesFirstAt(t, sides, slow, "the old primary's release")
	h.awaitPromotedFrom(spCnB, term)
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("%q records %v, want none: the release ended the hold",
			msgSpDemotionUnsynced, recs)
	}
}

// TestPlannedHandoverReleaseBoundExpires: an old primary that answers its
// HOLD but never reports its release ended holds the sides for the
// handover's release wait, three seconds of the harness, and no longer: the
// fence round starts at that bound, with the record of the unsynced
// demotion naming the old primary, and the new primary is promoted.
func TestPlannedHandoverReleaseBoundExpires(t *testing.T) {
	h := newHandoverHarness(t)
	h.harnessHolds()
	h.hold(true, false)
	h.startAt(testSpRev)
	h.awaitStart()
	term := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
	sides := h.stampSides(term)
	h.coordinator().update(desiredState{revision: term, handle: testSpName})
	h.awaitDemotedAt(spCnA, term, pb.ReleaseMode_RELEASE_MODE_HOLD)

	wait := h.deps.tmo.handoverRelease
	h.clk.advance(wait - 250*time.Millisecond)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the handover inside its release wait: %v",
			sides.snapshot())
	}
	h.clk.advance(250 * time.Millisecond)
	wantSidesFirstAt(t, sides, wait, "the release wait's bound")
	wantUnsyncedOnce(t, h, spCntlrPrimary)
	h.awaitPromotedFrom(spCnB, term)
}

// TestTakeoverKeepsTheDemotionHold: a takeover's old primary, whose standby
// request carries no release, that never answers its demotion holds the
// sides for a takeover's demotion hold, a second of the harness, and not
// for the handover's release wait.
func TestTakeoverKeepsTheDemotionHold(t *testing.T) {
	h := newHandoverHarness(t)
	h.harnessHolds()
	h.startAt(testSpRev)
	h.awaitStart()
	term := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.gateOld(func(req *pb.SyncupCntlrRequest) bool {
		return req.GetRevision() >= term
	})
	sides := h.stampSides(term)
	h.coordinator().update(desiredState{revision: term, handle: testSpName})
	h.awaitDemotedAt(spCnA, term, pb.ReleaseMode_RELEASE_MODE_NONE)

	wait := h.deps.tmo.demotionHold
	h.clk.advance(wait - 250*time.Millisecond)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the takeover inside its demotion hold: %v",
			sides.snapshot())
	}
	h.clk.advance(250 * time.Millisecond)
	wantSidesFirstAt(t, sides, wait, "the demotion hold's bound")
	wantUnsyncedOnce(t, h, spCntlrPrimary)
}

// TestADemotionJoiningAHandoverHoldTakesTheLongerBound: a takeover that
// demotes a planned handover's new primary inside the handover's demotion
// hold, while the old primary has not reported its release, joins the hold
// and re-arms its timer with the handover's release wait, since the old
// primary's plan still carries a release in HOLD (as model.Failover leaves
// a third cntlr's release_phase as it is): the sides are first sent the
// fan-out that wait after the join, not a takeover's demotion hold after
// it.
func TestADemotionJoiningAHandoverHoldTakesTheLongerBound(t *testing.T) {
	const joinAt = 500 * time.Millisecond
	h := newHandoverHarness(t)
	h.harnessHolds()
	// The takeover elects cntlr 3, which model.Failover refuses while it is
	// disabled.
	h.ops.mu.Lock()
	h.ops.state.Cntlrs[spCntlrDisabled].Disabled = false
	h.ops.mu.Unlock()
	h.hold(true, false)
	h.startAt(testSpRev)
	h.awaitStart()
	term := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
	sides := h.stampSides(term)
	h.coordinator().update(desiredState{revision: term, handle: testSpName})
	h.awaitDemotedAt(spCnA, term, pb.ReleaseMode_RELEASE_MODE_HOLD)

	h.clk.advance(joinAt)
	next := h.ops.commitFailover(spCntlrStandby, spCntlrDisabled)
	h.coordinator().update(desiredState{revision: next, handle: testSpName})
	h.awaitDemotedAt(spCnB, next, pb.ReleaseMode_RELEASE_MODE_NONE)

	wait := joinAt + h.deps.tmo.handoverRelease
	h.clk.advance(wait - joinAt - 250*time.Millisecond)
	if !sides.settleEmpty() {
		t.Fatalf("sides were sent the fan-out inside the release wait "+
			"the join re-armed: %v", sides.snapshot())
	}
	h.clk.advance(250 * time.Millisecond)
	wantSidesFirstAt(t, sides, wait, "the release wait from the join")
	wantUnsyncedOnce(t, h, spCntlrPrimary)
	h.awaitPromotedFrom(spCnC, next)
}

// TestHandoverResumesFromTheStoredPhase pins the stored handover phase
// (RW22) across a stop of the coordinator that owns the pool, as a crash or
// a shard handoff gives: the next coordinator, started on the record, sends
// the old primary the release its stored phase names — HOLD for HOLD_SENT
// and for RELEASED, never NONE — and takes the handover on to NONE. In the
// first case a bump comes between the stop and the start, so the new
// coordinator's demotion hold, which the record's demoted_revision runs,
// ends on the release at the handover's term, at a later revision.
func TestHandoverResumesFromTheStoredPhase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase pb.ReleasePhase
	}{
		{"HOLD_SENT", pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT},
		{"RELEASED", pb.ReleasePhase_RELEASE_PHASE_RELEASED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandoverHarness(t)
			// The first coordinator moves the phase no further than the
			// case's: the release, or the new primary's term, is held.
			hold := tc.phase == pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT
			h.hold(hold, !hold)
			first := h.startAt(testSpRev)
			h.awaitStart()
			term := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
			first.update(desiredState{revision: term, handle: testSpName})
			waitFor(t, "the first coordinator's HOLD", func() bool {
				reqs := h.cntlrs[spCnA].syncups()
				return len(reqs) > 0 && reqs[len(reqs)-1].GetRelease() ==
					pb.ReleaseMode_RELEASE_MODE_HOLD
			})
			if !hold {
				waitFor(t, "the phase at RELEASED", func() bool {
					return h.phase() == tc.phase
				})
			}
			time.Sleep(100 * time.Millisecond)
			first.stop()
			if got := h.phase(); got != tc.phase {
				t.Fatalf("the stored phase is %v at the stop, want %v", got,
					tc.phase)
			}
			start := term
			if hold {
				start = h.ops.commitBump()
			}
			h.ops.mu.Lock()
			h.ops.phases = nil
			h.ops.mu.Unlock()
			// The new primary's term served stays held until the next
			// coordinator has sent the old primary its release, so that
			// the phase cannot move past it first; a bump, which every
			// child syncs, then brings it.
			h.hold(false, true)
			before := len(h.cntlrs[spCnA].syncups())
			w := h.startAt(start)
			waitFor(t, "the next coordinator's first request to the old "+
				"primary", func() bool {
				return len(h.cntlrs[spCnA].syncups()) > before
			})
			h.hold(false, false)
			w.update(desiredState{
				revision: h.ops.commitBump(), handle: testSpName,
			})
			h.awaitEnded()
			releases := h.oldReleases(before)
			if releases[0] != pb.ReleaseMode_RELEASE_MODE_HOLD {
				t.Fatalf("the next coordinator first sent release %v, want "+
					"HOLD", releases[0])
			}
			wantOrdered(t, releases)
			wantPhaseMoves(t, h.ops, tc.phase)
			if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
				t.Fatalf("%q records %v, want none", msgSpDemotionUnsynced,
					recs)
			}
		})
	}
}

// TestRestartOnAConvergedPoolSendsNothing pins RW24's relay across a
// restart of the coordinator over a converged pool whose agents already
// hold its revision: the new coordinator's first fan-out runs the fence
// round, so the primary's request relays the confirmation of every leg whose
// side reports one, none fewer; when the primary's round shows every one of
// those legs attached, no SyncupCntlr is sent to any cntlr, and when one of
// them is not attached, the primary is sent its request once, with every
// confirmation.
func TestRestartOnAConvergedPoolSendsNothing(t *testing.T) {
	legs := planLegs(spFixture())
	for _, tc := range []struct {
		name     string
		detached uint64
	}{
		{"every leg attached", 0},
		{"a leg not attached", spLegB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSpHarness(t)
			h.addFixtureAgents()
			// Every agent holds the revision: a side reports the
			// fixture's fence confirmed, the primary the legs of its
			// request attached but the case's.
			var mu sync.Mutex
			rounds := make(map[string]int)
			for _, stub := range h.sides {
				stub.checkReply = func(
					req *pb.CheckSideRequest,
				) *pb.CheckSideReply {
					return &pb.CheckSideReply{
						Revision: req.GetRevision(),
						SideInfo: &pb.SideInfo{Fence: stub.heldFence(
							req.GetSidePointer().GetSideId())},
					}
				}
			}
			attached := &pb.CntlrInfo{
				LegIdToLeg: make(map[uint64]*pb.ResInfo),
			}
			for legId := range legs {
				if legId != tc.detached {
					attached.LegIdToLeg[legId] = resOk("leg")
				}
			}
			for addr, stub := range h.cntlrs {
				primary := addr == spCnA
				stub.checkReply = func(
					req *pb.CheckCntlrRequest,
				) *pb.CheckCntlrReply {
					mu.Lock()
					rounds[addr]++
					mu.Unlock()
					reply := &pb.CheckCntlrReply{Revision: req.GetRevision()}
					if primary {
						reply.CntlrInfo = attached
					}
					return reply
				}
			}
			w := h.start()
			h.reactWith(w, &fakeReactionOps{})
			waitFor(t, "every cntlr child's first round", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(rounds) == len(h.cntlrs)
			})
			time.Sleep(200 * time.Millisecond)
			if n := len(roundsEnded(h.logs, spTerm)); n != 1 {
				t.Fatalf("%d fence rounds of the first fan-out, want 1", n)
			}
			for _, stub := range h.sides {
				if reqs := stub.syncups(); len(reqs) != 0 {
					t.Fatalf("a side was sent a SyncupSide: %v", reqs[0])
				}
			}
			for addr, stub := range h.cntlrs {
				reqs := stub.syncups()
				if addr != spCnA || tc.detached == 0 {
					if len(reqs) != 0 {
						t.Fatalf("cntlr at %s was sent %d SyncupCntlr, "+
							"want none", addr, len(reqs))
					}
					continue
				}
				if len(reqs) != 1 {
					t.Fatalf("the primary was sent %d SyncupCntlr, want "+
						"one", len(reqs))
				}
				relay := reqs[0].GetLegIdToFence()
				for legId := range legs {
					fence, ok := relay[legId]
					if !ok || fence.GetTerm() != spTerm ||
						fence.GetHostNqn() != spHost {
						t.Fatalf("the primary's relay %v lacks leg %d's "+
							"confirmation", relay, legId)
					}
				}
			}
		})
	}
}

// awaitStart waits until every side and cntlr child has synced the
// coordinator's first fan-out, so a later term is a change.
func (h *spHarness) awaitStart() {
	h.t.Helper()
	waitFor(h.t, "the first fan-out synced", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		for _, stub := range h.sides {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})
	time.Sleep(50 * time.Millisecond)
}

// TestCntlrDriverNotesItsAnswers pins the mark RW22's end of a handover
// reads: a round that gets no answer marks the cntlr unanswered, and any
// answer ends the mark — a reply of a round or of a Syncup*, a refusing one
// included, and a starting one within the start hold. A starting answer
// past the hold or after a data plane restart reaches the driver as a
// missed round (HL8), the unreachable this test gives.
func TestCntlrDriverNotesItsAnswers(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	d.health = &fakeHealthWriter{}
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	driver := newCntlrDriver(w, nil, settlePlan(false, false))
	unanswered := func() bool {
		return w.verdicts.snapshot(spFixture()).unanswered[spCntlrPrimary]
	}
	if unanswered() {
		t.Fatalf("a cntlr no round has asked is marked unanswered")
	}
	for _, answer := range []struct {
		name string
		give func()
	}{
		{"a round's reply", func() {
			driver.observe(ctx, &replyState{revision: 7, fromRound: true})
		}},
		{"a refused Syncup*", func() {
			driver.observe(ctx, &replyState{revision: 6,
				code: common.ReplyCodeStaleRevision})
		}},
		{"a starting answer", func() { driver.starting(ctx) }},
	} {
		driver.unreachable(ctx)
		if !unanswered() {
			t.Fatalf("a missed round left the cntlr unmarked")
		}
		answer.give()
		if unanswered() {
			t.Fatalf("%s kept the unanswered mark", answer.name)
		}
	}
}

// unansweredHandover is the reaction fixture in the middle of a planned
// handover whose old primary has stopped answering (RW22): cntlr B, the old
// primary, is a disabled standby at phase, its record unhealthy for
// cntlr_unhealthy, this coordinator's own verdict on it unhealthy and its
// latest round unanswered; cntlr A, the new primary, reports its term served.
func unansweredHandover(t *testing.T, phase pb.ReleasePhase) *reactHarness {
	t.Helper()
	h := newReactHarness(t, reactFixture(t))
	old := h.state.Cntlrs[reactCntlrB]
	old.Disabled = true
	old.ReleasePhase = phase
	old.ErrEpoch = h.ago(uint64(
		model.ResolveEventThreshold(nil).GetCntlrUnhealthy()))
	h.w.verdicts.noteAnswered(reactCntlrB, false)
	h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{
		TermServed: h.state.Cntlrs[reactCntlrA].GetPrimaryRevision(),
	})
	return h
}

// TestHandoverEndsOnAnUnansweredOldPrimary pins RW22's end of a planned
// handover whose old primary does not answer: once the new primary serves
// the pool's term and the old cntlr has been unhealthy for cntlr_unhealthy,
// its latest round unanswered, the pass writes its phase NONE from
// whichever phase it holds, logs `sp handover ended unanswered` at Warn and
// takes no reaction for it; the coordinator's report-driven moves then go
// from NONE.
func TestHandoverEndsOnAnUnansweredOldPrimary(t *testing.T) {
	for _, phase := range []pb.ReleasePhase{
		pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED,
		pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE,
	} {
		t.Run(phase.String(), func(t *testing.T) {
			h := unansweredHandover(t, phase)
			h.pass()
			want := []phaseCall{{reactCntlrB, phase,
				pb.ReleasePhase_RELEASE_PHASE_NONE}}
			if got := h.ops.phaseCalls(); !slices.Equal(got, want) {
				t.Fatalf("phase writes %+v, want %+v", got, want)
			}
			recs := h.logs.withMsg(msgSpHandoverUnanswered)
			term := h.state.Cntlrs[reactCntlrA].GetPrimaryRevision()
			if len(recs) != 1 || recs[0]["level"] != "WARN" ||
				recs[0]["cntlr_id"] != float64(reactCntlrB) ||
				recs[0]["new_cntlr_id"] != float64(reactCntlrA) ||
				recs[0]["from"] != phase.String() ||
				recs[0]["term"] != float64(term) {
				t.Fatalf("%q records %v, want one at Warn naming cntlr %d "+
					"from %v at term %d", msgSpHandoverUnanswered, recs,
					reactCntlrB, phase, term)
			}
			if got, ok := h.w.phaseWritten[reactCntlrB]; !ok ||
				got != pb.ReleasePhase_RELEASE_PHASE_NONE {
				t.Fatalf("the coordinator's written phase is %v (%t), "+
					"want NONE", got, ok)
			}
			h.wantOps()
			h.wantApplied()
		})
	}
}

// TestHandoverKeptWhileItsEndIsNotDue pins what RW22's end of a handover
// waits for: an old primary that answers, though it never releases, one
// unhealthy for less than cntlr_unhealthy, one this coordinator has not
// judged itself (AR10), a new primary that does not report the pool's term
// served, and a pass that AR3 suppresses each keep the phase, and write
// and log nothing.
func TestHandoverKeptWhileItsEndIsNotDue(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(h *reactHarness)
	}{
		{"the old primary answers", func(h *reactHarness) {
			h.w.verdicts.noteAnswered(reactCntlrB, true)
		}},
		{"its epoch is younger than cntlr_unhealthy", func(h *reactHarness) {
			h.state.Cntlrs[reactCntlrB].ErrEpoch++
		}},
		{"no verdict of this coordinator's", func(h *reactHarness) {
			h.judgeStored = false
		}},
		{"the new primary serves no term yet", func(h *reactHarness) {
			h.w.cntlrs[reactCntlrA].driver.lastInfo.TermServed = 0
		}},
		{"the new primary serves an older term", func(h *reactHarness) {
			h.w.cntlrs[reactCntlrA].driver.lastInfo.TermServed--
		}},
		{"reactions suppressed", func(h *reactHarness) {
			h.state.Conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_STORE
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unansweredHandover(t,
				pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT)
			tc.edit(h)
			h.pass()
			if got := h.ops.phaseCalls(); len(got) != 0 {
				t.Fatalf("phase writes %+v, want none", got)
			}
			if recs := h.logs.withMsg(
				msgSpHandoverUnanswered); len(recs) != 0 {
				t.Fatalf("%q records %v, want none",
					msgSpHandoverUnanswered, recs)
			}
		})
	}
}

// TestHandoverEndThatFailsIsTriedAgain pins a failed write of RW22's end of
// a handover: it logs `sp release phase write failed` with its error, logs
// no end, leaves the coordinator's written phase as it was, and the next
// pass writes again.
func TestHandoverEndThatFailsIsTriedAgain(t *testing.T) {
	h := unansweredHandover(t, pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT)
	h.ops.mu.Lock()
	h.ops.phaseErr = errors.New("etcd unavailable")
	h.ops.mu.Unlock()
	h.pass()
	if recs := h.logs.withMsg(msgSpReleasePhaseFailed); len(recs) != 1 ||
		recs[0]["error"] != "etcd unavailable" {
		t.Fatalf("%q records %v, want one with its error",
			msgSpReleasePhaseFailed, recs)
	}
	if recs := h.logs.withMsg(msgSpHandoverUnanswered); len(recs) != 0 {
		t.Fatalf("%q records %v, want none", msgSpHandoverUnanswered, recs)
	}
	if _, ok := h.w.phaseWritten[reactCntlrB]; ok {
		t.Fatalf("a failed write set the coordinator's written phase")
	}
	h.ops.mu.Lock()
	h.ops.phaseErr = nil
	h.ops.mu.Unlock()
	h.pass()
	if got := h.ops.phaseCalls(); len(got) != 2 {
		t.Fatalf("phase writes %+v, want the failed one and another", got)
	}
	if recs := h.logs.withMsg(msgSpHandoverUnanswered); len(recs) != 1 {
		t.Fatalf("%q records %v, want one", msgSpHandoverUnanswered, recs)
	}
}

// TestWrittenPhaseDroppedByAPlanWithNoHandover pins the end of the release
// phase the coordinator last wrote for a cntlr (phaseWritten, RW22): a
// fan-out drops it when the cntlr's plan is absent, shows it the primary,
// shows phase NONE, or shows the written phase, and keeps it when the plan
// shows another phase, one loaded before the write. Each row sets the
// cntlr's plan by hand; two cases run a coordinator through its fan-outs:
// the fan-out of another owner's end of a handover, whose plan shows the
// cntlr with phase NONE, drops the memo, and a handover of the cntlr after
// that drop moves from the record's phase: its three writes, in order,
// each once.
func TestWrittenPhaseDroppedByAPlanWithNoHandover(t *testing.T) {
	captureLogs(t)
	const (
		term     = uint64(80)
		none     = pb.ReleasePhase_RELEASE_PHASE_NONE
		holdSent = pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT
		released = pb.ReleasePhase_RELEASE_PHASE_RELEASED
		flipDue  = pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE
	)
	plan := func(
		cntlrId uint64, primary bool, phase pb.ReleasePhase,
		release pb.ReleaseMode,
	) *cntlrPlan {
		return &cntlrPlan{
			cntlrId: cntlrId, primary: primary, releasePhase: phase,
			req: &pb.SyncupCntlrRequest{
				Revision: testSpRev, Term: term, Release: release,
				Cntlr: &pb.Cntlr{Primary: primary},
			},
		}
	}
	worker := func(ops *fakeSpOps) *spWorker {
		w := spTestWorker(newTestDeps(
			testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
		))
		w.ops = ops
		return w
	}

	for _, tc := range []struct {
		name string
		plan *cntlrPlan
		kept bool
	}{
		{"no plan", nil, false},
		{"the primary", plan(1, true, holdSent,
			pb.ReleaseMode_RELEASE_MODE_NONE), false},
		{"phase NONE", plan(1, false, none,
			pb.ReleaseMode_RELEASE_MODE_NONE), false},
		{"the written phase", plan(1, false, released,
			pb.ReleaseMode_RELEASE_MODE_HOLD), false},
		{"HOLD_SENT, loaded before the write", plan(1, false, holdSent,
			pb.ReleaseMode_RELEASE_MODE_HOLD), true},
		{"FLIP_DUE", plan(1, false, flipDue,
			pb.ReleaseMode_RELEASE_MODE_FLIP), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := worker(&fakeSpOps{})
			if tc.plan != nil {
				w.cntlrs[1] = &cntlrChild{plan: tc.plan}
			}
			w.phaseWritten[1] = released
			w.dropWrittenPhases()
			if got, ok := w.phaseWritten[1]; ok != tc.kept ||
				(ok && got != released) {
				t.Fatalf("the written phase is %v (%t), want kept %t",
					got, ok, tc.kept)
			}
		})
	}

	// endedHandover runs a handover of cntlr 1 on a coordinator of the
	// handover harness to RELEASED, a write that bumps nothing, so the
	// coordinator's written phase is RELEASED while its plan shows
	// HOLD_SENT; the new primary's term served is held, so the handover goes
	// no further. Another owner then ends the handover by
	// model.SetReleasePhase's write, whose bump the harness hands the
	// coordinator, as the revision watch would: that fan-out's plan shows
	// cntlr 1 with phase NONE. It returns once cntlr 1 has been sent the
	// fan-out's request, with no release.
	endedHandover := func(t *testing.T) *handoverHarness {
		t.Helper()
		h := newHandoverHarness(t)
		h.hold(false, true)
		h.startAt(testSpRev)
		h.awaitStart()
		first := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
		h.coordinator().update(
			desiredState{revision: first, handle: testSpName})
		waitFor(t, "the phase at RELEASED", func() bool {
			return h.phase() == released
		})
		_, ended, err := h.ops.setReleasePhase(context.Background(),
			testCid, testShard, testSpId, testSpName, spCntlrPrimary,
			released, none)
		if err != nil || ended == 0 {
			t.Fatalf("another owner's end of the handover: revision %d, %v",
				ended, err)
		}
		h.awaitDemotedAt(spCnA, ended, pb.ReleaseMode_RELEASE_MODE_NONE)
		return h
	}

	// The coordinator, stopped after that fan-out, holds no written phase
	// for cntlr 1.
	t.Run("a fan-out whose plan shows phase NONE", func(t *testing.T) {
		h := endedHandover(t)
		w := h.coordinator()
		w.stop()
		if got, ok := w.phaseWritten[spCntlrPrimary]; ok {
			t.Fatalf("the written phase is %v after the fan-out, want none",
				got)
		}
	})

	// A takeover then elects cntlr 1 again, and a new handover of cntlr 1
	// runs its three writes from the record's HOLD_SENT, in order, each
	// once.
	t.Run("a handover after a fan-out's drop", func(t *testing.T) {
		h := endedHandover(t)
		h.hold(false, false)
		again := h.ops.commitFailover(spCntlrStandby, spCntlrPrimary)
		h.coordinator().update(
			desiredState{revision: again, handle: testSpName})
		h.awaitPromotedFrom(spCnA, again)

		h.ops.mu.Lock()
		h.ops.phases = nil
		h.ops.mu.Unlock()
		next := h.ops.commitHandOver(spCntlrPrimary, spCntlrStandby)
		h.coordinator().update(
			desiredState{revision: next, handle: testSpName})
		waitFor(t, "the new handover's first phase write", func() bool {
			return len(h.ops.phaseCalls()) > 0
		})
		want := phaseCall{spCntlrPrimary, holdSent, released}
		if got := h.ops.phaseCalls()[0]; got != want {
			t.Fatalf("the new handover's first phase write is %+v, want "+
				"%+v", got, want)
		}
		h.awaitEnded()
		wantPhaseMoves(t, h.ops, holdSent)
	})
}

// TestHealthyPrimaryMovesOnlyByAHandover pins the ways the role leaves a
// healthy primary (AR5, AR7): its controller node's disable, a scheduling
// flag, moves nothing, with a candidate or without one; AR7 never replaces
// a healthy cntlr; and the primary's own disable hands the role over by
// model.HandOver, never by a takeover.
func TestHealthyPrimaryMovesOnlyByAHandover(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate bool
	}{
		{"with a candidate", true},
		{"with no candidate", false},
	} {
		t.Run("its node disabled "+tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.state.CnByAddr[reactCnA].Disabled = true
			h.state.Cntlrs[reactCntlrB].Disabled = !tc.candidate
			h.cnCands(reactCnC)
			h.pass()
			h.wantOps()
			h.wantApplied()
		})
	}
	t.Run("its own disable", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.state.Cntlrs[reactCntlrA].Disabled = true
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{
			TermServed: h.state.Cntlrs[reactCntlrA].GetPrimaryRevision(),
		})
		h.reportAt(reactSpRevision)
		h.cnCands(reactCnC)
		h.pass()
		h.wantOps("handover")
	})
}

// TestHandoverRefusedForAnEnabledPrimary pins the worker's side of
// model.HandOver's check of its trigger: a primary an operator enabled again
// between the pass's snapshot and the op's transaction is refused there. The
// pass logs one `reaction skipped` of kind handover with the refusal's
// reason and op at Info, ends with no takeover, applies nothing and leaves
// no handover wait behind; the next pass, on the primary enabled and
// healthy, moves nothing.
func TestHandoverRefusedForAnEnabledPrimary(t *testing.T) {
	const reason = "old cntlr is not disabled"
	h := newReactHarness(t, reactFixture(t))
	h.state.Cntlrs[reactCntlrA].Disabled = true
	term := h.state.Cntlrs[reactCntlrA].GetPrimaryRevision()
	h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
	h.reportAt(reactSpRevision)
	h.cnCands(reactCnC)
	skips := func(kind string, reason string) []map[string]any {
		var recs []map[string]any
		for _, rec := range h.logs.withMsg(msgReactionSkipped) {
			if rec["kind"] == kind && (reason == "" || rec["reason"] == reason) {
				recs = append(recs, rec)
			}
		}
		return recs
	}

	// The premise: a pass that waits for the term served marks the wait.
	h.pass()
	h.wantOps()
	if recs := skips(reactionHandover, reasonTermNotServed); len(recs) != 1 {
		t.Fatalf("%s skips %v, want one", reasonTermNotServed, recs)
	}
	if got := h.w.reactor().handoverOf; got != reactCntlrA {
		t.Fatalf("the handover wait is of cntlr %d, want %d", got,
			reactCntlrA)
	}

	// The term is served, and the op refuses the primary enabled since.
	h.w.cntlrs[reactCntlrA].driver.lastInfo.TermServed = term
	h.rops.mu.Lock()
	h.rops.opErr = &model.ErrPrecondition{Op: "HandOver", Reason: reason}
	h.rops.mu.Unlock()
	h.pass()
	h.wantOps("handover")
	h.wantApplied()
	recs := skips(reactionHandover, reason)
	if len(recs) != 1 || recs[0]["level"] != "INFO" ||
		recs[0]["op"] != "HandOver" ||
		recs[0]["old_cntlr_id"] != float64(reactCntlrA) ||
		recs[0]["new_cntlr_id"] != float64(reactCntlrB) {
		t.Fatalf("%q skips %v, want one at Info by HandOver naming cntlrs "+
			"%d and %d", reason, recs, reactCntlrA, reactCntlrB)
	}
	if got := h.w.reactor().handoverOf; got != 0 {
		t.Fatalf("a refused handover left a wait of cntlr %d", got)
	}
	if recs := skips(reactionFailover, ""); len(recs) != 0 {
		t.Fatalf("failover skips %v, want none", recs)
	}

	// The next snapshot holds the enable: the healthy primary keeps the role.
	h.state.Cntlrs[reactCntlrA].Disabled = false
	h.rops.mu.Lock()
	h.rops.opErr = nil
	h.rops.mu.Unlock()
	handoverSkips := len(skips(reactionHandover, ""))
	h.pass()
	h.wantOps("handover")
	h.wantApplied()
	if got := len(skips(reactionHandover, "")); got != handoverSkips {
		t.Fatalf("the pass on the enabled primary logged %d handover skips",
			got-handoverSkips)
	}
	if recs := skips(reactionFailover, ""); len(recs) != 0 {
		t.Fatalf("failover skips %v, want none", recs)
	}
}

// TestReplacementPassesOverAHandoverUnderWay pins AR7's scan past the old
// primary of a planned handover under way (RW22): enabled again and
// unhealthy for cntlr_unhealthy, but answering, it keeps its record until
// the handover has ended, which model.ReplaceCntlr would refuse too; once
// its phase is NONE it is replaced as any.
func TestReplacementPassesOverAHandoverUnderWay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase pb.ReleasePhase
		want  []string
	}{
		{"under way", pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT, nil},
		{"ended", pb.ReleasePhase_RELEASE_PHASE_NONE,
			[]string{"replace"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			old := h.state.Cntlrs[reactCntlrB]
			old.ReleasePhase = tc.phase
			old.ErrEpoch = h.ago(uint64(
				model.ResolveEventThreshold(nil).GetCntlrUnhealthy()))
			h.cnCands(reactCnC)
			h.pass()
			h.wantOps(tc.want...)
		})
	}
}
