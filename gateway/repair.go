package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Repairs: the six RPCs
// of a repair of a group's leg; ForceStartGroup, the forced start of a
// group's mirror from the legs an operator names; ConfirmLegWipe, a person's
// confirmation of the wipe of a leg the lineage rule holds; and
// UpdateGroupOperatorInCharge, an operator's take-over of a group's repair
// from the sp worker.
//
// CreateRepair creates an operator's repair only, since it refuses the
// reserved prefix of the sp worker's own repairs (validateRepName); the calls
// that address a repair by its name take both kinds, so an operator can
// drive a repair the worker created. A repair is a record of its own that
// names one bad leg of the group's leg_list and carries one new leg on a
// disk node the group does not use; the primary replaces the bad leg with
// the new leg in the group's mirror, and the sp worker moves the repair's
// stage from the primary's report, so the gateway only ever writes the
// record and reads it back (architecture.md, Repair). A finished repair puts
// the new leg in the bad leg's place and gives the bad leg's side back to
// its disk node.
//
// The calls that write run the repair operations of model (gateway.md,
// Scope and placement: reused, never duplicated), each behind a planning
// snapshot: the snapshot resolves the cluster and the SP, checks the token
// and makes the checks whose codes model cannot give, and the op re-checks
// everything inside its own STM, the token first (GW6). FinishRepair,
// ForceStartGroup and ConfirmLegWipe also read an agent between their
// snapshot and their op (AG1): the primary's report, and for a forced start
// the primary's dry run and the other cntlrs' reports.

// repairOpenSp is the planning read of CancelRepair and TryToAbortRepair:
// openSp — the resolution, the deleting gate and the token check, in that
// order (GW5, GW6) — in a read-only snapshot. Its scope hands the model op
// the cluster id, the shard, the sp id and, for CancelRepair, the stored
// ClusterConf, which that op takes from its caller and never reads itself
// (architecture.md, STM discipline). Everything else the call decides on,
// the op reads in its own STM.
func (s *Server) repairOpenSp(
	ctx context.Context,
	clusterName string,
	spName string,
	tok *pb.SpRev,
) (*spScope, error) {
	var sc *spScope
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		sc, err = openSp(stm, clusterName, spName, tok)
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return sc, nil
}

// releaseConfGate is GW11's gate of FinishRepair and CancelRepair, and of
// FinishMigration and CancelMigration (migrOpenChecks), which give a side
// back to its DN and so move the capacity key the STORED ladder names: a
// stored ClusterConf that is not concrete is a lost invariant, ABORTED here
// from the planning read's copy, as newDnLedger refuses it for
// CreateStoragePool's charges. The op checks the same conf again in its STM,
// where it could answer only FAILED_PRECONDITION; it is handed this copy, so
// through the gateway that check never fires.
func releaseConfGate(sc *spScope) error {
	if err := model.ValidateClusterConf(sc.Cc); err != nil {
		return errAborted("%v", err)
	}
	return nil
}

// grpRepair is the repair the group's rep_name names, at any stage, read
// inside the caller's STM, or nil when the group names none. The Repair a
// group names is an invariant key (architecture.md, Key table), so a missing
// one is ABORTED.
func grpRepair(
	stm etcdutil.STM,
	sc *spScope,
	grp *pb.Group,
) (*pb.Repair, error) {
	name := grp.GetRepName()
	if name == "" {
		return nil, nil
	}
	key := model.RepairKey(sc.Cid, sc.SpId(), name)
	rep := &pb.Repair{}
	if !stm.Get(key, rep) {
		return nil, errAborted("repair key %q is missing", key)
	}
	return rep, nil
}

// grpMigration is the migration that moves a leg of grp, by its name, nil
// when none does (grpMigrations), read inside the caller's STM. A listed
// migration whose key is missing is ABORTED (loadMigrations).
func grpMigration(
	stm etcdutil.STM,
	sc *spScope,
	grp *pb.Group,
) (string, *pb.Migration, error) {
	migrs, err := loadMigrations(stm, sc.Cid, sc.Conf)
	if err != nil {
		return "", nil, err
	}
	for idx, migr := range migrs {
		if len(grpMigrations(grp, []*pb.Migration{migr})) > 0 {
			return sc.Conf.GetMigrNameList()[idx], migr, nil
		}
	}
	return "", nil, nil
}

// loadListedRepair reads the repair repair_name_list names repName, for the
// reads: a name the list does not hold is NOT_FOUND, and a listed name whose
// key is missing is a lost invariant key, ABORTED (architecture.md, Key
// table).
func loadListedRepair(
	stm etcdutil.STM,
	sc *spScope,
	repName string,
) (*pb.Repair, error) {
	if !containsName(sc.Conf.GetRepairNameList(), repName) {
		return nil, errRepairNotFound(repName)
	}
	key := model.RepairKey(sc.Cid, sc.SpId(), repName)
	rep := &pb.Repair{}
	if !stm.Get(key, rep) {
		return nil, errAborted("repair key %q is missing", key)
	}
	return rep, nil
}

// findNewLegSide locates one side by id among the new legs of the pool's
// repairs and migrations, and returns the leg id the dn agent keys it by,
// the new leg's, or a nil side when neither holds it. It is InspectSide's
// last walk, after the slices; each list is bounded by the pool's groups
// (architecture.md, Cardinality limits), and a listed key that is missing is
// ABORTED.
func findNewLegSide(
	stm etcdutil.STM,
	sc *spScope,
	sideId uint64,
) (uint64, *pb.Side, error) {
	var newLegs []*pb.Leg
	for _, name := range sc.Conf.GetRepairNameList() {
		rep, err := loadListedRepair(stm, sc, name)
		if err != nil {
			return 0, nil, err
		}
		newLegs = append(newLegs, rep.GetNewLegList()...)
	}
	migrs, err := loadMigrations(stm, sc.Cid, sc.Conf)
	if err != nil {
		return 0, nil, err
	}
	for _, migr := range migrs {
		newLegs = append(newLegs, migr.GetNewLeg())
	}
	for _, leg := range newLegs {
		for _, side := range leg.GetSideList() {
			if side.GetSideId() == sideId {
				return leg.GetLegId(), side, nil
			}
		}
	}
	return 0, nil, nil
}

// errRepairNotFound is the NOT_FOUND of a repair name the pool does not list,
// whether the planning read sees it or model.ReasonRepairNotFound reaches the
// handler from the op's own STM, so both give one refusal the same words.
func errRepairNotFound(repName string) error {
	return errNotFound("repair %q not found", repName)
}

// errRepairExists is CreateRepair's ALREADY_EXISTS, answered for
// model.ReasonRepairExists too: another create took the name after the
// planning read.
func errRepairExists(repName string) error {
	return errExists("repair %q already exists", repName)
}

// errGrpLegsChanging is the FAILED_PRECONDITION of a group whose legs a
// repair or a migration already changes (architecture.md, Repairs): the
// mirror replaces one leg at a time, so CreateRepair and CreateMigration
// refuse the group while either is open, with the open one's name.
func errGrpLegsChanging(grpId uint64, kind string, name string) error {
	return errPrecondition(
		"group %d has the %s %q: a group's legs change one at a time",
		grpId, kind, name)
}

// modelReason is the Reason of the model.ErrPrecondition err carries, or the
// empty string. A repair handler switches on it for the reasons model exports
// for their codes (GW7) and hands every other error to mapModelErr.
func modelReason(err error) string {
	var pre *model.ErrPrecondition
	if errors.As(err, &pre) {
		return pre.Reason
	}
	return ""
}

// CreateRepair is the CreateRepair of architecture.md, Repairs: a repair of
// the group grp_id that names one bad leg of its leg_list and carries one new
// leg on a disk node the group does not use, which the primary puts in the
// bad leg's place in the group's mirror by the mirror's replace.
//
// The pure checks come first: the rep_name rule with its reserved prefix and
// exactly one bad leg id, INVALID_ARGUMENT. Then a GW9 candidate unit, each
// round of which plans from its own snapshot (repairCreateChecks), its
// refusals in the order of architecture.md, Repairs, behind openSp's
// resolution, deleting gate and token: the level gate of an operator's name,
// a pool of one leg per group, a name in use, the group's look-up, a group
// whose legs a repair or a migration already changes, the bad leg's
// membership, its one side and its health. model.CreateRepair makes all of
// them again in its STM, where they are authoritative, but it raises every
// precondition as FAILED_PRECONDITION, so the snapshot is what gives the
// INVALID_ARGUMENT, ALREADY_EXISTS and NOT_FOUND answers their codes; of
// those, the op's STM can still meet a name taken after the snapshot, whose
// exported reason is answered with the same refusal.
//
// The new leg is placed as architecture.md, Per-operation allocation, places
// a repair's: the group's DN set — its legs, since it has no repair and no
// migration — as the black list, their locations as tier 1, one DN of room
// for the group's ext_cnt. The op refuses as candidate changed a group that
// gained a DN outside that plan and a pick gone stale, and the unit runs the
// round again from a fresh snapshot (GW9).
func (s *Server) CreateRepair(
	ctx context.Context,
	req *pb.CreateRepairRequest,
) (*pb.CreateRepairReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateRepName(req.GetRepName()); err != nil {
		return nil, err
	}
	if n := len(req.GetBadLegIdList()); n != 1 {
		return nil, errInvalid(
			"bad_leg_id_list holds %d leg ids, a repair replaces exactly one",
			n)
	}
	if err := validateNodeSelector(
		"dn_selector", req.GetDnSelector(),
	); err != nil {
		return nil, err
	}
	var repId, newLegId uint64
	err := candidateUnit(ctx, func() error {
		repId, newLegId = 0, 0
		var sc *spScope
		var loc grpLocation
		err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
			var err error
			sc, loc, err = repairCreateChecks(stm, req)
			return err
		})
		if err != nil {
			return mapStmErr(err)
		}
		// The group has no repair and no migration, the snapshot's
		// refusals, so its DN set is its legs'; the scan black-lists it and
		// the op checks the group against it for a DN it gained since.
		grpAddrs := grpDnAddrs(loc.Grp)
		excludeLocs, err := grpDnLocations(ctx, s.cli, sc.Cid, grpAddrs)
		if err != nil {
			return err
		}
		picks, err := pickDns(
			ctx, s.cli, sc.Cid, sc.Cc,
			dnPickPlan{
				ExtCnt:      loc.Grp.GetExtCnt(),
				Legs:        1,
				ExcludeLocs: excludeLocs,
			},
			req.GetDnSelector(), grpAddrs,
			"new leg of the repair",
		)
		if err != nil {
			return err
		}
		// The new leg's side is written provisioned false ([D15]); only
		// the sp worker flips it, once its DN reports the side's lvol ready
		// (architecture.md, Side provisioning protocol).
		gotRep, gotLeg, err := model.CreateRepair(
			ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
			req.GetSpRev().GetRevision(), req.GetRepName(),
			loc.Slice.SliceId, req.GetGrpId(), req.GetBadLegIdList()[0],
			model.NewLegPick{Dn: picks[0], GrpDnAddrs: grpAddrs}, sc.Cc,
		)
		if modelReason(err) == model.ReasonRepairExists {
			return errRepairExists(req.GetRepName())
		}
		if err != nil {
			return mapModelErr(err)
		}
		repId, newLegId = gotRep, gotLeg
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.CreateRepairReply{RepId: repId, NewLegId: newLegId}, nil
}

// repairCreateChecks is CreateRepair's planning read inside the caller's
// snapshot, its refusals in the order of architecture.md, Repairs. It returns
// the scope and the group, which the round plans from.
func repairCreateChecks(
	stm etcdutil.STM,
	req *pb.CreateRepairRequest,
) (*spScope, grpLocation, error) {
	spName := req.GetSpName()
	grpId := req.GetGrpId()
	sc, err := openSp(stm, req.GetClusterName(), spName, req.GetSpRev())
	if err != nil {
		return nil, grpLocation{}, err
	}
	// The op's level gate for the request's name (model.CreateRepairLevelGate,
	// architecture.md, Repairs). validateRepName has refused the reserved
	// prefix, so the name is an operator's and the gate is
	// SP_LEVEL_NO_MIRROR: no mirror is built from there up, and below it an
	// operator's create is no reaction, so the levels where reactions stop
	// take it.
	level := sc.Conf.GetSpLevel()
	if level >= model.CreateRepairLevelGate(req.GetRepName()) {
		return nil, grpLocation{}, errPrecondition(
			"storage pool %q is at %s, where no repair is created",
			spName, level)
	}
	// The leg count is an SP-wide property the group only inherits, so the
	// test is the SP's STORED bdev_conf. A group of one leg has no other leg
	// the new leg could be copied from.
	if !isRedundant(spBdevConf(sc.Conf)) {
		return nil, grpLocation{}, errInvalid(
			"storage pool %q has one leg per group: a new leg has no other "+
				"leg to be copied from; move a healthy leg with a migration",
			spName)
	}
	if containsName(sc.Conf.GetRepairNameList(), req.GetRepName()) {
		return nil, grpLocation{}, errRepairExists(req.GetRepName())
	}
	loc, err := locateGrp(stm, sc, spName, grpId)
	if err != nil {
		return nil, grpLocation{}, err
	}
	grp := loc.Grp
	if repName := grp.GetRepName(); repName != "" {
		return nil, grpLocation{}, errGrpLegsChanging(grpId, "repair", repName)
	}
	migrName, _, err := grpMigration(stm, sc, grp)
	if err != nil {
		return nil, grpLocation{}, err
	}
	if migrName != "" {
		return nil, grpLocation{}, errGrpLegsChanging(
			grpId, "migration", migrName)
	}
	badLegId := req.GetBadLegIdList()[0]
	bad := grpLegOf(grp, badLegId)
	if bad == nil {
		return nil, grpLocation{}, errNotFound(
			"leg %d not found in the leg_list of group %d", badLegId, grpId)
	}
	if n := len(bad.GetSideList()); n != 1 {
		return nil, grpLocation{}, errAborted(
			"leg %d of group %d has %d sides", badLegId, grpId, n)
	}
	// The leg's health is its epoch, which the sp worker sets from the
	// primary's rows (dnv-worker.md HL2): a leg without one is moved by a
	// migration, which copies it through the mirror while it serves.
	if bad.GetErrEpoch() == 0 {
		return nil, grpLocation{}, errPrecondition(
			"leg %d is healthy: use a migration to move it", badLegId)
	}
	return sc, loc, nil
}

// FinishRepair is the FinishRepair of architecture.md, Repairs: the new leg
// takes the bad leg's place in leg_list, and the bad leg's side goes back to
// its disk node.
//
// It is two-phase (AG4): a finish frees the bad leg's side, so the replace
// must be proven whole first, and only the primary's report knows that, as
// FinishMigration reads it for a migration's finish. The planning snapshot
// resolves and checks the token, gates the stored ClusterConf
// (releaseConfGate), reads the repair — a name the pool does not list is
// NOT_FOUND, a stage other than STARTED FAILED_PRECONDITION naming the
// stage — and resolves the primary. Then,
// outside any STM, the primary's latest report must give the repair's
// RepairInfo whole (the new leg HEALTHY and the bad leg gone from the
// mirror), or the finish is FAILED_PRECONDITION; an agent that does not
// answer is FAILED_PRECONDITION too (AG3), the copy unproven; and so is a
// report of a revision below the snapshot's SpRev, which may describe the
// mirror from before the pool's last change, naming both revisions. A
// report only ever shows less of a copy than the node holds, so its proof is
// one the caller can trust and its refusal one the caller repeats.
// model.FinishRepair, the deciding STM, makes every record check again, and
// pins the rep_id the snapshot read, so a repair cancelled and made again
// under the name in between is refused (`repair id changed`). The name
// passes the common name rule alone (validateRepairRef), so an operator can
// finish a repair the sp worker created.
func (s *Server) FinishRepair(
	ctx context.Context,
	req *pb.FinishRepairRequest,
) (*pb.FinishRepairReply, error) {
	if err := validateRepairRef(
		req.GetClusterName(), req.GetSpName(), req.GetRepName(),
	); err != nil {
		return nil, err
	}
	var (
		sc  *spScope
		rep *pb.Repair
		tgt grpReportTarget
	)
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		sc, err = openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		if err := releaseConfGate(sc); err != nil {
			return err
		}
		rep, err = loadListedRepair(stm, sc, req.GetRepName())
		if err != nil {
			return err
		}
		if stage := rep.GetRepStage(); stage != pb.RepStage_REP_STAGE_STARTED {
			return errPrecondition(
				"repair %q is %s: only a STARTED repair is finished",
				req.GetRepName(), stage)
		}
		tgt, err = grpPrimaryTarget(stm, sc, req.GetSpName(), rep.GetGrpId(),
			"whose report could prove the replace of group %d whole")
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	report, err := readCntlrInfo(ctx, tgt)
	if err != nil {
		return nil, errPrecondition(
			"repair %q: the replace is not proven whole, controller node "+
				"%q did not answer: %v", req.GetRepName(), tgt.AddrPort, err)
	}
	if report.GetRevision() < sc.Rev.GetRevision() {
		return nil, errPrecondition(
			"repair %q: the primary's report is of revision %d, below the "+
				"pool's %d: the replace is not proven whole at this "+
				"revision; try again", req.GetRepName(), report.GetRevision(),
			sc.Rev.GetRevision())
	}
	if !report.GetCntlrInfo().GetRepIdToRepairInfo()[rep.GetRepId()].
		GetWhole() {
		return nil, errPrecondition(
			"repair %q: the primary's latest report does not show the "+
				"replace whole (the new leg healthy and the bad leg gone "+
				"from the mirror)", req.GetRepName())
	}
	repId, err := model.FinishRepair(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		req.GetSpRev().GetRevision(), req.GetRepName(), rep.GetRepId(), sc.Cc,
	)
	if modelReason(err) == model.ReasonRepairNotFound {
		return nil, errRepairNotFound(req.GetRepName())
	}
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.FinishRepairReply{RepId: repId}, nil
}

// readCntlrInfo is one GetCntlrInfo to the cntlr tgt names, outside any STM
// (AG1): the agent's latest observation of the cntlr and its stamp, read
// whatever the reply's AgentReply code (AG3), with no counters. An error is
// the call's.
func readCntlrInfo(
	ctx context.Context,
	tgt grpReportTarget,
) (*pb.GetCntlrInfoReply, error) {
	var reply *pb.GetCntlrInfoReply
	err := withCnAgent(ctx, tgt.AddrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			got, err := client.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
				ClusterId: tgt.ClusterId,
				CnId:      tgt.CnId,
				CntlrPointer: &pb.CntlrPointer{
					SpId:    tgt.SpId,
					CntlrId: tgt.CntlrId,
				},
			})
			if err != nil {
				return err
			}
			reply = got
			return nil
		})
	if err != nil {
		return nil, err
	}
	return reply, nil
}

// CancelRepair is the CancelRepair of architecture.md, Repairs: an ABORTED
// repair goes, its new leg's side giving its DN back what it took. The
// planning read resolves and checks the token (repairOpenSp) and gates the
// stored ClusterConf (releaseConfGate); model.CancelRepair takes that conf
// for the capacity keys of the release and refuses any stage but ABORTED.
func (s *Server) CancelRepair(
	ctx context.Context,
	req *pb.CancelRepairRequest,
) (*pb.CancelRepairReply, error) {
	if err := validateRepairRef(
		req.GetClusterName(), req.GetSpName(), req.GetRepName(),
	); err != nil {
		return nil, err
	}
	sc, err := s.repairOpenSp(
		ctx, req.GetClusterName(), req.GetSpName(), req.GetSpRev())
	if err != nil {
		return nil, err
	}
	if err := releaseConfGate(sc); err != nil {
		return nil, err
	}
	repId, err := model.CancelRepair(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		req.GetSpRev().GetRevision(), req.GetRepName(), sc.Cc,
	)
	if modelReason(err) == model.ReasonRepairNotFound {
		return nil, errRepairNotFound(req.GetRepName())
	}
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.CancelRepairReply{RepId: repId}, nil
}

// TryToAbortRepair is the TryToAbortRepair of architecture.md, Repairs: it
// sets a CREATED or STARTED repair's abort flag, which the fan-out carries to
// the cntlrs: the primary fails the new leg while it still fills, and the sp
// worker moves the repair to ABORTED from the primary's answer
// (architecture.md, Repair); a new leg the replace has already made healthy
// stays, and the repair then ends whole. The op is model.SetRepairAbort: a
// repair whose flag is already set is answered OK with no write and no bump,
// a token the request carried having been checked first (GW6).
func (s *Server) TryToAbortRepair(
	ctx context.Context,
	req *pb.TryToAbortRepairRequest,
) (*pb.TryToAbortRepairReply, error) {
	if err := validateRepairRef(
		req.GetClusterName(), req.GetSpName(), req.GetRepName(),
	); err != nil {
		return nil, err
	}
	sc, err := s.repairOpenSp(
		ctx, req.GetClusterName(), req.GetSpName(), req.GetSpRev())
	if err != nil {
		return nil, err
	}
	repId, err := model.SetRepairAbort(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		req.GetSpRev().GetRevision(), req.GetRepName(),
	)
	if modelReason(err) == model.ReasonRepairNotFound {
		return nil, errRepairNotFound(req.GetRepName())
	}
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.TryToAbortRepairReply{RepId: repId}, nil
}

// grpReportTarget is what a planning read carries into its read of a cntlr's
// report: the cntlr's pointer and the CN that hosts it. AG4 makes every field
// a hint: the op re-reads the pool and re-checks the token in its own STM.
type grpReportTarget struct {
	ClusterId uint64
	SpId      uint64
	CntlrId   uint64
	CnId      uint64
	AddrPort  string
}

// ForceStartGroup is the ForceStartGroup of architecture.md, Repairs: the
// forced start of a group's mirror from the legs an operator names — the
// named leg and the further legs — which the pool's primary runs under a new
// term (architecture.md, Repair), or, with cancel, the withdrawal of a mark
// that has not acted yet.
//
// It is two-phase (AG4). The pure checks come first (GW4): the names, a
// leg_id that matches the flag, zero with cancel and named without it, the
// further legs (forceStartLegList), and the overrides: each a kind of
// refusal, none twice (validateOverrideList), and none with cancel. The
// planning snapshot then makes the refusals of architecture.md, Repairs, in
// their order, behind openSp's resolution, deleting gate and token: the
// level, the group's look-up, every leg the mark names
// (forceStartLegChecks), the primary and its being enabled (a disabled
// primary is failed over at once, past the mark's term), and every other
// standing mark of the pool, which the write carries to its term
// (carriedMarks): each one's legs pass forceStartLegChecks. Outside any STM
// the loss guard runs (checkForcedStartSafe): the primary's dry run of this
// very start, through InspectGrp, which reads every leg's superblock and
// asks the mirror's own dry run of the start, must refuse nothing the
// overrides do not pass; every other cntlr of the pool that answers must
// prove it holds no mirror of the group (otherCntlrRefusal); and every
// carried mark must pass the same two tests, its own dry run and the other
// cntlrs' reports for its group (carriedRefusal).
// model.ForceStartGroup, the deciding STM, makes its own checks again and
// is held to the planning snapshot's revision, token or not: the dry runs
// and the reports judged the primary, the term and the carried marks of
// that snapshot, and a failover or a mark's write since, which bumps the
// revision, would have the op re-promote a cntlr no dry run judged or
// carry a mark no dry run judged. A token-less request whose pool moved is
// ABORTED in the gateway's words (errForceStartMoved), one with a token the
// stale revision of GW6. The op gives the pool's primary a new term, writes
// the mark at that term, which the reply's revision names, and carries the
// standing marks, which the reply lists. A cancel names no leg, reads no
// report and carries nothing: it skips the level, the legs, the primary and
// the guard, so that a mark can be withdrawn at every level, its op is held
// to the request's token alone, and a group with no mark is answered OK
// with no write and no bump, a token the request carried still being
// checked first.
func (s *Server) ForceStartGroup(
	ctx context.Context,
	req *pb.ForceStartGroupRequest,
) (*pb.ForceStartGroupReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if req.GetCancel() && req.GetLegId() != 0 {
		return nil, errInvalid(
			"leg_id %d is set with cancel: a cancel names no leg",
			req.GetLegId())
	}
	if !req.GetCancel() && req.GetLegId() == 0 {
		return nil, errInvalid(
			"leg_id must name the leg the group's mirror starts from")
	}
	if req.GetCancel() && len(req.GetExtraLegIdList()) > 0 {
		return nil, errInvalid("extra_leg_id_list is set with cancel: a " +
			"cancel names no leg")
	}
	if err := validateOverrideList(
		"override_list", req.GetOverrideList(),
	); err != nil {
		return nil, err
	}
	if req.GetCancel() && len(req.GetOverrideList()) > 0 {
		return nil, errInvalid("override_list is set with cancel: a " +
			"cancel starts nothing")
	}
	legs, err := forceStartLegList(req.GetLegId(), req.GetExtraLegIdList())
	if err != nil {
		return nil, err
	}
	var plan forceStartPlan
	err = s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		plan, err = forceStartChecks(stm, req, legs)
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	sc := plan.sc
	expectRev := req.GetSpRev().GetRevision()
	if !req.GetCancel() {
		if err := checkForcedStartSafe(ctx, plan, req.GetGrpId(),
			req.GetLegId(), req.GetExtraLegIdList(),
			req.GetOverrideList()); err != nil {
			return nil, err
		}
		expectRev = sc.Rev.GetRevision()
	}
	revision, carried, err := model.ForceStartGroup(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		expectRev, plan.loc.Slice.SliceId, req.GetGrpId(),
		req.GetLegId(), req.GetExtraLegIdList(), req.GetCancel(),
		req.GetOverrideList(), uint64(time.Now().Unix()),
	)
	if modelReason(err) == model.ReasonStaleRevision &&
		req.GetSpRev() == nil {
		return nil, errForceStartMoved(req.GetSpName(), req.GetGrpId())
	}
	switch modelReason(err) {
	case model.ReasonPrimaryDisabled:
		return nil, errPrimaryDisabled(plan.tgt.CntlrId)
	case model.ReasonLegNotNamable:
		return nil, errPrecondition(
			"a leg the forced start of group %d names may no longer be "+
				"named: each must be a leg of its leg_list or the new leg "+
				"of its open repair or migration, and neither the bad leg "+
				"of its STARTED repair nor the leg its WHOLE migration "+
				"moved", req.GetGrpId())
	case model.ReasonCopyTarget:
		return nil, errPrecondition(
			"the forced start of group %d is given the new leg of its "+
				"open repair or migration, whose copy may not have ended; "+
				"the override %s passes it", req.GetGrpId(),
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET)
	case model.ReasonCarriedMark:
		return nil, errPrecondition(
			"another group of the pool carries a forced-start mark that " +
				"this call would carry to its term, and the mark is refused " +
				"now; withdraw it (group force-start --grp <group> " +
				"--cancel), or wait until the worker has cleared it")
	}
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.ForceStartGroupReply{
		GrpId:            req.GetGrpId(),
		Revision:         revision,
		CarriedGrpIdList: carried,
	}, nil
}

// errForceStartMoved is ForceStartGroup's ABORTED for a token-less request
// whose pool's revision moved between its planning snapshot and its op: the
// loss guard judged the primary and the term of that snapshot.
func errForceStartMoved(spName string, grpId uint64) error {
	return errAborted("storage pool %q changed after the loss guard of the "+
		"forced start of group %d read it, by a failover or another write: "+
		"ask again", spName, grpId)
}

// errPrimaryDisabled is ForceStartGroup's refusal of a pool whose primary
// cntlr is disabled.
func errPrimaryDisabled(cntlrId uint64) error {
	return errPrecondition("the pool's primary cntlr %d is disabled: "+
		"enable it, or let its failover run, before the forced start",
		cntlrId)
}

// forceStartLegList is the pure check of the legs a forced start names
// (architecture.md, Repairs, ForceStartGroup): the named leg and the further
// legs, each named once, the named leg not among the further ones, and at
// most common.MaxLegCntPerGrp in all, the most a mirror holds. It returns
// them, the named leg first; a request with no named leg, a cancel, gives
// none.
func forceStartLegList(legId uint64, extra []uint64) ([]uint64, error) {
	if legId == 0 {
		return nil, nil
	}
	legs := []uint64{legId}
	for idx, id := range extra {
		if id == 0 {
			return nil, errInvalid("extra_leg_id_list[%d] is zero", idx)
		}
		if slices.Contains(legs, id) {
			return nil, errInvalid("leg %d is named twice", id)
		}
		legs = append(legs, id)
	}
	if len(legs) > common.MaxLegCntPerGrp {
		return nil, errInvalid(
			"the forced start names %d legs, a mirror holds at most %d",
			len(legs), common.MaxLegCntPerGrp)
	}
	return legs, nil
}

// forceStartPlan is what ForceStartGroup's planning read carries out of its
// snapshot: the scope, whose revision the op is held to, and the group; for
// a request that is no cancel, the primary whose dry run the call reads, the
// pool's term, the primary's primary_revision, the pool's other cntlrs,
// whose reports the loss guard reads, and the other groups' standing marks
// the write carries (carriedMarks).
type forceStartPlan struct {
	sc      *spScope
	loc     grpLocation
	tgt     grpReportTarget
	term    uint64
	others  []grpReportTarget
	carried []carriedMark
}

// carriedMark is one other group's standing forced-start mark, which a
// ForceStartGroup carries to its term: the group, as the planning read
// holds it, and its id, the legs the mark gives the start (its leg, then
// its further legs), its overrides and the revision it stands at.
type carriedMark struct {
	grp       *pb.Group
	grpId     uint64
	legId     uint64
	extra     []uint64
	overrides []pb.ForcedStartOverride
	revision  uint64
}

// legs is the mark's legs, its leg first.
func (c carriedMark) legs() []uint64 {
	return append([]uint64{c.legId}, c.extra...)
}

// errCarriedMark is the refusal of a call that would carry the mark c to its
// term while the mark is refused now for why.
func errCarriedMark(c carriedMark, why error) error {
	return errPrecondition("group %d carries a forced-start mark (legs %v, "+
		"term %d) that this call would carry to its term, and the mark is "+
		"refused now: %s; withdraw it (group force-start --grp %d --cancel), "+
		"or wait until the worker has cleared it", c.grpId, c.legs(),
		c.revision, status.Convert(why).Message(), c.grpId)
}

// carriedMarks is every standing forced-start mark of the pool's groups but
// grpId's, inside the caller's snapshot, the slices' in slice_id_list order,
// meta groups before data groups, as model.ForceStartGroup carries them. A
// listed slice whose key is missing is ABORTED (loadSlices).
func carriedMarks(
	stm etcdutil.STM,
	sc *spScope,
	grpId uint64,
) ([]carriedMark, error) {
	slices, err := loadSlices(stm, sc.Cid, sc.Conf)
	if err != nil {
		return nil, err
	}
	var carried []carriedMark
	for _, slice := range slices {
		for _, grp := range allGroups(slice) {
			mark := grp.GetForcedStart()
			if grp.GetGrpId() == grpId || mark == nil {
				continue
			}
			carried = append(carried, carriedMark{
				grp:       grp,
				grpId:     grp.GetGrpId(),
				legId:     mark.GetLegId(),
				extra:     mark.GetExtraLegIdList(),
				overrides: mark.GetOverrideList(),
				revision:  mark.GetRevision(),
			})
		}
	}
	return carried, nil
}

// carriedLegsRefusal is the first refusal forceStartLegChecks makes of a leg
// of a carried mark, inside the caller's snapshot, in the marks' order
// (errCarriedMark); nil when every leg of every mark passes.
func carriedLegsRefusal(
	stm etcdutil.STM,
	sc *spScope,
	carried []carriedMark,
) error {
	for _, c := range carried {
		for _, legId := range c.legs() {
			if err := forceStartLegChecks(stm, sc, c.grp, legId); err != nil {
				return errCarriedMark(c, err)
			}
		}
	}
	return nil
}

// carriedIds is the groups of the carried marks, in their order.
func carriedIds(carried []carriedMark) []uint64 {
	var ids []uint64
	for _, c := range carried {
		ids = append(ids, c.grpId)
	}
	return ids
}

// forceStartChecks is ForceStartGroup's planning read inside the caller's
// snapshot, its refusals in the order of architecture.md, Repairs
// (forceStartPlan).
func forceStartChecks(
	stm etcdutil.STM,
	req *pb.ForceStartGroupRequest,
	legs []uint64,
) (forceStartPlan, error) {
	spName := req.GetSpName()
	grpId := req.GetGrpId()
	cancel := req.GetCancel()
	sc, err := openSp(stm, req.GetClusterName(), spName, req.GetSpRev())
	if err != nil {
		return forceStartPlan{}, err
	}
	// The level that stops mirrors is the step at which no mirror is
	// built, so no primary could start one; a cancel runs at every level,
	// since a mark that stands acts once the level is lowered.
	level := sc.Conf.GetSpLevel()
	if !cancel && level >= pb.SpLevel_SP_LEVEL_NO_MIRROR {
		return forceStartPlan{}, errPrecondition(
			"storage pool %q is at %s, where no mirror is built",
			spName, level)
	}
	loc, err := locateGrp(stm, sc, spName, grpId)
	if err != nil {
		return forceStartPlan{}, err
	}
	if cancel {
		return forceStartPlan{sc: sc, loc: loc}, nil
	}
	for _, legId := range legs {
		if err := forceStartLegChecks(stm, sc, loc.Grp, legId); err != nil {
			return forceStartPlan{}, err
		}
	}
	tgt, err := grpPrimaryTarget(stm, sc, spName, grpId,
		"whose dry run could prove the forced start of group %d safe")
	if err != nil {
		return forceStartPlan{}, err
	}
	term, err := forceStartPrimaryChecks(stm, sc, tgt)
	if err != nil {
		return forceStartPlan{}, err
	}
	others, err := cntlrTargets(stm, sc, tgt.CntlrId)
	if err != nil {
		return forceStartPlan{}, err
	}
	carried, err := carriedMarks(stm, sc, grpId)
	if err != nil {
		return forceStartPlan{}, err
	}
	if err := carriedLegsRefusal(stm, sc, carried); err != nil {
		return forceStartPlan{}, err
	}
	return forceStartPlan{
		sc: sc, loc: loc, tgt: tgt, term: term, others: others,
		carried: carried,
	}, nil
}

// forceStartPrimaryChecks reads the primary tgt names inside the caller's
// snapshot and returns the pool's term, its primary_revision. A disabled
// primary is refused: the worker fails it over at once, to a term past the
// mark's, so the mark would never act (model.ReasonPrimaryDisabled).
func forceStartPrimaryChecks(
	stm etcdutil.STM,
	sc *spScope,
	tgt grpReportTarget,
) (uint64, error) {
	primary := &pb.Cntlr{}
	if !stm.Get(model.CntlrKey(sc.Cid, sc.SpId(), tgt.CntlrId), primary) {
		return 0, nil
	}
	if primary.GetDisabled() {
		return 0, errPrimaryDisabled(tgt.CntlrId)
	}
	return primary.GetPrimaryRevision(), nil
}

// forceStartLegChecks refuses a leg the forced-start mark may not name
// (architecture.md, Repairs): one that is no leg of the group
// (grpLegChecks), and two legs of its leg_list, FAILED_PRECONDITION: the
// bad leg of the group's STARTED repair, whose replace may have taken it
// out of the mirror, which the record cannot tell, and the leg its WHOLE
// migration moved, which left the mirror; the finish frees either, so a
// start from it could run on a leg the finish then frees. A new leg of a
// repair or a migration that is not ABORTED may be named: a start that
// takes it is passed only by the override COPY_TARGET, which the primary's
// dry run judges. model.ForceStartGroup makes the same tests in its own STM
// (model.ReasonLegNotNamable).
func forceStartLegChecks(
	stm etcdutil.STM,
	sc *spScope,
	grp *pb.Group,
	legId uint64,
) error {
	leg := grpLegOf(grp, legId)
	if leg == nil {
		return grpLegChecks(stm, sc, grp, legId)
	}
	rep, err := grpRepair(stm, sc, grp)
	if err != nil {
		return err
	}
	if rep.GetRepStage() == pb.RepStage_REP_STAGE_STARTED &&
		slices.Contains(rep.GetBadLegIdList(), legId) {
		return errPrecondition(
			"leg %d is the bad leg of the repair %q, which is %s: the "+
				"finish frees it, so the forced start of group %d may not "+
				"name it", legId, grp.GetRepName(), rep.GetRepStage(),
			grp.GetGrpId())
	}
	migrName, migr, err := grpMigration(stm, sc, grp)
	if err != nil {
		return err
	}
	if migr.GetState() == pb.MigrState_MIGR_STATE_WHOLE &&
		legHoldsSide(leg, migr.GetSrcSideId()) {
		return errPrecondition(
			"leg %d is the leg the migration %q moved, which is %s: it "+
				"left the mirror and the finish frees it, so the forced "+
				"start of group %d may not name it", legId, migrName,
			migr.GetState(), grp.GetGrpId())
	}
	return nil
}

// grpLegChecks refuses a leg that is no leg of the group: one in neither
// the group's leg_list nor the new leg of its open repair or migration is
// NOT_FOUND; the new leg of an ABORTED repair or migration is
// FAILED_PRECONDITION, since the abort took it out of the group. A
// confirmation of a leg's wipe takes every such leg (ConfirmLegWipe), a
// forced start fewer (forceStartLegChecks).
func grpLegChecks(
	stm etcdutil.STM,
	sc *spScope,
	grp *pb.Group,
	legId uint64,
) error {
	if grpLegOf(grp, legId) != nil {
		return nil
	}
	rep, err := grpRepair(stm, sc, grp)
	if err != nil {
		return err
	}
	for _, leg := range rep.GetNewLegList() {
		if leg.GetLegId() != legId {
			continue
		}
		if rep.GetRepStage() == pb.RepStage_REP_STAGE_ABORTED {
			return errPrecondition(
				"leg %d is the new leg of the repair %q, which is %s: "+
					"the abort took it out of group %d, so the forced "+
					"start may not name it", legId,
				grp.GetRepName(), rep.GetRepStage(), grp.GetGrpId())
		}
		return nil
	}
	migrName, migr, err := grpMigration(stm, sc, grp)
	if err != nil {
		return err
	}
	if migr != nil && migr.GetNewLeg().GetLegId() == legId {
		if migr.GetState() == pb.MigrState_MIGR_STATE_ABORTED {
			return errPrecondition(
				"leg %d is the new leg of the migration %q, which is %s: "+
					"the abort took it out of group %d, so the forced "+
					"start may not name it", legId, migrName,
				migr.GetState(), grp.GetGrpId())
		}
		return nil
	}
	return errNotFound(
		"leg %d is neither in the leg_list of group %d nor the new leg of "+
			"its repair or migration", legId, grp.GetGrpId())
}

// checkForcedStartSafe is ForceStartGroup's loss guard between its two
// phases (AG1, AG3; architecture.md, Repairs, ForceStartGroup). The primary's
// agent runs the dry run of this very start (InspectGrp): it reads every
// leg's superblock and asks the mirror's own dry run of the start, so a dry
// run that refuses (a mirror of the group runs on the primary, the mirror
// refuses the start) refuses the call, and so does every refusal of its list
// the request's overrides do not pass (OLDER_LEG: a leg the start leaves out
// holds newer data; COPY_TARGET: a leg it is given is a copy that may not
// have ended). Then, at once under one deadline (readGuard), every other
// cntlr of the pool is read, and the primary runs the dry run of every
// carried mark: every other cntlr must prove it holds no mirror of the group
// (othersRefusal): a deposed primary that still holds one would write the
// legs' superblocks beside the forced start; and every carried mark must
// pass its own dry run and the same proof for its group (carriedRefusal),
// since the write makes it act at the new term. A primary that does not
// answer the call's own dry run is FAILED_PRECONDITION, as DeleteClone's
// hydration check answers one (AG3): its silence proves nothing about the
// legs.
func checkForcedStartSafe(
	ctx context.Context,
	plan forceStartPlan,
	grpId uint64,
	legId uint64,
	extra []uint64,
	overrides []pb.ForcedStartOverride,
) error {
	tgt := plan.tgt
	reply, err := inspectGrp(ctx, tgt, grpId, legId, extra, overrides)
	if err != nil {
		return errPrecondition(
			"group %d: the forced start is not proven safe, controller "+
				"node %q did not answer its dry run: %v", grpId,
			tgt.AddrPort, err)
	}
	if err := dryRunRefusal(grpId, reply.GetDryRun(), overrides); err != nil {
		return err
	}
	reads := readGuard(ctx, tgt, plan.others, plan.carried)
	if err := othersRefusal(reads.others, plan.term, grpId); err != nil {
		return err
	}
	return carriedRefusal(reads, plan.term)
}

// otherRead is one other cntlr's report, as the loss guard read it, or the
// error of the read.
type otherRead struct {
	tgt    grpReportTarget
	report *pb.GetCntlrInfoReply
	err    error
}

// carriedRead is the primary's dry run of one carried mark, as the loss
// guard read it, or the error of the call.
type carriedRead struct {
	mark  carriedMark
	reply *pb.InspectGrpReply
	err   error
}

// guardReads is what the loss guard reads at once after the call's own dry
// run: the other cntlrs' reports, in their order, and the primary's dry
// runs of the carried marks, in theirs.
type guardReads struct {
	others  []otherRead
	carried []carriedRead
}

// readGuard makes the loss guard's reads at once, each in a goroutine of its
// own, under one deadline of common.DefaultGatewayAgentTimeout seconds: one
// GetCntlrInfo to each of others, and one InspectGrp to the primary tgt for
// each carried mark, with that mark's legs and overrides. A controller node
// that does not answer so costs the call one budget, however many there are.
func readGuard(
	ctx context.Context,
	tgt grpReportTarget,
	others []grpReportTarget,
	carried []carriedMark,
) guardReads {
	ctx, cancel := context.WithTimeout(ctx,
		common.DefaultGatewayAgentTimeout*time.Second)
	defer cancel()
	reads := guardReads{
		others:  make([]otherRead, len(others)),
		carried: make([]carriedRead, len(carried)),
	}
	var wg sync.WaitGroup
	for idx, other := range others {
		wg.Go(func() {
			report, err := readCntlrInfo(ctx, other)
			reads.others[idx] = otherRead{tgt: other, report: report, err: err}
		})
	}
	for idx, c := range carried {
		wg.Go(func() {
			reply, err := inspectGrp(ctx, tgt, c.grpId, c.legId, c.extra,
				c.overrides)
			reads.carried[idx] = carriedRead{mark: c, reply: reply, err: err}
		})
	}
	wg.Wait()
	return reads
}

// othersRefusal judges the reports of the pool's cntlrs but the primary for
// the group, in their order: each one's report (GetCntlrInfo) must prove
// that it holds no mirror of the group (otherCntlrRefusal). An agent that
// does not answer, a call that ends Unavailable or DEADLINE_EXCEEDED, is
// passed over: such a node is down or cut off, and the term the forced start
// gives the primary fences the legs against it. Any other error of the call
// is an agent's refusal, which proves nothing, and refuses the start.
func othersRefusal(reads []otherRead, term uint64, grpId uint64) error {
	for _, read := range reads {
		if read.err != nil {
			if agentSilent(read.err) {
				continue
			}
			return errPrecondition(
				"group %d: the forced start is not proven safe, cntlr %d "+
					"on controller node %q refused the read of its report: "+
					"%v", grpId, read.tgt.CntlrId, read.tgt.AddrPort, read.err)
		}
		if err := otherCntlrRefusal(grpId, read.tgt, read.report,
			term); err != nil {
			return err
		}
	}
	return nil
}

// carriedRefusal judges every carried mark, in order, from the loss guard's
// reads: the primary's dry run of the mark (a call that failed is its
// refusal; else dryRunRefusal with the mark's overrides), then the other
// cntlrs' reports for its group (othersRefusal). The first that refuses
// refuses the call (errCarriedMark).
func carriedRefusal(reads guardReads, term uint64) error {
	for _, read := range reads.carried {
		c := read.mark
		var refusal error
		if read.err != nil {
			refusal = fmt.Errorf("the primary did not answer the mark's dry "+
				"run: %v", read.err)
		} else {
			refusal = dryRunRefusal(c.grpId, read.reply.GetDryRun(),
				c.overrides)
		}
		if refusal == nil {
			refusal = othersRefusal(reads.others, term, c.grpId)
		}
		if refusal != nil {
			return errCarriedMark(c, refusal)
		}
	}
	return nil
}

// agentSilent reports whether an agent call's error says the agent did not
// answer: the connection failed (Unavailable) or the call's time ran out
// (DEADLINE_EXCEEDED).
func agentSilent(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	return false
}

// otherCntlrRefusal judges one other cntlr's report for the loss guard. It
// proves the cntlr holds no mirror of the group only when the agent answers
// code OK (a rejection carries no observation, and a leftover may be the
// group's mirror, which has no row), holds an observation of the cntlr,
// holds a request at or above the pool's term (one below it may still make
// the cntlr the primary of an older term), reports no stack its sweep left
// (stack_left: a mirror among it would hold no row), and reports no mirror of
// the group in a state that may still write its legs (mirrorPresent). The
// first that fails is FAILED_PRECONDITION.
func otherCntlrRefusal(
	grpId uint64,
	other grpReportTarget,
	report *pb.GetCntlrInfoReply,
	term uint64,
) error {
	unproven := func(why string, args ...any) error {
		return errPrecondition("group %d: the forced start is not proven "+
			"safe, cntlr %d on controller node %q: "+why,
			append([]any{grpId, other.CntlrId, other.AddrPort}, args...)...)
	}
	info := report.GetCntlrInfo()
	switch {
	case report.GetAgentReply().GetCode() != 0:
		return unproven("its agent answers code %d: %s",
			report.GetAgentReply().GetCode(),
			common.CutRowText(report.GetAgentReply().GetDetails()))
	case report.GetObsStamp().GetObsTime() == nil:
		return unproven("its agent holds no observation of the cntlr yet")
	case report.GetRevision() < term:
		return unproven("its agent holds the request of revision %d, "+
			"below the pool's term %d", report.GetRevision(), term)
	case info.GetStackLeft():
		return unproven("its sweep left a stack of the cntlr, which may " +
			"hold a mirror of the group")
	case mirrorPresent(info.GetGrpIdToMirrorInfo()[grpId]):
		return errPrecondition(
			"group %d: cntlr %d on controller node %q reports a "+
				"mirror of the group; it must be gone before a forced "+
				"start", grpId, other.CntlrId, other.AddrPort)
	}
	return nil
}

// dryRunRefusal is the refusal a dry run of a forced start gives (the agent's
// ForcedStartDryRun): its refusal no override passes, then the first refusal
// of its list that overrides do not name; nil when it has none.
func dryRunRefusal(
	grpId uint64,
	dry *pb.ForcedStartDryRun,
	overrides []pb.ForcedStartOverride,
) error {
	if text := dry.GetRefusal(); text != "" {
		return errPrecondition("group %d: the forced start is refused: %s",
			grpId, text)
	}
	for _, refusal := range dry.GetRefusalList() {
		if slices.Contains(overrides, refusal.GetOverride()) {
			continue
		}
		return errPrecondition(
			"group %d: the forced start is refused: %s; the override %s "+
				"passes it", grpId, refusal.GetText(), refusal.GetOverride())
	}
	return nil
}

// mirrorPresent reports whether a cntlr's report holds a mirror of a group
// in a state that may still write its legs: any state but none, stopped and
// deleting.
func mirrorPresent(mirror *pb.MirrorInfo) bool {
	switch mirror.GetState() {
	case pb.MirrorState_MIRROR_STATE_NONE,
		pb.MirrorState_MIRROR_STATE_STOPPED,
		pb.MirrorState_MIRROR_STATE_DELETING:
		return false
	}
	return true
}

// mirrorRuns reports whether a primary's report holds a mirror of a group in
// a state in which it runs on its legs, as the cn agent's inspectMirrorRuns
// reads the mirror's states: starting, running and stopping. A mirror that
// is starting was given its legs and is seconds from running, so it counts
// as running. No entry, stopped, frozen and deleting are not running. The
// forced cancel of a migration refuses on it (forceCancelProof).
func mirrorRuns(mirror *pb.MirrorInfo) bool {
	switch mirror.GetState() {
	case pb.MirrorState_MIRROR_STATE_STARTING,
		pb.MirrorState_MIRROR_STATE_RUNNING,
		pb.MirrorState_MIRROR_STATE_STOPPING:
		return true
	}
	return false
}

// inspectGrp is one InspectGrp to a cntlr's agent, outside any STM (AG1): its
// mirror of the group, each member's superblock read and, with a leg, the
// dry run of a forced start from that leg and the further legs with the
// overrides given.
func inspectGrp(
	ctx context.Context,
	tgt grpReportTarget,
	grpId uint64,
	legId uint64,
	extra []uint64,
	overrides []pb.ForcedStartOverride,
) (*pb.InspectGrpReply, error) {
	var reply *pb.InspectGrpReply
	err := withCnAgent(ctx, tgt.AddrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			var err error
			reply, err = client.InspectGrp(ctx, &pb.InspectGrpRequest{
				ClusterId:      tgt.ClusterId,
				CnId:           tgt.CnId,
				SpId:           tgt.SpId,
				CntlrId:        tgt.CntlrId,
				GrpId:          grpId,
				LegId:          legId,
				OverrideList:   overrides,
				ExtraLegIdList: extra,
			})
			return err
		})
	if err != nil {
		return nil, err
	}
	return reply, nil
}

// grpPrimaryTarget is the pool's primary cntlr and its CN, whose agent the
// calls on a group ask (FinishRepair, ForceStartGroup, ConfirmLegWipe,
// InspectGroup), inside the caller's snapshot. A pool with no primary is
// FAILED_PRECONDITION, the message's why, a format with the group's id,
// saying what the primary was wanted for; a primary whose CN is missing is
// ABORTED.
func grpPrimaryTarget(
	stm etcdutil.STM,
	sc *spScope,
	spName string,
	grpId uint64,
	why string,
) (grpReportTarget, error) {
	tgt, ok, err := primaryTarget(stm, sc)
	if err != nil {
		return grpReportTarget{}, err
	}
	if !ok {
		return grpReportTarget{}, errPrecondition(
			"storage pool %q has no primary cntlr "+why, spName, grpId)
	}
	return tgt, nil
}

// primaryTarget is the pool's primary cntlr and its CN inside the caller's
// snapshot, false for a pool with no primary; a primary whose CN is missing
// is ABORTED.
func primaryTarget(
	stm etcdutil.STM,
	sc *spScope,
) (grpReportTarget, bool, error) {
	cntlrs, err := loadCntlrs(stm, sc.Cid, sc.Conf)
	if err != nil {
		return grpReportTarget{}, false, err
	}
	cntlrId, cntlr, ok := primaryCntlr(sc.Conf, cntlrs)
	if !ok {
		return grpReportTarget{}, false, nil
	}
	tgt, err := cntlrTarget(stm, sc, cntlrId, cntlr)
	if err != nil {
		return grpReportTarget{}, false, err
	}
	return tgt, true, nil
}

// cntlrTargets is every cntlr of the pool but skip, with its CN, inside the
// caller's snapshot, in cntlr_id_list order.
func cntlrTargets(
	stm etcdutil.STM,
	sc *spScope,
	skip uint64,
) ([]grpReportTarget, error) {
	cntlrs, err := loadCntlrs(stm, sc.Cid, sc.Conf)
	if err != nil {
		return nil, err
	}
	var out []grpReportTarget
	for idx, cntlr := range cntlrs {
		cntlrId := sc.Conf.GetCntlrIdList()[idx]
		if cntlrId == skip {
			continue
		}
		tgt, err := cntlrTarget(stm, sc, cntlrId, cntlr)
		if err != nil {
			return nil, err
		}
		out = append(out, tgt)
	}
	return out, nil
}

// cntlrTarget is one cntlr's report target. A live cntlr names its CN, and
// DeleteControllerNode refuses a CN that hosts one, so the CN's absence is a
// lost invariant key (architecture.md, UNEXPECTED_ERROR → `ABORTED`).
func cntlrTarget(
	stm etcdutil.STM,
	sc *spScope,
	cntlrId uint64,
	cntlr *pb.Cntlr,
) (grpReportTarget, error) {
	cn := &pb.CnConf{}
	cnKey := model.CnConfKey(sc.Cid, cntlr.GetAddrPort())
	if !stm.Get(cnKey, cn) {
		return grpReportTarget{}, errAborted(
			"cn_conf key %q is missing", cnKey)
	}
	return grpReportTarget{
		ClusterId: sc.Cid,
		SpId:      sc.SpId(),
		CntlrId:   cntlrId,
		CnId:      cn.GetCnId(),
		AddrPort:  cntlr.GetAddrPort(),
	}, nil
}

// ConfirmLegWipe is the ConfirmLegWipe of architecture.md, Repairs: a
// person's confirmation of the wipe of a leg the lineage rule holds. A leg
// whose superblock carries the record of a forced start the mirror's running
// lineage does not descend from is held by the primary — neither added nor
// re-added — and reported in its held_leg_list with that record; with the
// confirmation of exactly that record in the group (Group.lineage_ok_list),
// the primary removes the leg from the mirror and adds it back with wipe, so
// it copies in full from the mirror.
//
// It is two-phase (AG4). The pure checks come first: the names, and a
// non-zero group, leg and forced term. The planning snapshot makes the
// refusals of architecture.md, Repairs, behind openSp's resolution, deleting
// gate and token: the group's look-up, the leg — a leg of its leg_list or
// the new leg of its open repair or migration, NOT_FOUND otherwise, and
// FAILED_PRECONDITION for the new leg of an ABORTED one (grpLegChecks) — and
// the primary. Outside any STM the primary's latest report must list the leg
// held by exactly the record the request names, so a person confirms what
// the primary reports and nothing else; an agent that does not answer is
// FAILED_PRECONDITION (AG3). model.ConfirmLegWipe, the deciding STM, makes
// its own checks again, the token first (GW6), and writes the confirmation
// with the revision it commits, which the reply names.
func (s *Server) ConfirmLegWipe(
	ctx context.Context,
	req *pb.ConfirmLegWipeRequest,
) (*pb.ConfirmLegWipeReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if req.GetGrpId() == 0 || req.GetLegId() == 0 {
		return nil, errInvalid("grp_id and leg_id must not be zero")
	}
	if req.GetForcedTerm() == 0 {
		return nil, errInvalid("forced_term must name the forced start " +
			"the primary reports the leg held by")
	}
	var sc *spScope
	var loc grpLocation
	var tgt grpReportTarget
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		sc, err = openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		loc, err = locateGrp(stm, sc, req.GetSpName(), req.GetGrpId())
		if err != nil {
			return err
		}
		if err := grpLegChecks(
			stm, sc, loc.Grp, req.GetLegId()); err != nil {
			return err
		}
		tgt, err = grpPrimaryTarget(stm, sc, req.GetSpName(), req.GetGrpId(),
			"whose report could show the leg of group %d held")
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	report, err := readCntlrInfo(ctx, tgt)
	if err != nil {
		return nil, errPrecondition(
			"leg %d: its hold is not proven, controller node %q did not "+
				"answer: %v", req.GetLegId(), tgt.AddrPort, err)
	}
	if !legHeld(report.GetCntlrInfo(), req) {
		return nil, errPrecondition(
			"the primary's latest report does not hold leg %d of group %d "+
				"by the forced start of term %d, generation %d: confirm "+
				"the record its held_leg_list names",
			req.GetLegId(), req.GetGrpId(), req.GetForcedTerm(),
			req.GetForcedGeneration())
	}
	revision, err := model.ConfirmLegWipe(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		req.GetSpRev().GetRevision(), loc.Slice.SliceId, req.GetGrpId(),
		req.GetLegId(), req.GetForcedTerm(), req.GetForcedGeneration(),
	)
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.ConfirmLegWipeReply{
		GrpId:    req.GetGrpId(),
		Revision: revision,
	}, nil
}

// legHeld reports whether a report lists the request's leg of its group held
// by exactly the forced-start record the request names.
func legHeld(info *pb.CntlrInfo, req *pb.ConfirmLegWipeRequest) bool {
	for _, held := range info.GetHeldLegList() {
		if held.GetLegId() == req.GetLegId() &&
			held.GetGrpId() == req.GetGrpId() &&
			held.GetForcedTerm() == req.GetForcedTerm() &&
			held.GetForcedGeneration() == req.GetForcedGeneration() {
			return true
		}
	}
	return false
}

// UpdateGroupOperatorInCharge is the UpdateGroupOperatorInCharge of
// architecture.md, Repairs: the operator_in_charge flag of a group, set to
// take the group's repairs, scrubs and grow withdrawals over from the sp
// worker and cleared to give them back.
//
// The pure checks come first (GW4): the names. The planning snapshot then
// makes the refusals of architecture.md, Repairs, in their order, behind
// openSp's resolution, deleting gate and token: the group's look-up. No level
// gate is among them: the call takes the pool at every level, so that an
// operator sets the flag at a level where reactions stop before lowering it.
// model.SetGrpOperatorInCharge, the deciding STM, makes its own checks again,
// the token first (GW6), and answers a group whose flag already holds the
// request's value with no write. A write of the flag bumps SpRev, as every
// write of a slice does, so a token the caller holds is stale after the call.
func (s *Server) UpdateGroupOperatorInCharge(
	ctx context.Context,
	req *pb.UpdateGroupOperatorInChargeRequest,
) (*pb.UpdateGroupOperatorInChargeReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	var sc *spScope
	var loc grpLocation
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		sc, err = openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		loc, err = locateGrp(stm, sc, req.GetSpName(), req.GetGrpId())
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	err = model.SetGrpOperatorInCharge(
		ctx, s.cli, sc.Cid, sc.Shard(), sc.SpId(), req.GetSpName(),
		req.GetSpRev().GetRevision(), loc.Slice.SliceId, req.GetGrpId(),
		req.GetOperatorInCharge(),
	)
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.UpdateGroupOperatorInChargeReply{GrpId: req.GetGrpId()}, nil
}

// GetRepair is the GetRepair of architecture.md, Repairs: one snapshot reads
// the SpConf and the Repair it lists, so the two agree. It carries no token
// and has no deleting gate (openSpRead): a deleting pool's repairs are still
// read, until the drain deletes them. The reply is the record as stored, its
// stage and abort flag included, which is how an operator watches a repair
// move; InspectGroup shows the new leg's fill.
func (s *Server) GetRepair(
	ctx context.Context,
	req *pb.GetRepairRequest,
) (*pb.GetRepairReply, error) {
	if err := validateRepairRef(
		req.GetClusterName(), req.GetSpName(), req.GetRepName(),
	); err != nil {
		return nil, err
	}
	var rep *pb.Repair
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		rep, err = loadListedRepair(stm, sc, req.GetRepName())
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.GetRepairReply{RepName: req.GetRepName(), Repair: rep}, nil
}

// ListRepairs is the ListRepairs of architecture.md, Repairs: one snapshot
// reads every Repair repair_name_list names, as ListThinDevices reads its
// devices. The list is bounded by the pool's groups, one repair each
// (architecture.md, Cardinality limits), so it is not paged.
func (s *Server) ListRepairs(
	ctx context.Context,
	req *pb.ListRepairsRequest,
) (*pb.ListRepairsReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	var nameToRepair map[string]*pb.Repair
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		nameToRepair = nil
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		names := sc.Conf.GetRepairNameList()
		listed := make(map[string]*pb.Repair, len(names))
		for _, name := range names {
			rep, err := loadListedRepair(stm, sc, name)
			if err != nil {
				return err
			}
			listed[name] = rep
		}
		nameToRepair = listed
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.ListRepairsReply{NameToRepair: nameToRepair}, nil
}

// validateRepairRef is the pure check of a request that addresses an
// existing repair by name: the cluster and pool names and rep_name by the
// common name rule (architecture.md, Common validation). The reserved prefix
// is CreateRepair's alone (validateRepName).
func validateRepairRef(clusterName, spName, repName string) error {
	if err := validateOptionalName("cluster_name", clusterName); err != nil {
		return err
	}
	if err := validateName("sp_name", spName); err != nil {
		return err
	}
	return validateName("rep_name", repName)
}
