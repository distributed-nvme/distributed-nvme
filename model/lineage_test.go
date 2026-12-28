package model

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A person's confirmation of a held leg's wipe on the MD6 fixture: the
// gateway's write and the sp worker's drop.

// confirmWipe is ConfirmLegWipe on the data group with no expected
// revision.
func (e *opsEnv) confirmWipe(legId, term, gen uint64) (uint64, error) {
	e.t.Helper()
	return ConfirmLegWipe(e.ctx, e.cli, e.cid, opsShard, opsSpId, opsSpName,
		noExpectRev, opsSliceId, opsDataGrpId, legId, term, gen)
}

// TestConfirmLegWipe: the confirmation joins the group with the revision of
// its own transaction, which it returns; a repeat of the same leg and forced
// record writes nothing and returns that revision; another forced record of
// the leg replaces the leg's confirmation (TestConfirmLegWipeKeepsOnePerLeg).
func TestConfirmLegWipe(t *testing.T) {
	env := newOpsEnv(t)
	before := env.spRev()
	revision, err := env.confirmWipe(opsDataLegB, 5, 7)
	if err != nil || revision != before+1 || env.spRev() != revision {
		t.Fatalf("ConfirmLegWipe: %d, %v", revision, err)
	}
	want := &pb.LineageOk{LegId: opsDataLegB, ForcedTerm: 5,
		ForcedGeneration: 7, Revision: revision}
	oks := findGroup(env.slice(), opsDataGrpId).GetLineageOkList()
	if len(oks) != 1 || oks[0].String() != want.String() {
		t.Errorf("confirmations %v, want %v", oks, want)
	}
	store := env.storeRev()
	again, err := env.confirmWipe(opsDataLegB, 5, 7)
	if err != nil || again != revision || env.storeRev() != store {
		t.Errorf("a repeat: %d, %v, or it wrote", again, err)
	}
	// The new leg of an open repair may be confirmed too.
	_, legId := env.createRepair()
	if _, err := env.confirmWipe(legId, 5, 7); err != nil {
		t.Errorf("a repair's new leg: %v", err)
	}
}

// TestConfirmLegWipeKeepsOnePerLeg: a confirmation of another forced record
// of a leg replaces the leg's earlier one, in its place, under the revision
// of its own transaction, and leaves the other legs' confirmations as they
// are; so the group holds at most a confirmation per leg of leg_list and one
// for the new leg of its repair, however many records are confirmed.
func TestConfirmLegWipeKeepsOnePerLeg(t *testing.T) {
	env := newOpsEnv(t)
	first, err := env.confirmWipe(opsDataLegB, 5, 7)
	if err != nil {
		t.Fatalf("ConfirmLegWipe: %v", err)
	}
	other, err := env.confirmWipe(opsDataLegA, 5, 7)
	if err != nil {
		t.Fatalf("ConfirmLegWipe leg A: %v", err)
	}
	before := env.spRev()
	second, err := env.confirmWipe(opsDataLegB, 6, 1)
	if err != nil || second != before+1 || second == first {
		t.Fatalf("a second record of leg B: %d, %v", second, err)
	}
	want := []*pb.LineageOk{
		{LegId: opsDataLegB, ForcedTerm: 6, ForcedGeneration: 1,
			Revision: second},
		{LegId: opsDataLegA, ForcedTerm: 5, ForcedGeneration: 7,
			Revision: other},
	}
	oks := findGroup(env.slice(), opsDataGrpId).GetLineageOkList()
	if len(oks) != len(want) {
		t.Fatalf("confirmations %v, want %v", oks, want)
	}
	for idx := range want {
		if !proto.Equal(oks[idx], want[idx]) {
			t.Errorf("confirmation %d: %v, want %v", idx, oks[idx],
				want[idx])
		}
	}
	// The earlier record is gone: confirming it again is a new write.
	store := env.storeRev()
	if again, err := env.confirmWipe(opsDataLegB, 5, 7); err != nil ||
		again == first || env.storeRev() == store {
		t.Errorf("the replaced record: %d, %v", again, err)
	}
	_, legId := env.createRepair()
	for gen := uint64(1); gen <= 3; gen++ {
		for _, leg := range []uint64{opsDataLegA, opsDataLegB, legId} {
			if _, err := env.confirmWipe(leg, 9, gen); err != nil {
				t.Fatalf("leg %d generation %d: %v", leg, gen, err)
			}
		}
	}
	if got := len(findGroup(env.slice(),
		opsDataGrpId).GetLineageOkList()); got != 3 {
		t.Errorf("%d confirmations for three legs", got)
	}
}

// TestConfirmLegWipePreconditions: every refusal writes nothing.
func TestConfirmLegWipePreconditions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(env *opsEnv)
		legId     uint64
		term      uint64
		expectRev uint64
		reason    string
	}{
		{"no forced record", func(*opsEnv) {}, opsDataLegB, 0, 0,
			"no forced record"},
		{"a leg of another group", func(*opsEnv) {}, opsMetaLegB, 5, 0,
			"leg not in the group"},
		{"stale revision", func(*opsEnv) {}, opsDataLegB, 5, 99,
			ReasonStaleRevision},
		{"sp deleting", func(env *opsEnv) { env.setDeleting() },
			opsDataLegB, 5, 0, "sp deleting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			tc.setup(env)
			before := env.storeRev()
			_, err := ConfirmLegWipe(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, tc.expectRev, opsSliceId, opsDataGrpId,
				tc.legId, tc.term, 7)
			env.wantNoWrite(err, opConfirmLegWipe, tc.reason, before)
		})
	}
}

// TestClearLineageOks: the sp worker drops the confirmations its refs name,
// exactly, in one STM with one SpRev bump; a stale ref is skipped, and a
// call that drops nothing writes nothing.
func TestClearLineageOks(t *testing.T) {
	env := newOpsEnv(t)
	first, _ := env.confirmWipe(opsDataLegB, 5, 7)
	second, _ := env.confirmWipe(opsDataLegA, 5, 7)
	grp := GrpRef{SliceId: opsSliceId, GrpId: opsDataGrpId}
	stale := []LineageOkRef{
		{Grp: grp, LegId: opsDataLegB, ForcedTerm: 5, ForcedGeneration: 7,
			Revision: first + 100},
		{Grp: grp, LegId: opsDataLegB, ForcedTerm: 6, ForcedGeneration: 7,
			Revision: first},
		{Grp: GrpRef{SliceId: opsSliceId, GrpId: 9999}, LegId: opsDataLegB,
			ForcedTerm: 5, ForcedGeneration: 7, Revision: first},
	}
	store := env.storeRev()
	if dropped, revision, err := ClearLineageOks(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, stale); err != nil || dropped != 0 ||
		revision != 0 || env.storeRev() != store {
		t.Fatalf("stale refs: %d, %d, %v", dropped, revision, err)
	}
	before := env.spRev()
	dropped, revision, err := ClearLineageOks(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, append(stale, LineageOkRef{Grp: grp,
			LegId: opsDataLegB, ForcedTerm: 5, ForcedGeneration: 7,
			Revision: first}))
	if err != nil || dropped != 1 || revision != before+1 {
		t.Fatalf("the drop: %d, %d, %v", dropped, revision, err)
	}
	oks := findGroup(env.slice(), opsDataGrpId).GetLineageOkList()
	if len(oks) != 1 || oks[0].GetLegId() != opsDataLegA ||
		oks[0].GetRevision() != second {
		t.Errorf("confirmations left %v, want leg A's", oks)
	}
}
