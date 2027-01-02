package plant

import (
	"context"
	"fmt"
	"slices"

	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Repairs, forced starts and the operator's flag (model/repair.go,
// model/forcedstart.go, model/lineage.go)
// ---------------------------------------------------------------------------

// plantedGrp is where findPlantedGrp found a group: its slice as the
// caller's STM read it, its key, and the group.
type plantedGrp struct {
	sliceId uint64
	key     string
	slice   *pb.Slice
	grp     *pb.Group
}

// findPlantedGrp finds the group with grpId in the pool's slices, as the
// gateway looks a group up for a repair. A listed slice whose key is
// missing refuses.
func findPlantedGrp(
	s etcdutil.STM,
	cid uint64,
	target SpRef,
	conf *pb.SpConf,
	grpId uint64,
) (*plantedGrp, error) {
	for _, sliceId := range conf.GetSliceIdList() {
		key := model.SliceKey(cid, target.Id, sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			return nil, fmt.Errorf("%q not found", key)
		}
		for _, grp := range slices.Concat(slice.GetMetaGrpList(),
			slice.GetDataGrpList()) {
			if grp.GetGrpId() == grpId {
				return &plantedGrp{
					sliceId: sliceId, key: key, slice: slice, grp: grp,
				}, nil
			}
		}
	}
	return nil, fmt.Errorf("no group %#x in storage pool %q", grpId,
		target.Name)
}

// put stages the write of the group's slice.
func (g *plantedGrp) put(s etcdutil.STM) {
	s.Put(g.key, g.slice)
}

// nextPlantedLegIdx is 1 + the largest leg_idx of the group's legs: the
// leg_idx CreateRepair gives a fresh new leg.
func nextPlantedLegIdx(grp *pb.Group) uint32 {
	next := uint32(0)
	for _, leg := range grp.GetLegList() {
		if leg.GetLegIdx()+1 > next {
			next = leg.GetLegIdx() + 1
		}
	}
	return next
}

// RepairSpec is one repair to plant, its new leg placed as the caller
// chooses.
type RepairSpec struct {
	Name string
	// Id is the rep_id; 0 takes the pool's next free one.
	Id uint64
	// GrpId is the repaired group and BadLegId the leg of its leg_list the
	// repair replaces.
	GrpId    uint64
	BadLegId uint64
	// LegId and SideId are the new leg's and its side's ids; 0 takes the
	// pool's next free one. Dn is the dn_id that hosts the side, and
	// Provisioned plants the side as the provisioned flip leaves it.
	LegId       uint64
	SideId      uint64
	Dn          uint64
	Provisioned bool
}

// Check refuses a repair no key could be written for.
func (spec RepairSpec) Check() error {
	switch {
	case spec.Name == "":
		return fmt.Errorf("the repair name is empty")
	case spec.GrpId == 0:
		return fmt.Errorf("repair %q: group 0 is never valid", spec.Name)
	case spec.BadLegId == 0:
		return fmt.Errorf("repair %q: bad leg 0 is never valid", spec.Name)
	case spec.Dn == 0:
		return fmt.Errorf("repair %q: the new leg needs a dn", spec.Name)
	}
	return nil
}

// Repair is one planted repair: its ids, its group's slice, its new leg's
// ids and DN, the charge the DN took, the DN's new revision then, and the
// pool revision.
type Repair struct {
	Name       string
	Id         uint64
	GrpId      uint64
	SliceId    uint64
	LegId      uint64
	SideId     uint64
	Addr       string
	ExtCnt     uint64
	DnRevision uint64
	SpRev      uint64
}

// opPutRepair names PutRepair in a refusal of model.TakeSpIds.
const opPutRepair = "PutRepair"

// PutRepair writes one Repair, CREATED with its flag clear, the group's
// rep_name and the SpConf.repair_name_list entry, then bumps SpRev once: the
// records model.CreateRepair writes, with the new leg placed as the spec
// says. The new leg takes the next free leg_idx of the group and charges its
// DN the group's ext_cnt through chargeDn; its ids, the rep_id's first, are
// taken as CreateRepair mints them, and a leg or side id the pool already
// uses is refused.
//
// It refuses a name the pool already holds, a group that has a repair and a
// bad leg not in the group's leg_list, which no create writes. It does not
// apply CreateRepair's other refusals: the library plants whatever shape a
// case needs.
func PutRepair(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec RepairSpec,
) (Repair, error) {
	if err := spec.Check(); err != nil {
		return Repair{}, err
	}
	cid := cl.Id
	var addr string
	if spec.Dn != 0 {
		var err error
		if addr, err = DnAddr(ctx, cli, cl, spec.Dn); err != nil {
			return Repair{}, err
		}
	}
	var out Repair
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Repair{Name: spec.Name, GrpId: spec.GrpId, Addr: addr}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		repKey := model.RepairKey(cid, target.Id, spec.Name)
		if containsName(conf.GetRepairNameList(), spec.Name) ||
			s.Get(repKey, &pb.Repair{}) {
			return fmt.Errorf("repair %q already exists", spec.Name)
		}
		g, err := findPlantedGrp(s, cid, target, conf, spec.GrpId)
		if err != nil {
			return err
		}
		if name := g.grp.GetRepName(); name != "" {
			return fmt.Errorf("group %#x has the repair %q", spec.GrpId, name)
		}
		if !slices.ContainsFunc(g.grp.GetLegList(), func(leg *pb.Leg) bool {
			return leg.GetLegId() == spec.BadLegId
		}) {
			return fmt.Errorf("group %#x has no leg %#x in its leg_list",
				spec.GrpId, spec.BadLegId)
		}
		out.SliceId = g.sliceId
		out.ExtCnt = g.grp.GetExtCnt()
		if out.Id, err = takeId(conf, opPutRepair, spec.Id); err != nil {
			return err
		}
		rep := &pb.Repair{
			RepId:        out.Id,
			GrpId:        spec.GrpId,
			RepStage:     pb.RepStage_REP_STAGE_CREATED,
			BadLegIdList: []uint64{spec.BadLegId},
			SliceId:      out.SliceId,
		}
		leg, revision, err := placePlantedLeg(
			s, cl, target, conf, g.grp, spec, addr)
		if err != nil {
			return err
		}
		rep.NewLegList = []*pb.Leg{leg}
		out.LegId = leg.GetLegId()
		out.SideId = leg.GetSideList()[0].GetSideId()
		out.DnRevision = revision
		g.grp.RepName = spec.Name
		g.put(s)
		s.Put(repKey, rep)
		conf.RepairNameList = append(conf.RepairNameList, spec.Name)
		s.Put(model.SpConfKey(cid, target.Name), conf)
		out.SpRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return Repair{}, err
	}
	return out, nil
}

// placePlantedLeg is PutRepair's new leg: its ids taken and claimed, and its
// DN charged the group's ext_cnt. It returns the leg and the DN's new
// revision.
func placePlantedLeg(
	s etcdutil.STM,
	cl Cluster,
	target SpRef,
	conf *pb.SpConf,
	grp *pb.Group,
	spec RepairSpec,
	addr string,
) (*pb.Leg, uint64, error) {
	cid := cl.Id
	legId, err := takeId(conf, opPutRepair, spec.LegId)
	if err != nil {
		return nil, 0, err
	}
	sideId, err := takeId(conf, opPutRepair, spec.SideId)
	if err != nil {
		return nil, 0, err
	}
	used, err := readPoolIds(s, cid, conf)
	if err != nil {
		return nil, 0, err
	}
	for _, claim := range []struct {
		kind string
		id   uint64
	}{{"leg", legId}, {"side", sideId}} {
		if err := used.claim(claim.kind, claim.id); err != nil {
			return nil, 0, fmt.Errorf("repair %q: %w in storage pool %q",
				spec.Name, err, target.Name)
		}
	}
	dn, err := plantedDn(s, cid, addr, spec.Dn)
	if err != nil {
		return nil, 0, err
	}
	revision, err := chargeDn(s, cid, cl.Conf, addr, dn,
		[]*pb.SidePointer{{SpId: target.Id, LegId: legId, SideId: sideId}},
		grp.GetExtCnt())
	if err != nil {
		return nil, 0, err
	}
	return &pb.Leg{
		LegId:  legId,
		LegIdx: nextPlantedLegIdx(grp),
		SideList: []*pb.Side{{
			SideId:      sideId,
			AddrPort:    addr,
			NvmeTrConf:  dn.GetNvmeTrConf(),
			ErrEpoch:    0,
			Provisioned: spec.Provisioned,
			DnId:        spec.Dn,
		}},
	}, revision, nil
}

// plantedDn reads the DN record at addr inside the caller's STM and checks
// that it is dnId's.
func plantedDn(
	s etcdutil.STM,
	cid uint64,
	addr string,
	dnId uint64,
) (*pb.DnConf, error) {
	key := model.DnConfKey(cid, addr)
	dn := &pb.DnConf{}
	if !s.Get(key, dn) {
		return nil, fmt.Errorf("%q not found", key)
	}
	if dn.GetDnId() != dnId {
		return nil, fmt.Errorf("%q holds dn %#x, want %#x", addr,
			dn.GetDnId(), dnId)
	}
	return dn, nil
}

// storedRepair reads one repair of the pool, which the setters below take
// its rep_id from, for SetCreated's reason: the ops take the repair's name
// and its id so that a repair finished and created again under the name
// between the read and the transaction is refused or skipped.
func storedRepair(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	repName string,
) (*pb.Repair, error) {
	if repName == "" {
		return nil, fmt.Errorf("the repair name is empty")
	}
	key := model.RepairKey(cl.Id, target.Id, repName)
	rep := &pb.Repair{}
	found, err := cli.Get(ctx, key, rep)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("key %q not found", key)
	}
	return rep, nil
}

// SetRepairAbort sets a CREATED or STARTED repair's abort flag through
// model.SetRepairAbort, the operation the gateway's TryToAbortRepair runs,
// which the worker suite drives with no gateway. It returns the repair's
// rep_id and the pool's revision after it.
func SetRepairAbort(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	repName string,
) (uint64, uint64, error) {
	repId, err := model.SetRepairAbort(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name, 0, repName)
	if err != nil {
		return 0, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return 0, 0, err
	}
	return repId, spRev, nil
}

// SetRepairStage moves a repair to stage through model.SetRepairStage: the
// sp worker's move from the primary's verdict, which a suite that runs no
// worker, or no agent that reports one, plays.
// The rep_id comes from the stored record (storedRepair). It returns the
// rep_id and the pool's revision after it.
func SetRepairStage(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	repName string,
	stage pb.RepStage,
) (uint64, uint64, error) {
	rep, err := storedRepair(ctx, cli, cl, target, repName)
	if err != nil {
		return 0, 0, err
	}
	if err := model.SetRepairStage(ctx, cli, cl.Id, target.Shard, target.Id,
		target.Name, repName, rep.GetRepId(), stage); err != nil {
		return 0, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return 0, 0, err
	}
	return rep.GetRepId(), spRev, nil
}

// plantedGrpSlice is the slice of the group grpId, found in one STM read as
// findPlantedGrp finds it, for the calls that hand a model op the slice the
// gateway's look-up gives it.
func plantedGrpSlice(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	grpId uint64,
) (uint64, error) {
	var sliceId uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, err := getSpConf(s, cl.Id, target)
		if err != nil {
			return err
		}
		g, err := findPlantedGrp(s, cl.Id, target, conf, grpId)
		if err != nil {
			return err
		}
		sliceId = g.sliceId
		return nil
	})
	return sliceId, err
}

// ForceStart is a forced start ForceStartGroup writes: the group, the leg
// its mirror starts from, the further legs it is given, and the refusals it
// passes; or, with Cancel, the withdrawal of the group's mark.
type ForceStart struct {
	GrpId     uint64
	LegId     uint64
	ExtraLegs []uint64
	Overrides []pb.ForcedStartOverride
	Cancel    bool
}

// ForceStartGroup writes the forced-start mark of a group through
// model.ForceStartGroup, the operation the gateway's ForceStartGroup runs,
// which the worker suite drives with no gateway; with Cancel it withdraws
// the mark instead, and the legs and overrides are not read. The group is
// looked up among the pool's slices, as the gateway looks a group up
// (findPlantedGrp), and the op runs with no revision token and a zero
// primary_epoch, as every planted primary has: no bound of a term not served
// (dnv-worker.md HL10). The op carries the pool's other standing marks to
// the new term, as it does for the gateway, with no dry run of them. It
// returns the revision the mark carries, the pool's new term, zero for a
// cancel, and the pool's revision after it.
func ForceStartGroup(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	start ForceStart,
) (uint64, uint64, error) {
	sliceId, err := plantedGrpSlice(ctx, cli, cl, target, start.GrpId)
	if err != nil {
		return 0, 0, err
	}
	revision, _, err := model.ForceStartGroup(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name, 0, sliceId, start.GrpId, start.LegId,
		start.ExtraLegs, start.Cancel, start.Overrides, 0)
	if err != nil {
		return 0, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return 0, 0, err
	}
	return revision, spRev, nil
}

// ConfirmLegWipe writes a person's confirmation of the wipe of the leg legId
// of the group grpId, held under the forced-start record {forcedTerm,
// forcedGeneration}, through model.ConfirmLegWipe, the operation the
// gateway's ConfirmLegWipe runs, with no revision token. It returns the
// revision the confirmation carries and the pool's revision after it.
func ConfirmLegWipe(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	grpId uint64,
	legId uint64,
	forcedTerm uint64,
	forcedGeneration uint64,
) (uint64, uint64, error) {
	sliceId, err := plantedGrpSlice(ctx, cli, cl, target, grpId)
	if err != nil {
		return 0, 0, err
	}
	revision, err := model.ConfirmLegWipe(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name, 0, sliceId, grpId, legId, forcedTerm,
		forcedGeneration)
	if err != nil {
		return 0, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return 0, 0, err
	}
	return revision, spRev, nil
}

// SetOperatorInCharge sets the operator_in_charge flag of the group grpId to
// on through model.SetGrpOperatorInCharge, the operation the gateway's
// UpdateGroupOperatorInCharge runs, which the worker suite drives with no
// gateway. The group is looked up among the pool's slices, as the gateway
// looks a group up (findPlantedGrp), and the op runs with no revision
// token. It returns the pool's revision after it, which a write raises by
// one (architecture.md, Repairs).
func SetOperatorInCharge(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	grpId uint64,
	on bool,
) (uint64, error) {
	sliceId, err := plantedGrpSlice(ctx, cli, cl, target, grpId)
	if err != nil {
		return 0, err
	}
	if err := model.SetGrpOperatorInCharge(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name, 0, sliceId, grpId, on); err != nil {
		return 0, err
	}
	return SpRevision(ctx, cli, cl, target)
}

// SetRepairProvisioned flips the side sideId of a repair's new leg legId
// through model.FlipRepairProvisioned, as SetProvisioned flips a slice's
// side, the rep_id from the stored record. It returns whether the flip
// applied and the pool's revision after it.
func SetRepairProvisioned(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	repName string,
	legId uint64,
	sideId uint64,
) (bool, uint64, error) {
	rep, err := storedRepair(ctx, cli, cl, target, repName)
	if err != nil {
		return false, 0, err
	}
	flipped, _, err := model.FlipRepairProvisioned(ctx, cli, cl.Id,
		target.Shard, target.Id, target.Name, model.RepairSideRef{
			RepName: repName, RepId: rep.GetRepId(),
			LegId: legId, SideId: sideId,
		})
	if err != nil {
		return false, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return false, 0, err
	}
	return flipped, spRev, nil
}

// SetRepairLegEpoch plants the err_epoch of a repair's new leg, and
// SetRepairSideEpoch of a side of one, where model.SetRepairLegErrEpoch and
// model.SetRepairSideErrEpoch look them up; each returns the value it
// replaced.
func SetRepairLegEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	repName string,
	legId uint64,
	epoch uint64,
) (uint64, error) {
	return setRepairObjEpoch(ctx, cli, cl, target, "leg", repName, legId,
		epoch)
}

// SetRepairSideEpoch is SetRepairLegEpoch for a side of a new leg.
func SetRepairSideEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	repName string,
	sideId uint64,
	epoch uint64,
) (uint64, error) {
	return setRepairObjEpoch(ctx, cli, cl, target, "side", repName, sideId,
		epoch)
}

// setRepairObjEpoch is SetRepairLegEpoch and SetRepairSideEpoch: kind is
// "leg" or "side", looked up in the repair's new legs as setGroupEpoch looks
// one up in a group.
func setRepairObjEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	kind string,
	repName string,
	id uint64,
	epoch uint64,
) (uint64, error) {
	if repName == "" {
		return 0, fmt.Errorf("the repair name is empty")
	}
	cid := cl.Id
	var old uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		old = 0
		if _, err := getSpConf(s, cid, target); err != nil {
			return err
		}
		key := model.RepairKey(cid, target.Id, repName)
		rep := &pb.Repair{}
		if !s.Get(key, rep) {
			return fmt.Errorf("%q not found", key)
		}
		var found bool
		old, found = setGroupEpoch(
			&pb.Group{LegList: rep.GetNewLegList()}, kind, id, epoch)
		if !found {
			return fmt.Errorf("repair %q holds no %s %#x", repName, kind, id)
		}
		s.Put(key, rep)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return old, nil
}
