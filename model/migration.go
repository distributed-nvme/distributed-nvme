package model

import (
	"context"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Migrations: the model operations of a migration, which moves one leg of a
// slice group to another disk node by the mirror's replace, as a repair
// replaces a bad leg (architecture.md, Migrations). A migration is a record
// of its own (MigrationKey) that names the moved leg by its one side
// (src_side_id) and carries the new leg, a full Leg with its one side on the
// destination disk node (new_leg, dst_side_id), until FinishMigration puts
// the new leg in the old leg's place and gives the old side back. The
// primary replaces the old leg with the new one; the sp worker records the
// outcome it reads from the primary's report in the record's state
// (SetMigrationState): WHOLE once the new leg is healthy and the old leg has
// left the mirror, ABORTED once a cancel's flag made the primary drop a new
// leg still filling.
//
// A cancel ends a migration in two steps, as a repair's abort does: on a
// COPYING migration it sets try_to_abort, and the primary fails the new leg
// only while it fills; a new leg the replace already made healthy stays, and
// the migration then ends WHOLE. Only an ABORTED migration's record and new
// side go, by the cancel called on it or by the sp worker's own pass. Reason:
// the record trails the mirror, so a cancel judged from the record alone
// could free the only up-to-date copy.
//
// A third way ends a COPYING migration whose group's mirror does not run,
// where neither WHOLE nor ABORTED can ever be written: the operator's forced
// cancel (ForceCancelMigration), whose proof that the mirror does not run
// the gateway reads from the primary before the write. The sp worker never
// forces. The pool's drain ends a latched pool's migrations in any state
// (DrainSpMigrations).
//
// A group's legs change one at a time: CreateMigration refuses a group with
// a repair or a migration, and CreateRepair a group with a migration
// (grpMigration). The gateway's calls and the sp worker's run these
// operations as their deciding STMs.

// The Op names of the migration operations.
const (
	opCreateMigration          = "CreateMigration"
	opFinishMigration          = "FinishMigration"
	opCancelMigration          = "CancelMigration"
	opForceCancelMigration     = "ForceCancelMigration"
	opSetMigrationState        = "SetMigrationState"
	opSetMigrationLegErrEpoch  = "SetMigrationLegErrEpoch"
	opSetMigrationSideErrEpoch = "SetMigrationSideErrEpoch"
	opFlipMigrationProvisioned = "FlipMigrationProvisioned"
)

// The reasons of the migration operations' refusals that a caller tells
// apart, beside the pool's and the group's own.
const (
	// ReasonMigrationExists is a create under a name the pool lists, or
	// whose key exists; the gateway answers it ALREADY_EXISTS.
	ReasonMigrationExists = "migration exists"
	// ReasonMigrationNotFound is a name the pool does not list; the gateway
	// answers it NOT_FOUND.
	ReasonMigrationNotFound = "migration not found"
	// ReasonMigrationGone is a migration whose record carries another
	// migr_id than the one the caller read: finished or cancelled since, and
	// created again under the name.
	ReasonMigrationGone = "migration gone"
	// ReasonMigrationCeiling is a create in a pool that already holds
	// common.MaxMigrCntPerSp migrations; the gateway answers it
	// RESOURCE_EXHAUSTED.
	ReasonMigrationCeiling = "migration ceiling"
	// ReasonMigrationNotWhole is a finish of a migration that is not WHOLE:
	// the new leg is not yet a healthy member, or the old leg has not yet
	// left the mirror, or the migration was aborted.
	ReasonMigrationNotWhole = "migration not whole"
	// ReasonMigrationWhole is a cancel of a WHOLE migration: the old leg has
	// left the mirror, so only the finish ends it.
	ReasonMigrationWhole = "migration whole"
)

// loadMigration reads the migration named migrName for an op: a name the
// pool's migr_name_list does not hold is ReasonMigrationNotFound, a listed
// name whose key is missing a lost key, and a record whose migr_id is not
// migrId, when migrId is not zero, ReasonMigrationGone.
func loadMigration(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	migrName string,
	migrId uint64,
) (*pb.Migration, error) {
	if !containsName(conf.GetMigrNameList(), migrName) {
		return nil, fail(op, ReasonMigrationNotFound)
	}
	migr := &pb.Migration{}
	if !s.Get(MigrationKey(cid, conf.GetSpId(), migrName), migr) {
		return nil, fail(op, "migration record missing")
	}
	if migrId != 0 && migr.GetMigrId() != migrId {
		return nil, fail(op, ReasonMigrationGone)
	}
	return migr, nil
}

// grpMigration is the name and record of the migration that moves a leg of
// grp, read inside the caller's STM, or "" and nil when none does: the one
// whose src_side_id is the side of a leg of the group. A listed migration
// whose key is missing is refused, since the group it moves cannot be told.
func grpMigration(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	grp *pb.Group,
) (string, *pb.Migration, error) {
	for _, migrName := range conf.GetMigrNameList() {
		migr := &pb.Migration{}
		if !s.Get(MigrationKey(cid, conf.GetSpId(), migrName), migr) {
			return "", nil, fail(op, "migration record missing")
		}
		if legOfSide(grp, migr.GetSrcSideId()) != nil {
			return migrName, migr, nil
		}
	}
	return "", nil, nil
}

// legOfSide is the leg of grp whose side is sideId, or nil.
func legOfSide(grp *pb.Group, sideId uint64) *pb.Leg {
	for _, leg := range grp.GetLegList() {
		for _, side := range leg.GetSideList() {
			if side.GetSideId() == sideId {
				return leg
			}
		}
	}
	return nil
}

// sliceGroupOfSide finds, inside the caller's STM, the slice of the pool
// and the group whose leg has the side sideId: the slice's id, its record,
// the group and the leg, or nil records when no slice holds the side. A
// listed slice whose key is missing is refused.
func sliceGroupOfSide(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	sideId uint64,
) (uint64, *pb.Slice, *pb.Group, *pb.Leg, error) {
	for _, sliceId := range conf.GetSliceIdList() {
		slice := &pb.Slice{}
		if !s.Get(SliceKey(cid, conf.GetSpId(), sliceId), slice) {
			return 0, nil, nil, nil, fail(op, "slice not found")
		}
		for _, grps := range [][]*pb.Group{
			slice.GetMetaGrpList(), slice.GetDataGrpList(),
		} {
			for _, grp := range grps {
				if leg := legOfSide(grp, sideId); leg != nil {
					return sliceId, slice, grp, leg, nil
				}
			}
		}
	}
	return 0, nil, nil, nil, nil
}

// CreateMigration creates the migration migrName of the leg whose one side
// is srcSideId, to a new leg on the disk node newLeg.Dn, and returns the
// migration's migr_id and its new leg's leg id.
//
// The pool must not be being deleted (loadSpConfAnyLevel) and must sit below
// SP_LEVEL_NO_MIRROR, as for an operator's repair: the primary's mirror runs
// the migration's replace, and from SP_LEVEL_NO_MIRROR up no mirror is
// built, so a migration created there would stay COPYING and its cancel
// would never reach ABORTED. The name must be free in the pool, list and key
// both (ReasonMigrationExists), and the pool must hold fewer than
// common.MaxMigrCntPerSp migrations (ReasonMigrationCeiling). The side must
// be the one side of a leg of a slice group, a group with no repair
// (ReasonGrpHasRepair) and no migration (ReasonGrpHasMigration). The new leg
// is placed as a repair's is (placeNewLeg): checked against the plan
// newLeg.GrpDnAddrs, on a disk node the group does not use, with the group's
// ext_cnt, the next free leg_idx of the group and an unprovisioned side; it
// takes three ids through TakeSpIds — the migr_id, its leg id and its side
// id in that order.
//
// It writes the Migration, COPYING with its flag clear, the SpConf with the
// name listed and next_id moved, the disk node's bookkeeping, and bumps
// SpRev: every cntlr's request carries the migration, and the primary
// replaces the old leg with the new one once its side is provisioned.
func CreateMigration(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	migrName string,
	srcSideId uint64,
	newLeg NewLegPick,
	cc *pb.ClusterConf,
) (uint64, uint64, error) {
	var migrId, newLegId uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		migrId, newLegId = 0, 0
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opCreateMigration, err.Error())
		}
		if err := checkSpRev(
			s, opCreateMigration, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opCreateMigration, cid, spName, spId)
		if err != nil {
			return err
		}
		if conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_MIRROR {
			return fail(opCreateMigration, reasonRepairLevelNoMirror)
		}
		key := MigrationKey(cid, spId, migrName)
		if containsName(conf.GetMigrNameList(), migrName) ||
			s.Get(key, &pb.Migration{}) {
			return fail(opCreateMigration, ReasonMigrationExists)
		}
		if len(conf.GetMigrNameList()) >= common.MaxMigrCntPerSp {
			return fail(opCreateMigration, ReasonMigrationCeiling)
		}
		_, _, grp, leg, err := sliceGroupOfSide(
			s, opCreateMigration, cid, conf, srcSideId)
		if err != nil {
			return err
		}
		if grp == nil {
			return fail(opCreateMigration, "side not found")
		}
		if len(leg.GetSideList()) != 1 {
			return fail(opCreateMigration, "leg has no single side")
		}
		if grp.GetRepName() != "" {
			return fail(opCreateMigration, ReasonGrpHasRepair)
		}
		other, _, err := grpMigration(s, opCreateMigration, cid, conf, grp)
		if err != nil {
			return err
		}
		if other != "" {
			return fail(opCreateMigration, ReasonGrpHasMigration)
		}
		placed, firstId, err := placeNewLeg(s, opCreateMigration, cid, conf,
			grp, newLeg.GrpDnAddrs, newLeg.Dn, cc)
		if err != nil {
			return err
		}
		migrId, newLegId = firstId, placed.GetLegId()
		s.Put(key, &pb.Migration{
			MigrId:    migrId,
			SrcSideId: srcSideId,
			DstSideId: placed.GetSideList()[0].GetSideId(),
			NewLeg:    placed,
			State:     pb.MigrState_MIGR_STATE_COPYING,
		})
		conf.MigrNameList = append(conf.MigrNameList, migrName)
		s.Put(SpConfKey(cid, spName), conf)
		return BumpSpRev(s, opCreateMigration, shard, cid, spId)
	})
	if err != nil {
		return 0, 0, err
	}
	return migrId, newLegId, nil
}

// endMigrationIn ends the migration migrName, whose record the caller read
// as migr from conf's pool, in the caller's STM. A finish puts the new leg
// in the old leg's place (replaceLegIn), the old side going back to its
// disk node; a cancel gives the new leg's side back and drops every mark of
// the new leg from the group. Either way the migration's record and its
// name in migr_name_list go, the slice and the SpConf are written, and
// SpRev is bumped; it returns the revision the bump writes. The errors here
// past the caller's checks are the lost invariants of a live migration — a
// slice missing, an old leg no group holds — which the gateway answers
// ABORTED.
func endMigrationIn(
	s etcdutil.STM,
	op string,
	cid uint64,
	shard uint32,
	spName string,
	conf *pb.SpConf,
	migrName string,
	migr *pb.Migration,
	finish bool,
	cc *pb.ClusterConf,
) (uint64, error) {
	spId := conf.GetSpId()
	sliceId, slice, grp, old, err := sliceGroupOfSide(
		s, op, cid, conf, migr.GetSrcSideId())
	if err != nil {
		return 0, err
	}
	if grp == nil {
		return 0, fail(op, "migration's old leg is in no group")
	}
	newLeg := migr.GetNewLeg()
	if finish {
		if err := replaceLegIn(s, op, cid, spId, grp, old.GetLegId(), newLeg,
			cc); err != nil {
			return 0, err
		}
	} else {
		rel := newDnReleaser(s, cid, cc)
		releaseLeg(rel, spId, newLeg, grp.GetExtCnt())
		if err := rel.flush(op); err != nil {
			return 0, err
		}
		dropLegMarks(grp, newLeg.GetLegId())
	}
	s.Put(SliceKey(cid, spId, sliceId), slice)
	s.Del(MigrationKey(cid, spId, migrName))
	conf.MigrNameList = removeName(conf.GetMigrNameList(), migrName)
	s.Put(SpConfKey(cid, spName), conf)
	return bumpSpRevTo(s, op, shard, cid, spId)
}

// FinishMigration finishes the WHOLE migration migrName and returns its
// migr_id: the new leg takes the old leg's place and the old side goes back
// to its disk node (endMigrationIn). A migration in any other state is
// refused (ReasonMigrationNotWhole): the sp worker writes WHOLE only from a
// report of the running mirror holding the new leg healthy and the old leg
// in no slot (SetMigrationState), so a finish never frees a copy the mirror
// still needs. migrId, when not zero, is the migr_id the caller read, and a
// record that carries another is refused (ReasonMigrationGone). cc is the
// cluster's stored conf, gated at the top of the STM, for the bins of the
// capacity keys the release maintains; the token's check follows
// (checkSpRev), and the pool is taken at any level that is not being
// deleted.
func FinishMigration(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	migrName string,
	migrId uint64,
	cc *pb.ClusterConf,
) (uint64, error) {
	done := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		done = 0
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opFinishMigration, err.Error())
		}
		if err := checkSpRev(
			s, opFinishMigration, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opFinishMigration, cid, spName, spId)
		if err != nil {
			return err
		}
		migr, err := loadMigration(
			s, opFinishMigration, cid, conf, migrName, migrId)
		if err != nil {
			return err
		}
		if migr.GetState() != pb.MigrState_MIGR_STATE_WHOLE {
			return fail(opFinishMigration, ReasonMigrationNotWhole)
		}
		if _, err := endMigrationIn(s, opFinishMigration, cid, shard, spName,
			conf, migrName, migr, true, cc); err != nil {
			return err
		}
		done = migr.GetMigrId()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return done, nil
}

// CancelMigration cancels the migration migrName and returns its migr_id and
// whether it deleted the record.
//
// On a COPYING migration it sets try_to_abort and raises SpRev, the first
// step of the two-step cancel: the primary then fails the new leg while it
// fills, and the sp worker moves the record to ABORTED once a report
// answering a request that carries the flag shows the running mirror
// holding the new leg in no slot (SetMigrationState). A flag already set is
// answered as done and written to not at all. A flag not yet set is refused
// while the group's forced-start mark names the new leg
// (reasonMarkNamesNewLeg), as SetRepairAbort refuses it. On an ABORTED
// migration it ends the migration (endMigrationIn): the record and the new
// side go; the gateway's CancelMigration and the sp worker's pass make the
// same write. A WHOLE migration is refused (ReasonMigrationWhole): its old
// leg has left the mirror, and only the finish ends it.
//
// migrId, when not zero, is the migr_id the caller read
// (ReasonMigrationGone). cc is the cluster's stored conf, gated at the top
// of the STM; the token's check follows (checkSpRev), and the pool is taken
// at any level that is not being deleted.
func CancelMigration(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	migrName string,
	migrId uint64,
	cc *pb.ClusterConf,
) (uint64, bool, error) {
	done, deleted := uint64(0), false
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		done, deleted = 0, false
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opCancelMigration, err.Error())
		}
		if err := checkSpRev(
			s, opCancelMigration, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opCancelMigration, cid, spName, spId)
		if err != nil {
			return err
		}
		migr, err := loadMigration(
			s, opCancelMigration, cid, conf, migrName, migrId)
		if err != nil {
			return err
		}
		switch migr.GetState() {
		case pb.MigrState_MIGR_STATE_WHOLE:
			return fail(opCancelMigration, ReasonMigrationWhole)
		case pb.MigrState_MIGR_STATE_ABORTED:
			if _, err := endMigrationIn(s, opCancelMigration, cid, shard,
				spName, conf, migrName, migr, false, cc); err != nil {
				return err
			}
			done, deleted = migr.GetMigrId(), true
			return nil
		}
		done = migr.GetMigrId()
		if migr.GetTryToAbort() {
			return nil
		}
		_, _, grp, _, err := sliceGroupOfSide(
			s, opCancelMigration, cid, conf, migr.GetSrcSideId())
		if err != nil {
			return err
		}
		if forcedStartNames(grp, migr.GetNewLeg().GetLegId()) {
			return fail(opCancelMigration, reasonMarkNamesNewLeg)
		}
		migr.TryToAbort = true
		s.Put(MigrationKey(cid, spId, migrName), migr)
		return BumpSpRev(s, opCancelMigration, shard, cid, spId)
	})
	if err != nil {
		return 0, false, err
	}
	return done, deleted, nil
}

// ForceCancelMigration ends the migration migrName with no word from the
// mirror and returns its migr_id: the operator's forced cancel of a
// migration whose group's mirror does not run, which the gateway proves from
// the primary's report before it calls this (gateway.md, Migrations). It
// ends a COPYING migration, its abort flag set or not, and an ABORTED one,
// as an ABORTED one ends (endMigrationIn): the new leg's side back to its
// disk node, every mark of the new leg dropped from the group, the record
// and its name deleted, SpRev bumped.
//
// A WHOLE migration is refused (ReasonMigrationWhole): its old leg has left
// the mirror and its new leg is a member, which a cancel would free; the
// finish ends it. A COPYING migration whose group's forced-start mark names
// the new leg is refused (reasonMarkNamesNewLeg), as the unforced cancel
// refuses it, since ending it would drop the mark the operator chose to
// start the group from. migrId is the migr_id the caller read
// (ReasonMigrationGone). expectRev holds the write to the revision the
// caller's proof judged (checkSpRev), and the pool is taken at any level
// that is not being deleted. cc is the cluster's stored conf, gated at the
// top of the STM.
func ForceCancelMigration(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	migrName string,
	migrId uint64,
	cc *pb.ClusterConf,
) (uint64, error) {
	done := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		done = 0
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opForceCancelMigration, err.Error())
		}
		if err := checkSpRev(
			s, opForceCancelMigration, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opForceCancelMigration, cid, spName, spId)
		if err != nil {
			return err
		}
		migr, err := loadMigration(
			s, opForceCancelMigration, cid, conf, migrName, migrId)
		if err != nil {
			return err
		}
		switch migr.GetState() {
		case pb.MigrState_MIGR_STATE_WHOLE:
			return fail(opForceCancelMigration, ReasonMigrationWhole)
		case pb.MigrState_MIGR_STATE_COPYING:
			_, _, grp, _, err := sliceGroupOfSide(
				s, opForceCancelMigration, cid, conf, migr.GetSrcSideId())
			if err != nil {
				return err
			}
			if forcedStartNames(grp, migr.GetNewLeg().GetLegId()) {
				return fail(opForceCancelMigration, reasonMarkNamesNewLeg)
			}
		}
		if _, err := endMigrationIn(s, opForceCancelMigration, cid, shard,
			spName, conf, migrName, migr, false, cc); err != nil {
			return err
		}
		done = migr.GetMigrId()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return done, nil
}

// SetMigrationState moves the COPYING migration migrName to state: the sp
// worker's write from the primary's report. WHOLE once the running mirror
// holds the new leg HEALTHY and the old leg in no slot; ABORTED once a
// report answering a request that carries the abort flag shows the running
// mirror holding the new leg in no slot, which needs the stored flag set
// (CancelMigration). migrId is the migr_id the worker read, and a record
// that carries another is refused (ReasonMigrationGone); a migration that
// is not COPYING is refused, so a report moves a migration once. It takes a
// pool at any level that is not being deleted and no expected revision, the
// worker converging on what etcd holds, and bumps SpRev, every cntlr's
// request carrying the record.
func SetMigrationState(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	state pb.MigrState,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, err := loadSpConfAnyLevel(
			s, opSetMigrationState, cid, spName, spId)
		if err != nil {
			return err
		}
		migr, err := loadMigration(
			s, opSetMigrationState, cid, conf, migrName, migrId)
		if err != nil {
			return err
		}
		if migr.GetState() != pb.MigrState_MIGR_STATE_COPYING {
			return fail(opSetMigrationState,
				"migration state is "+migr.GetState().String())
		}
		switch state {
		case pb.MigrState_MIGR_STATE_WHOLE:
		case pb.MigrState_MIGR_STATE_ABORTED:
			if !migr.GetTryToAbort() {
				return fail(opSetMigrationState, "abort flag not set")
			}
		default:
			return fail(opSetMigrationState, "not a state move")
		}
		migr.State = state
		s.Put(MigrationKey(cid, spId, migrName), migr)
		return BumpSpRev(s, opSetMigrationState, shard, cid, spId)
	})
}

// loadMigrationForHealth is the opening of the epoch writes on a
// migration's new leg and side: the pool's check (loadSpConfForHealth), the
// migration named migrName, and its migr_id.
func loadMigrationForHealth(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
) (*pb.Migration, error) {
	conf, err := loadSpConfForHealth(s, op, cid, spName, spId)
	if err != nil {
		return nil, err
	}
	return loadMigration(s, op, cid, conf, migrName, migrId)
}

// SetMigrationLegErrEpoch is SetRepairLegErrEpoch for the new leg of the
// migration migrName, proved by migrId: the primary reports a new leg's
// slot as it reports a group's legs, and its health lives in the migration
// until the finish.
func SetMigrationLegErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	legId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		migr, err := loadMigrationForHealth(s, opSetMigrationLegErrEpoch,
			cid, spId, spName, migrName, migrId)
		if err != nil {
			return err
		}
		leg := migr.GetNewLeg()
		if leg == nil || leg.GetLegId() != legId {
			return fail(opSetMigrationLegErrEpoch, "leg not found")
		}
		value, changed := applyErrEpoch(leg.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		leg.ErrEpoch = value
		s.Put(MigrationKey(cid, spId, migrName), migr)
		return nil
	})
}

// SetMigrationSideErrEpoch is SetRepairSideErrEpoch for the side of the new
// leg of the migration migrName, proved by migrId.
func SetMigrationSideErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	sideId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		migr, err := loadMigrationForHealth(s, opSetMigrationSideErrEpoch,
			cid, spId, spName, migrName, migrId)
		if err != nil {
			return err
		}
		side := sideOfLegs([]*pb.Leg{migr.GetNewLeg()}, sideId)
		if side == nil {
			return fail(opSetMigrationSideErrEpoch, "side not found")
		}
		value, changed := applyErrEpoch(side.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		side.ErrEpoch = value
		s.Put(MigrationKey(cid, spId, migrName), migr)
		return nil
	})
}

// MigrationSideRef names the side of a migration's new leg for
// FlipMigrationProvisioned: the name that keys the migration, the migr_id
// that proves the record is the one observed, and the side pointer the disk
// node reports.
type MigrationSideRef struct {
	MigrName string
	MigrId   uint64
	LegId    uint64
	SideId   uint64
}

// FlipMigrationProvisioned is FlipRepairProvisioned for the side of a
// migration's new leg: it sets provisioned once the disk node reports the
// side ready and bumps SpRev once when it wrote, skipping a stale ref — a
// migration gone or of another migr_id, a leg or a side it does not hold, a
// side already provisioned — never refusing one.
func FlipMigrationProvisioned(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref MigrationSideRef,
) (bool, uint64, error) {
	flipped, revision := false, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		flipped, revision = false, 0
		if _, err := loadSpConfAnyLevel(
			s, opFlipMigrationProvisioned, cid, spName, spId,
		); err != nil {
			return err
		}
		key := MigrationKey(cid, spId, ref.MigrName)
		migr := &pb.Migration{}
		if !s.Get(key, migr) || migr.GetMigrId() != ref.MigrId {
			return nil
		}
		leg := migr.GetNewLeg()
		if leg.GetLegId() != ref.LegId {
			return nil
		}
		side := sideOfLegs([]*pb.Leg{leg}, ref.SideId)
		if side == nil || side.GetProvisioned() {
			return nil
		}
		side.Provisioned = true
		s.Put(key, migr)
		var err error
		revision, err = bumpSpRevTo(
			s, opFlipMigrationProvisioned, shard, cid, spId)
		flipped = err == nil
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return flipped, revision, nil
}
