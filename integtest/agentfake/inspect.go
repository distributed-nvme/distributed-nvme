package agentfake

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// InspectGrp (dnv-worker.md, Integration test plan, The fake agent)
// ---------------------------------------------------------------------------

// The read errors of a member whose superblock the fake reads nothing of.
const (
	readErrNotServing = "not read: the cntlr builds no stack at the term"
	readErrNotRead    = "not read: "
)

// InspectGrp answers the inspect of one group as the primary's cn agent
// does, from the cntlr's last accepted request and its derived reading
// (cntlrReadingLocked): the group's mirror reading, absent when no mirror
// of the group is there; one member per leg of the group's leg_list and
// per joining leg, each with its superblock read (inspectMembers); and,
// with a leg in the request, the dry run of a forced start from that leg
// and the further legs (forcedStartDryRun). Its reply carries no code, so
// the levers that answer a code elsewhere answer an error here: the
// Starting lever of the cn or the cntlr Unavailable (dnagent.md SH33), a
// reply_code lever of the cntlr Internal; a cntlr the cn's last syncup
// does not list or that holds no request is NOT_FOUND, one that is no
// primary FAILED_PRECONDITION, and a group its request does not hold
// NOT_FOUND. The cntlr's hang lever holds the call. The call is recorded as
// an info read of the cntlr, and the inspect lever (InspectLever) overrides
// the reply.
func (a *Agent) InspectGrp(
	ctx context.Context, req *pb.InspectGrpRequest,
) (*pb.InspectGrpReply, error) {
	key := CntlrKey(req.GetSpId(), req.GetCntlrId())
	gen, err := a.arrive(ctx, MethodInspectGrp, key, recvInfoRead, req)
	if err != nil {
		return nil, err
	}
	if err := a.hangUnary(ctx, key); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.liveLocked(ctx, gen); err != nil {
		return nil, err
	}
	a.reloadStateLocked(ctx)
	if err := a.startingErrLocked(CnKey, key); err != nil {
		return nil, err
	}
	if code := a.forcedCodeLocked(key); code != 0 {
		return nil, status.Errorf(codes.Internal, "%s code %d",
			detailsForcedCode, code)
	}
	ptr := &pb.CntlrPointer{SpId: req.GetSpId(), CntlrId: req.GetCntlrId()}
	var r *cntlrReading
	if a.cntlrKnownLocked(ptr) {
		r = a.cntlrReadingLocked(key)
	}
	if r == nil {
		return nil, status.Errorf(codes.NotFound,
			"%s holds no stored request", key)
	}
	if !r.primary {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s is not the primary", key)
	}
	var grp *pb.Group
	for _, candidate := range r.groups() {
		if candidate.GetGrpId() == req.GetGrpId() {
			grp = candidate
		}
	}
	if grp == nil {
		return nil, status.Errorf(codes.NotFound,
			"%s holds no group %d", key, req.GetGrpId())
	}
	var lever InspectLever
	if r.ob != nil {
		lever = r.ob.Inspect[grp.GetGrpId()]
	}
	reply := &pb.InspectGrpReply{
		MemberList: r.inspectMembers(grp, lever),
		Mirror:     r.mirrors[grp.GetGrpId()],
	}
	if req.GetLegId() != 0 {
		reply.DryRun = r.forcedStartDryRun(grp, reply.GetMemberList(),
			req, lever)
	}
	return reply, nil
}

// joinerRole is a joining leg's role: leaving under its record's abort
// flag, joining otherwise.
func joinerRole(j joiner) pb.LegRole {
	if j.abort {
		return pb.LegRole_LEG_ROLE_LEAVING
	}
	return pb.LegRole_LEG_ROLE_JOINING
}

// superblockState is the state a superblock's member table gives a leg the
// mirror holds in a slot of state: healthy, removed, or out for every
// other state, a filling leg included, which is not in sync yet.
func superblockState(state pb.MirrorSlotState) pb.SuperblockMemberState {
	switch state {
	case pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY:
		return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY
	case pb.MirrorSlotState_MIRROR_SLOT_STATE_REMOVED:
		return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_REMOVED
	}
	return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_OUT
}

// memberTable is the member table every superblock of the group carries:
// the slots of the group's mirror reading, or, with no mirror there, each
// leg of its leg_list healthy in its slot by its place in the list.
func (r *cntlrReading) memberTable(
	grp *pb.Group,
) []*pb.LegSuperblock_Member {
	var table []*pb.LegSuperblock_Member
	if mirror := r.mirrors[grp.GetGrpId()]; mirror != nil {
		for _, s := range mirror.GetSlotList() {
			if s.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_EMPTY {
				continue
			}
			table = append(table, &pb.LegSuperblock_Member{
				Slot:    s.GetSlot(),
				LegUuid: s.GetUuid(),
				State:   superblockState(s.GetState()),
			})
		}
		return table
	}
	for idx, leg := range grp.GetLegList() {
		table = append(table, &pb.LegSuperblock_Member{
			Slot:    uint32(idx),
			LegUuid: r.legUuid(leg),
			State:   pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY,
		})
	}
	return table
}

// inspectMembers derives the members of one group's inspect: each leg of
// its leg_list, then each joining leg (a repair's or a migration's new
// leg) with the leg it takes the place of. A leg is available while the
// primary holds it attached at a level that keeps legs (legState), and its
// superblock is then read: the group's array UUID
// (DnvUuid("dnv-grp", cluster, pool, group)), the leg's UUID, the
// request's term at generation 1, as the mirror reading carries them, the
// group's member table (memberTable), and a forced-start record when the
// group's forced-start mark carries the request's term, or when the
// held_legs lever holds the leg in the group. A member's lever
// (MemberLever) overrides what it names.
func (r *cntlrReading) inspectMembers(
	grp *pb.Group, lever InspectLever,
) []*pb.InspectedMember {
	type entry struct {
		leg      *pb.Leg
		role     pb.LegRole
		replaces uint64
	}
	var entries []entry
	for _, leg := range grp.GetLegList() {
		entries = append(entries, entry{leg: leg,
			role: pb.LegRole_LEG_ROLE_MEMBER})
	}
	for _, j := range r.joiners[grp.GetGrpId()] {
		entries = append(entries, entry{leg: j.leg, role: joinerRole(j),
			replaces: j.replaces})
	}
	ptr := r.req.GetCntlrPointer()
	arrayUuid := common.DnvUuid("dnv-grp", r.req.GetClusterId(),
		ptr.GetSpId(), grp.GetGrpId())
	table := r.memberTable(grp)
	forcedMark := grp.GetForcedStart() != nil &&
		grp.GetForcedStart().GetRevision() == r.req.GetTerm()
	var members []*pb.InspectedMember
	for _, e := range entries {
		legId := e.leg.GetLegId()
		state := r.states[legId]
		member := &pb.InspectedMember{
			LegId:         legId,
			Role:          e.role,
			ReplacesLegId: e.replaces,
		}
		switch {
		case !r.serving:
			member.ReadError = readErrNotServing
		case !r.keepsLegs():
			member.ReadError = readErrNotRead + detailsLevelSuppresses
		case !state.attached:
			member.ReadError = readErrNotRead + state.base.details
		default:
			member.Available = true
			member.HasSuperblock = true
		}
		sb := &pb.LegSuperblock{
			ArrayUuid:  arrayUuid,
			LegUuid:    r.legUuid(e.leg),
			Term:       r.req.GetTerm(),
			Generation: 1,
			MemberList: table,
		}
		if forcedMark {
			sb.ForcedTerm, sb.ForcedGeneration = r.req.GetTerm(), 1
		}
		if r.ob != nil {
			for _, h := range r.ob.HeldLegs {
				if h.LegId == legId && h.GrpId == grp.GetGrpId() {
					sb.ForcedTerm = h.ForcedTerm
					sb.ForcedGeneration = h.ForcedGeneration
				}
			}
		}
		if m, ok := lever.Members[legId]; ok {
			if m.Available != nil {
				member.Available = *m.Available
			}
			if m.ReadError != nil {
				member.ReadError = *m.ReadError
			}
			if m.HasSuperblock != nil {
				member.HasSuperblock = *m.HasSuperblock
			}
			if m.Term != nil {
				sb.Term = *m.Term
			}
			if m.Generation != nil {
				sb.Generation = *m.Generation
			}
			if m.OrderlyStop != nil {
				sb.OrderlyStop = *m.OrderlyStop
			}
			if m.ForcedTerm != nil {
				sb.ForcedTerm = *m.ForcedTerm
			}
			if m.ForcedGeneration != nil {
				sb.ForcedGeneration = *m.ForcedGeneration
			}
		}
		sb.Forced = sb.GetForcedTerm() != 0
		if member.GetHasSuperblock() {
			member.Superblock = sb
		}
		members = append(members, member)
	}
	return members
}

// sbKey is the order of two superblocks' keys: term, then generation.
func sbKey(a, b *pb.LegSuperblock) int {
	if c := cmp.Compare(a.GetTerm(), b.GetTerm()); c != 0 {
		return c
	}
	return cmp.Compare(a.GetGeneration(), b.GetGeneration())
}

// tableState is the state a superblock's member table gives the leg whose
// UUID is uuid, SUPERBLOCK_MEMBER_STATE_EMPTY when it names none.
func tableState(
	sb *pb.LegSuperblock, uuid string,
) pb.SuperblockMemberState {
	for _, m := range sb.GetMemberList() {
		if m.GetLegUuid() == uuid {
			return m.GetState()
		}
	}
	return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_EMPTY
}

// forcedStartDryRun derives what a forced start of the group from the
// request's leg and further legs would do, from the members' reads
// (inspectMembers); the mirror's dry run, which the cn agent asks, is
// modelled by the newest given superblock: the given legs it calls healthy
// are the legs the start keeps (kept_leg_id_list), and it refuses no leg
// by name. Its refusal, which no
// override passes, is the first of: the group's mirror runs on the primary,
// which leaves a mark waiting while it runs; a given leg is no member of
// the group; a given leg's superblock is not read. Its refusal_list holds,
// in that order, COPY_TARGET for each given leg that joins the group, and
// OLDER_LEG for each leg the start leaves out whose superblock is newer
// (term, then generation) than every given leg's, or that is not read (a
// slot of it not read too) while a given leg's superblock holds itself out
// and that leg healthy; each is
// marked overridden when the request's override_list names its kind. Every
// member the start is not given is left out. The inspect lever's Refusal
// and RefusalList replace the derived ones.
func (r *cntlrReading) forcedStartDryRun(
	grp *pb.Group,
	members []*pb.InspectedMember,
	req *pb.InspectGrpRequest,
	lever InspectLever,
) *pb.ForcedStartDryRun {
	given := append([]uint64{req.GetLegId()}, req.GetExtraLegIdList()...)
	byLeg := make(map[uint64]*pb.InspectedMember, len(members))
	for _, m := range members {
		byLeg[m.GetLegId()] = m
	}
	dry := &pb.ForcedStartDryRun{}
	if r.mirrorRuns(grp.GetGrpId()) {
		dry.Refusal = fmt.Sprintf("the mirror of group %d runs on the "+
			"primary, which leaves a forced start waiting while it runs",
			grp.GetGrpId())
	}
	for _, legId := range given {
		m := byLeg[legId]
		switch {
		case dry.GetRefusal() != "":
		case m == nil:
			dry.Refusal = fmt.Sprintf("leg %d is no member of group %d",
				legId, grp.GetGrpId())
		case !m.GetHasSuperblock():
			dry.Refusal = fmt.Sprintf("the superblock of leg %d is not "+
				"read: %s", legId, m.GetReadError())
		}
	}
	type found struct {
		kind pb.ForcedStartOverride
		text string
	}
	var list []found
	for _, legId := range given {
		if m := byLeg[legId]; m != nil &&
			m.GetRole() != pb.LegRole_LEG_ROLE_MEMBER {
			list = append(list, found{
				kind: pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
				text: fmt.Sprintf("leg %d is the new leg of the group's "+
					"open repair or migration: its copy may not have "+
					"ended", legId),
			})
		}
	}
	var newest *pb.LegSuperblock
	for _, legId := range given {
		if sb := byLeg[legId].GetSuperblock(); sb != nil &&
			(newest == nil || sbKey(sb, newest) > 0) {
			newest = sb
		}
	}
	for _, m := range members {
		if slices.Contains(given, m.GetLegId()) {
			continue
		}
		dry.LeftOutLegIdList = append(dry.LeftOutLegIdList, m.GetLegId())
		sb := m.GetSuperblock()
		if sb != nil && newest != nil && sbKey(sb, newest) > 0 {
			list = append(list, found{
				kind: pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
				text: fmt.Sprintf("leg %d, which the start leaves out, "+
					"holds a newer superblock (term %d, generation %d) "+
					"than every leg it is given", m.GetLegId(),
					sb.GetTerm(), sb.GetGeneration()),
			})
			continue
		}
		// A slot not read may hold a newer superblock than the one read.
		if sb != nil && m.GetReadError() == "" {
			continue
		}
		var leftUuid string
		for _, e := range slices.Concat(grp.GetLegList(),
			r.joinerLegs(grp.GetGrpId())) {
			if e.GetLegId() == m.GetLegId() {
				leftUuid = r.legUuid(e)
			}
		}
		for _, legId := range given {
			gsb := byLeg[legId].GetSuperblock()
			if gsb != nil && tableState(gsb, gsb.GetLegUuid()) ==
				pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_OUT &&
				tableState(gsb, leftUuid) ==
					pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY {
				list = append(list, found{
					kind: pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
					text: fmt.Sprintf("leg %d, which the start leaves out, "+
						"is not read and was healthy while leg %d was out",
						m.GetLegId(), legId),
				})
				break
			}
		}
	}
	if dry.GetRefusal() == "" && newest != nil {
		for _, legId := range given {
			if sb := byLeg[legId].GetSuperblock(); sb != nil &&
				tableState(newest, sb.GetLegUuid()) ==
					pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY {
				dry.KeptLegIdList = append(dry.KeptLegIdList, legId)
			}
		}
	}
	if lever.Refusal != nil {
		dry.Refusal = *lever.Refusal
	}
	if lever.RefusalList != nil {
		list = nil
		for _, ref := range lever.RefusalList {
			list = append(list, found{kind: ref.Override, text: ref.Text})
		}
	}
	for _, f := range list {
		dry.RefusalList = append(dry.RefusalList, &pb.ForcedStartRefusal{
			Override:   f.kind,
			Text:       f.text,
			Overridden: slices.Contains(req.GetOverrideList(), f.kind),
		})
	}
	return dry
}

// joinerLegs are the joining legs of one group.
func (r *cntlrReading) joinerLegs(grpId uint64) []*pb.Leg {
	var legs []*pb.Leg
	for _, j := range r.joiners[grpId] {
		legs = append(legs, j.leg)
	}
	return legs
}

// namespacesOf is every namespace of the cntlr's request whose volume is
// the thin device tdId, by ns_id.
func (r *cntlrReading) namespacesOf(tdId uint64) map[uint64]*pb.Namespace {
	out := make(map[uint64]*pb.Namespace)
	for _, subsystem := range r.req.GetNqnToSubsystem() {
		for _, ns := range subsystem.GetNsList() {
			if ns.GetTdId() == tdId {
				out[ns.GetNsId()] = ns
			}
		}
	}
	return out
}
