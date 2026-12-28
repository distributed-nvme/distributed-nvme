package model

import (
	"context"

	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The schedule of a group's scrub (Group.scrub): the sp worker alone writes
// it (dnv-worker.md AR16), on the cluster's interval in days, one group at a
// time per pool, and the primary reads its request and asks the group's
// mirror to compare its legs; mismatches are reported, not repaired.

// The Op name of the schedule's write.
const opUpdateScrubs = "UpdateScrubs"

// ScrubEdit is one change of one group's scrub schedule: the group's stored
// schedule must still be From, the one the caller read, and becomes To. A
// nil From or To is the zero schedule.
type ScrubEdit struct {
	Ref  GrpRef
	From *pb.ScrubSchedule
	To   *pb.ScrubSchedule
}

// UpdateScrubs applies edits in one STM with one SpRev bump, and returns how
// many it applied and the revision its bump wrote, zero when it applied
// none and wrote nothing. Each edit is a compare and set: one whose group no
// longer holds From is skipped, so two owners of the pool (dnv-worker.md
// VW7) never both ask for a scrub or both end one, and so is a ref that is
// stale — a slice or a group that is gone. A new request goes in only while
// no group of the pool carries one, the edits before it applied: one scrub
// at a time per pool, whatever two owners read. It takes no expected
// revision: each edit carries its own precondition. The schedule rides to
// every cntlr in the group's slice, and the primary reads its request, so
// the write raises SpRev.
func UpdateScrubs(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	edits []ScrubEdit,
) (int, uint64, error) {
	applied, revision := 0, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		applied, revision = 0, 0
		conf, err := loadSpConfAnyLevel(s, opUpdateScrubs, cid, spName, spId)
		if err != nil {
			return err
		}
		cache := newSliceCache(s, cid, spId)
		standing := func() bool {
			for _, sliceId := range conf.GetSliceIdList() {
				slice := cache.get(sliceId)
				for _, grps := range [][]*pb.Group{
					slice.GetMetaGrpList(), slice.GetDataGrpList(),
				} {
					for _, grp := range grps {
						if grp.GetScrub().GetRequestEpoch() != 0 {
							return true
						}
					}
				}
			}
			return false
		}
		for _, edit := range edits {
			grp := findGroup(cache.get(edit.Ref.SliceId), edit.Ref.GrpId)
			if grp == nil || !SameScrub(grp.GetScrub(), edit.From) {
				continue
			}
			if edit.From.GetRequestEpoch() == 0 &&
				edit.To.GetRequestEpoch() != 0 && standing() {
				continue
			}
			grp.Scrub = &pb.ScrubSchedule{
				NextEpoch:    edit.To.GetNextEpoch(),
				RequestEpoch: edit.To.GetRequestEpoch(),
				DoneEpoch:    edit.To.GetDoneEpoch(),
				BoundEpoch:   edit.To.GetBoundEpoch(),
			}
			applied++
			cache.touch(edit.Ref.SliceId)
		}
		if applied == 0 {
			return nil
		}
		cache.flush()
		revision, err = bumpSpRevTo(s, opUpdateScrubs, shard, cid, spId)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return applied, revision, nil
}

// SameScrub reports whether two scrub schedules are equal, an absent one
// reading as the zero schedule.
func SameScrub(a, b *pb.ScrubSchedule) bool {
	return a.GetNextEpoch() == b.GetNextEpoch() &&
		a.GetRequestEpoch() == b.GetRequestEpoch() &&
		a.GetDoneEpoch() == b.GetDoneEpoch() &&
		a.GetBoundEpoch() == b.GetBoundEpoch()
}
