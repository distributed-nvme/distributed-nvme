package plant

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Setters: raw writes of one field
// ---------------------------------------------------------------------------

// CntlrFlags names the flags SetCntlr rewrites: a nil one is left as stored,
// so "not given" differs from "false" — the worker suite's case D10 disables
// a standby without touching its role.
type CntlrFlags struct {
	Primary  *bool
	Disabled *bool
}

// SetCntlr rewrites one Cntlr's primary / disabled flags and bumps SpRev once.
// It returns the record as written and the pool's new revision.
//
// A change of the primary role writes the role's fields as model.Failover
// writes them, so that a planted pool keeps one primary at most and its
// primary a term (architecture.md, Failover: primary_revision is the pool's
// term and is never zero for a primary): a cntlr made primary is promoted
// at the revision the write commits — primary, settling, primary_revision
// that revision, demoted_revision zero — and every other primary of the
// pool is demoted in the same write — not primary, not settling,
// demoted_revision that revision, primary_revision zero; a primary made a
// standby is demoted so. Both leave the release phase none and the
// replacement's mark cleared, as no handover or replacement is under way.
// primary = true on the primary keeps its term, or gives it the revision
// when it holds none.
func SetCntlr(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	cntlrId uint64,
	flags CntlrFlags,
) (*pb.Cntlr, uint64, error) {
	if flags.Primary == nil && flags.Disabled == nil {
		return nil, 0, fmt.Errorf(
			"at least one of primary and disabled is required")
	}
	cid := cl.Id
	var stored *pb.Cntlr
	spRev := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		stored, spRev = nil, 0
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		key := model.CntlrKey(cid, target.Id, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return fmt.Errorf("%q not found", key)
		}
		spRev, err = bumpSpRev(s, cid, conf)
		if err != nil {
			return err
		}
		if flags.Primary != nil {
			switch {
			case *flags.Primary && cntlr.GetPrimary():
				if cntlr.GetPrimaryRevision() == 0 {
					cntlr.PrimaryRevision = spRev
				}
			case *flags.Primary:
				if err := demoteOthers(s, cid, conf, cntlrId,
					spRev); err != nil {
					return err
				}
				promote(cntlr, spRev)
			case cntlr.GetPrimary():
				demote(cntlr, spRev)
			}
		}
		if flags.Disabled != nil {
			cntlr.Disabled = *flags.Disabled
		}
		s.Put(key, cntlr)
		stored = cntlr
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return stored, spRev, nil
}

// promote writes a cntlr promoted at revision, as model.Failover writes the
// new primary, but with no primary_epoch: a planted primary has no bound of
// a term not served (dnv-worker.md HL10).
func promote(cntlr *pb.Cntlr, revision uint64) {
	cntlr.Primary = true
	cntlr.Settling = true
	cntlr.DemotedRevision = 0
	cntlr.PrimaryRevision = revision
	cntlr.PrimaryEpoch = 0
	cntlr.ReleasePhase = pb.ReleasePhase_RELEASE_PHASE_NONE
	cntlr.ReplacedRevision = 0
	cntlr.ReplacedCntlrId = 0
}

// demote writes a primary demoted at revision, as model.Failover writes the
// old primary.
func demote(cntlr *pb.Cntlr, revision uint64) {
	cntlr.Primary = false
	cntlr.Settling = false
	cntlr.DemotedRevision = revision
	cntlr.PrimaryRevision = 0
	cntlr.PrimaryEpoch = 0
	cntlr.ReleasePhase = pb.ReleasePhase_RELEASE_PHASE_NONE
	cntlr.ReplacedRevision = 0
	cntlr.ReplacedCntlrId = 0
}

// demoteOthers demotes at revision every primary of the pool but cntlrId,
// in the caller's STM.
func demoteOthers(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
	cntlrId uint64,
	revision uint64,
) error {
	for _, otherId := range conf.GetCntlrIdList() {
		if otherId == cntlrId {
			continue
		}
		key := model.CntlrKey(cid, conf.GetSpId(), otherId)
		other := &pb.Cntlr{}
		if !s.Get(key, other) {
			return fmt.Errorf("%q not found", key)
		}
		if !other.GetPrimary() {
			continue
		}
		demote(other, revision)
		s.Put(key, other)
	}
	return nil
}

// SetLevel writes SpConf.sp_level and bumps SpRev once (architecture.md,
// Storage pools: UpdateStoragePoolLevel): the level rides in both Syncup
// requests, and AR3 makes NO_STORE and above suppress every reaction —
// which is what the worker suite's case D10 proves. An undefined level is
// refused: it would be stored and then read back as a level no rule of
// architecture.md, Common validation, knows.
func SetLevel(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	level pb.SpLevel,
) (uint64, error) {
	if _, ok := pb.SpLevel_name[int32(level)]; !ok {
		return 0, fmt.Errorf("sp_level %d is not a defined SpLevel",
			int32(level))
	}
	cid := cl.Id
	spRev := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		spRev = 0
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		conf.SpLevel = level
		s.Put(model.SpConfKey(cid, target.Name), conf)
		spRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return 0, err
	}
	return spRev, nil
}

// SetLwm writes SpConf.bdev_conf.store_conf.low_water_mark_pct and bumps
// SpRev once: the lever the worker suite's case D5/D6 pulls to arm and
// disarm the AR6 grow rule (a value above 100 means "never grow
// automatically"). The gateway's rule, mirrored (architecture.md, Common
// validation): 0 asks for the default and is resolved before the write,
// because the worker refuses a stored 0; a value above 100 is a MEANING and
// is stored exactly as given. It returns the value stored and the pool's new
// revision.
func SetLwm(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	pct uint32,
) (uint32, uint64, error) {
	if pct == 0 {
		pct = common.DefaultPoolLowWatermarkPct
	}
	cid := cl.Id
	spRev := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		spRev = 0
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		if conf.BdevConf == nil {
			conf.BdevConf = &pb.BdevConf{}
		}
		if conf.BdevConf.StoreConf == nil {
			conf.BdevConf.StoreConf = &pb.StoreConf{}
		}
		conf.BdevConf.StoreConf.LowWaterMarkPct = pct
		s.Put(model.SpConfKey(cid, target.Name), conf)
		spRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return pct, spRev, nil
}

// SetDnFree rewrites a DN's free_ext_cnt and maintains its capacity key in
// the same STM (architecture.md, Capacity index keys) — and bumps NO
// revision: a budget change is an allocator input, not agent-visible desired
// state (architecture.md, Revision keys and the sync fan-out). It is a case's
// lever for deterministic allocation. It returns the DN's endpoint and its
// record as written.
func SetDnFree(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	dnId uint64,
	freeExt uint64,
) (string, *pb.DnConf, error) {
	addr, err := DnAddr(ctx, cli, cl, dnId)
	if err != nil {
		return "", nil, err
	}
	var stored *pb.DnConf
	err = cli.RunSTM(ctx, func(s etcdutil.STM) error {
		stored = nil
		key := model.DnConfKey(cl.Id, addr)
		dn := &pb.DnConf{}
		if !s.Get(key, dn) {
			return fmt.Errorf("%q not found", key)
		}
		newDn := proto.Clone(dn).(*pb.DnConf)
		newDn.FreeExtCnt = freeExt
		s.Put(key, newDn)
		model.MaintainDnCapacity(s, cl.Id, addr, cl.Conf, dn, newDn)
		stored = newDn
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return addr, stored, nil
}

// SetCnFree is SetDnFree's mirror for a CN.
func SetCnFree(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	cnId uint64,
	freeExt uint64,
) (string, *pb.CnConf, error) {
	addr, err := CnAddr(ctx, cli, cl, cnId)
	if err != nil {
		return "", nil, err
	}
	var stored *pb.CnConf
	err = cli.RunSTM(ctx, func(s etcdutil.STM) error {
		stored = nil
		key := model.CnConfKey(cl.Id, addr)
		cn := &pb.CnConf{}
		if !s.Get(key, cn) {
			return fmt.Errorf("%q not found", key)
		}
		newCn := proto.Clone(cn).(*pb.CnConf)
		newCn.FreeExtCnt = freeExt
		s.Put(key, newCn)
		model.MaintainCnCapacity(s, cl.Id, addr, cn, newCn)
		stored = newCn
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return addr, stored, nil
}

// ---------------------------------------------------------------------------
// Health epochs (dnv-worker.md, Integration test plan, The driver)
// ---------------------------------------------------------------------------
//
// The Set*Epoch calls plant one err_epoch and write nothing else: a
// Cntlr's, or a Leg's or a Side's inside its Slice, its repair or its
// migration, and 0 clears it. They are raw: they bump no revision, as no health write does (HL3), and touch no
// CdcEntry and no settling flag. On a leg, a side, a primary or a disabled
// cntlr, a health write that sets or clears the epoch can leave just that as
// well, so there a case plants the epoch an earlier owner or another observer
// would have left (AR10). A health write that sets or clears the epoch of an
// enabled standby also rewrites the SP's CdcEntry records, because that
// epoch decides whether the listing rule lists the standby (architecture.md
// [D18]; dnv-worker.md HL2). These calls leave them as they are, so after
// one the records may disagree with that rule about such a cntlr. Each
// returns the epoch it replaced.

// SetCntlrEpoch plants one Cntlr's err_epoch.
func SetCntlrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	cntlrId uint64,
	epoch uint64,
) (uint64, error) {
	cid := cl.Id
	var old uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		old = 0
		if _, err := getSpConf(s, cid, target); err != nil {
			return err
		}
		key := model.CntlrKey(cid, target.Id, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return fmt.Errorf("%q not found", key)
		}
		old = cntlr.GetErrEpoch()
		cntlr.ErrEpoch = epoch
		s.Put(key, cntlr)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return old, nil
}

// SetLegEpoch plants the err_epoch of one leg of a slice.
func SetLegEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	sliceId uint64,
	legId uint64,
	epoch uint64,
) (uint64, error) {
	return setSliceObjEpoch(ctx, cli, cl, target, "leg", sliceId, legId, epoch)
}

// SetSideEpoch plants the err_epoch of one side of a leg of a slice.
func SetSideEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	sliceId uint64,
	sideId uint64,
	epoch uint64,
) (uint64, error) {
	return setSliceObjEpoch(
		ctx, cli, cl, target, "side", sliceId, sideId, epoch)
}

// setSliceObjEpoch is SetLegEpoch and SetSideEpoch: kind is "leg" or "side".
func setSliceObjEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	kind string,
	sliceId uint64,
	id uint64,
	epoch uint64,
) (uint64, error) {
	cid := cl.Id
	var old uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		old = 0
		if _, err := getSpConf(s, cid, target); err != nil {
			return err
		}
		key := model.SliceKey(cid, target.Id, sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			return fmt.Errorf("%q not found", key)
		}
		var found bool
		old, found = setSliceEpoch(slice, kind, id, epoch)
		if !found {
			return fmt.Errorf("slice %#x holds no %s %#x", sliceId, kind, id)
		}
		s.Put(key, slice)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return old, nil
}

// setSliceEpoch sets the err_epoch of one leg, or of one side, of a slice —
// in a meta or a data group, wherever the health ops look them up
// (model.SetLegErrEpoch, model.SetSideErrEpoch) — and
// returns the value it replaced; found is false when the slice holds no such
// object.
func setSliceEpoch(
	slice *pb.Slice, kind string, id uint64, epoch uint64,
) (old uint64, found bool) {
	grps := append(
		append([]*pb.Group(nil), slice.GetMetaGrpList()...),
		slice.GetDataGrpList()...,
	)
	for _, grp := range grps {
		if old, found = setGroupEpoch(grp, kind, id, epoch); found {
			return old, true
		}
	}
	return 0, false
}

// setGroupEpoch is setSliceEpoch's walk of one group, which the repair and
// migration setters share: the err_epoch of one leg or one side of grp's
// leg_list, and the value it replaced; found is false when grp holds no such
// object, and a nil grp holds none.
func setGroupEpoch(
	grp *pb.Group, kind string, id uint64, epoch uint64,
) (old uint64, found bool) {
	for _, leg := range grp.GetLegList() {
		if kind == "leg" && leg.GetLegId() == id {
			old = leg.GetErrEpoch()
			leg.ErrEpoch = epoch
			return old, true
		}
		if kind != "side" {
			continue
		}
		for _, side := range leg.GetSideList() {
			if side.GetSideId() == id {
				old = side.GetErrEpoch()
				side.ErrEpoch = epoch
				return old, true
			}
		}
	}
	return 0, false
}

// SetMigrLegEpoch plants the err_epoch of a migration's new leg, and
// SetMigrSideEpoch of its side, where model.SetMigrationLegErrEpoch and
// model.SetMigrationSideErrEpoch look them up; each returns the value it
// replaced.
func SetMigrLegEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	migrName string,
	legId uint64,
	epoch uint64,
) (uint64, error) {
	return setMigrObjEpoch(ctx, cli, cl, target, "leg", migrName, legId,
		epoch)
}

// SetMigrSideEpoch is SetMigrLegEpoch for the side of the new leg.
func SetMigrSideEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	migrName string,
	sideId uint64,
	epoch uint64,
) (uint64, error) {
	return setMigrObjEpoch(ctx, cli, cl, target, "side", migrName, sideId,
		epoch)
}

// setMigrObjEpoch is SetMigrLegEpoch and SetMigrSideEpoch: kind is "leg" or
// "side", looked up in the migration's new leg as setGroupEpoch looks one up
// in a group.
func setMigrObjEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	kind string,
	migrName string,
	id uint64,
	epoch uint64,
) (uint64, error) {
	if migrName == "" {
		return 0, fmt.Errorf("the migration name is empty")
	}
	cid := cl.Id
	var old uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		old = 0
		if _, err := getSpConf(s, cid, target); err != nil {
			return err
		}
		key := model.MigrationKey(cid, target.Id, migrName)
		migr := &pb.Migration{}
		if !s.Get(key, migr) {
			return fmt.Errorf("%q not found", key)
		}
		var found bool
		old, found = setGroupEpoch(
			&pb.Group{LegList: []*pb.Leg{migr.GetNewLeg()}}, kind, id, epoch)
		if !found {
			return fmt.Errorf("migration %q holds no %s %#x", migrName, kind,
				id)
		}
		s.Put(key, migr)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return old, nil
}

// ---------------------------------------------------------------------------
// Playing the worker (gateway.md, Integration test plan, The etcd
// verification)
// ---------------------------------------------------------------------------
//
// These, with a leg's health epoch (SetLegEpoch), the repair stage moves
// (SetRepairStage) and the drains below, are the ONLY worker-role writes the
// gateway integration suite performs through workerctl; its one other write
// there is the lost record DelRev plants (gateway.md, Integration test plan,
// The etcd verification). They exist because gateway preconditions are gated
// on flags only a worker ever moves — CreateThinDevice's snapshot gate on
// ThinDevice.created (architecture.md, Thin devices), FinishMigration's gate
// on Migration.state WHOLE (architecture.md, Migrations), WithdrawGrow's on
// a group no mirror was created from, and the allocator's on
// DnConf.formatted — and that suite deliberately runs no dnv-worker. The
// flips go through the very model op the worker calls, so the state they
// leave behind is exactly the state a converging worker would have
// produced, including the single SpRev bump each owes.

// SetCreated flips ThinDevice.created through model.FlipCreated: the
// created flip the sp worker performs once a cntlr has reported the td's
// lvol RES_STATUS_OK in every slice (architecture.md, sp role;
// dnv-worker.md RW19). It returns the td's id, whether the flip applied and
// the pool's revision after it.
//
// The td_id comes from the stored record rather than from the caller:
// FlipCreated takes a TdRef of name AND id precisely so a td deleted and
// re-created under the same name between the read and the transaction is
// skipped instead of silently flipped, and a caller that could pass a wrong
// id would defeat that.
func SetCreated(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	tdName string,
) (uint64, bool, uint64, error) {
	if tdName == "" {
		return 0, false, 0, fmt.Errorf("the td name is empty")
	}
	key := model.ThinDeviceKey(cl.Id, target.Id, tdName)
	td := &pb.ThinDevice{}
	found, err := cli.Get(ctx, key, td)
	if err != nil {
		return 0, false, 0, err
	}
	if !found {
		return 0, false, 0, fmt.Errorf("key %q not found", key)
	}
	flipped, err := model.FlipCreated(
		ctx, cli, cl.Id, target.Shard, target.Id,
		[]model.TdRef{{Name: tdName, TdId: td.GetTdId()}},
	)
	if err != nil {
		return 0, false, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return 0, false, 0, err
	}
	return td.GetTdId(), len(flipped) == 1, spRev, nil
}

// SetProvisioned flips one Side.provisioned through model.FlipProvisioned:
// the provisioning completion (architecture.md, Side provisioning protocol)
// the sp-worker records once the dn agent reports the side's lvol ready. It
// returns whether the flip applied and the pool's revision after it.
func SetProvisioned(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	ref model.SideRef,
) (bool, uint64, error) {
	flipped, _, err := model.FlipProvisioned(
		ctx, cli, cl.Id, target.Shard, target.Id, []model.SideRef{ref},
	)
	if err != nil {
		return false, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return false, 0, err
	}
	return len(flipped) == 1, spRev, nil
}

// SetMigrProvisioned is SetProvisioned's twin for the side of a migration's
// new leg, through model.FlipMigrationProvisioned, the migr_id from the
// stored record. It returns whether the flip applied and the pool's
// revision after it.
func SetMigrProvisioned(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	migrName string,
) (bool, uint64, error) {
	migr, err := storedMigr(ctx, cli, cl, target, migrName)
	if err != nil {
		return false, 0, err
	}
	leg := migr.GetNewLeg()
	if len(leg.GetSideList()) == 0 {
		return false, 0, fmt.Errorf("migration %q has no new leg", migrName)
	}
	flipped, _, err := model.FlipMigrationProvisioned(ctx, cli, cl.Id,
		target.Shard, target.Id, target.Name, model.MigrationSideRef{
			MigrName: migrName, MigrId: migr.GetMigrId(),
			LegId:  leg.GetLegId(),
			SideId: leg.GetSideList()[0].GetSideId(),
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

// SetMigrState writes a migration's state through model.SetMigrationState,
// the sp worker's write from the primary's mirror reading, which the gateway
// suite plays before a FinishMigration, a WHOLE migration's commit, or a
// CancelMigration of an ABORTED one. It returns the migr_id and the pool's
// revision after it.
func SetMigrState(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	migrName string,
	state pb.MigrState,
) (uint64, uint64, error) {
	migr, err := storedMigr(ctx, cli, cl, target, migrName)
	if err != nil {
		return 0, 0, err
	}
	if err := model.SetMigrationState(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name, migrName, migr.GetMigrId(),
		state); err != nil {
		return 0, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return 0, 0, err
	}
	return migr.GetMigrId(), spRev, nil
}

// storedMigr reads one migration of the pool, for storedRepair's reason.
func storedMigr(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	migrName string,
) (*pb.Migration, error) {
	if migrName == "" {
		return nil, fmt.Errorf("the migration name is empty")
	}
	key := model.MigrationKey(cl.Id, target.Id, migrName)
	migr := &pb.Migration{}
	found, err := cli.Get(ctx, key, migr)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("key %q not found", key)
	}
	return migr, nil
}

// SetGrpCreated sets Group.created on the group grpId through
// model.MarkGroupsCreated, the sp worker's write once the primary reports
// the group's mirror running. It returns whether it wrote and the pool's
// revision after it.
func SetGrpCreated(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	grpId uint64,
) (bool, uint64, error) {
	sliceId, err := plantedGrpSlice(ctx, cli, cl, target, grpId)
	if err != nil {
		return false, 0, err
	}
	set, _, err := model.MarkGroupsCreated(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name,
		[]model.GrpRef{{SliceId: sliceId, GrpId: grpId}})
	if err != nil {
		return false, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return false, 0, err
	}
	return set == 1, spRev, nil
}

// SetStoreCreated sets Slice.store_created on the slice sliceId through
// model.MarkStoresCreated, the sp worker's write once the primary reports
// the slice's store. It returns whether it wrote and the pool's revision
// after it.
func SetStoreCreated(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	sliceId uint64,
) (bool, uint64, error) {
	set, _, err := model.MarkStoresCreated(ctx, cli, cl.Id, target.Shard,
		target.Id, target.Name, []uint64{sliceId})
	if err != nil {
		return false, 0, err
	}
	spRev, err := SpRevision(ctx, cli, cl, target)
	if err != nil {
		return false, 0, err
	}
	return set == 1, spRev, nil
}

// SetDnFormatted sets DnConf.formatted on the disk node dnId through
// model.SetDnFormatted, the dn role's write once the node reports its
// store, which the allocator needs before it places a side there. It
// returns the node's endpoint and whether it wrote.
func SetDnFormatted(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	dnId uint64,
) (string, bool, error) {
	addr, err := DnAddr(ctx, cli, cl, dnId)
	if err != nil {
		return "", false, err
	}
	wrote, err := model.SetDnFormatted(ctx, cli, cl.Id, addr, dnId, cl.Conf)
	if err != nil {
		return "", false, err
	}
	return addr, wrote, nil
}

// ---------------------------------------------------------------------------
// Latches and drains (dnv-worker.md, Package `model`; SPD3 to SPD13, SPD15,
// SPD16, CLD1 to CLD12)
// ---------------------------------------------------------------------------

// Latch is what a deleting latch did: the latched object's id, whether this
// call latched it (false when it was latched already) and the pool's
// revision after it.
type Latch struct {
	Id      uint64
	Latched bool
	SpRev   uint64
}

// SetDeleting latches an SP the way DeleteStoragePool does
// (architecture.md, Storage pools; gateway.md, Storage pools and GrowSlice):
// `deleting = true` plus ONE SpRev bump, and nothing else. A pool already
// latched is SPD3's no-op, so a case can re-run a stage without a second
// bump moving every token it holds.
//
// The worker suite runs no gateway, so this is how a case puts an SP into the
// state the sp coordinator's drain reacts to. It deliberately does NOT apply
// the four-empty-lists precondition: that gate is the gateway's, the library
// plants whatever shape a case needs, and re-implementing a public
// precondition in a test library is how the two drift apart.
//
// A pool latched here while it still holds a planted migration is drained
// as DeleteStoragePool's latch of one is (architecture.md, Storage pools):
// the drain deletes the migration and gives its new leg's side back to its
// destination DN.
func SetDeleting(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
) (Latch, error) {
	cid := cl.Id
	var out Latch
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Latch{Id: target.Id}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		if conf.GetDeleting() {
			out.SpRev = readSpRevIn(s, cid, target)
			return nil
		}
		conf.Deleting = true
		s.Put(model.SpConfKey(cid, target.Name), conf)
		out.SpRev, err = bumpSpRev(s, cid, conf)
		out.Latched = true
		return err
	})
	if err != nil {
		return Latch{}, err
	}
	return out, nil
}

// SpDrain is what DrainSp ran: its steps, the cntlrs, repairs, migrations
// and groups the steps removed, the slices they finished, and whether the
// pool is gone.
type SpDrain struct {
	Steps     int
	CntlrCnt  int
	RepairCnt int
	MigrCnt   int
	GrpCnt    int
	SliceCnt  int
	Deleted   bool
}

// DrainSp runs a latched SP's drain to completion, or for maxSteps steps:
// SPD8's derivation in a loop over the model ops of the sp drain, with no
// pass and no wake-up. A batch of repairs is derived from a load of the
// pool (model.SpDrainRepairBatch); the migration batch takes every listed
// migration.
//
// It is the gateway suite's stand-in for the sp coordinator, which that suite
// does not run — the same kind of worker-role write as SetProvisioned and
// SetCreated, and for the same reason: the gateway's END state after a delete
// cannot be asserted without SOMEBODY draining, and standing up a whole
// dnv-worker inside a gateway case would make every other assertion in it
// depend on a converging fleet.
//
// The worker suite drives exactly ONE batch through this, with maxSteps 1, to
// BUILD a partially drained SP rather than race one; the drain that finishes
// it is the real coordinator's, which is the point of that case. Running out
// of steps is therefore reported in Deleted, never an error.
func DrainSp(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	maxSteps int,
) (SpDrain, error) {
	cid := cl.Id
	var out SpDrain
	// Steps is incremented after the switch, not by a post statement, so
	// that the iteration which commits D3 counts once and still reports
	// Deleted: a budget sized to exactly the number of steps the drain needs
	// must not report a fully committed drain as unfinished.
	for out.Steps < maxSteps {
		conf := &pb.SpConf{}
		found, err := cli.Get(ctx, model.SpConfKey(cid, target.Name), conf)
		if err != nil {
			return out, err
		}
		if !found {
			// Already gone — by an earlier call, or by the real coordinator
			// racing this one. No step ran, so none is counted.
			out.Deleted = true
			break
		}
		if conf.GetSpId() != target.Id {
			return out, fmt.Errorf("storage pool %q changed its id",
				target.Name)
		}
		if !conf.GetDeleting() {
			return out, fmt.Errorf("storage pool %q is not being deleted",
				target.Name)
		}
		switch {
		case len(conf.GetCntlrIdList()) > 0:
			removed, err := model.DrainSpCntlrs(
				ctx, cli, cid, target.Shard, target.Id, target.Name)
			if err != nil {
				return out, fmt.Errorf("cntlrs: %w", err)
			}
			out.CntlrCnt += removed
		case len(conf.GetRepairNameList()) > 0:
			state, err := model.LoadSp(ctx, cli, cid, target.Name)
			if err != nil {
				return out, err
			}
			removed, err := model.DrainSpRepairs(
				ctx, cli, cid, target.Shard, target.Id, target.Name,
				model.SpDrainRepairBatch(state), cl.Conf)
			if err != nil {
				return out, fmt.Errorf("repairs: %w", err)
			}
			out.RepairCnt += removed
		case len(conf.GetMigrNameList()) > 0:
			removed, err := model.DrainSpMigrations(
				ctx, cli, cid, target.Shard, target.Id, target.Name, cl.Conf)
			if err != nil {
				return out, fmt.Errorf("migrations: %w", err)
			}
			out.MigrCnt += removed
		case len(conf.GetSliceIdList()) > 0:
			removed, sliceDone, err := model.DrainSpSlice(
				ctx, cli, cid, target.Shard, target.Id, target.Name,
				lowestId(conf.GetSliceIdList()), cl.Conf)
			if err != nil {
				return out, fmt.Errorf("slice: %w", err)
			}
			out.GrpCnt += removed
			if sliceDone {
				out.SliceCnt++
			}
		default:
			if err := model.FinishSpDelete(
				ctx, cli, cid, target.Shard, target.Id, target.Name,
			); err != nil {
				return out, fmt.Errorf("final: %w", err)
			}
			out.Deleted = true
		}
		out.Steps++
		if out.Deleted {
			break
		}
	}
	return out, nil
}

// SetCloneDeleting latches one clone the way DeleteClone does (CLD4,
// architecture.md, Clones): `deleting = true` plus one SpRev bump. A clone
// already latched is CLD3's no-op, so a case can re-run a stage without a
// second bump moving every token it holds.
//
// It deliberately does NOT resume the destination namespaces, which the RPC
// does in the same transaction: that write belongs to the gateway's request
// validation and subsystem walk, the library plants whatever shape a case
// needs, and re-implementing a public action in a test library is how the
// two drift apart. A case that cares about the resume drives the real RPC.
func SetCloneDeleting(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	cloneName string,
) (Latch, error) {
	if cloneName == "" {
		return Latch{}, fmt.Errorf("the clone name is empty")
	}
	cid := cl.Id
	var out Latch
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Latch{}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		key := model.CloneKey(cid, target.Id, cloneName)
		clone := &pb.Clone{}
		if !s.Get(key, clone) {
			return fmt.Errorf("clone %q not found", cloneName)
		}
		out.Id = clone.GetCloneId()
		if clone.GetDeleting() {
			out.SpRev = readSpRevIn(s, cid, target)
			return nil
		}
		clone.Deleting = true
		s.Put(key, clone)
		out.SpRev, err = bumpSpRev(s, cid, conf)
		out.Latched = true
		return err
	})
	if err != nil {
		return Latch{}, err
	}
	return out, nil
}

// CloneDrain is what DrainClone ran: its steps, the chunk KEYS it removed
// (the Clone record carries no count of its own to confuse them with) and
// whether the clone is gone.
type CloneDrain struct {
	Steps    int
	ChunkCnt int
	Deleted  bool
}

// DrainClone runs a latched clone's drain to completion, or for maxSteps
// steps: CLD7's derivation in a loop over model.DrainCloneBm and
// model.FinishCloneDelete, with no pass and no wake-up.
//
// It is the GATEWAY suite's stand-in for the sp coordinator, which that suite
// does not run — the clone twin of DrainSp, and there for the same reason:
// the gateway's end state after a clone delete cannot be asserted without
// somebody draining. The worker suite drives exactly ONE batch through it,
// with maxSteps 1, to BUILD case G's restart fixture; the drain that finishes
// that clone, and every step of the clone before it, is the real
// coordinator's.
//
// A clone that was never there is a caller error, not a finished drain:
// Deleted must mean "this call, or an earlier one, removed it", so the
// existence check happens once, up front.
func DrainClone(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	cloneName string,
	maxSteps int,
) (CloneDrain, error) {
	if cloneName == "" {
		return CloneDrain{}, fmt.Errorf("the clone name is empty")
	}
	cid := cl.Id
	key := model.CloneKey(cid, target.Id, cloneName)
	found, err := cli.Get(ctx, key, &pb.Clone{})
	if err != nil {
		return CloneDrain{}, err
	}
	if !found {
		return CloneDrain{}, fmt.Errorf("clone %q not found", cloneName)
	}
	var out CloneDrain
	for out.Steps < maxSteps {
		clone := &pb.Clone{}
		found, err := cli.Get(ctx, key, clone)
		if err != nil {
			return out, err
		}
		if !found {
			out.Deleted = true
			break
		}
		if !clone.GetDeleting() {
			return out, fmt.Errorf("clone %q is not being deleted", cloneName)
		}
		batch, err := cloneChunks(ctx, cli, cid, target.Id, cloneName)
		if err != nil {
			return out, err
		}
		if len(batch) > common.MaxDelBmPerTxn {
			batch = batch[:common.MaxDelBmPerTxn]
		}
		if len(batch) == 0 {
			err = model.FinishCloneDelete(ctx, cli, cid, target.Shard,
				target.Id, target.Name, cloneName, clone.GetCloneId())
			if err != nil {
				return out, fmt.Errorf("final: %w", err)
			}
			out.Deleted = true
		} else {
			removed, err := model.DrainCloneBm(ctx, cli, cid,
				target.Id, target.Name, cloneName, clone.GetCloneId(), batch)
			if err != nil {
				return out, fmt.Errorf("batch: %w", err)
			}
			out.ChunkCnt += removed
		}
		out.Steps++
		if out.Deleted {
			break
		}
	}
	return out, nil
}

// cloneChunks is MD3's keys-only scan of one clone's chunk prefix, in
// ascending (src_slice_idx, bm_idx) order — the surviving set a drain step
// derives its position from (CLD7).
func cloneChunks(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	cloneName string,
) ([]model.BmChunk, error) {
	prefix := model.CloneBitmapPrefix(cid, spId, cloneName)
	keys, _, err := cli.RangeKeys(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]model.BmChunk, 0, len(keys))
	for _, entry := range keys {
		sliceIdx, bmIdx, ok := model.ParseCloneBmKey(entry.Key)
		if !ok {
			continue
		}
		out = append(out, model.BmChunk{
			SliceIdx: sliceIdx, Idx: bmIdx, ModRev: entry.ModRev,
		})
	}
	return out, nil
}

// lowestId is SPD10's target rule: the LOWEST listed id, so that two drivers
// pick the same one however the list is stored.
func lowestId(ids []uint64) uint64 {
	lowest := ids[0]
	for _, id := range ids[1:] {
		if id < lowest {
			lowest = id
		}
	}
	return lowest
}
