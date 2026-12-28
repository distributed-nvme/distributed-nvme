package model

import (
	"context"

	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A person's confirmation of a leg the lineage rule holds (Group.lineage_ok_list):
// after a forced start, a leg whose superblock carries a forced record from
// another lineage is held out of the mirror (CntlrInfo.held_leg_list), and
// the primary wipes it and adds it again only once a person confirms the
// wipe of exactly that forced record (architecture.md, Repairs). The gateway's
// ConfirmLegWipe writes the confirmation after it has read the hold from the
// primary's report; the sp worker drops a confirmation once the leg is back
// in the mirror or is no leg of the group any more, neither a leg of its
// leg_list nor the new leg of its repair or migration while that is not
// aborted (dnv-worker.md AR13); a finish or a cancel that takes the leg out
// of the group drops its confirmations too (dropLegMarks). A stale
// confirmation is harmless: a forced record is unique.

// The Op names of the confirmations' writes.
const (
	opConfirmLegWipe  = "ConfirmLegWipe"
	opClearLineageOks = "ClearLineageOks"
)

// ConfirmLegWipe puts the confirmation {legId, forcedTerm, forcedGeneration}
// on the group grpId of the slice sliceId and returns the revision it
// carries (LineageOk.revision): the SpRev revision its transaction commits.
// A confirmation of the same leg and forced record that the group already
// carries is answered with its revision and written to not at all, so a
// repeated call raises no revision. A group carries one confirmation per
// leg: one of another forced record of the leg replaces the leg's earlier
// one, since a leg's superblock carries one forced record and a
// confirmation of any other is never acted on. The group's list therefore
// holds at most a confirmation per leg of leg_list and one for the new leg
// of its repair or migration.
//
// It checks the token first (checkSpRev) and takes a pool that is not being
// deleted (loadSpConfAnyLevel) and a group its slice still holds (loadGrp).
// The leg must be one a forced start may be given (forcedStartNamable): a
// leg of the group or the new leg of its open repair or migration; and the
// forced record must be one, its term not zero. The confirmation rides to
// every cntlr in the group's slice, so the write raises SpRev.
func ConfirmLegWipe(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	sliceId uint64,
	grpId uint64,
	legId uint64,
	forcedTerm uint64,
	forcedGeneration uint64,
) (uint64, error) {
	revision := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		revision = 0
		if err := checkSpRev(
			s, opConfirmLegWipe, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opConfirmLegWipe, cid, spName, spId)
		if err != nil {
			return err
		}
		slice, grp, err := loadGrp(
			s, opConfirmLegWipe, cid, spId, sliceId, grpId)
		if err != nil {
			return err
		}
		if forcedTerm == 0 {
			return fail(opConfirmLegWipe, "no forced record")
		}
		namable, _, err := forcedStartNamable(
			s, opConfirmLegWipe, cid, conf, grp, legId)
		if err != nil {
			return err
		}
		if !namable {
			return fail(opConfirmLegWipe, "leg not in the group")
		}
		idx := -1
		for i, ok := range grp.GetLineageOkList() {
			if ok.GetLegId() != legId {
				continue
			}
			if ok.GetForcedTerm() == forcedTerm &&
				ok.GetForcedGeneration() == forcedGeneration {
				revision = ok.GetRevision()
				return nil
			}
			idx = i
		}
		// STM.Put marshals at the call, so the revision goes into the
		// confirmation before the slice is staged.
		revision, err = bumpSpRevTo(s, opConfirmLegWipe, shard, cid, spId)
		if err != nil {
			return err
		}
		ok := &pb.LineageOk{
			LegId:            legId,
			ForcedTerm:       forcedTerm,
			ForcedGeneration: forcedGeneration,
			Revision:         revision,
		}
		if idx >= 0 {
			grp.LineageOkList[idx] = ok
		} else {
			grp.LineageOkList = append(grp.LineageOkList, ok)
		}
		s.Put(SliceKey(cid, spId, sliceId), slice)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// LineageOkRef names one confirmation the sp worker drops
// (ClearLineageOks): the group by its slice and id, and the confirmation by
// its leg, its forced record and its revision.
type LineageOkRef struct {
	Grp              GrpRef
	LegId            uint64
	ForcedTerm       uint64
	ForcedGeneration uint64
	Revision         uint64
}

// ClearLineageOks drops every confirmation refs names, in one STM with one
// SpRev bump, and returns how many it dropped and the revision its bump
// wrote, zero when it dropped none: the sp worker's write once a report at
// or past a confirmation's revision shows the leg's slot in the group's
// mirror filling or healthy, or the leg out of the group. A ref that is
// stale is skipped, never refused: a slice, a group or a confirmation that
// is gone. It takes no expected revision and a pool at any level that is not
// being deleted.
func ClearLineageOks(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	refs []LineageOkRef,
) (int, uint64, error) {
	dropped, revision := 0, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		dropped, revision = 0, 0
		if _, err := loadSpConfAnyLevel(
			s, opClearLineageOks, cid, spName, spId,
		); err != nil {
			return err
		}
		cache := newSliceCache(s, cid, spId)
		for _, ref := range refs {
			grp := findGroup(cache.get(ref.Grp.SliceId), ref.Grp.GrpId)
			if grp == nil {
				continue
			}
			kept := make([]*pb.LineageOk, 0, len(grp.GetLineageOkList()))
			for _, ok := range grp.GetLineageOkList() {
				if ok.GetLegId() == ref.LegId &&
					ok.GetForcedTerm() == ref.ForcedTerm &&
					ok.GetForcedGeneration() == ref.ForcedGeneration &&
					ok.GetRevision() == ref.Revision {
					dropped++
					continue
				}
				kept = append(kept, ok)
			}
			if len(kept) == len(grp.GetLineageOkList()) {
				continue
			}
			if len(kept) == 0 {
				kept = nil
			}
			grp.LineageOkList = kept
			cache.touch(ref.Grp.SliceId)
		}
		if cache.flush() == 0 {
			return nil
		}
		var err error
		revision, err = bumpSpRevTo(s, opClearLineageOks, shard, cid, spId)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return dropped, revision, nil
}
