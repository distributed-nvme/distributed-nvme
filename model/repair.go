package model

import (
	"context"
	"errors"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Repairs: the model operations of a repair of a group's leg, an operator's
// or the sp worker's own (architecture.md, Repairs). The gateway's calls run
// them as their deciding STMs, SetGrpOperatorInCharge, an operator's
// take-over of a group from the sp worker, among them. The sp worker runs
// CreateRepair, FinishRepair, CancelRepair, CancelAndCreateRepair and
// SetRepairAbort on its own repairs only (dnv-worker.md AR8), and the stage
// move, the epoch writes and the provisioned flip on every repair
// (dnv-worker.md MD6).
//
// A repair is a record of its own (RepairKey) that names one bad leg of a
// slice group's leg_list and carries one new leg, a full Leg with its one
// side, on a disk node the group does not use. The primary replaces the bad
// leg with the new leg in the group's mirror: the new leg fills from the
// mirror's healthy legs and, once whole, the bad leg leaves the mirror.
// FinishRepair then puts the new leg in the bad leg's place and gives the
// bad leg's side back to its disk node. A group has at most one repair or
// migration at a time, named by the group's rep_name or by the migration
// whose source side is a side of the group, so the mirror replaces one leg
// at a time; the pool lists its repairs in its SpConf. Every operation
// changes a record, its group's link and the pool's list in one
// transaction, so LoadSp never meets one without the other.
//
// A repair whose name carries common.RepNameReservedPrefix is the sp
// worker's own; any other name is an operator's. Two rules tell them apart:
// the level gate of the create (CreateRepairLevelGate), and the create's
// refusal of the worker's under the group's operator_in_charge flag
// (ReasonGrpOperatorInCharge).
//
// Each operation names the check of the pool it makes. CreateRepair takes a
// pool that is not being deleted below its level gate. The others take a
// pool at any level, so an operator can finish, abort and cancel while the
// mirrors still run and set or clear the flag before lowering a raised
// level, and refuse a pool being deleted, whose drain removes its repairs
// (loadSpConfAnyLevel); the epoch writes refuse only a pool that is gone or
// another one (loadSpConfForHealth).

// The Op names of the repair operations, the exported function names as
// everywhere else in this package.
const (
	opCreateRepair           = "CreateRepair"
	opFinishRepair           = "FinishRepair"
	opCancelRepair           = "CancelRepair"
	opSetRepairAbort         = "SetRepairAbort"
	opSetRepairStage         = "SetRepairStage"
	opSetRepairLegErrEpoch   = "SetRepairLegErrEpoch"
	opSetRepairSideErrEpoch  = "SetRepairSideErrEpoch"
	opFlipRepairProvisioned  = "FlipRepairProvisioned"
	opSetGrpOperatorInCharge = "SetGrpOperatorInCharge"
)

// ReasonRepairExists is the Reason CreateRepair carries when the pool already
// lists a repair of that name, or holds its key. It is exported because the
// gateway answers it ALREADY_EXISTS (gateway.md GW7) and not with the
// FAILED_PRECONDITION every other ErrPrecondition maps to: a create reaches it
// when another create took the name after the gateway's own check.
const ReasonRepairExists = "repair exists"

// ReasonRepairNotFound is the Reason an operation on a named repair carries
// when the pool lists no repair of that name. It is exported because the
// gateway answers it NOT_FOUND, the request naming an object the pool does
// not have (gateway.md GW7); a listed name whose key is missing is a lost
// key, not this.
const ReasonRepairNotFound = "repair not found"

// The level refusals of CreateRepair (CreateRepairLevelGate): a worker's
// repair at a level where reactions stop, and an operator's at a level that
// builds no mirror. The second is also CreateMigration's and
// ForceStartGroup's refusal, both of which need the group's mirror.
const (
	reasonRepairLevelReactions = "sp level suppresses reactions"
	reasonRepairLevelNoMirror  = "sp level builds no mirror"
)

// CreateRepairLevelGate is the lowest sp_level at which CreateRepair refuses
// a repair named repName (architecture.md, Repairs). A name with
// common.RepNameReservedPrefix, the sp worker's repair, is refused from
// SP_LEVEL_NO_STORE up, where reactions stop: its create is a reaction
// (dnv-worker.md AR3). Any other name, an operator's, is refused from
// SP_LEVEL_NO_MIRROR up, where no mirror is built for the new leg to join:
// an operator's own call is no reaction, so an operator who has raised the
// level still repairs a group there.
func CreateRepairLevelGate(repName string) pb.SpLevel {
	if common.HasRepNameReservedPrefix(repName) {
		return pb.SpLevel_SP_LEVEL_NO_STORE
	}
	return pb.SpLevel_SP_LEVEL_NO_MIRROR
}

// checkCreateRepairLevel refuses conf's level when it is at or above
// CreateRepairLevelGate for repName, with the reason of the name's kind.
func checkCreateRepairLevel(conf *pb.SpConf, repName string) error {
	if conf.GetSpLevel() < CreateRepairLevelGate(repName) {
		return nil
	}
	if common.HasRepNameReservedPrefix(repName) {
		return fail(opCreateRepair, reasonRepairLevelReactions)
	}
	return fail(opCreateRepair, reasonRepairLevelNoMirror)
}

// ReasonGrpHasRepair is the Reason CreateRepair and CreateMigration carry
// for a group that already has a repair: a group's legs change one at a
// time (architecture.md, Repairs). A create under the name of the group's
// own repair meets ReasonRepairExists instead, since CreateRepair checks the
// name first. It is exported for the reason ReasonGrowPending is: the sp
// worker's leg repair logs the SAME `reaction skipped reason=` string when
// its pass holds a group that has a repair, an operator's or its own, which
// keeps the worker from creating another for the group until its finish or
// its cancel (dnv-worker.md AR8).
const ReasonGrpHasRepair = "grp_has_repair"

// ReasonGrpHasMigration is ReasonGrpHasRepair for a group one of whose legs
// a migration moves (grpMigration): CreateRepair and CreateMigration refuse
// it, and the worker's pass logs the same string.
const ReasonGrpHasMigration = "grp_has_migration"

// ReasonGrpOperatorInCharge is the Reason CreateRepair carries for a name
// with common.RepNameReservedPrefix, the sp worker's repair, while the
// group's operator_in_charge flag is set: an operator has taken the group
// over from the worker (SetGrpOperatorInCharge; architecture.md, Repairs),
// and an operator's name is never refused for it. The worker's pass holds
// its create under the flag from its snapshot, so the refusal is the second
// lock, for a pass built from a snapshot older than the flag. It is exported
// for the reason ReasonGrpHasRepair is.
const ReasonGrpOperatorInCharge = "grp_operator_in_charge"

// loadGrp reads the slice sliceId inside the caller's STM and finds the
// group grpId in it: the opening of every operation on a group's repair,
// migration, schedule or marks. A slice that is gone, or that no longer
// holds the group, is refused.
func loadGrp(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	sliceId uint64,
	grpId uint64,
) (*pb.Slice, *pb.Group, error) {
	slice := &pb.Slice{}
	if !s.Get(SliceKey(cid, spId, sliceId), slice) {
		return nil, nil, fail(op, "slice not found")
	}
	grp := findGroup(slice, grpId)
	if grp == nil {
		return nil, nil, fail(op, "group not found")
	}
	return slice, grp, nil
}

// loadSpConfAnyLevel is loadSpConfForOp without its sp_level refusal: the
// SP exists, it is the one the caller addressed, and it is not being
// deleted. Every repair operation loads its pool through it, so an operator
// can finish, abort and cancel at the levels where reactions stop, and
// CreateRepair applies its own level gate (CreateRepairLevelGate) after it;
// the sp drain removes a deleting pool's repairs itself (dnv-worker.md, The
// sp drain).
func loadSpConfAnyLevel(
	s etcdutil.STM,
	op string,
	cid uint64,
	spName string,
	spId uint64,
) (*pb.SpConf, error) {
	conf, err := loadSpConfForHealth(s, op, cid, spName, spId)
	if err != nil {
		return nil, err
	}
	if conf.GetDeleting() {
		return nil, fail(op, "sp deleting")
	}
	return conf, nil
}

// loadSpConfForHealth is the check the epoch writes of a repair's and a
// migration's new leg and side make: the SP exists and is the one the
// caller addressed, at every level and while it is deleted too, as the
// other epoch writes read their record whatever its pool's state.
func loadSpConfForHealth(
	s etcdutil.STM,
	op string,
	cid uint64,
	spName string,
	spId uint64,
) (*pb.SpConf, error) {
	conf := &pb.SpConf{}
	if !s.Get(SpConfKey(cid, spName), conf) {
		return nil, fail(op, "sp not found")
	}
	if conf.GetSpId() != spId {
		return nil, fail(op, "sp id changed")
	}
	return conf, nil
}

// loadRepair reads the repair named repName for an op. A name the pool's
// repair_name_list does not hold is ReasonRepairNotFound; a listed name
// whose key is missing is a lost key, which LoadSp reports in Missing and
// which the op refuses rather than guess at.
func loadRepair(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	repName string,
) (*pb.Repair, error) {
	if !containsName(conf.GetRepairNameList(), repName) {
		return nil, fail(op, ReasonRepairNotFound)
	}
	rep := &pb.Repair{}
	if !s.Get(RepairKey(cid, conf.GetSpId(), repName), rep) {
		return nil, fail(op, "repair record missing")
	}
	return rep, nil
}

// stageReason is the refusal of an operation the repair's stage does not
// allow: the stage, by its name.
func stageReason(rep *pb.Repair) string {
	return "repair stage is " + rep.GetRepStage().String()
}

// NewLegPick says where the new leg of a repair or a migration goes: a fresh
// leg on the disk node Dn, which the caller picked by a scan planned against
// GrpDnAddrs: the disk node of every side of the group as the caller's
// snapshot held them, which the scan black-listed and whose locations it
// excluded at its first tier (architecture.md, Per-operation allocation).
type NewLegPick struct {
	Dn         Cand
	GrpDnAddrs []string
}

// CreateRepair creates the repair repName of the group grpId of the slice
// sliceId, for the bad leg badLegId, and returns the repair's rep_id and
// its new leg's leg id.
//
// The pool must not be being deleted (loadSpConfAnyLevel) and must sit below
// the name's level gate (CreateRepairLevelGate). The name must be free in
// the pool, list and key both (ReasonRepairExists). A name with the
// reserved prefix is refused while the group's operator_in_charge flag is
// set (ReasonGrpOperatorInCharge), ahead of the group's repair, since the
// flag is the lasting cause of the two. The group must hold no repair
// (ReasonGrpHasRepair) and no migration (ReasonGrpHasMigration). The bad leg
// must be in the group's leg_list, with exactly one side, and its err_epoch
// set: a healthy leg is moved with a migration, not repaired.
//
// The new leg is placed as placeNewLeg places it: on the disk node
// newLeg.Dn, checked against the plan, with the group's ext_cnt, the next
// free leg_idx of the group and an unprovisioned side; it takes three ids
// through TakeSpIds — the rep_id, its leg id and its side id in that order.
//
// It writes the Repair, CREATED with its flag clear, the slice with the
// group's rep_name set, the SpConf with the name listed and next_id moved,
// the disk node's bookkeeping, and bumps SpRev.
func CreateRepair(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	repName string,
	sliceId uint64,
	grpId uint64,
	badLegId uint64,
	newLeg NewLegPick,
	cc *pb.ClusterConf,
) (uint64, uint64, error) {
	var repId, newLegId uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		var err error
		repId, newLegId, err = createRepairIn(s, cid, shard, spId, spName,
			expectRev, repName, sliceId, grpId, badLegId, newLeg, cc)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return repId, newLegId, nil
}

// createRepairIn is CreateRepair's transaction body, run in the caller's
// STM: the joined cancel and create of CancelAndCreateRepair runs it after
// cancelRepairIn in one transaction.
func createRepairIn(
	s etcdutil.STM,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	repName string,
	sliceId uint64,
	grpId uint64,
	badLegId uint64,
	newLeg NewLegPick,
	cc *pb.ClusterConf,
) (repId uint64, newLegId uint64, retErr error) {
	reserved := common.HasRepNameReservedPrefix(repName)
	err := func() error {
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opCreateRepair, err.Error())
		}
		if err := checkSpRev(
			s, opCreateRepair, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(s, opCreateRepair, cid, spName, spId)
		if err != nil {
			return err
		}
		if err := checkCreateRepairLevel(conf, repName); err != nil {
			return err
		}
		repKey := RepairKey(cid, spId, repName)
		if containsName(conf.GetRepairNameList(), repName) ||
			s.Get(repKey, &pb.Repair{}) {
			return fail(opCreateRepair, ReasonRepairExists)
		}
		slice, grp, err := loadGrp(
			s, opCreateRepair, cid, spId, sliceId, grpId)
		if err != nil {
			return err
		}
		if reserved && grp.GetOperatorInCharge() {
			return fail(opCreateRepair, ReasonGrpOperatorInCharge)
		}
		if grp.GetRepName() != "" {
			return fail(opCreateRepair, ReasonGrpHasRepair)
		}
		migrName, _, err := grpMigration(s, opCreateRepair, cid, conf, grp)
		if err != nil {
			return err
		}
		if migrName != "" {
			return fail(opCreateRepair, ReasonGrpHasMigration)
		}
		badIdx := legIdxIn(grp.GetLegList(), badLegId)
		if badIdx < 0 {
			return fail(opCreateRepair, "bad leg not found")
		}
		bad := grp.GetLegList()[badIdx]
		if len(bad.GetSideList()) != 1 {
			return fail(opCreateRepair, "bad leg has no single side")
		}
		if bad.GetErrEpoch() == 0 {
			return fail(opCreateRepair, "bad leg is healthy: use a migration")
		}
		leg, firstId, err := placeNewLeg(s, opCreateRepair, cid, conf, grp,
			newLeg.GrpDnAddrs, newLeg.Dn, cc)
		if err != nil {
			return err
		}
		repId, newLegId = firstId, leg.GetLegId()
		s.Put(repKey, &pb.Repair{
			RepId:        repId,
			GrpId:        grpId,
			RepStage:     pb.RepStage_REP_STAGE_CREATED,
			NewLegList:   []*pb.Leg{leg},
			BadLegIdList: []uint64{badLegId},
			SliceId:      sliceId,
		})
		grp.RepName = repName
		s.Put(SliceKey(cid, spId, sliceId), slice)
		conf.RepairNameList = append(conf.RepairNameList, repName)
		s.Put(SpConfKey(cid, spName), conf)
		return BumpSpRev(s, opCreateRepair, shard, cid, spId)
	}()
	if err != nil {
		return 0, 0, err
	}
	return repId, newLegId, nil
}

// placeNewLeg places the new leg of a repair or a migration of grp on the
// disk node dn, in the caller's STM, and returns it with the first of the
// three ids it takes through TakeSpIds: the record's own id, then the leg
// id and the side id.
//
// The plan is checked before the pick: a disk node of the group outside
// grpDnAddrs joined the group after the caller's snapshot, so the pick may
// sit in its failure domain or be that very node, and the op fails with
// ReasonCandidateChanged: the caller plans again from a snapshot that holds
// it. Only a gain is checked: a node that left the group frees room the scan
// did not count on. That check runs ahead of the address-based refusal of a
// disk node that already holds a side of the group (grpHostsAddr), so the
// refusal fires only for a pick inside the caller's own plan, a node its
// scan black-listed, and stays a hard error for a caller that hands one.
// Neither check is the failure-domain rule, which the scan's second tier
// relaxes when the cluster has no other domain to offer. The pick itself is
// re-validated with checkDnPick's vanishedIsChanged: a disk node deleted,
// disabled or short of extents since the scan answers
// ReasonCandidateChanged, as a moved capacity key does. The leg takes the
// group's ext_cnt from its disk node, which gets its pointer, the next free
// leg_idx of the group, and one unprovisioned side carrying its disk node's
// dn_id and listener.
func placeNewLeg(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	grp *pb.Group,
	grpDnAddrs []string,
	dn Cand,
	cc *pb.ClusterConf,
) (*pb.Leg, uint64, error) {
	planned := make(map[string]struct{}, len(grpDnAddrs))
	for _, addrPort := range grpDnAddrs {
		planned[addrPort] = struct{}{}
	}
	if grpGainedDn(grp, nil, planned) {
		return nil, 0, fail(op, ReasonCandidateChanged)
	}
	if grpHostsAddr(grp, nil, dn.AddrPort) {
		return nil, 0, fail(op, "dn already in the group")
	}
	extCnt := grp.GetExtCnt()
	if extCnt == 0 {
		return nil, 0, fail(op, "group is empty")
	}
	dnConf, err := checkDnPick(s, op, cid, cc, dn, extCnt, true)
	if err != nil {
		return nil, 0, err
	}
	firstId, err := TakeSpIds(conf, op, 3)
	if err != nil {
		return nil, 0, err
	}
	legId, sideId := firstId+1, firstId+2
	leg := &pb.Leg{
		LegId:    legId,
		LegIdx:   nextLegIdx(grp),
		SideList: []*pb.Side{newSide(sideId, dn.AddrPort, dnConf)},
	}
	ptr := &pb.SidePointer{SpId: conf.GetSpId(), LegId: legId, SideId: sideId}
	if err := chargeDn(
		s, op, cid, cc, dn.AddrPort, dnConf, ptr, extCnt); err != nil {
		return nil, 0, err
	}
	return leg, firstId, nil
}

// SetGrpOperatorInCharge sets the operator_in_charge flag of the group grpId
// of the slice sliceId to on: the body of the gateway's
// UpdateGroupOperatorInCharge, an operator's take-over of the group from the
// sp worker (architecture.md, Repairs). While the flag is set the worker
// creates no repair of the group and CreateRepair refuses a name with the
// reserved prefix (ReasonGrpOperatorInCharge); the worker still drives a
// repair of its own that exists. The flag's other effects are the worker's:
// no scrub asked of the group and no grow taken back; and WithdrawGrow's own
// refusal of the operator's take-back.
//
// It checks the token first (checkSpRev) and takes a pool at any level that
// is not being deleted (loadSpConfAnyLevel): an operator sets the flag at a
// level where reactions stop before lowering it, which leaves the worker no
// pass to create its repair in. A group whose flag already equals on is
// answered as done and written to not at all. A write raises SpRev, as every
// write of a slice does, so a caller's token is then stale, as after any
// write that raises SpRev.
func SetGrpOperatorInCharge(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	sliceId uint64,
	grpId uint64,
	on bool,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		if err := checkSpRev(
			s, opSetGrpOperatorInCharge, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		if _, err := loadSpConfAnyLevel(
			s, opSetGrpOperatorInCharge, cid, spName, spId); err != nil {
			return err
		}
		slice, grp, err := loadGrp(
			s, opSetGrpOperatorInCharge, cid, spId, sliceId, grpId)
		if err != nil {
			return err
		}
		if grp.GetOperatorInCharge() == on {
			return nil
		}
		grp.OperatorInCharge = on
		s.Put(SliceKey(cid, spId, sliceId), slice)
		return BumpSpRev(s, opSetGrpOperatorInCharge, shard, cid, spId)
	})
}

// FinishRepair finishes the STARTED repair repName and returns its rep_id.
//
// It takes a pool at any level that is not being deleted
// (loadSpConfAnyLevel), and a repair whose group its slice still holds and
// names it. The stored repair's rep_id must be repId, the one its caller
// read, or the finish is refused with "repair id changed", ahead of the
// stage: the caller's proof is of that record, and a repair cancelled and
// made again under the name since is another. The repair must have exactly
// one bad leg, in the group's leg_list with one side, and one new leg. Any
// stage but STARTED is refused with the stage. The caller has read the
// replace whole from the primary's latest report
// (CntlrInfo.RepairInfo.whole: the new leg healthy and the bad leg gone
// from the mirror), keyed by repId, in a report at or past the pool's
// revision, which no transaction sees: the gateway and the sp worker finish
// only then.
//
// The new leg takes the bad leg's position in leg_list and its leg_idx, and
// keeps its leg id, its side, its uuid and its err_epoch. The bad leg's side
// goes back to its disk node, the group's ext_cnt and the pointer, through
// the DN ledger the drains use, with the node's capacity key and DnRev. The
// Repair key and its list entry go, the group's rep_name is cleared, and
// SpRev is bumped. A forced-start mark of the group that names the bad leg
// goes too, since the leg leaves the group (forcedStartNames), and so does
// every lineage confirmation of the bad leg; a mark that names the new leg
// stays, the leg keeping its id in its new place.
//
// cc is the cluster's stored conf, gated at the top of the STM as the drains
// gate it, for the bins of the capacity keys the release maintains.
func FinishRepair(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	repName string,
	repId uint64,
	cc *pb.ClusterConf,
) (uint64, error) {
	done := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		done = 0
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opFinishRepair, err.Error())
		}
		if err := checkSpRev(
			s, opFinishRepair, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(s, opFinishRepair, cid, spName, spId)
		if err != nil {
			return err
		}
		rep, err := loadRepair(s, opFinishRepair, cid, conf, repName)
		if err != nil {
			return err
		}
		if rep.GetRepId() != repId {
			return fail(opFinishRepair, "repair id changed")
		}
		if rep.GetRepStage() != pb.RepStage_REP_STAGE_STARTED {
			return fail(opFinishRepair, stageReason(rep))
		}
		slice, grp, err := loadGrp(s, opFinishRepair, cid, spId,
			rep.GetSliceId(), rep.GetGrpId())
		if err != nil {
			return err
		}
		if grp.GetRepName() != repName {
			return fail(opFinishRepair, "group does not name the repair")
		}
		if len(rep.GetBadLegIdList()) != 1 {
			return fail(opFinishRepair, "repair has no single bad leg")
		}
		if len(rep.GetNewLegList()) != 1 {
			return fail(opFinishRepair, "repair has no single new leg")
		}
		badLegId := rep.GetBadLegIdList()[0]
		if err := replaceLegIn(s, opFinishRepair, cid, spId, grp, badLegId,
			rep.GetNewLegList()[0], cc); err != nil {
			return err
		}
		grp.RepName = ""
		s.Put(SliceKey(cid, spId, rep.GetSliceId()), slice)
		s.Del(RepairKey(cid, spId, repName))
		conf.RepairNameList = removeName(conf.GetRepairNameList(), repName)
		s.Put(SpConfKey(cid, spName), conf)
		done = rep.GetRepId()
		return BumpSpRev(s, opFinishRepair, shard, cid, spId)
	})
	if err != nil {
		return 0, err
	}
	return done, nil
}

// replaceLegIn is the finish of a repair or a migration of grp, in the
// caller's STM: newLeg takes the place of the leg oldLegId in leg_list,
// with its leg_idx, and the old leg's one side goes back to its disk node
// through the DN ledger, which is flushed here. A forced-start mark that
// names the old leg and every lineage confirmation of it leave the group
// with it. The caller writes the group's slice.
func replaceLegIn(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	grp *pb.Group,
	oldLegId uint64,
	newLeg *pb.Leg,
	cc *pb.ClusterConf,
) error {
	idx := legIdxIn(grp.GetLegList(), oldLegId)
	if idx < 0 {
		return fail(op, "old leg not found")
	}
	old := grp.GetLegList()[idx]
	if len(old.GetSideList()) != 1 {
		return fail(op, "old leg has no single side")
	}
	if len(newLeg.GetSideList()) != 1 {
		return fail(op, "new leg has no single side")
	}
	rel := newDnReleaser(s, cid, cc)
	releaseLeg(rel, spId, old, grp.GetExtCnt())
	if err := rel.flush(op); err != nil {
		return err
	}
	placed := proto.Clone(newLeg).(*pb.Leg)
	placed.LegIdx = old.GetLegIdx()
	grp.LegList[idx] = placed
	dropLegMarks(grp, oldLegId)
	return nil
}

// dropLegMarks takes the leg legId out of grp's marks: the forced-start mark
// when it names the leg (forcedStartNames), and every lineage confirmation
// of the leg. A mark that names a leg the group no longer holds could never
// act, and while the group's mirror does not run no report clears it.
func dropLegMarks(grp *pb.Group, legId uint64) {
	if forcedStartNames(grp, legId) {
		grp.ForcedStart = nil
	}
	kept := grp.GetLineageOkList()[:0]
	for _, ok := range grp.GetLineageOkList() {
		if ok.GetLegId() != legId {
			kept = append(kept, ok)
		}
	}
	if len(kept) == 0 {
		kept = nil
	}
	grp.LineageOkList = kept
}

// CancelRepair cancels the ABORTED repair repName and returns its rep_id.
//
// It takes a pool at any level that is not being deleted
// (loadSpConfAnyLevel), and a repair whose group its slice still holds and
// names it. Any stage but ABORTED is refused with the stage: the primary has
// confirmed that the running mirror holds the new leg in no slot, so taking
// it away changes nothing the mirror holds.
//
// The new leg's side gives its disk node back the group's ext_cnt and its
// pointer, through the DN ledger the drains use, with the node's capacity
// key and DnRev; every lineage confirmation of the new leg goes with it. The
// Repair key and its list entry go, the group's rep_name is cleared and
// SpRev is bumped.
//
// cc is the cluster's stored conf, gated at the top of the STM as the drains
// gate it, for the bins of the capacity keys the release maintains.
func CancelRepair(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	repName string,
	cc *pb.ClusterConf,
) (uint64, error) {
	var repId uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		var err error
		repId, err = cancelRepairIn(s, cid, shard, spId, spName, expectRev,
			repName, cc)
		return err
	})
	if err != nil {
		return 0, err
	}
	return repId, nil
}

// cancelRepairIn is CancelRepair's transaction body, run in the caller's
// STM: CancelAndCreateRepair runs it ahead of createRepairIn in one
// transaction.
func cancelRepairIn(
	s etcdutil.STM,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	repName string,
	cc *pb.ClusterConf,
) (repId uint64, retErr error) {
	err := func() error {
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opCancelRepair, err.Error())
		}
		if err := checkSpRev(
			s, opCancelRepair, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(s, opCancelRepair, cid, spName, spId)
		if err != nil {
			return err
		}
		rep, err := loadRepair(s, opCancelRepair, cid, conf, repName)
		if err != nil {
			return err
		}
		if rep.GetRepStage() != pb.RepStage_REP_STAGE_ABORTED {
			return fail(opCancelRepair, stageReason(rep))
		}
		slice, grp, err := loadGrp(s, opCancelRepair, cid, spId,
			rep.GetSliceId(), rep.GetGrpId())
		if err != nil {
			return err
		}
		if grp.GetRepName() != repName {
			return fail(opCancelRepair, "group does not name the repair")
		}
		rel := newDnReleaser(s, cid, cc)
		for _, leg := range rep.GetNewLegList() {
			releaseLeg(rel, spId, leg, grp.GetExtCnt())
			dropLegMarks(grp, leg.GetLegId())
		}
		grp.RepName = ""
		s.Put(SliceKey(cid, spId, rep.GetSliceId()), slice)
		s.Del(RepairKey(cid, spId, repName))
		conf.RepairNameList = removeName(conf.GetRepairNameList(), repName)
		s.Put(SpConfKey(cid, spName), conf)
		if err := rel.flush(opCancelRepair); err != nil {
			return err
		}
		repId = rep.GetRepId()
		return BumpSpRev(s, opCancelRepair, shard, cid, spId)
	}()
	if err != nil {
		return 0, err
	}
	return repId, nil
}

// releaseLeg gives every side of leg back to its disk node through rel, with
// its group's extCnt.
func releaseLeg(rel *dnReleaser, spId uint64, leg *pb.Leg, extCnt uint64) {
	for _, side := range leg.GetSideList() {
		rel.release(side.GetAddrPort(), spId, side.GetSideId(), extCnt)
	}
}

// reasonMarkNamesNewLeg is the refusal of an abort of a repair or a
// migration whose group's forced-start mark names its new leg.
const reasonMarkNamesNewLeg = "the group's forced-start mark names the new leg"

// SetRepairAbort sets the abort flag of the CREATED or STARTED repair
// repName and returns its rep_id; TryToAbortRepair is this operation, and
// so is the sp worker's try-to-abort of its own repair (dnv-worker.md AR8).
// The fan-out the SpRev bump starts carries the flag to the cntlrs: the
// primary fails the new leg while it fills, and a new leg the replace has
// already made healthy stays, the repair then ending whole. The sp worker
// moves the repair to ABORTED once a report answering a request that
// carries the flag shows the running mirror holding the new leg in no slot
// (SetRepairStage).
//
// It takes a pool at any level that is not being deleted
// (loadSpConfAnyLevel). An ABORTED repair is refused with its stage. A
// repair whose flag is already set is answered as done and written to not
// at all, so a repeated request raises no revision. A flag not yet set is
// refused while the group's forced-start mark names the repair's new leg
// (forcedStartNames): the abort takes that leg out of the group, so the
// mark could never act. The operator withdraws the mark first
// (ForceStartGroup with cancel), or lets the forced start finish.
func SetRepairAbort(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	repName string,
) (uint64, error) {
	repId := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		repId = 0
		if err := checkSpRev(
			s, opSetRepairAbort, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfAnyLevel(
			s, opSetRepairAbort, cid, spName, spId)
		if err != nil {
			return err
		}
		rep, err := loadRepair(s, opSetRepairAbort, cid, conf, repName)
		if err != nil {
			return err
		}
		if rep.GetRepStage() == pb.RepStage_REP_STAGE_ABORTED {
			return fail(opSetRepairAbort, stageReason(rep))
		}
		repId = rep.GetRepId()
		if rep.GetTryToAbort() {
			return nil
		}
		_, grp, err := loadGrp(s, opSetRepairAbort, cid, spId,
			rep.GetSliceId(), rep.GetGrpId())
		if err != nil {
			return err
		}
		for _, leg := range rep.GetNewLegList() {
			if forcedStartNames(grp, leg.GetLegId()) {
				return fail(opSetRepairAbort, reasonMarkNamesNewLeg)
			}
		}
		rep.TryToAbort = true
		s.Put(RepairKey(cid, spId, repName), rep)
		return BumpSpRev(s, opSetRepairAbort, shard, cid, spId)
	})
	if err != nil {
		return 0, err
	}
	return repId, nil
}

// RepairWaitReason is why the primary's latest report info says it holds the
// repair rep back (dnv-worker.md AR17), "" when it does not: nothing while
// its verdict says started, which moves the repair (SetRepairStage); the
// verdict's refusal when it carries one; and otherwise, while the report
// holds no verdict for the repair, which the primary gives only while the
// group's mirror runs, the group's mirror row when it reads other than
// RES_STATUS_OK. The sp worker logs it as its `repair waits` record, and the
// gateway's status read lists it in the repair's row (architecture.md,
// Clusters, GetClusterStatus), so the two readers of one report give one
// reason.
func RepairWaitReason(info *pb.CntlrInfo, rep *pb.Repair) string {
	verdict, given := info.GetRepIdToRepairInfo()[rep.GetRepId()]
	if verdict.GetStarted() {
		return ""
	}
	if refusal := verdict.GetRefusal(); refusal != "" {
		return refusal
	}
	if given {
		return ""
	}
	row, ok := info.GetGrpIdToMirror()[rep.GetGrpId()]
	if !ok || row.GetStatus() == pb.ResStatus_RES_STATUS_OK {
		return ""
	}
	reason := "the group's mirror row reads " + row.GetStatus().String()
	if details := row.GetDetails(); details != "" {
		reason += ": " + details
	}
	return reason
}

// SetRepairStage moves the repair repName to stage: the sp worker's move from
// the primary's verdict on the repair. CREATED moves to STARTED once the
// verdict says the new leg holds a slot of the mirror; CREATED or STARTED
// moves to ABORTED once a report answering a request that carries the abort
// flag shows the running mirror holding the new leg in no slot, which needs
// the stored flag set (SetRepairAbort): a verdict of no slot alone cannot
// tell a new leg the primary has not added yet, or adds again, from one
// taken out for good, while the primary takes out the new leg of a request
// that carries the flag and adds it no more, and the flag is never cleared.
// repId is the rep_id the verdict named, and a repair that carries
// another one — finished or cancelled since, and created again under the
// name — is refused, as is any other move, so a verdict moves only the
// repair it answers and only once.
//
// It takes a pool at any level that is not being deleted
// (loadSpConfAnyLevel), since it only follows the primary's report and an
// operator may need to finish a repair at a level where reactions stop. It
// writes the Repair and bumps SpRev, every cntlr's request carrying the
// record. It takes no expected revision: the worker converges on what etcd
// holds.
func SetRepairStage(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	stage pb.RepStage,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, err := loadSpConfAnyLevel(
			s, opSetRepairStage, cid, spName, spId)
		if err != nil {
			return err
		}
		rep, err := loadRepair(s, opSetRepairStage, cid, conf, repName)
		if err != nil {
			return err
		}
		if rep.GetRepId() != repId {
			return fail(opSetRepairStage, "repair id changed")
		}
		from := rep.GetRepStage()
		switch stage {
		case pb.RepStage_REP_STAGE_STARTED:
			if from != pb.RepStage_REP_STAGE_CREATED {
				return fail(opSetRepairStage, stageReason(rep))
			}
		case pb.RepStage_REP_STAGE_ABORTED:
			if from == pb.RepStage_REP_STAGE_ABORTED {
				return fail(opSetRepairStage, stageReason(rep))
			}
			if !rep.GetTryToAbort() {
				return fail(opSetRepairStage, "abort flag not set")
			}
		default:
			return fail(opSetRepairStage, "not a stage move")
		}
		rep.RepStage = stage
		s.Put(RepairKey(cid, spId, repName), rep)
		return BumpSpRev(s, opSetRepairStage, shard, cid, spId)
	})
}

// loadRepairForHealth is the opening of the epoch writes on a repair's new
// leg and side: the pool's check (loadSpConfForHealth), the repair named
// repName, and its rep_id, which proves the record is the one whose leg the
// caller observed.
func loadRepairForHealth(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
) (*pb.Repair, error) {
	conf, err := loadSpConfForHealth(s, op, cid, spName, spId)
	if err != nil {
		return nil, err
	}
	rep, err := loadRepair(s, op, cid, conf, repName)
	if err != nil {
		return nil, err
	}
	if rep.GetRepId() != repId {
		return nil, fail(op, "repair id changed")
	}
	return rep, nil
}

// newLegOf is the repair's new leg with legId, or nil.
func newLegOf(rep *pb.Repair, legId uint64) *pb.Leg {
	for _, leg := range rep.GetNewLegList() {
		if leg.GetLegId() == legId {
			return leg
		}
	}
	return nil
}

// SetRepairLegErrEpoch sets or clears the err_epoch of the new leg legId of
// the repair repName by the rule every epoch write shares (applyErrEpoch):
// the primary reports a new leg's slot as it reports a group's legs, and its
// health lives in the repair until the finish makes it a leg of the group.
// The repair is addressed by its name and proved by repId; the pool must
// exist and be the one addressed (loadSpConfForHealth). A record that
// already holds what is wanted is not written, and nothing bumps a revision.
func SetRepairLegErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	legId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		rep, err := loadRepairForHealth(s, opSetRepairLegErrEpoch, cid,
			spId, spName, repName, repId)
		if err != nil {
			return err
		}
		leg := newLegOf(rep, legId)
		if leg == nil {
			return fail(opSetRepairLegErrEpoch, "leg not found")
		}
		value, changed := applyErrEpoch(leg.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		leg.ErrEpoch = value
		s.Put(RepairKey(cid, spId, repName), rep)
		return nil
	})
}

// SetRepairSideErrEpoch is SetRepairLegErrEpoch for the side sideId of a
// new leg of the repair, whose health its disk node's reports keep.
func SetRepairSideErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	sideId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		rep, err := loadRepairForHealth(s, opSetRepairSideErrEpoch, cid,
			spId, spName, repName, repId)
		if err != nil {
			return err
		}
		side := sideOfLegs(rep.GetNewLegList(), sideId)
		if side == nil {
			return fail(opSetRepairSideErrEpoch, "side not found")
		}
		value, changed := applyErrEpoch(side.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		side.ErrEpoch = value
		s.Put(RepairKey(cid, spId, repName), rep)
		return nil
	})
}

// sideOfLegs is the side with sideId among legs' sides, or nil.
func sideOfLegs(legs []*pb.Leg, sideId uint64) *pb.Side {
	for _, leg := range legs {
		for _, side := range leg.GetSideList() {
			if side.GetSideId() == sideId {
				return side
			}
		}
	}
	return nil
}

// RepairSideRef names one side of a repair's new leg for
// FlipRepairProvisioned: the name that keys the repair, the rep_id that
// proves the record is the one observed, and the side pointer the disk node
// reports.
type RepairSideRef struct {
	RepName string
	RepId   uint64
	LegId   uint64
	SideId  uint64
}

// FlipRepairProvisioned sets provisioned on the side ref names, a side of a
// repair's new leg, once its disk node reports the side ready
// (SideInfo.ready), and bumps SpRev once when it wrote. It reports whether
// it wrote and the revision its STM committed, 0 when it wrote nothing, for
// FlipProvisioned's reasons. One side per call: a repair is a record of its
// own, so a flip over every repair of a pool would be as wide as the pool's
// groups.
//
// It takes a pool at any level that is not being deleted
// (loadSpConfAnyLevel). A ref that is stale is skipped, never refused: a
// repair that is gone or carries another rep_id, finished or cancelled since
// the round; a new leg or a side the repair does not hold; a side already
// provisioned.
func FlipRepairProvisioned(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref RepairSideRef,
) (bool, uint64, error) {
	flipped, revision := false, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		flipped, revision = false, 0
		if _, err := loadSpConfAnyLevel(
			s, opFlipRepairProvisioned, cid, spName, spId,
		); err != nil {
			return err
		}
		key := RepairKey(cid, spId, ref.RepName)
		rep := &pb.Repair{}
		if !s.Get(key, rep) || rep.GetRepId() != ref.RepId {
			return nil
		}
		leg := newLegOf(rep, ref.LegId)
		side := sideOfLegs([]*pb.Leg{leg}, ref.SideId)
		if leg == nil || side == nil || side.GetProvisioned() {
			return nil
		}
		side.Provisioned = true
		s.Put(key, rep)
		var err error
		revision, err = bumpSpRevTo(
			s, opFlipRepairProvisioned, shard, cid, spId)
		flipped = err == nil
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return flipped, revision, nil
}

// CreateRefused reports whether err is CreateRepair's refusal, an
// ErrPrecondition of its op, as the create half of CancelAndCreateRepair
// returns one: the sp worker then cancels alone (dnv-worker.md AR8).
func CreateRefused(err error) bool {
	var pre *ErrPrecondition
	return errors.As(err, &pre) && pre.Op == opCreateRepair
}

// RepairCreate names the repair CancelAndCreateRepair creates: CreateRepair's
// arguments past the pool's.
type RepairCreate struct {
	RepName  string
	SliceId  uint64
	GrpId    uint64
	BadLegId uint64
	NewLeg   NewLegPick
}

// CancelAndCreateRepair cancels the ABORTED repair cancelName and creates
// the repair next in ONE transaction: CancelRepair's checks and writes, then
// CreateRepair's over the state the cancel left, each raising SpRev, so a
// refusal of either commits neither. The sp worker runs it on its own
// repair whose new leg read unhealthy (dnv-worker.md AR8): the next create's
// plan black-lists that leg's disk node, which only the repair record being
// cancelled names, so the fact is used in the transaction that deletes it
// and no memory of the failure is kept. It returns the cancelled repair's
// rep_id, then the new repair's rep_id and its new leg's id.
func CancelAndCreateRepair(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cancelName string,
	next RepairCreate,
	cc *pb.ClusterConf,
) (uint64, uint64, uint64, error) {
	var cancelled, repId, newLegId uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		var err error
		if cancelled, err = cancelRepairIn(s, cid, shard, spId, spName, 0,
			cancelName, cc); err != nil {
			return err
		}
		repId, newLegId, err = createRepairIn(s, cid, shard, spId, spName, 0,
			next.RepName, next.SliceId, next.GrpId, next.BadLegId,
			next.NewLeg, cc)
		return err
	})
	if err != nil {
		return 0, 0, 0, err
	}
	return cancelled, repId, newLegId, nil
}
