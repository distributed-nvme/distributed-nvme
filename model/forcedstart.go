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
// replaces and withdraws it for the gateway's call, and carries the pool's
// other standing marks to the term it gives; ClearForcedStart is the sp
// worker's clear from the primary's report, which also records the group's
// forced term (dnv-worker.md AR13); a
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
// not ABORTED; the bad leg of the group's STARTED repair; the leg the
// group's WHOLE migration moved (forcedStartNamable); a leg named twice; or
// more legs than a mirror holds. It is exported for the tests and for the
// gateway's switch on model reasons: the gateway judges the legs from its
// planning read, and meets this only when a write since that read took a
// leg away.
const ReasonLegNotNamable = "leg not namable"

// ReasonCarriedMark is the Reason ForceStartGroup carries when the standing
// mark of another group of the pool, which the call carries to its term
// (carryMarks), no longer passes the checks of its legs a write of it makes
// (markLegsReason). It is exported for the tests and for the gateway's
// switch on model reasons: the gateway judges every carried mark from its
// planning read, and meets this only when a write since that read changed
// one.
const ReasonCarriedMark = "a standing mark may not be carried"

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
// whose primary is disabled, the operator's hands-off signal: AR5 moves the
// role off such a primary with no threshold wait, a healthy one by a planned
// handover once its term is served, to a term past the mark's, at which the
// mark never acts. The operator enables the cntlr again, or lets the role
// move, before the forced start.
const ReasonPrimaryDisabled = "pool's primary is disabled"

// ForceStartGroup writes the forced-start mark on the group grpId of the
// slice sliceId, giving the start legId and the further legs extraLegIds,
// with the kinds of refusal the operator passes (overrides, as given), and
// returns the revision the mark carries: the SpRev revision its own
// transaction commits, which the same transaction makes the primary's
// primary_revision, the pool's new term. A mark already on the group is
// replaced. With cancel the mark is withdrawn instead and the result is
// zero; a group that carries none is answered as done and written to not at
// all, so a repeated cancel raises no revision. A cancel promotes nothing
// and carries nothing.
//
// It checks the token first (checkSpRev) and takes a pool that is not being
// deleted (loadSpConfAnyLevel) and a group its slice still holds (loadGrp).
// A write is refused at an sp_level at or above SP_LEVEL_NO_MIRROR, where no
// mirror is built; a cancel runs at every level, since a mark that stands
// acts once the level is lowered. A write needs the pool's primary
// (ReasonNoPrimary), enabled (ReasonPrimaryDisabled), and legs the mark may
// name (markLegsReason): each one a leg the start may be given
// (forcedStartNamable), each once, at most common.MaxLegCntPerGrp in all
// (ReasonLegNotNamable); a new leg of the group's repair or migration among
// them needs FORCED_START_OVERRIDE_COPY_TARGET (ReasonCopyTarget). The rest
// of the call's checks, the legs' superblocks and every running mirror of
// the group among them, read the agents' reports, which no transaction
// sees: the gateway's planning read makes them.
//
// A write also carries every other standing mark of the pool to its term
// (carryMarks), since the primary acts on a mark only at the term it names
// and the write gives the pool a new one: each carried mark's revision
// becomes the write's, and nothing else of it changes. A carried mark must
// pass the checks of its legs a write of it makes, or the whole call is
// refused (ReasonCarriedMark); the gateway's planning read runs each carried
// mark's dry run as well. It returns the ids of the carried groups beside
// the revision.
//
// The primary is promoted again under the new term in the write: its
// primary_revision becomes the revision, its primary_epoch now, from which a
// term it does not serve is bounded (dnv-worker.md HL10), it is marked
// settling, as a new primary is (HL2), and its err_epoch is cleared, as
// RepromotePrimary clears it, so that the new term is judged afresh: an epoch
// the broken group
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
	now uint64,
) (uint64, []uint64, error) {
	revision := uint64(0)
	var carried []uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		revision, carried = 0, nil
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
		reason, err := markLegsReason(s, opForceStartGroup, cid, conf, grp,
			append([]uint64{legId}, extraLegIds...), overrides)
		if err != nil {
			return err
		}
		if reason != "" {
			return fail(opForceStartGroup, reason)
		}
		// STM.Put marshals at the call, so the revision goes into the mark
		// and the term before the records are staged.
		revision, err = bumpSpRevTo(s, opForceStartGroup, shard, cid, spId)
		if err != nil {
			return err
		}
		carried, err = carryMarks(s, cid, conf, sliceId, slice, grpId,
			revision)
		if err != nil {
			return err
		}
		primary.PrimaryRevision = revision
		primary.PrimaryEpoch = now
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
		return 0, nil, err
	}
	return revision, carried, nil
}

// markLegsReason is the check of the legs a mark gives the start, read
// inside the caller's STM: the Reason a write of the mark is refused with,
// "" when the legs pass. At most common.MaxLegCntPerGrp legs, each named
// once and each one the start may be given (forcedStartNamable), else
// ReasonLegNotNamable; a new leg of the group's repair or migration among
// them, a copy target, needs FORCED_START_OVERRIDE_COPY_TARGET, else
// ReasonCopyTarget.
func markLegsReason(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	grp *pb.Group,
	legs []uint64,
	overrides []pb.ForcedStartOverride,
) (string, error) {
	if len(legs) > common.MaxLegCntPerGrp {
		return ReasonLegNotNamable, nil
	}
	copyTarget := false
	for idx, id := range legs {
		if slices.Contains(legs[:idx], id) {
			return ReasonLegNotNamable, nil
		}
		namable, isNew, err := forcedStartNamable(s, op, cid, conf, grp, id)
		if err != nil {
			return "", err
		}
		if !namable {
			return ReasonLegNotNamable, nil
		}
		copyTarget = copyTarget || isNew
	}
	if copyTarget && !slices.Contains(overrides,
		pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET) {
		return ReasonCopyTarget, nil
	}
	return "", nil
}

// carryMarks carries, inside the caller's STM, every standing forced-start
// mark of the pool's groups but grpId's to the term revision: the slices in
// slice_id_list order, each written once when it carries one, slice the
// loaded record of sliceId, which the caller writes itself. Each carried
// mark must still pass the checks of its legs (markLegsReason), else the
// call is refused with ReasonCarriedMark; only its revision changes. It
// returns the carried groups' ids, in the order met. A listed slice whose
// key is missing is refused.
func carryMarks(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
	sliceId uint64,
	slice *pb.Slice,
	grpId uint64,
	revision uint64,
) ([]uint64, error) {
	var carried []uint64
	for _, id := range conf.GetSliceIdList() {
		held := slice
		if id != sliceId {
			held = &pb.Slice{}
			if !s.Get(SliceKey(cid, conf.GetSpId(), id), held) {
				return nil, fail(opForceStartGroup, "slice not found")
			}
		}
		moved := false
		for _, grps := range [][]*pb.Group{
			held.GetMetaGrpList(), held.GetDataGrpList(),
		} {
			for _, grp := range grps {
				mark := grp.GetForcedStart()
				if grp.GetGrpId() == grpId || mark == nil {
					continue
				}
				reason, err := markLegsReason(s, opForceStartGroup, cid,
					conf, grp, append([]uint64{mark.GetLegId()},
						mark.GetExtraLegIdList()...), mark.GetOverrideList())
				if err != nil {
					return nil, err
				}
				if reason != "" {
					return nil, fail(opForceStartGroup, ReasonCarriedMark)
				}
				mark.Revision = revision
				carried = append(carried, grp.GetGrpId())
				moved = true
			}
		}
		if moved && id != sliceId {
			s.Put(SliceKey(cid, conf.GetSpId(), id), held)
		}
	}
	return carried, nil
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
// leg, a copy target: a leg of the group (grpLegNamable), but for two legs
// of its leg_list. The bad leg of the group's STARTED repair: its replace
// may have made the new leg whole and taken the bad leg out of the mirror,
// which the record cannot tell, and the finish frees it. The leg the
// group's WHOLE migration moved: it left the mirror, and the finish frees
// it. A start from either could run on a leg the finish then frees. The
// gateway's planning read makes the same two tests (forceStartLegChecks),
// and a carried mark is held to them too (carryMarks).
func forcedStartNamable(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	grp *pb.Group,
	legId uint64,
) (bool, bool, error) {
	namable, isNew, err := grpLegNamable(s, op, cid, conf, grp, legId)
	if err != nil || !namable || isNew {
		return namable, isNew, err
	}
	if grp.GetRepName() != "" {
		rep, err := loadRepair(s, op, cid, conf, grp.GetRepName())
		if err != nil {
			return false, false, err
		}
		if rep.GetRepStage() == pb.RepStage_REP_STAGE_STARTED &&
			slices.Contains(rep.GetBadLegIdList(), legId) {
			return false, false, nil
		}
	}
	_, migr, err := grpMigration(s, op, cid, conf, grp)
	if err != nil {
		return false, false, err
	}
	if migr.GetState() == pb.MigrState_MIGR_STATE_WHOLE &&
		legOfSide(grp, migr.GetSrcSideId()).GetLegId() == legId {
		return false, false, nil
	}
	return true, false, nil
}

// grpLegNamable reports whether legId is a leg of grp, read inside the
// caller's STM, and whether that leg is a new leg: a leg of the group's
// leg_list, the new leg of the group's repair while it is open (CREATED or
// STARTED, whatever its abort flag says), or the new leg of the group's
// migration while it is not ABORTED. A new leg whose record an abort has
// ended is leaving the group. A confirmation of a leg's wipe takes such a
// leg (ConfirmLegWipe); a forced start takes fewer (forcedStartNamable).
func grpLegNamable(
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

// ForcedStartRef names what the sp worker writes from the primary's report
// of a group's forced start (ClearForcedStart): the group by its slice and
// id; the mark by the leg it named and the revision it carried, which prove
// that the mark is still the one the report answered, a zero Revision for
// no mark; and ActedTerm, the largest term at which the primary reports
// that its node force-started the group's mirror
// (CntlrInfo.grp_id_to_forced_term), zero for none.
type ForcedStartRef struct {
	SliceId   uint64
	GrpId     uint64
	LegId     uint64
	Revision  uint64
	ActedTerm uint64
}

// ClearForcedStart writes what the primary's report of a group's forced
// start proves (dnv-worker.md AR13). It withdraws the forced-start mark ref
// names when the report shows that the primary force-started the group at
// the mark's revision (ref.Revision equal to ref.ActedTerm), and it raises
// the group's forced_term to ref.ActedTerm when that is larger, never
// lowering it: the floor below which the primary refuses an ordinary start
// of the group. It reports whether it withdrew the mark and the revision
// its STM committed, 0 when it wrote nothing, and raises SpRev when it
// writes, so that every cntlr is handed the group as written.
//
// It takes no expected revision, the worker converging on what etcd holds,
// and a pool at any level that is not being deleted (loadSpConfAnyLevel). A
// ref that is stale is skipped, never refused: a slice or a group that is
// gone, and a mark that is gone or is not the one ref names, replaced or
// withdrawn since; the term is raised all the same, since the report proves
// the start whatever became of the mark.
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
		clear := false
		if mark := grp.GetForcedStart(); mark != nil && ref.Revision != 0 &&
			mark.GetLegId() == ref.LegId &&
			mark.GetRevision() == ref.Revision &&
			ref.Revision == ref.ActedTerm {
			grp.ForcedStart = nil
			clear = true
		}
		raise := ref.ActedTerm > grp.GetForcedTerm()
		if raise {
			grp.ForcedTerm = ref.ActedTerm
		}
		if !clear && !raise {
			return nil
		}
		s.Put(SliceKey(cid, spId, ref.SliceId), slice)
		var err error
		revision, err = bumpSpRevTo(
			s, opClearForcedStart, shard, cid, spId)
		cleared = err == nil && clear
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return cleared, revision, nil
}
