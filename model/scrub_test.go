package model

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestUpdateScrubs: the op applies each edit whose group still holds its
// From, in one STM with one SpRev bump, and returns the count and the
// revision; an edit whose From no longer matches — another owner's write
// came first — is skipped, as is a ref to a group or a slice that is gone,
// and a call that applies nothing writes nothing at all.
func TestUpdateScrubs(t *testing.T) {
	env := newOpsEnv(t)
	meta := GrpRef{SliceId: opsSliceId, GrpId: opsMetaGrpId}
	data := GrpRef{SliceId: opsSliceId, GrpId: opsDataGrpId}
	stamp := &pb.ScrubSchedule{NextEpoch: 1000}
	before := env.spRev()
	applied, revision, err := UpdateScrubs(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, []ScrubEdit{
			{Ref: meta, From: nil, To: stamp},
			{Ref: data, From: nil, To: stamp},
			{Ref: GrpRef{SliceId: opsSliceId, GrpId: 999}, To: stamp},
			{Ref: GrpRef{SliceId: 999, GrpId: opsDataGrpId}, To: stamp},
		})
	if err != nil || applied != 2 || revision != before+1 ||
		env.spRev() != before+1 {
		t.Fatalf("the stamp: applied %d, revision %d, err %v, SpRev %d; "+
			"want 2 at %d", applied, revision, err, env.spRev(), before+1)
	}
	for _, grpId := range []uint64{opsMetaGrpId, opsDataGrpId} {
		if got := findGroup(env.slice(), grpId).GetScrub(); !SameScrub(
			got, stamp) {
			t.Errorf("group %d schedule %v, want %v", grpId, got, stamp)
		}
	}

	// A request from the read schedule applies; a second owner's request
	// from the same read finds the schedule moved and writes nothing.
	request := &pb.ScrubSchedule{NextEpoch: 1000, RequestEpoch: 2000}
	edit := []ScrubEdit{{Ref: data, From: stamp, To: request}}
	applied, _, err = UpdateScrubs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, edit)
	if err != nil || applied != 1 {
		t.Fatalf("the request: applied %d, err %v; want 1", applied, err)
	}
	store := env.storeRev()
	applied, revision, err = UpdateScrubs(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, edit)
	if err != nil || applied != 0 || revision != 0 ||
		env.storeRev() != store {
		t.Fatalf("the second owner's request: applied %d, revision %d, "+
			"err %v; want no write", applied, revision, err)
	}
	if got := findGroup(env.slice(), opsDataGrpId).GetScrub(); !SameScrub(
		got, request) {
		t.Errorf("the data group's schedule %v, want %v", got, request)
	}

	// One scrub at a time per pool: a second owner's request of another
	// group, from a read that saw no request, is skipped while the data
	// group's stands, and goes in once it is ended in the same call.
	second := &pb.ScrubSchedule{NextEpoch: 1000, RequestEpoch: 3000}
	store = env.storeRev()
	applied, _, err = UpdateScrubs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []ScrubEdit{{Ref: meta, From: stamp,
			To: second}})
	if err != nil || applied != 0 || env.storeRev() != store {
		t.Fatalf("a second request: applied %d, err %v; want no write",
			applied, err)
	}
	applied, _, err = UpdateScrubs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []ScrubEdit{
			{Ref: data, From: request, To: &pb.ScrubSchedule{NextEpoch: 5000}},
			{Ref: meta, From: stamp, To: second},
		})
	if err != nil || applied != 2 {
		t.Fatalf("the end and the next request: applied %d, err %v; want 2",
			applied, err)
	}
}

// TestUpdateScrubsKeepsTheDoneTime: the write stores done_epoch, the time
// the sp worker ended a request the primary reported done
// (MirrorInfo.Scrub.done_epoch; dnv-worker.md AR16), and an edit whose
// from-schedule differs from the stored one in done_epoch alone writes
// nothing, so two owners cannot both record an end.
func TestUpdateScrubsKeepsTheDoneTime(t *testing.T) {
	env := newOpsEnv(t)
	data := GrpRef{SliceId: opsSliceId, GrpId: opsDataGrpId}
	request := &pb.ScrubSchedule{NextEpoch: 1000, RequestEpoch: 2000}
	ended := &pb.ScrubSchedule{NextEpoch: 5000, DoneEpoch: 3000}
	for _, edit := range [][]ScrubEdit{
		{{Ref: data, From: nil, To: request}},
		{{Ref: data, From: request, To: ended}},
	} {
		if applied, _, err := UpdateScrubs(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, edit); err != nil || applied != 1 {
			t.Fatalf("edit %v: applied %d, err %v; want 1", edit, applied,
				err)
		}
	}
	got := findGroup(env.slice(), opsDataGrpId).GetScrub()
	if got.GetDoneEpoch() != 3000 || !SameScrub(got, ended) {
		t.Fatalf("the schedule %v, want %v", got, ended)
	}
	stale := &pb.ScrubSchedule{NextEpoch: 5000}
	store := env.storeRev()
	applied, _, err := UpdateScrubs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []ScrubEdit{{Ref: data, From: stale,
			To: &pb.ScrubSchedule{NextEpoch: 5000, RequestEpoch: 6000}}})
	if err != nil || applied != 0 || env.storeRev() != store {
		t.Fatalf("an edit from a schedule without the done time: applied "+
			"%d, err %v; want no write", applied, err)
	}
}

// TestUpdateScrubsKeepsTheBoundTime: an edit's bound_epoch, the time a
// request ended at common.ScrubRequestBound, is written whole, and an edit whose
// From differs from the stored schedule in that field alone is skipped, as
// SameScrub compares it (dnv-worker.md AR16).
func TestUpdateScrubsKeepsTheBoundTime(t *testing.T) {
	env := newOpsEnv(t)
	ref := GrpRef{SliceId: opsSliceId, GrpId: opsDataGrpId}
	bound := &pb.ScrubSchedule{NextEpoch: 5000, BoundEpoch: 3000}
	if n, _, err := UpdateScrubs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []ScrubEdit{{Ref: ref, To: bound}}); err != nil ||
		n != 1 {
		t.Fatalf("UpdateScrubs = %d, %v", n, err)
	}
	got := findGroup(env.slice(), opsDataGrpId).GetScrub()
	if got.GetBoundEpoch() != 3000 || !SameScrub(got, bound) {
		t.Fatalf("schedule %v, want %v", got, bound)
	}
	stale := &pb.ScrubSchedule{NextEpoch: 5000}
	if n, _, err := UpdateScrubs(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []ScrubEdit{{Ref: ref, From: stale,
			To: &pb.ScrubSchedule{NextEpoch: 6000}}}); err != nil || n != 0 {
		t.Fatalf("an edit from a schedule that lacks the bound time = %d, "+
			"%v, want none applied", n, err)
	}
}
