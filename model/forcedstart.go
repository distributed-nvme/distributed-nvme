package model

import (
	"context"
	"slices"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The forced start of a group's mirror: the mark an operator writes on a
// group so that its primary starts the mirror, under a new term, from the
// legs the operator names (architecture.md, Repairs). The mark is the
// group's forced_start: the named leg, the further legs, the overrides and
// the revision of the transaction that wrote it, which is also the pool's new
// term, since the same transaction promotes the pool's primary again under
// it. The mark rides to every cntlr in the group's slice, and the primary
// acts on it once, at the term the mark names. ForceStartGroup writes,
// replaces and withdraws it for the gateway's call; ClearForcedStart is the
// sp worker's clear from the primary's report (dnv-worker.md AR13); a
// finish clears a mark that names the leg it takes out of the group, and an
// abort is refused while the mark names the new leg it takes out
// (forcedStartNames).

// The Op names of the forced start's operations.
const (
	opForceStartGroup  = "ForceStartGroup"
	opClearForcedStart = "ClearForcedStart"
)

// ReasonLegNotNamable is the Reason ForceStartGroup carries for a leg the
// mark may not name: one in neither the group's leg_list nor the new leg of
// the group's open repair (CREATED or STARTED) or of its migration that is
// not ABORTED (forcedStartNamable); a leg named twice; or more legs than a
// mirror holds. It is exported for the tests and for the gateway's switch
// on model reasons: the gateway judges the legs from its planning read, and
// meets this only when a write since that read took a leg away.
const ReasonLegNotNamable = "leg not namable"

// ReasonCopyTarget is the Reason ForceStartGroup carries when the mark would
// give the start a new leg of the group's repair or migration, a copy
// target, without the override FORCED_START_OVERRIDE_COPY_TARGET: such a leg
// may hold only the part of the data its fill reached.
const ReasonCopyTarget = "leg is a copy target"

// ReasonNoPrimary is the Reason ForceStartGroup carries for a pool with no
// primary: the start is the primary's, under the term the mark's write
// gives it.
const ReasonNoPrimary = "pool has no primary"

// ReasonPrimaryDisabled is the Reason ForceStartGroup carries for a pool
// whose primary is disabled, the operator's hands-off signal: AR5 fails such
// a primary over at once, to a term past the mark's, at which the mark never
// acts. The operator enables the cntlr again, or lets the failover run,
// before the forced start.
const ReasonPrimaryDisabled = "pool's primary is disabled"

// ForceStartGroup writes the forced-start mark on the group grpId of the
// slice sliceId, giving the start legId and the further legs extraLegIds,
// with the kinds of refusal the operator passes (overrides, as given), and
// returns the revision the mark carries: the SpRev revision its own
// transaction commits, which the same transaction makes the primary's
// primary_revision, the pool's new term. A mark already on the group is
// replaced. With cancel the mark is withdrawn instead and the result is
// zero; a group that carries none is answered as done and written to not at
// all, so a repeated cancel raises no revision. A cancel promotes nothing.
//
// It checks the token first (checkSpRev) and takes a pool that is not being
// deleted (loadSpConfAnyLevel) and a group its slice still holds (loadGrp).
// A write is refused at an sp_level at or above SP_LEVEL_NO_MIRROR, where no
// mirror is built; a cancel runs at every level, since a mark that stands
// acts once the level is lowered. A write needs the pool's primary
// (ReasonNoPrimary), enabled (ReasonPrimaryDisabled), and legs the mark may
// name (ReasonLegNotNamable): each one a leg the start may be given
// (forcedStartNamable), each once, at most common.MaxLegCntPerGrp in all; a
// new leg of the group's repair or migration among them needs
// FORCED_START_OVERRIDE_COPY_TARGET (ReasonCopyTarget). The rest of the
// call's checks, the legs' superblocks and every running mirror of the group
// among them, read the agents' reports, which no transaction sees: the
// gateway's planning read makes them.
//
// The primary is promoted again under the new term in the write: its
// primary_revision becomes the revision, it is marked settling, as a new
// primary is (HL2), and its err_epoch is cleared, as RepromotePrimary clears
// it, so that the new term is judged afresh: an epoch the broken group
// stamped before the start would otherwise let AR5 fail the primary over,
// to a term past the mark's, before its agent acts on the mark. Its agent
// never serves the old term again, so it tears its stack down and starts
// the group's mirror from the legs the mark names.
func ForceStartGroup(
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
	extraLegIds []uint64,
	cancel bool,
	overrides []pb.ForcedStartOverride,
) (uint64, error) {
	revision := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		revision = 0
		if err := checkSpRev(
			s, opForceStartGroup, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opForceStartGroup, cid, spName, spId)
		if err != nil {
			return err
		}
		if !cancel && conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_MIRROR {
			return fail(opForceStartGroup, reasonRepairLevelNoMirror)
		}
		slice, grp, err := loadGrp(
			s, opForceStartGroup, cid, spId, sliceId, grpId)
		if err != nil {
			return err
		}
		sliceKey := SliceKey(cid, spId, sliceId)
		if cancel {
			if grp.GetForcedStart() == nil {
				return nil
			}
			grp.ForcedStart = nil
			s.Put(sliceKey, slice)
			return BumpSpRev(s, opForceStartGroup, shard, cid, spId)
		}
		primaryId, primary := poolPrimary(s, cid, conf)
		if primary == nil {
			return fail(opForceStartGroup, ReasonNoPrimary)
		}
		if primary.GetDisabled() {
			return fail(opForceStartGroup, ReasonPrimaryDisabled)
		}
		legs := append([]uint64{legId}, extraLegIds...)
		if len(legs) > common.MaxLegCntPerGrp {
			return fail(opForceStartGroup, ReasonLegNotNamable)
		}
		copyTarget := false
		for idx, id := range legs {
			if slices.Contains(legs[:idx], id) {
				return fail(opForceStartGroup, ReasonLegNotNamable)
			}
			namable, isNew, err := forcedStartNamable(
				s, opForceStartGroup, cid, conf, grp, id)
			if err != nil {
				return err
			}
			if !namable {
				return fail(opForceStartGroup, ReasonLegNotNamable)
			}
			copyTarget = copyTarget || isNew
		}
		if copyTarget && !slices.Contains(overrides,
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET) {
			return fail(opForceStartGroup, ReasonCopyTarget)
		}
		// STM.Put marshals at the call, so the revision goes into the mark
		// and the term before the records are staged.
		revision, err = bumpSpRevTo(s, opForceStartGroup, shard, cid, spId)
		if err != nil {
			return err
		}
		primary.PrimaryRevision = revision
		primary.Settling = true
		primary.ErrEpoch = 0
		s.Put(CntlrKey(cid, spId, primaryId), primary)
		grp.ForcedStart = &pb.ForcedStart{
			LegId:          legId,
			Revision:       revision,
			OverrideList:   slices.Clone(overrides),
			ExtraLegIdList: slices.Clone(extraLegIds),
		}
		s.Put(sliceKey, slice)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// poolPrimary is the pool's primary cntlr, read inside the caller's STM,
// with its id, or nil when no listed cntlr is the primary.
func poolPrimary(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
) (uint64, *pb.Cntlr) {
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr := &pb.Cntlr{}
		if s.Get(CntlrKey(cid, conf.GetSpId(), cntlrId), cntlr) &&
			cntlr.GetPrimary() {
			return cntlrId, cntlr
		}
	}
	return 0, nil
}

// forcedStartNamable reports whether a forced start of grp may be given the
// leg legId, read inside the caller's STM, and whether that leg is a new
// leg, a copy target: a leg of the group's leg_list, the new leg of the
// group's repair while it is open (CREATED or STARTED, whatever its abort
// flag says), or the new leg of the group's migration while it is not
// ABORTED. A new leg whose record an abort has ended is leaving the group.
func forcedStartNamable(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	grp *pb.Group,
	legId uint64,
) (bool, bool, error) {
	if legIdxIn(grp.GetLegList(), legId) >= 0 {
		return true, false, nil
	}
	if grp.GetRepName() != "" {
		rep, err := loadRepair(s, op, cid, conf, grp.GetRepName())
		if err != nil {
			return false, false, err
		}
		if newLegOf(rep, legId) != nil &&
			rep.GetRepStage() != pb.RepStage_REP_STAGE_ABORTED {
			return true, true, nil
		}
	}
	_, migr, err := grpMigration(s, op, cid, conf, grp)
	if err != nil {
		return false, false, err
	}
	if migr != nil && migr.GetNewLeg().GetLegId() == legId &&
		migr.GetState() != pb.MigrState_MIGR_STATE_ABORTED {
		return true, true, nil
	}
	return false, false, nil
}

// forcedStartNames reports whether grp carries a forced-start mark that
// names legId, as its leg or as one of its further legs. A finish clears
// such a mark for the leg it takes out of the group (dropLegMarks), and an
// abort is refused while such a mark names the new leg it would take out: a
// mark that names a leg the group no longer holds can never be acted on, and
// while the group's mirror does not run no report clears it (dnv-worker.md
// AR13).
func forcedStartNames(grp *pb.Group, legId uint64) bool {
	mark := grp.GetForcedStart()
	return mark != nil && (mark.GetLegId() == legId ||
		slices.Contains(mark.GetExtraLegIdList(), legId))
}

// ForcedStartRef names the mark the sp worker clears (ClearForcedStart): the
// group by its slice and id, and the mark by the leg it named and the
// revision it carried, which prove that the mark is still the one the
// primary's report answered.
type ForcedStartRef struct {
	SliceId  uint64
	GrpId    uint64
	LegId    uint64
	Revision uint64
}

// ClearForcedStart withdraws the forced-start mark ref names once the
// primary's report shows the forced start done: the group's mirror runs,
// forced, at a term at or past the mark's revision (dnv-worker.md AR13). It
// reports whether it wrote and the revision its STM committed, 0 when it
// wrote nothing, and raises SpRev when it writes, so that every cntlr is
// handed the group without the mark.
//
// It takes no expected revision, the worker converging on what etcd holds,
// and a pool at any level that is not being deleted (loadSpConfAnyLevel). A
// ref that is stale is skipped, never refused: a slice or a group that is
// gone, and a mark that is gone or is not the one ref names, replaced or
// withdrawn since.
func ClearForcedStart(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref ForcedStartRef,
) (bool, uint64, error) {
	cleared, revision := false, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		cleared, revision = false, 0
		if _, err := loadSpConfAnyLevel(
			s, opClearForcedStart, cid, spName, spId,
		); err != nil {
			return err
		}
		slice := &pb.Slice{}
		if !s.Get(SliceKey(cid, spId, ref.SliceId), slice) {
			return nil
		}
		grp := findGroup(slice, ref.GrpId)
		if grp == nil {
			return nil
		}
		mark := grp.GetForcedStart()
		if mark == nil || mark.GetLegId() != ref.LegId ||
			mark.GetRevision() != ref.Revision {
			return nil
		}
		grp.ForcedStart = nil
		s.Put(SliceKey(cid, spId, ref.SliceId), slice)
		var err error
		revision, err = bumpSpRevTo(
			s, opClearForcedStart, shard, cid, spId)
		cleared = err == nil
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return cleared, revision, nil
}
