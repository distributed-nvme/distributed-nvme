package worker

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// fenceSides are every side of the fixture pool, which RW24's fence round
// hands the fence at once and waits for.
var fenceSides = []uint64{spSideMeta, spSideSrc, spSideD, spSideB, spSideDst}

// roundsEnded are the `sp fence round ended` records of the rounds of
// term: the coordinator's first fan-out runs a round of the fixture's term
// of its own.
func roundsEnded(logs *logCapture, term uint64) []map[string]any {
	var out []map[string]any
	for _, rec := range logs.withMsg(msgSpFenceRoundEnded) {
		if rec["term"] == float64(term) {
			out = append(out, rec)
		}
	}
	return out
}

// fenceHarness drives the fixture SP whose agents answer every syncup at
// once, the sides confirming the fence their request carries
// (confirmedSideInfo), but for the sides holds names: a side held from a
// revision holds every syncup at that revision or above until that side's
// gate at that revision is released.
type fenceHarness struct {
	*spHarness
	w     *spWorker
	holds map[uint64]uint64
	mu    sync.Mutex
	seq   int64
	gates map[gateKey]chan struct{}
	// sideIn and cntlrIn are each side's and each cntlr's first arrival at
	// each revision past N, by one counter; sideReqs every side request
	// past N, by side.
	sideIn   map[uint64]map[uint64]int64
	cntlrIn  map[uint64]map[uint64]int64
	sideReqs map[uint64][]*pb.SyncupSideRequest
}

// gateKey is one side's gate at one revision.
type gateKey struct {
	sideId   uint64
	revision uint64
}

func newFenceHarness(t *testing.T, holds map[uint64]uint64) *fenceHarness {
	return newFenceHarnessWith(t, holds, nil)
}

// newFenceHarnessWith is newFenceHarness whose fixture prep changes before
// the coordinator's first load.
func newFenceHarnessWith(
	t *testing.T,
	holds map[uint64]uint64,
	prep func(state *model.SpState),
) *fenceHarness {
	h := &fenceHarness{
		spHarness: newSpHarness(t),
		holds:     holds,
		gates:     make(map[gateKey]chan struct{}),
		sideIn:    make(map[uint64]map[uint64]int64),
		cntlrIn:   make(map[uint64]map[uint64]int64),
		sideReqs:  make(map[uint64][]*pb.SyncupSideRequest),
	}
	h.addFixtureAgents()
	if prep != nil {
		state := spFixture()
		prep(state)
		h.ops.setState(state)
	}
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			rev := req.GetRevision()
			sideId := req.GetSidePointer().GetSideId()
			if rev > testSpRev {
				h.note(h.sideIn, sideId, rev)
				h.mu.Lock()
				h.sideReqs[sideId] = append(h.sideReqs[sideId], req)
				h.mu.Unlock()
				if from, ok := h.holds[sideId]; ok && rev >= from {
					<-h.gate(sideId, rev)
				}
			}
			return &pb.SyncupSideReply{Revision: rev,
				SideInfo: confirmedSideInfo(req)}
		}
	}
	for _, stub := range h.cntlrs {
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			rev := req.GetRevision()
			if rev > testSpRev {
				h.note(h.cntlrIn, req.GetCntlrPointer().GetCntlrId(), rev)
			}
			return &pb.SyncupCntlrReply{Revision: rev}
		}
	}
	h.w = h.start()
	// Registered after start, so it runs before the coordinator's stop,
	// which would otherwise wait for a held SyncupSide to time out.
	t.Cleanup(h.releaseAll)
	h.reactWith(h.w, &fakeReactionOps{})
	return h
}

// gate is the gate a held side's syncups at revision wait on.
func (h *fenceHarness) gate(sideId, revision uint64) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := gateKey{sideId, revision}
	g, ok := h.gates[key]
	if !ok {
		g = make(chan struct{})
		h.gates[key] = g
	}
	return g
}

// release lets a held side answer its syncups at revision.
func (h *fenceHarness) release(sideId, revision uint64) {
	g := h.gate(sideId, revision)
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-g:
	default:
		close(g)
	}
}

func (h *fenceHarness) releaseAll() {
	for sideId := range h.holds {
		for rev := testSpRev + 1; rev <= testSpRev+4; rev++ {
			h.release(sideId, rev)
		}
	}
}

// heldD holds leg D's side from revision on.
func heldD(revision uint64) map[uint64]uint64 {
	return map[uint64]uint64{spSideD: revision}
}

func (h *fenceHarness) note(
	byId map[uint64]map[uint64]int64, id, revision uint64,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	if byId[id] == nil {
		byId[id] = make(map[uint64]int64)
	}
	if _, seen := byId[id][revision]; !seen {
		byId[id][revision] = h.seq
	}
}

// sent is the first arrival of id at revision, and whether there is one.
func (h *fenceHarness) sent(
	byId map[uint64]map[uint64]int64, id, revision uint64,
) (int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	at, ok := byId[id][revision]
	return at, ok
}

// awaitRoundSides waits until every side has been sent revision: the round
// hands the fence to every side at once.
func (h *fenceHarness) awaitRoundSides(revision uint64) {
	h.t.Helper()
	waitFor(h.t, "every side sent the fence", func() bool {
		for _, sideId := range fenceSides {
			if _, ok := h.sent(h.sideIn, sideId, revision); !ok {
				return false
			}
		}
		return true
	})
}

// settleNoPromotion waits a little real time and fails when the new
// primary, cntlr 2, has been sent a revision of from or above: an early
// release needs real time to reach it.
func (h *fenceHarness) settleNoPromotion(from uint64, what string) {
	h.t.Helper()
	time.Sleep(200 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	for revision := range h.cntlrIn[spCntlrStandby] {
		if revision >= from {
			h.t.Fatalf("the new primary was sent %d %s", revision, what)
		}
	}
}

// awaitPromotion waits until the new primary, cntlr 2, has been sent
// revision.
func (h *fenceHarness) awaitPromotion(revision uint64) {
	h.t.Helper()
	waitFor(h.t, "the new primary sent the failover", func() bool {
		_, ok := h.sent(h.cntlrIn, spCntlrStandby, revision)
		return ok
	})
}

// promotion is the last request the new primary, cntlr 2, was sent.
func (h *fenceHarness) promotion() *pb.SyncupCntlrRequest {
	h.t.Helper()
	reqs := h.cntlrs[spCnB].syncups()
	if len(reqs) == 0 {
		h.t.Fatalf("the new primary was sent nothing")
	}
	return reqs[len(reqs)-1]
}

// TestFenceRoundHandsEverySideTheFenceAtOnce pins RW24's round: when the
// demotion hold ends, every side is handed the new term's fence, the new
// primary's host NQN of the term, at once, and the new primary is sent the
// failover only once every side has confirmed it; the round ends with one
// record naming the term. The fake clock never moves, so only leg D's
// side's reply ends the round.
func TestFenceRoundHandsEverySideTheFenceAtOnce(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	h.awaitRoundSides(rev)
	want := &pb.Fence{
		Term:    rev,
		HostNqn: names.CntlrHostNqn(testCid, testSpId, spCntlrStandby, rev),
	}
	h.mu.Lock()
	for _, sideId := range fenceSides {
		reqs := h.sideReqs[sideId]
		if got := reqs[0].GetSideConf().GetFence(); !fenceEqual(got, want) {
			h.mu.Unlock()
			t.Fatalf("side %d was sent the fence %v, want %v", sideId, got,
				want)
		}
	}
	h.mu.Unlock()
	h.settleNoPromotion(rev, "before leg D's side confirmed the fence")
	h.release(spSideD, rev)
	h.awaitPromotion(rev)
	recs := roundsEnded(h.logs, rev)
	if len(recs) != 1 || recs[0]["side_cnt"] != float64(0) {
		t.Fatalf("%q records = %v, want one at term %d with every side "+
			"confirmed", msgSpFenceRoundEnded, recs, rev)
	}
}

// TestFenceRoundEndsByItsBound pins RW24's bound: a side that never
// confirms holds the promotion FenceRoundIntervals cntlr_intervals, and no
// longer; the record counts it.
func TestFenceRoundEndsByItsBound(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		_, ok := h.sent(h.cntlrIn, spCntlrPrimary, rev)
		return ok
	})
	h.awaitRoundSides(rev)
	bound := time.Duration(common.FenceRoundIntervals) * h.w.tickPeriod()
	h.clk.advance(bound - time.Millisecond)
	h.settleNoPromotion(rev, "inside the round's bound")
	h.clk.advance(time.Millisecond)
	h.awaitPromotion(rev)
	recs := roundsEnded(h.logs, rev)
	if len(recs) != 1 || recs[0]["side_cnt"] != float64(1) {
		t.Fatalf("%q records = %v, want one counting leg D's side",
			msgSpFenceRoundEnded, recs)
	}
}

// TestFenceRelayedToThePromotion pins the relay of RW24: the promotion the
// round releases carries leg_id_to_fence for every leg whose side reported
// its fence confirmed at the term and host; a side that confirms after the
// promotion went is relayed by a re-send at the same revision.
func TestFenceRelayedToThePromotion(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	rev := h.ops.commitFailover(spCntlrPrimary, spCntlrStandby)
	h.w.update(desiredState{revision: rev, handle: testSpName})
	h.awaitRoundSides(rev)
	bound := time.Duration(common.FenceRoundIntervals) * h.w.tickPeriod()
	h.clk.advance(bound)
	h.awaitPromotion(rev)
	host := names.CntlrHostNqn(testCid, testSpId, spCntlrStandby, rev)
	relayed := func(req *pb.SyncupCntlrRequest) []uint64 {
		var legs []uint64
		for legId, fence := range req.GetLegIdToFence() {
			if fence.GetTerm() == rev && fence.GetHostNqn() == host {
				legs = append(legs, legId)
			}
		}
		slices.Sort(legs)
		return legs
	}
	first := relayed(h.promotion())
	if slices.Contains(first, spLegD) {
		t.Fatalf("leg D relayed before its side confirmed: %v", first)
	}
	if !slices.Contains(first, spLegMeta) || !slices.Contains(first, spLegB) {
		t.Fatalf("relayed %v, want every confirmed leg", first)
	}
	h.release(spSideD, rev)
	waitFor(t, "the re-send that relays leg D", func() bool {
		for _, req := range h.cntlrs[spCnB].syncups() {
			if req.GetRevision() == rev &&
				slices.Contains(relayed(req), spLegD) {
				return true
			}
		}
		return false
	})
	if recs := h.logs.withMsg(msgSpFenceRelayed); len(recs) == 0 {
		t.Fatalf("no %q record", msgSpFenceRelayed)
	}
}

// TestFenceRoundOnATermChangeWithNoDemotion pins RW24 for a term the sides
// were not handed with no demotion, as a re-promotion of the same cntlr
// under a new term gives: the sides are handed the new term's fence at once
// and the primary's request of the new term waits for their confirmations.
func TestFenceRoundOnATermChangeWithNoDemotion(t *testing.T) {
	const bump = testSpRev + 1
	h := newFenceHarness(t, heldD(bump))
	h.awaitStart()
	rev := h.ops.commitRepromote(spCntlrPrimary)
	if rev != bump {
		t.Fatalf("the re-promotion wrote %d, want %d", rev, bump)
	}
	h.w.update(desiredState{revision: rev, handle: testSpName})
	h.awaitRoundSides(rev)
	time.Sleep(200 * time.Millisecond)
	if _, ok := h.sent(h.cntlrIn, spCntlrPrimary, rev); ok {
		t.Fatalf("the primary was sent its new term before leg D's side " +
			"confirmed it")
	}
	h.release(spSideD, rev)
	waitFor(t, "the primary sent its new term", func() bool {
		_, ok := h.sent(h.cntlrIn, spCntlrPrimary, rev)
		return ok
	})
	for _, req := range h.cntlrs[spCnA].syncups() {
		if req.GetRevision() == rev && req.GetTerm() != rev {
			t.Fatalf("the re-promotion's request carries term %d, want %d",
				req.GetTerm(), rev)
		}
	}
}

// TestTermSentToEveryCntlr pins the term of every cntlr request (RW16): the
// pool's primary_revision, to the primary and the standbys alike.
func TestTermSentToEveryCntlr(t *testing.T) {
	captureLogs(t)
	plan := spTestWorker(nil).buildPlan(context.Background(), spFixture(), nil)
	for cntlrId, cp := range plan.cntlrs {
		if cp.req.GetTerm() != spTerm {
			t.Fatalf("cntlr %d's term = %d, want %d", cntlrId,
				cp.req.GetTerm(), spTerm)
		}
	}
}

// TestReactionRepromotesARestartedPrimary pins AR5's new term for the
// primary itself: a primary past its threshold with no candidate, whose
// latest report at or past its term carries a row with
// RES_REASON_DATA_PLANE_RESTARTED, is promoted again under a new term (the
// re-promote op), the record naming the old term and the new one; a report
// older than its term, or one with no such row, leaves AR5's no-candidate
// skip; a primary with a candidate is failed over to it instead.
func TestReactionRepromotesARestartedPrimary(t *testing.T) {
	restarted := func(h *reactHarness, rev uint64) {
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{
			SsIdToSubsystem: map[uint64]*pb.ResInfo{1: {
				ResName: "ss", Status: pb.ResStatus_RES_STATUS_ERROR,
				Reason: pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED,
			}},
		})
		h.w.cntlrs[reactCntlrA].driver.infoRev = rev
	}
	setup := func(t *testing.T, candidate bool) *reactHarness {
		h := newReactHarness(t, reactFixture(t))
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.state.Cntlrs[reactCntlrB].Disabled = !candidate
		return h
	}
	term := reactFixture(t).Cntlrs[reactCntlrA].GetPrimaryRevision()
	t.Run("no candidate, restarted at its term", func(t *testing.T) {
		h := setup(t, false)
		restarted(h, term)
		h.pass()
		calls := h.wantOps("repromote")
		if calls[0].oldId != reactCntlrA {
			t.Fatalf("re-promote %+v, want cntlr %d", calls[0], reactCntlrA)
		}
		recs := h.wantApplied(reactionRepromote)
		if recs[0]["old_term"] != float64(term) || recs[0]["term"] != float64(90) {
			t.Fatalf("record %v, want the old term %d and the new 90", recs[0],
				term)
		}
	})
	t.Run("no candidate, a report older than its term", func(t *testing.T) {
		h := setup(t, false)
		restarted(h, term-1)
		h.pass()
		h.wantOps()
		h.wantSkipped(reactionFailover, reasonNoCandidate)
	})
	t.Run("no candidate, no restart row", func(t *testing.T) {
		h := setup(t, false)
		h.pass()
		h.wantOps()
		h.wantSkipped(reactionFailover, reasonNoCandidate)
	})
	t.Run("a candidate", func(t *testing.T) {
		h := setup(t, true)
		restarted(h, term)
		h.pass()
		h.wantOps("failover")
	})
}

// TestReactionRepromotesAPrimaryThatLostItsLease pins AR5's new term for a
// primary whose lease is lost: a primary past its threshold with no
// candidate, whose latest report at or past its term carries a row with
// RES_REASON_LEASE_LOST — a mirror row whose typed reading runs at the term,
// or the deposed primary's rows, which carry no typed reading, its mirror
// rows alone in a pool with no subsystem, as its agent reports them again
// after a restart — is promoted again under a new term, as a primary whose
// data plane restarted is. A
// mirror row whose typed reading runs at an older term, a mirror whose
// teardown is not done, and a report older than its term leave AR5's
// no-candidate skip; a primary with a candidate is failed over to it.
func TestReactionRepromotesAPrimaryThatLostItsLease(t *testing.T) {
	term := reactFixture(t).Cntlrs[reactCntlrA].GetPrimaryRevision()
	lost := func() *pb.ResInfo {
		return &pb.ResInfo{
			ResName: "mirror", Status: pb.ResStatus_RES_STATUS_ERROR,
			Reason: pb.ResReason_RES_REASON_LEASE_LOST,
		}
	}
	// mirrorLost is a report whose data group's mirror row reads the lease
	// lost, its typed reading at mirrorTerm.
	mirrorLost := func(mirrorTerm uint64) *pb.CntlrInfo {
		return &pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{reactDataGrp: lost()},
			GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{reactDataGrp: {
				State: pb.MirrorState_MIRROR_STATE_FROZEN,
				Term:  mirrorTerm,
				Lease: &pb.MirrorInfo_Lease{},
			}},
		}
	}
	// deposed is the report of a primary whose term is deposed on its node:
	// every group's mirror row and the pool's condition on its subsystem,
	// with no typed reading.
	deposed := &pb.CntlrInfo{
		SsIdToSubsystem: map[uint64]*pb.ResInfo{1: lost()},
		GrpIdToMirror: map[uint64]*pb.ResInfo{
			reactMetaGrp: lost(), reactDataGrp: lost(),
		},
	}
	setup := func(
		t *testing.T, candidate bool, info *pb.CntlrInfo, rev uint64,
	) *reactHarness {
		h := newReactHarness(t, reactFixture(t))
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.state.Cntlrs[reactCntlrB].Disabled = !candidate
		h.setPrimaryInfo(reactCntlrA, info)
		h.w.cntlrs[reactCntlrA].driver.infoRev = rev
		return h
	}
	repromoted := func(t *testing.T, h *reactHarness) {
		t.Helper()
		h.pass()
		calls := h.wantOps("repromote")
		if calls[0].oldId != reactCntlrA {
			t.Fatalf("re-promote %+v, want cntlr %d", calls[0], reactCntlrA)
		}
		recs := h.wantApplied(reactionRepromote)
		if recs[0]["old_term"] != float64(term) || recs[0]["term"] != float64(90) {
			t.Fatalf("record %v, want the old term %d and the new 90", recs[0],
				term)
		}
	}
	t.Run("no candidate, its mirror's lease lost at its term", func(t *testing.T) {
		repromoted(t, setup(t, false, mirrorLost(term), term))
	})
	t.Run("no candidate, deposed at its term", func(t *testing.T) {
		repromoted(t, setup(t, false, deposed, term))
	})
	t.Run("no candidate, deposed with no subsystem", func(t *testing.T) {
		mirrorsOnly := &pb.CntlrInfo{GrpIdToMirror: deposed.GetGrpIdToMirror()}
		repromoted(t, setup(t, false, mirrorsOnly, term))
	})
	t.Run("no candidate, an older term's mirror", func(t *testing.T) {
		h := setup(t, false, mirrorLost(term-1), term)
		h.pass()
		h.wantOps()
		h.wantSkipped(reactionFailover, reasonNoCandidate)
	})
	t.Run("no candidate, a report older than its term", func(t *testing.T) {
		h := setup(t, false, deposed, term-1)
		h.pass()
		h.wantOps()
		h.wantSkipped(reactionFailover, reasonNoCandidate)
	})
	t.Run("a candidate", func(t *testing.T) {
		h := setup(t, true, deposed, term)
		h.pass()
		h.wantOps("failover")
	})
}

// TestReleasePhasesMoveInOrder pins the stored handover phase's moves
// (RW22), which a coordinator that takes the pool's shard resumes from the
// record: HOLD_SENT stays while the old cntlr has not reported its release
// at the pool's term, the new primary's served term notwithstanding; the
// release moves it to RELEASED, and the primary's served term then to
// FLIP_DUE; a report answering the request that carries FLIP with every
// gate of the old cntlr with no base ends it at NONE. No step is skipped,
// as model.SetReleasePhase allows none.
func TestReleasePhasesMoveInOrder(t *testing.T) {
	captureLogs(t)
	ctx := context.Background()
	ops := &fakeSpOps{}
	w := spTestWorker(newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	))
	w.ops = ops
	const term = uint64(80)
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
	old := &cntlrChild{plan: plan(1, false,
		pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
		pb.ReleaseMode_RELEASE_MODE_HOLD)}
	primary := &cntlrChild{plan: plan(2, true,
		pb.ReleasePhase_RELEASE_PHASE_NONE, pb.ReleaseMode_RELEASE_MODE_NONE)}
	w.cntlrs[1], w.cntlrs[2] = old, primary
	want := func(calls ...phaseCall) {
		t.Helper()
		if got := ops.phaseCalls(); !slices.Equal(got, calls) {
			t.Fatalf("phase writes %+v, want %+v", got, calls)
		}
	}

	primary.state.termServed = term
	w.moveReleasePhases(ctx)
	want()

	old.state.released = term
	w.moveReleasePhases(ctx)
	toReleased := phaseCall{1, pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED}
	want(toReleased)
	w.moveReleasePhases(ctx)
	toFlip := phaseCall{1, pb.ReleasePhase_RELEASE_PHASE_RELEASED,
		pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE}
	want(toReleased, toFlip)

	// The plan carries FLIP; a report at its revision with every gate
	// with no base ends the handover.
	old.plan = plan(1, false, pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE,
		pb.ReleaseMode_RELEASE_MODE_FLIP)
	w.moveReleasePhases(ctx)
	want(toReleased, toFlip)
	old.state.noBaseRev = testSpRev
	w.moveReleasePhases(ctx)
	want(toReleased, toFlip, phaseCall{1,
		pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE,
		pb.ReleasePhase_RELEASE_PHASE_NONE})
}
