package model

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The terms of a pool's primaries on the MD6 fixture: the first primary
// serves the creation's revision, a takeover and a planned handover each
// give the new primary the revision of their own transaction, a
// re-promotion gives the same cntlr a new one, and the release phase of a
// planned handover moves step by step on the old cntlr's record.

// setPhase stores one cntlr's release_phase directly, bypassing the ops.
func (e *opsEnv) setPhase(cntlrId uint64, phase pb.ReleasePhase) {
	e.t.Helper()
	cntlr := e.cntlr(cntlrId)
	cntlr.ReleasePhase = phase
	mustPut(e.t, e.cli, CntlrKey(e.cid, opsSpId, cntlrId), cntlr)
}

// TestTheFirstPrimaryServesTheCreationsRevision: no term is 0; the pool's
// SpRev is created at SpFirstRevision, which its first primary serves.
func TestTheFirstPrimaryServesTheCreationsRevision(t *testing.T) {
	if SpFirstRevision == 0 {
		t.Fatal("SpFirstRevision is 0, the none term")
	}
	env := newOpsEnv(t)
	if got := env.cntlr(opsCntlrA).GetPrimaryRevision(); got !=
		env.spRev() || got != SpFirstRevision {
		t.Errorf("the first primary's term %d, the pool's revision %d; "+
			"want both %d", got, env.spRev(), SpFirstRevision)
	}
}

// TestFailoverEndsAHandoverOfTheNewPrimary: a takeover leaves both cntlrs'
// release_phase NONE — the old one's, since a takeover sends no release,
// and the new one's, a standby whose own handover was under way.
func TestFailoverEndsAHandoverOfTheNewPrimary(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, 1000)
	env.setPhase(opsCntlrB, pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE)
	if err := Failover(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsCntlrA, opsCntlrB,
		1000+common.DefaultPrimaryUnhealthy); err != nil {
		t.Fatalf("Failover: %v", err)
	}
	for _, id := range []uint64{opsCntlrA, opsCntlrB} {
		if got := env.cntlr(id).GetReleasePhase(); got !=
			pb.ReleasePhase_RELEASE_PHASE_NONE {
			t.Errorf("cntlr %d's release_phase %v, want NONE", id, got)
		}
	}
}

// TestHandOver: the role of a primary an operator disabled moves to the
// election's candidate with no threshold, the new primary takes the
// transaction's revision as its term and settles, and the old one becomes a
// standby whose release_phase is HOLD_SENT and whose demoted_revision is the
// new term (the term its released report names); SpRev moves once and the
// discovery records drop nothing.
func TestHandOver(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrDisabled(opsCntlrA, true)
	revBefore := env.spRev()
	if err := HandOver(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsCntlrA, opsCntlrB, opsPrimaryEpoch, nil); err != nil {
		t.Fatalf("HandOver: %v", err)
	}
	term := revBefore + 1
	old, fresh := env.cntlr(opsCntlrA), env.cntlr(opsCntlrB)
	if old.GetPrimary() || !fresh.GetPrimary() {
		t.Fatalf("the role did not move: old %v, new %v", old, fresh)
	}
	if old.GetReleasePhase() != pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT ||
		old.GetDemotedRevision() != term || old.GetPrimaryRevision() != 0 {
		t.Errorf("the old cntlr: %v; want HOLD_SENT, demoted at %d", old,
			term)
	}
	if fresh.GetPrimaryRevision() != term || !fresh.GetSettling() ||
		fresh.GetReleasePhase() != pb.ReleasePhase_RELEASE_PHASE_NONE {
		t.Errorf("the new primary: %v; want the term %d, settling", fresh,
			term)
	}
	if got := env.spRev(); got != term {
		t.Errorf("SpRev %d, want %d", got, term)
	}
	if got := ReleaseModeOf(old.GetReleasePhase()); got !=
		pb.ReleaseMode_RELEASE_MODE_HOLD {
		t.Errorf("the old cntlr's request carries %v, want HOLD", got)
	}
}

// TestHandOverPreconditions: every refusal writes nothing. The rows past
// the old cntlr's own disable disable it first, so that each reaches its own
// refusal.
func TestHandOverPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		setup        func(env *opsEnv)
		oldId, newId uint64
		passed       []uint64
		reason       string
	}{
		{"the same cntlr", func(*opsEnv) {}, opsCntlrA, opsCntlrA, nil,
			"old and new cntlr are the same"},
		{"old not primary", func(*opsEnv) {}, opsCntlrB, opsCntlrA, nil,
			"old cntlr is not primary"},
		// The trigger is checked again: a primary an operator enabled again
		// since the worker's pass keeps the role.
		{"old enabled", func(*opsEnv) {}, opsCntlrA, opsCntlrB, nil,
			"old cntlr is not disabled"},
		// An unhealthy primary is taken over, never handed over: its
		// release could not be counted on.
		{"old unhealthy", func(env *opsEnv) {
			env.setCntlrDisabled(opsCntlrA, true)
			env.setCntlrErr(opsCntlrA, 1000)
		}, opsCntlrA, opsCntlrB, nil, "old cntlr is unhealthy"},
		{"new unhealthy", func(env *opsEnv) {
			env.setCntlrDisabled(opsCntlrA, true)
			env.setCntlrErr(opsCntlrB, 1000)
		}, opsCntlrA, opsCntlrB, nil, "new cntlr is unhealthy"},
		{"new passed over", func(env *opsEnv) {
			env.setCntlrDisabled(opsCntlrA, true)
		}, opsCntlrA, opsCntlrB, []uint64{opsCntlrB},
			"new cntlr is not the smallest candidate"},
		{"sp level suppresses reactions", func(env *opsEnv) {
			env.setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
		}, opsCntlrA, opsCntlrB, nil, "sp level suppresses reactions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			tc.setup(env)
			before := env.storeRev()
			err := HandOver(env.ctx, env.cli, env.cid, opsShard, opsSpId,
				opsSpName, tc.oldId, tc.newId, opsPrimaryEpoch, tc.passed)
			env.wantNoWrite(err, opHandOver, tc.reason, before)
		})
	}
}

// TestRepromotePrimary: with no candidate, an unhealthy primary takes a new
// term — the revision of the transaction — and is settling with its
// err_epoch cleared; the old term is never served again.
func TestRepromotePrimary(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, 1000)
	// The standby is unfit, so the pool has no failover candidate.
	env.setCntlrErr(opsCntlrB, 1000)
	oldTerm := env.cntlr(opsCntlrA).GetPrimaryRevision()
	revBefore := env.spRev()
	term, err := RepromotePrimary(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsCntlrA, 1000+common.DefaultPrimaryUnhealthy,
		nil)
	if err != nil {
		t.Fatalf("RepromotePrimary: %v", err)
	}
	cntlr := env.cntlr(opsCntlrA)
	if term != revBefore+1 || term == oldTerm ||
		cntlr.GetPrimaryRevision() != term || !cntlr.GetPrimary() ||
		!cntlr.GetSettling() || cntlr.GetErrEpoch() != 0 {
		t.Errorf("re-promoted: term %d, cntlr %v; want the term %d", term,
			cntlr, revBefore+1)
	}
	if got := env.spRev(); got != term {
		t.Errorf("SpRev %d, want %d", got, term)
	}
	// A healthy standby passed over by the caller is no candidate either.
	env = newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, 1000)
	if _, err := RepromotePrimary(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsCntlrA, 1000+common.DefaultPrimaryUnhealthy,
		[]uint64{opsCntlrB}); err != nil {
		t.Errorf("with the standby passed over: %v", err)
	}
}

// TestRepromotePrimaryPreconditions: every refusal writes nothing.
func TestRepromotePrimaryPreconditions(t *testing.T) {
	now := uint64(1000 + common.DefaultPrimaryUnhealthy)
	for _, tc := range []struct {
		name    string
		setup   func(env *opsEnv)
		cntlrId uint64
		now     uint64
		reason  string
	}{
		{"a candidate exists", func(env *opsEnv) {
			env.setCntlrErr(opsCntlrA, 1000)
		}, opsCntlrA, now, "failover candidate exists"},
		{"healthy", func(env *opsEnv) {
			env.setCntlrErr(opsCntlrB, 1000)
		}, opsCntlrA, now, "old cntlr is healthy and enabled"},
		{"threshold not reached", func(env *opsEnv) {
			env.setCntlrErr(opsCntlrA, 1000)
			env.setCntlrErr(opsCntlrB, 1000)
		}, opsCntlrA, now - 1, "primary_unhealthy not reached"},
		{"not primary", func(env *opsEnv) {
			env.setCntlrErr(opsCntlrB, 1000)
		}, opsCntlrB, now, "cntlr is not primary"},
		{"disabled", func(env *opsEnv) {
			cntlr := env.cntlr(opsCntlrA)
			cntlr.Disabled = true
			mustPut(env.t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA),
				cntlr)
		}, opsCntlrA, now, "cntlr is disabled"},
		{"cntlr not found", func(*opsEnv) {}, 9999, now, "cntlr not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			tc.setup(env)
			before := env.storeRev()
			_, err := RepromotePrimary(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, tc.cntlrId, tc.now, nil)
			env.wantNoWrite(err, opRepromote, tc.reason, before)
		})
	}
}

// TestSetReleasePhase walks a handover's phase on the old cntlr: each step a
// compare and set, a bump only where the request's release changes (HOLD to
// FLIP, FLIP to none), a stale from skipped, a step out of order refused,
// and a primary moved only to NONE.
func TestSetReleasePhase(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrDisabled(opsCntlrA, true)
	if err := HandOver(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsCntlrA, opsCntlrB, opsPrimaryEpoch, nil); err != nil {
		t.Fatalf("HandOver: %v", err)
	}
	set := func(from, to pb.ReleasePhase) (bool, uint64, error) {
		return SetReleasePhase(env.ctx, env.cli, env.cid, opsShard, opsSpId,
			opsSpName, opsCntlrA, from, to)
	}
	const (
		none     = pb.ReleasePhase_RELEASE_PHASE_NONE
		holdSent = pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT
		released = pb.ReleasePhase_RELEASE_PHASE_RELEASED
		flipDue  = pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE
	)
	for _, step := range []struct {
		from, to pb.ReleasePhase
		bump     bool
	}{
		{holdSent, released, false},
		{released, flipDue, true},
		{flipDue, none, true},
	} {
		revBefore := env.spRev()
		wrote, revision, err := set(step.from, step.to)
		if err != nil || !wrote {
			t.Fatalf("%v to %v: %v, %v", step.from, step.to, wrote, err)
		}
		if got := env.cntlr(opsCntlrA).GetReleasePhase(); got != step.to {
			t.Errorf("%v to %v: stored %v", step.from, step.to, got)
		}
		if step.bump != (revision != 0) || (step.bump &&
			(revision != revBefore+1 || env.spRev() != revision)) ||
			(!step.bump && env.spRev() != revBefore) {
			t.Errorf("%v to %v: revision %d, SpRev %d from %d", step.from,
				step.to, revision, env.spRev(), revBefore)
		}
	}
	// A stale from writes nothing.
	before := env.storeRev()
	if wrote, _, err := set(flipDue, none); err != nil || wrote ||
		env.storeRev() != before {
		t.Errorf("a stale from wrote: %v, %v", wrote, err)
	}
	// A step out of order, or none at all, is refused.
	for _, bad := range [][2]pb.ReleasePhase{
		{holdSent, flipDue}, {none, holdSent}, {released, holdSent},
		{none, none},
	} {
		_, _, err := set(bad[0], bad[1])
		wantPrecondition(t, err, opSetReleasePhase)
	}
	// Any phase goes back to NONE, the worker's end of a handover whose old
	// primary does not answer.
	env.setPhase(opsCntlrA, released)
	if wrote, revision, err := set(released, none); err != nil || !wrote ||
		revision == 0 {
		t.Errorf("RELEASED to NONE: %v, %d, %v", wrote, revision, err)
	}
	// The primary takes no phase but NONE.
	env.setPhase(opsCntlrB, holdSent)
	before = env.storeRev()
	_, _, err := SetReleasePhase(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsCntlrB, holdSent, released)
	env.wantNoWrite(err, opSetReleasePhase, "cntlr is primary", before)
}

// TestReleaseModeOf: the release each phase puts in the cntlr's request.
func TestReleaseModeOf(t *testing.T) {
	for phase, want := range map[pb.ReleasePhase]pb.ReleaseMode{
		pb.ReleasePhase_RELEASE_PHASE_NONE:      pb.ReleaseMode_RELEASE_MODE_NONE,
		pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT: pb.ReleaseMode_RELEASE_MODE_HOLD,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED:  pb.ReleaseMode_RELEASE_MODE_HOLD,
		pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE:  pb.ReleaseMode_RELEASE_MODE_FLIP,
	} {
		if got := ReleaseModeOf(phase); got != want {
			t.Errorf("ReleaseModeOf(%v) = %v, want %v", phase, got, want)
		}
	}
}

// TestReplaceCntlrWaitsForTheHandover: a standby whose handover is under way
// is not replaced until its phase is NONE again.
func TestReplaceCntlrWaitsForTheHandover(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrB, 1000)
	env.setPhase(opsCntlrB, pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT)
	before := env.storeRev()
	_, err := ReplaceCntlr(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsCntlrB, env.cnCand(opsCnC), []string{opsCnA}, false,
		1000+common.DefaultCntlrUnhealthy)
	env.wantNoWrite(err, opReplaceCntlr, "old cntlr hands its role over",
		before)
}
