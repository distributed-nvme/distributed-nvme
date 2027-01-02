package gateway

import (
	"context"

	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// opInspectGroup names InspectGroup in its errors.
const opInspectGroup = "InspectGroup"

// notInRequest is the read error of a leg the pool's records hold and the
// primary's held request does not, so the agent read nothing of it.
const notInRequest = "not read: the primary's held request does not name " +
	"the leg yet"

// inspectRecords is what InspectGroup's snapshot reads of a group: the
// primary to ask, the pool's revision, each leg's record, in order — the
// group's leg_list, then the new leg of its open repair or migration — the
// first refusal no override passes that ForceStartGroup would answer from
// its planning read for the dry run's legs, nil when it has none, and, for
// the loss guard's reads, the pool's term, the pool's other cntlrs and the
// other groups' standing marks a ForceStartGroup would carry.
type inspectRecords struct {
	tgt          grpReportTarget
	spRevision   uint64
	legIds       []uint64
	legs         map[uint64]*pb.Leg
	startRefusal error
	term         uint64
	others       []grpReportTarget
	carried      []carriedMark
}

// InspectGroup is the InspectGroup of architecture.md, Repairs: a read-only
// look at one group's mirror through its primary, so an operator can choose
// the legs of a forced start: the mirror's state and slots, and every leg's
// superblock as the primary's agent reads and decodes it (term, generation,
// the forced-start record, the member table).
//
// One snapshot resolves the pool with no token and no deleting gate
// (openSpRead), finds the group as ForceStartGroup does (locateGrp), reads
// its legs and the new leg of its open repair or migration, the pool's
// revision and its primary (grpPrimaryTarget); with a leg in the request it
// makes the refusals ForceStartGroup's planning read would make of a start
// from those legs — a pool being deleted, the level, the legs, a disabled
// primary, a carried mark's leg — keeping the first for the dry run instead
// of failing the call (forceStartRefusal, forceStartPrimaryChecks,
// carriedLegsRefusal). The pure checks before the snapshot are the names,
// the legs (forceStartLegList) and the overrides, as ForceStartGroup's
// (validateOverrideList), which only a dry run reads, so a list with no leg
// is INVALID_ARGUMENT. Then two calls to the primary's agent: GetCntlrInfo,
// for each leg's row, the report's stamp and the revision of the request the
// agent holds; and InspectGrp, for the mirror, each member's superblock read
// and, with a leg, the agent's dry run of the start, which asks the
// mirror's own dry run. A transport failure or an agent's error is ABORTED,
// as InspectCntlr's is. When neither the planning refusals nor the agent's
// dry run refuse the start, the loss guard's reads run as ForceStartGroup
// runs them, at once under one deadline (readGuard): the pool's other
// cntlrs, and the dry run of every standing mark the call would carry; their
// refusal is the dry run's (inspectDryRun), so the dry run gives the
// refusal the call would, and it lists the carried groups. Nothing is
// written.
func (s *Server) InspectGroup(
	ctx context.Context,
	req *pb.InspectGroupRequest,
) (*pb.InspectGroupReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateOverrideList(
		"override_list", req.GetOverrideList(),
	); err != nil {
		return nil, err
	}
	if req.GetLegId() == 0 && (len(req.GetOverrideList()) > 0 ||
		len(req.GetExtraLegIdList()) > 0) {
		return nil, errInvalid("override_list or extra_leg_id_list is set " +
			"with no leg_id: only the dry run reads them")
	}
	legs, err := forceStartLegList(req.GetLegId(), req.GetExtraLegIdList())
	if err != nil {
		return nil, err
	}
	var rec inspectRecords
	err = s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		var err error
		rec, err = inspectGroupChecks(stm, req, legs)
		return err
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	var cntlrInfo *pb.GetCntlrInfoReply
	var agentReply *pb.InspectGrpReply
	err = withCnAgent(ctx, rec.tgt.AddrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			var err error
			cntlrInfo, err = client.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
				ClusterId: rec.tgt.ClusterId,
				CnId:      rec.tgt.CnId,
				CntlrPointer: &pb.CntlrPointer{
					SpId:    rec.tgt.SpId,
					CntlrId: rec.tgt.CntlrId,
				},
			})
			if err != nil {
				return err
			}
			agentReply, err = client.InspectGrp(ctx, &pb.InspectGrpRequest{
				ClusterId:      rec.tgt.ClusterId,
				CnId:           rec.tgt.CnId,
				SpId:           rec.tgt.SpId,
				CntlrId:        rec.tgt.CntlrId,
				GrpId:          req.GetGrpId(),
				LegId:          req.GetLegId(),
				OverrideList:   req.GetOverrideList(),
				ExtraLegIdList: req.GetExtraLegIdList(),
			})
			return err
		})
	if err != nil {
		return nil, errAborted("%s: controller node %q: %v",
			opInspectGroup, rec.tgt.AddrPort, err)
	}
	info := cntlrInfo.GetCntlrInfo()
	mirror := agentReply.GetMirror()
	if mirror == nil {
		mirror = info.GetGrpIdToMirrorInfo()[req.GetGrpId()]
	}
	reply := &pb.InspectGroupReply{
		GrpId:           req.GetGrpId(),
		CntlrId:         rec.tgt.CntlrId,
		ObsStamp:        cntlrInfo.GetObsStamp(),
		AppliedRevision: cntlrInfo.GetRevision(),
		SpRevision:      rec.spRevision,
		Mirror:          mirror,
	}
	members := make(map[uint64]*pb.InspectedMember)
	for _, member := range agentReply.GetMemberList() {
		members[member.GetLegId()] = member
	}
	for _, legId := range rec.legIds {
		member := members[legId]
		if member == nil {
			member = &pb.InspectedMember{
				LegId: legId, ReadError: notInRequest}
		}
		leg := &pb.InspectedLeg{
			Member: member,
			Row:    info.GetLegIdToLeg()[legId],
		}
		record := rec.legs[legId]
		leg.LegErrEpoch = record.GetErrEpoch()
		if sides := record.GetSideList(); len(sides) > 0 {
			leg.AddrPort = sides[0].GetAddrPort()
			leg.SideErrEpoch = sides[0].GetErrEpoch()
		}
		reply.LegList = append(reply.LegList, leg)
	}
	if req.GetLegId() == 0 {
		return reply, nil
	}
	reply.DryRun = inspectDryRun(ctx, rec, req, agentReply.GetDryRun())
	return reply, nil
}

// inspectDryRun is InspectGroup's dry run from the agent's (agentDry) and
// the gateway's own refusals, in ForceStartGroup's order: the first refusal
// its planning read would make that no override passes; else the agent's
// dry run when it refuses the start (dryRunRefusal); else the refusal of
// the loss guard's reads (readGuard): the other cntlrs' reports for the
// group (othersRefusal), then the carried marks (carriedRefusal). A gateway
// refusal is the dry run's refusal, whole, word for word the call's, with
// the agent's findings beside it: its list of refusals an override passes,
// the legs the start would keep, the legs the mirror refuses by name, and
// the legs it leaves out. The agent's dry run stands otherwise. Either way
// the dry run lists the groups whose standing marks the call would carry.
func inspectDryRun(
	ctx context.Context,
	rec inspectRecords,
	req *pb.InspectGroupRequest,
	agentDry *pb.ForcedStartDryRun,
) *pb.ForcedStartDryRun {
	refusal := rec.startRefusal
	if refusal == nil && dryRunRefusal(req.GetGrpId(), agentDry,
		req.GetOverrideList()) == nil {
		reads := readGuard(ctx, rec.tgt, rec.others, rec.carried)
		refusal = othersRefusal(reads.others, rec.term, req.GetGrpId())
		if refusal == nil {
			refusal = carriedRefusal(reads, rec.term)
		}
	}
	dry := &pb.ForcedStartDryRun{}
	if agentDry != nil {
		dry = proto.Clone(agentDry).(*pb.ForcedStartDryRun)
	}
	if refusal != nil {
		dry = &pb.ForcedStartDryRun{
			Refusal:          status.Convert(refusal).Message(),
			RefusalList:      agentDry.GetRefusalList(),
			LeftOutLegIdList: agentDry.GetLeftOutLegIdList(),
			KeptLegIdList:    agentDry.GetKeptLegIdList(),
			RefusedLegList:   agentDry.GetRefusedLegList(),
		}
	}
	dry.CarriedGrpIdList = carriedIds(rec.carried)
	return dry
}

// inspectGroupChecks is InspectGroup's snapshot read (InspectGroup).
func inspectGroupChecks(
	stm etcdutil.STM,
	req *pb.InspectGroupRequest,
	legs []uint64,
) (inspectRecords, error) {
	spName := req.GetSpName()
	sc, err := openSpRead(stm, req.GetClusterName(), spName)
	if err != nil {
		return inspectRecords{}, err
	}
	loc, err := locateGrp(stm, sc, spName, req.GetGrpId())
	if err != nil {
		return inspectRecords{}, err
	}
	grp := loc.Grp
	rec := inspectRecords{legs: make(map[uint64]*pb.Leg)}
	revKey := model.SpRevKey(sc.Shard(), sc.Cid, sc.SpId())
	spRev := &pb.SpRev{}
	if stm.Get(revKey, spRev) {
		rec.spRevision = spRev.GetRevision()
	}
	add := func(leg *pb.Leg) {
		rec.legIds = append(rec.legIds, leg.GetLegId())
		rec.legs[leg.GetLegId()] = leg
	}
	for _, leg := range grp.GetLegList() {
		add(leg)
	}
	rep, err := grpRepair(stm, sc, grp)
	if err != nil {
		return inspectRecords{}, err
	}
	if rep != nil && rep.GetRepStage() != pb.RepStage_REP_STAGE_ABORTED {
		for _, leg := range rep.GetNewLegList() {
			add(leg)
		}
	}
	_, migr, err := grpMigration(stm, sc, grp)
	if err != nil {
		return inspectRecords{}, err
	}
	if migr != nil && migr.GetState() != pb.MigrState_MIGR_STATE_ABORTED {
		add(migr.GetNewLeg())
	}
	rec.tgt, err = grpPrimaryTarget(stm, sc, spName, req.GetGrpId(),
		"whose agent could read the legs of group %d")
	if err != nil {
		return inspectRecords{}, err
	}
	if len(legs) > 0 {
		rec.startRefusal = forceStartRefusal(stm, sc, loc, spName, legs)
		if rec.startRefusal == nil {
			rec.term, rec.startRefusal = forceStartPrimaryChecks(
				stm, sc, rec.tgt)
		}
		rec.others, err = cntlrTargets(stm, sc, rec.tgt.CntlrId)
		if err != nil {
			return inspectRecords{}, err
		}
		rec.carried, err = carriedMarks(stm, sc, req.GetGrpId())
		if err != nil {
			return inspectRecords{}, err
		}
		if rec.startRefusal == nil {
			rec.startRefusal = carriedLegsRefusal(stm, sc, rec.carried)
		}
	}
	return rec, nil
}

// forceStartRefusal is the first refusal no override passes that
// ForceStartGroup's planning read (forceStartChecks) would make of a start
// from legs, after the resolution InspectGroup has made: a pool being
// deleted, the level that builds no mirror, and each leg
// (forceStartLegChecks), nil when it makes none. Its caller then makes the
// primary's (forceStartPrimaryChecks).
func forceStartRefusal(
	stm etcdutil.STM,
	sc *spScope,
	loc grpLocation,
	spName string,
	legs []uint64,
) error {
	if sc.Conf.GetDeleting() {
		return errPrecondition("storage pool %q is being deleted", spName)
	}
	if level := sc.Conf.GetSpLevel(); level >= pb.SpLevel_SP_LEVEL_NO_MIRROR {
		return errPrecondition(
			"storage pool %q is at %s, where no mirror is built",
			spName, level)
	}
	for _, legId := range legs {
		if err := forceStartLegChecks(stm, sc, loc.Grp, legId); err != nil {
			return err
		}
	}
	return nil
}
