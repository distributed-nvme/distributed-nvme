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
